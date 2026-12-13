package service

// 骨架接上 SPv2 幂等重放缓存的验收（见 spv2_bridge.go 的 buildSPv2）：
//   - 名片上声明 idempotent:true 的 method，同一调用方用同一 idempotency_key 重发时
//     处理器只执行一次，两次回执相同（重放的是原回执）；
//   - 未声明 idempotent 的 method 即使带键也每次执行（负向对照）；
//   - 没带幂等键的 call 不重放（旧调用方 / 直调保持原语义）；
//   - Config.IdempotencyTTL 真的驱动保留时长（覆盖默认值），过期的键重新执行。

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

// idemServer 是带计数处理器的骨架服务：每次真正执行处理器，回执里的 n 就 +1。
// 于是「重放」看 n 是否停在 1，「没执行」看 n 是否增长——都从回执里取证。
type idemServer struct {
	client *spv2.Client
	calls  atomic.Int64
}

func newIdemServer(t *testing.T, cfg Config, idempotent bool) *idemServer {
	t.Helper()
	if cfg.Name == "" {
		cfg.Name = "peer"
	}
	if cfg.SecretFile == "" {
		cfg.SecretFile = "-"
	}
	if cfg.KeyFile == "" {
		cfg.KeyFile = "-"
	}
	is := &idemServer{}
	peer := New(cfg)
	// strict：对端要能用 caller 的公钥验 hello，客户端也要用同一把私钥签名。
	callerID := newTestIdentity(t)
	trustKey(peer, "caller", callerID.pub)
	peer.HandleNative(spv2.Method{
		Name: "count", Tool: true, Idempotent: idempotent,
		Input: genericSchema(), Output: genericSchema(),
	}, func(_ context.Context, call *spv2.Call) error {
		n := is.calls.Add(1)
		// 回执里带执行序号：重放若又执行了一次，序号会变成 2，测试就能看见。
		return call.Reply(map[string]int64{"n": n})
	})
	if err := peer.buildSPv2(); err != nil {
		t.Fatalf("生成 SPv2 服务端: %v", err)
	}
	ts := httptest.NewServer(peer.spv2Srv.Handler())
	t.Cleanup(ts.Close)
	is.client = dialAsTest(t, "ws"+strings.TrimPrefix(ts.URL, "http"), "caller", callerID)
	return is
}

// dispatch 发一帧 count 并解出执行序号；key 为空表示这一帧不带幂等键。
func (is *idemServer) dispatch(t *testing.T, key string) int64 {
	t.Helper()
	f, err := spv2.NewCall("w-idem", spv2.ServiceRef("caller"), spv2.ServiceRef("peer"), "count", map[string]any{})
	if err != nil {
		t.Fatalf("构造 call 帧: %v", err)
	}
	f.IdempotencyKey = key
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out map[string]int64
	if err := is.client.CallDecode(ctx, f, &out); err != nil {
		t.Fatalf("count 调用失败: %v", err)
	}
	return out["n"]
}

// TestIdempotentMethodReplaysOriginalReply：声明 idempotent 的 method，同键两次 call
// 只执行一次处理器、两次回执相同（且就是第一次的原回执，不是重新生成的结果）。
func TestIdempotentMethodReplaysOriginalReply(t *testing.T) {
	is := newIdemServer(t, Config{}, true)
	first := is.dispatch(t, "k-1")
	second := is.dispatch(t, "k-1")
	if first != 1 {
		t.Fatalf("第一次 call 应执行处理器（执行序号 1），实际 %d", first)
	}
	if second != first {
		t.Fatalf("同一幂等键的重复 call 应回原回执: first=%d second=%d", first, second)
	}
	if n := is.calls.Load(); n != 1 {
		t.Fatalf("处理器执行了 %d 次，want 1（重放时不得再执行）", n)
	}
}

// TestNonIdempotentMethodIsNotReplayed：未声明 idempotent 的 method 是负向对照——
// 即使带着同一个幂等键，每次也必须真的执行（把名片门控删掉，这里会停在 1）。
func TestNonIdempotentMethodIsNotReplayed(t *testing.T) {
	is := newIdemServer(t, Config{}, false)
	first := is.dispatch(t, "k-1")
	second := is.dispatch(t, "k-1")
	if first != 1 || second != 2 {
		t.Fatalf("未声明 idempotent 的 method 应执行两次: first=%d second=%d", first, second)
	}
	if n := is.calls.Load(); n != 2 {
		t.Fatalf("处理器执行了 %d 次，want 2", n)
	}
}

// TestCallWithoutKeyIsNotReplayed：声明了 idempotent 但帧没带幂等键时不重放。
func TestCallWithoutKeyIsNotReplayed(t *testing.T) {
	is := newIdemServer(t, Config{}, true)
	first := is.dispatch(t, "")
	second := is.dispatch(t, "")
	if first != 1 || second != 2 {
		t.Fatalf("没有幂等键的 call 不该被重放: first=%d second=%d", first, second)
	}
	if n := is.calls.Load(); n != 2 {
		t.Fatalf("处理器执行了 %d 次，want 2", n)
	}
}

// TestIdempotencyTTLConfigDrivesCache：Config.IdempotencyTTL 不是摆设——保留时长内
// 同键重放，过了保留时长就重新执行。默认值（1h）另见 spv2 包自己的用例。
func TestIdempotencyTTLConfigDrivesCache(t *testing.T) {
	is := newIdemServer(t, Config{IdempotencyTTL: 100 * time.Millisecond}, true)
	if got := is.dispatch(t, "k-ttl"); got != 1 {
		t.Fatalf("第一次 call 应执行（执行序号 1），实际 %d", got)
	}
	if got := is.dispatch(t, "k-ttl"); got != 1 {
		t.Fatalf("保留时长内应重放原回执（执行序号 1），实际 %d", got)
	}
	time.Sleep(250 * time.Millisecond) // 超过 100ms 的保留时长
	if got := is.dispatch(t, "k-ttl"); got != 2 {
		t.Fatalf("过了保留时长应重新执行（执行序号 2），实际 %d（Config.IdempotencyTTL 未生效？）", got)
	}
}
