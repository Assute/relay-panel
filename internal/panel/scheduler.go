// language: Go 1.23, file: internal/panel/scheduler.go
// 定时任务：节点健康检查 + 配额巡检 + 切流 + 月度重置。
//
// 切流的两个触发条件：
//   1. 当前节点用量到阈值（正常轮换）
//   2. 当前节点失联（心跳超时）—— 不等用量，立刻切走
package panel

import (
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

const (
	// Agent 15s 一次心跳，75 秒没动静算失联
	heartbeatTimeout = 75
	// 延迟探测间隔
	rttInterval = 120
)

type Scheduler struct {
	store *Store
	dns   DNSProvider
	cnf   *Config
	kick  chan struct{}

	// poweroffFn 真正执行关机。抽成字段只为测试能把它换掉——
	// 巡检跑在测试里时不该真的去 SSH 一台 10.0.0.1。
	poweroffFn func(n *Node, g *Group, lim int64)
}

func NewScheduler(s *Store, dns DNSProvider, c *Config) *Scheduler {
	sch := &Scheduler{store: s, dns: dns, cnf: c, kick: make(chan struct{}, 1)}
	sch.poweroffFn = sch.poweroff
	return sch
}

// Kick 让面板在增删节点/规则后立刻巡检一次，不用等下一个周期
func (s *Scheduler) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Scheduler) Run() {
	time.Sleep(3 * time.Second)
	s.tick()

	t30 := time.NewTicker(30 * time.Second)
	defer t30.Stop()
	t1h := time.NewTicker(time.Hour)
	defer t1h.Stop()

	for {
		select {
		case <-t30.C:
			s.tick()
		case <-s.kick:
			s.tick()
		case <-t1h.C:
			s.cycleTick()
		}
	}
}

func (s *Scheduler) tick() {
	for _, g := range s.store.Groups() {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("group %d tick panic: %v", g.ID, r)
				}
			}()
			s.tickGroup(&g)
		}()
	}
}

// 两条用量线，单位 GB。
//
// 切换额度（就是节点上的「配额」）：到线就把域名换到下一台。默认 180，
// 给商家 200G 的机器留 20G 余量——换 DNS 只能影响新连接，
// 已经在跑的长连接照旧走在旧机器上。
//
// 关机额度：到线就把这台机器断电。默认 189，比商家配额早一点。
// 这条线存在的唯一理由是切换拦不住存量连接：旧机器上的 relay-node 不会因为
// DNS 变了就停，用量会一路涨到商家那边掐掉为止。断电才是硬停。
const (
	// DefaultSwitchGB 新建节点的切换额度默认值。
	DefaultSwitchGB = 180
	// DefaultShutdownGB 新建节点的关机额度默认值。
	// 切换额度没有默认——它就是从商家上限里自己减出来的那个数，
	// 由人在节点上填（界面新建时预填 180 只是省得手打）。
	DefaultShutdownGB = 189
)

const gib int64 = 1024 * 1024 * 1024

// switchLimit 返回切换额度（字节）。0 表示这台不按用量切。
//
// 直接就是 QuotaBytes：配额和切换线是同一个数，不存在「配额」和
// 「什么时候该走」两个概念——当初拆成两个，界面上就成了两个框，
// 填一个还得想另一个，纯属自找麻烦。
func switchLimit(n *Node) int64 {
	if n.QuotaBytes <= 0 {
		return 0 // 不限量：永远不因为用量切走
	}
	return n.QuotaBytes
}

// shutdownLimit 返回关机额度（字节）。0 表示这台没有关机线。
//
// 不拿配额来压：配额就是切换线，压一道必然压成相等，
// 结果永远是「没有关机线」，这条线等于白加。
//
// 关机线必须晚于切换线：反过来会先断电再换域名，那一小段时间域名指着
// 一台已经关掉的机器，等于自己造了一次故障。
func shutdownLimit(n *Node) int64 {
	if n.QuotaBytes <= 0 {
		return 0 // 不限量的机器不关机：不知道商家上限，关了反而是猜
	}
	lim := n.ShutdownBytes
	if lim <= 0 {
		lim = DefaultShutdownGB * gib
	}
	if lim <= switchLimit(n) {
		return 0
	}
	return lim
}

