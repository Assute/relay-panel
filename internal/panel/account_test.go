// language: Go 1.23, file: internal/panel/account_test.go
// 用量账本的回归测试。
// 前几轮「流量涨几 GB」都是靠人肉看面板发现的，这次把每种计数器状态写死成用例。
package panel

import (
	"path/filepath"
	"testing"
	"time"
)

const g1 = int64(1024 * 1024 * 1024) // 1 GiB

func newTestStore(t *testing.T) (*Store, int64) {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "data.json"))
	if err != nil {
		t.Fatalf("打开存储: %v", err)
	}
	n, err := s.CreateNode(Node{GroupID: 1, Name: "n1", Token: "tok", Iface: "ens5", QuotaBytes: 200 * g1})
	if err != nil {
		t.Fatalf("建节点: %v", err)
	}
	return s, n.ID
}

func beat(s *Store, id, nic int64) Node {
	s.AcceptBeat(Beat{NodeID: id, NicAcc: nic, Version: 1, Agent: "test-stamp"})
	return *s.Node(id)
}

// 第一次心跳只对齐周期起点，不能把网卡开机以来的流量算成本周期用量。
// 老实现就是在这里把 50 GB 一次性加进去的，表现为「每秒涨几 GB」。
func TestFirstBeatAlignsInsteadOfAdding(t *testing.T) {
	s, id := newTestStore(t)

	got := beat(s, id, 50*g1)
	if got.UsedBytes != 0 {
		t.Fatalf("首跳用量应为 0，实际 %d", got.UsedBytes)
	}
	if got.CycleStartNic != 50*g1 || got.NicReported != 50*g1 {
		t.Fatalf("首跳应对齐起点，实际 start=%d nic=%d", got.CycleStartNic, got.NicReported)
	}
	if got.AgentStamp != "test-stamp" {
		t.Fatalf("应记录节点端构建标识，实际 %q", got.AgentStamp)
	}

	// 之后的增量才计入
	got = beat(s, id, 50*g1+100*1024*1024)
	if got.UsedBytes != 100*1024*1024 {
		t.Fatalf("第二次心跳用量应为 100 MiB，实际 %d", got.UsedBytes)
	}
}

// 清零后从当前累计值重新起算，不会因为 NicReported 还留着大值而立刻涨回去。
func TestResetThenGrow(t *testing.T) {
	s, id := newTestStore(t)

	beat(s, id, 10*g1)
	beat(s, id, 11*g1)
	if got := *s.Node(id); got.UsedBytes != g1 {
		t.Fatalf("清零前应为 1 GiB，实际 %d", got.UsedBytes)
	}

	s.ResetNodeCycle(id)
	if got := *s.Node(id); got.UsedBytes != 0 {
		t.Fatalf("清零后应为 0，实际 %d", got.UsedBytes)
	}

	got := beat(s, id, 11*g1+5*1024*1024)
	if got.UsedBytes != 5*1024*1024 {
		t.Fatalf("清零后应只算新增量 5 MiB，实际 %d", got.UsedBytes)
	}
}

// 旧版本写下的数据（增量账本）升级：用量数字不能跳。
func TestMigrateOldLedgerKeepsNumber(t *testing.T) {
	s, id := newTestStore(t)

	// 模拟旧版本留下的状态：已上报 8 GiB，已用 3 GiB，还没迁移过
	s.mu.Lock()
	for i := range s.db.Nodes {
		s.db.Nodes[i].NicReported = 8 * g1
		s.db.Nodes[i].UsedBytes = 3 * g1
		s.db.Nodes[i].CycleStartNic = 0
		s.db.Nodes[i].AccountMigrated = false
		s.db.Nodes[i].LastSeen = time.Now().Unix() - 30
	}
	s.mu.Unlock()

	got := beat(s, id, 8*g1)
	if got.UsedBytes != 3*g1 {
		t.Fatalf("升级瞬间用量应保持 3 GiB，实际 %d", got.UsedBytes)
	}
	if got.CycleStartNic != 5*g1 {
		t.Fatalf("周期起点应反推为 5 GiB，实际 %d", got.CycleStartNic)
	}

	got = beat(s, id, 8*g1+200*1024*1024)
	if got.UsedBytes != 3*g1+200*1024*1024 {
		t.Fatalf("升级后应继续累加，实际 %d", got.UsedBytes)
	}
}

