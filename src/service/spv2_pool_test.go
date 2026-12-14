package service

// 出站连接池的验收用例：复用、失效丢弃、写后不重发、并发上界、名册联动、
// 名册窗口有界等待、ctx 取消不污染连接、空闲回收、上限等待、Shutdown 收尾。
//
// 这里用 poolProbe（一个本地 TCP 转发器）夹在调用方与对端之间：
// 它数得出"到底拨了几次号"，也能一次性切断在途连接（模拟对端消失/半开连接）。
// 拨号数用真实连接数断言，不用指标自证——指标另有断言，两者互不替代。

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// poolProbe 是夹在调用方与对端之间的 TCP 转发器。
type poolProbe struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	dials int
	conns []net.Conn
}

func hostPort(wsURL string) string {
	return strings.TrimPrefix(strings.TrimSuffix(wsURL, "/spv2"), "ws://")
}

func newPoolProbe(t *testing.T, target string) *poolProbe {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("探针监听失败: %v", err)
	}
	p := &poolProbe{ln: ln, target: target}
	go p.serve()
	t.Cleanup(p.close)
	return p
}

func (p *poolProbe) url() string { return "ws://" + p.ln.Addr().String() }

func (p *poolProbe) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		up, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.mu.Lock()
		p.dials++
		p.conns = append(p.conns, c, up)
		p.mu.Unlock()
		go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
		go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
	}
}

func (p *poolProbe) dialCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dials
}

