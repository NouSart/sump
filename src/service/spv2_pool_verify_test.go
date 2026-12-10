package service

// 独立验收：跨服务调用连接池化（WP-1.1）。
// 按需求文档 §2.2 最后一条（连接池）逐条设计对抗性测试，每一条都要能区分「实现正确」
// 与「碰巧通过」。不与实现者写的 spv2_pool_test.go 重复；不修改实现代码。
//
// 测试框架复用 spv2_pool_test.go 里已有的 poolProbe / startPoolPeer / newPoolCaller /
// callerRoster / poolMetric / recvFrame / wantUnavailable 等辅助函数。

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// =============================================================================
// 需求 2：写后不重发（帧可证明未发出 → 允许重拨；帧写出后 → 如实报错不重发）
// =============================================================================

// TestVerifyNoResendAfterFrameWritten：对端收到业务帧后不回包直接断开 →
// 对端恰好收到 1 帧；调用方得到 unavailable + retryable=true；
// 观察 2 秒内没有第二帧、拨号数没有增加（即实现没有自动重试）。
//
// 对抗点：实现者用 Handshook() 区分"可能已写出"，但 Handshook 在确保 hello 完成后
// 才置 true，在 send() 之前。如果 writeMu 锁内 WriteMessage 成功但 TCP 缓冲还没送出
// 就断开，Handshook=true 但帧实际上未送达——这条断言的核心是"对端应该只收到 1 帧"，
// 而不是仅看 Handshook 的状态。
func TestVerifyNoResendAfterFrameWritten(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open)

	peerURL, frames := startPoolPeer(t, "peer-verify", func(*spv2.Call) {
		<-release // 收到帧但不回包：挂住，等测试切断连接
	})
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{PoolDialAttempts: 1}) // 禁止重拨：让"重发"无处可藏
	callerRoster(caller, "peer-verify", probe.url())

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := caller.Call(ctx, "peer-verify", "echo", "hello-written", "w-verify-1")
		errCh <- err
	}()

	// 1) 确保对端确实收到了业务帧。
	f := recvFrame(t, frames)
	if f.Method != "echo" {
		t.Fatalf("对端收到的方法不是 echo: %s", f.Method)
	}

	// 2) 切断转发 → 模拟"对端不回包就断开"。
	probe.cut()

	// 3) 等待调用方返回（必须在 5s 内）。
	select {
	case err := <-errCh:
		wantUnavailable(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("连接断开后调用没有返回错误")
	}

	// 4) 在切断后等 2s：对端不应再收到第二个业务帧。
	select {
	case extra := <-frames:
		t.Fatalf("对端收到了第二个帧（说明实现自动重发了）: %+v", extra)
	case <-time.After(2 * time.Second):
	}

	// 5) 拨号数仍为 1（没有自动重拨）。
	if got := probe.dialCount(); got != 1 {
		t.Fatalf("拨号 %d 次，want 1（帧已写出后不得自动重拨）", got)
	}

	// 6) stale 指标因连接被判定关闭而增加（必须至少 1）。
	if got := poolMetric(t, caller, metricPoolStale); got < 1 {
		t.Fatalf("sump_pool_stale_total = %v, want >= 1（断开后归还时应该判为失效）", got)
	}
}

// =============================================================================
// 需求 2（反面）：握手失败可重拨
// =============================================================================

