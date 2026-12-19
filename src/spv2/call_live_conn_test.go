package spv2

import (
	"context"
	"io"
	"log"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestCallHasLiveConn(t *testing.T) {
	var nilCall *Call
	if nilCall.HasLiveConn() {
		t.Fatal("nil Call 的 HasLiveConn 应为 false")
	}
	if (&Call{}).HasLiveConn() {
		t.Fatal("零值 Call 的 HasLiveConn 应为 false")
	}
	f, err := NewCall(wsTestWork, ServiceRef("caller"), ServiceRef(wsTestService), "probe", map[string]any{"n": 1})
	if err != nil {
		t.Fatalf("构造裸造 Frame: %v", err)
	}
	if (&Call{Frame: f}).HasLiveConn() {
		t.Fatal("带 Frame 但 conn=nil 的裸造 Call 的 HasLiveConn 应为 false")
	}

	m, ok := reflect.TypeOf((*Call)(nil)).MethodByName("HasLiveConn")
	if !ok {
		t.Fatal("Call 缺少只读方法 HasLiveConn")
	}
	if m.Type.NumIn() != 1 || m.Type.NumOut() != 1 || m.Type.Out(0).Kind() != reflect.Bool {
		t.Fatalf("HasLiveConn 签名 = %v，期望仅接收者并返回 bool", m.Type)
	}

	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("probe")), WithLogger(log.New(io.Discard, "", 0)))
	var called, live atomic.Bool
	srv.Handle("probe", func(_ context.Context, c *Call) error {
		called.Store(true)
		live.Store(c.HasLiveConn())
		return c.Reply(map[string]any{"ok": true})
	})
	client := wsDialClient(t, url)
	resp, err := client.Call(wsCtx(t), f)
	if err != nil {
		t.Fatalf("真回环调用失败: %v", err)
	}
	if resp.Status != StatusOK {
		t.Fatalf("真回环回执 status=%q，期望 ok", resp.Status)
	}
	if !called.Load() {
		t.Fatal("真回环 handler 未被调用")
	}
	if !live.Load() {
		t.Fatal("真回环 handler 内 HasLiveConn() 应为 true")
	}
}
