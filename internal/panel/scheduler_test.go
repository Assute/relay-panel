// language: Go 1.23, file: internal/panel/scheduler_test.go
package panel

import (
	"path/filepath"
	"testing"
	"time"
)

func mkNode(id int64, order int, status string, backup bool, lastSeen int64) Node {
	return Node{
		ID: id, Name: "n" + itoa(int(id)), SortOrder: order,
		Status: status, IsBackup: backup, LastSeen: lastSeen,
		QuotaBytes: 100, IP: "10.0.0.1",
	}
}

// isDead：只有心跳超时才可能算死
func TestIsDead(t *testing.T) {
	s := &Scheduler{}
	g := &Group{ProbePort: 0} // 不探活，纯看心跳
	now := time.Now().Unix()

	cases := []struct {
		name     string
		lastSeen int64
		want     bool
	}{
		{"从没连过", 0, false},
		{"刚刚心跳", now, false},
		{"心跳过期前", now - heartbeatTimeout + 5, false},
		{"心跳刚超时", now - heartbeatTimeout - 1, true},
		{"很久没心跳", now - 3600, true},
	}
	for _, c := range cases {
		n := mkNode(1, 0, StatusOnline, false, c.lastSeen)
		if got := s.isDead(&n, g); got != c.want {
			t.Errorf("%s: isDead=%v, 期望 %v", c.name, got, c.want)
		}
	}
}

// candidates：顺序 = 后面的 → 前面的 → 备用
func TestCandidatesOrder(t *testing.T) {
	now := time.Now().Unix()
	nodes := []Node{
		mkNode(1, 10, StatusOnline, false, now),    // 当前
		mkNode(2, 20, StatusStandby, false, now),   // 后面
		mkNode(3, 30, StatusStandby, false, now),   // 后面
		mkNode(4, 5, StatusStandby, false, now),    // 前面
		mkNode(5, 99, StatusStandby, true, now),    // 备用
		mkNode(6, 40, StatusExhausted, false, now), // 用尽，排除
		mkNode(7, 50, StatusDisabled, false, now),  // 停用，排除
	}
	cur := &Node{ID: 1, SortOrder: 10}
	got := candidates(nodes, cur)

	var ids []int64
	for _, n := range got {
		ids = append(ids, n.ID)
	}
	want := []int64{2, 3, 4, 5} // 后面升序、前面的、最后备用
	if len(ids) != len(want) {
		t.Fatalf("候选数量 %d，期望 %d（%v）", len(ids), len(want), ids)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("候选顺序 %v，期望 %v", ids, want)
		}
	}
}

// 备用不能排在主用前面
func TestBackupLast(t *testing.T) {
	now := time.Now().Unix()
	nodes := []Node{
		mkNode(1, 10, StatusOnline, false, now),
		mkNode(2, 5, StatusStandby, true, now),  // 备用但顺序更小
		mkNode(3, 20, StatusStandby, false, now),
	}
	cur := &Node{ID: 1, SortOrder: 10}
	got := candidates(nodes, cur)
	if len(got) < 2 || got[0].ID != 3 {
		t.Fatalf("主用节点应排在备用前，实际顺序 %v", idsOf(got))
	}
	if got[len(got)-1].ID != 2 {
		t.Fatalf("备用节点应排最后，实际 %v", idsOf(got))
	}
}

func idsOf(ns []Node) []int64 {
	var ids []int64
	for _, n := range ns {
		ids = append(ids, n.ID)
	}
	return ids
}

// 全部耗尽时，候选里只剩备用
func TestOnlyBackupLeft(t *testing.T) {
	now := time.Now().Unix()
	nodes := []Node{
		mkNode(1, 10, StatusOnline, false, now),
		mkNode(2, 20, StatusExhausted, false, now),
		mkNode(3, 30, StatusStandby, true, now),
	}
	cur := &Node{ID: 1, SortOrder: 10}
	got := candidates(nodes, cur)
	if len(got) != 1 || got[0].ID != 3 {
		t.Fatalf("应该只剩备用节点 3，实际 %v", idsOf(got))
	}
}