// 节点侧计数器归零（重装 / 删了 /var/lib/relay/nic.state）：不倒扣，不跳涨。
func TestCounterResetDoesNotGoNegative(t *testing.T) {
	s, id := newTestStore(t)

	beat(s, id, 4*g1)
	beat(s, id, 5*g1)
	if got := *s.Node(id); got.UsedBytes != g1 {
		t.Fatalf("前置：用量应为 1 GiB，实际 %d", got.UsedBytes)
	}

	got := beat(s, id, 0)
	if got.UsedBytes != 0 || got.CycleStartNic != 0 {
		t.Fatalf("计数器归零后应从 0 重算，实际 used=%d start=%d", got.UsedBytes, got.CycleStartNic)
	}

	got = beat(s, id, 64*1024*1024)
	if got.UsedBytes != 64*1024*1024 {
		t.Fatalf("归零后应只算新值 64 MiB，实际 %d", got.UsedBytes)
	}
}

// 换网卡 / 改口径：面板的账必须跟着归零，否则和服务器上的数字永远差一个定值。
func TestResetAccounting(t *testing.T) {
	s, id := newTestStore(t)

	beat(s, id, 2*g1)
	beat(s, id, 3*g1)
	s.ResetNodeAccounting(id)

	got := *s.Node(id)
	if got.UsedBytes != 0 || got.NicReported != 0 || got.CycleStartNic != 0 {
		t.Fatalf("账本应全清，实际 used=%d nic=%d start=%d", got.UsedBytes, got.NicReported, got.CycleStartNic)
	}

	// 节点端换口径后从 0 起算，下一次心跳不该被当成「从 3 GiB 掉到 0」
	got = beat(s, id, 10*1024*1024)
	if got.UsedBytes != 0 {
		t.Fatalf("归零后的第一次心跳应重新对齐，实际 %d", got.UsedBytes)
	}
	got = beat(s, id, 20*1024*1024)
	if got.UsedBytes != 10*1024*1024 {
		t.Fatalf("对齐后应算 10 MiB，实际 %d", got.UsedBytes)
	}
}

// 编辑节点不能把心跳刚写进去的账覆盖掉。
func TestUpdateNodeKeepsLedger(t *testing.T) {
	s, id := newTestStore(t)

	beat(s, id, g1)
	beat(s, id, 2*g1)

	old := *s.Node(id) // 面板编辑弹窗拿到的是这份
	stale := old
	stale.Name = "改名了"

	// 模拟编辑期间又来了一次心跳
	beat(s, id, 3*g1)

	if err := s.UpdateNode(stale); err != nil {
		t.Fatal(err)
	}
	got := *s.Node(id)
	if got.Name != "改名了" {
		t.Fatalf("名称没改上")
	}
	if got.UsedBytes != 2*g1 {
		t.Fatalf("编辑不应回退用量，实际 %d 期望 %d", got.UsedBytes, 2*g1)
	}
	if got.AgentStamp == "" {
		t.Fatalf("编辑不应清掉构建标识")
	}
}

// 删除节点再加回来，用量要接着算，不能从 0 重来。
// 起点存在节点自己身上（/var/lib/relay/nic.state 第三行），心跳带上来。
func TestReAddNodeKeepsUsage(t *testing.T) {
	s, id := newTestStore(t)
	n := s.Node(id)
	const start = int64(50 << 30)  // 本周期起点 50 GiB
	const now1 = int64(100 << 30)  // 当前累计 100 GiB

	// 先跑两跳把账立起来
	s.AcceptBeat(Beat{NodeID: id, NicAcc: now1, CycleStart: start})
	if got := s.Node(id); got.UsedBytes != now1-start {
		t.Fatalf("首跳用量应 %d，实际 %d", now1-start, got.UsedBytes)
	}

	// 删掉
	if err := s.DeleteNode(id); err != nil {
		t.Fatal(err)
	}

	// 用同一个 IP 重新加回来
	n2, err := s.CreateNode(Node{GroupID: n.GroupID, Name: n.Name, IP: "9.9.9.9", Token: "tok2"})
	if err != nil {
		t.Fatal(err)
	}
	const now2 = int64(120 << 30) // 又跑了 20 GiB
	s.AcceptBeat(Beat{NodeID: n2.ID, NicAcc: now2, CycleStart: start})

	got := s.Node(n2.ID)
	if want := now2 - start; got.UsedBytes != want {
		t.Fatalf("重新添加后用量应接着算 %d，实际 %d（归零了）", want, got.UsedBytes)
	}
}

