// language: Go 1.23, file: internal/panel/store.go
// 面板状态存储：全内存 + JSON 文件落盘。几百节点量级足够，
// 备份就是 cp 一份 data.json。
package panel

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	StatusPending   = "pending"   // 已建，从未连上
	StatusOnline    = "online"    // 在线且是当前节点
	StatusStandby   = "standby"   // 在线但不是当前节点（串行待命）
	StatusDraining  = "draining"  // 刚被切走，存量连接还在跑
	StatusExhausted = "exhausted" // 本周期配额用完
	StatusDead      = "dead"      // 探活失败
	StatusDisabled  = "disabled"  // 人工停用
	// StatusUnreachable 节点自检发现上游不通，已被切走。
	// 和 dead 的区别：dead 是「面板连不上它」，认由心跳/探活恢复；
	// unreachable 是「它自己连不上上游」，必须人工点「恢复」才重新参与调度，
	// 否则它每分钟都会再报一次不通，切来切去没完。
	StatusUnreachable = "unreachable"
	// StatusPoweredOff 用量到了关机额度，已被面板登上去 poweroff。
	// 和 exhausted 的区别：exhausted 只是「这台不用了」，机器还活着；
	// poweredoff 是机器已经断电，只有周期重置或人工开机才能回来。
	StatusPoweredOff = "poweredoff"
)

type Group struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Remark      string `json:"remark"`

	// SwitchBytes / ShutdownBytes 建节点时的默认额度（字节）。
	// 分组里填的就是「以后新加的节点一开始用多少」，不是这个组的总量。
	SwitchBytes   int64 `json:"switch_bytes"`
	ShutdownBytes int64 `json:"shutdown_bytes"`
	// BillMode 建节点 / 添加服务器时的默认计费口径：tx 出站 / rx 入站 / both 双向。
	BillMode  string `json:"bill_mode"`
	ProbePort int    `json:"probe_port"` // 探活端口

	// ProbeTarget 分组级的连通性探测目标（host:port），该组所有节点默认探这个。
	// 填一个境内地址就能当「IP 是否被墙」的探针：被封的 IP 到境内通常双向不通。
	// 节点自己填了就以节点的为准。
	ProbeTarget string `json:"probe_target"`

	DNSProvider string `json:"dns_provider"`
	DNSZone     string `json:"dns_zone"`
	DNSName     string `json:"dns_name"`
	DNSRecordID string `json:"dns_record_id"`
	DNSTTL      int    `json:"dns_ttl"`

	CurrentNode int64 `json:"current_node"`
	LastSwitch  int64 `json:"last_switch"`
	// 手动切到某台后，这段时间内不自动切走。
	// 否则用户刚点「切到这台」，30 秒后被调度器又切回去，很蠢。
	ManualLockUntil int64 `json:"manual_lock_until"`
	ResetDay        int   `json:"reset_day"`

	// LowNodes 「可用节点只剩两台」的告警已经发过了。
	// 恢复到三台以上才复位，避免每 30 秒巡检都重复报同一条。
	LowNodes bool `json:"low_nodes"`
	// NoUsable 「这个分组现在没得可切」的告警已经发过了。
	// 这类条件会一直成立到有人加节点或修好机器，只报一次；
	// 重新切成功一台才算解除。
	NoUsable bool `json:"no_usable"`

	CreatedAt int64 `json:"created_at"`
}

type Node struct {
	ID      int64  `json:"id"`
	GroupID int64  `json:"group_id"`
	Name    string `json:"name"`
	IP      string `json:"ip"`
	Iface   string `json:"iface"`
	BillMode string `json:"bill_mode"` // tx | rx | both

	// Role 旧字段：早期版本区分入口机/出口机，现在统一为转发节点。
	// 保留字段只为旧数据能继续解析，新节点一律写 "node"。
	Role    string `json:"role"`
	Forward bool   `json:"forward"` // 本机是否跑转发器

	// QuotaBytes 切换额度：用量到这个数就把域名切到下一台。0 = 不限量。
	// 这就是「这台机器还能跑多少」，按商家给的上限留点余量填。
	QuotaBytes int64 `json:"quota_bytes"`
	// ShutdownBytes 关机额度：用量到这个数就把这台机器直接断电。0 = 用默认（189GB）。
	// 切换只改 DNS，旧机器上的 relay-node 照跑，存量长连接不认 DNS，
	// 拦不住最后那几 GB —— 只有关机拦得住。
	ShutdownBytes int64 `json:"shutdown_bytes"`
	// ResetFrom 点清零那一刻的用量。节点真把起点推上去之后，它报上来的
	// used 一定比这个数小——节点端不上报周期起点（beat 里那个字段从来没填过），
	// 判断信号送到没有只能看数掉没掉。
	ResetFrom int64 `json:"reset_from,omitempty"`
	// ResetAt 发起清零的时间。信号最多重发两分钟就认账：
	// 否则一个一直送不到的响应能把这台节点的计数永久钉在 0。
	ResetAt int64 `json:"reset_at,omitempty"`
	// PoweroffAt 已执行关机的时间戳。0 = 没关过。
	// 关过就不再重复发命令：机器断电后心跳停了，用量冻在额度上，
	// 每 30 秒巡检都会再次命中这条线。
	PoweroffAt int64 `json:"poweroff_at,omitempty"`

	UsedBytes     int64 `json:"used_bytes"`      // 本周期已用 = NicReported - CycleStartNic
	CycleStartNic int64 `json:"cycle_start_nic"` // 周期起点的网卡累计值
	NicReported   int64 `json:"nic_reported"`    // Agent 上报的网卡累计（单调）
	RelayReported int64 `json:"relay_reported"`  // Agent 上报的转发累计（单调）

	// AccountMigrated 该节点是否已切到「绝对量账本」（见 AcceptBeat）。
	// 旧版本用增量累加，升级后第一次心跳靠它决定要不要反推周期起点。
	AccountMigrated bool `json:"account_migrated"`
	// NeedAlign 下一次心跳只对齐起点、不计用量。
	// 换网卡或改计费口径后节点端换了计数器，新计数器的当前值不能算成本周期用量。
	NeedAlign bool `json:"need_align"`
	// CycleStartPending 面板要求把新起点告诉节点，下一跳带上去就清掉。
	// 和 NeedAlign 的区别：NeedAlign 是「把当前计数器当起点」，
	// Pending 是「用我给的这个数当起点」。
	CycleStartPending bool `json:"cycle_start_pending"`
	// AgentStamp 节点端二进制标识，面板上直接能看到节点跑的是哪个构建，
	// 不用登机器看 journalctl。
	AgentStamp string `json:"agent_stamp"`

	// 心跳带回来的实时观测值，只用于展示，不参与计费。
	RxBps   int64 `json:"rx_bps"` // 下行，字节/秒
	TxBps   int64 `json:"tx_bps"` // 上行，字节/秒
	CPUPct  int   `json:"cpu_pct"`
	MemPct  int   `json:"mem_pct"`
	DiskPct int   `json:"disk_pct"`
	// FirstSeen 第一次心跳的时间，面板上的「在线 X 天」按它算
	FirstSeen int64 `json:"first_seen"`

	// 上游连通性：节点自己拨 TCP 得到的结果，面板据此判断它还能不能干活。
	// ProbeTargetCustom 人工指定的探测目标（host:port）。
	// 留空时用该分组第一条启用线路的上游——那才是这个节点真正要转发到的地方。
	ProbeTargetCustom string `json:"probe_target_custom"`
	ProbeTarget       string `json:"probe_target"` // host:port，空表示没配置
	ProbeOK     bool   `json:"probe_ok"`
	ProbeDone   bool   `json:"probe_done"` // 节点是否已经出过结果
	ProbeFails  int    `json:"probe_fails"` // 连续失败次数，成功即归零
	// ProbeOKs 「待恢复」期间连续探测成功的次数。够数就自动放回来，
	// 不用人手点。单次通不放行——临界状态放行会变成来回切。
	ProbeOKs int `json:"probe_oks"`
	ProbeAt     int64  `json:"probe_at"`
	ProbeRTT    int64  `json:"probe_rtt_ms"`
	ProbeErr    string `json:"probe_err"`
	// Unreachable 已被判定上游不通并切走，等人工恢复。
	Unreachable bool `json:"unreachable"`

	SortOrder int    `json:"sort_order"`
	Status    string `json:"status"`

	// IsBackup 备用节点：只有所有主用节点都不可用时才轮得到它
	IsBackup bool `json:"is_backup"`
	// RTT 面板到该节点的 TCP 握手耗时（毫秒），-1 = 不可达
	RTT       int   `json:"rtt"`

	// RuleStats 每条转发规则的实时速率，由 2 秒快通道带上来。
	// 不落盘：它是瞬时观测值，写进 data.json 只会把文件撞大而且没用。
	RuleStats []RuleStat `json:"-"`
	LastProbe int64 `json:"last_probe"`

	// CredID 这台机器的 SSH 凭据主键。
	// 不能只靠 IP 查：换了 IP 就找不到密码了。
	CredID      int64  `json:"cred_id,omitempty"`
	Token       string `json:"token"`        // 一次性，注册后作废
	SessionKey  string `json:"session_key"`  // 注册后换发的长期凭证
	Fingerprint string `json:"fingerprint"`

	ConfigVersion int64 `json:"config_version"`
	LastSeen      int64 `json:"last_seen"`
	LastCycleAt   int64 `json:"last_cycle_at"`
	CreatedAt     int64 `json:"created_at"`
}