// 切换判定就是配额：配额填多少，到多少切
func TestSwitchDue(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)
	cases := []struct {
		name string
		n    Node
		want bool
	}{
		{"填 180：179G 不切", Node{QuotaBytes: 180 * G, UsedBytes: 179 * G}, false},
		{"填 180：180G 到线", Node{QuotaBytes: 180 * G, UsedBytes: 180 * G}, true},
		{"填 175：176G 到线", Node{QuotaBytes: 175 * G, UsedBytes: 176 * G}, true},
		{"填 95：95G 到线", Node{QuotaBytes: 95 * G, UsedBytes: 95 * G}, true},
		{"不限量永不按用量切", Node{UsedBytes: 9999 * G}, false},
	}
	for _, c := range cases {
		n := c.n
		if got := switchDue(&n); got != c.want {
			t.Errorf("%s: switchDue=%v，期望 %v", c.name, got, c.want)
		}
	}
}

// 两条线：配额就是切换线，关机线默认 189，不许被配额压成相等
func TestUsageLimits(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)

	// 200G 的机器填 180：180 切、189 关
	n := &Node{QuotaBytes: 180 * G}
	if got := switchLimit(n); got != 180*G {
		t.Fatalf("切换额度应等于配额 180G，实际 %dG", got/G)
	}
	if got := shutdownLimit(n); got != 189*G {
		t.Fatalf("默认关机额度应为 189G，实际 %dG", got/G)
	}

	// 单独覆盖关机额度
	over := &Node{QuotaBytes: 180 * G, ShutdownBytes: 195 * G}
	if got := shutdownLimit(over); got != 195*G {
		t.Fatalf("覆盖后关机额度应为 195G，实际 %dG", got/G)
	}

	// 小配额：切换线跟着降，关机线默认 189 比它大，照样成立
	small := &Node{QuotaBytes: 95 * G}
	if got := switchLimit(small); got != 95*G {
		t.Fatalf("95G 机器切换额度应为 95G，实际 %dG", got/G)
	}
	if got := shutdownLimit(small); got != 189*G {
		t.Fatalf("关机线不该被配额压顶，应为 189G，实际 %dG", got/G)
	}

	// 关机线不晚于切换线：等于没有关机线，免得先断电再换域名
	same := &Node{QuotaBytes: 190 * G, ShutdownBytes: 190 * G}
	if got := shutdownLimit(same); got != 0 {
		t.Fatalf("关机线等于切换线时应视为没有，实际 %dG", got/G)
	}

	// 不限量：两条线都不存在
	free := &Node{}
	if switchLimit(free) != 0 || shutdownLimit(free) != 0 {
		t.Fatalf("不限量节点不该有切换线或关机线")
	}
}