// isDead 判断节点是否失联。
// 只有「从来没连上过」和「心跳正常」算活着，心跳超时一律算死。
func (s *Scheduler) isDead(n *Node, g *Group) bool {
	if n.LastSeen == 0 {
		return false // pending，从没连过，交给候选过滤处理
	}
	if time.Now().Unix()-n.LastSeen <= heartbeatTimeout {
		return false
	}
	// 心跳超时了。有探活端口就再确认一次：能连上说明是 Agent 挂了或面板侧网络问题
	if g.ProbePort > 0 {
		return !probeTCP(n.IP, g.ProbePort, 3*time.Second)
	}
	return true
}

// usable 能不能当候选
func usable(n Node) bool {
	if n.IP == "" {
		return false // 还没上报过 IP，不知道域名该指向哪
	}
	if n.Unreachable {
		return false // 上游不通，等人工恢复
	}
	switch n.Status {
	case StatusDisabled, StatusExhausted, StatusDraining, StatusUnreachable, StatusPoweredOff:
		return false
	}
	// 用量已经到切换线的不能再当候选。
	//
	// 状态字段跟不上额度：额度是人手改的，改小了以后这台明明已经用满，
	// 状态还停在「待命」，调度器下一轮可能又把它挑走——它一到手就又超线，
	// 再切走，两台机器来回抖。所以这里按用量现算，不看状态。
	if spent(&n) {
		return false
	}
	return true
}

// spent 用量是否已经到（或超过）切换额度。
// 额度 0 表示不限量，永远不算用尽。
func spent(n *Node) bool {
	lim := switchLimit(n)
	return lim > 0 && n.UsedBytes >= lim
}

// candidates 按轮换顺序排好的候选列表
func candidates(nodes []Node, cur *Node) []Node {
	var tail, head, backup []Node
	for _, n := range nodes {
		if cur != nil && n.ID == cur.ID {
			continue
		}
		if !usable(n) {
			continue
		}
		switch {
		case n.IsBackup:
			backup = append(backup, n)
		case cur == nil || n.SortOrder > cur.SortOrder:
			tail = append(tail, n) // 当前节点后面的
		default:
			head = append(head, n) // 前面的：后面都不可用时才回头用
		}
	}
	// 顺序：后面的 → 前面的（循环）→ 备用
	return append(append(tail, head...), backup...)
}