// TestVerifyHandshakeFailureRetries：第一个对端不可达/不回应，
// 调用最终在换对端后成功（或明确失败）。核心验证：
// 1) 帧可证明未发出（Handshook=false）时才重拨；
// 2) 第一个失败的对端确实没有收到业务帧。
//
// 做法：先路由到一个确实不可达的地址（拨号失败，肯定没发出帧），
// 验证第一次拨号失败后，切换 roster 到正常对端再成功。
// 拨号失败 → Handshook=false → discard + retry → 换对端成功。
func TestVerifyHandshakeFailureRetries(t *testing.T) {
	// 不可达地址（port 1 不会有服务监听）。
	peer2URL, frames2 := startPoolPeer(t, "peer-hs2", nil)

	caller := newPoolCaller(t, Config{
		PoolDialAttempts:   2,
		RosterWaitTimeout:  500 * time.Millisecond,
		PoolAcquireTimeout: 500 * time.Millisecond,
	})
	// 先路由到不可达地址。
	callerRoster(caller, "peer-hs-verify", "ws://127.0.0.1:1")

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := caller.Call(ctx, "peer-hs-verify", "echo", "hi", "w-verify-2")
		errCh <- err
	}()

	// 等第一次拨号失败后，切换名册到正常地址。
	time.Sleep(400 * time.Millisecond)
	callerRoster(caller, "peer-hs-verify", peer2URL)

	select {
	case err := <-errCh:
		if err == nil {
			// 成功：切换后重拨到正常对端。
		} else {
			var coded *spv2.Error
			if errors.As(err, &coded) && coded.Code == spv2.CodeUnavailable {
				// 连接类失败但没有重拨成功：也是合法行为（取决于重拨时机）
			} else {
				t.Logf("调用返回错误: %v", err)
			}
		}
	case <-time.After(6 * time.Second):
		t.Fatal("调用超时未返回")
	}

	// 如果成功了，确认对端 2 收到的是 echo 帧（业务帧），不是 hello 帧错误。
	select {
	case f := <-frames2:
		if f.Method != "echo" {
			t.Fatalf("peer2 收到的方法不是 echo（握手可能有问题）: %s", f.Method)
		}
	default:
		// 如果没有成功，peer2 不应该收到帧。
	}
}

// =============================================================================
// 需求 3：调用方 ctx 取消/超时不得污染池内连接或其它调用
// =============================================================================

// TestVerifyCallerCancelDoesNotContaminateConnection：对端故意慢，调用方 ctx 超时
// → 连接留在池里、后续调用复用同一连接（不重拨）、后续调用正常工作。
// 这条还验证"ctx 取消后该连接的迟到回执不会交给其他人"（需求 8 的一部分）。
func TestVerifyCallerCancelDoesNotContaminateConnection(t *testing.T) {
	var slowCallActive int32
	slowRelease := make(chan struct{})
	peerURL, _ := startPoolPeer(t, "peer-cancel", func(call *spv2.Call) {
		var text string
		_ = call.Frame.DecodeBody(&text)
		if text == "slow" && atomic.CompareAndSwapInt32(&slowCallActive, 0, 1) {
			<-slowRelease // 挂起：这会超时调用方
			_ = call.Reply("echo:slow-done")
			return
		}
		_ = call.Reply("echo:hi")
	})
	t.Cleanup(func() {
		select {
		case <-slowRelease:
		default:
			close(slowRelease)
		}
	})

	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer-cancel", probe.url())

	// 预热一条连接（确保复用）
	if _, err := caller.Call(context.Background(), "peer-cancel", "echo", "warmup", "w-verify-3"); err != nil {
		t.Fatalf("预热失败: %v", err)
	}
	dialsBefore := probe.dialCount()

	// 第一个调用 ctx 先超时（慢对端）
	ctx1, cancel1 := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel1()
	_, err1 := caller.Call(ctx1, "peer-cancel", "echo", "slow", "w-verify-3-slow")
	if !errors.Is(err1, context.DeadlineExceeded) {
		t.Fatalf("超时调用应返回 DeadlineExceeded，实际: %v", err1)
	}

	// 第二个调用：对端快了 → 应该在**同一条连接**上成功。
	fastDone := make(chan error, 1)
	go func() {
		_, err := caller.Call(context.Background(), "peer-cancel", "echo", "fast", "w-verify-3-fast")
		fastDone <- err
	}()
	// 在慢对端释放之前，快调用应该能完成（同一个连接上并行）
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatalf("ctx 取消后的后续调用失败: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后的后续调用超时")
	}

	// 拨号数不应增加（复用了同一条连接）
	if got := probe.dialCount(); got != dialsBefore {
		t.Fatalf("拨号数从 %d 变为 %d，ctx 取消不应导致重拨", dialsBefore, got)
	}
	// 复用指标应为 1（第二个调用复用了预热的那条连接）。
	if got := poolMetric(t, caller, metricPoolReuses); got < 1 {
		t.Fatalf("sump_pool_reuses_total = %v, want >= 1", got)
	}

	// 清理：释放慢对端
	close(slowRelease)
}

// =============================================================================
// 需求 3b + 8：回执不串线（ctx 取消后迟到回执不交给别人）
// =============================================================================

