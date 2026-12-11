package service

// 出站连接池：按目标地址复用 SPv2 连接（hello 只做一次、空闲回收、断线重拨）。
//
// 安全边界与「送达后不重试」一致——**只有「帧可证明未发出」的失败才允许自动重拨**：
//   - 拨号失败；
//   - hello 握手失败（握手没完成 ⇒ 业务帧从未写出，见 spv2.Client.Handshook）；
//   - 取用连接时它已被判定关闭。
//
// 帧一旦写出，之后的读失败 / 连接断开一律如实返回错误（unavailable、retryable=true），
// 绝不自动重发——重发可能让对端重复执行。
//
// 取用语义是**多路复用**：同一条连接可以同时承担多个调用（spv2.Client 的 pending 表按
// reply_to 分流），所以并发调用默认挤在一条连接上，不会因为串行让位而变慢；单条连接的在途
// 上限（默认 32）到了才再开一条，开满每目标上限（默认 4）才等空位（有上限，默认 2s）。
//
// 客户端连接池按目标地址分键（不是按调用方身份）：hello 里的 actor 目前对端不校验，
// 所以一条连接可以被不同 from 的帧共用。身份落地（连接身份）之后这里要按身份分键。

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/NouSart/sump/spv2"
)

// 出站连接池的默认值（Config 对应字段为零值时生效）。
const (
	defaultPoolMaxPerTarget       = 4
	defaultPoolMaxInflightPerConn = 32
	defaultPoolMaxIdlePerTarget   = 2
	defaultPoolIdleTimeout        = 60 * time.Second
	defaultPoolMaxTotal           = 64
	defaultPoolAcquireTimeout     = 2 * time.Second
	defaultPoolDialAttempts       = 2
	// defaultRosterWaitTimeout 是「名册刚变化」窗口的长度（R-027）：只有在这个窗口内
	// 未命中才做有界等待，窗口外立即报错（见 resolveWithinWindow）。
	defaultRosterWaitTimeout = 1500 * time.Millisecond
)

// 连接池指标（低基数：不带地址/服务名标签）。
const (
	metricPoolDials     = "sump_pool_dials_total"
	metricPoolReuses    = "sump_pool_reuses_total"
	metricPoolStale     = "sump_pool_stale_total"
	metricPoolExhausted = "sump_pool_exhausted_total"

	helpPoolDials     = "出站连接池：新建连接（拨号）的次数"
	helpPoolReuses    = "出站连接池：直接复用池内已有连接的次数"
	helpPoolStale     = "出站连接池：判定已失效而被丢弃的连接数（对端已关闭、握手失败）"
	helpPoolExhausted = "出站连接池：目标连接数已达上限且等待空位超时，被拒绝的调用次数"
)

// poolOptions 是连接池的有效参数（已在 New 里补齐默认值）。
type poolOptions struct {
	maxPerTarget       int
	maxInflightPerConn int
	maxIdlePerTarget   int
	idleTimeout        time.Duration
	maxTotal           int
	acquireTimeout     time.Duration
	dialAttempts       int
}

// poolDefaults 补齐出站连接池与名册等待的默认值（Config 里零值取默认，正数生效）。
func poolDefaults(cfg Config) (poolOptions, time.Duration) {
	opts := poolOptions{
		maxPerTarget:       cfg.PoolMaxPerTarget,
		maxInflightPerConn: cfg.PoolMaxInflightPerConn,
		maxIdlePerTarget:   cfg.PoolMaxIdlePerTarget,
		idleTimeout:        cfg.PoolIdleTimeout,
		maxTotal:           cfg.PoolMaxTotal,
		acquireTimeout:     cfg.PoolAcquireTimeout,
		dialAttempts:       cfg.PoolDialAttempts,
	}
	rosterWait := cfg.RosterWaitTimeout
	if opts.maxPerTarget <= 0 {
		opts.maxPerTarget = defaultPoolMaxPerTarget
	}
	if opts.maxInflightPerConn <= 0 {
		opts.maxInflightPerConn = defaultPoolMaxInflightPerConn
	}
	if opts.maxIdlePerTarget <= 0 {
		opts.maxIdlePerTarget = defaultPoolMaxIdlePerTarget
	}
	if opts.idleTimeout <= 0 {
		opts.idleTimeout = defaultPoolIdleTimeout
	}
	if opts.maxTotal <= 0 {
		opts.maxTotal = defaultPoolMaxTotal
	}
	if opts.acquireTimeout <= 0 {
		opts.acquireTimeout = defaultPoolAcquireTimeout
	}
	if opts.dialAttempts <= 0 {
		opts.dialAttempts = defaultPoolDialAttempts
	}
	if rosterWait <= 0 {
		rosterWait = defaultRosterWaitTimeout
	}
	return opts, rosterWait
}

