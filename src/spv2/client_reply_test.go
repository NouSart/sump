package spv2

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 在合法回执前注入一条属于其他地址的回执。错配不得终止原调用或落入事件回调。
func TestResponseMustMatchAddresses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*Frame)
	}{
		{"sender", func(f *Frame) { f.From.ID = "other" }},
		{"sender-kind", func(f *Frame) { f.From = AgentRef(f.From.ID) }},
		{"recipient", func(f *Frame) { f.To.ID = "other" }},
		{"recipient-kind", func(f *Frame) { f.To = ServiceRef(f.To.ID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("unary"), wsTestMethod("stream")))
			srv.Handle("unary", func(_ context.Context, call *Call) error {
				wrong := NewErrorReply(call.Frame, call.Frame.To, CodeNotFound, "other", false, nil)
				tc.alter(&wrong)
				if err := call.conn.send(wrong); err != nil {
					return err
				}
				return call.Reply("correct")
			})
			srv.Handle("stream", func(_ context.Context, call *Call) error {
				wrong, err := NewStreamFrame(call.Frame, call.Frame.To, "part", 1, true, "other", StatusOK)
				if err != nil {
					return err
				}
				tc.alter(&wrong)
				if err := call.conn.send(wrong); err != nil {
					return err
				}
				return call.SendStream("part", 1, true, "correct", StatusOK)
			})
			var events atomic.Int32
			c := wsDialClient(t, url, WithOnEvent(func(Frame) { events.Add(1) }))
			ctx := wsCtx(t)
			from := AgentRef("client").WithAuthority(AuthorityRuntime)
			var value string
			if err := c.CallDecode(ctx, wsCall(t, from, "unary", nil), &value); err != nil || value != "correct" {
				t.Errorf("普通回复误配：%q，%v", value, err)
			}
			ch, err := c.Stream(ctx, wsCall(t, from, "stream", nil))
			if err != nil {
				t.Fatal(err)
			}
			part := nextPart(t, ch)
			value = ""
			if err := part.DecodeBody(&value); err != nil || value != "correct" || part.Stream == nil || !part.Stream.End {
				t.Errorf("终态分块误配：%q，%v", value, err)
			}
			if events.Load() != 0 {
				t.Error("错配的响应进入事件回调")
			}
		})
	}
}

// 跳过测试服务自己对发送帧的检查，模拟远端编解码实现错误。
func sendUnchecked(call *Call, f Frame) error {
	b, err := Marshal(f)
	if err != nil {
		return err
	}
	call.conn.writeMu.Lock()
	defer call.conn.writeMu.Unlock()
	return call.conn.ws.WriteMessage(websocket.BinaryMessage, b)
}

func TestClientRejectsInvalidReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*Frame)
	}{
		{"version", func(f *Frame) { f.V = "" }},
		{"id", func(f *Frame) { f.ID = "" }},
		{"work", func(f *Frame) { f.Work = "" }},
		{"from", func(f *Frame) { f.From = Ref{} }},
		{"to", func(f *Frame) { f.To = Ref{} }},
		{"reply-to", func(f *Frame) { f.ReplyTo = "" }},
		{"status", func(f *Frame) { f.Status = "" }},
		{"ok-error", func(f *Frame) { f.Error = &Error{Code: CodeInternal} }},
		{"error-no-code", func(f *Frame) { f.Status = StatusError; f.Error = &Error{} }},
		{"content-type", func(f *Frame) { f.ContentType = "bad" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("read")))
			srv.Handle("read", func(_ context.Context, call *Call) error {
				f, err := NewReply(call.Frame, call.Frame.To, "invalid")
				if err != nil {
					return err
				}
				tc.alter(&f)
				if err := sendUnchecked(call, f); err != nil {
					return err
				}
				return call.Reply("later")
			})
			c := wsDialClient(t, url)
			req := wsCall(t, ServiceRef("caller"), "read", nil)
			f, err := c.Call(wsCtx(t), req)
			if !errors.Is(err, ErrConnClosed) && !IsCode(err, CodeInvalidArgument) {
				t.Fatalf("不合法回执应被拒绝，status=%q err=%v", f.Status, err)
			}
		})
	}
}

func TestClientRejectsInvalidStreamEnd(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream")))
	srv.Handle("stream", func(_ context.Context, call *Call) error {
		f, err := NewStreamFrame(call.Frame, call.Frame.To, "part", 1, true, "invalid", StatusOK)
		if err != nil {
			return err
		}
		f.Stream.Seq = 0
		if err := sendUnchecked(call, f); err != nil {
			return err
		}
		return call.SendStream("part", 1, true, "later", StatusOK)
	})
	c := wsDialClient(t, url)
	ch, err := c.Stream(wsCtx(t), wsCall(t, AgentRef("caller"), "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("无效终态不应当成成功")
		}
	case <-time.After(wsTestTimeout):
		t.Fatal("不合法分块后通道未释放")
	}
}

