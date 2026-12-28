package spv2

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestCacheWaiterKeepsOriginalResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewIdempotencyCache(time.Second)
		key := idemKeyOf(Frame{From: ServiceRef("sender"), Method: "echo", IdempotencyKey: "once"})
		writer, first := cache.begin(key)
		reader, second := cache.begin(key)
		if !first || second || cache.Len() != 0 {
			t.Fatal("同键在途调用必须只有一个执行者")
		}
		select {
		case <-reader.ready:
			t.Fatal("在途调用不可被当成已有结果")
		default:
		}
		body := []byte("old")
		cache.finish(writer, Frame{Type: TypeReply, ID: "first", Body: body})
		body[0] = 'x'
		hit, leader := cache.begin(key)
		if leader || hit != reader {
			t.Fatal("发布后仍重复执行")
		}
		time.Sleep(time.Second)
		next, leader := cache.begin(key)
		if !leader {
			t.Fatal("缓存到期未能重新登记")
		}
		cache.finish(writer, Frame{})
		cache.finish(next, Frame{Type: TypeReply, ID: "new"})
		<-reader.ready
		if reader.frame.ID != "first" || string(reader.frame.Body) != "old" {
			t.Fatal("旧等待者读到了其他轮次的结果")
		}
		hit, leader = cache.begin(key)
		if leader || hit.frame.ID != "new" || cache.Len() != 1 {
			t.Fatal("旧轮清理干扰了新轮次")
		}
		time.Sleep(time.Second)
		other, _ := cache.begin(idemKey{key: "other"})
		if len(cache.entries) != 1 || cache.Len() != 0 {
			t.Fatal("未回收过期记录或误计在途请求")
		}
		cache.finish(other, Frame{})
		if len(cache.entries) != 0 {
			t.Fatal("未产生普通回复时残留了登记")
		}
	})
}

func TestCacheWaitTimeoutDoesNotCancelOriginal(t *testing.T) {
	m := wsTestMethod("probe")
	m.Idempotent = true
	cache := NewIdempotencyCache(time.Hour)
	srv, url := wsStartServer(t, wsTestCard(m), WithIdempotency(cache), WithActionTimeout(time.Second))
	var calls atomic.Int32
	srv.Handle("probe", func(_ context.Context, c *Call) error {
		calls.Add(1)
		return c.Reply("unexpected")
	})
	c := wsDialClient(t, url)
	req := wsCall(t, AgentRef("client"), m.Name, nil)
	req.IdempotencyKey = "in-progress"
	entry, _ := cache.begin(idemKeyOf(req))
	if _, err := c.Call(wsCtx(t), req); !IsCode(err, CodeDeadlineExceeded) {
		t.Fatalf("等待超时应返回 deadline_exceeded，实际 %v", err)
	}
	cache.finish(entry, Frame{V: ProtocolVersion, Type: TypeReply, ID: "initial", From: req.To, Status: StatusOK, ContentType: ContentTypeText, Body: []byte("published")})
	req.ID = NewID()
	var got string
	if err := c.CallDecode(wsCtx(t), req, &got); err != nil || got != "published" || calls.Load() != 0 {
		t.Fatalf("原结果 %q，额外执行 %d 次，错误 %v", got, calls.Load(), err)
	}
}

func TestCachedReplyUsesRetryEnvelope(t *testing.T) {
	for _, method := range []string{"success", "failure"} {
		t.Run(method, func(t *testing.T) {
			m := wsTestMethod(method)
			m.Idempotent = true
			srv, url := wsStartServer(t, wsTestCard(m), WithIdempotency(NewIdempotencyCache(time.Minute)))
			var calls atomic.Int32
			srv.Handle(method, func(_ context.Context, c *Call) error {
				calls.Add(1)
				if method == "failure" {
					return c.ReplyError(CodeInvalidArgument, "缺少参数", false, nil)
				}
				return c.Reply(map[string]string{"value": "original"})
			})
			var first Frame
			for i, work := range []string{"initial", "follow-up", "initial"} {
				conn := wsDialRaw(t, url)
				wsHandshake(t, conn)
				f := wsCall(t, AgentRef("client"), method, nil)
				f.Work, f.IdempotencyKey = work, "one-action"
				wsWriteFrame(t, conn, f)
				got := wsReadFrame(t, conn)
				if err := got.Validate(); err != nil {
					t.Fatal(err)
				}
				if got.ID == first.ID || got.Work != work || got.To != f.From || got.ReplyTo != f.ID {
					t.Fatalf("第 %d 次回复 work=%q，期望 %q，回复编号或收件人也须对应本次请求", i+1, got.Work, work)
				}
				if i == 0 {
					first = got
				}
				if method == "failure" {
					if got.Error == nil || got.Error.Code != CodeInvalidArgument || got.Error.Message != "缺少参数" {
						t.Fatal("重试丢失原始错误")
					}
				} else if got.Status != StatusOK || len(got.Body) == 0 || !bytes.Equal(got.Body, first.Body) {
					t.Fatal("重试改变了成功结果")
				}
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("同一动作执行了 %d 次", n)
			}
		})
	}
}