// 到关机额度：当前节点先切走再关机，且只关一次
func TestShutdownAtLimit(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)
	st, err := OpenStore(filepath.Join(t.TempDir(), "data.json"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := st.CreateGroup(Group{Name: "g1", DNSName: "t.example.com", DNSTTL: 60})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	mk := func(name string, order int, used int64) *Node {
		n, err := st.CreateNode(Node{
			GroupID: g.ID, Name: name, Token: "tok-" + name, IP: "10.0.0." + itoa(order),
			QuotaBytes: 180 * G, SortOrder: order, LastSeen: now,
			UsedBytes: used, Status: StatusStandby,
		})
		if err != nil {
			t.Fatal(err)
		}
		return &n
	}
	cur := mk("a", 1, 189*G) // 已到关机线
	next := mk("b", 2, 10*G) // 正常的下一台
	st.SetCurrentNode(g.ID, cur.ID)

	sch := NewScheduler(st, &NoopDNS{}, &Config{})
	var killed []int64
	sch.poweroffFn = func(n *Node, _ *Group, _ int64) { killed = append(killed, n.ID) }

	sch.enforceShutdown(&g, st.Exits(g.ID))

	if len(killed) != 1 || killed[0] != cur.ID {
		t.Fatalf("应只关当前节点 %d，实际 %v", cur.ID, killed)
	}
	// 先切走：域名不能指着马上要断电的机器
	if got := st.Group(g.ID).CurrentNode; got != next.ID {
		t.Fatalf("应已切到 %d，实际 %d", next.ID, got)
	}
	if s := st.Node(cur.ID).Status; s != StatusPoweredOff {
		t.Fatalf("状态应为 %s，实际 %s", StatusPoweredOff, s)
	}

	// 第二轮不许重复关机：断电后用量冻在额度上，每轮都会命中
	sch.enforceShutdown(&g, st.Exits(g.ID))
	if len(killed) != 1 {
		t.Fatalf("关机不能重复下发，实际发了 %d 次", len(killed))
	}
}

// 已经切走的旧节点照样要被关机——切换不拦存量连接
func TestShutdownOnDrainedNode(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)
	st, err := OpenStore(filepath.Join(t.TempDir(), "data.json"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := st.CreateGroup(Group{Name: "g1", DNSName: "t.example.com", DNSTTL: 60})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	cur, _ := st.CreateNode(Node{
		GroupID: g.ID, Name: "cur", Token: "t1", IP: "10.0.0.1", SortOrder: 1,
		QuotaBytes: 180 * G, LastSeen: now, UsedBytes: 181 * G, Status: StatusOnline,
	})
	old, _ := st.CreateNode(Node{
		GroupID: g.ID, Name: "old", Token: "t2", IP: "10.0.0.2", SortOrder: 2,
		QuotaBytes: 180 * G, LastSeen: now, UsedBytes: 189 * G, Status: StatusDraining,
	})
	st.SetCurrentNode(g.ID, cur.ID)

	sch := NewScheduler(st, &NoopDNS{}, &Config{})
	var killed []int64
	sch.poweroffFn = func(n *Node, _ *Group, _ int64) { killed = append(killed, n.ID) }

	sch.enforceShutdown(&g, st.Exits(g.ID))

	if len(killed) != 1 || killed[0] != old.ID {
		t.Fatalf("应关掉已切走的旧节点 %d，实际 %v", old.ID, killed)
	}
	// 当前节点才 181G，不能被误关
	if got := st.Group(g.ID).CurrentNode; got != cur.ID {
		t.Fatalf("当前节点不该变，实际 %d", got)
	}
}

// 清零本周期要能把关机标记一起清掉，否则开机回来也永远不再受关机线管
func TestCycleResetClearsPoweroff(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)
	st, err := OpenStore(filepath.Join(t.TempDir(), "data.json"))
	if err != nil {
		t.Fatal(err)
	}
	g, _ := st.CreateGroup(Group{Name: "g1", DNSName: "t.example.com", DNSTTL: 60})
	n, _ := st.CreateNode(Node{
		GroupID: g.ID, Name: "a", Token: "t1", IP: "10.0.0.1",
		QuotaBytes: 180 * G, UsedBytes: 189 * G, Status: StatusStandby,
	})
	st.MarkPoweroff(n.ID)
	if got := st.Node(n.ID); got.PoweroffAt == 0 || got.Status != StatusPoweredOff {
		t.Fatalf("开机标记没写上：%+v", got)
	}
	st.ResetNodeCycle(n.ID)
	got := st.Node(n.ID)
	if got.PoweroffAt != 0 {
		t.Fatalf("清零后关机标记应清掉，实际 %d", got.PoweroffAt)
	}
	if got.Status != StatusStandby {
		t.Fatalf("清零后应回到待命，实际 %s", got.Status)
	}
}

// 心跳超时的非当前节点要标失联；当前节点不归它管
func TestSweepStale(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "data.json"))
	if err != nil {
		t.Fatal(err)
	}
	g, _ := st.CreateGroup(Group{Name: "g1", DNSName: "t.example.com", DNSTTL: 60})
	now := time.Now().Unix()
	old := now - heartbeatTimeout - 10 // 心跳已经超时

	cur, _ := st.CreateNode(Node{GroupID: g.ID, Name: "cur", Token: "t1", IP: "10.0.0.1", SortOrder: 1,
		QuotaBytes: 180 * 1024 * 1024 * 1024, LastSeen: old, Status: StatusOnline})
	gone, _ := st.CreateNode(Node{GroupID: g.ID, Name: "gone", Token: "t2", IP: "10.0.0.2", SortOrder: 2,
		QuotaBytes: 180 * 1024 * 1024 * 1024, LastSeen: old, Status: StatusStandby})
	done, _ := st.CreateNode(Node{GroupID: g.ID, Name: "done", Token: "t3", IP: "10.0.0.3", SortOrder: 3,
		QuotaBytes: 180 * 1024 * 1024 * 1024, LastSeen: old, Status: StatusExhausted})
	st.SetCurrentNode(g.ID, cur.ID)
	// CreateNode 一律建成 pending，状态得建完再摆
	st.SetStatus(cur.ID, StatusOnline)
	st.SetStatus(gone.ID, StatusStandby)
	st.SetStatus(done.ID, StatusExhausted)

	sch := NewScheduler(st, &NoopDNS{}, &Config{})
	sch.sweepStale(&g, st.Exits(g.ID), st.CurrentNode(g.ID))

	if got := st.Node(gone.ID).Status; got != StatusDead {
		t.Fatalf("超时的待命节点应标失联，实际 %s", got)
	}
	if got := st.Node(cur.ID).Status; got != StatusOnline {
		t.Fatalf("当前节点不该被这里改，实际 %s", got)
	}
	if got := st.Node(done.ID).Status; got != StatusExhausted {
		t.Fatalf("已用尽的不该被扫回别的状态，实际 %s", got)
	}
}

