package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func poolEcho(ctx context.Context, s *Service, name, work string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := s.Call(ctx, name, "echo", "hi", work)
		done <- err
	}()
	return done
}

func poolAwait[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(2 * time.Second):
		t.Fatalf("等待%s超时", what)
		var zero T
		return zero
	}
}

func TestPoolReplacesClosedConnectionBeforeLastRelease(t *testing.T) {
	addr, frames := startPoolPeer(t, "peer", nil)
	caller := newPoolCaller(t, Config{
		PoolMaxTotal: 1, PoolMaxPerTarget: 1, PoolMaxInflightPerConn: 2,
	})
	callerRoster(caller, "peer", addr)
	echo := func(work string) {
		t.Helper()
		if err := poolAwait(t, poolEcho(t.Context(), caller, "peer", work), work); err != nil {
			t.Fatalf("%s: %v", work, err)
		}
		if f := poolAwait(t, frames, work); f.Work != work {
			t.Fatalf("收到 %q，期望 %q", f.Work, work)
		}
	}
	echo("warm")

	// 连接已完成握手。固定在断线已被观测、上一次借用仍未归还的窗口。
	old, err := caller.pool.acquire(t.Context(), caller.pool.target(spv2Addr(addr)))
	if err != nil {
		t.Fatal(err)
	}
	_ = old.client.Close()
	poolAwait(t, old.client.Done(), "旧连接断开")
	echo("new")
	caller.pool.release(old)
	echo("after")
	if got := poolMetric(t, caller, metricPoolDials); got != 2 {
		t.Fatalf("应只补拨一次，实际共拨号 %v 次", got)
	}
	if got := poolMetric(t, caller, metricPoolStale); got != 1 || len(frames) != 0 {
		t.Fatalf("失效计数 %v，额外业务帧 %d", got, len(frames))
	}
}

func TestPoolShutdownFindsRetiredConnection(t *testing.T) {
	gate := make(chan struct{})
	defer close(gate)
	addr, frames := startPoolPeer(t, "peer", func(c *spv2.Call) {
		<-gate
		_ = c.Reply("ok")
	})
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", addr)
	done := poolEcho(t.Context(), caller, "peer", "sent")
	poolAwait(t, frames, "业务帧")
	client := caller.pool.poolSnapshot(spv2Addr(addr))[0].client

	caller.storeRoster(protocol.RosterPayload{})
	select {
	case <-client.Done():
		t.Fatal("仅名册摘除就打断了在途调用")
	default:
	}
	caller.Shutdown()
	poolAwait(t, client.Done(), "关停时关闭旧连接")
	if err := poolAwait(t, done, "在途调用退出"); !spv2.IsCode(err, spv2.CodeUnavailable) {
		t.Fatalf("应返回送达结果未知，得到 %v", err)
	}
	if len(frames) != 0 {
		t.Fatal("关停后重复发出了业务帧")
	}
}