func (s *Scheduler) tickGroup(g *Group) {
	nodes := s.store.Exits(g.ID)
	if len(nodes) == 0 {
		return
	}

	// 关机额度先查，而且不看是不是当前节点。
	// 理由：切换过之后旧机器还在跑存量连接，用量继续涨；
	// 当前节点也可能因为没别处可切而一直挂在这条线上。两种情况都得关。
	s.enforceShutdown(g, nodes)

	// 顺手更新延迟（限频，不阻塞主流程）
	s.probeRTTs(g, nodes)

	// 全组都没心跳：多半是面板自己的网络出了问题，别乱切
	alive := 0
	for _, n := range nodes {
		if n.LastSeen > 0 && time.Now().Unix()-n.LastSeen <= heartbeatTimeout {
			alive++
		}
	}
	if alive == 0 && len(nodes) > 0 {
		allNeverConnected := true
		for _, n := range nodes {
			if n.LastSeen > 0 {
				allNeverConnected = false
				break
			}
		}
		if !allNeverConnected {
			// 条件会一直成立到面板网络恢复，只报一次，别一轮一条刷屏
			if !s.store.GroupNoUsable(g.ID) {
				s.store.AlertFresh(g.ID, 0, "error", "所有节点心跳都超时，疑似面板侧网络问题，暂不切换")
				s.store.SetGroupNoUsable(g.ID, true)
			}
			return
		}
	}

	cur := s.store.CurrentNode(g.ID)

	// 心跳停了的非当前节点标失联。
	// 不扫的话，一台下线几小时的机器会一直挂着「待命」，
	// 看着像随时能接流量，其实既收不到规则也报不上用量。
	s.sweepStale(g, nodes, cur)

	// 可用节点只剩两台：提前预警，别等到最后一台用完才发现没得切。
	// 只看本地状态（usable + 心跳），不在这里发 TCP 探测，
	// 那是 probeRTTs 的活，挂在每次巡检上会把 30 秒周期撑爆。
	now := time.Now().Unix()
	avail := 0
	for i := range nodes {
		n := &nodes[i]
		if !usable(*n) || n.LastSeen == 0 {
			continue
		}
		if now-n.LastSeen > heartbeatTimeout {
			continue
		}
		avail++
	}
	if avail > 0 {
		// 又能切了：解除「没得可切」，下次真没得切时重新报一次
		s.store.SetGroupNoUsable(g.ID, false)
	}

	if avail <= 2 {
		if !g.LowNodes {
			s.store.Alert(g.ID, 0, "warn",
				fmt.Sprintf("分组「%s」可用节点只剩 %d 台，用完就没得切了", g.Name, avail))
			s.store.SetGroupLowNodes(g.ID, true)
		}
	} else if g.LowNodes {
		s.store.SetGroupLowNodes(g.ID, false)
	}

	// 1) 当前节点自检报「上游不通」：最先处理。
	// 这种情况机器还活着、心跳照发、网卡还在涨，只有节点自己拨号才知道，
	// 所以不能等 isDead——那永远不会成立。
	if cur != nil && cur.Unreachable {
		log.Printf("group %d: 节点 %d (%s) 上游不通，切走", g.ID, cur.ID, cur.Name)
		s.switchTo(g, cur, nodes, "unreachable")
		return
	}

	// 2) 当前节点失联：不等用量，立刻切
	if cur != nil && s.isDead(cur, g) {
		log.Printf("group %d: 节点 %d (%s) 心跳超时，立即切换", g.ID, cur.ID, cur.IP)
		s.store.SetStatus(cur.ID, StatusDead)
		s.store.Alert(g.ID, cur.ID, "error", "节点失联（心跳超时），已自动切走")
		s.switchTo(g, cur, nodes, "dead")
		return
	}

	// 2) 还没分配当前节点
	if cur == nil {
		s.switchTo(g, nil, nodes, "init")
		return
	}

	// 3) 用量到切换额度：正常轮换
	if !switchDue(cur) {
		return
	}
	// 用户手工切过来的，锁定期内不自动切走
	if lock := g.ManualLockUntil; lock > time.Now().Unix() {
		return
	}
	s.switchTo(g, cur, nodes, "quota")
}

// sweepStale 把心跳过期的非当前节点标成 dead。
//
// 当前节点不归它管：那条路要连带切走，走 tickGroup 里专门的分支。
// 判定用 isDead，跟当前节点同一套（有心跳看心跳，配了探活端口再拨一次），
// 所以 agent 卡死但机器还活着的不会被误判。恢复靠心跳——
// AcceptBeat 收到 beat 会把 dead 拉回 standby。
func (s *Scheduler) sweepStale(g *Group, nodes []Node, cur *Node) {
	var curID int64
	if cur != nil {
		curID = cur.ID
	}
	for i := range nodes {
		n := &nodes[i]
		if n.ID == curID || n.LastSeen == 0 {
			continue // 当前节点走下面那条分支；从没连过的还在 pending
		}
		switch n.Status {
		case StatusDead, StatusDisabled, StatusExhausted, StatusPoweredOff, StatusUnreachable, StatusDraining:
			continue // 已经是终态或人工状态，不该被心跳扫来扫去
		}
		if !s.isDead(n, g) {
			continue
		}
		log.Printf("group %d: 节点 %d (%s) 心跳已停 %ds，标记失联",
			g.ID, n.ID, n.Name, time.Now().Unix()-n.LastSeen)
		s.store.SetStatus(n.ID, StatusDead)
		n.Status = StatusDead
	}
}

