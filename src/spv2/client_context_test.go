package spv2

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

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
	if len(c.streams)+len(c.pending) != 0 {
		t.Fatal("排队取消后仍保留等待中的调用")
	}
}
