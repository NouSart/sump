package spv2

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestAbandonedRequestID(t *testing.T) {
	for _, mode := range []string{"call", "stream"} {
		t.Run(mode, func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("slow"), wsTestMethod("echo")))
			ctx := wsCtx(t)
			entered, gate, sent := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			srv.Handle("slow", func(ctx context.Context, c *Call) error {
				close(entered)
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
				var err error
				if mode == "stream" {
					err = c.SendStream("s", 1, true, "old", StatusOK)
				} else {
					err = c.Reply("old")
				}
				sent <- err
				return err
			})
			srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply("new") })
			var events atomic.Int32
			c := wsDialClient(t, url, WithOnEvent(func(Frame) { events.Add(1) }))
			src := wsCall(t, AgentRef("client"), "slow", nil)
			wait, cancel := context.WithCancel(ctx)
			defer cancel()
			end := make(chan error, 1)
			if mode == "stream" {
				ch, err := c.Stream(wait, src)
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					for range ch {
					}
					end <- wait.Err()
				}()
			} else {
				go func() { _, err := c.Call(wait, src); end <- err }()
			}
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("请求没有写出")
			}
			cancel()
			select {
			case err := <-end:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("取消等待 %v", err)
				}
			case <-ctx.Done():
				t.Fatal("取消没有生效")
			}
			reused := src
			reused.Method = "echo"
			if _, err := c.Call(ctx, reused); !IsCode(err, CodeConflict) {
				t.Fatalf("Call 提前复用编号 %v", err)
			}
			if _, err := c.Stream(ctx, reused); !IsCode(err, CodeConflict) {
				t.Fatalf("Stream 提前复用编号 %v", err)
			}
			if err := c.Send(reused); !IsCode(err, CodeConflict) {
				t.Fatalf("Send 提前复用编号 %v", err)
			}
			other := reused
			other.ID = NewID()
			var reply string
			if err := c.CallDecode(ctx, other, &reply); err != nil || reply != "new" {
				t.Fatalf("独立请求被阻塞 %q %v", reply, err)
			}
			release()
			select {
			case err := <-sent:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("旧请求没有发出终态")
			}
			// 独立调用的回执排在旧终态之后，证明读循环已处理完旧消息。
			other.ID = NewID()
			if _, err := c.Call(ctx, other); err != nil {
				t.Fatal(err)
			}
			c.pendingMu.Lock()
			occupied := c.occupiedLocked(src.ID)
			c.pendingMu.Unlock()
			if occupied || events.Load() != 0 {
				t.Fatalf("终态后仍占用编号 %v，事件误投 %d", occupied, events.Load())
			}
		})
	}
}

func TestAbandonedCapacityAndRouting(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")))
	srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply("echo") })
	c := wsDialClient(t, url)
	ctx := wsCtx(t)
	f := wsCall(t, AgentRef("client"), "echo", nil)
	if _, err := c.Call(ctx, f); err != nil {
		t.Fatal(err)
	}
	old := f
	old.ID = NewID()
	c.pendingMu.Lock()
	route := c.routeFor(old)
	c.abandonLocked(old.ID, route)
	for i := 1; i < maxPendingReplies; i++ {
		c.abandonLocked(NewID(), route)
	}
	c.pendingMu.Unlock()
	if _, err := c.Call(ctx, f); !IsCode(err, CodeResourceExhausted) {
		t.Fatalf("丢弃编号已满，调用返回 %v", err)
	}
	if _, err := c.Stream(ctx, f); !IsCode(err, CodeResourceExhausted) {
		t.Fatalf("丢弃编号已满，流返回 %v", err)
	}
	if n, err := c.CancelStream(ctx, f.From, f.To, f.Work, "missing"); err != nil || n != 0 {
		t.Fatalf("无法控制仍在途的流 %d %v", n, err)
	}
	other := f
	other.ID = NewID()
	if err := c.Send(other); err != nil {
		t.Fatalf("占用了 Send 容量 %v", err)
	}
	terminal, err := NewReply(old, old.To, "late")
	if err != nil {
		t.Fatal(err)
	}
	wrong := terminal
	wrong.Work = "other"
	part, err := NewStreamFrame(old, old.To, "s", 1, false, "data", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []Frame{wrong, part} {
		if handled, _ := c.routeReply(p); !handled {
			t.Fatal("已放弃的响应不应上送")
		}
		if _, err := c.Call(ctx, old); !IsCode(err, CodeConflict) {
			t.Fatalf("错配或非终态回复释放了编号 %v", err)
		}
	}
	c.routeReply(terminal)
	if _, err := c.Call(ctx, f); err != nil {
		t.Fatalf("终态后名额未释放 %v", err)
	}
	_ = c.Close()
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	c.abandonLocked(old.ID, route)
	if len(c.abandoned) > 0 {
		t.Fatal("关闭后仍有丢弃记录")
	}
}

func TestAbandonedStreamCapacityFailure(t *testing.T) {
	c := &Client{streams: make(map[string]*incomingStream), closed: make(chan struct{})}
	f := wsCall(t, AgentRef("client"), "stream", nil)
	s := &incomingStream{replyRoute: c.routeFor(f), parts: make(chan Frame, 1), last: map[string]int64{}, bytes: maxStreamBytes}
	c.streams[f.ID] = s
	p, err := NewStreamFrame(f, f.To, "s", 1, false, "overflow", "")
	if err != nil {
		t.Fatal(err)
	}
	c.routeReply(p)
	if last := <-s.parts; !IsCode(last.Error, CodeResourceExhausted) || !c.occupiedLocked(f.ID) || len(c.streams) != 0 {
		t.Fatalf("本地超限须清空流并保留编号 %+v", last)
	}
	p.Stream.End = true
	p.Status = StatusOK
	c.routeReply(p)
	if c.occupiedLocked(f.ID) {
		t.Fatal("收到远端终态后未释放编号")
	}
}

// 调用方用 Call 等普通回执，执行端却已通过流交付终态。再取消等待不能遗留编号。
func TestAbandonedAfterStreamEnd(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("read"), wsTestMethod("barrier")))
	sent := make(chan error, 1)
	srv.Handle("read", func(_ context.Context, c *Call) error {
		err := c.SendStream("result", 1, true, "ok", StatusOK)
		sent <- err
		return err
	})
	srv.Handle("barrier", func(_ context.Context, c *Call) error { return c.Reply("ok") })
	c := wsDialClient(t, url)
	ctx := wsCtx(t)
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	req := wsCall(t, AgentRef("client"), "read", nil)
	done := make(chan error, 1)
	go func() { _, err := c.Call(wait, req); done <- err }()
	select {
	case err := <-sent:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("未发送流终态")
	}
	if _, err := c.Call(ctx, wsCall(t, req.From, "barrier", nil)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("普通调用不应接收流分块 %v", err)
	}
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if c.occupiedLocked(req.ID) {
		t.Fatal("收过流终态后取消仍占用编号")
	}
}
