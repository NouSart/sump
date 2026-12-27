package spv2

import (
	"context"
	"sync"
	"testing"
	"time"
)

func nextPart(t *testing.T, ch <-chan Frame) Frame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatal("未收到预期的流式响应，通道已关闭")
		}
		return f
	case <-time.After(2 * time.Second):
		t.Fatal("未收到流式响应")
		return Frame{}
	}
}

func TestStreamCancelOnlyItsWork(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream")))
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	srv.Handle("stream", func(_ context.Context, c *Call) error {
		if err := c.SendStream("count", 1, false, c.Frame.Work, ""); err != nil {
			return err
		}
		<-gate
		return c.SendStream("count", 2, true, c.Frame.Work, StatusOK)
	})
	c := wsDialClient(t, url)
	from := AgentRef("client")
	open := func(work string) <-chan Frame {
		f := wsCall(t, from, "stream", nil)
		f.Work = work
		ch, err := c.Stream(wsCtx(t), f)
		if err != nil {
			t.Fatal(err)
		}
		got := nextPart(t, ch)
		if got.Work != work || got.Stream == nil || got.Stream.Seq != 1 {
			t.Fatalf("第一块归属错误 %+v", got)
		}
		return ch
	}
	a, b := open("first"), open("second")
	n, err := c.CancelStream(wsCtx(t), from, ServiceRef(wsTestService), "first", "count")
	if err != nil || n != 1 {
		t.Fatalf("取消第一项释放 %d 条流，期望 1，错误 %v", n, err)
	}
	select {
	case _, ok := <-a:
		if ok {
			t.Fatal("被取消的流仍收到数据")
		}
	case <-time.After(time.Second):
		t.Fatal("第一项取消后本地通道没有关闭")
	}
	release()
	got := nextPart(t, b)
	if got.Work != "second" || got.Stream == nil || !got.Stream.End || got.Stream.Seq != 2 || got.Status != StatusOK {
		t.Fatalf("同名的另一条流被干扰 %+v", got)
	}
}

func TestStreamSlotAfterFailure(t *testing.T) {
	for _, kind := range []string{"stream", "reply", "return", "timeout"} {
		t.Run(kind, func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream")), WithMaxStreams(1), WithActionTimeout(300*time.Millisecond))
			srv.Handle("stream", func(ctx context.Context, c *Call) error {
				if c.Frame.Work == "next" {
					return c.SendStream("next", 1, true, "ok", StatusOK)
				}
				if err := c.SendStream("first", 1, false, "a", ""); err != nil {
					return err
				}
				switch kind {
				case "stream":
					return c.SendStreamError("first", 2, ErrCode(CodeInternal, "执行失败", false, nil))
				case "reply":
					return c.ReplyError(CodeInternal, "执行失败", false, nil)
				case "timeout":
					<-ctx.Done()
					return ctx.Err()
				default:
					return ErrCode(CodeInternal, "执行失败", false, nil)
				}
			})
			c := wsDialClient(t, url)
			run := func(work string) <-chan Frame {
				f := wsCall(t, AgentRef("client"), "stream", nil)
				f.Work = work
				ch, err := c.Stream(wsCtx(t), f)
				if err != nil {
					t.Fatal(err)
				}
				return ch
			}
			ch := run("old")
			if first := nextPart(t, ch); first.Stream == nil || first.Stream.End {
				t.Fatalf("首块异常 %+v", first)
			}
			if terminal := nextPart(t, ch); terminal.Status != StatusError {
				t.Fatalf("缺少错误终态 %+v", terminal)
			}
			if f := nextPart(t, run("next")); f.Status != StatusOK || f.Stream == nil || !f.Stream.End {
				t.Fatalf("前一次错误后，下次流式响应不可用 %v", f.Error)
			}
		})
	}
}