// cut 切断当前全部转发连接（两端都关），用来模拟"对端消失/半开连接"。
func (p *poolProbe) cut() {
	p.mu.Lock()
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (p *poolProbe) close() {
	_ = p.ln.Close()
	p.cut()
}

// startPoolPeer 起一个原生服务端：onCall 非 nil 时由它处理（可以挂住不回包）。
// strict 下对端要能验调用方的 hello：这里把它记进本测试的骨架集合（互相登记公钥）。
func startPoolPeer(t *testing.T, name string, onCall func(*spv2.Call)) (string, chan spv2.Frame) {
	t.Helper()
	peer := New(Config{Name: name, SecretFile: "-", KeyFile: "-"})
	registerSkeleton(t, peer)
	in := make(chan spv2.Frame, 1024)
	peer.HandleNative(spv2.Method{
		Name: "echo", Tool: true,
		Input:  map[string]any{"type": "object"},
		Output: map[string]any{"type": "object"},
	}, func(_ context.Context, call *spv2.Call) error {
		in <- call.Frame
		if onCall != nil {
			onCall(call)
			return nil
		}
		var text string
		if err := call.Frame.DecodeBody(&text); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		return call.Reply("echo:" + text)
	})
	if err := peer.buildSPv2(); err != nil {
		t.Fatalf("%s buildSPv2: %v", name, err)
	}
	ts := httptest.NewServer(peer.spv2Srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(peer.Shutdown)
	return "ws" + strings.TrimPrefix(ts.URL, "http"), in
}

// newPoolCaller 建一个已构建服务卡（指标注册表可用）的调用方，用完即 Shutdown。
// 它也要登记进本测试的骨架集合：strict 下它的出站 hello 才能被对端验过。
func newPoolCaller(t *testing.T, cfg Config) *Service {
	t.Helper()
	if cfg.Name == "" {
		cfg.Name = "caller"
	}
	if cfg.SecretFile == "" {
		cfg.SecretFile = "-"
	}
	if cfg.KeyFile == "" {
		cfg.KeyFile = "-"
	}
	s := New(cfg)
	if err := s.buildSPv2(); err != nil {
		t.Fatalf("buildSPv2: %v", err)
	}
	registerSkeleton(t, s)
	t.Cleanup(s.Shutdown)
	return s
}

func callerRoster(s *Service, name, addr string) {
	s.storeRoster(protocol.RosterPayload{Services: []protocol.ServiceCard{{Name: name, Addr: addr}}})
}

// poolMetric 读本服务注册表里的指标值（不存在按 0）。
func poolMetric(t *testing.T, s *Service, name string) float64 {
	t.Helper()
	m := s.Metrics()
	if m == nil {
		t.Fatalf("指标注册表为空（需要先 buildSPv2）")
	}
	for _, sample := range m.Snapshot() {
		if sample.Name == name {
			return sample.Value
		}
	}
	return 0
}

// waitPoolConns 轮询某目标地址的池内连接数，直到满足 want。
func waitPoolConns(t *testing.T, s *Service, addr string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if got := len(s.pool.poolSnapshot(addr)); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("池内连接数没有收敛到 %d（现在 %d）", want, len(s.pool.poolSnapshot(addr)))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitPoolConnsDead 等池内连接被判定关闭（对端消失后 readLoop 需要一点时间）。
func waitPoolConnsDead(t *testing.T, s *Service, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		conns := s.pool.poolSnapshot(addr)
		allDead := len(conns) > 0
		for _, pc := range conns {
			if !s.pool.dead(pc) {
				allDead = false
			}
		}
		if allDead {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("池内连接没有被判定为关闭: %d 条", len(conns))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func wantUnavailable(t *testing.T, err error) *spv2.Error {
	t.Helper()
	var coded *spv2.Error
	if !errors.As(err, &coded) {
		t.Fatalf("错误不是 *spv2.Error: %v", err)
	}
	if coded.Code != spv2.CodeUnavailable || !coded.Retryable {
		t.Fatalf("错误 = %+v, want unavailable + retryable", coded)
	}
	return coded
}

// TestPoolReusesOneConnectionForSequentialCalls：连续 N 次调用同一目标只拨 1 次号。
func TestPoolReusesOneConnectionForSequentialCalls(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", probe.url())

	const calls = 5
	for i := 0; i < calls; i++ {
		raw, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-reuse")
		if err != nil {
			t.Fatalf("第 %d 次调用失败: %v", i+1, err)
		}
		var out string
		if err := protocol.DecodeRaw(raw, &out); err != nil || out != "echo:hi" {
			t.Fatalf("第 %d 次回复 = %q, err %v", i+1, out, err)
		}
	}
	if got := probe.dialCount(); got != 1 {
		t.Fatalf("拨号 %d 次，want 1（同一目标地址必须复用连接）", got)
	}
	if got := poolMetric(t, caller, metricPoolDials); got != 1 {
		t.Fatalf("sump_pool_dials_total = %v, want 1", got)
	}
	if got := poolMetric(t, caller, metricPoolReuses); got != calls-1 {
		t.Fatalf("sump_pool_reuses_total = %v, want %d", got, calls-1)
	}
}

// TestPoolDiscardsClosedConnectionAndRedials：对端消失后下一次调用在新连接上成功，
// 旧连接被丢弃并计入 stale。
func TestPoolDiscardsClosedConnectionAndRedials(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", probe.url())

	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-1"); err != nil {
		t.Fatalf("首次调用失败: %v", err)
	}
	probe.cut()
	waitPoolConnsDead(t, caller, spv2Addr(probe.url()))

	if _, err := caller.Call(context.Background(), "peer", "echo", "again", "w-2"); err != nil {
		t.Fatalf("断线后的调用失败（应在新连接上成功）: %v", err)
	}
	if got := probe.dialCount(); got != 2 {
		t.Fatalf("拨号 %d 次，want 2（旧连接丢弃 + 新连接）", got)
	}
	if got := poolMetric(t, caller, metricPoolStale); got < 1 {
		t.Fatalf("sump_pool_stale_total = %v, want >= 1（丢弃的失效连接）", got)
	}
	// 第二次调用拿到的是重拨出来的新连接，所以这里不该再有复用。
	if got := poolMetric(t, caller, metricPoolReuses); got != 0 {
		t.Fatalf("sump_pool_reuses_total = %v, want 0（旧连接已失效，第二次必须重拨）", got)
	}
}

// TestPoolDoesNotResendAfterFrameWritten：帧写出后对端断开——对端只收到 1 帧，
// 调用方拿到 unavailable + retryable，绝不第二次发送。
func TestPoolDoesNotResendAfterFrameWritten(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open)

	peerURL, frames := startPoolPeer(t, "peer", func(*spv2.Call) {
		<-release // 收到帧但不回包：挂住，等测试切断连接
	})
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", probe.url())

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := caller.Call(ctx, "peer", "echo", "hi", "w-once")
		errCh <- err
	}()

	recvFrame(t, frames) // 对端确实收到了这一帧
	probe.cut()

	select {
	case err := <-errCh:
		wantUnavailable(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("连接断开后调用没有返回错误")
	}
	// 没有第二次发送：对端不应再收到任何帧。
	select {
	case extra := <-frames:
		t.Fatalf("对端收到了第二个帧（重发了）: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}
	if got := probe.dialCount(); got != 1 {
		t.Fatalf("拨号 %d 次，want 1（帧已写出后不得自动重拨）", got)
	}
}

// TestPoolConcurrencyStaysWithinPerTargetLimit：同一目标 50 个并发调用全部成功，
// 建立的连接数不超过每目标上限；而且并发调用是**多路复用**在少数连接上的
// （50 个调用、每连接在途上限 32，所以最多 2 条就够，远用不到每目标上限 4）。
func TestPoolConcurrencyStaysWithinPerTargetLimit(t *testing.T) {
	const limit = 4
	const calls = 50
	const perConn = 32
	peerURL, _ := startPoolPeer(t, "peer", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{PoolMaxPerTarget: limit, PoolMaxInflightPerConn: perConn})
	callerRoster(caller, "peer", probe.url())

	// 先打一次建立连接：之后的并发调用从"已有 1 条"起步，拨号数才有确定上界。
	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-warm"); err != nil {
		t.Fatalf("预热调用失败: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, calls)
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := caller.Call(ctx, "peer", "echo", "hi", "w-conc"); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("并发调用失败: %v", err)
	}
	dials := probe.dialCount()
	if dials > limit {
		t.Fatalf("并发 %d 次调用拨号 %d 次，超过每目标上限 %d", calls, dials, limit)
	}
	if want := (calls + perConn - 1) / perConn; dials > want {
		t.Fatalf("并发 %d 次调用拨号 %d 次，超过多路复用所需的上限 %d（说明没有复用连接）", calls, dials, want)
	}
}

// TestPoolRosterEvictionCountsStale：名册变化导致的连接丢弃在指标上必须可见——
// sump_pool_stale_total 的增量 == 被关闭的空闲连接数（不是"碰巧有一条"）。
func TestPoolRosterEvictionCountsStale(t *testing.T) {
	// 子用例 1：服务从名册消失，一次关掉 3 条空闲连接。
	t.Run("service_leaves_roster", func(t *testing.T) {
		peerURL, _ := startPoolPeer(t, "peer", func(call *spv2.Call) {
			time.Sleep(120 * time.Millisecond) // 撑住并发，逼出多条连接
			_ = call.Reply("echo:hi")
		})
		probe := newPoolProbe(t, hostPort(peerURL))
		// 单连接在途上限压到 1、空闲保留数放到 4：三条并发调用各占一条，且归还后都留着。
		caller := newPoolCaller(t, Config{
			PoolMaxPerTarget:       4,
			PoolMaxInflightPerConn: 1,
			PoolMaxIdlePerTarget:   4,
		})
		callerRoster(caller, "peer", probe.url())

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := caller.Call(ctx, "peer", "echo", "hi", "w-evict"); err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("并发调用失败: %v", err)
		}
		idle := len(caller.pool.poolSnapshot(spv2Addr(probe.url())))
		if idle != 3 {
			t.Fatalf("池内空闲连接数 = %d, want 3（每条被一个并发调用占用）", idle)
		}
		staleBefore := poolMetric(t, caller, metricPoolStale)

		caller.storeRoster(protocol.RosterPayload{}) // 服务下线

		if got := len(caller.pool.poolSnapshot(spv2Addr(probe.url()))); got != 0 {
			t.Fatalf("名册变化后池内仍有 %d 条旧连接", got)
		}
		if got := poolMetric(t, caller, metricPoolStale) - staleBefore; got != float64(idle) {
			t.Fatalf("sump_pool_stale_total 增量 = %v, want %d（关闭了几条就要记几条）", got, idle)
		}
	})

	// 子用例 2：服务换地址，旧地址的空闲连接被关闭并计 stale。
	t.Run("address_changed", func(t *testing.T) {
		peerURL, _ := startPoolPeer(t, "peer", nil)
		probe := newPoolProbe(t, hostPort(peerURL))
		caller := newPoolCaller(t, Config{})
		oldAddr := probe.url()
		callerRoster(caller, "peer", oldAddr)

		if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-1"); err != nil {
			t.Fatalf("首次调用失败: %v", err)
		}
		idle := len(caller.pool.poolSnapshot(spv2Addr(oldAddr)))
		if idle != 1 {
			t.Fatalf("池内空闲连接数 = %d, want 1", idle)
		}
		staleBefore := poolMetric(t, caller, metricPoolStale)

		callerRoster(caller, "peer", "ws://127.0.0.1:1") // 地址变了

		if got := len(caller.pool.poolSnapshot(spv2Addr(oldAddr))); got != 0 {
			t.Fatalf("换地址后旧地址仍有 %d 条池内连接", got)
		}
		if got := poolMetric(t, caller, metricPoolStale) - staleBefore; got != float64(idle) {
			t.Fatalf("sump_pool_stale_total 增量 = %v, want %d", got, idle)
		}
	})
}

// TestPoolDropsIdleConnectionWhenServiceLeavesRoster：服务从名册消失，其空闲池连接被关闭。
func TestPoolDropsIdleConnectionWhenServiceLeavesRoster(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", probe.url())

	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-1"); err != nil {
		t.Fatalf("首次调用失败: %v", err)
	}
	conns := caller.pool.poolSnapshot(spv2Addr(probe.url()))
	if len(conns) != 1 {
		t.Fatalf("池内连接数 = %d, want 1", len(conns))
	}

	caller.storeRoster(protocol.RosterPayload{}) // 服务下线，名册里没了

	if got := len(caller.pool.poolSnapshot(spv2Addr(probe.url()))); got != 0 {
		t.Fatalf("名册变化后池内仍有 %d 条旧连接", got)
	}
	if !caller.pool.dead(conns[0]) {
		t.Fatal("名册变化后旧连接没有被关闭")
	}
}

// TestPoolDropsOldAddressWhenServiceAddressChanges：服务换地址，旧地址的空闲池连接被关闭。
func TestPoolDropsOldAddressWhenServiceAddressChanges(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	oldAddr := probe.url()
	callerRoster(caller, "peer", oldAddr)

	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-1"); err != nil {
		t.Fatalf("首次调用失败: %v", err)
	}
	conns := caller.pool.poolSnapshot(spv2Addr(oldAddr))
	if len(conns) != 1 {
		t.Fatalf("池内连接数 = %d, want 1", len(conns))
	}

	callerRoster(caller, "peer", "ws://127.0.0.1:1") // 地址变了（新地址不可达也没关系）
	if got := len(caller.pool.poolSnapshot(spv2Addr(oldAddr))); got != 0 {
		t.Fatalf("换地址后旧地址仍有 %d 条池内连接", got)
	}
	if !caller.pool.dead(conns[0]) {
		t.Fatal("换地址后旧连接没有被关闭")
	}
}

// TestPoolCallerCancelDoesNotPoisonConnection：调用方 ctx 超时不会让池内连接变成坏连接。
func TestPoolCallerCancelDoesNotPoisonConnection(t *testing.T) {
	var calls int32
	peerURL, _ := startPoolPeer(t, "peer", func(call *spv2.Call) {
		if atomic.AddInt32(&calls, 1) == 1 {
			time.Sleep(500 * time.Millisecond) // 第一次故意慢，让 caller 的 ctx 先超时
		}
		_ = call.Reply("echo:hi")
	})
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", probe.url())

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	_, err := caller.Call(ctx, "peer", "echo", "hi", "w-timeout")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时调用错误 = %v, want context.DeadlineExceeded", err)
	}

	// 同一个连接必须还能用：复用而不是重拨。
	raw, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-after")
	if err != nil {
		t.Fatalf("超时之后的调用失败: %v", err)
	}
	var out string
	if err := protocol.DecodeRaw(raw, &out); err != nil || out != "echo:hi" {
		t.Fatalf("回复 = %q, err %v", out, err)
	}
	if got := probe.dialCount(); got != 1 {
		t.Fatalf("拨号 %d 次，want 1（ctx 超时不应让池丢弃连接）", got)
	}
	if got := poolMetric(t, caller, metricPoolReuses); got != 1 {
		t.Fatalf("sump_pool_reuses_total = %v, want 1", got)
	}
}