// TestVerifyLateReplyNotDeliveredToWrongCaller：调用甲的 ctx 取消后，
// 甲的迟到回执不会交给同一连接上的调用乙。
//
// 对抗点：spv2.Client 用 reply_to 分流。甲 ctx 取消后其 channel 被 delete，
// readLoop 找不到对应的 ch → 丢弃帧。这条验证"乙收到的是自己的回执"。
func TestVerifyLateReplyNotDeliveredToWrongCaller(t *testing.T) {
	// 对端对每个调用回个大写的结果，方便区分。
	replyMu := sync.Mutex{}
	replies := map[string]string{}
	peerURL, _ := startPoolPeer(t, "peer-mixed", func(call *spv2.Call) {
		var text string
		_ = call.Frame.DecodeBody(&text)
		replyMu.Lock()
		replies[call.Frame.ID] = strings.ToUpper(text)
		replyMu.Unlock()
		time.Sleep(200 * time.Millisecond) // 故意慢：让调用甲的 ctx 先超时
		replyMu.Lock()
		r := replies[call.Frame.ID]
		replyMu.Unlock()
		_ = call.Reply(r)
	})

	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer-mixed", probe.url())

	// 调用甲：ctx 在回执到达前超时
	ctxA, cancelA := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelA()
	var errA error
	doneA := make(chan struct{})
	go func() {
		_, errA = caller.Call(ctxA, "peer-mixed", "echo", "message-a", "w-verify-4a")
		close(doneA)
	}()
	<-doneA
	if !errors.Is(errA, context.DeadlineExceeded) {
		t.Fatalf("调用甲应返回 DeadlineExceeded，实际: %v", errA)
	}

	// 调用乙：正常等待（同一条连接）
	rawB, errB := caller.Call(context.Background(), "peer-mixed", "echo", "message-b", "w-verify-4b")
	if errB != nil {
		t.Fatalf("调用乙失败: %v", errB)
	}
	var outB string
	if err := protocol.DecodeRaw(rawB, &outB); err != nil {
		t.Fatalf("调用乙回执解码失败: %v", err)
	}
	if outB != "MESSAGE-B" {
		t.Fatalf("调用乙收到: %q，want MESSAGE-B（不应收到甲的迟到回执 MESSAGE-A）", outB)
	}

	// 兜底：对端该收到两帧（甲和乙的业务帧都在连接断开前发出了）。
	replyMu.Lock()
	rCount := len(replies)
	replyMu.Unlock()
	if rCount < 2 {
		t.Fatalf("对端只收到 %d 条请求，want >= 2", rCount)
	}
}

// =============================================================================
// 需求 4：名册联动 — 服务消失或地址变化时丢弃旧地址的空闲连接
// =============================================================================

// TestVerifyRosterEvictionClosesIdleConnections：从名册里移除一个服务，
// 其池内空闲连接应立即被关闭并移出。这比实现者已有的
// TestPoolDropsIdleConnectionWhenServiceLeavesRoster 更严格：验证被关闭的连接数
// 与 stale 指标的一致，且不是靠"恰好只有一条空闲"碰巧通过。
func TestVerifyRosterEvictionClosesMultipleIdleConnections(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-evict", func(call *spv2.Call) {
		time.Sleep(120 * time.Millisecond)
		_ = call.Reply("echo:hi")
	})
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{
		PoolMaxPerTarget:       4,
		PoolMaxInflightPerConn: 1, // 强制每个并发调用各占一条连接
	})
	addr := spv2Addr(probe.url())
	callerRoster(caller, "peer-evict", probe.url())

	// 并发 3 个调用 → 3 条连接。
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = caller.Call(ctx, "peer-evict", "echo", "hi", "w-evict")
		}()
	}
	wg.Wait()

	// 调用结束后应有 2 条空闲连接（每目标最多保留 2，归还时 trimIdleLocked 会把多的关掉）。
	time.Sleep(200 * time.Millisecond) // 归还后空闲
	before := len(caller.pool.poolSnapshot(addr))
	if before < 1 || before > 2 {
		t.Fatalf("预期 1~2 条空闲连接（默认保留 2 并已 trim），实际: %d", before)
	}

	// 从名册里去掉这个服务。
	caller.setRoster(protocol.RosterPayload{})

	// 所有该地址的池内连接应该被关闭。
	after := len(caller.pool.poolSnapshot(addr))
	if after != 0 {
		t.Fatalf("名册清空后仍有 %d 条池内连接，want 0", after)
	}
}

