package spv2

// spec §10：流可以被 call method=cancel（带 stream）取消——服务端释放账本，
// 客户端本地通道关闭；重复取消返回 0，而不是假装又取消了一次。

import (
	"context"
	"testing"
	"time"
)

func TestStreamCancelReleasesLedger(t *testing.T) {
	card := wsTestCard(wsTestMethod("slow"))
	srv, url := wsStartServer(t, card)
	release := make(chan struct{})
	srv.Handle("slow", func(_ context.Context, c *Call) error {
		if err := c.SendStream("s1", 1, false, "a", ""); err != nil {
			return err
		}
		<-release
		// 取消后账本已释放：这一帧会因 seq 不连续被拒，handler 直接返回。
		_ = c.SendStream("s1", 2, true, "b", StatusOK)
		return nil
	})
	c := wsDialClient(t, url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := NewCall(wsTestWork, AgentRef("client"), ServiceRef(wsTestService), "slow", nil)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := c.Stream(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	var first Frame
	select {
	case first = <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("没有收到第一帧流")
	}
	if first.Stream == nil {
		t.Fatalf("第一帧不是流帧: %+v", first)
	}
	n, err := c.CancelStream(ctx, AgentRef("client"), ServiceRef(wsTestService), wsTestWork, first.Stream.ID)
	if err != nil {
		t.Fatalf("CancelStream 失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("第一次取消应释放 1 条流，got %d", n)
	}
	// 本地通道必须关闭（调用方 range 能退出）。
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("取消后不应再收到流帧")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后本地流通道没有关闭")
	}
	// 再取消一次：账本已空，必须回 0（不虚报取消成功）。
	n2, err := c.CancelStream(ctx, AgentRef("client"), ServiceRef(wsTestService), wsTestWork, first.Stream.ID)
	if err != nil {
		t.Fatalf("第二次 CancelStream 失败: %v", err)
	}
	if !hasMetric(srv.Metrics().Snapshot(), "sump_stream_cancelled_total", map[string]string{"outcome": "transport"}) {
		t.Fatalf("transport cancel 没有进指标: %+v", srv.Metrics().Snapshot())
	}
	if n2 != 0 {
		t.Fatalf("重复取消应释放 0 条，got %d", n2)
	}
	close(release)
}

func TestStreamCancellationReachesProducer(t *testing.T) {
	for _, mode := range []string{"cancel", "disconnect", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("produce")), WithActionTimeout(10*time.Second))
			cancelled := make(chan error, 1)
			late := make(chan error, 1)
			release := make(chan struct{})
			defer close(release)
			srv.Handle("produce", func(ctx context.Context, c *Call) error {
				if err := c.SendStream("items", 1, false, "start", ""); err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					cancelled <- ctx.Err()
					late <- c.SendStream("items", 1, false, "restart", "")
					return ctx.Err()
				case <-release:
					return nil
				}
			})
			client := wsDialClient(t, url)
			from := AgentRef("client")
			f := wsCall(t, from, "produce", nil)
			ch, err := client.Stream(wsCtx(t), f)
			if err != nil {
				t.Fatal(err)
			}
			nextPart(t, ch)
			switch mode {
			case "cancel":
				n, err := client.CancelStream(wsCtx(t), from, f.To, f.Work, "items")
				if err != nil || n != 1 {
					t.Fatalf("取消结果: %d, %v", n, err)
				}
			case "disconnect":
				_ = client.Close()
			case "shutdown":
				_ = srv.Close()
			}
			select {
			case err := <-cancelled:
				if err != context.Canceled {
					t.Fatalf("服务端结束原因: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("流已终止，生产者仍未收到取消信号")
			}
			select {
			case err := <-late:
				if !IsCode(err, CodeCancelled) {
					t.Fatalf("取消后从序号 1 重启应返回 cancelled，得到 %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("迟到发送没有结束")
			}
			select {
			case _, open := <-ch:
				if open {
					t.Fatal("已结束的本地流仍有数据")
				}
			case <-time.After(time.Second):
				t.Fatal("接收通道未关闭")
			}
			until := time.Now().Add(time.Second)
			for len(srv.sem) > 0 {
				if time.Now().After(until) {
					t.Fatal("取消后仍占用并发名额")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestStreamCancelFinishesAsyncSend(t *testing.T) {
	m := wsTestMethod("produce")
	m.Idempotent = true
	cache := NewIdempotencyCache(time.Minute)
	srv, url := wsStartServer(t, wsTestCard(m), WithIdempotency(cache))
	srv.Handle("produce", func(ctx context.Context, c *Call) error {
		for _, id := range []string{"first", "second"} {
			if err := c.SendStream(id, 1, false, id, ""); err != nil {
				return err
			}
		}
		<-ctx.Done()
		return ctx.Err()
	})
	got := make(chan Frame, 8)
	client := wsDialClient(t, url, WithOnEvent(func(f Frame) { got <- f }))
	f := wsCall(t, AgentRef("client"), "produce", nil)
	f.IdempotencyKey = "same"
	for range 2 {
		f.ID = NewID()
		if err := client.Send(f); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"first", "second"} {
			if p := nextPart(t, got); p.ReplyTo != f.ID || p.Stream == nil || p.Stream.ID != id {
				t.Fatalf("未按原请求输出 %s，得到 %+v", id, p)
			}
		}
		if n, err := client.CancelStream(wsCtx(t), f.From, f.To, f.Work, "first"); err != nil || n != 1 {
			t.Fatalf("取消结果 %d，%v", n, err)
		}
		if p := nextPart(t, got); p.ReplyTo != f.ID || p.Type != TypeReply || !IsCode(p.Error, CodeCancelled) {
			t.Fatalf("异步请求缺少取消终态 %+v", p)
		}
		client.pendingMu.Lock()
		inUse := client.occupiedLocked(f.ID)
		client.pendingMu.Unlock()
		if inUse || cache.Len() != 0 {
			t.Fatalf("终止后请求仍登记 %v，缓存数 %d", inUse, cache.Len())
		}
		if n, err := client.CancelStream(wsCtx(t), f.From, f.To, f.Work, "second"); err != nil || n != 0 {
			t.Fatalf("同一请求已结束，仍能取消另一编号 %d，%v", n, err)
		}
	}
}

func TestStreamCancelMissKeepsPendingReply(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("produce")))
	ready, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	srv.Handle("produce", func(_ context.Context, c *Call) error {
		if err := c.SendStream("items", 1, false, "start", ""); err != nil {
			return err
		}
		// 模拟对端已摘下流登记、正常终态尚未送达的窗口。
		c.conn.mu.Lock()
		c.conn.finishStreamsLocked(c.Frame.Work, c.Frame.ID)
		c.conn.mu.Unlock()
		close(ready)
		<-release
		return c.Reply("completed")
	})
	client := wsDialClient(t, url)
	f := wsCall(t, AgentRef("client"), "produce", nil)
	ch, err := client.Stream(wsCtx(t), f)
	if err != nil {
		t.Fatal(err)
	}
	nextPart(t, ch)
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("未进入终态发送前的窗口")
	}
	if n, err := client.CancelStream(wsCtx(t), f.From, f.To, f.Work, "items"); err != nil || n != 0 {
		t.Fatalf("对端应报告未命中，得到 %d，%v", n, err)
	}
	release <- struct{}{}
	if p := nextPart(t, ch); p.ReplyTo != f.ID || p.Type != TypeReply || p.Status != StatusOK {
		t.Fatalf("未收到原请求的成功回执 %+v", p)
	}
}

func TestStreamDisconnectPreservesUnary(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("commit")))
	ready := make(chan struct{})
	done := make(chan error, 1)
	srv.Handle("commit", func(ctx context.Context, c *Call) error {
		close(ready)
		<-c.EventSender().ConnectionDone()
		done <- ctx.Err()
		return c.Reply("completed")
	})
	client := wsDialClient(t, url)
	if err := client.Send(wsCall(t, AgentRef("client"), "commit", nil)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("普通请求没有进入处理函数")
	}
	_ = client.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("断线不应取消已受理的普通业务，得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("处理函数未观察到连接关闭")
	}
}

// 裸 WebSocket 可直接观察原请求和取消请求的两个终态，不经过客户端去重。
func TestStreamCancelCompetesWithTerminal(t *testing.T) {
	for _, kind := range []string{"stream", "reply", "error"} {
		t.Run(kind, func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("produce")))
			gate := make(chan struct{})
			defer close(gate)
			srv.Handle("produce", func(_ context.Context, c *Call) error {
				if err := c.SendStream("s", 1, false, "start", ""); err != nil {
					return err
				}
				<-gate // 即使取消也尝试发布终态，检查迟到的处理函数。
				switch kind {
				case "reply":
					return c.Reply("ok")
				case "error":
					return c.ReplyError(CodeInternal, "failed", false, nil)
				default:
					return c.SendStream("s", 2, true, "done", StatusOK)
				}
			})
			raw := wsDialRaw(t, url)
			wsHandshake(t, raw)
			from := AgentRef("client")
			for range 10 {
				call := wsCall(t, from, "produce", nil)
				cancel := wsCall(t, from, "cancel", map[string]any{"stream": "s"})
				wsWriteFrame(t, raw, call)
				if first := wsReadFrame(t, raw); first.ReplyTo != call.ID || first.Stream == nil || first.Stream.End {
					t.Fatalf("未收到原请求首块或出现重复终态 %+v", first)
				}
				wsWriteFrame(t, raw, cancel)
				select {
				case gate <- struct{}{}:
				case <-time.After(time.Second):
					t.Fatal("处理函数未读取结束信号")
				}
				a, b := wsReadFrame(t, raw), wsReadFrame(t, raw)
				if b.ReplyTo == cancel.ID {
					a, b = b, a
				}
				var result struct {
					Cancelled int `msgpack:"cancelled"`
				}
				if a.ReplyTo != cancel.ID || a.Status != StatusOK || a.DecodeBody(&result) != nil || b.ReplyTo != call.ID {
					t.Fatalf("终态不能逐一对应 %+v / %+v", a, b)
				}
				switch result.Cancelled {
				case 0:
					if (kind == "error" && !IsCode(b.Error, CodeInternal)) ||
						(kind != "error" && b.Status != StatusOK) ||
						(kind == "stream" && (b.Stream == nil || !b.Stream.End)) {
						t.Fatalf("取消未命中，原终态有误 %+v", b)
					}
				case 1:
					if b.Type != TypeReply || !IsCode(b.Error, CodeCancelled) {
						t.Fatalf("取消已命中却收到另一终态 %+v", b)
					}
				default:
					t.Fatalf("无效取消数 %d", result.Cancelled)
				}
			}
		})
	}
}
