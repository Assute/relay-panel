// language: Go 1.23, file: internal/node/nicsample.go
// 网卡流量采样。口径与商家后台一致（商家读的就是这个计数器）。
package node

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NicCounters 读 /proc/net/dev，返回指定网卡的累计接收/发送字节。
func NicCounters(iface string) (rx, tx uint64, err error) {
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		if strings.TrimSpace(line[:i]) != iface {
			continue
		}
		flds := strings.Fields(line[i+1:])
		if len(flds) < 9 {
			return 0, 0, os.ErrInvalid
		}
		rx, _ = strconv.ParseUint(flds[0], 10, 64) // 第 1 列 rx_bytes
		tx, _ = strconv.ParseUint(flds[8], 10, 64) // 第 9 列 tx_bytes
		return rx, tx, nil
	}
	return 0, 0, os.ErrNotExist
}

// ListIfaces 列出所有网卡名（首次配错网卡时方便排查）
func ListIfaces() []string {
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		name := strings.TrimSpace(line[:i])
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

// NicMeter 把"重启会归零的绝对值"转成"跨重启单调递增的累计值"。
type NicMeter struct {
	mu    sync.Mutex
	iface string
	mode  string // tx | rx | both

	// 出站/入站分开累计，都是装机以来单调递增。
	// 不再存「按口径算好的一个数」——那个数换口径就得清零，
	// 现在两路都在，改口径只是换一下用哪一路。
	accRx, accTx uint64
	// 本周期起点，同样分两路。面板要求重置时推到当前。
	startRx, startTx uint64

	baseRx, baseTx uint64 // 上一次采样的原始计数器
	ready          bool   // 基准是否已对齐；换网卡后置 false

	state string

	// legacyTotal 老格式 state 里那个无法拆分的总量。
	// 只在「读完旧文件」到「第一次真实采样」之间生效，
	// 那会儿以及口径都按总量算，避免升级当天就把用量弄归零。
	// 采样一次后按当时口径分配到两路，之后都是精确值。
	legacyTotal uint64
	legacyStart uint64
	legacy      bool

	// 实时速率用：上一次的原始计数器值和采样时刻。
	lastRx, lastTx uint64
	lastAt         time.Time
	rxBps, txBps   int64

}


// PickBusiestIface 挑当前流量最大的非回环网卡。
// 网卡命名各发行版不同（eth0 / ens5 / enp0s3 / venet0），
// 面板里填错的代价是流量完全不统计，所以给个自动兜底。
func PickBusiestIface() string {
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return ""
	}
	defer f.Close()

	var best string
	var maxBytes uint64
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue
		}
		name := strings.TrimSpace(line[:i])
		if name == "" || name == "lo" {
			continue
		}
		flds := strings.Fields(line[i+1:])
		if len(flds) < 9 {
			continue
		}
		rx, _ := strconv.ParseUint(flds[0], 10, 64)
		tx, _ := strconv.ParseUint(flds[8], 10, 64)
		if sum := rx + tx; sum > maxBytes {
			maxBytes, best = sum, name
		}
	}
	return best
}

func NewNicMeter(iface, mode, stateDir string) *NicMeter {
	if mode == "" {
		mode = "both"
	}
	if iface == "" {
		iface = "eth0"
	}
	return &NicMeter{
		iface: iface,
		mode:  mode,
		state: stateDir + "/nic.state",
	}
}

func (n *NicMeter) SetIface(iface, mode string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if iface != "" && iface != n.iface {
		n.iface = iface
		// 换网卡：计数器换了，基准重新对齐；但累计和起点都留着，
		// 新网卡的增量接在旧累计上面。
		n.baseRx, n.baseTx = 0, 0
		n.ready = false
		n.lastAt = time.Time{}
		n.lastRx, n.lastTx = 0, 0
		n.rxBps, n.txBps = 0, 0
	}
	// 改计费口径不动任何累计值。
	// 两路原始量都在，口径只是决定用哪一路、或者两路相加。
	if mode != "" {
		n.mode = mode
	}
}


func (n *NicMeter) Iface() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.iface
}

// Mode 返回当前计费口径（both / tx / rx），空表示还没确定
func (n *NicMeter) Mode() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.mode
}

// Acc 返回本进程累计的字节数，也就是落盘的那个值。
// Acc 按当前口径返回装机以来的累计字节数。
func (n *NicMeter) Acc() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.accLocked()
}

func (n *NicMeter) accLocked() uint64 {
	if n.legacy {
		return n.legacyTotal
	}
	switch n.mode {
	case "tx":
		return n.accTx
	case "rx":
		return n.accRx
	default:
		return n.accRx + n.accTx
	}
}

// Used 本周期用量（按当前口径）。面板直接存这个数，
// 不再拿两个原始值去减。换口径时起点跟着换，所以不丢量。
func (n *NicMeter) Used() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.legacy {
		if n.legacyTotal >= n.legacyStart {
			return n.legacyTotal - n.legacyStart
		}
		return n.legacyTotal
	}
	var used uint64
	if n.accRx >= n.startRx {
		used += n.accRx - n.startRx
	} else {
		used += n.accRx
	}
	if n.accTx >= n.startTx {
		used += n.accTx - n.startTx
	} else {
		used += n.accTx
	}
	switch n.mode {
	case "tx":
		if n.accTx >= n.startTx {
			return n.accTx - n.startTx
		}
		return n.accTx
	case "rx":
		if n.accRx >= n.startRx {
			return n.accRx - n.startRx
		}
		return n.accRx
	default:
		return used
	}
}

// CycleStart 本周期起点（两路相加）。旧接口还在用，保留。
func (n *NicMeter) CycleStart() int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return int64(n.startRx + n.startTx)
}