// switchDue 用量到切换额度了没有。
//
// 配额 0 表示不限量，这种节点永远不该因为「用量」被切走。
// 早先直接比 used < quota*ratio，quota=0 时变成 0 < 0 = false，
// 于是每一轮都被判成「到线了」——不限量的节点会被反复切来切去。
func switchDue(n *Node) bool {
	lim := switchLimit(n)
	if lim <= 0 {
		return false
	}
	return n.UsedBytes >= lim
}

// enforceShutdown 关机额度：到线的节点真断电。
//
// 为什么独立于切换：
//   - 切换只改 DNS，旧机器上的 relay-node 照跑，存量长连接不认 DNS；
//   - 所以「当前节点」和「已经切走的节点」都可能继续吃到关机线；
//   - 而关机之后心跳就停了，用量冻在额度上，下一轮巡检还会命中同一条线，
//     所以必须靠 PoweroffAt 挡住重复下发。
func (s *Scheduler) enforceShutdown(g *Group, nodes []Node) {
	// 当前节点以 store 为准：传进来的 g 是巡检开始时的快照，
	// 中间可能已经被别的分支切过了。
	cur := s.store.CurrentNode(g.ID)
	now := time.Now().Unix()
	for i := range nodes {
		n := &nodes[i]
		lim := shutdownLimit(n)
		if lim <= 0 || n.PoweroffAt > 0 || n.UsedBytes < lim {
			continue
		}
		// 心跳早就停了：机器多半已经不在了，SSH 过去也只是超时刷告警。
		// 流量这时候也已经停了，没有关的必要。
		if n.LastSeen > 0 && now-n.LastSeen > heartbeatTimeout {
			continue
		}

		// 先把状态改掉再动手：当前节点要立刻从候选里排掉，
		// 否则下面 switchTo 会挑回它自己（nodes 是快照，store 改了它不知道）。
		n.Status = StatusPoweredOff
		if cur != nil && cur.ID == n.ID {
			log.Printf("group %d: 节点 %d (%s) 用量 %s 到关机额度 %s，先切走再关机",
				g.ID, n.ID, n.Name, humanBytes(n.UsedBytes), humanBytes(lim))
			// from 传 nil：这台马上要断电，不该被标成 draining 等 30 分钟收尾
			s.switchTo(g, nil, nodes, "shutdown")
			cur = s.store.CurrentNode(g.ID)
		}
		s.store.MarkPoweroff(n.ID)
		if s.poweroffFn != nil {
			s.poweroffFn(n, g, lim)
		} else {
			s.poweroff(n, g, lim)
		}
	}
}

