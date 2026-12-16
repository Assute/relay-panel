// language: Go 1.23, file: internal/panel/defaults_test.go
// 分组配的两个额度是「加节点/加服务器时的默认值」。
package panel

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func apiCall(t *testing.T, base, sid, method, path, body string) (int, map[string]any) {
	t.Helper()
	var r *http.Request
	if body == "" {
		r, _ = http.NewRequest(method, base+path, nil)
	} else {
		r, _ = http.NewRequest(method, base+path, strings.NewReader(body))
	}
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: "sid", Value: sid})
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// 分组新建默认 180 / 189
func TestGroupDefaults(t *testing.T) {
	s, _ := newTestStore(t)
	g, err := s.CreateGroup(Group{Name: "g1", DNSName: "t.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if g.SwitchBytes != 180*gib || g.ShutdownBytes != 189*gib {
		t.Fatalf("分组默认应是 180/189G，实际 %d/%dG", g.SwitchBytes/gib, g.ShutdownBytes/gib)
	}
}

// 加节点不填额度 -> 用分组配的默认值
func TestNodeInheritsGroupDefaults(t *testing.T) {
	store, srv, sid := newInstallFixture(t)
	code, out := apiCall(t, srv.URL, sid, "PATCH", "/api/groups/1",
		`{"name":"g1","dns_name":"t.example.com","switch_gb":150,"shutdown_gb":160}`)
	if code != 200 {
		t.Fatalf("改分组默认值失败: HTTP %d %v", code, out)
	}
	code, out = apiCall(t, srv.URL, sid, "POST", "/api/groups/1/nodes",
		`{"name":"a","iface":"ens5","bill_mode":"tx"}`)
	if code != 200 {
		t.Fatalf("建节点失败: HTTP %d %v", code, out)
	}
	ns := store.Nodes(1)
	if len(ns) != 1 {
		t.Fatalf("应有一个节点，实际 %d", len(ns))
	}
	if ns[0].QuotaBytes != 150*gib || ns[0].ShutdownBytes != 160*gib {
		t.Fatalf("应继承分组默认 150/160G，实际 %d/%dG",
			ns[0].QuotaBytes/gib, ns[0].ShutdownBytes/gib)
	}
}

// 加节点自己填了就用自己填的，不被分组默认盖掉
func TestNodeExplicitBeatsGroupDefault(t *testing.T) {
	store, srv, sid := newInstallFixture(t)
	code, out := apiCall(t, srv.URL, sid, "POST", "/api/groups/1/nodes",
		`{"name":"a","iface":"ens5","bill_mode":"tx","quota_gb":95,"shutdown_gb":99}`)
	if code != 200 {
		t.Fatalf("建节点失败: HTTP %d %v", code, out)
	}
	n := store.Nodes(1)[0]
	if n.QuotaBytes != 95*gib || n.ShutdownBytes != 99*gib {
		t.Fatalf("应保留自己填的 95/99G，实际 %d/%dG", n.QuotaBytes/gib, n.ShutdownBytes/gib)
	}
}

// 分组默认关机额度不晚于切换额度要拦
func TestGroupDefaultsOrder(t *testing.T) {
	_, srv, sid := newInstallFixture(t)
	code, out := apiCall(t, srv.URL, sid, "PATCH", "/api/groups/1",
		`{"name":"g1","dns_name":"t.example.com","switch_gb":150,"shutdown_gb":150}`)
	if code != 400 {
		t.Fatalf("关机额度不大于切换额度应被拒，实际 HTTP %d %v", code, out)
	}
}

// 添加服务器不填额度 -> 用分组默认
func TestInstallInheritsGroupDefaults(t *testing.T) {
	store, srv, sid := newInstallFixture(t)
	code, out := postInstall(t, srv.URL, sid,
		`{"group_id":1,"ip":"127.0.0.1","ssh_port":1,"user":"root","password":"pw","name":"a"}`)
	if code != 200 {
		t.Fatalf("接口应返回 200（SSH 失败体现在 error 里），实际 %d %v", code, out)
	}
	n := store.Nodes(1)[0]
	if n.QuotaBytes != 180*gib || n.ShutdownBytes != 189*gib {
		t.Fatalf("安装应继承分组默认 180/189G，实际 %d/%dG", n.QuotaBytes/gib, n.ShutdownBytes/gib)
	}
}
