package spv2

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// spec §5.1：连接后第一帧必须是 hello；未握手前的业务帧必须被拒，且不能静默丢弃。
func TestServerRequiresHelloFirst(t *testing.T) {
	card := wsTestCard(wsTestMethod("echo"))
	srv, url := wsStartServer(t, card)
	var called int32
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		called++
		return c.Reply("ok")
	})
	conn := wsDialRaw(t, url)

	call, err := NewCall(wsTestWork, AgentRef("client"), ServiceRef(wsTestService), "echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	wsWriteFrame(t, conn, call)
	resp := wsReadFrame(t, conn)
	if resp.Status != StatusError || !IsCode(resp.Error, CodeInvalidArgument) {
		t.Fatalf("未握手的 call 回执 = %+v, want invalid_argument", resp)
	}
	waitReasonCounter(t, srv, "sump_dropped_total", "no_hello", 1)
	if called != 0 {
		t.Fatal("未握手的 call 进了 handler")
	}

	// 同一连接补上握手后，业务帧恢复可用。
	wsHandshake(t, conn)
	wsWriteFrame(t, conn, call)
	resp = wsReadFrame(t, conn)
	if resp.Status != StatusOK {
		t.Fatalf("握手后的 call 回执 = %+v, want ok", resp)
	}
	if called != 1 {
		t.Fatalf("handler 调用次数 = %d, want 1", called)
	}
}

// 客户端的第一帧必须自动是 hello（调用方不需要手动握手）。
func TestClientAutoHandshakesBeforeFirstCall(t *testing.T) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var seen []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			f, err := Unmarshal(data)
			if err != nil {
				return
			}
			seen = append(seen, f.Method)
			if f.Method == "hello" {
				card := testCard()
				card.Name = "peer"
				card.Actor = ServiceRef("peer")
				reply, err := NewReply(f, ServiceRef("peer"), HelloResponse{Card: card})
				if err != nil {
					return
				}
				raw, _ := Marshal(reply)
				_ = ws.WriteMessage(websocket.BinaryMessage, raw)
				continue
			}
			reply, err := NewReply(f, ServiceRef("peer"), "pong")
			if err != nil {
				return
			}
			raw, _ := Marshal(reply)
			_ = ws.WriteMessage(websocket.BinaryMessage, raw)
		}
	}))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f, err := NewCall("w1", AgentRef("client"), ServiceRef("peer"), "echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(ctx, f); err != nil {
		t.Fatalf("call: %v", err)
	}
	if len(seen) < 2 || seen[0] != "hello" || seen[1] != "echo" {
		t.Fatalf("线上前两帧 = %v, want [hello echo]", seen)
	}
}

// 事件方向也一样：未握手前的事件不能进 handler。
func TestServerRejectsEventBeforeHello(t *testing.T) {
	card := wsTestCard(wsTestMethod("evt"))
	srv, url := wsStartServer(t, card)
	var called int32
	srv.Handle("evt", func(context.Context, *Call) error {
		called++
		return nil
	})
	conn := wsDialRaw(t, url)
	ev, err := NewEvent(wsTestWork, AgentRef("client"), ServiceRef(wsTestService), "evt", nil)
	if err != nil {
		t.Fatal(err)
	}
	wsWriteFrame(t, conn, ev)
	waitReasonCounter(t, srv, "sump_dropped_total", "no_hello", 1)
	if called != 0 {
		t.Fatal("未握手的事件进了 handler")
	}
}