// connPool 是按目标地址分组的出站连接池。
type connPool struct {
	opts    poolOptions
	dial    func(ctx context.Context, addr string) (*spv2.Client, error)
	metrics func() *spv2.Registry

	mu     sync.Mutex
	subs   map[string]*subPool
	total  int // 现有连接 + 正在拨号的预留名额
	closed bool
	// rosterAddrs 是上一次名册里的地址集合：名册变化时用它算出"消失/换地址"的目标。
	rosterAddrs map[string]bool
}

// subPool 是单个目标地址的连接集合。
type subPool struct {
	addr    string
	conns   []*poolConn
	dialing int
	// gen 是"地址有效性代"：名册联动丢弃旧地址时 +1，旧代连接归还时作废。
	gen int
	// wake 是空位通知：连接归还/摘除/关闭时 close 并换新，等待者据它重试。
	wake chan struct{}
}

// poolConn 是池内的一条连接。
type poolConn struct {
	client   *spv2.Client
	addr     string
	gen      int
	inflight int         // 借出中为 1（借出即独占），空闲为 0
	timer    *time.Timer // 空闲到期定时器（仅在空闲时存在）
	lastUsed time.Time
	removed  bool // 已从池中摘除（不重复摘、归还时收尾关闭）
}

func newConnPool(opts poolOptions, dial func(context.Context, string) (*spv2.Client, error), metrics func() *spv2.Registry) *connPool {
	return &connPool{
		opts:        opts,
		dial:        dial,
		metrics:     metrics,
		subs:        map[string]*subPool{},
		rosterAddrs: map[string]bool{},
	}
}

func (p *connPool) count(name, help string) {
	if p.metrics == nil {
		return
	}
	if m := p.metrics(); m != nil {
		m.Counter(name, help, nil, 1)
	}
}

// countN 一次记 n 个单位（0 也建序列：指标名要能被发现，而不是等第一次非零）。
func (p *connPool) countN(name, help string, n float64) {
	if n <= 0 || p.metrics == nil {
		return
	}
	if m := p.metrics(); m != nil {
		m.Counter(name, help, nil, n)
	}
}

// subLocked 取（或建）某个目标地址的分组；subs 只增不删，键是见过的目标地址。
func (p *connPool) subLocked(addr string) *subPool {
	sub := p.subs[addr]
	if sub == nil {
		sub = &subPool{addr: addr, wake: make(chan struct{})}
		p.subs[addr] = sub
	}
	return sub
}

// wakeLocked 叫醒正在等空位的调用方（它们持有旧的 wake 通道）。
func (p *connPool) wakeLocked(sub *subPool) {
	if sub.wake != nil {
		close(sub.wake)
	}
	sub.wake = make(chan struct{})
}

func (p *connPool) dead(pc *poolConn) bool {
	select {
	case <-pc.client.Done():
		return true
	default:
		return false
	}
}

// detachLocked 把连接移出池（不关闭，由调用方在锁外关闭）；幂等。
func (p *connPool) detachLocked(sub *subPool, pc *poolConn) {
	if pc.removed {
		return
	}
	pc.removed = true
	if pc.timer != nil {
		pc.timer.Stop()
		pc.timer = nil
	}
	for i, c := range sub.conns {
		if c == pc {
			sub.conns = append(sub.conns[:i], sub.conns[i+1:]...)
			if p.total > 0 {
				p.total--
			}
			return
		}
	}
}

// borrowableLocked 返回一条可接活的连接：在途数最少、且没到单连接在途上限的那条。
// 都满了返回 nil（这时才需要再开一条）。
func (p *connPool) borrowableLocked(sub *subPool) *poolConn {
	var best *poolConn
	for _, pc := range sub.conns {
		if pc.removed || pc.inflight >= p.opts.maxInflightPerConn {
			continue
		}
		if best == nil || pc.inflight < best.inflight {
			best = pc
		}
	}
	return best
}

// idleLocked 返回一条空闲连接（在途 0）；没有则 nil。
func (p *connPool) idleLocked(sub *subPool) *poolConn {
	for _, pc := range sub.conns {
		if pc.inflight == 0 && !pc.removed {
			return pc
		}
	}
	return nil
}

// reapLocked 丢弃已知关闭的空闲连接（取用前先剔除，不把死连接交给调用方）。
func (p *connPool) reapLocked(sub *subPool) (dead []*poolConn) {
	for _, pc := range append([]*poolConn(nil), sub.conns...) {
		if pc.inflight != 0 || pc.removed {
			continue // 借出中的连接由归还方收尾
		}
		if p.dead(pc) {
			p.detachLocked(sub, pc)
			dead = append(dead, pc)
		}
	}
	return dead
}