type Rule struct {
	ID         int64  `json:"id"`
	GroupID    int64  `json:"group_id"`
	Name       string `json:"name"`        // 备注名，批量导入导出时带上
	ListenPort int    `json:"listen_port"` // 节点上的监听端口
	TargetHost string `json:"target_host"` // 转发目标，所有节点共用同一份
	TargetPort int    `json:"target_port"`
	Protocol   string `json:"protocol"`
	Enabled    bool   `json:"enabled"`
	// 旧字段，保留仅为兼容历史数据，不再使用
	ExitPort int `json:"exit_port,omitempty"`
}

const (
	RoleEntry = "entry" // 旧值，兼容
	RoleExit  = "exit"  // 旧值，兼容
)

type Event struct {
	ID       int64  `json:"id"`
	GroupID  int64  `json:"group_id"`
	FromNode int64  `json:"from_node"`
	ToNode   int64  `json:"to_node"`
	Reason   string `json:"reason"`
	At       int64  `json:"at"`
}

type Alert struct {
	ID      int64  `json:"id"`
	GroupID int64  `json:"group_id"`
	NodeID  int64  `json:"node_id"`
	Level   string `json:"level"`
	Message string `json:"message"`
	Acked   bool   `json:"acked"`
	At      int64  `json:"at"`
}

type User struct {
	Username  string `json:"username"`
	PassHash  string `json:"pass_hash"`
	CreatedAt int64  `json:"created_at"`
}

type Ball struct {
	Users  []User  `json:"users"`
	Groups []Group `json:"groups"`
	Nodes  []Node  `json:"nodes"`
	Rules  []Rule  `json:"rules"`
	Events []Event `json:"events"`
	Alerts []Alert `json:"alerts"`
	// Creds 每台服务器一条：各存各的密码和指纹。
	Creds []Cred `json:"creds"`
	Seq   int64  `json:"seq"`
}