// poweroff 登上去执行 poweroff。
//
// 失败不重试：30 秒一轮巡检，自动重试就是每 30 秒一条告警。
// 留着 PoweroffAt 停下重试，把失败原因报一次，等人处理——
// 要重来就点「恢复」，那时标记会被清掉。
func (s *Scheduler) poweroff(n *Node, g *Group, lim int64) {
	if n.IP == "" {
		s.store.Alert(g.ID, n.ID, "error",
			"节点 "+n.Name+" 到关机额度但没有 IP，无法登录关机，请手动处理")
		return
	}
	cred := pickCredFrom(s.store, n)
	if cred == nil || cred.Password == "" {
		// 没有密码就只能报警。标记留着，避免每 30 秒报同一条。
		log.Printf("group %d: node %d (%s) 到关机额度，但没有 SSH 凭据", g.ID, n.ID, n.Name)
		s.store.Alert(g.ID, n.ID, "error",
			"节点 "+n.Name+" 用量 "+humanBytes(n.UsedBytes)+" 已达关机额度 "+
				humanBytes(lim)+"，但面板没有这台的 SSH 密码，无法关机。请手动处理，或清零本周期后点恢复")
		return
	}
	out, fp, err := runPoweroff(sshTargetFor(cred, n.IP), 30*time.Second)
	if err != nil {
		log.Printf("group %d: node %d (%s) 关机失败: %v\n%s", g.ID, n.ID, n.Name, err, out)
		s.store.Alert(g.ID, n.ID, "error",
			"节点 "+n.Name+" 到关机额度但关机失败: "+err.Error()+
				"。已停止自动重试，确认机器状态后点「恢复」再试")
		return
	}
	// 连上了就把这台的密码/指纹记到自己名下（指纹变了多半是重装过）
	if saved, e := s.store.SaveCred(Cred{
		Name: n.Name, IP: n.IP, Port: cred.Port, User: cred.User,
		Password: cred.Password, HostKey: fp, GroupID: n.GroupID,
	}); e == nil && saved.ID > 0 && n.CredID != saved.ID {
		s.store.SetNodeCredID(n.ID, saved.ID)
	}
	log.Printf("group %d: node %d (%s) 用量 %s 到关机额度，已关机",
		g.ID, n.ID, n.Name, humanBytes(n.UsedBytes))
	s.store.Alert(g.ID, n.ID, "error",
		"节点 "+n.Name+" 用量 "+humanBytes(n.UsedBytes)+" 已达关机额度 "+
			humanBytes(lim)+"，已关机。本周期内不再参与调度")
}

// switchTo 从候选里挑一台把域名切过去。任何一步失败都保持原样，等下一轮重试。
func (s *Scheduler) switchTo(g *Group, from *Node, nodes []Node, reason string) {
	cands := candidates(nodes, from)
	if len(cands) == 0 {
		// 新建的节点还没心跳过、IP 未知，等它们上来就行，不算故障
		pending := 0
		for _, n := range nodes {
			if n.IP == "" {
				pending++
			}
		}
		if pending == len(nodes) {
			return
		}
		if !s.store.GroupNoUsable(g.ID) {
			s.store.AlertFresh(g.ID, 0, "error", "分组内没有可用节点")
			s.store.SetGroupNoUsable(g.ID, true)
		}
		return
	}

	for _, cand := range cands {
		if cand.LastSeen == 0 && reason != "init" {
			continue // 从没连过的节点不拿去接流量
		}
		if s.isDead(&cand, g) {
			s.store.SetStatus(cand.ID, StatusDead)
			s.store.Alert(g.ID, cand.ID, "error", "探活失败，已剔除")
			continue
		}
		if g.ProbePort > 0 && !probeTCP(cand.IP, g.ProbePort, 3*time.Second) {
			log.Printf("group %d: node %d probe failed", g.ID, cand.ID)
			s.store.SetStatus(cand.ID, StatusDead)
			s.store.Alert(g.ID, cand.ID, "error", "探活失败，已剔除")
			continue
		}

		// 改 DNS。失败就不动 current，下一个 tick 自动重试
		if err := s.dns.SetA(g, cand.IP, g.DNSTTL); err != nil {
			log.Printf("group %d: dns update failed: %v", g.ID, err)
			s.store.Alert(g.ID, 0, "error", "DNS 更新失败: "+err.Error())
			return
		}

		var fromID int64
		if from != nil {
			fromID = from.ID
			// 上游不通的节点保持 unreachable：draining 会在 30 分钟后变 exhausted，
			// 那样人工恢复之后它还回不来。
			if !from.Unreachable {
				s.store.SetStatus(from.ID, StatusDraining)
				old := from.ID
				// 旧节点 30 分钟后标记收尾完成：给存量长连接时间自然结束
				time.AfterFunc(30*time.Minute, func() {
					if n := s.store.Node(old); n != nil && n.Status == StatusDraining {
						s.store.SetStatus(old, StatusExhausted)
					}
				})
			}
		}
		s.store.SetCurrentNode(g.ID, cand.ID)
		s.store.Audit(g.ID, fromID, cand.ID, reason)
		s.store.SetGroupNoUsable(g.ID, false) // 又切成了一台，标记解除

		tag := ""
		if cand.IsBackup {
			tag = " [备用]"
		}
		log.Printf("group %d switch(%s): %v -> node %d (%s)%s",
			g.ID, reason, fromName(from), cand.ID, cand.IP, tag)

		switch reason {
		case "quota":
			s.store.Alert(g.ID, cand.ID, "info", "配额到线，已切到 "+cand.Name)
		case "dead":
			s.store.Alert(g.ID, cand.ID, "warn", "上一台失联，已切到 "+cand.Name+tag)
		case "unreachable":
			s.store.Alert(g.ID, cand.ID, "warn", "上一台连不上上游，已切到 "+cand.Name+tag+"（原节点探测恢复后自动放回）")
		case "shutdown":
			// 关机那条路自己还会再报一条「已关机」，这里只说切走了
			s.store.Alert(g.ID, cand.ID, "warn", "上一台到关机额度，已切到 "+cand.Name+tag)
		}
		return
	}

	if !s.store.GroupNoUsable(g.ID) {
		s.store.AlertFresh(g.ID, 0, "error", "分组内已无可用节点，域名停在原处")
		s.store.SetGroupNoUsable(g.ID, true)
	}
}