// ResetCycle 把本周期起点推到当前累计值。周期重置用。
func (n *NicMeter) ResetCycle() {
	n.mu.Lock()
	if n.legacy {
		n.legacyStart = n.legacyTotal
	} else {
		n.startRx, n.startTx = n.accRx, n.accTx
	}
	n.mu.Unlock()
	_ = n.Persist()
}

// Counters 返回两路原始累计，用来在面板上跟 /proc/net/dev 对账。
func (n *NicMeter) Counters() (rx, tx uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.legacy {
		if n.mode == "tx" {
			return 0, n.legacyTotal
		}
		if n.mode == "rx" {
			return n.legacyTotal, 0
		}
		return n.legacyTotal / 2, n.legacyTotal / 2
	}
	return n.accRx, n.accTx
}

// Sample 采一次，返回当前口径的累计字节数。
func (n *NicMeter) Sample() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()

	rx, tx, err := NicCounters(n.iface)
	if err != nil {
		return n.accLocked()
	}
	n.updateRate(rx, tx)

	if !n.ready {
		n.baseRx, n.baseTx = rx, tx
		n.ready = true
		n.migrateLegacyLocked()
		return n.accLocked()
	}

	n.accRx += deltaU64(n.baseRx, rx)
	n.accTx += deltaU64(n.baseTx, tx)
	n.baseRx, n.baseTx = rx, tx
	return n.accLocked()
}

func deltaU64(prev, cur uint64) uint64 {
	if cur >= prev {
		return cur - prev
	}
	return cur // 计数器归零过（重启网卡 / 重启机器）
}

// updateRate 用两次采样的差值算实时速率（字节/秒）。
// 调用方已持 n.mu。
func (n *NicMeter) updateRate(rx, tx uint64) {
	now := time.Now()
	if !n.lastAt.IsZero() {
		if d := now.Sub(n.lastAt).Seconds(); d >= 0.5 {
			n.rxBps = rateOf(rx, n.lastRx, d)
			n.txBps = rateOf(tx, n.lastTx, d)
		}
	}
	n.lastRx, n.lastTx, n.lastAt = rx, tx, now
}

func rateOf(cur, prev uint64, seconds float64) int64 {
	if cur < prev {
		return 0 // 计数器归零 / 换网卡
	}
	return int64(float64(cur-prev) / seconds)
}

// Rates 返回上一次采样算出的实时速率，字节/秒。
func (n *NicMeter) Rates() (rxBps, txBps int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.rxBps, n.txBps
}

// Restore 从磁盘恢复。新格式存出站/入站两路累计和起点；
// 老格式（按口径算好的一个数）只能当成「无法拆分的总量」夹着，
// 集中在 both 口径下继续用；一旦切到单口径就从当前重开。
func (n *NicMeter) Restore() {
	b, err := os.ReadFile(n.state)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	get := func(i int) (uint64, bool) {
		if i >= len(lines) {
			return 0, false
		}
		v, err := strconv.ParseUint(strings.TrimSpace(lines[i]), 10, 64)
		return v, err == nil
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	n.ready = false

	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "v3" {
		if v, ok := get(1); ok {
			n.accRx = v
		}
		if v, ok := get(2); ok {
			n.accTx = v
		}
		if v, ok := get(3); ok {
			n.startRx = v
		}
		if v, ok := get(4); ok {
			n.startTx = v
		}
		if len(lines) > 5 {
			n.mode = strings.TrimSpace(lines[5])
		}
		return
	}

	total, ok := get(0)
	if !ok {
		return
	}
	n.mode = ""
	if len(lines) > 1 {
		n.mode = strings.TrimSpace(lines[1])
	}
	n.legacyTotal = total
	n.legacy = true
	if v, ok := get(2); ok {
		n.legacyStart = v
	}
}

// migrateLegacyLocked 把老格式的模糊总量按当前口径分配到两路。
// 之所以拖到第一次采样才做：那时面板下发的口径已经到位，
// 知道该把这个数归到哪一路。双向口径分不出来，两路各一半。
func (n *NicMeter) migrateLegacyLocked() {
	if !n.legacy {
		return
	}
	switch n.mode {
	case "tx":
		n.accTx, n.startTx = n.legacyTotal, n.legacyStart
	case "rx":
		n.accRx, n.startRx = n.legacyTotal, n.legacyStart
	default:
		n.accRx, n.accTx = n.legacyTotal/2, n.legacyTotal/2
		n.startRx, n.startTx = n.legacyStart/2, n.legacyStart/2
	}
	n.legacy = false
}

// Persist 落盘。格式：v3 / accRx / accTx / startRx / startTx / mode。
// 两路分开存的意义：换口径时不用清零，用哪一路取哪一路。
func (n *NicMeter) Persist() error {
	n.mu.Lock()
	path := n.state
	mode := n.mode
	legacy, ltotal, lstart := n.legacy, n.legacyTotal, n.legacyStart
	body := strings.Join([]string{
		"v3",
		strconv.FormatUint(n.accRx, 10),
		strconv.FormatUint(n.accTx, 10),
		strconv.FormatUint(n.startRx, 10),
		strconv.FormatUint(n.startTx, 10),
		mode,
	}, "\n")
	n.mu.Unlock()

	if legacy {
		// 还没采样过：保持老格式，不把历史弄丢
		body = strconv.FormatUint(ltotal, 10) + "\n" + mode + "\n" + strconv.FormatUint(lstart, 10)
	}

	_ = os.MkdirAll(dirOf(path), 0o755)
	return os.WriteFile(path, []byte(body), 0o600)
}

func dirOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i > 0 {
		return p[:i]
	}
	return "."
}