// TestPoolExhaustionReturnsResourceExhausted：单连接在途上限与每目标上限都满了、等待空位超时
// → resource_exhausted（这里把两条上限都压到 1，让"空位耗尽"变成可复现的事实）。
func TestPoolExhaustionReturnsResourceExhausted(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open)

	peerURL, frames := startPoolPeer(t, "peer", func(call *spv2.Call) {
		<-release
		_ = call.Reply("done")
	})
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{
		PoolMaxPerTarget:       1,
		PoolMaxInflightPerConn: 1,
		PoolAcquireTimeout:     150 * time.Millisecond,
	})
	callerRoster(caller, "peer", probe.url())

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	firstErr := make(chan error, 1)
	go func() {
		_, err := caller.Call(ctx, "peer", "echo", "hi", "w-slow")
		firstErr <- err
	}()
	recvFrame(t, frames) // 第一条已经在途（占住了唯一的连接）

	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-wait"); err == nil {
		t.Fatal("第二条调用不该成功（连接上限只有 1 条）")
	} else {
		var coded *spv2.Error
		if !errors.As(err, &coded) || coded.Code != spv2.CodeResourceExhausted || !coded.Retryable {
			t.Fatalf("第二条调用错误 = %v, want resource_exhausted + retryable", err)
		}
	}
	if got := poolMetric(t, caller, metricPoolExhausted); got != 1 {
		t.Fatalf("sump_pool_exhausted_total = %v, want 1", got)
	}

	open()
	if err := <-firstErr; err != nil {
		t.Fatalf("第一条调用失败: %v", err)
	}
}