func fromName(n *Node) any {
	if n == nil {
		return "—"
	}
	return n.Name
}

// probeRTTs 并发测一轮延迟，每个节点 2 分钟一次
func (s *Scheduler) probeRTTs(g *Group, nodes []Node) {
	if g.ProbePort <= 0 {
		return
	}
	now := time.Now().Unix()
	var todo []Node
	for _, n := range nodes {
		if now-n.LastProbe >= rttInterval {
			todo = append(todo, n)
		}
	}
	if len(todo) == 0 {
		return
	}

	res := make(map[int64]int, len(todo))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range todo {
		wg.Add(1)
		go func(n Node) {
			defer wg.Done()
			rtt := measureRTT(n.IP, g.ProbePort, 2*time.Second)
			mu.Lock()
			res[n.ID] = rtt
			mu.Unlock()
		}(n)
	}
	wg.Wait()
	s.store.SetRTTs(res)
}

// measureRTT 返回 TCP 握手毫秒数，失败返回 -1。
// 本机 loopback 常常不足 1ms，向上取整到 1，避免和「还没测过」(0) 混淆。
// switchToTarget 把流量切到指定节点。
//
// 和 switchTo 的区别：不挑候选（目标是命为的），
// 也不把旧节点设成 draining —— 周期重置后它只是暂时不用，
// 不是用完了，30 分钟后标 exhausted 就再也轮不到它了。
func (s *Scheduler) switchToTarget(g *Group, from *Node, target Node, reason string) {
	if target.IP == "" {
		return
	}
	// dns 为 nil 是测试里的情况（没接 Cloudflare），不能因此 panic。
	if s.dns != nil {
		if err := s.dns.SetA(g, target.IP, g.DNSTTL); err != nil {
			log.Printf("group %d: dns update failed: %v", g.ID, err)
			s.store.Alert(g.ID, 0, "error", "DNS 更新失败: "+err.Error())
			return
		}
	}
	var fromID int64
	if from != nil {
		fromID = from.ID
	}
	s.store.SetCurrentNode(g.ID, target.ID)
	s.store.Audit(g.ID, fromID, target.ID, reason)
	log.Printf("group %d switch(%s): %v -> node %d (%s)",
		g.ID, reason, fromName(from), target.ID, target.IP)
}