type errorDetailEncoder func() ([]byte, error)

func (fn errorDetailEncoder) MarshalMsgpack() ([]byte, error) { return fn() }

func TestCachedErrorDetailsSnapshot(t *testing.T) {
	for _, mode := range []string{"nested", "empty", "unencodable"} {
		t.Run(mode, func(t *testing.T) {
			m := wsTestMethod("probe")
			m.Idempotent = true
			cache := NewIdempotencyCache(time.Minute)
			srv, url := wsStartServer(t, wsTestCard(m), WithIdempotency(cache))
			var calls, encodes atomic.Int32
			changed := make(chan struct{}, 2)
			srv.Handle(m.Name, func(_ context.Context, c *Call) error {
				calls.Add(1)
				nested := map[string]any{"value": "original"}
				details := map[string]any{}
				switch mode {
				case "nested":
					details["nested"] = nested
					details["extra"] = errorDetailEncoder(func() ([]byte, error) {
						// 编码器可读本次调用和缓存，不能在两者持锁时执行。
						_ = c.Replied()
						_ = cache.Len()
						encodes.Add(1)
						return EncodeBody("extra")
					})
				case "unencodable":
					details["bad"] = make(chan int)
				}
				err := c.ReplyError(CodeInvalidArgument, "无效参数", false, details)
				nested["value"] = "changed"
				details["added"] = true
				changed <- struct{}{}
				return err
			})

			client := wsDialClient(t, url)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			for i := range 2 {
				req := wsCall(t, AgentRef("client"), m.Name, nil)
				req.IdempotencyKey = "one-action"
				resp, err := client.Call(ctx, req)
				want := CodeInvalidArgument
				if mode == "unencodable" {
					want = CodeInternal
				}
				if !IsCode(err, want) || resp.Error == nil || resp.ReplyTo != req.ID {
					t.Fatalf("第 %d 次应收到 %s 错误回执，得到 %v", i+1, want, err)
				}
				got := resp.Error.Details
				if mode == "nested" {
					nested, _ := got["nested"].(map[string]any)
					if nested["value"] != "original" || got["extra"] != "extra" || len(got) != 2 {
						t.Fatalf("第 %d 次错误详情被修改: %v", i+1, got)
					}
				} else if len(got) != 0 {
					t.Fatalf("第 %d 次不应带错误详情: %v", i+1, got)
				}
				if i == 0 {
					select {
					case <-changed:
					case <-ctx.Done():
						t.Fatal("未完成原始详情修改")
					}
				}
			}
			if mode == "nested" && encodes.Load() != 1 {
				t.Fatalf("错误详情编码 %d 次，期望 1 次", encodes.Load())
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("同一幂等键执行了 %d 次", n)
			}
		})
	}
}