// TestPoolClosesIdleConnectionAfterTimeout：空闲到期关闭，下一次调用重新拨号。
func TestPoolClosesIdleConnectionAfterTimeout(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{PoolIdleTimeout: 100 * time.Millisecond})
	callerRoster(caller, "peer", probe.url())

	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-1"); err != nil {
		t.Fatalf("首次调用失败: %v", err)
	}
	waitPoolConns(t, caller, spv2Addr(probe.url()), 0) // 空闲到期后被关掉

	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-2"); err != nil {
		t.Fatalf("空闲回收后的调用失败: %v", err)
	}
	if got := probe.dialCount(); got != 2 {
		t.Fatalf("拨号 %d 次，want 2（空闲到期后需要重拨）", got)
	}
}

// TestPoolKeepsAtMostMaxIdlePerTarget：空闲连接数按每目标上限收敛。
func TestPoolKeepsAtMostMaxIdlePerTarget(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer", func(call *spv2.Call) {
		time.Sleep(120 * time.Millisecond)
		_ = call.Reply("echo:hi")
	})
	probe := newPoolProbe(t, hostPort(peerURL))
	// 单连接在途上限压到 1：两个并发调用必须各占一条（否则会被多路复用挤在一条上）。
	caller := newPoolCaller(t, Config{
		PoolMaxPerTarget:       2,
		PoolMaxInflightPerConn: 1,
		PoolMaxIdlePerTarget:   1,
	})
	callerRoster(caller, "peer", probe.url())

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := caller.Call(ctx, "peer", "echo", "hi", "w-idle"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发调用失败: %v", err)
	}
	if got := probe.dialCount(); got != 2 {
		t.Fatalf("拨号 %d 次，want 2（两个并发调用各占一条）", got)
	}
	waitPoolConns(t, caller, spv2Addr(probe.url()), 1) // 空闲保留数 = 1
}

