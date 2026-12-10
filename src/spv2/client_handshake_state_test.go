package spv2

// Client.Handshook 是"帧可证明未发出"的唯一可观察依据（连接池据此决定能不能安全重拨），
// 这里把它钉成断言：握手前为假、握手成功后为真且不回退、握手失败后仍为假。

import (
	"context"
	"testing"
)

func TestClientHandshookState(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")))
	srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply("ok") })

	c := wsDialClient(t, url)
	if c.Handshook() {
		t.Fatal("刚拨号、还没收发过任何帧，Handshook 应为 false")
	}

	f, err := NewCall(wsTestWork, ServiceRef("caller"), ServiceRef(wsTestService), "echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wsTestTimeout)
	defer cancel()
	if _, err := c.Call(ctx, f); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !c.Handshook() {
		t.Fatal("握手成功后 Handshook 应为 true")
	}

	// 关掉连接不改变握手结论：它是"这一帧有没有写出去过"的历史事实，不是在线状态。
	_ = c.Close()
	if !c.Handshook() {
		t.Fatal("关闭连接不应把 Handshook 回退为 false")
	}
}

func TestClientHandshookFalseWhenCardMismatch(t *testing.T) {
	// 对端自称的名字与目标不符：握手在 §5.1 校验处失败，业务帧不可能写出。
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")))
	srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply("ok") })

	c := wsDialClient(t, url)
	f, err := NewCall(wsTestWork, ServiceRef("caller"), ServiceRef("someone-else"), "echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wsTestTimeout)
	defer cancel()
	if _, err := c.Call(ctx, f); err == nil {
		t.Fatal("目标服务名不符时握手应失败")
	}
	if c.Handshook() {
		t.Fatal("握手失败后 Handshook 必须仍为 false（否则调用方会误以为帧可能已送出）")
	}
	// hsErr 粘住：同一连接再调仍然失败，且依旧 Handshook=false。
	if _, err := c.Call(ctx, f); err == nil {
		t.Fatal("粘住的握手错误应让后续调用继续失败")
	}
	if c.Handshook() {
		t.Fatal("握手失败后 Handshook 不得翻成 true")
	}
}