// 心跳回来：失联 / 掉线被切走的都自己回待命
func TestReviveOnBeat(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)

	for _, c := range []struct {
		name    string
		status  string
		used    int64
		want    string
		why     string
	}{
		{"失联的活过来", StatusDead, 10 * G, StatusStandby, "断线回来就该能接活"},
		{"从没连过的接上了", StatusPending, 0, StatusStandby, ""},
		{"抖了一下被切走、配额还没用完", StatusDraining, 10 * G, StatusStandby, ""},
		{"按配额正常轮换走的", StatusDraining, 180 * G, StatusDraining, "用量已经到切换线，放回来会来回抖"},
		{"上游不通等人工", StatusUnreachable, 10 * G, StatusUnreachable, "必须人工确认，心跳不代表上游通了"},
		{"已关机", StatusPoweredOff, 10 * G, StatusPoweredOff, "机器是关的，等开机"},
		{"人工停用", StatusDisabled, 10 * G, StatusDisabled, "人停机不该被心跳拉回来"},
		{"本周期用尽", StatusExhausted, 190 * G, StatusExhausted, "这周期就是不该再干活"},
	} {
		st, id := newTestStore(t)
		n := *st.Node(id)
		n.QuotaBytes = 180 * G
		n.Status = c.status
		n.UsedBytes = c.used
		if err := st.UpdateNode(n); err != nil {
			t.Fatal(err)
		}

		used := c.used
		st.AcceptBeat(Beat{NodeID: id, NicAcc: 400 * G, Used: &used,
			NicRx: 200 * G, NicTx: 200 * G, Version: 1})

		if got := st.Node(id).Status; got != c.want {
			t.Errorf("%s: 状态应为 %s，实际 %s %s", c.name, c.want, got, c.why)
		}
	}
}

// 用量到切换额度的节点不能再当候选，哪怕状态还写着「待命」
func TestSpentNotCandidate(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)
	now := time.Now().Unix()

	// 手改额度把人改小了：用量 149G > 新额度 149G（等于也算满）
	n := Node{ID: 1, IP: "10.0.0.1", Status: StatusStandby, QuotaBytes: 149 * G, UsedBytes: 149 * G, LastSeen: now}
	if !spent(&n) {
		t.Fatal("用量等于额度应算用尽")
	}
	if usable(n) {
		t.Fatal("用满的节点不该当候选")
	}

	// 差一点就还能用
	n.UsedBytes = 148 * G
	if spent(&n) || !usable(n) {
		t.Fatal("没用满的节点应该还能当候选")
	}

	// 不限量永远不算用尽
	free := Node{ID: 2, IP: "10.0.0.2", Status: StatusStandby, UsedBytes: 9999 * G, LastSeen: now}
	if spent(&free) || !usable(free) {
		t.Fatal("不限量的节点不该被判用尽")
	}

	// 候选列表里也要排掉用满的，否则切过去下一轮又超线，来回抖
	nodes := []Node{
		{ID: 1, IP: "10.0.0.1", SortOrder: 1, Status: StatusStandby, QuotaBytes: 149 * G, UsedBytes: 149 * G, LastSeen: now},
		{ID: 2, IP: "10.0.0.2", SortOrder: 2, Status: StatusStandby, QuotaBytes: 180 * G, UsedBytes: 10 * G, LastSeen: now},
	}
	got := candidates(nodes, nil)
	if len(got) != 1 || got[0].ID != 2 {
		t.Fatalf("只该剩下节点 2，实际 %v", idsOf(got))
	}
}
