package spv2

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestSlowStreamDoesNotBlockPeer(t *testing.T) {
	for _, n := range []int{48, 257, 300} {
		t.Run(fmt.Sprintf("parts-%d", n), func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream"), wsTestMethod("ping")))
			finished := make(chan error, 1)
			srv.Handle("stream", func(ctx context.Context, c *Call) error {
				for i := 1; i <= n; i++ {
					if err := c.SendStream("s", int64(i), i == n, i, ""); err != nil {
						finished <- err
						return err
					}
				}
				finished <- nil
				return nil
			})
			srv.Handle("ping", func(_ context.Context, c *Call) error { return c.Reply("ok") })
			c := wsDialClient(t, url)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			f := wsCall(t, AgentRef("client"), "stream", nil)
			ch, err := c.Stream(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-finished:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("生成数据未结束")
			}
			short, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			ping := wsCall(t, AgentRef("client"), "ping", nil)
			ping.Work = "separate"
			if reply, err := c.Call(short, ping); err != nil || reply.Work != "separate" {
				t.Fatalf("慢消费者挡住其它工作 %v", err)
			}
			var last Frame
			count := 0
			for frame := range ch {
				count++
				if frame.Stream == nil || frame.Stream.Seq != int64(count) || frame.Work != f.Work || frame.ReplyTo != f.ID {
					t.Fatalf("第 %d 块关联错误", count)
				}
				last = frame
			}
			if count != min(n, 257) || last.Stream == nil || !last.Stream.End {
				t.Fatalf("终态缺失，共 %d 块", count)
			}
			if n > 257 {
				if last.Status != StatusError || last.Error == nil || last.Error.Code != CodeResourceExhausted || len(last.Body) != 0 {
					t.Fatalf("满队列应当报告容量不足 %v", last.Error)
				}
			} else if last.Status != StatusOK {
				t.Fatalf("正常结束返回 %v", last.Status)
			}
		})
	}
}

func TestStreamCancelDoesNotGuess(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream")))
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	srv.Handle("stream", func(_ context.Context, c *Call) error {
		if err := c.SendStream("s", 1, false, 1, ""); err != nil {
			return err
		}
		<-gate
		return c.SendStream("s", 2, true, 2, "")
	})
	c := wsDialClient(t, url)
	ctx := wsCtx(t)
	from := AgentRef("client")
	out := make([]<-chan Frame, 2)
	for i := range out {
		var err error
		out[i], err = c.Stream(ctx, wsCall(t, from, "stream", nil))
		if err != nil {
			t.Fatal(err)
		}
		nextPart(t, out[i])
	}
	if n, err := c.CancelStream(ctx, from, ServiceRef(wsTestService), wsTestWork, "s"); n != 0 || !IsCode(err, CodeConflict) {
		t.Fatalf("取消目标不唯一，释放 %d，错误 %v", n, err)
	}
	if _, err := c.Call(ctx, wsCall(t, from, "cancel", map[string]any{"stream": "s"})); !IsCode(err, CodeConflict) {
		t.Fatalf("服务端应拒绝不唯一的目标，实际 %v", err)
	}
	release()
	for i := range out {
		if last := nextPart(t, out[i]); last.Stream == nil || !last.Stream.End || last.Status != StatusOK {
			t.Fatalf("第 %d 个同名流不应被取消 %+v", i, last)
		}
	}
}

func TestPendingRequestIDIsExclusive(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")))
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	waiting := make(chan struct{}, 3)
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		waiting <- struct{}{}
		<-gate
		return c.Reply("done")
	})
	c := wsDialClient(t, url)
	ctx := wsCtx(t)
	call := wsCall(t, AgentRef("client"), "echo", nil)
	done := make(chan error, 1)
	go func() { _, err := c.Call(ctx, call); done <- err }()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("第一条调用没有进入处理器")
	}
	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if _, err := c.Call(short, call); !IsCode(err, CodeConflict) {
		t.Errorf("重复编号的 Call 返回 %v", err)
	}
	if _, err := c.Stream(ctx, call); !IsCode(err, CodeConflict) {
		t.Errorf("重复编号的 Stream 返回 %v", err)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("第一条调用的回执丢失 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("第一条调用仍在等待回执")
	}
	if len(waiting) != 0 {
		t.Fatal("同一请求仍在进行时又发送了重复请求")
	}
}