// Cred 一台可以被面板远程安装的服务器凭据。
//
// 密码是明文存的（data.json 权限 0600）——面板要能重复登录就必须拿到原文。
// 这份文件本来就是面板的最高权限，谁读到它谁就能改面板，加密也只是防一眼看，
// 所以不做假安全：写清楚，靠文件权限和机器权限兜。
type Cred struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	IP       string `json:"ip"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	// HostKey 首次连接时记下的主机指纹。之后指纹变了就拒绝连接，
	// 防止中途被换成另一台机器把密码骗走。
	HostKey string `json:"host_key"`
	// GroupID 这台服务器属于哪个分组。密码按分组各记各的：
	// 「密码栏留空先用上次填的」只在同一组里找，不串到别的组。
	GroupID int64 `json:"group_id"`
	UsedAt  int64 `json:"used_at"`
}

type Store struct {
	mu   sync.RWMutex
	path string
	db   Ball
	// onAlert 记完告警后回调，用来推企业微信。
	// 只在锁外调用，回调里可以安全地再查 store。
	onAlert func(Alert)

	// lastAlert 同一条告警上次落库的时间，用来去重。
	//
	// 只放内存：重启之后重新报一遍是合理的（重启本身值得知道）。
	// 不能用「扫最近 N 条 db.Alerts」那种做法——巡检一轮可能同时产出
	// 好几条不同的告警，重复的那条早被挤出窗口了，去重形同虚设，
	// 于是「分组内没有可用节点」这种条件告警会一轮一条地刷屏。
	lastAlert map[string]int64
}

// SetAlertHook 设置告警回调。传 nil 表示不推送。
func (s *Store) SetAlertHook(fn func(Alert)) {
	s.mu.Lock()
	s.onAlert = fn
	s.mu.Unlock()
}

func OpenStore(path string) (*Store, error) {
	s := &Store{path: path}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &s.db); err != nil {
			return nil, err
		}
		changed := s.migrateCreds(b)
		// 老分组没有默认计费口径：补成 tx，免得界面上空着
		for i := range s.db.Groups {
			if s.db.Groups[i].BillMode == "" {
				s.db.Groups[i].BillMode = "tx"
				changed = true
			}
		}
		if changed {
			// 迁移完立刻落盘：不留旧结构在文件里，也免得每次启动重算一遍
			s.mu.Lock()
			err := s.save()
			s.mu.Unlock()
			if err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}

// migrateCreds 处理两种历史数据：
//
//  1. 「一份密码全服务器共用」时代：creds 里的记录没有 ip，另有一张
//     host_keys: {ip: 指纹}。展开成每台一条——每台的密码先沿用那份全局密码，
//     以后哪台改了只动那一台；指纹取 host_keys，名字取节点名。
//  2. 更早的「按台存但没有分组」：凭据没有 group_id，用节点 IP 反查它
//     属于哪个分组补上，这样分组的「上次密码」才找得对。
//
// 本来就是最新结构的数据不动。返回是否改动过（改了就落盘）。
func (s *Store) migrateCreds(raw []byte) bool {
	var old struct {
		Creds    []Cred            `json:"creds"`
		HostKeys map[string]string `json:"host_keys"`
		Nodes    []struct {
			Name    string `json:"name"`
			IP      string `json:"ip"`
			GroupID int64  `json:"group_id"`
		} `json:"nodes"`
	}
	if json.Unmarshal(raw, &old) != nil {
		return false
	}
	changed := false

	global := false
	for _, c := range s.db.Creds {
		if c.IP == "" {
			global = true
		}
	}
	if global || len(old.HostKeys) > 0 {
		// 模板：最后用过的那条全局密码
		var tpl *Cred
		for i := range s.db.Creds {
			c := &s.db.Creds[i]
			if c.IP == "" && c.Password != "" {
				if tpl == nil || c.UsedAt >= tpl.UsedAt {
					tpl = c
				}
			}
		}

		// 节点 IP -> 分组，用来给展开出来的凭据找对分组
		grpOf := map[string]int64{}
		for _, n := range old.Nodes {
			if n.IP != "" {
				if _, seen := grpOf[n.IP]; !seen {
					grpOf[n.IP] = n.GroupID
				}
			}
		}

		out := make([]Cred, 0, len(s.db.Creds)+len(old.HostKeys)+len(old.Nodes))
		seen := map[string]bool{}
		for _, c := range s.db.Creds {
			if c.IP == "" {
				continue
			}
			if c.GroupID == 0 {
				if gid, ok := grpOf[c.IP]; ok {
					c.GroupID = gid
				}
			}
			out = append(out, c)
			seen[c.IP] = true
		}
		if tpl != nil {
			add := func(ip, name, hk string) {
				if ip == "" || seen[ip] {
					return
				}
				seen[ip] = true
				if name == "" {
					name = ip
				}
				out = append(out, Cred{
					ID: s.nextID(), Name: name, IP: ip,
					Port: tpl.Port, User: tpl.User, Password: tpl.Password,
					HostKey: hk, GroupID: grpOf[ip], UsedAt: tpl.UsedAt,
				})
			}
			for _, n := range old.Nodes {
				if n.IP == "" {
					continue
				}
				add(n.IP, n.Name, old.HostKeys[n.IP])
			}
			for ip, hk := range old.HostKeys {
				add(ip, "", hk)
			}
		}
		s.db.Creds = out
		changed = true
	}

	// 老的按台凭据没有分组：用节点 IP 反查补上
	if len(s.db.Creds) > 0 {
		grpOf := map[string]int64{}
		for _, n := range s.db.Nodes {
			if n.IP != "" {
				if _, ok := grpOf[n.IP]; !ok {
					grpOf[n.IP] = n.GroupID
				}
			}
		}
		for i := range s.db.Creds {
			if s.db.Creds[i].GroupID != 0 {
				continue
			}
			if gid, ok := grpOf[s.db.Creds[i].IP]; ok && gid != 0 {
				s.db.Creds[i].GroupID = gid
				changed = true
			}
		}
	}
	return changed
}

// save 调用方必须已持锁
func (s *Store) save() error {
	b, err := json.MarshalIndent(&s.db, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) nextID() int64 {
	s.db.Seq++
	return s.db.Seq
}

// ---------- 读 ----------

func (s *Store) Groups() []Group {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Group, len(s.db.Groups))
	copy(out, s.db.Groups)
	return out
}

func (s *Store) Group(id int64) *Group {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.db.Groups {
		if s.db.Groups[i].ID == id {
			g := s.db.Groups[i]
			return &g
		}
	}
	return nil
}

func (s *Store) Nodes(groupID int64) []Node {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Node, 0)
	for _, n := range s.db.Nodes {
		if n.GroupID == groupID {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SortOrder < out[j].SortOrder })
	return out
}

func (s *Store) AllNodes() []Node {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Node, len(s.db.Nodes))
	copy(out, s.db.Nodes)
	return out
}

// Exits 返回该分组下所有转发节点，按 sort_order 升序。
// 名称沿用 exit 是为了少改调用方；语义现在是「可轮换的转发节点」。
func (s *Store) Exits(groupID int64) []Node {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Node, 0)
	for _, n := range s.db.Nodes {
		if n.GroupID != groupID {
			continue
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SortOrder < out[j].SortOrder })
	return out
}

// Entries 已废弃：现在所有节点都是转发节点，没有入口/出口之分。
func (s *Store) Entries(groupID int64) []Node { return nil }

func (s *Store) Node(id int64) *Node {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID == id {
			n := s.db.Nodes[i]
			return &n
		}
	}
	return nil
}

func (s *Store) CurrentNode(groupID int64) *Node {
	g := s.Group(groupID)
	if g == nil || g.CurrentNode == 0 {
		return nil
	}
	return s.Node(g.CurrentNode)
}

func (s *Store) Rules(groupID int64) []Rule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Rule, 0)
	for _, r := range s.db.Rules {
		if r.GroupID == groupID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ListenPort < out[j].ListenPort })
	return out
}

func (s *Store) Rule(id int64) *Rule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.db.Rules {
		if s.db.Rules[i].ID == id {
			r := s.db.Rules[i]
			return &r
		}
	}
	return nil
}

func (s *Store) Events(groupID int64, limit int) []Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Event, 0)
	for i := len(s.db.Events) - 1; i >= 0; i-- {
		e := s.db.Events[i]
		if groupID == 0 || e.GroupID == groupID {
			out = append(out, e)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (s *Store) Alerts(onlyOpen bool) []Alert {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Alert, 0)
	for i := len(s.db.Alerts) - 1; i >= 0; i-- {
		a := s.db.Alerts[i]
		if !onlyOpen || !a.Acked {
			out = append(out, a)
		}
		if len(out) >= 200 {
			break
		}
	}
	return out
}

// ---------- 写 ----------

func (s *Store) CreateGroup(g Group) (Group, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.db.Groups {
		if x.Name == g.Name {
			return Group{}, errors.New("分组名已存在")
		}
	}
	g.ID = s.nextID()
	if g.CreatedAt == 0 {
		g.CreatedAt = time.Now().Unix()
	}
	if g.DNSTTL <= 0 {
		g.DNSTTL = 60
	}
	if g.ProbePort < 0 {
		g.ProbePort = 0
	}
	// ProbePort == 0 表示不探活（完全信任节点心跳）
	if g.ResetDay < 1 || g.ResetDay > 28 {
		g.ResetDay = 1
	}
	if g.SwitchBytes <= 0 {
		g.SwitchBytes = DefaultSwitchGB * gib
	}
	if g.ShutdownBytes <= 0 {
		g.ShutdownBytes = DefaultShutdownGB * gib
	}
	if g.BillMode == "" {
		g.BillMode = "tx"
	}
	s.db.Groups = append(s.db.Groups, g)
	return g, s.save()
}

func (s *Store) UpdateGroup(g Group) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Groups {
		if s.db.Groups[i].ID == g.ID {
			s.db.Groups[i] = g
			return s.save()
		}
	}
	return errors.New("分组不存在")
}

func (s *Store) DeleteGroup(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ks []int64
	for _, r := range s.db.Rules {
		if r.GroupID == id {
			ks = append(ks, r.ID)
		}
	}
	_ = ks
	fg := s.db.Groups[:0]
	for _, g := range s.db.Groups {
		if g.ID != id {
			fg = append(fg, g)
		}
	}
	s.db.Groups = fg
	fn := s.db.Nodes[:0]
	for _, n := range s.db.Nodes {
		if n.GroupID != id {
			fn = append(fn, n)
		}
	}
	s.db.Nodes = fn
	fr := s.db.Rules[:0]
	for _, r := range s.db.Rules {
		if r.GroupID != id {
			fr = append(fr, r)
		}
	}
	s.db.Rules = fr
	return s.save()
}

// validBillMode 计费口径只认这三个：出站 / 入站 / 双向
func validBillMode(m string) bool {
	return m == "tx" || m == "rx" || m == "both"
}

func (s *Store) CreateNode(n Node) (Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.db.Nodes {
		if x.GroupID == n.GroupID && x.IP == n.IP {
			return Node{}, errors.New("该分组下已有相同 IP 的节点")
		}
	}
	n.ID = s.nextID()
	if n.CreatedAt == 0 {
		n.CreatedAt = time.Now().Unix()
	}
	if n.LastCycleAt == 0 {
		n.LastCycleAt = time.Now().Unix()
	}
	if n.Iface == "" {
		n.Iface = "eth0"
	}
	if n.BillMode == "" {
		// 中转卖流量基本都是只算出向，双向会把入向也算进去、比商家后台多一倍
		n.BillMode = "tx"
	}
	n.Status = StatusPending
	n.SessionKey = ""
	n.ConfigVersion = 1
	s.db.Nodes = append(s.db.Nodes, n)
	return n, s.save()
}

func (s *Store) UpdateNode(n Node) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID == n.ID {
			// 不允许通过这个口改身份字段
			// 编辑对话框里没有这个字段，不保留就丢了
			n.CredID = s.db.Nodes[i].CredID
			n.Token = s.db.Nodes[i].Token
			n.SessionKey = s.db.Nodes[i].SessionKey
			n.Fingerprint = s.db.Nodes[i].Fingerprint
			n.NicReported = s.db.Nodes[i].NicReported
			n.RelayReported = s.db.Nodes[i].RelayReported
			n.CycleStartNic = s.db.Nodes[i].CycleStartNic
			// 账本字段只由 AcceptBeat/ResetNodeAccounting 写。
			// 编辑节点时拿到的是一份旧副本，不挡回去会把心跳刚写进去的
			// 用量和构建标识覆盖成上一秒的值。
			n.UsedBytes = s.db.Nodes[i].UsedBytes
			n.AccountMigrated = s.db.Nodes[i].AccountMigrated
			n.AgentStamp = s.db.Nodes[i].AgentStamp
			// 关机标记同理：它是「已经发过 poweroff」的证据，
			// 编辑对话框里的旧副本不能把它抹掉，否则每改一次设置就重关一次机。
			n.PoweroffAt = s.db.Nodes[i].PoweroffAt
			// 清零的中间状态也只由 ResetNodeCycle/AcceptBeat 写
			n.ResetFrom = s.db.Nodes[i].ResetFrom
			n.ResetAt = s.db.Nodes[i].ResetAt
			// 实时观测值同理，编辑不该把它们清成 0
			n.RxBps = s.db.Nodes[i].RxBps
			n.TxBps = s.db.Nodes[i].TxBps
			n.CPUPct = s.db.Nodes[i].CPUPct
			n.MemPct = s.db.Nodes[i].MemPct
			n.DiskPct = s.db.Nodes[i].DiskPct
			n.FirstSeen = s.db.Nodes[i].FirstSeen
			n.ProbeTarget = s.db.Nodes[i].ProbeTarget
			n.ProbeOK = s.db.Nodes[i].ProbeOK
			n.ProbeDone = s.db.Nodes[i].ProbeDone
			n.ProbeFails = s.db.Nodes[i].ProbeFails
			n.ProbeAt = s.db.Nodes[i].ProbeAt
			n.ProbeRTT = s.db.Nodes[i].ProbeRTT
			n.ProbeErr = s.db.Nodes[i].ProbeErr
			n.Unreachable = s.db.Nodes[i].Unreachable
			s.db.Nodes[i] = n
			return s.save()
		}
	}
	return errors.New("节点不存在")
}

// SetNodeCredID 把这台节点钉到某条凭据上。
//
// 单独一个口子：UpdateNode 把 CredID 当身份字段保护起来（编辑对话框的旧副本
// 不能把它抹掉），所以要通过它来设置。
func (s *Store) SetNodeCredID(nodeID, credID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID != nodeID {
			continue
		}
		if s.db.Nodes[i].CredID == credID {
			return
		}
		s.db.Nodes[i].CredID = credID
		_ = s.save()
		return
	}
}

func (s *Store) DeleteNode(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.db.Nodes[:0]
	for _, n := range s.db.Nodes {
		if n.ID != id {
			out = append(out, n)
		}
	}
	s.db.Nodes = out
	return s.save()
}

// BumpConfigVersion 规则变动后让该组所有节点重新拉配置
func (s *Store) BumpConfigVersion(groupID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].GroupID == groupID {
			s.db.Nodes[i].ConfigVersion++
		}
	}
	_ = s.save()
}

func (s *Store) CreateRule(r Rule) (Rule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.db.Rules {
		if x.GroupID == r.GroupID && x.ListenPort == r.ListenPort && x.Protocol == r.Protocol {
			return Rule{}, errors.New("该分组下端口+协议已被占用")
		}
	}
	r.ID = s.nextID()
	if r.Protocol == "" {
		r.Protocol = "tcp"
	}
	s.db.Rules = append(s.db.Rules, r)
	for i := range s.db.Nodes {
		if s.db.Nodes[i].GroupID == r.GroupID {
			s.db.Nodes[i].ConfigVersion++
		}
	}
	return r, s.save()
}

func (s *Store) UpdateRule(r Rule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 改端口后不能和同组其他线路撞车，否则节点上监听会失败
	for _, x := range s.db.Rules {
		if x.ID != r.ID && x.GroupID == r.GroupID &&
			x.ListenPort == r.ListenPort && x.Protocol == r.Protocol {
			return errors.New("该端口已被同组其他线路占用")
		}
	}
	for i := range s.db.Rules {
		if s.db.Rules[i].ID == r.ID {
			s.db.Rules[i] = r
			for j := range s.db.Nodes {
				if s.db.Nodes[j].GroupID == r.GroupID {
					s.db.Nodes[j].ConfigVersion++
				}
			}
			return s.save()
		}
	}
	return errors.New("规则不存在")
}

func (s *Store) DeleteRule(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var gid int64
	out := s.db.Rules[:0]
	for _, r := range s.db.Rules {
		if r.ID == id {
			gid = r.GroupID
			continue
		}
		out = append(out, r)
	}
	s.db.Rules = out
	if gid != 0 {
		for i := range s.db.Nodes {
			if s.db.Nodes[i].GroupID == gid {
				s.db.Nodes[i].ConfigVersion++
			}
		}
	}
	return s.save()
}

// ---------- 远程安装用的服务器凭据 ----------

// Creds 返回全部凭据（含密码，仅供服务端内部使用）
func (s *Store) Creds() []Cred {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Cred, len(s.db.Creds))
	copy(out, s.db.Creds)
	return out
}

// CredByIP 按 IP 找这台服务器记住的凭据
func (s *Store) CredByIP(ip string) *Cred {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.db.Creds {
		if s.db.Creds[i].IP == ip {
			c := s.db.Creds[i]
			return &c
		}
	}
	return nil
}

// CredByID 按主键取凭据。节点换了 IP 也能找回自己的密码，靠的就是它。
func (s *Store) CredByID(id int64) *Cred {
	if id <= 0 {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.db.Creds {
		if s.db.Creds[i].ID == id {
			c := s.db.Creds[i]
			return &c
		}
	}
	return nil
}

// LastCred 返回最近用过的一条带密码的凭据。
// 用途：新服务器密码栏留空时先拿这一条试（每台连上之后都会单独记住自己的）。
func (s *Store) LastCred() *Cred {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best *Cred
	for i := range s.db.Creds {
		if s.db.Creds[i].Password == "" {
			continue
		}
		if best == nil || s.db.Creds[i].UsedAt >= best.UsedAt {
			c := s.db.Creds[i]
			best = &c
		}
	}
	return best
}

// LastCredInGroup 这个分组里最近填过的那条带密码凭据。
//
// 「添加时密码栏留空先拿上次填的试」只在本分组里找：阿里云那批服务器
// 一个密码、AWS 另一个，互不串。组里还没有任何密码就返回 nil，
// 让调用方要用户填一次。
func (s *Store) LastCredInGroup(groupID int64) *Cred {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best *Cred
	for i := range s.db.Creds {
		c := &s.db.Creds[i]
		if c.GroupID != groupID || c.Password == "" {
			continue
		}
		if best == nil || c.UsedAt >= best.UsedAt {
			cp := *c
			best = &cp
		}
	}
	return best
}

// SaveCred 按 IP 覆盖写入，没有就新增。每台服务器各存各的密码。
func (s *Store) SaveCred(c Cred) (Cred, error) {
	if c.IP == "" {
		return Cred{}, errors.New("凭据缺少服务器 IP")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.UsedAt = time.Now().Unix()
	for i := range s.db.Creds {
		if s.db.Creds[i].IP == c.IP {
			c.ID = s.db.Creds[i].ID
			if c.Name == "" {
				c.Name = s.db.Creds[i].Name
			}
			// 指纹沿用旧的，除非这次拿到了新的
			if c.HostKey == "" {
				c.HostKey = s.db.Creds[i].HostKey
			}
			s.db.Creds[i] = c
			return c, s.save()
		}
	}
	c.ID = s.nextID()
	s.db.Creds = append(s.db.Creds, c)
	return c, s.save()
}

// DeleteCred 忘记某台服务器的密码
func (s *Store) DeleteCred(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.db.Creds[:0]
	for _, c := range s.db.Creds {
		if c.ID != id {
			out = append(out, c)
		}
	}
	s.db.Creds = out
	return s.save()
}

// ---------- Agent 侧 ----------

// AuthStats 实时指标的鉴权：只校验，不兑换 token、不写库。
// 这条路径每两秒就走一次，不能碰 AuthAgent 里那套 token → session_key 的兑换，
// 否则节点还没收到新 key 就被换掉了，之后所有请求全 401。
func (s *Store) AuthStats(key, fp string) (int64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.db.Nodes {
		n := &s.db.Nodes[i]
		switch {
		case n.SessionKey != "" && n.SessionKey == key:
			// 正常情况：注册后用的都是 session_key
		case strings.HasPrefix(n.Token, "used-"):
			continue // 已兑换过，旧 token 作废
		case n.Token == key:
			// 还没走完第一次心跳，先放行
		default:
			continue
		}
		if n.Fingerprint != "" && fp != "" && n.Fingerprint != fp {
			return 0, false
		}
		return n.ID, true
	}
	return 0, false
}

// probeFailLimit 连续三次不通才认定节点不能干活。
// 跟节点端 probeMaxFails 对应：一次抖动不算故障。
const probeFailLimit = 3

// Metrics 一次 /agent/stats 带回来的观测值。
// RuleStat 单条规则在这台节点上的实时状态
type RuleStat struct {
	Port   int    `json:"port"`
	Target string `json:"target"`
	RxBps  int64  `json:"rx_bps"`
	TxBps  int64  `json:"tx_bps"`
	// RxTotal / TxTotal 这条规则自开始转发以来的累计字节。
	// 和速率一样只在内存里流转，不写 data.json——写完下次上报就覆盖了。
	RxTotal int64 `json:"rx_total"`
	TxTotal int64 `json:"tx_total"`
	Conns   int64 `json:"conns"`
}

type Metrics struct {
	RxBps   int64
	TxBps   int64
	CPUPct  int
	MemPct  int
	DiskPct int
	Iface   string

	ProbeTarget string
	ProbeOK     bool
	ProbeDone   bool
	ProbeFails  int
	ProbeAt     int64
	ProbeRTT    int64
	ProbeErr    string

	// Rules 每条转发规则的实时速率
	Rules []RuleStat
}

// UpdateMetrics 只更新展示用的实时字段，不落盘。
// 两秒一次的高频上报如果每次都写 JSON，磁盘会被无意义地刷。
// 下一次心跳（15 秒）会把内存里的值顺带写进 data.json。
//
// 返回 true 表示这一轮把节点判成了「上游不通」，调用方要立刻让调度器巡检。
func (s *Store) UpdateMetrics(nodeID int64, m Metrics) (becameUnreachable, recovered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID != nodeID {
			continue
		}
		n := &s.db.Nodes[i]
		n.RxBps, n.TxBps = m.RxBps, m.TxBps
		n.CPUPct, n.MemPct, n.DiskPct = m.CPUPct, m.MemPct, m.DiskPct
		if m.Iface != "" {
			n.Iface = m.Iface
		}

		n.RuleStats = m.Rules
		n.ProbeTarget = m.ProbeTarget
		n.ProbeOK, n.ProbeDone = m.ProbeOK, m.ProbeDone
		n.ProbeFails = m.ProbeFails
		n.ProbeAt, n.ProbeRTT, n.ProbeErr = m.ProbeAt, m.ProbeRTT, m.ProbeErr

		// 连续探测成功多少次了。节点每分钟探一轮，成功一次就清零失败计数，
		// 这里单独数「连续成功」，用来决定什么时候解除封禁。
		if m.ProbeDone {
			if m.ProbeOK {
				n.ProbeOKs++
			} else {
				n.ProbeOKs = 0
			}
		}

		// 连续三次不通：这个节点接不了流量了，标成待恢复。
		// 只标一次——之后它每分钟都会继续报不通，不重复告警也不反复切。
		if m.ProbeFails >= probeFailLimit && !n.Unreachable {
			n.Unreachable = true
			n.ProbeOKs = 0
			n.Status = StatusUnreachable
			becameUnreachable = true
		}

		// 连续三次正常：自己解除封禁，回待命。
		//
		// 原来这里是「探通了也不自动解封，必须人工点恢复」，理由是临界状态
		// 会来回切。但那样一来，一条线路抖三分钟就把这台机器封到月底——
		// 实际经常是上游自己好了，面板还挂着「待恢复」。
		// 改成对称的：三次不通封、三次连续通解封，中间的单次通/断都不算数。
		if n.Unreachable && n.ProbeOKs >= probeRecoverLimit {
			n.Unreachable = false
			n.ProbeOKs = 0
			n.ProbeFails = 0
			n.ProbeErr = ""
			if n.Status == StatusUnreachable {
				n.Status = StatusStandby
			}
			recovered = true
		}

		now := time.Now().Unix()
		if n.FirstSeen == 0 {
			n.FirstSeen = now
		}
		n.LastSeen = now // 掉线判断也跟着这个走，不用等下一次心跳
		return becameUnreachable, recovered
	}
	return false, false
}

// RecoverNode 人工恢复：解除「上游不通」的封禁，重新参与调度。
// 不自动切回当前节点——恢复只是让它重新变成可用候选。
//
// 关机额度触发的 poweredoff 也能这样恢复：在商家面板手动开机之后点一下，
// 这台就重新进候选。用量没清零的话下一轮还会再关它一次，那是正确的语义。
func (s *Store) RecoverNode(nodeID int64) *Node {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		n := &s.db.Nodes[i]
		if n.ID != nodeID {
			continue
		}
		n.Unreachable = false
		n.ProbeFails = 0
		n.ProbeOKs = 0
		n.ProbeErr = ""
		// 关机标记也一起清：恢复的意思是「这台重新受调度器管」，
		// 留着标记它就再也不会因为关机额度被关（除非又清零一次）。
		n.PoweroffAt = 0
		if n.Status == StatusUnreachable || n.Status == StatusPoweredOff {
			n.Status = StatusStandby
		}
		_ = s.save()
		out := *n
		return &out
	}
	return nil
}

// AuthAgent 用 token 或 session_key 认证，token 首次使用时换发 session_key
func (s *Store) AuthAgent(key, fp string) (nodeID int64, sessionKey string, fresh bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		n := &s.db.Nodes[i]
		if n.Token != key && n.SessionKey != key {
			continue
		}
		// token 首次使用：换 key、作废 token、绑指纹
		if n.Token == key {
			n.SessionKey = randHex(24)
			n.Token = "used-" + randHex(8)
			if n.Fingerprint == "" {
				n.Fingerprint = fp
			}
			fresh = true
			sessionKey = n.SessionKey
		}
		// 指纹不一致：拒绝（换机器必须后台重绑）
		if n.Fingerprint != "" && fp != "" && n.Fingerprint != fp {
			return 0, "", false, errors.New("fingerprint_mismatch")
		}
		if n.Status == StatusPending {
			n.Status = StatusStandby
		}
		// 心跳能到，说明节点活着：把之前误判的 dead 拉回来
		if n.Status == StatusDead {
			n.Status = StatusStandby
		}
		n.LastSeen = time.Now().Unix()
		_ = s.save()
		return n.ID, sessionKey, fresh, nil
	}
	return 0, "", false, errors.New("token_invalid")
}

// ResetNodeKey 重新生成对接 token，清掉会话和指纹，让节点可以重新接入。
// 节点原来的 session_key 会立刻失效，需要重装。
func (s *Store) ResetNodeKey(id int64) *Node {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID != id {
			continue
		}
		s.db.Nodes[i].Token = randHex(24)
		s.db.Nodes[i].SessionKey = ""
		s.db.Nodes[i].Fingerprint = ""
		s.db.Nodes[i].Status = StatusPending
		s.db.Nodes[i].LastSeen = 0
		_ = s.save()
		n := s.db.Nodes[i]
		return &n
	}
	return nil
}

// AcceptBeat 处理一次心跳上报，返回需要下发的配置版本。
//
// 用量只有一个算法：本周期已用 = 节点上报的网卡累计 - 周期起点。
//
// 旧版本是「面板自己攒增量」(used += nicAcc - lastNic)，看着等价，实际上
// 只要节点侧的计数器重置过一次（改计费口径、换网卡、重装、/var/lib/relay/nic.state
// 丢了），两边的基准就永久错位：要么用量一直不动，要么一次把网卡开机以来的
// 全部流量算进来。改成减法后，节点那个单调累加值是唯一真相，面板只负责
// 记起点，天然不会两本账打架。
// Beat 一次心跳带回来的观测值。
// 用结构体而不是一长串位置参数：字段只会越加越多，按位置传迟早接错。
type Beat struct {
	NodeID int64
	NicAcc int64
	// CycleStart 节点自己记着的「本周期起点」。
	// 面板删掉节点记录再加回来时，靠它把用量接上，而不是从 0 重新算。
	CycleStart int64
	// Used 节点自己算好的本周期用量。有它就直接存，
	// 面板不再拿两个原始值去减——账本只留一份，在节点上。
	Used  *int64
	NicRx int64
	NicTx int64
	RelayAcc int64
	Version  int64
	Agent    string
	RxBps    int64 // 实时下行（字节/秒）
	TxBps    int64 // 实时上行（字节/秒）
	CPUPct   int
	MemPct   int
	DiskPct  int
}

func (s *Store) AcceptBeat(b Beat) (wantVersion int64, resetCycle bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		n := &s.db.Nodes[i]
		if n.ID != b.NodeID {
			continue
		}
		nicAcc := b.NicAcc

		// 节点自己算好了：直接存，不再走下面那套起点推导。
		// 好处是账本只有一份（在节点上），面板删节点、换口径都不会丢量。
		if b.Used != nil {
			// 面板点过清零、或月度到点：账本在节点上，面板只能发信号，
			// 让节点把自己的周期起点推到当前（节点端 meter.ResetCycle）。
			//
			// 这一跳不能采信它报上来的 used——那是清零之前的旧数，
			// 存进去就是「清完两秒又变回去」。原来这里直接 return false，
			// 信号在「节点自己记账」这条路上根本没发出去。
			//
			// 信号一直发，直到看见节点的新起点：它重置后的 cycle_start
			// 等于那一刻的累计值，只会大于面板记着的旧起点。这样某个
			// 响应丢了下一跳还能补发，不会一次没送到就永远清不掉。
			resetCycle := false
			if n.CycleStartPending {
				// 节点到底把起点推上去了没有，看它报的 used：
				// 重置之后必然比「点清零那一刻」小。
				//
				// 不能拿 beat 里的 cycle_start 来判——节点端那个字段从来没填过，
				// 永远是 0，判「>= 起点」永远不成立，用量就会被永久钉在 0。
				//
				// 两分钟还没等到数掉下来就认账：宁可显示一个没清掉的真数，
				// 也不能因为一个送不到的响应把这台机器永久停摆。
				dropped := *b.Used < n.ResetFrom
				// ResetAt 为 0 是上一版留下的死锁状态（那时还没有这两个字段，
				// 判定条件永远不成立）。这种节点直接认账，让它们自己爬出来。
				expired := n.ResetAt == 0 || time.Now().Unix()-n.ResetAt > resetGiveUp
				if dropped || expired {
					n.CycleStartPending = false
					n.ResetFrom = 0
					n.ResetAt = 0
					n.UsedBytes = *b.Used
				} else {
					resetCycle = true
					n.UsedBytes = 0
				}
			} else {
				n.UsedBytes = *b.Used
			}
			if b.NicRx > 0 || b.NicTx > 0 {
				n.NicReported = b.NicRx + b.NicTx
				// 清零期间不动 CycleStartNic：它是判断「节点采纳了没有」的锚点
				if !resetCycle {
					n.CycleStartNic = n.NicReported - n.UsedBytes
					if n.CycleStartNic < 0 {
						n.CycleStartNic = 0
					}
				}
			}
			n.AccountMigrated = true
			n.NeedAlign = false
			n.LastSeen = time.Now().Unix()
			if n.FirstSeen == 0 {
				n.FirstSeen = n.LastSeen
			}
			if b.Agent != "" {
				n.AgentStamp = b.Agent
			}
			reviveStatus(n)
			_ = s.save()
			return n.ConfigVersion, resetCycle
		}

		// 账本初始化。
		// 旧版本用增量累加、库里已经有数的节点：用「已上报 - 已用」反推周期起点，
		// 保证升级这一刻面板上的数字不跳。
		// 全新节点（还没上报过，两个值都是 0）：第一次心跳只对齐起点。
		if !n.AccountMigrated {
			switch {
			case n.NicReported > 0 || n.UsedBytes > 0:
				start := n.NicReported - n.UsedBytes
				if start < 0 {
					start = 0
				}
				n.CycleStartNic = start
			case b.CycleStart > 0 && b.CycleStart <= nicAcc:
				// 节点自己存着本周期起点（删了记录重加、或者面板换过库）。
				// 直接接上，别对齐——对齐就等于把这台的用量清零。
				n.CycleStartNic = b.CycleStart
			default:
				n.NeedAlign = true
			}
			n.AccountMigrated = true
		}

		// 首跳、或刚换网卡/改口径：把当前位置当周期起点。
		// 不能从 0 起算，否则网卡（或新计数器）开机以来跑了多少就一次性算多少。
		//
		// 顺序很重要：节点自己存着「本周期起点」（/var/lib/relay/nic.state 第三行），
		// 只要它报上来的值合法就优先采信。这样删掉节点、重新添加回来，
		// 用量不会归零——起点不在面板手里，在节点身上。
		switch {
		case n.CycleStartPending:
			// 面板刚要求重置：用面板给的值，并让节点抄走
			resetCycle = true
			n.CycleStartPending = false
			n.ResetFrom = 0
			n.ResetAt = 0
		case n.NeedAlign:
			// 面板主动要求重来（周期重置、改口径、计数器归零）
			n.CycleStartNic = nicAcc
			n.NeedAlign = false
			resetCycle = true
		case b.CycleStart > 0 && b.CycleStart <= nicAcc:
			// 节点自己记着的起点最可信：删了记录重加、
			// 换了面板、改了库，都靠它把用量接回去。
			n.CycleStartNic = b.CycleStart
		case n.CycleStartNic > 0 && n.CycleStartNic <= nicAcc:
			// 节点头脑空着（老版本没这个字段），把我们记的告诉它
			resetCycle = true
		}

		// 节点计数器归零（重装 / 删了 state 文件 / 换了计数器）：
		// 起点跟着归零，从 0 重新开始记，不倒扣也不跳涨。
		// 计数器归零了（重装系统、换了台机器、手删了 state 文件）：
		// 旧起点比现在的累计还大，说明不是同一个计数器，只能从现在的值重开。
		if nicAcc < n.CycleStartNic {
			n.CycleStartNic = 0
			resetCycle = true
		}

		n.NicReported = nicAcc
		n.RelayReported = b.RelayAcc
		// 实时速率和负载：只用于展示，不参与计费。
		n.RxBps, n.TxBps = b.RxBps, b.TxBps
		n.CPUPct, n.MemPct, n.DiskPct = b.CPUPct, b.MemPct, b.DiskPct
		if used := nicAcc - n.CycleStartNic; used > 0 {
			n.UsedBytes = used
		} else {
			n.UsedBytes = 0
		}
		if b.Agent != "" {
			n.AgentStamp = b.Agent
		}
		now := time.Now().Unix()
		if n.FirstSeen == 0 {
			n.FirstSeen = now // 面板上「在线 X 天」从这里算
		}
		n.LastSeen = now
		reviveStatus(n)
		_ = s.save()
		return n.ConfigVersion, resetCycle
	}
	return 0, false
}

// ResetNodeAccounting 把节点这侧的账归零。
// 换网卡 / 改计费口径时调：节点端的累计值也跟着从 0 重新算，
// 面板要是留着旧值，显示的数字就再也对不上服务器了。
func (s *Store) ResetNodeAccounting(nodeID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID == nodeID {
			s.db.Nodes[i].CycleStartNic = 0
			s.db.Nodes[i].NicReported = 0
			s.db.Nodes[i].UsedBytes = 0
			s.db.Nodes[i].NeedAlign = true
			s.db.Nodes[i].CycleStartPending = false
			s.db.Nodes[i].LastCycleAt = time.Now().Unix()
			_ = s.save()
			return
		}
	}
}

// SetStatus / SetCurrentNode 等小操作
// SetNodeIface 记录节点实际在用的网卡，避免面板反复下发错误配置
func (s *Store) SetNodeIface(nodeID int64, iface string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID == nodeID {
			s.db.Nodes[i].Iface = iface
			_ = s.save()
			return
		}
	}
}

// SetRTTs 批量更新延迟，只落盘一次
// SetNodeIP 更新节点公网 IP，返回旧值
func (s *Store) SetNodeIP(nodeID int64, ip string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID == nodeID {
			old := s.db.Nodes[i].IP
			if old == ip {
				return old
			}
			s.db.Nodes[i].IP = ip
			_ = s.save()
			return old
		}
	}
	return ""
}

func (s *Store) SetRTTs(rtts map[int64]int) {
	if len(rtts) == 0 {
		return
	}
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if v, ok := rtts[s.db.Nodes[i].ID]; ok {
			s.db.Nodes[i].RTT = v
			s.db.Nodes[i].LastProbe = now
		}
	}
	_ = s.save()
}

func (s *Store) SetStatus(nodeID int64, st string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID == nodeID {
			s.db.Nodes[i].Status = st
			_ = s.save()
			return
		}
	}
}

// MarkPoweroff 记下「已对这台下过关机命令」。
//
// 机器断电之后心跳停了，用量冻在关机额度上，每轮巡检都会再命中同一条线。
// 有这个标记才不会每 30 秒重发一次 poweroff。
func (s *Store) MarkPoweroff(nodeID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID == nodeID {
			s.db.Nodes[i].PoweroffAt = time.Now().Unix()
			s.db.Nodes[i].Status = StatusPoweredOff
			_ = s.save()
			return
		}
	}
}

// SetGroupLowNodes 记下「只剩两台」这个告警发过没有
func (s *Store) SetGroupLowNodes(groupID int64, v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Groups {
		if s.db.Groups[i].ID == groupID {
			if s.db.Groups[i].LowNodes == v {
				return
			}
			s.db.Groups[i].LowNodes = v
			_ = s.save()
			return
		}
	}
}

// GroupNoUsable 「这个分组现在没得可切」的告警是不是已经报过了。
// 从 store 读而不是用传进来的分组快照：调度器手里的 g 是巡检开始时的副本，
// 同一轮里先置了标记、后面再判断就会漏。
func (s *Store) GroupNoUsable(groupID int64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.db.Groups {
		if s.db.Groups[i].ID == groupID {
			return s.db.Groups[i].NoUsable
		}
	}
	return false
}

// SetGroupNoUsable 记下「没得可切」这个告警发过没有
func (s *Store) SetGroupNoUsable(groupID int64, v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Groups {
		if s.db.Groups[i].ID == groupID {
			if s.db.Groups[i].NoUsable == v {
				return
			}
			s.db.Groups[i].NoUsable = v
			_ = s.save()
			return
		}
	}
}

// LockGroup 手动切换后锁定一段时间，期间调度器不自动切走
func (s *Store) LockGroup(groupID int64, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Groups {
		if s.db.Groups[i].ID == groupID {
			s.db.Groups[i].ManualLockUntil = time.Now().Add(d).Unix()
			_ = s.save()
			return
		}
	}
}

func (s *Store) SetCurrentNode(groupID, nodeID int64) {	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Groups {
		if s.db.Groups[i].ID == groupID {
			s.db.Groups[i].CurrentNode = nodeID
			s.db.Groups[i].LastSwitch = time.Now().Unix()
		}
	}
	for i := range s.db.Nodes {
		if s.db.Nodes[i].GroupID == groupID {
			switch s.db.Nodes[i].ID {
			case nodeID:
				s.db.Nodes[i].Status = StatusOnline
			default:
				if s.db.Nodes[i].Status == StatusOnline {
					s.db.Nodes[i].Status = StatusStandby
				}
			}
			// 所有节点配置完全一致，切节点只改 DNS，不需要重发配置
		}
	}
	_ = s.save()
}

func (s *Store) Audit(groupID, from, to int64, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Events = append(s.db.Events, Event{
		ID: s.nextID(), GroupID: groupID, FromNode: from, ToNode: to,
		Reason: reason, At: time.Now().Unix(),
	})
	if len(s.db.Events) > 5000 {
		s.db.Events = s.db.Events[len(s.db.Events)-5000:]
	}
	_ = s.save()
}

// alertDedupWindow 同一条告警多久之内只记一次。
// 调度器 30 秒一轮巡检，条件不消失就一轮一条，配上企微推送就是刷屏。
const alertDedupWindow = 600

func (s *Store) Alert(groupID, nodeID int64, level, msg string) {
	s.alert(groupID, nodeID, level, msg, true)
}

// AlertFresh 记一条告警，跳过「同内容 10 分钟内不重复」。
//
// 给那些调用方自己带着状态标记的场合用：分组级的「没得可切」这类条件
// 一直成立，靠分组上的标记保证只报一次；条件解除后再犯时，
// 不该被去重窗口挡住。
func (s *Store) AlertFresh(groupID, nodeID int64, level, msg string) {
	s.alert(groupID, nodeID, level, msg, false)
}

func (s *Store) alert(groupID, nodeID int64, level, msg string, dedup bool) {
	s.mu.Lock()
	now := time.Now().Unix()
	key := level + "|" + itoa(int(groupID)) + "|" + itoa(int(nodeID)) + "|" + msg
	if s.lastAlert == nil {
		s.lastAlert = make(map[string]int64)
	}
	if t, ok := s.lastAlert[key]; dedup && ok && now-t < alertDedupWindow {
		s.mu.Unlock()
		return
	}
	s.lastAlert[key] = now
	// 表别无限长：消息里可能带错误原文，种类会变多
	if len(s.lastAlert) > 200 {
		for k, t := range s.lastAlert {
			if now-t >= alertDedupWindow {
				delete(s.lastAlert, k)
			}
		}
	}
	a := Alert{
		ID: s.nextID(), GroupID: groupID, NodeID: nodeID,
		Level: level, Message: msg, At: now,
	}
	s.db.Alerts = append(s.db.Alerts, a)
	if len(s.db.Alerts) > 1000 {
		s.db.Alerts = s.db.Alerts[len(s.db.Alerts)-1000:]
	}
	_ = s.save()
	hook := s.onAlert
	s.mu.Unlock()

	// 推送放到锁外：企微那边超时不能把整个面板卡住，
	// 回调里也可能反过来查 store（查分组名），持锁调就是死锁。
	if hook != nil {
		hook(a)
	}
}

func (s *Store) AckAlert(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Alerts {
		if s.db.Alerts[i].ID == id {
			s.db.Alerts[i].Acked = true
		}
	}
	_ = s.save()
}

// ResetNodeCycle 手动清零本周期用量：把周期起点对齐到当前网卡累计值。
func (s *Store) ResetNodeCycle(nodeID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.db.Nodes {
		if s.db.Nodes[i].ID == nodeID {
			// 先记下清零前的用量，等它掉到这条线以下才算节点真的清了。
			// 顺序不能反：下面第一件事就是把 UsedBytes 抹成 0。
			before := s.db.Nodes[i].UsedBytes
			s.db.Nodes[i].CycleStartNic = s.db.Nodes[i].NicReported
			s.db.Nodes[i].UsedBytes = 0
			s.db.Nodes[i].AccountMigrated = true
			// 节点身上还存着旧起点，不告诉它就会被顶回去。
			// 用 Pending 而不是 NeedAlign：清零那一刻就把起点定在当前计数器，
			// 而不是等下一跳再对齐（那样会把清零后新涨的量也吞掉）。
			s.db.Nodes[i].CycleStartPending = true
			s.db.Nodes[i].ResetFrom = before
			s.db.Nodes[i].ResetAt = time.Now().Unix()
			s.db.Nodes[i].LastCycleAt = s.db.Nodes[i].ResetAt
			// 新周期从 0 开始，上一轮关机的标记必须一起清掉，
			// 否则这台开机回来也永远不会再被关机额度管到。
			s.db.Nodes[i].PoweroffAt = 0
			if s.db.Nodes[i].Status == StatusExhausted || s.db.Nodes[i].Status == StatusPoweredOff {
				s.db.Nodes[i].Status = StatusStandby
			}
			_ = s.save()
			return
		}
	}
}

// CycleReset 月度重置：把周期起点对齐到当前网卡累计值
func (s *Store) CycleReset(nodeID int64) {
	s.ResetNodeCycle(nodeID)
}

// reviveStatus 心跳到达时把「暂时下线」的节点拉回待命。
//
//   pending / dead → standby：断线时标了失联，现在它自己活过来了，
//     不该还挂在「失联」上等人点恢复。
//   draining → standby：只因为心跳抖了一下被切走的，配额还没用完就该回候选。
//     用量已经到切换线的不放回来——那是按配额正常轮换走的，
//     放回来下一轮又被切走，两台机器来回抖。
//
// exhausted / disabled / unreachable / poweredoff 一律不动：
// 那是「这周期不该再干活」或者等人处理（上游不通要人工确认、关机要人开机），
// 心跳回来不代表可以重新上岗。
func reviveStatus(n *Node) {
	switch n.Status {
	case StatusPending, StatusDead:
		n.Status = StatusStandby
	case StatusDraining:
		if lim := switchLimit(n); lim <= 0 || n.UsedBytes < lim {
			n.Status = StatusStandby
		}
	}
}

// probeRecoverLimit 连续探测正常几次就自动解除「待恢复」。
// 和 probeFailLimit 对称：三次不通封、三次连续通解封。
// 节点每分钟探一轮，所以最快三分钟后自己回来。
const probeRecoverLimit = 3

// resetGiveUp 清零信号最多重发多久。过了就认账，把节点报的数当真。
// 心跳 15 秒一次，两分钟等于最多补发 8 次，足够扛住偶发的请求丢失。
// 变量而不是常量：测试里要把它压成 0 来验证「超时认账」这条路。
var resetGiveUp int64 = 120

// i64ptr 取个指针，用来区分「不动」（nil）和「设成 0」（清掉起点）。
func i64ptr(v int64) *int64 { return &v }
