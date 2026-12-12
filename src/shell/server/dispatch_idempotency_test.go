package server

// 派发重放缓存的包内测试：键的形状（不同调用方不混）、命中与保序、过期失效、放弃后可重试。
// 真 WS 上的端到端行为见 ../tests/report_routing_test.go 的 TestDuplicateDispatchRunsOnce。

import (
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// TestDispatchKeyShape：键 = 调用方身份 + method + 幂等键；没有幂等键的帧不走缓存。
func TestDispatchKeyShape(t *testing.T) {
	a := spv2.Frame{From: spv2.ServiceRef("boss-a"), Method: "run", IdempotencyKey: "call-1"}
	b := spv2.Frame{From: spv2.ServiceRef("boss-b"), Method: "run", IdempotencyKey: "call-1"}
	if dispatchKeyOf(a) == "" {
		t.Fatal("带幂等键的帧应算出非空键")
	}
	if dispatchKeyOf(a) == dispatchKeyOf(b) {
		t.Fatal("不同调用方的同一个幂等键不能算同一次派发")
	}
	if got := dispatchKeyOf(spv2.Frame{From: spv2.ServiceRef("boss-a"), Method: "run"}); got != "" {
		t.Fatalf("没有幂等键的帧不该走缓存，实际键 %q", got)
	}
	if got := dispatchKeyOf(spv2.Frame{From: spv2.ServiceRef("boss-a"), Method: "run", IdempotencyKey: "  "}); got != "" {
		t.Fatalf("空白幂等键不该走缓存，实际键 %q", got)
	}
}

// TestDispatchReplayHitsAndExpires：命中回原回执；过了保留时长就重新领跑（允许再执行一次）。
func TestDispatchReplayHitsAndExpires(t *testing.T) {
	c := newDispatchIdempotency(time.Minute)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	e, leader := c.begin("k")
	if !leader {
		t.Fatal("第一次派发应当是领跑者")
	}
	res := protocol.ShellRunResult{ItemID: "item-1", Phase: "queued"}
	c.complete(e, res)

	hit, leader := c.begin("k")
	if leader {
		t.Fatal("重复派发不该再当领跑者")
	}
	<-hit.ready
	if !hit.ok || hit.res != res {
		t.Fatalf("重复派发应拿回原受理回执: ok=%v res=%+v", hit.ok, hit.res)
	}

	now = now.Add(2 * time.Minute) // 超过 ttl
	if _, leader := c.begin("k"); !leader {
		t.Fatal("过期的派发不该再被重放")
	}
}

// TestDispatchAbandonAllowsRetry：没受理成的领跑不缓存结论，下一次派发仍能领跑。
func TestDispatchAbandonAllowsRetry(t *testing.T) {
	c := newDispatchIdempotency(time.Minute)
	e, leader := c.begin("k")
	if !leader {
		t.Fatal("第一次派发应当是领跑者")
	}
	c.abandon("k", e)
	<-e.ready
	if e.ok {
		t.Fatal("放弃的派发不该留下受理回执")
	}
	if _, leader := c.begin("k"); !leader {
		t.Fatal("放弃之后同一幂等键应能重新领跑")
	}
}
