// language: Go 1.23, file: internal/node/forward_test.go
package node

import (
	"net"
	"testing"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// 每条规则的累计量要落盘，节点重启 / 更新之后接着算，不能被清零
func TestRuleTotalsPersistAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	port := freeTCPPort(t)
	state := dir + "/rules.state"
	rules := []Rule{{ListenPort: port, TargetHost: "127.0.0.1", TargetPort: 1}}

	f1 := NewForwarder()
	f1.SetStatePath(state)
	f1.Restore()
	if err := f1.Sync(rules); err != nil {
		t.Fatal(err)
	}
	cur := f1.m[port]
	cur.rx.Store(1111)
	cur.tx.Store(2222)
	if err := f1.Persist(); err != nil {
		t.Fatal(err)
	}
	cur.closed.Store(true)
	_ = cur.ln.Close()

	// 新进程：同一个 state 文件，同一条规则
	f2 := NewForwarder()
	f2.SetStatePath(state)
	f2.Restore()
	if err := f2.Sync(rules); err != nil {
		t.Fatal(err)
	}
	got := f2.m[port]
	if got == nil {
		t.Fatal("规则没建起来")
	}
	if got.rx.Load() != 1111 || got.tx.Load() != 2222 {
		t.Fatalf("累计量应接着上次的数，实际 rx=%d tx=%d", got.rx.Load(), got.tx.Load())
	}
	got.closed.Store(true)
	_ = got.ln.Close()
}

// 规则删掉之后不再落盘，下次加载从 0 开始
func TestRuleTotalsDroppedWithRule(t *testing.T) {
	dir := t.TempDir()
	port := freeTCPPort(t)
	state := dir + "/rules.state"
	rules := []Rule{{ListenPort: port, TargetHost: "127.0.0.1", TargetPort: 1}}

	f := NewForwarder()
	f.SetStatePath(state)
	f.Restore()
	if err := f.Sync(rules); err != nil {
		t.Fatal(err)
	}
	f.m[port].rx.Store(999)
	f.m[port].closed.Store(true)
	_ = f.m[port].ln.Close()

	// 规则没了
	if err := f.Sync(nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Persist(); err != nil {
		t.Fatal(err)
	}

	f2 := NewForwarder()
	f2.SetStatePath(state)
	f2.Restore()
	if err := f2.Sync(rules); err != nil {
		t.Fatal(err)
	}
	got := f2.m[port]
	if got.rx.Load() != 0 || got.tx.Load() != 0 {
		t.Fatalf("规则删过再建应从 0 开始，实际 rx=%d", got.rx.Load())
	}
	got.closed.Store(true)
	_ = got.ln.Close()
}