func TestPoolShutdownCancelsDial(t *testing.T) {
	arrived, left, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	first := sync.OnceFunc(func() { close(arrived) })
	disconnected := sync.OnceFunc(func() { close(left) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first()
		select {
		case <-r.Context().Done():
			disconnected()
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", "ws"+strings.TrimPrefix(server.URL, "http"))
	done := poolEcho(t.Context(), caller, "peer", "opening")
	poolAwait(t, arrived, "升级请求")
	caller.Shutdown()
	if err := poolAwait(t, done, "拨号退出"); !spv2.IsCode(err, spv2.CodeUnavailable) {
		t.Fatalf("服务关停返回 %v", err)
	}
	poolAwait(t, left, "对端观测断开")
	if got := poolMetric(t, caller, metricPoolDials); got != 1 {
		t.Fatalf("关停重拨，拨号次数 %v", got)
	}
}

func TestPoolLateDialCannotCrossRosterChange(t *testing.T) {
	addr, frames := startPoolPeer(t, "peer", nil)
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", addr)

	// 复现升级成功、还没交回池时，地址先离线再重新上线。
	held := make(chan *spv2.Client, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	dial := caller.pool.dial
	var attempts atomic.Int32
	caller.pool.dial = func(ctx context.Context, target string) (*spv2.Client, error) {
		c, err := dial(ctx, target)
		if attempts.Add(1) == 1 && err == nil {
			held <- c
			<-release
		}
		return c, err
	}
	done := poolEcho(t.Context(), caller, "peer", "old")
	old := poolAwait(t, held, "首次拨号")
	caller.storeRoster(protocol.RosterPayload{})
	callerRoster(caller, "peer", addr)
	unblock()
	if err := poolAwait(t, done, "旧拨号返回"); !spv2.IsCode(err, spv2.CodeUnavailable) {
		t.Fatalf("旧代请求应在发送前退出，得到 %v", err)
	}
	poolAwait(t, old.Done(), "废弃迟到连接")
	if err := poolAwait(t, poolEcho(t.Context(), caller, "peer", "new"), "新调用"); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 || len(frames) != 1 || (<-frames).Work != "new" {
		t.Fatal("跨代复用或重发了旧请求")
	}
}

type whileEncoding func()

func (f whileEncoding) MarshalMsgpack() ([]byte, error) {
	f()
	return protocol.EncodePayload("hi")
}

func TestPoolRosterLeaseCoversEncoding(t *testing.T) {
	addr, frames := startPoolPeer(t, "peer", nil)
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", addr)
	payload := whileEncoding(func() {
		caller.storeRoster(protocol.RosterPayload{})
		callerRoster(caller, "peer", addr)
	})
	_, err := caller.CallWithHeader(t.Context(), "peer", "echo", payload, "old", CallHeader{CallID: "c-1"})
	if !spv2.IsCode(err, spv2.CodeUnavailable) || len(frames) != 0 || poolMetric(t, caller, metricPoolDials) != 0 {
		t.Fatalf("编码时名册已换代，旧请求仍被拨号或派发，err=%v", err)
	}
}

func TestPoolDropsUnfinishedHandshakeOnRemoval(t *testing.T) {
	addr, frames := startPoolPeer(t, "peer", nil)
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", addr)
	removed := make(chan struct{})
	remove := sync.OnceFunc(func() {
		caller.storeRoster(protocol.RosterPayload{})
		close(removed)
	})
	caller.pool.dial = func(ctx context.Context, addr string) (*spv2.Client, error) {
		return spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
			remove()
			return caller.signHello(req)
		}))
	}
	err := poolAwait(t, poolEcho(t.Context(), caller, "peer", "old"), "握手结束")
	// 关连接会先唤醒调用方，等更新名册的一方也完成，才能断言两条清理路径的总计数。
	poolAwait(t, removed, "名册变更完成")
	if !spv2.IsCode(err, spv2.CodeUnavailable) || len(frames) != 0 || poolMetric(t, caller, metricPoolDials) != 1 {
		t.Fatalf("握手期间已下线，不应派发业务或重拨，err=%v", err)
	}
	if got := poolMetric(t, caller, metricPoolStale); got != 1 {
		t.Fatalf("同一条握手连接应只计一次失效，得到 %v", got)
	}
}

func TestPoolDoesNotRetryExplicitRefusal(t *testing.T) {
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", "ws://127.0.0.1:1")
	caller.pool.dial = func(ctx context.Context, target string) (*spv2.Client, error) {
		return nil, spv2.ErrCode(spv2.CodePermissionDenied, "拒绝接入", false, nil)
	}
	err := poolAwait(t, poolEcho(t.Context(), caller, "peer", "refused"), "拒绝接入")
	if !spv2.IsCode(err, spv2.CodePermissionDenied) || poolMetric(t, caller, metricPoolDials) != 1 {
		t.Fatalf("拒绝接入后不应重拨，err=%v", err)
	}
}

func TestPoolTracksServiceAtReusedAddress(t *testing.T) {
	addr, _ := startPoolPeer(t, "peer", nil)
	caller := newPoolCaller(t, Config{})
	seq := caller.beginCenterConnection()
	revision := int64(0)
	set := func(name, addr, title, pubkey string) {
		revision++
		card := protocol.ServiceCard{Name: name, Addr: addr, Title: title, Pubkey: pubkey}
		if !caller.applyRoster(seq, protocol.RosterPayload{Revision: revision, Services: []protocol.ServiceCard{card}}) {
			t.Fatal("未接受更新的名册")
		}
	}
	set("peer", addr, "旧标题", "key-1")
	if err := poolAwait(t, poolEcho(t.Context(), caller, "peer", "initial"), "首次调用"); err != nil {
		t.Fatal(err)
	}
	old := caller.pool.poolSnapshot(spv2Addr(addr))[0].client
	set("peer", spv2Addr(addr), "新标题", "key-1")
	if err := poolAwait(t, poolEcho(t.Context(), caller, "peer", "same"), "标题更新后复用"); err != nil {
		t.Fatal(err)
	}
	if poolMetric(t, caller, metricPoolDials) != 1 {
		t.Fatal("标题更改或地址等价写法不应导致重连")
	}
	set("peer", addr, "新标题", "key-2")
	poolAwait(t, old.Done(), "公钥变化后关闭旧连接")
	if err := poolAwait(t, poolEcho(t.Context(), caller, "peer", "fresh"), "换代后新调用"); err != nil {
		t.Fatal(err)
	}
	old = caller.pool.poolSnapshot(spv2Addr(addr))[0].client
	// 相同地址只收到一份替换后的完整快照，中间没有空名册。
	set("other", addr, "新服务", "key-2")
	select {
	case <-old.Done():
	default:
		t.Fatal("另一服务接手地址，池中仍有旧身份握手的连接")
	}
}