func TestClientKeepsReplyOnImmediateClose(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("send")))
	srv.Handle("send", func(_ context.Context, call *Call) error {
		defer call.Close()
		if call.Frame.Work == "error" {
			return call.ReplyError(CodeNotFound, "unknown item", false, nil)
		}
		return call.Reply("done")
	})
	for _, work := range []string{"ok", "error"} {
		t.Run(work, func(t *testing.T) {
			c := wsDialClient(t, url)
			f := wsCall(t, ServiceRef("caller"), "send", nil)
			f.Work = work
			resp, err := c.Call(wsCtx(t), f)
			if work == "error" {
				if !IsCode(err, CodeNotFound) || resp.Status != StatusError {
					t.Fatalf("丢失错误回执：%v", err)
				}
			} else if err != nil || resp.Status != StatusOK {
				t.Fatalf("丢失成功回执：%v", err)
			}
			select {
			case <-c.Done():
			case <-time.After(wsTestTimeout):
				t.Fatal("测试连接没有关闭")
			}
		})
	}
}

func TestClientUnrelatedReplyAfterCancellation(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")))
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	srv.Handle("echo", func(ctx context.Context, call *Call) error {
		if call.Frame.Work == "first" {
			close(started)
			select {
			case <-release:
				done <- call.Reply("late")
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case err := <-done:
			if err != nil {
				return err
			}
			return call.Reply("second")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	var callbacks atomic.Int32
	c := wsDialClient(t, url, WithOnEvent(func(Frame) { callbacks.Add(1) }))
	ctx, cancel := context.WithCancel(wsCtx(t))
	defer cancel()
	first := wsCall(t, AgentRef("client"), "echo", nil)
	first.Work = "first"
	quit := make(chan error, 1)
	go func() { _, err := c.Call(ctx, first); quit <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("第一条请求未到达")
	}
	cancel()
	select {
	case err := <-quit:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消第一条请求：%v", err)
		}
	case <-time.After(wsTestTimeout):
		t.Fatal("第一条请求未释放")
	}
	close(release)
	second := wsCall(t, AgentRef("client"), "echo", nil)
	second.Work = "second"
	var value string
	if err := c.CallDecode(wsCtx(t), second, &value); err != nil || value != "second" {
		t.Fatalf("迟到结果干扰了下一次调用：%q，%v", value, err)
	}
	if callbacks.Load() != 0 {
		t.Fatal("取消后的回复被当成订阅事件")
	}
}

// 排在普通回执前的消息已全部由单一读循环处理，无需靠睡眠检查是否漏投。
func TestCallbackOnlyReceivesEventsAndMatchedSend(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("async"), wsTestMethod("barrier")))
	replied := make(chan struct{})
	srv.Handle("async", func(_ context.Context, call *Call) error {
		defer close(replied)
		if err := call.Reply("accepted"); err != nil {
			return err
		}
		duplicate, err := NewReply(call.Frame, call.Frame.To, "duplicate")
		if err != nil {
			return err
		}
		if err := call.conn.send(duplicate); err != nil {
			return err
		}
		part, err := NewStreamFrame(call.Frame, call.Frame.To, "late", 1, true, "obsolete", StatusOK)
		if err != nil {
			return err
		}
		if err := call.conn.send(part); err != nil {
			return err
		}
		return call.SendEvent("progress", wsProgressEvent{Percent: 42})
	})
	srv.Handle("barrier", func(ctx context.Context, call *Call) error {
		select {
		case <-replied:
			return call.Reply("ok")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	cb := make(chan Frame, 8)
	c := wsDialClient(t, url, WithOnEvent(func(f Frame) { cb <- f }))
	from := AgentRef("caller")
	f := wsCall(t, from, "async", nil)
	if err := c.Send(f); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(wsCtx(t), wsCall(t, from, "barrier", nil)); err != nil {
		t.Fatal(err)
	}
	if len(cb) != 2 {
		t.Fatalf("应当只收到匹配的 Send 终态和进度事件，实际 %d 帧", len(cb))
	}
	a, b := <-cb, <-cb
	var result string
	if a.Type != TypeReply || a.ReplyTo != f.ID || a.DecodeBody(&result) != nil || result != "accepted" || b.Type != TypeEvent || b.Method != "progress" {
		t.Fatalf("回调内容不符: %v %q, %v %q", a.Type, result, b.Type, b.Method)
	}
}
