package spv2

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCancelWhileWaitingForUpgrade(t *testing.T) {
	arrived, disconnected := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		select {
		case <-r.Context().Done():
			close(disconnected)
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		client, err := Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/spv2")
		if client != nil {
			_ = client.Close()
		}
		result <- err
	}()
	select {
	case <-arrived:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到升级请求")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消拨号返回 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("取消后仍在等 HTTP 升级响应")
	}
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("对端的升级连接未关闭")
	}
}

func TestDialContextEndsAfterUpgrade(t *testing.T) {
	_, url := startHelloPeer(t, wsTestService)
	ctx, cancel := context.WithCancel(t.Context())
	c, err := Dial(ctx, url)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Call(wsCtx(t), helloAuthEchoCall(t, ServiceRef("caller"))); err != nil {
		t.Fatalf("取消已结束的拨号影响连接复用 %v", err)
	}
}

func TestCancelledBeforeHandshake(t *testing.T) {
	peer, url := startHelloPeer(t, wsTestService)
	c := wsDialClient(t, url)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := helloAuthEchoCall(t, ServiceRef("caller"))
	if _, err := c.Call(ctx, f); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的调用返回 %v", err)
	}
	if _, err := c.Stream(ctx, f); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的流返回 %v", err)
	}
	if got := peer.frameCount(); got != 0 || c.Handshook() {
		t.Fatalf("已取消的请求触发握手或发送，收到 %d 帧", got)
	}
}

func TestCloseInterruptsHandshakeWaiter(t *testing.T) {
	peer, url := startHelloPeer(t, wsTestService)
	blocked, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	c := wsDialClient(t, url, WithHelloAuthSigner(func(req HelloRequest) (*HelloAuth, error) {
		close(blocked)
		<-release
		return nil, ErrConnClosed
	}))
	f := helloAuthEchoCall(t, ServiceRef("caller"))
	result := make(chan error, 1)
	go func() {
		_, err := c.Call(t.Context(), f)
		result <- err
	}()
	select {
	case <-blocked:
	case <-time.After(wsTestTimeout):
		t.Fatal("没有开始握手")
	}
	_ = c.Close()
	select {
	case err := <-result:
		if !errors.Is(err, ErrConnClosed) || peer.frameCount() != 0 {
			t.Fatalf("握手期间关闭返回 %v，发出 %d 帧", err, peer.frameCount())
		}
	case <-time.After(time.Second):
		t.Fatal("关闭后仍在等待握手")
	}
}

func TestCancelDuringSharedHandshake(t *testing.T) {
	peer, url := startHelloPeer(t, wsTestService)
	started, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	var count atomic.Int32
	seed, _ := helloAuthKey(t)
	signer := &helloTestSigner{seed: seed, name: "caller", clk: newHelloTestClock()}
	c := wsDialClient(t, url, WithHelloAuthSigner(func(h HelloRequest) (*HelloAuth, error) {
		if count.Add(1) == 1 {
			close(started)
		}
		<-gate
		return signer.sign(h)
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	call := func(ctx context.Context, stream bool) <-chan error {
		f := helloAuthEchoCall(t, ServiceRef("caller"))
		done := make(chan error, 1)
		go func() {
			var err error
			if stream {
				_, err = c.Stream(ctx, f)
			} else {
				_, err = c.Call(ctx, f)
			}
			done <- err
		}()
		return done
	}
	first := call(ctx, false)
	select {
	case <-started:
	case <-time.After(wsTestTimeout):
		t.Fatal("握手没有开始")
	}
	survivor := call(wsCtx(t), false)
	waitCtx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	second, third := call(waitCtx, false), call(waitCtx, true)
	cancel()
	expect := func(label string, result <-chan error, want error) {
		t.Helper()
		select {
		case err := <-result:
			if !errors.Is(err, want) {
				t.Errorf("%s 返回 %v，期望 %v", label, err, want)
			}
		case <-time.After(time.Second):
			t.Errorf("%s 被同连接握手阻塞", label)
			release()
		}
	}
	expect("发起者", first, context.Canceled)
	expect("等待者", second, context.DeadlineExceeded)
	expect("等待流", third, context.DeadlineExceeded)
	release()
	expect("未取消的调用", survivor, nil)
	expect("后续复用", call(wsCtx(t), false), nil)
	if got := peer.frameCount(); got != 3 || count.Load() != 1 {
		t.Fatalf("期望一次握手和两次有效调用，实际 %d 帧，签名 %d 次", got, count.Load())
	}
}

func TestCancelAfterHandshake(t *testing.T) {
	peer, url := startHelloPeer(t, wsTestService)
	c := wsDialClient(t, url)
	f := func() Frame { return helloAuthEchoCall(t, ServiceRef("caller")) }
	if _, err := c.Call(wsCtx(t), f()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Call(ctx, f()); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的调用返回 %v", err)
	}
	if _, err := c.Stream(ctx, f()); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的流返回 %v", err)
	}
	if _, err := c.Call(wsCtx(t), f()); err != nil {
		t.Fatal(err)
	}
	if got := peer.frameCount(); got != 3 {
		t.Fatalf("期望一次握手和两次有效调用，实际 %d 帧", got)
	}
}

func TestCancelDuringQueuedWrite(t *testing.T) {
	peer, url := startHelloPeer(t, wsTestService)
	c := wsDialClient(t, url)
	f := func() Frame { return helloAuthEchoCall(t, ServiceRef("caller")) }
	if _, err := c.Call(wsCtx(t), f()); err != nil {
		t.Fatal(err)
	}
	c.writing <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	errs := make(chan error, 2)
	call, stream := f(), f()
	go func() { _, err := c.Call(ctx, call); errs <- err }()
	go func() { _, err := c.Stream(ctx, stream); errs <- err }()
	for range 2 {
		select {
		case err := <-errs:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("排队时超时返回 %v", err)
			}
		case <-time.After(time.Second):
			<-c.writing
			t.Fatal("排队写入未响应取消")
		}
	}
	<-c.writing
	if _, err := c.Call(wsCtx(t), f()); err != nil {
		t.Fatal(err)
	}
	if got := peer.frameCount(); got != 3 {
		t.Fatalf("握手与两次正常调用应共 3 帧，实际 %d 帧", got)
	}
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if len(c.streams)+len(c.pending)+len(c.abandoned) != 0 {
		t.Fatal("排队取消后仍保留等待中的调用")
	}
}