// 全新节点（节点头脑空空，没存过起点）：第一跳只对齐，不算用量
func TestFreshNodeAlignsFirstBeat(t *testing.T) {
	s, id := newTestStore(t)
	const acc = int64(5 << 30)

	s.AcceptBeat(Beat{NodeID: id, NicAcc: acc})
	if got := s.Node(id); got.UsedBytes != 0 || got.CycleStartNic != acc {
		t.Fatalf("首跳应对齐到 %d 且用量 0，实际 start=%d used=%d", acc, got.CycleStartNic, got.UsedBytes)
	}

	// 节点收到起点后下一跳带回来，用量就该从这算
	const acc2 = int64(6 << 30)
	s.AcceptBeat(Beat{NodeID: id, NicAcc: acc2, CycleStart: acc})
	if got := s.Node(id); got.UsedBytes != acc2-acc {
		t.Fatalf("第二跳用量应 %d，实际 %d", acc2-acc, got.UsedBytes)
	}
}

// 周期重置后要给节点一个「重置」信号，让它把自己的起点推到当前
func TestResetTellsNodeToReset(t *testing.T) {
	s, id := newTestStore(t)
	const acc = int64(80 << 30)
	s.AcceptBeat(Beat{NodeID: id, NicAcc: acc, CycleStart: 10 << 30})

	s.ResetNodeCycle(id)
	_, reset := s.AcceptBeat(Beat{NodeID: id, NicAcc: acc, CycleStart: 10 << 30})
	if !reset {
		t.Fatal("重置后应下发 reset_cycle 信号")
	}
	if got := s.Node(id); got.UsedBytes != 0 {
		t.Fatalf("重置后用量应 0，实际 %d", got.UsedBytes)
	}
	// 信号只发一次
	if _, again := s.AcceptBeat(Beat{NodeID: id, NicAcc: acc, CycleStart: 10 << 30}); again {
		t.Fatal("reset 信号不应重复下发")
	}
}

// 节点自己报用量时，面板直接存，不再拿两个原始值去减
func TestNodeReportedUsageWins(t *testing.T) {
	s, id := newTestStore(t)
	used := int64(42 << 30)
	s.AcceptBeat(Beat{NodeID: id, NicAcc: 100 << 30, NicRx: 60 << 30, NicTx: 40 << 30, Used: &used})
	if got := s.Node(id); got.UsedBytes != used {
		t.Fatalf("应直接采信节点报的用量 %d，实际 %d", used, got.UsedBytes)
	}

	// 删了重加：新记录第一次心跳就拿到真实用量，不会归零
	if err := s.DeleteNode(id); err != nil {
		t.Fatal(err)
	}
	n2, err := s.CreateNode(Node{GroupID: 1, Name: "x", IP: "9.9.9.9", Token: "t2"})
	if err != nil {
		t.Fatal(err)
	}
	used2 := int64(50 << 30)
	s.AcceptBeat(Beat{NodeID: n2.ID, NicAcc: 110 << 30, Used: &used2})
	if got := s.Node(n2.ID); got.UsedBytes != used2 {
		t.Fatalf("重新添加后应接上 %d，实际 %d", used2, got.UsedBytes)
	}
}