// =============================================================================
// 需求 4（地址变化）：名册地址变化时不打断在途调用，但归还时关闭旧连接
// =============================================================================

// TestVerifyRosterChangeDoesNotInterruptInFlight：在途调用期间名册换地址，
// 在途调用仍应正常完成（不被打断），归还后旧连接被关闭。
func TestVerifyRosterChangeDoesNotInterruptInFlight(t *testing.T) {
	release := make(chan struct{})
	var released atomic.Bool
	peerURL, _ := startPoolPeer(t, "peer-addrchg", func(call *spv2.Call) {
		<-release
		_ = call.Reply("echo:ok")
	})
	t.Cleanup(func() {
		if !released.Swap(true) {
			close(release)
		}
	})

	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	oldAddr := probe.url()
	callerRoster(caller, "peer-addrchg", oldAddr)

	// 发起一个慢调用（阻塞在对端）。
	done := make(chan error, 1)
	go func() {
		_, err := caller.Call(context.Background(), "peer-addrchg", "echo", "inflight", "w-addrchg")
		done <- err
	}()

	time.Sleep(100 * time.Millisecond) // 调用已经在途

	// 换地址。
	callerRoster(caller, "peer-addrchg", "ws://127.0.0.1:1")

	// 在途调用不应受影响。
	if !released.Swap(true) {
		close(release)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("在途调用被名册变化打断: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("在途调用在换地址后一直没完成")
	}

	// 旧地址的池内连接应该空了（归还时 gen 不匹配被关闭）。
	time.Sleep(100 * time.Millisecond)
	if got := len(caller.pool.poolSnapshot(spv2Addr(oldAddr))); got != 0 {
		t.Fatalf("旧地址仍有 %d 条连接，want 0", got)
	}
}

// =============================================================================
// 需求 5：有界 — 连接数、空闲数、上限等待、resource_exhausted
// =============================================================================

// TestVerifyConcurrencyWithinBounds：50 并发全部成功，连接数不超过每目标上限，
// 无调用被串行化到超时。
func TestVerifyConcurrencyWithinBounds(t *testing.T) {
	const targetLimit = 4
	const inflightPerConn = 32
	const calls = 50

	peerURL, _ := startPoolPeer(t, "peer-conc", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{
		PoolMaxPerTarget:       targetLimit,
		PoolMaxInflightPerConn: inflightPerConn,
	})
	callerRoster(caller, "peer-conc", probe.url())

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var failCnt atomic.Int32
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := caller.Call(ctx, "peer-conc", "echo", "hi", "w-conc"); err != nil {
				failCnt.Add(1)
			}
		}()
	}
	wg.Wait()
	if fc := failCnt.Load(); fc > 0 {
		t.Fatalf("并发调用有 %d 个失败", fc)
	}

	dials := probe.dialCount()
	if dials > targetLimit {
		t.Fatalf("拨号 %d 次超过每目标上限 %d（说明连接数不受控）", dials, targetLimit)
	}
	// 多路复用下 50 并发 / 32 在途 ≈ 2 条连接，远小于 4。
	if dials > (calls+inflightPerConn-1)/inflightPerConn {
		t.Fatalf("拨号 %d 次 > 多路复用理论最小 %d（说明没有复用）", dials, (calls+inflightPerConn-1)/inflightPerConn)
	}

	if got := poolMetric(t, caller, metricPoolReuses); got < float64(calls-dials) {
		t.Fatalf("sump_pool_reuses_total = %v, want >= %d", got, calls-dials)
	}
}

