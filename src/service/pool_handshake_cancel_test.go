package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

func TestPoolCancelWhileHandshaking(t *testing.T) {
	peer, received := startPoolPeer(t, "peer", nil)
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", peer)
	started, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	begin := sync.OnceFunc(func() { close(started) })
	caller.pool.dial = func(ctx context.Context, addr string) (*spv2.Client, error) {
		return spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
			begin()
			<-gate
			return caller.signHello(req)
		}))
	}

	parent, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	run := func(ctx context.Context, work string) <-chan error {
		out := make(chan error, 1)
		go func() {
			_, err := caller.Call(ctx, "peer", "echo", "hi", work)
			out <- err
		}()
		return out
	}
	cancelCtx, cancel := context.WithCancel(parent)
	defer cancel()
	first := run(cancelCtx, "withdrawn")
	select {
	case <-started:
	case <-parent.Done():
		t.Fatal("连接未开始握手")
	}
	other := run(parent, "survivor")
	for poolMetric(t, caller, metricPoolReuses) == 0 {
		if parent.Err() != nil {
			t.Fatal("第二个调用未复用连接")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消结果 %v", err)
		}
	case <-time.After(time.Second):
		t.Error("取消后仍在等握手")
	}
	release()
	if err := <-other; err != nil {
		t.Fatalf("同连接另一项调用失败 %v", err)
	}
	if err := <-run(parent, "after"); err != nil {
		t.Fatal(err)
	}
	if got := poolMetric(t, caller, metricPoolDials); got != 1 {
		t.Errorf("拨号 %v 次，期望 1 次", got)
	}
	got := map[string]int{}
	for len(received) > 0 {
		got[(<-received).Work]++
	}
	if len(got) != 2 || got["survivor"] != 1 || got["after"] != 1 {
		t.Fatalf("工作实际派发次数 %v", got)
	}
}
