// language: Go 1.23, file: internal/panel/batchpwd_test.go
// 批量改 SSH 密码：选中的各改各的凭据，用户名/端口/指纹不动，没选的别碰。
package panel

import (
	"fmt"
	"testing"
)

func TestBatchNodePassword(t *testing.T) {
	store, srv, sid := newInstallFixture(t)

	a, err := store.CreateNode(Node{GroupID: 1, Name: "a", IP: "10.0.0.1", Token: "tok-a"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := store.CreateNode(Node{GroupID: 1, Name: "b", IP: "10.0.0.2", Token: "tok-b"})
	d, _ := store.CreateNode(Node{GroupID: 1, Name: "d", IP: "10.0.0.4", Token: "tok-d"})
	c, _ := store.CreateNode(Node{GroupID: 1, Name: "c", Token: "tok-c"}) // 没 IP，改不了

	old, err := store.SaveCred(Cred{IP: "10.0.0.1", Port: 2222, User: "ubuntu", Password: "old-a", HostKey: "SHA256:aaa"})
	if err != nil {
		t.Fatal(err)
	}
	store.SetNodeCredID(a.ID, old.ID)
	other, _ := store.SaveCred(Cred{IP: "10.0.0.4", Port: 22, User: "root", Password: "untouched", HostKey: "SHA256:ddd"})
	store.SetNodeCredID(d.ID, other.ID)

	body := fmt.Sprintf(`{"ids":[%d,%d,%d],"password":"new-pw"}`, a.ID, b.ID, c.ID)
	code, out := apiCall(t, srv.URL, sid, "POST", "/api/nodes/password", body)
	if code != 200 {
		t.Fatalf("应成功，实际 HTTP %d %v", code, out)
	}
	if got, _ := out["updated"].(float64); got != 2 {
		t.Fatalf("应改 2 台，实际 %v (%v)", out["updated"], out)
	}
	if sk, _ := out["skipped"].([]any); len(sk) != 1 {
		t.Fatalf("没 IP 的那台应被跳过并说明，实际 %v", out["skipped"])
	}

	// a：只换密码，用户名/端口/指纹/主键都不动
	ca := store.CredByIP("10.0.0.1")
	if ca == nil || ca.Password != "new-pw" || ca.User != "ubuntu" || ca.Port != 2222 || ca.HostKey != "SHA256:aaa" || ca.ID != old.ID {
		t.Fatalf("a 的凭据应只改密码: %+v", ca)
	}
	// b：原来没凭据，按节点建一条 root/22，节点钉上它
	cb := store.CredByIP("10.0.0.2")
	if cb == nil || cb.Password != "new-pw" || cb.User != "root" || cb.Port != 22 || cb.Name != "b" {
		t.Fatalf("b 应新建一条凭据: %+v", cb)
	}
	if got := store.Node(b.ID).CredID; got != cb.ID {
		t.Fatalf("b 应钉上自己的凭据主键: %d want %d", got, cb.ID)
	}
	// d 没选中，保持原样
	cd := store.CredByIP("10.0.0.4")
	if cd == nil || cd.Password != "untouched" {
		t.Fatalf("没选中的 d 不该被改: %+v", cd)
	}
	if n := len(store.Creds()); n != 3 {
		t.Fatalf("应是 a、b、d 三条，实际 %d: %+v", n, store.Creds())
	}
}

func TestBatchNodePasswordValidation(t *testing.T) {
	_, srv, sid := newInstallFixture(t)
	for _, c := range []struct {
		name, body string
	}{
		{"空密码", `{"ids":[1,2],"password":""}`},
		{"没选节点", `{"ids":[],"password":"x"}`},
		{"格式错", `{`},
	} {
		code, out := apiCall(t, srv.URL, sid, "POST", "/api/nodes/password", c.body)
		if code != 400 {
			t.Fatalf("%s: 应 400，实际 %d %v", c.name, code, out)
		}
	}
}