func TestIdempotentCallCached(t *testing.T) {
	card := testCard()
	card.Methods = []Method{{
		Name: "echo", Shape: ShapeCall, Version: 1, Idempotent: true,
		Input: map[string]any{"type": "object"},
	}}
	srv, err := NewServer(card, WithIdempotency(NewIdempotencyCache(time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	var calls int64
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		atomic.AddInt64(&calls, 1)
		var in map[string]any
		_ = c.Frame.DecodeBody(&in)
		return c.Reply(in)
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/spv2" {
			srv.Handler().ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/spv2"
	c, err := Dial(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	mk := func() Frame {
		f, err := NewCall("w1", HumanRef("p"), ServiceRef("svc"), "echo", map[string]any{"n": 1})
		if err != nil {
			t.Fatal(err)
		}
		f.IdempotencyKey = "same-key"
		return f
	}
	var out map[string]any
	if err := c.CallDecode(context.Background(), mk(), &out); err != nil {
		t.Fatal(err)
	}
	if err := c.CallDecode(context.Background(), mk(), &out); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&calls); got != 1 {
		t.Fatalf("handler calls = %d, want 1", got)
	}
	f2 := mk()
	f2.IdempotencyKey = "other-key"
	if err := c.CallDecode(context.Background(), f2, &out); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt64(&calls); got != 2 {
		t.Fatalf("handler calls = %d, want 2", got)
	}
}

// 并发重复请求必须只执行一次 handler：先到的在跑，后到的等它完成再读缓存。
// 删掉 IdempotencyCache 的在途登记（begin/finish）时，本用例会看到多次执行。
func TestIdempotentConcurrentDuplicatesRunOnce(t *testing.T) {
	card := testCard()
	card.Methods = []Method{{
		Name: "echo", Shape: ShapeCall, Version: 1, Idempotent: true,
		Input: map[string]any{"type": "object"},
	}}
	srv, err := NewServer(card, WithIdempotency(NewIdempotencyCache(time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		calls.Add(1)
		time.Sleep(30 * time.Millisecond) // 拉宽并发窗口
		var in map[string]any
		_ = c.Frame.DecodeBody(&in)
		return c.Reply(in)
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/spv2" {
			srv.Handler().ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/spv2"
	c, err := Dial(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const n = 10
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := NewCall("w1", HumanRef("p"), ServiceRef("svc"), "echo", map[string]any{"n": 1})
			if err != nil {
				errs <- err
				return
			}
			f.IdempotencyKey = "race-key"
			var out map[string]any
			errs <- c.CallDecode(context.Background(), f, &out)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发重复请求失败: %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("handler calls = %d, want 1（并发重复请求应只执行一次）", got)
	}
}

// TestNonIdempotentMethodIsNotCached 是上一条的正面对照（负向用例）：
// 幂等缓存是服务卡「声明的属性」，不是全局默认。
// method 没有写 idempotent:true 时，即使带着 idempotency_key，每次也必须真的执行，
// 缓存里也不该出现条目。
// 把 server.go runCall 里 `m.Idempotent` 这个闸门删掉（即对所有 method 都套缓存），
// 本用例立刻变红。
func TestNonIdempotentMethodIsNotCached(t *testing.T) {
	card := testCard()
	card.Methods = []Method{{
		Name: "echo", Shape: ShapeCall, Version: 1, Idempotent: false,
		Input: map[string]any{"type": "object"},
	}}
	cache := NewIdempotencyCache(time.Minute)
	srv, err := NewServer(card, WithIdempotency(cache))
	if err != nil {
		t.Fatal(err)
	}
	var calls int64
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		n := atomic.AddInt64(&calls, 1)
		return c.Reply(map[string]any{"n": n})
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/spv2" {
			srv.Handler().ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/spv2"
	c, err := Dial(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	mk := func() Frame {
		f, err := NewCall("w1", HumanRef("p"), ServiceRef("svc"), "echo", map[string]any{"n": 1})
		if err != nil {
			t.Fatal(err)
		}
		// 两次用同一个 key：非幂等 method 不允许拿旧结果糊弄过去。
		f.IdempotencyKey = "same-key"
		return f
	}
	for want := int64(1); want <= 2; want++ {
		var out map[string]any
		if err := c.CallDecode(context.Background(), mk(), &out); err != nil {
			t.Fatal(err)
		}
		if got := out["n"]; got != want {
			t.Fatalf("第 %d 次拿到 body = %+v，说明结果被复放（非幂等 method 必须每次真执行）", want, out)
		}
	}
	if got := atomic.LoadInt64(&calls); got != 2 {
		t.Fatalf("handler calls = %d, want 2（未声明 idempotent 的 method 不该命中缓存）", got)
	}
	if n := cache.Len(); n != 0 {
		t.Fatalf("幂等缓存条目 = %d, want 0（未声明 idempotent 不该写缓存）", n)
	}
}