func TestStreamErrorHonorsSequenceAndTerminal(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream")))
	finished := make(chan [3]error, 1)
	srv.Handle("stream", func(ctx context.Context, c *Call) error {
		if err := c.SendStream("first", 1, false, "a", ""); err != nil {
			return err
		}
		reason := ErrCode(CodeInternal, "执行失败", false, nil)
		finished <- [3]error{c.SendStreamError("first", 3, reason), c.SendStreamError("first", 2, reason), c.SendStreamError("first", 3, reason)}
		return nil
	})
	c := wsDialClient(t, url)
	ch, err := c.Stream(wsCtx(t), wsCall(t, AgentRef("client"), "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	nextPart(t, ch)
	got := nextPart(t, ch)
	select {
	case errs := <-finished:
		if !IsCode(errs[0], CodeInvalidArgument) || errs[1] != nil || !IsCode(errs[2], CodeConflict) {
			t.Fatalf("错序、正确、重复终态的结果分别是 %v", errs)
		}
	case <-time.After(time.Second):
		t.Fatal("处理器没有完成")
	}
	if got.Stream == nil || got.Stream.Seq != 2 || !got.Stream.End || got.Status != StatusError {
		t.Fatalf("错误终态不符 %+v", got)
	}
}

// 复用普通错误的约束，业务编码器应能读取调用状态，编码失败也必须交付一个终态。
func TestStreamErrorSnapshot(t *testing.T) {
	for _, mode := range []string{"details", "unencodable", "reuse"} {
		t.Run(mode, func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("stream")))
			sent := make(chan error, 1)
			srv.Handle("stream", func(_ context.Context, c *Call) error {
				if err := c.SendStream("file", 1, false, "first", ""); err != nil {
					return err
				}
				details := map[string]any{}
				calls := 0
				switch mode {
				case "details":
					details["value"] = errorDetailEncoder(func() ([]byte, error) {
						calls++
						// 不直接在持锁时调用 Replied，否则旧实现会挂住整个测试。
						if !c.mu.TryLock() {
							return EncodeBody("locked")
						}
						c.mu.Unlock()
						return EncodeBody("ready")
					})
				case "unencodable":
					details["bad"] = make(chan int)
				}
				reason := ErrCode(CodeInvalidArgument, "参数不符", false, details)
				err := c.SendStreamError("file", 2, reason)
				if mode == "reuse" {
					reason.Code = CodeNotFound
				}
				if mode == "details" && calls != 1 {
					t.Errorf("错误详情编码了 %d 次", calls)
				}
				sent <- err
				return err
			})
			client := wsDialClient(t, url)
			req := wsCall(t, AgentRef("client"), "stream", nil)
			stream, err := client.Stream(wsCtx(t), req)
			if err != nil {
				t.Fatal(err)
			}
			nextPart(t, stream)
			got := nextPart(t, stream)
			if got.Type != TypeStream || got.Status != StatusError || got.ReplyTo != req.ID || got.Stream == nil || got.Stream.ID != "file" || got.Stream.Seq != 2 || !got.Stream.End || got.Error == nil {
				t.Fatalf("错误终态归属或序号错误 %+v", got)
			}
			select {
			case err := <-sent:
				if (err != nil) != (mode == "unencodable") {
					t.Fatalf("调用者得到的编码结果不正确 %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("错误处理没有返回")
			}
			want := CodeInvalidArgument
			if mode == "unencodable" {
				want = CodeInternal
				if len(got.Error.Details) != 0 || got.Error.Message != "错误详情编码失败" {
					t.Fatalf("编码失败时应发送不带原详情的内部错误 %+v", got.Error)
				}
			}
			if got.Error.Code != want || got.Error.Retryable != RetryableByCode(want) {
				t.Fatalf("错误码或重试标记不符 %+v", got.Error)
			}
			if mode == "details" && got.Error.Details["value"] != "ready" {
				t.Error("在调用锁内执行了错误详情编码器")
			}
			m := wsWaitMetric(t, srv, "sump_requests_total", func(m Metric) bool { return m.Labels["method"] == "stream" && m.Value >= 1 })
			if m.Labels["code"] != want {
				t.Fatalf("发出的错误码 %s 与服务端记录的 %s 不一致", want, m.Labels["code"])
			}
			select {
			case _, ok := <-stream:
				if ok {
					t.Fatal("收到了第二个终态")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("流在错误终态后未关闭")
			}
		})
	}
}