// Send（事件）方向的第一帧同样必须是 hello。
func TestClientAutoHandshakesBeforeFirstEvent(t *testing.T) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var seenMu sync.Mutex
	var seen []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			f, err := Unmarshal(data)
			if err != nil {
				return
			}
			seenMu.Lock()
			seen = append(seen, f.Type+":"+f.Method)
			seenMu.Unlock()
			if f.Method == "hello" {
				card := testCard()
				card.Name = "peer"
				card.Actor = ServiceRef("peer")
				reply, err := NewReply(f, ServiceRef("peer"), HelloResponse{Card: card})
				if err != nil {
					return
				}
				raw, _ := Marshal(reply)
				_ = ws.WriteMessage(websocket.BinaryMessage, raw)
			}
		}
	}))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ev, err := NewEvent("w1", AgentRef("client"), ServiceRef("peer"), "tick", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ev); err != nil {
		t.Fatalf("send: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		seenMu.Lock()
		n := len(seen)
		seenMu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	seenMu.Lock()
	got := append([]string(nil), seen...)
	seenMu.Unlock()
	if len(got) < 2 || got[0] != "call:hello" || got[1] != "event:tick" {
		t.Fatalf("线上前两帧 = %v, want [call:hello event:tick]", got)
	}
}

// 把握手回执和处理器退出分开，模拟发送成功后 goroutine 暂时未获调度。
func TestHelloSlotHandoff(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")), WithMaxInflight(1))
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	srv.Handle("hello", func(ctx context.Context, call *Call) error {
		if err := srv.handleHello(ctx, call); err != nil {
			return err
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply("ok") })
	conn := wsDialRaw(t, url)
	wsHandshake(t, conn)
	req := wsCall(t, AgentRef("client"), "echo", nil)
	wsWriteFrame(t, conn, req)
	timer := time.AfterFunc(80*time.Millisecond, resume)
	defer timer.Stop()
	if got := wsReadFrame(t, conn); got.ReplyTo != req.ID || got.Status != StatusOK {
		t.Fatalf("首个业务请求被自己的握手占位: %+v", got.Error)
	}
}

func TestHelloTailIsLocalToConnection(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")), WithMaxInflight(2))
	release := make(chan struct{})
	defer close(release)
	srv.Handle("hello", func(ctx context.Context, call *Call) error {
		if err := srv.handleHello(ctx, call); err != nil {
			return err
		}
		if call.Frame.From.ID == "first" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return nil
	})
	srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply("ok") })
	first := wsDialClient(t, url)
	ctx := wsCtx(t)
	if _, err := first.Hello(ctx, AgentRef("first"), ServiceRef(wsTestService)); err != nil {
		t.Fatal(err)
	}
	other := wsDialClient(t, url)
	if _, err := other.Call(ctx, wsCall(t, AgentRef("other"), "echo", nil)); err != nil {
		t.Fatalf("另一条连接没有独立推进: %v", err)
	}
}

func TestHelloDeadlineCannotInstallPeer(t *testing.T) {
	seed, pub := helloAuthKey(t)
	clk := newHelloTestClock()
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	verify := helloAuthVerifier(pub)
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")), WithActionTimeout(100*time.Millisecond),
		WithHelloAuthClock(clk.now), WithHelloAuth(func(req HelloRequest) (string, bool) {
			<-release
			return verify(req)
		}))
	finished := make(chan *conn, 2)
	srv.Handle("hello", func(ctx context.Context, call *Call) error {
		defer func() { finished <- call.conn }()
		return srv.handleHello(ctx, call)
	})
	srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply(c.Peer()) })
	raw := wsDialRaw(t, url)
	resp := wsHelloWithAuth(t, raw, ServiceRef(wsTestService), seed, wsTestService, "slow-verifier", clk.now().Unix())
	if resp.Error == nil || resp.Error.Code != CodeDeadlineExceeded {
		t.Fatalf("期望握手超时，得到 %+v", resp)
	}
	resume()
	select {
	case c := <-finished:
		if c.helloOK() || c.peerID() != "" {
			t.Fatal("超时握手仍将连接标为已认证")
		}
	case <-time.After(wsTestTimeout):
		t.Fatal("握手处理器未退出")
	}

	from := ServiceRef(wsTestService)
	wsWriteFrame(t, raw, helloAuthEchoCall(t, from))
	if got := wsReadFrame(t, raw); got.Error == nil || got.Error.Code != CodeInvalidArgument {
		t.Fatalf("迟到的认证结果放行了业务请求: %v", got.Error)
	}
	if got := wsHelloWithAuth(t, raw, from, seed, wsTestService, "fresh-handshake", clk.now().Unix()); got.Status != StatusOK {
		t.Fatalf("后续有效握手未成功: %v", got.Error)
	}
	wsWriteFrame(t, raw, helloAuthEchoCall(t, from))
	var peer string
	if got := wsReadFrame(t, raw); got.DecodeBody(&peer) != nil || peer != wsTestService {
		t.Fatal("新握手后业务身份不正确")
	}
}