func TestCancelReleasesUnreadStream(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream")))
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	srv.Handle("stream", func(_ context.Context, c *Call) error {
		for i := 1; i <= 10; i++ {
			if err := c.SendStream("s", int64(i), false, i, ""); err != nil {
				return err
			}
		}
		<-gate
		return c.SendStream("s", 11, true, "last", "")
	})
	c := wsDialClient(t, url)
	ctx, cancel := context.WithCancel(wsCtx(t))
	defer cancel()
	ch, err := c.Stream(ctx, wsCall(t, AgentRef("client"), "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	nextPart(t, ch)
	cancel()
	deadline := time.Now().Add(time.Second)
	for {
		c.pendingMu.Lock()
		active := len(c.streams)
		c.pendingMu.Unlock()
		if active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("调用方结束后仍保留流")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("已放弃的积压块仍然可读")
		}
	case <-time.After(time.Second):
		t.Fatal("本地流仍未关闭")
	}
}

func TestStreamReceiveByteLimit(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream")), WithMaxStreamBuffer(2<<20))
	srv.Handle("stream", func(_ context.Context, c *Call) error {
		if err := c.SendStream("s", 1, false, make([]byte, 1<<20), ""); err != nil {
			return err
		}
		return c.SendStream("s", 2, true, []byte{1}, StatusOK)
	})
	c := wsDialClient(t, url)
	ch, err := c.Stream(wsCtx(t), wsCall(t, AgentRef("client"), "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	first := nextPart(t, ch)
	if len(first.Body) != 1<<20 || first.Stream == nil || first.Stream.End {
		t.Fatal("上限内的第一块丢失")
	}
	end := nextPart(t, ch)
	if end.Status != StatusError || end.Error == nil || end.Error.Code != CodeResourceExhausted || end.Stream == nil || !end.Stream.End || len(end.Body) != 0 {
		t.Fatal("越过累计上限没有明确终止")
	}
}

func TestResponseMustMatchWork(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")))
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		sample := c.Frame
		sample.Work = "other"
		wrong, err := NewReply(sample, ServiceRef(wsTestService), "other")
		if err != nil {
			return err
		}
		if err := c.conn.send(wrong); err != nil {
			return err
		}
		return c.Reply("matching")
	})
	c := wsDialClient(t, url)
	ctx := wsCtx(t)
	call := wsCall(t, AgentRef("client"), "echo", nil)
	resp, err := c.Call(ctx, call)
	if err != nil || resp.Work != call.Work || resp.ReplyTo != call.ID {
		t.Fatalf("回执串到其它工作 %v", err)
	}
	stream := wsCall(t, AgentRef("client"), "echo", nil)
	ch, err := c.Stream(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	f := nextPart(t, ch)
	if f.Work != stream.Work || f.ReplyTo != stream.ID {
		t.Fatalf("流式回执串到工作 %s", f.Work)
	}
}

func TestConnectionCloseReleasesWaitingStreams(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("waiting")))
	gate := make(chan struct{})
	defer close(gate)
	srv.Handle("waiting", func(_ context.Context, c *Call) error {
		if err := c.SendStream("answer", 1, false, "a", ""); err != nil {
			return err
		}
		<-gate
		return c.SendStream("answer", 2, true, "b", StatusOK)
	})
	c := wsDialClient(t, url)
	var all []<-chan Frame
	for range 8 {
		ch, err := c.Stream(wsCtx(t), wsCall(t, AgentRef("client"), "waiting", nil))
		if err != nil {
			t.Fatal(err)
		}
		nextPart(t, ch)
		all = append(all, ch)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for i, ch := range all {
		select {
		case _, open := <-ch:
			if open {
				t.Fatalf("流 %d 结束后仍有数据", i)
			}
		case <-time.After(time.Second):
			t.Fatalf("流 %d 未释放", i)
		}
	}
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if len(c.streams) != 0 {
		t.Fatalf("断连后仍有 %d 条流", len(c.streams))
	}
}
