package spv2

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 握手完成后将下一次写入交给没有读端消费的管道。无需填满系统的 TCP 缓冲区。
type pausedWrite struct {
	net.Conn
	pipe     net.Conn
	writeErr error
	paused   atomic.Bool
	started  chan struct{}
	once     sync.Once
}

func pauseable(t *testing.T, c net.Conn) *pausedWrite {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	return &pausedWrite{Conn: c, pipe: a, started: make(chan struct{})}
}
func (c *pausedWrite) Write(b []byte) (int, error) {
	if !c.paused.Load() {
		return c.Conn.Write(b)
	}
	c.once.Do(func() { close(c.started) })
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return c.pipe.Write(b)
}
func (c *pausedWrite) SetWriteDeadline(d time.Time) error {
	if c.paused.Load() {
		if err := c.pipe.SetWriteDeadline(d); err != nil {
			return err
		}
	}
	return c.Conn.SetWriteDeadline(d)
}
func (c *pausedWrite) Close() error {
	_ = c.pipe.Close()
	return c.Conn.Close()
}

type pausedListener struct {
	net.Listener
	t        *testing.T
	accepted chan *pausedWrite
}

func (l *pausedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	p := pauseable(l.t, c)
	l.accepted <- p
	return p, nil
}

func pausedServer(t *testing.T, opts ...ServerOption) (*Call, *pausedWrite) {
	t.Helper()
	srv, err := NewServer(wsTestCard(wsTestMethod("hold")), opts...)
	if err != nil {
		t.Fatal(err)
	}
	saved := make(chan *Call, 1)
	srv.Handle("hold", func(_ context.Context, c *Call) error { saved <- c; return c.Reply(map[string]any{"ok": true}) })
	ts := httptest.NewUnstartedServer(srv.Handler())
	accepted := make(chan *pausedWrite, 1)
	ts.Listener = &pausedListener{ts.Listener, t, accepted}
	ts.Start()
	t.Cleanup(ts.Close)
	client := wsDialRaw(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/spv2")
	wsHandshake(t, client)
	f, err := NewCall(wsTestWork, AgentRef("client"), ServiceRef(wsTestService), "hold", nil)
	if err != nil {
		t.Fatal(err)
	}
	wsWriteFrame(t, client, f)
	if got := wsReadFrame(t, client); got.Status != StatusOK {
		t.Fatal("准备回执未完成")
	}
	c := <-saved
	p := <-accepted
	p.paused.Store(true)
	t.Cleanup(func() { _ = p.Close() })
	return c, p
}

func TestCloseInterruptsEventWrite(t *testing.T) {
	c, p := pausedServer(t)
	written := make(chan error, 1)
	go func() { written <- c.SendEvent("notice", nil) }()
	select {
	case <-p.started:
	case <-time.After(wsTestTimeout):
		t.Fatal("事件未进入写方法")
	}
	closed := make(chan struct{})
	go func() { _ = c.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("连接关闭被网络写入阻塞")
	}
	select {
	case err := <-written:
		if err == nil {
			t.Error("中途关闭的写入不应成功")
		}
	case <-time.After(time.Second):
		t.Fatal("写入没有随关闭返回")
	}
	if !errors.Is(c.SendEvent("notice", nil), ErrConnClosed) {
		t.Error("已关闭连接仍可写入")
	}
}

func TestEventSenderFollowsConnection(t *testing.T) {
	a, _ := pausedServer(t)
	b, _ := pausedServer(t)
	first, next := a.EventSender(), a.EventSender()
	if first.ConnectionDone() == nil || first.ConnectionDone() != next.ConnectionDone() ||
		first.ConnectionDone() == b.EventSender().ConnectionDone() {
		t.Fatal("发送端的生命周期应与底层连接一一对应")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-next.ConnectionDone():
	default:
		t.Fatal("同一连接的发送端未一起结束")
	}
	select {
	case <-b.EventSender().ConnectionDone():
		t.Fatal("关闭影响了另一条连接")
	default:
	}
	if err := next.SendEvent("notice", nil); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("关闭后继续发事件: %v", err)
	}
	var stub Call
	if stub.EventSender().ConnectionDone() != nil || !errors.Is(stub.SendEvent("notice", nil), ErrConnClosed) {
		t.Fatal("无连接的调用不能订阅")
	}
}

func TestServerEventWriteTimeout(t *testing.T) {
	c, p := pausedServer(t, WithWriteTimeout(40*time.Millisecond))
	done := make(chan error, 1)
	go func() { done <- c.SendEvent("notice", nil) }()
	select {
	case err := <-done:
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("期望写超时，得到 %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = p.Close()
		t.Fatal("事件写入未按配置超时")
	}
	if !errors.Is(c.SendEvent("notice", nil), ErrConnClosed) {
		t.Fatal("写错后仍继续发送")
	}
}

func clientWithPausedWrite(t *testing.T, writeErr error) (*Client, Frame) {
	t.Helper()
	_, url := wsStartServer(t, wsTestCard())
	var p *pausedWrite
	d := websocket.Dialer{NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		raw, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		p = pauseable(t, raw)
		return p, nil
	}}
	link, _, err := d.DialContext(wsCtx(t), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{conn: link, writing: make(chan struct{}, 1), writeTimeout: 25 * time.Millisecond, closed: make(chan struct{})}
	t.Cleanup(func() { _ = c.Close() })
	p.writeErr = writeErr
	p.paused.Store(true)
	f, err := NewEvent(wsTestWork, ServiceRef("app"), ServiceRef(wsTestService), "notice", nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, f
}

func TestClientWriteTimeoutRetiresConnection(t *testing.T) {
	c, f := clientWithPausedWrite(t, nil)
	var timeout net.Error
	if err := c.writeFrame(wsCtx(t), f); !errors.As(err, &timeout) || !timeout.Timeout() || errors.Is(err, ErrConnClosed) {
		t.Fatalf("没有保留原始写超时: %v", err)
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("写超时后连接仍留在复用池中")
	}
}

func TestClientWriteResetPreservesCause(t *testing.T) {
	cause := &net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}
	c, f := clientWithPausedWrite(t, cause)
	err := c.writeFrame(wsCtx(t), f)
	if !errors.Is(err, ErrConnClosed) || !errors.Is(err, syscall.ECONNRESET) || !errors.Is(err, cause) {
		t.Fatalf("写入遇到连接重置时应同时保留关闭状态和底层原因，得到 %v", err)
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("连接重置后仍可复用")
	}
}