func TestCloseReleasesHandshakeSlot(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")), WithMaxInflight(1))
	entered, release, canceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	srv.Handle("hello", func(ctx context.Context, c *Call) error {
		close(entered)
		select {
		case <-ctx.Done():
			close(canceled)
		case <-release:
		}
		return nil
	})
	client := wsDialClient(t, url)
	ctx := wsCtx(t)
	done := make(chan error, 1)
	go func() {
		_, err := client.Hello(ctx, AgentRef("client"), ServiceRef(wsTestService))
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("握手没有开始")
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrConnClosed) {
			t.Fatalf("客户端未收到断开: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("客户端仍等待握手")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("握手上下文未取消")
	}
	select {
	case srv.sem <- struct{}{}:
		<-srv.sem
	case <-time.After(time.Second):
		t.Fatal("握手仍占用名额")
	}
	select {
	case srv.reserve.hello <- struct{}{}:
		<-srv.reserve.hello
	case <-time.After(time.Second):
		t.Fatal("关停后未释放握手保留名额")
	}
	srv.connMu.Lock()
	defer srv.connMu.Unlock()
	if len(srv.conns) != 0 {
		t.Fatal("连接登记未清空")
	}
}

func TestHelloCannotReplaceActivePeer(t *testing.T) {
	seed, pub := helloAuthKey(t)
	clk := newHelloTestClock()
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("echo")), WithHelloAuth(helloAuthVerifier(pub)), WithHelloAuthClock(clk.now))
	srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply(c.Peer()) })
	raw := wsDialRaw(t, url)
	from := ServiceRef("first")
	if got := wsHelloWithAuth(t, raw, from, seed, "first", "first-hello", clk.now().Unix()); got.Status != StatusOK {
		t.Fatal(got.Error)
	}
	if got := wsHelloWithAuth(t, raw, ServiceRef("second"), seed, "second", "second-hello", clk.now().Unix()); got.Error == nil || got.Error.Code != CodeInvalidArgument {
		t.Fatalf("已握手连接接受了第二个身份: %+v", got.Error)
	}
	wsWriteFrame(t, raw, helloAuthEchoCall(t, from))
	got := wsReadFrame(t, raw)
	var peer string
	if err := got.DecodeBody(&peer); err != nil || peer != "first" {
		t.Fatalf("连接身份变更: %q %v", peer, err)
	}
}

func TestHelloCannotReuseOtherConnectionReply(t *testing.T) {
	hello := wsTestMethod("hello")
	hello.Idempotent = true
	srv, url := wsStartServer(t, wsTestCard(hello, wsTestMethod("echo")), WithIdempotency(NewIdempotencyCache(time.Minute)))
	srv.Handle("echo", func(_ context.Context, c *Call) error { return c.Reply("ok") })
	from := AgentRef("client")
	for i := range 2 {
		raw := wsDialRaw(t, url)
		f := wsCall(t, from, "hello", HelloRequest{Protocol: ProtocolVersion, Actor: from})
		f.IdempotencyKey = "same"
		wsWriteFrame(t, raw, f)
		if got := wsReadFrame(t, raw); got.Status != StatusOK || got.ReplyTo != f.ID {
			t.Fatalf("连接 %d 握手失败: %v", i, got.Error)
		}
		req := wsCall(t, from, "echo", nil)
		wsWriteFrame(t, raw, req)
		if got := wsReadFrame(t, raw); got.Status != StatusOK || got.ReplyTo != req.ID {
			t.Fatalf("连接 %d 只收到缓存回执，没有完成握手: %v", i, got.Error)
		}
	}
}
