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

// 切换判定走的是切换额度（默认 180），不是配额本身
func TestSwitchDue(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)
	cases := []struct {
		name string
		n    Node
		want bool
	}{
		{"200G 机器 179G 不切", Node{QuotaBytes: 200 * G, UsedBytes: 179 * G}, false},
		{"200G 机器 180G 到线", Node{QuotaBytes: 200 * G, UsedBytes: 180 * G}, true},
		{"200G 机器 199G 到线", Node{QuotaBytes: 200 * G, UsedBytes: 199 * G}, true},
		{"覆盖到 170G，175G 就该切", Node{QuotaBytes: 200 * G, SwitchBytes: 170 * G, UsedBytes: 175 * G}, true},
		{"配额 95G：线压到 95G", Node{QuotaBytes: 95 * G, UsedBytes: 95 * G}, true},
		{"不限量永不按用量切", Node{UsedBytes: 9999 * G}, false},
	}
	for _, c := range cases {
		n := c.n
		if got := switchDue(&n); got != c.want {
			t.Errorf("%s: switchDue=%v，期望 %v", c.name, got, c.want)
		}
	}
}

// 两条用量线：切换默认 180、关机默认 189，都能按节点覆盖，且不许越过配额
func TestUsageLimits(t *testing.T) {
	const G = int64(1024 * 1024 * 1024)

	// 默认值：200G 的机器 180 切、189 关
	n := &Node{QuotaBytes: 200 * G}
	if got := switchLimit(n); got != 180*G {
		t.Fatalf("默认切换额度应为 180G，实际 %dG", got/G)
	}
	if got := shutdownLimit(n); got != 189*G {
		t.Fatalf("默认关机额度应为 189G，实际 %dG", got/G)
	}

	// 单独覆盖，两个互不影响
	over := &Node{QuotaBytes: 200 * G, SwitchBytes: 170 * G, ShutdownBytes: 195 * G}
	if got := switchLimit(over); got != 170*G {
		t.Fatalf("覆盖后切换额度应为 170G，实际 %dG", got/G)
	}
	if got := shutdownLimit(over); got != 195*G {
		t.Fatalf("覆盖后关机额度应为 195G，实际 %dG", got/G)
	}

	// 配额比默认线小：两条线都压到配额，压在一条上就没有关机线
	small := &Node{QuotaBytes: 95 * G}
	if got := switchLimit(small); got != 95*G {
		t.Fatalf("95G 机器切换额度应压到 95G，实际 %dG", got/G)
	}
	if got := shutdownLimit(small); got != 0 {
		t.Fatalf("两条线被压成一条时应没有关机线，实际 %dG", got/G)
	}

	// 关机线不晚于切换线：等于没有关机线，免得先断电再换域名
	same := &Node{QuotaBytes: 200 * G, SwitchBytes: 190 * G, ShutdownBytes: 190 * G}
	if got := shutdownLimit(same); got != 0 {
		t.Fatalf("关机线等于切换线时应视为没有，实际 %dG", got/G)
	}

	// 不限量：两条线都不存在，永远不会因为用量被动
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
			QuotaBytes: 200 * G, SortOrder: order, LastSeen: now,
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
		QuotaBytes: 200 * G, LastSeen: now, UsedBytes: 181 * G, Status: StatusOnline,
	})
	old, _ := st.CreateNode(Node{
		GroupID: g.ID, Name: "old", Token: "t2", IP: "10.0.0.2", SortOrder: 2,
		QuotaBytes: 200 * G, LastSeen: now, UsedBytes: 189 * G, Status: StatusDraining,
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
		QuotaBytes: 200 * G, UsedBytes: 189 * G, Status: StatusStandby,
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
