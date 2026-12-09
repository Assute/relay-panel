// language: Go 1.23, file: internal/panel/probe_test.go
// 连通性自检的回归测试：三次不通 → 封节点 + 切走；人工恢复 → 重新可用。
package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func newProbeFixture(t *testing.T) (*Store, *httptest.Server, *Node) {
	t.Helper()
	dir := t.TempDir()
	cnf := DefaultConfig()
	cnf.DB = filepath.Join(dir, "data.json")
	cnf.Path = filepath.Join(dir, "config.json")
	cnf.AdminUser = "admin"
	cnf.AdminPassHash = HashPassword("pw")
	store, err := OpenStore(cnf.DB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateGroup(Group{Name: "g1", DNSName: "t.example.com", DNSTTL: 60}); err != nil {
		t.Fatal(err)
	}
	n, err := store.CreateNode(Node{GroupID: 1, Name: "n1", Iface: "ens5", Token: "tok-probe"})
	if err != nil {
		t.Fatal(err)
	}
	api := NewAPI(store, cnf, NewSessionStore(), NewManagedDNS(cnf), NewScheduler(store, NewManagedDNS(cnf), cnf))
	srv := httptest.NewServer(api.Routes())
	t.Cleanup(srv.Close)
	return store, srv, &n
}

func postProbeStats(t *testing.T, base, key string, fails int, target string) int {
	t.Helper()
	body := fmt.Sprintf(`{"key":%q,"fingerprint":"fp","iface":"ens5","probe_target":%q,"probe_ok":%t,"probe_done":true,"probe_fails":%d,"probe_at":1,"probe_rtt_ms":12,"probe_err":"dial timeout"}`,
		key, target, fails == 0, fails)
	resp, err := http.Post(base+"/agent/stats", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("stats 请求失败: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// 连续三次不通才封，前两次不能动
func TestProbeMarksUnreachableAfterThreeFails(t *testing.T) {
	store, srv, n := newProbeFixture(t)

	for _, fails := range []int{1, 2} {
		if code := postProbeStats(t, srv.URL, n.Token, fails, "1.2.3.4:8080"); code != 200 {
			t.Fatalf("HTTP %d", code)
		}
		if got := store.Node(n.ID); got.Unreachable {
			t.Fatalf("连续 %d 次不该封", fails)
		}
	}

	postProbeStats(t, srv.URL, n.Token, 3, "1.2.3.4:8080")
	got := *store.Node(n.ID)
	if !got.Unreachable {
		t.Fatal("连续三次不通应该标成待恢复")
	}
	if got.Status != StatusUnreachable {
		t.Fatalf("状态应为 %s，实际 %s", StatusUnreachable, got.Status)
	}
	if got.ProbeFails != 3 || got.ProbeTarget != "1.2.3.4:8080" {
		t.Fatalf("探测结果没落库: fails=%d target=%q", got.ProbeFails, got.ProbeTarget)
	}

	// 封了之后即使某次探通了也不自动解封（必须人工点恢复）
	postProbeStats(t, srv.URL, n.Token, 0, "1.2.3.4:8080")
	if got := store.Node(n.ID); !got.Unreachable {
		t.Fatal("探通不该自动解封，否则会在临界状态来回切")
	}
}

// 成功一次就清零连续失败次数：节点的失败计数归零，面板也不封
func TestProbeSuccessResetsFails(t *testing.T) {
	store, srv, n := newProbeFixture(t)

	postProbeStats(t, srv.URL, n.Token, 2, "1.2.3.4:8080")
	postProbeStats(t, srv.URL, n.Token, 0, "1.2.3.4:8080") // 第三次前探通
	got := *store.Node(n.ID)
	if got.ProbeFails != 0 || !got.ProbeOK || got.Unreachable {
		t.Fatalf("探通应清零并保持可用: fails=%d ok=%v unreachable=%v", got.ProbeFails, got.ProbeOK, got.Unreachable)
	}
}

// 人工恢复：解封、回到 standby、重新可选
func TestRecoverNode(t *testing.T) {
	store, srv, n := newProbeFixture(t)

	postProbeStats(t, srv.URL, n.Token, 3, "1.2.3.4:8080")
	if !store.Node(n.ID).Unreachable {
		t.Fatal("前置：应该已被封")
	}

	sid := loginSID(t, srv.URL, "admin", "pw")
	req, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/nodes/%d/recover", srv.URL, n.ID), nil)
	req.AddCookie(&http.Cookie{Name: "sid", Value: sid})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("恢复接口 HTTP %d", resp.StatusCode)
	}

	got := *store.Node(n.ID)
	if got.Unreachable {
		t.Fatal("恢复后应解封")
	}
	if got.Status == StatusUnreachable {
		t.Fatalf("恢复后状态不该还是 %s", StatusUnreachable)
	}
	// usable 还要求有 IP（域名得有地方指），这个节点从没走过心跳，补一个
	store.SetNodeIP(n.ID, "1.2.3.4")
	if !usable(*store.Node(n.ID)) {
		t.Fatal("恢复后应该能重新当候选")
	}
	if got.ProbeFails != 0 {
		t.Fatalf("恢复后失败计数应清零，实际 %d", got.ProbeFails)
	}
}

// 封掉的节点不能当候选
func TestUnreachableNodeNotCandidate(t *testing.T) {
	now := 1
	ok := mkNode(1, 10, StatusOnline, false, int64(now))
	bad := mkNode(2, 20, StatusStandby, false, int64(now))
	bad.Status = StatusUnreachable
	bad.Unreachable = true
	if usable(bad) {
		t.Fatal("待恢复的节点不该被当成候选")
	}
	got := candidates([]Node{ok, bad}, &ok)
	if len(got) != 0 {
		t.Fatalf("候选里不该出现待恢复节点，实际 %v", idsOf(got))
	}
}

// 面板要按规则算出探测目标下发给节点
func TestProbeTargetFromRules(t *testing.T) {
	store, srv, n := newProbeFixture(t)
	if _, err := store.CreateRule(Rule{
		GroupID: 1, Name: "r1", ListenPort: 20001,
		TargetHost: "up.example.com", TargetPort: 443, Protocol: "tcp", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	body := `{"key":"tok-probe","fingerprint":"fp","iface":"ens5","nic_acc":0,"relay_acc":0,"version":0,"agent":"x"}`
	resp, err := http.Post(srv.URL+"/agent/beat", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		ProbeTarget string `json:"probe_target"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.ProbeTarget != defaultProbeTarget {
		t.Fatalf("没有任何覆盖时应下发内置默认目标 %q，实际 %q", defaultProbeTarget, out.ProbeTarget)
	}
	_ = n
}

// 分组级探测目标：填一次，全组节点都用它（节点自己填的优先）
func TestProbeTargetFromGroup(t *testing.T) {
	store, srv, n := newProbeFixture(t)
	if _, err := store.CreateRule(Rule{
		GroupID: 1, Name: "r1", ListenPort: 20001,
		TargetHost: "up.example.com", TargetPort: 443, Protocol: "tcp", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 直接改库里分组的目标（等价于分组编辑弹窗里填）
	g := *store.Group(1)
	g.ProbeTarget = "gd-cu-v4.ip.zstaticcdn.com:80"
	if err := store.UpdateGroup(g); err != nil {
		t.Fatal(err)
	}

	key := n.Token
	beat := func() string {
		body := fmt.Sprintf(`{"key":%q,"fingerprint":"fp","iface":"ens5","nic_acc":0,"relay_acc":0,"version":0,"agent":"x"}`, key)
		r, err := http.Post(srv.URL+"/agent/beat", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out struct {
			ProbeTarget string `json:"probe_target"`
			SessionKey  string `json:"session_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.SessionKey != "" {
			key = out.SessionKey
		}
		return out.ProbeTarget
	}

	if got := beat(); got != "gd-cu-v4.ip.zstaticcdn.com:80" {
		t.Fatalf("分组目标应覆盖规则上游，实际 %q", got)
	}

	// 节点自己填的优先级最高
	if err := store.UpdateNode(Node{
		ID: n.ID, GroupID: 1, Name: "n1", Token: n.Token,
		ProbeTargetCustom: "1.1.1.1:443",
	}); err != nil {
		t.Fatal(err)
	}
	if got := beat(); got != "1.1.1.1:443" {
		t.Fatalf("节点自定义目标应覆盖分组目标，实际 %q", got)
	}
}
func TestProbeTargetCustomWins(t *testing.T) {
	store, srv, n := newProbeFixture(t)
	if _, err := store.CreateRule(Rule{
		GroupID: 1, Name: "r1", ListenPort: 20001,
		TargetHost: "up.example.com", TargetPort: 443, Protocol: "tcp", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 走真实接口改一次节点
	sid := loginSID(t, srv.URL, "admin", "pw")
	req, _ := http.NewRequest("PATCH", fmt.Sprintf("%s/api/nodes/%d", srv.URL, n.ID),
		strings.NewReader(`{"probe_target_custom":"gd-cu-v4.ip.zstaticcdn.com:80"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "sid", Value: sid})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("改探测目标 HTTP %d", resp.StatusCode)
	}
	if got := store.Node(n.ID).ProbeTargetCustom; got != "gd-cu-v4.ip.zstaticcdn.com:80" {
		t.Fatalf("自定义目标没存下来: %q", got)
	}

	// token 第一次用就被换成 session_key，后面的请求必须跟着换
	key := n.Token
	beat := func() string {
		body := fmt.Sprintf(`{"key":%q,"fingerprint":"fp","iface":"ens5","nic_acc":0,"relay_acc":0,"version":0,"agent":"x"}`, key)
		r, err := http.Post(srv.URL+"/agent/beat", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out struct {
			ProbeTarget string `json:"probe_target"`
			SessionKey  string `json:"session_key"`
			OK          bool   `json:"ok"`
		}
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if !out.OK {
			t.Fatalf("心跳被拒")
		}
		if out.SessionKey != "" {
			key = out.SessionKey
		}
		return out.ProbeTarget
	}
	if got := beat(); got != "gd-cu-v4.ip.zstaticcdn.com:80" {
		t.Fatalf("人工目标应该覆盖规则的，实际 %q", got)
	}

	// 清空后回到用规则推导
	req2, _ := http.NewRequest("PATCH", fmt.Sprintf("%s/api/nodes/%d", srv.URL, n.ID),
		strings.NewReader(`{"probe_target_custom":""}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.AddCookie(&http.Cookie{Name: "sid", Value: sid})
	r2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if got := beat(); got != defaultProbeTarget {
		t.Fatalf("清空自定义目标后应回退到默认目标 %q，实际 %q", defaultProbeTarget, got)
	}
}

// 上游探测恢复：连续三次正常就自己解除待恢复
func TestProbeAutoRecover(t *testing.T) {
	s, id := newTestStore(t)

	stats := func(fails int, ok bool) (bool, bool) {
		return s.UpdateMetrics(id, Metrics{
			ProbeDone: true, ProbeOK: ok, ProbeFails: fails,
			ProbeTarget: "gd-cu-v4.example:80", ProbeAt: 1,
		})
	}

	// 连续三次不通 -> 封
	stats(1, false)
	stats(2, false)
	if bad, _ := stats(3, false); !bad {
		t.Fatal("连续三次不通应标记待恢复")
	}
	if got := s.Node(id).Status; got != StatusUnreachable {
		t.Fatalf("状态应为 %s，实际 %s", StatusUnreachable, got)
	}

	// 通一次不放行：临界状态来回切才是要防的
	if _, rec := stats(0, true); rec {
		t.Fatal("单次通不该解封")
	}
	if s.Node(id).Status != StatusUnreachable {
		t.Fatal("单次通之后还是待恢复")
	}
	// 中间断一次，计数重来
	stats(1, false)
	if n := s.Node(id); n.ProbeOKs != 0 {
		t.Fatalf("失败应把连续成功清零，实际 %d", n.ProbeOKs)
	}
	stats(0, true)
	stats(0, true)
	if _, rec := stats(0, true); !rec {
		t.Fatal("连续三次正常应自动解封")
	}
	n := s.Node(id)
	if n.Unreachable || n.Status != StatusStandby {
		t.Fatalf("应回到待命，实际 unreachable=%v status=%s", n.Unreachable, n.Status)
	}
	if n.ProbeOKs != 0 || n.ProbeFails != 0 {
		t.Fatalf("解封应把计数清零，实际 oks=%d fails=%d", n.ProbeOKs, n.ProbeFails)
	}
}