// 清零要真的传到节点上。
//
// 账本挪到节点之后（节点自己报 used_bytes），面板只是存数的那一头：
// 人工清零只改面板的值，节点下一跳又把自己那一份旧账报回来，
// 界面上就成了「清完两秒又变回去」。信号必须走 reset_cycle 发下去。
//
// 判定「节点采纳了没有」只能看它报的 used 掉没掉——节点端的 beat 里
// cycle_start 从来没填过，永远是 0，拿它判会永远判不成立，用量被钉死在 0。
func TestResetCycleReachesNodeReportedPath(t *testing.T) {
	s, id := newTestStore(t)
	const G = int64(1024 * 1024 * 1024)

	// 节点上报时 cycle_start 恒为 0，跟真实节点一致
	beat := func(usedGB int64) (bool, int64) {
		used := usedGB * G
		_, reset := s.AcceptBeat(Beat{
			NodeID: id, NicAcc: 190 * G, Used: &used, NicRx: 90 * G, NicTx: 100 * G,
			CycleStart: 0, Version: 1,
		})
		return reset, s.Node(id).UsedBytes
	}

	if reset, used := beat(190); reset || used != 190*G {
		t.Fatalf("普通心跳不该要求重置，实际 reset=%v used=%dG", reset, used/G)
	}

	s.ResetNodeCycle(id)
	if got := s.Node(id).UsedBytes; got != 0 {
		t.Fatalf("清零后面板应显示 0，实际 %d", got/G)
	}

	// 节点还没收到信号，仍报 190G —— 这一跳不能采信
	if reset, used := beat(190); !reset || used != 0 {
		t.Fatalf("应发信号且面板保持 0，实际 reset=%v used=%dG", reset, used/G)
	}
	// 响应丢了：下一跳继续发
	if reset, used := beat(190); !reset || used != 0 {
		t.Fatalf("信号要一直发到数掉下来，实际 reset=%v used=%dG", reset, used/G)
	}

	// 节点采纳后自己从 0 开始报
	if reset, used := beat(0); reset || used != 0 {
		t.Fatalf("数掉下来就该认账，实际 reset=%v used=%dG", reset, used/G)
	}
	// 之后正常累加
	if reset, used := beat(3); reset || used != 3*G {
		t.Fatalf("清零后应能正常累加，实际 reset=%v used=%dG", reset, used/G)
	}
}

// 信号一直送不到：两分钟后认账，不能永久钉在 0
func TestResetGivesUpAfterTimeout(t *testing.T) {
	s, id := newTestStore(t)
	const G = int64(1024 * 1024 * 1024)

	used := 190 * G
	s.AcceptBeat(Beat{NodeID: id, NicAcc: 190 * G, Used: &used, NicRx: 90 * G, NicTx: 100 * G, Version: 1})
	s.ResetNodeCycle(id)

	old := resetGiveUp
	resetGiveUp = -1 // 假装早就超时了
	defer func() { resetGiveUp = old }()

	// 节点一次都没重置成功，照旧报 190G
	_, reset := s.AcceptBeat(Beat{
		NodeID: id, NicAcc: 190 * G, Used: &used, NicRx: 90 * G, NicTx: 100 * G, Version: 1,
	})
	if reset {
		t.Fatal("超时之后不该再发信号")
	}
	if got := s.Node(id).UsedBytes; got != used {
		t.Fatalf("超时后应采信节点报的数，实际 %dG", got/G)
	}
	if s.Node(id).CycleStartPending {
		t.Fatal("超时后应清掉 pending")
	}
}

// 上一版留下的死锁：pending 但没有 reset_at，更新后必须自己爬出来
func TestStuckResetRecoversOnUpgrade(t *testing.T) {
	s, id := newTestStore(t)
	const G = int64(1024 * 1024 * 1024)

	used := 190 * G
	s.AcceptBeat(Beat{NodeID: id, NicAcc: 190 * G, Used: &used, NicRx: 90 * G, NicTx: 100 * G, Version: 1})

	// 造出「旧版本卡住」的状态：置了 pending，但没有 ResetFrom/ResetAt
	n := *s.Node(id)
	n.CycleStartPending = true
	n.ResetFrom = 0
	n.ResetAt = 0
	n.UsedBytes = 0
	if err := s.UpdateNode(n); err != nil {
		t.Fatal(err)
	}

	zero := int64(0)
	_, reset := s.AcceptBeat(Beat{
		NodeID: id, NicAcc: 190 * G, Used: &zero, NicRx: 90 * G, NicTx: 100 * G, Version: 1,
	})
	if reset {
		t.Fatal("卡住的状态更新后不该再发信号")
	}
	if s.Node(id).CycleStartPending {
		t.Fatal("卡住的状态应被清掉，否则用量永远停在 0")
	}
}