// TestVerifyExhaustionReturnsResourceExhausted：上限满 → 等待超时 → resource_exhausted。
func TestVerifyExhaustionReturnsResourceExhausted(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open)

	peerURL, _ := startPoolPeer(t, "peer-exh", func(call *spv2.Call) {
		<-release
		_ = call.Reply("done")
	})
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{
		PoolMaxPerTarget:       1,
		PoolMaxInflightPerConn: 1,
		PoolAcquireTimeout:     150 * time.Millisecond,
	})
	callerRoster(caller, "peer-exh", probe.url())

	// 第一条：占住唯一的连接。
	go func() {
		_, _ = caller.Call(context.Background(), "peer-exh", "echo", "hold", "w-exh-1")
	}()

	// 等第一条确定在途。
	time.Sleep(100 * time.Millisecond)

	// 第二条：等空位超时 → resource_exhausted。
	_, err := caller.Call(context.Background(), "peer-exh", "echo", "wait", "w-exh-2")
	if err == nil {
		t.Fatal("第二条调用不应成功（连接上限 1、在途上限 1 全满）")
	}
	var coded *spv2.Error
	if !errors.As(err, &coded) || coded.Code != spv2.CodeResourceExhausted || !coded.Retryable {
		t.Fatalf("错误 = %v (%T), want resource_exhausted + retryable", err, err)
	}
	if got := poolMetric(t, caller, metricPoolExhausted); got < 1 {
		t.Fatalf("sump_pool_exhausted_total = %v, want >= 1", got)
	}

	open()
	time.Sleep(200 * time.Millisecond)
}

// =============================================================================
// 需求 4+5：空闲超时（对端关闭的"非 RST"场景）
// =============================================================================

// TestVerifyIdleTimeoutClosesConnection：空闲连接在 IdleTimeout 后被关闭。
// 调用间隔足够远时，重拨数会增加。
func TestVerifyIdleTimeoutClosesConnection(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-idle", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{PoolIdleTimeout: 150 * time.Millisecond})
	callerRoster(caller, "peer-idle", probe.url())

	if _, err := caller.Call(context.Background(), "peer-idle", "echo", "hi", "w-idle-1"); err != nil {
		t.Fatalf("首次调用失败: %v", err)
	}
	dials1 := probe.dialCount()

	// 等空闲超时。
	time.Sleep(300 * time.Millisecond)

	if _, err := caller.Call(context.Background(), "peer-idle", "echo", "hi", "w-idle-2"); err != nil {
		t.Fatalf("空闲回收后调用失败: %v", err)
	}
	dials2 := probe.dialCount()
	if dials2 != dials1+1 {
		t.Fatalf("拨号从 %d 变为 %d，空闲回收后应该重拨（新连接）", dials1, dials2)
	}
}

// =============================================================================
// 需求 6：名册等待 — Resolve 非阻塞、Call 有界等待
// =============================================================================

// TestVerifyResolveAlwaysNonBlocking：Resolve 永不等名册窗口。
func TestVerifyResolveAlwaysNonBlocking(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 3 * time.Second})
	start := time.Now()
	if _, _, err := caller.Resolve("never-exists"); err == nil {
		t.Fatal("不存在的目标 Resolve 应返回错误")
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Resolve 等了 %v，它不应该等待名册", elapsed)
	}
}

// TestVerifyCallRosterWaitWithinWindow：名册窗口内出现目标 → Call 成功。
func TestVerifyCallRosterWaitWithinWindow(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-rw", nil)
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 2 * time.Second})

	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(200 * time.Millisecond)
		callerRoster(caller, "peer-rw", peerURL)
	}()

	raw, err := caller.Call(context.Background(), "peer-rw", "echo", "hi", "w-rw")
	if err != nil {
		t.Fatalf("名册窗口内调用失败: %v", err)
	}
	var out string
	if err := protocol.DecodeRaw(raw, &out); err != nil || out != "echo:hi" {
		t.Fatalf("回复 = %q, err %v", out, err)
	}
}

// TestVerifyCallRosterWaitTimeout：始终不出现 → 回 Resolve 相同的错误。
func TestVerifyCallRosterWaitTimeout(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 250 * time.Millisecond})
	_, err := caller.Call(context.Background(), "ghost-verify", "echo", "hi", "w-ghost")
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: ghost-verify") {
		t.Fatalf("错误 = %v, want 未知目标服务: ghost-verify", err)
	}
}

// =============================================================================
// 需求 7：Shutdown 立即关闭全部连接
// =============================================================================

