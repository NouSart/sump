package service

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func TestPoolReclaimsIdleSlotAcrossTargets(t *testing.T) {
	first, _ := startPoolPeer(t, "first", nil)
	second, _ := startPoolPeer(t, "second", nil)
	caller := newPoolCaller(t, Config{PoolMaxTotal: 1, PoolAcquireTimeout: 250 * time.Millisecond})
	caller.storeRoster(protocol.RosterPayload{Services: []protocol.ServiceCard{
		{Name: "first", Addr: first}, {Name: "second", Addr: second},
	}})
	if err := poolAwait(t, poolEcho(t.Context(), caller, "first", "one"), "第一个目标"); err != nil {
		t.Fatal(err)
	}
	old := caller.pool.poolSnapshot(spv2Addr(first))[0].client
	if err := poolAwait(t, poolEcho(t.Context(), caller, "second", "two"), "第二个目标"); err != nil {
		t.Fatalf("空闲连接占满了全局名额 %v", err)
	}
	poolAwait(t, old.Done(), "回收第一条空闲连接")
	if got := poolMetric(t, caller, metricPoolExhausted); got != 0 {
		t.Fatalf("空闲回收不应记为资源耗尽，得到 %v", got)
	}
}

func TestPoolRetiredCallStillCountsUntilReply(t *testing.T) {
	gate := make(chan struct{})
	first, frames := startPoolPeer(t, "first", func(c *spv2.Call) {
		<-gate
		_ = c.Reply("ok")
	})
	second, next := startPoolPeer(t, "second", nil)
	caller := newPoolCaller(t, Config{PoolMaxTotal: 1, PoolAcquireTimeout: 5 * time.Second})
	callerRoster(caller, "first", first)
	old := poolEcho(t.Context(), caller, "first", "inflight")
	poolAwait(t, frames, "第一条业务帧")
	callerRoster(caller, "second", second)
	waiting := poolEcho(t.Context(), caller, "second", "waiting")
	func() {
		defer close(gate)
		deadline := time.Now().Add(time.Second)
		for {
			p := caller.pool
			p.mu.Lock()
			queued := p.capacity != nil && p.total == 1
			p.mu.Unlock()
			if queued {
				break
			}
			if time.Now().After(deadline) || len(next) != 0 {
				t.Fatal("旧调用仍在途，新目标应等待全局名额")
			}
			runtime.Gosched()
		}
	}()
	if err := poolAwait(t, old, "原调用顺利完成"); err != nil {
		t.Fatal(err)
	}
	if err := poolAwait(t, waiting, "下一目标获得名额"); err != nil {
		t.Fatal(err)
	}
	if got := poolAwait(t, next, "第二个目标收到业务"); got.Work != "waiting" {
		t.Fatalf("收到了其他调用 %v", got.Work)
	}
	caller.Shutdown()
	p := caller.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.total != 0 || len(p.subs) != 0 {
		t.Fatalf("关停后还持有 %d 个名额、%d 个地址组", p.total, len(p.subs))
	}
}

func TestPoolWaitersRespectDeadlineAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dials := 0
		p := newConnPool(poolDefaults(Config{PoolMaxTotal: 1}), func(ctx context.Context, addr string) (*spv2.Client, error) {
			dials++
			<-ctx.Done()
			return nil, ctx.Err()
		}, nil)
		defer p.closeAll()
		request := func(ctx context.Context, addr string) <-chan error {
			result := make(chan error, 1)
			go func() {
				_, err := p.acquire(ctx, p.target(addr))
				result <- err
			}()
			synctest.Wait()
			return result
		}
		dialing := request(t.Context(), "dialing")
		ctx, cancel := context.WithCancel(t.Context())
		expiring := request(ctx, "cancel-me")
		cancel()
		if !errors.Is(<-expiring, context.Canceled) {
			t.Fatal("等候全局名额时不能取消")
		}
		start := time.Now()
		if err := <-request(t.Context(), "timeout"); !spv2.IsCode(err, spv2.CodeResourceExhausted) || time.Since(start) != p.opts.acquireTimeout {
			t.Fatalf("等待超时应返回资源耗尽且不能拨号 %v", err)
		}
		same := request(t.Context(), "dialing")
		other := request(t.Context(), "other")
		p.closeAll()
		for _, result := range []<-chan error{dialing, same, other} {
			if err := <-result; !spv2.IsCode(err, spv2.CodeUnavailable) {
				t.Fatalf("关停时仍有调用未退出 %v", err)
			}
		}
		if dials != 1 || p.total != 0 || len(p.subs) != 0 {
			t.Fatalf("拨号 %d 次，关停后仍有 %d 个名额和 %d 个地址组", dials, p.total, len(p.subs))
		}
	})
}

func TestPoolWakesOtherTargetsAfterFailedDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialFailed := errors.New("拨号未建立")
		gate := make(chan struct{})
		p := newConnPool(poolDefaults(Config{PoolMaxTotal: 1}), func(ctx context.Context, addr string) (*spv2.Client, error) {
			if addr == "first" {
				<-gate
			}
			return nil, dialFailed
		}, nil)
		defer p.closeAll()
		acquire := func(addr string) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := p.acquire(t.Context(), p.target(addr))
				done <- err
			}()
			synctest.Wait()
			return done
		}
		first := acquire("first")
		start := time.Now()
		second := acquire("second")
		select {
		case <-second:
			t.Fatal("首次拨号仍在占用名额，第二次拨号不应开始")
		default:
		}
		close(gate)
		if !errors.Is(<-first, dialFailed) || !errors.Is(<-second, dialFailed) {
			t.Fatal("首个拨号归还名额后第二个目标没有获得拨号机会")
		}
		if spent := time.Since(start); spent != 0 {
			t.Fatalf("全局名额已归还，另一目标仍等待 %v", spent)
		}
	})
}

func TestPoolReleasesRetiredAddresses(t *testing.T) {
	caller := newPoolCaller(t, Config{})
	const target = "ws://127.0.0.1:1"
	callerRoster(caller, "peer", target)
	_, old, err := caller.resolveTarget("peer")
	if err != nil {
		t.Fatal(err)
	}
	caller.storeRoster(protocol.RosterPayload{})
	caller.pool.mu.Lock()
	count := len(caller.pool.subs)
	caller.pool.mu.Unlock()
	if count != 0 {
		t.Fatalf("摘除后残留 %d 个空地址组", count)
	}
	callerRoster(caller, "peer", target)
	if _, err := caller.pool.acquire(t.Context(), old); !spv2.IsCode(err, spv2.CodeUnavailable) || poolMetric(t, caller, metricPoolDials) != 0 {
		t.Fatalf("释放地址组后旧调用仍可拨号 %v", err)
	}
}
