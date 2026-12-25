// language: Go 1.23, file: internal/panel/groupbill_test.go
// 分组默认计费口径（出站/入站/双向）的继承，以及密码按分组隔离。
package panel

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// 分组新建默认口径 tx；patch 可改；建节点 / 加服务器不填就跟分组默认
func TestGroupBillModeDefaults(t *testing.T) {
	store, srv, sid := newInstallFixture(t)

	g, err := store.CreateGroup(Group{Name: "g2", DNSName: "t2.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if g.BillMode != "tx" {
		t.Fatalf("新建分组默认口径应为 tx，实际 %q", g.BillMode)
	}

	// 改成分组口径双向
	code, out := apiCall(t, srv.URL, sid, "PATCH", fmt.Sprintf("/api/groups/%d", g.ID),
		`{"name":"g2","dns_name":"t2.example.com","switch_gb":180,"shutdown_gb":189,"bill_mode":"both"}`)
	if code != 200 {
		t.Fatalf("改分组口径失败: HTTP %d %v", code, out)
	}
	if got := store.Group(g.ID).BillMode; got != "both" {
		t.Fatalf("分组口径应改成 both，实际 %q", got)
	}

	// 建节点不填口径 -> 继承分组 both
	code, out = apiCall(t, srv.URL, sid, "POST", fmt.Sprintf("/api/groups/%d/nodes", g.ID), `{"name":"a","ip":"10.9.0.1","iface":"ens5"}`)
	if code != 200 {
		t.Fatalf("建节点失败: HTTP %d %v", code, out)
	}
	if got := store.Nodes(g.ID)[0].BillMode; got != "both" {
		t.Fatalf("节点应继承分组口径 both，实际 %q", got)
	}

	// 自己填了口径 -> 以自己为准
	code, out = apiCall(t, srv.URL, sid, "POST", fmt.Sprintf("/api/groups/%d/nodes", g.ID), `{"name":"b","ip":"10.9.0.2","iface":"ens5","bill_mode":"rx"}`)
	if code != 200 {
		t.Fatalf("建节点失败: HTTP %d %v", code, out)
	}
	ns := store.Nodes(g.ID)
	if ns[1].BillMode != "rx" {
		t.Fatalf("节点自己填的 rx 不该被分组默认盖掉，实际 %q", ns[1].BillMode)
	}

	// 非法口径被拒
	code, _ = apiCall(t, srv.URL, sid, "PATCH", fmt.Sprintf("/api/groups/%d", g.ID),
		`{"name":"g2","dns_name":"t2.example.com","bill_mode":"weird"}`)
	if code != 400 {
		t.Fatalf("非法计费口径应 400，实际 %d", code)
	}
}

// 添加服务器不填口径 -> 跟分组默认
func TestInstallInheritsGroupBillMode(t *testing.T) {
	store, srv, sid := newInstallFixture(t)
	if err := store.UpdateGroup(Group{ID: 1, Name: "g1", DNSName: "t.example.com", SwitchBytes: 180 * gib, ShutdownBytes: 189 * gib, BillMode: "both", DNSTTL: 60}); err != nil {
		t.Fatal(err)
	}
	code, out := postInstall(t, srv.URL, sid,
		`{"group_id":1,"ip":"127.0.0.1","ssh_port":1,"user":"root","password":"pw","name":"a"}`)
	if code != 200 {
		t.Fatalf("接口应返回 200，实际 %d %v", code, out)
	}
	if got := store.Nodes(1)[0].BillMode; got != "both" {
		t.Fatalf("安装节点应继承分组口径 both，实际 %q", got)
	}
}

// 密码按分组隔离：不同组可以有不同的「上次密码」，互不串
func TestCredGroupIsolation(t *testing.T) {
	store, srv, sid := newInstallFixture(t)

	// 第二组
	g2, err := store.CreateGroup(Group{Name: "g2", DNSName: "t2.example.com"})
	if err != nil {
		t.Fatal(err)
	}

	// 1 组用 pw-aliyun 装一台（显式填密码）
	code, out := postInstall(t, srv.URL, sid,
		`{"group_id":1,"ip":"127.0.0.1","ssh_port":1,"user":"root","password":"pw-aliyun","name":"a"}`)
	if code != 200 {
		t.Fatalf("1 组装失败: %d %v", code, out)
	}
	// 2 组还没填过密码：留空应 400，不能拿 1 组的密码去试
	code, out = postInstall(t, srv.URL, sid,
		fmt.Sprintf(`{"group_id":%d,"ip":"127.0.0.2","ssh_port":1,"user":"root","password":"","name":"b"}`, g2.ID))
	if code != 400 {
		t.Fatalf("2 组留空不该借用 1 组密码，应 400，实际 %d %v", code, out)
	}

	// 2 组显式用 pw-aws 装一台
	code, out = postInstall(t, srv.URL, sid,
		fmt.Sprintf(`{"group_id":%d,"ip":"127.0.0.2","ssh_port":1,"user":"root","password":"pw-aws","name":"b"}`, g2.ID))
	if code != 200 {
		t.Fatalf("2 组装失败: %d %v", code, out)
	}

	// 1 组再留空加一台：拿的是 1 组的 pw-aliyun，不是 2 组的 pw-aws
	code, out = postInstall(t, srv.URL, sid,
		`{"group_id":1,"ip":"127.0.0.3","ssh_port":1,"user":"root","password":"","name":"c"}`)
	if code != 200 {
		t.Fatalf("1 组留空加失败: %d %v", code, out)
	}
	if c := store.CredByIP("127.0.0.3"); c == nil || c.Password != "pw-aliyun" || c.GroupID != 1 {
		t.Fatalf("1 组应沿用本组密码 pw-aliyun 并归属 1 组: %+v", c)
	}

	// 2 组再留空加一台：拿的是 2 组的 pw-aws
	code, out = postInstall(t, srv.URL, sid,
		fmt.Sprintf(`{"group_id":%d,"ip":"127.0.0.4","ssh_port":1,"user":"root","password":"","name":"d"}`, g2.ID))
	if code != 200 {
		t.Fatalf("2 组留空加失败: %d %v", code, out)
	}
	if c := store.CredByIP("127.0.0.4"); c == nil || c.Password != "pw-aws" || c.GroupID != g2.ID {
		t.Fatalf("2 组应沿用本组密码 pw-aws 并归属 2 组: %+v", c)
	}

	// 一组里原来的那台不变
	if c := store.CredByIP("127.0.0.1"); c == nil || c.Password != "pw-aliyun" || c.GroupID != 1 {
		t.Fatalf("1 组原有机器密码不该变: %+v", c)
	}

	// LastCredInGroup 各回各的
	if c := store.LastCredInGroup(1); c == nil || c.Password != "pw-aliyun" {
		t.Fatalf("LastCredInGroup(1) 不对: %+v", c)
	}
	if c := store.LastCredInGroup(g2.ID); c == nil || c.Password != "pw-aws" {
		t.Fatalf("LastCredInGroup(2) 不对: %+v", c)
	}
}

// 老凭据没有 group_id：按节点 IP 反查所属分组补上，加载时落盘
func TestMigrateCredGroupID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	legacy := `{
  "seq": 20,
  "groups": [{"id": 1, "name": "aliyun"}, {"id": 2, "name": "aws"}],
  "nodes": [
    {"id": 3, "group_id": 1, "name": "a", "ip": "1.1.1.1"},
    {"id": 4, "group_id": 2, "name": "b", "ip": "2.2.2.2"}
  ],
  "creds": [
    {"id": 5, "ip": "1.1.1.1", "port": 22, "user": "root", "password": "pw-a", "host_key": "SHA256:a", "used_at": 100},
    {"id": 6, "ip": "2.2.2.2", "port": 22, "user": "root", "password": "pw-b", "host_key": "SHA256:b", "used_at": 200}
  ]
}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if c := s.CredByIP("1.1.1.1"); c == nil || c.GroupID != 1 || c.Password != "pw-a" || c.HostKey != "SHA256:a" {
		t.Fatalf("1.1.1.1 应补上组 1 并保留其余字段: %+v", c)
	}
	if c := s.CredByIP("2.2.2.2"); c == nil || c.GroupID != 2 || c.Password != "pw-b" {
		t.Fatalf("2.2.2.2 应补上组 2: %+v", c)
	}
}