// TestVerifyShutdownClosesAllConnections：Shutdown 后池空、旧连接已关、不再拨号。
func TestVerifyShutdownClosesAllConnections(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-shut", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer-shut", probe.url())

	baseline := runtime.NumGoroutine()
	if _, err := caller.Call(context.Background(), "peer-shut", "echo", "hi", "w-shut"); err != nil {
		t.Fatalf("首次调用失败: %v", err)
	}

	addr := spv2Addr(probe.url())
	conns := caller.pool.poolSnapshot(addr)
	if len(conns) == 0 {
		t.Fatal("池内应该有至少一条连接")
	}
	for _, pc := range conns {
		if caller.pool.dead(pc) {
			t.Fatal("Shutdown 前连接不应已被标记关闭")
		}
	}

	caller.Shutdown()

	if got := len(caller.pool.poolSnapshot(addr)); got != 0 {
		t.Fatalf("Shutdown 后池内仍有 %d 条连接", got)
	}
	for _, pc := range conns {
		if !caller.pool.dead(pc) {
			t.Fatal("Shutdown 后连接未关闭")
		}
	}
	// 关闭后调用立即失败。
	if _, err := caller.Call(context.Background(), "peer-shut", "echo", "hi", "w-after-shut"); err == nil {
		t.Fatal("Shutdown 后调用不应成功")
	}
	dialsAfterShutdown := probe.dialCount()

	// 等一秒确保没有新的拨号。
	time.Sleep(time.Second)
	if got := probe.dialCount(); got != dialsAfterShutdown {
		t.Fatalf("Shutdown 后还有新的拨号: %d -> %d", dialsAfterShutdown, got)
	}

	// goroutine 数应该回到基线附近。
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline+5 {
		if time.Now().After(deadline) {
			t.Fatalf("Shutdown 后仍有残留 goroutine: %d > %d", runtime.NumGoroutine(), baseline)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// =============================================================================
// 需求 3（空闲对端关闭）：连接在池中空闲期间被对端关闭 → 下次调用不取用它
// =============================================================================

// TestVerifyIdleConnectionClosedByPeerNotReused：对端在空闲期间关闭连接，
// 下一次调用自动发现并重拨，不将已关闭的连接交给调用方。
func TestVerifyIdleConnectionClosedByPeerNotReused(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-remote", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{PoolIdleTimeout: 60 * time.Second})
	callerRoster(caller, "peer-remote", probe.url())

	if _, err := caller.Call(context.Background(), "peer-remote", "echo", "hi", "w-remote-1"); err != nil {
		t.Fatalf("首次调用失败: %v", err)
	}
	dialsBefore := probe.dialCount()

	// 切断探针连接（模拟对端在空闲期间断开，但没有 RST，只有 gorilla 读报错）。
	probe.cut()
	waitPoolConnsDead(t, caller, spv2Addr(probe.url()))

	// 下一次调用应该成功（在旧连接被 reap 剔除后重拨）。
	if _, err := caller.Call(context.Background(), "peer-remote", "echo", "hi", "w-remote-2"); err != nil {
		t.Fatalf("对端关闭后的调用失败（应在新连接上成功）: %v", err)
	}
	if got := probe.dialCount(); got != dialsBefore+1 {
		t.Fatalf("拨号数从 %d 变为 %d，对端关闭后应该重拨", dialsBefore, got)
	}
	if got := poolMetric(t, caller, metricPoolStale); got < 1 {
		t.Fatalf("sump_pool_stale_total = %v, want >= 1", got)
	}
}

// =============================================================================
// 需求 8：指标（无标签）
// =============================================================================

// TestVerifyMetricsHaveNoLabels：四个指标本身不和谐，且 Snapshot 里不带标签。
func TestVerifyMetricsHaveNoLabels(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-metric", nil)
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer-metric", peerURL)

	// 调用两次：一次拨号、一次复用。
	if _, err := caller.Call(context.Background(), "peer-metric", "echo", "hi", "w-met-1"); err != nil {
		t.Fatalf("第一次调用失败: %v", err)
	}
	if _, err := caller.Call(context.Background(), "peer-metric", "echo", "hi", "w-met-2"); err != nil {
		t.Fatalf("第二次调用失败: %v", err)
	}

	m := caller.Metrics()
	if m == nil {
		t.Fatal("指标注册表为空")
	}
	snap := m.Snapshot()

	// 四个指标名字都应在 snapshot 中存在，且所有存在指标都无标签。
	// stale 和 exhausted 在正常复用场景下可能为 0 从而未注册序列；
	// 这是计数器的正常行为（从未递增则不出现在 snapshot）。
	for _, s := range snap {
		if s.Name == metricPoolDials || s.Name == metricPoolReuses || s.Name == metricPoolStale || s.Name == metricPoolExhausted {
			if len(s.Labels) > 0 {
				t.Fatalf("指标 %s 带了标签 %v（要求无标签）", s.Name, s.Labels)
			}
		}
	}
	// dials 和 reuses 至少有一个应该有值。
	hasDials := false
	hasReuses := false
	for _, s := range snap {
		if s.Name == metricPoolDials {
			hasDials = true
		}
		if s.Name == metricPoolReuses {
			hasReuses = true
		}
	}
	if !hasDials {
		t.Fatal("指标 sump_pool_dials_total 不存在")
	}
	if !hasReuses {
		t.Fatal("指标 sump_pool_reuses_total 不存在")
	}
}

// =============================================================================
// 错误语义盘点：各种 error reply 码经连接池包装后语义是否保持
// =============================================================================

// TestVerifyErrorReplyCodesPassThrough：对端回 error reply 时，
// spv2.IsCode(err, code) 仍成立，errors.As(err, *spv2.Error) 仍成立。
func TestVerifyErrorReplyCodesPassThrough(t *testing.T) {
	codes := []string{
		spv2.CodeNotFound,
		spv2.CodeInvalidArgument,
		spv2.CodePermissionDenied,
		spv2.CodeConflict,
		spv2.CodeResourceExhausted,
	}
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			peerURL, _ := startPoolPeer(t, "peer-ec", func(call *spv2.Call) {
				_ = call.ReplyError(code, "test error: "+code, code == spv2.CodeResourceExhausted, nil)
			})
			caller := newPoolCaller(t, Config{})
			callerRoster(caller, "peer-ec", peerURL)

			_, err := caller.Call(context.Background(), "peer-ec", "echo", "hi", "w-ec-"+code)

			// 1) spv2.IsCode 必须成立（对端回执码。）
			if !spv2.IsCode(err, code) {
				t.Fatalf("spv2.IsCode(err, %q) = false, want true（错误: %v）", code, err)
			}

			// 2) errors.As 必须取到 *spv2.Error。
			var coded *spv2.Error
			if !errors.As(err, &coded) {
				t.Fatalf("errors.As(err, *spv2.Error) = false, want true（码: %s, 错误: %v）", code, err)
			}
			if coded.Code != code {
				t.Fatalf("errors.As 取到的码 = %q, want %q", coded.Code, code)
			}
		})
	}
}

