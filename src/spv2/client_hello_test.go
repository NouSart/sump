package spv2

import (
	"errors"
	"fmt"
	"testing"
)

// 客户端显式取卡和首次业务调用共享连接握手。取卡结果要能由调用方独立修改。
func TestHelloReturnsOneHandshakeCard(t *testing.T) {
	peer, url := startHelloPeer(t, wsTestService)
	c := wsDialClient(t, url)
	ctx := wsCtx(t)
	from, to := ServiceRef("caller"), ServiceRef(wsTestService)
	card, err := c.Hello(ctx, from, to)
	if err != nil || card.Name != to.ID || !c.Handshook() {
		t.Fatalf("握手：%q %v", card.Name, err)
	}
	if n := peer.frameCount(); n != 1 {
		t.Errorf("首次取卡发送 %d 帧，预期只发一次 hello", n)
	}
	if len(card.Methods) == 0 {
		t.Fatal("测试名片缺少方法")
	}
	original := card.Methods[0].Name
	card.Methods[0].Name = "changed"
	again, err := c.Hello(ctx, from, to)
	if err != nil || len(again.Methods) == 0 || again.Methods[0].Name != original {
		t.Fatalf("取到的卡片不独立：%v", err)
	}
	if _, err := c.Call(ctx, wsCall(t, from, "echo", nil)); err != nil {
		t.Fatal(err)
	}
	if n := peer.frameCount(); n != 2 {
		t.Errorf("只应发送 hello 和 echo，实际 %d 帧", n)
	}
	if _, err := c.Hello(ctx, from, ServiceRef("other")); !IsCode(err, CodeInvalidArgument) {
		t.Errorf("取错名片：%v", err)
	}
	if _, err := c.Hello(ctx, AgentRef(from.ID), to); !IsCode(err, CodeInvalidArgument) {
		t.Errorf("取卡时更换来源：%v", err)
	}
	_ = c.Close()
	if _, err := c.Hello(ctx, from, to); !errors.Is(err, ErrConnClosed) {
		t.Errorf("关连接后取卡：%v", err)
	}
}

func TestConcurrentHelloAndFirstCalls(t *testing.T) {
	peer, url := startHelloPeer(t, wsTestService)
	c := wsDialClient(t, url)
	ctx := wsCtx(t)
	start := make(chan struct{})
	const pairs = 32
	results := make(chan error, pairs*2)
	for i := range pairs {
		req := wsCall(t, ServiceRef("client"), "echo", nil)
		go func() {
			<-start
			card, err := c.Hello(ctx, req.From, req.To)
			if err == nil {
				if len(card.Methods) == 0 || card.Methods[0].Name != testCard().Methods[0].Name {
					err = errors.New("名片受到其他调用影响")
				} else {
					card.Methods[0].Name = fmt.Sprint(i)
				}
			}
			results <- err
		}()
		go func() {
			<-start
			var value string
			err := c.CallDecode(ctx, req, &value)
			if err == nil && value != "ok" {
				err = fmt.Errorf("业务回执 %q", value)
			}
			results <- err
		}()
	}
	close(start)
	for range pairs * 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if n := peer.frameCount(); n != pairs+1 {
		t.Fatalf("并发首次调用发送了 %d 帧，应为一次握手和 %d 个业务请求", n, pairs)
	}
}

func TestClientBoundToHelloPeer(t *testing.T) {
	peer, url := startHelloPeer(t, wsTestService)
	c := wsDialClient(t, url)
	ctx := wsCtx(t)
	first := wsCall(t, ServiceRef("caller"), "echo", nil)
	if _, err := c.Call(ctx, first); err != nil {
		t.Fatal(err)
	}
	wrong := wsCall(t, first.From, "echo", nil)
	wrong.To = ServiceRef("another")
	if _, err := c.Call(ctx, wrong); !IsCode(err, CodeInvalidArgument) {
		t.Errorf("普通调用的连接对象错误未拒绝：%v", err)
	}
	if _, err := c.Stream(ctx, wrong); !IsCode(err, CodeInvalidArgument) {
		t.Errorf("流式调用的连接对象错误未拒绝：%v", err)
	}
	if err := c.Send(wrong); !IsCode(err, CodeInvalidArgument) {
		t.Errorf("单向发送的连接对象错误未拒绝：%v", err)
	}
	// 逻辑目标仍须由已握手的实际服务回复。
	for _, target := range []Ref{WorkRef(first.Work), AgentRef("receiver")} {
		f := wsCall(t, first.From, "echo", nil)
		f.To = target
		var value string
		if err := c.CallDecode(wsCtx(t), f, &value); err != nil || value != "ok" {
			t.Fatalf("逻辑目标 %s：%q，%v", target.Kind, value, err)
		}
	}
	if n := peer.frameCount(); n != 4 {
		t.Errorf("只应有 hello 和三个合法业务帧，收到 %d", n)
	}
}