// acquire 借一条到 addr 的连接：优先复用（一条连接可同时承担多个调用），单条满了再开新的，
// 每目标/全局上限都满了就等空位（上限 acquireTimeout，受 ctx 约束）。
func (p *connPool) acquire(ctx context.Context, addr string) (*poolConn, error) {
	deadline := time.Now().Add(p.opts.acquireTimeout)
	var dead []*poolConn
	defer func() {
		for _, pc := range dead {
			_ = pc.client.Close()
		}
	}()
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, spv2.ErrCode(spv2.CodeUnavailable, "服务已关闭，不再复用出站连接", false, nil)
		}
		sub := p.subLocked(addr)
		if reaped := p.reapLocked(sub); len(reaped) > 0 {
			p.wakeLocked(sub)
			dead = append(dead, reaped...)
			// 指标注册表只持自己的锁，不回调池，故可在池锁内记数。
			p.countN(metricPoolStale, helpPoolStale, float64(len(reaped)))
		}
		if pc := p.borrowableLocked(sub); pc != nil {
			pc.inflight++
			pc.lastUsed = time.Now()
			if pc.timer != nil {
				pc.timer.Stop()
				pc.timer = nil
			}
			p.mu.Unlock()
			p.count(metricPoolReuses, helpPoolReuses)
			return pc, nil
		}
		// 拨号是单飞的（sub.dialing == 0）：同一个目标的冷启动只该握手一次，
		// 其余调用等它的结果再决定复用还是接着等空位。
		if sub.dialing == 0 && len(sub.conns) < p.opts.maxPerTarget && p.total < p.opts.maxTotal {
			sub.dialing++
			p.total++
			p.mu.Unlock()

			p.count(metricPoolDials, helpPoolDials)
			c, err := p.dial(ctx, addr)

			p.mu.Lock()
			sub = p.subLocked(addr)
			if sub.dialing > 0 {
				sub.dialing--
			}
			if p.total > 0 {
				p.total--
			}
			switch {
			case p.closed:
				p.mu.Unlock()
				if c != nil {
					_ = c.Close()
				}
				return nil, spv2.ErrCode(spv2.CodeUnavailable, "服务已关闭，不再复用出站连接", false, nil)
			case err != nil:
				p.wakeLocked(sub)
				p.mu.Unlock()
				return nil, err
			}
			pc := &poolConn{client: c, addr: addr, gen: sub.gen, inflight: 1, lastUsed: time.Now()}
			sub.conns = append(sub.conns, pc)
			p.total++
			p.wakeLocked(sub) // 叫醒等这条连接/等空位的调用方
			p.mu.Unlock()
			return pc, nil
		}
		// 单连接在途满了、每目标上限也到了：等空位（有上限，受 ctx 约束）。
		wait := time.Until(deadline)
		if wait <= 0 {
			p.mu.Unlock()
			p.count(metricPoolExhausted, helpPoolExhausted)
			return nil, spv2.ErrCode(spv2.CodeResourceExhausted,
				fmt.Sprintf("目标 %s 的出站连接已达上限 %d（每条最多 %d 个在途），等待空位超时",
					addr, p.opts.maxPerTarget, p.opts.maxInflightPerConn), true, nil)
		}
		wake := sub.wake
		p.mu.Unlock()

		timer := time.NewTimer(wait)
		select {
		case <-wake:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

// release 归还连接：连接的失效判定（已关闭/已换代/池已关）只在这里和 acquire 里发生。
// 多路复用下一条连接可能同时有多个调用，只有最后一个归还时才谈得上关闭或回收空闲。
func (p *connPool) release(pc *poolConn) {
	var toClose []*poolConn
	var stale int
	p.mu.Lock()
	sub := p.subLocked(pc.addr)
	if pc.inflight > 0 {
		pc.inflight--
	}
	last := pc.inflight == 0
	switch {
	case !last:
		// 还有别的调用在用这条连接：什么都不做。
	case pc.removed:
		// 已被摘出池（关闭 / 名册联动）：最后一个调用结束后关掉。
		toClose = append(toClose, pc)
	case p.closed || pc.gen != sub.gen:
		p.detachLocked(sub, pc)
		toClose = append(toClose, pc)
	case p.dead(pc):
		p.detachLocked(sub, pc)
		toClose = append(toClose, pc)
		stale++
	default:
		p.armIdleLocked(pc)
		toClose = append(toClose, p.trimIdleLocked(sub)...)
	}
	p.wakeLocked(sub)
	p.mu.Unlock()

	for _, c := range toClose {
		_ = c.client.Close()
	}
	p.countN(metricPoolStale, helpPoolStale, float64(stale))
}

// discard 丢弃一条已知不可用的连接（关闭并移出池），用于"帧可证明未发出"的失败：
// 握手失败的连接会把 hsErr 粘住，留在池里只会让后续调用全失败。
func (p *connPool) discard(pc *poolConn) {
	p.mu.Lock()
	sub := p.subLocked(pc.addr)
	p.detachLocked(sub, pc)
	p.wakeLocked(sub)
	p.mu.Unlock()
	_ = pc.client.Close()
	p.count(metricPoolStale, helpPoolStale)
}

// armIdleLocked 给空闲连接挂上到期关闭的定时器（不额外常驻 goroutine）。
func (p *connPool) armIdleLocked(pc *poolConn) {
	pc.lastUsed = time.Now()
	if pc.timer != nil {
		pc.timer.Stop()
	}
	if p.opts.idleTimeout <= 0 || pc.removed {
		return
	}
	pc.timer = time.AfterFunc(p.opts.idleTimeout, func() { p.expireIdle(pc) })
}

// expireIdle 是空闲到期回调：仍然空闲且确实又空闲了一整个 idleTimeout 才关闭。
func (p *connPool) expireIdle(pc *poolConn) {
	p.mu.Lock()
	if p.closed || pc.removed || pc.inflight != 0 || time.Since(pc.lastUsed) < p.opts.idleTimeout {
		p.mu.Unlock()
		return
	}
	sub := p.subLocked(pc.addr)
	p.detachLocked(sub, pc)
	p.wakeLocked(sub)
	p.mu.Unlock()
	_ = pc.client.Close()
}

// trimIdleLocked 超出「每目标空闲保留数」时关掉最旧的空闲连接（保留最近用过的）。
func (p *connPool) trimIdleLocked(sub *subPool) (closed []*poolConn) {
	idle := make([]*poolConn, 0, len(sub.conns))
	for _, pc := range sub.conns {
		if pc.inflight == 0 && !pc.removed {
			idle = append(idle, pc)
		}
	}
	for len(idle) > p.opts.maxIdlePerTarget {
		oldest := idle[0]
		for _, pc := range idle[1:] {
			if pc.lastUsed.Before(oldest.lastUsed) {
				oldest = pc
			}
		}
		p.detachLocked(sub, oldest)
		closed = append(closed, oldest)
		rest := idle[:0]
		for _, pc := range idle {
			if pc != oldest {
				rest = append(rest, pc)
			}
		}
		idle = rest
	}
	return closed
}

// rosterChanged 接收新名册的地址集合：消失或换地址的目标，旧空闲连接立即关闭，
// 在途连接不打断（归还时作废），避免服务重启后继续用半开连接。
// 这里关掉的连接同样计入 sump_pool_stale_total：它们是被判定失效而丢弃的，
// 在指标上必须和其它失效路径一样可见（在途连接在归还时关闭，不在此处重复计数）。
func (p *connPool) rosterChanged(addrs map[string]bool) {
	var toClose []*poolConn
	p.mu.Lock()
	for addr := range p.rosterAddrs {
		if addrs[addr] {
			continue
		}
		sub := p.subs[addr]
		if sub == nil {
			continue
		}
		sub.gen++ // 旧代连接一律作废
		for _, pc := range append([]*poolConn(nil), sub.conns...) {
			p.detachLocked(sub, pc)
			if pc.inflight == 0 {
				toClose = append(toClose, pc)
			}
			// 在途连接：removed 已置位，归还时关闭，不打断本次调用。
		}
		p.wakeLocked(sub)
	}
	p.rosterAddrs = addrs
	p.mu.Unlock()

	for _, pc := range toClose {
		_ = pc.client.Close()
	}
	p.countN(metricPoolStale, helpPoolStale, float64(len(toClose)))
}

// closeAll 关闭全部池内连接（Shutdown 用）：先置关闭标记让新调用立刻失败，
// 再关闭每条连接；不等待在途调用（它们会因连接关闭如实失败）。
func (p *connPool) closeAll() {
	var all []*poolConn
	p.mu.Lock()
	p.closed = true
	for _, sub := range p.subs {
		for _, pc := range append([]*poolConn(nil), sub.conns...) {
			p.detachLocked(sub, pc)
			all = append(all, pc)
		}
		p.wakeLocked(sub)
	}
	p.total = 0
	p.mu.Unlock()
	for _, pc := range all {
		_ = pc.client.Close()
	}
}

// poolSnapshot 返回某目标地址当前池内连接（只读，供断言/观测）。
func (p *connPool) poolSnapshot(addr string) []*poolConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub := p.subs[addr]
	if sub == nil {
		return nil
	}
	return append([]*poolConn(nil), sub.conns...)
}