// TestShutdownClosesPooledConnections：Shutdown 立即关闭全部池内连接，不留残余 goroutine。
func TestShutdownClosesPooledConnections(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer", nil)
	probe := newPoolProbe(t, hostPort(peerURL))
	caller := newPoolCaller(t, Config{})
	callerRoster(caller, "peer", probe.url())

	baseline := runtime.NumGoroutine()
	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-1"); err != nil {
		t.Fatalf("首次调用失败: %v", err)
	}
	conns := caller.pool.poolSnapshot(spv2Addr(probe.url()))
	if len(conns) != 1 {
		t.Fatalf("池内连接数 = %d, want 1", len(conns))
	}

	caller.Shutdown()

	if got := len(caller.pool.poolSnapshot(spv2Addr(probe.url()))); got != 0 {
		t.Fatalf("Shutdown 后池内仍有 %d 条连接", got)
	}
	if !caller.pool.dead(conns[0]) {
		t.Fatal("Shutdown 后池内连接没有被关闭")
	}
	// 关闭后不再拨号，调用立刻失败。
	if _, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-2"); err == nil {
		t.Fatal("Shutdown 后的调用不该成功")
	}
	if got := probe.dialCount(); got != 1 {
		t.Fatalf("Shutdown 后拨号数 = %d, want 1", got)
	}

	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			t.Fatalf("Shutdown 后仍有残留 goroutine: %d > %d", runtime.NumGoroutine(), baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