// resetToFirst 周期重置后把流量收回排序最前的一台。
// 没有可用节点就不动，不能因为重置把业务搞断。
func (s *Scheduler) resetToFirst(g *Group) {
	nodes := s.store.Nodes(g.ID)
	now := time.Now().Unix()
	var first *Node
	for i := range nodes {
		n := nodes[i]
		if !usable(n) || n.IP == "" {
			continue
		}
		if n.LastSeen == 0 || now-n.LastSeen > heartbeatTimeout {
			continue // 没上线过或已失联，不能往上切
		}
		if first == nil || n.SortOrder < first.SortOrder {
			nn := n
			first = &nn
		}
	}
	if first == nil {
		log.Printf("group %d: 周期重置后没有可用节点，保持原样", g.ID)
		return
	}
	if g.CurrentNode == first.ID {
		return // 已经在第一台上了
	}
	cur := s.store.CurrentNode(g.ID)
	s.switchToTarget(g, cur, *first, "cycle")
	s.store.Alert(g.ID, first.ID, "info", "流量已重置，切回第一台 "+first.Name)
}

func measureRTT(host string, port int, timeout time.Duration) int {
	addr := net.JoinHostPort(host, itoa(port))
	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return -1
	}
	d := time.Since(start)
	_ = conn.Close()
	ms := int(d.Milliseconds())
	if ms < 1 {
		ms = 1
	}
	return ms
}

// cycleTick 月度重置。用「上次重置时间 + 一个月」判断，面板中途停机也不会漏。
func (s *Scheduler) cycleTick() {
	now := time.Now()
	touched := map[int64]bool{}
	for _, n := range s.store.AllNodes() {
		g := s.store.Group(n.GroupID)
		if g == nil {
			continue
		}
		base := n.LastCycleAt
		if base == 0 {
			base = n.CreatedAt
		}
		bt := time.Unix(base, 0)
		next := nextCycleStart(bt, g.ResetDay)
		if now.Before(next) {
			continue
		}
		s.store.CycleReset(n.ID)
		log.Printf("node %d: 周期重置，已用量清零", n.ID)
		s.store.Alert(n.GroupID, n.ID, "info", "流量周期重置，本周期用量已清零")
		touched[n.GroupID] = true
	}
	// 一个分组的节点全部重置完之后，再把流量切回排序第一台。
	// 放在循环外面：否则 N 个节点会引起 N 次 DNS 切换。
	for gid := range touched {
		if g := s.store.Group(gid); g != nil {
			s.resetToFirst(g)
		}
	}
}

// cycleZone 户簄重置按北京时间算。
//
// 不能用服务器本地时区：小鸡默认多是 UTC，
// UTC 的 1 号 0 点 = 北京 1 号早上 8 点，跟商家后台对不上。
// 中国大陆没有夏令时，固定 UTC+8 就是对的，不需要引 tzdata。
var cycleZone = time.FixedZone("CST", 8*3600)

// nextCycleStart 下一个重置时刻：每月 resetDay 号 00:10（北京时间）。
// 留 10 分钟是为了跟商家后台的 0 点错开，避开整点的峰值。
func nextCycleStart(anchor time.Time, resetDay int) time.Time {
	if resetDay < 1 {
		resetDay = 1
	}
	if resetDay > 28 {
		// 超过 28 号就拿不到：二月没有 29-31 号，
		// time.Date 会自动滚到下个月，重置日会跳月。
		resetDay = 28
	}
	a := anchor.In(cycleZone)
	y, m := a.Year(), a.Month()
	cand := time.Date(y, m, resetDay, 0, 10, 0, 0, cycleZone)
	if !cand.After(anchor) {
		cand = time.Date(y, m+1, resetDay, 0, 10, 0, 0, cycleZone)
	}
	return cand
}