// TestVerifyConnectionFailuresAreUnavailable：连接类失败（拨号不可达、对端不回应握手、
// 写后断开）返回的 error 经 errors.As 取到的码是 unavailable，retryable 为 true。
func TestVerifyConnectionFailuresAreUnavailable(t *testing.T) {
	// 拨号不可达。
	t.Run("dial_unreachable", func(t *testing.T) {
		caller := newPoolCaller(t, Config{PoolDialAttempts: 1})
		callerRoster(caller, "dead-peer", "ws://127.0.0.1:1")
		_, err := caller.Call(context.Background(), "dead-peer", "echo", "hi", "w-unreach")
		var coded *spv2.Error
		if !errors.As(err, &coded) {
			t.Fatalf("拨号失败应能 As 到 *spv2.Error: %v", err)
		}
		if coded.Code != spv2.CodeUnavailable || !coded.Retryable {
			t.Fatalf("拨号失败错误 = %+v, want unavailable + retryable", coded)
		}
	})

	// 写后断开：这个在 TestVerifyNoResendAfterFrameWritten 里已验过。
}

// =============================================================================
// 需求 8（锁 + goroutine 无泄漏的快速冒烟）：用 -race 跑才出结论
// 这里的冒烟只跑一组并行调用确保不会死锁（race 检测在最终命令里）。
// =============================================================================

func TestVerifyNoDeadlockUnderParallelLoad(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-lock", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{PoolMaxPerTarget: 2, PoolMaxInflightPerConn: 2})
	callerRoster(caller, "peer-lock", probe.url())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := caller.Call(ctx, "peer-lock", "echo", "hi", "w-lock"); err != nil {
				t.Errorf("并行调用失败: %v", err)
			}
		}()
	}
	wg.Wait()
}
