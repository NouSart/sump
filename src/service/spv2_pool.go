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
// 每个 Service 拥有自己的池，按目标地址复用。strict 对端在 hello 时确认调用方身份，
// 此后每一帧的 from.id 都要和连接身份一致。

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

// poolDefaults 补齐出站连接池的默认值（Config 里零值取默认，正数生效）。
func poolDefaults(cfg Config) poolOptions {
	opts := poolOptions{
		maxPerTarget:       cfg.PoolMaxPerTarget,
		maxInflightPerConn: cfg.PoolMaxInflightPerConn,
		maxIdlePerTarget:   cfg.PoolMaxIdlePerTarget,
		idleTimeout:        cfg.PoolIdleTimeout,
		maxTotal:           cfg.PoolMaxTotal,
		acquireTimeout:     cfg.PoolAcquireTimeout,
		dialAttempts:       cfg.PoolDialAttempts,
	}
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
	return opts
}

// connPool 是按目标地址分组的出站连接池。
type connPool struct {
	opts    poolOptions
	dial    func(ctx context.Context, addr string) (*spv2.Client, error)
	metrics func() *spv2.Registry

	mu       sync.Mutex
	subs     map[string]*subPool
	total    int // 现有连接 + 正在拨号的预留名额
	closed   bool
	capacity chan struct{} // 只在有目标等待全局名额时创建
	// rosterAddrs 是上一次名册里的地址集合：名册变化时用它算出"消失/换地址"的目标。
	rosterAddrs map[string]bool
}

// subPool 是单个目标地址的连接集合。
type subPool struct {
	addr       string
	conns      []*poolConn
	cancelDial context.CancelFunc // 同一目标一次只拨一条，摘除或关停时可取消。
	// gen 是"地址有效性代"：名册联动丢弃旧地址时 +1，旧代连接归还时作废。
	gen     int
	retired bool // 已从名册摘除，旧连接和拨号全部退出后可移除地址组。
	// wake 是本目标的空位通知，连接归还、摘除、关闭时唤醒等待者。
	wake chan struct{}
}

// 一次调用的排队、拨号、握手失败重拨都绑定同一代。原地址重新上线也不能接走旧请求。
type poolTarget struct {
	sub *subPool
	gen int
}

func (p *connPool) target(addr string) poolTarget {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub := p.subLocked(addr)
	sub.retired = false
	return poolTarget{sub, sub.gen}
}

// poolConn 是池内的一条连接。
type poolConn struct {
	client   *spv2.Client
	addr     string
	gen      int
	inflight int         // 共用这条连接的在途调用数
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

// countN 一次记 n 个单位。
func (p *connPool) countN(name, help string, n float64) {
	if n <= 0 || p.metrics == nil {
		return
	}
	if m := p.metrics(); m != nil {
		m.Counter(name, help, nil, n)
	}
}

// subLocked 取（或建）某个目标地址的分组。
func (p *connPool) subLocked(addr string) *subPool {
	sub := p.subs[addr]
	if sub == nil {
		sub = &subPool{addr: addr}
		p.subs[addr] = sub
	}
	return sub
}

// wakeLocked 叫醒正在等空位的调用方（它们持有旧的 wake 通道）。
func (p *connPool) wakeLocked(sub *subPool) {
	if sub.wake != nil {
		close(sub.wake)
		sub.wake = nil
	}
	if sub.retired && len(sub.conns) == 0 && sub.cancelDial == nil {
		delete(p.subs, sub.addr)
	}
}

// 名额释放或有连接变空闲时，别的目标也可以拨号。
func (p *connPool) wakeCapacityLocked() {
	if p.capacity != nil {
		close(p.capacity)
		p.capacity = nil
	}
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
			copy(sub.conns[i:], sub.conns[i+1:])
			sub.conns[len(sub.conns)-1] = nil
			sub.conns = sub.conns[:len(sub.conns)-1]
			p.total--
			p.wakeCapacityLocked()
			return
		}
	}
}

// borrowableLocked 返回一条可接活的连接：在途数最少、且没到单连接在途上限的那条。
// 都满了返回 nil（这时才需要再开一条）。
func (p *connPool) borrowableLocked(sub *subPool) *poolConn {
	var best *poolConn
	for _, pc := range sub.conns {
		if pc.removed || pc.gen != sub.gen || pc.inflight >= p.opts.maxInflightPerConn {
			continue
		}
		if best == nil || pc.inflight < best.inflight {
			best = pc
		}
	}
	return best
}

// 只在全局名额已满且本目标无法复用时找最久未用的空闲连接。不能挤掉在途调用。
func (p *connPool) reclaimIdleLocked() *poolConn {
	var oldest *poolConn
	for _, sub := range p.subs {
		for _, pc := range sub.conns {
			if pc.inflight == 0 && (oldest == nil || pc.lastUsed.Before(oldest.lastUsed)) {
				oldest = pc
			}
		}
	}
	if oldest != nil {
		sub := p.subs[oldest.addr]
		p.detachLocked(sub, oldest)
		p.wakeLocked(sub)
	}
	return oldest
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

func (p *connPool) targetErrLocked(target poolTarget) error {
	if p.closed {
		return spv2.ErrCode(spv2.CodeUnavailable, "服务已关闭，不再复用出站连接", false, nil)
	}
	if target.gen != target.sub.gen {
		return spv2.ErrCode(spv2.CodeUnavailable, "名册中的目标地址已失效，调用未发送", false, nil)
	}
	return nil
}

// acquire 借一条到目标的连接：优先复用（一条连接可同时承担多个调用），单条满了再开新的，
// 每目标/全局上限都满了就等空位（上限 acquireTimeout，受 ctx 约束）。
func (p *connPool) acquire(ctx context.Context, target poolTarget) (*poolConn, error) {
	sub := target.sub
	addr := sub.addr
	deadline := time.Now().Add(p.opts.acquireTimeout)
	waited := false
	var dead []*poolConn
	defer func() {
		p.closeStale(dead)
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if err := p.targetErrLocked(target); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if waited && !time.Now().Before(deadline) {
			p.mu.Unlock()
			p.count(metricPoolExhausted, helpPoolExhausted)
			return nil, spv2.ErrCode(spv2.CodeResourceExhausted,
				fmt.Sprintf("目标 %s 等待出站连接超时（每目标上限 %d，全局上限 %d，每条最多 %d 个在途）",
					addr, p.opts.maxPerTarget, p.opts.maxTotal, p.opts.maxInflightPerConn), true, nil)
		}
		if reaped := p.reapLocked(sub); len(reaped) > 0 {
			p.wakeLocked(sub)
			dead = append(dead, reaped...)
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
		// 同一个目标同时只拨一条。全局名额满时，先尝试用其它目标的空闲名额。
		canDial := sub.cancelDial == nil && len(sub.conns) < p.opts.maxPerTarget
		var idle *poolConn
		if canDial && p.total >= p.opts.maxTotal {
			idle = p.reclaimIdleLocked()
		}
		if canDial && p.total < p.opts.maxTotal {
			dialCtx, cancel := context.WithCancel(ctx)
			sub.cancelDial = cancel
			p.total++
			p.mu.Unlock()

			if idle != nil {
				_ = idle.client.Close()
			}
			p.count(metricPoolDials, helpPoolDials)
			c, err := p.dial(dialCtx, addr)
			cancel()

			p.mu.Lock()
			sub.cancelDial = nil
			if invalid := p.targetErrLocked(target); invalid != nil {
				err = invalid
			} else if ctx.Err() != nil {
				err = ctx.Err()
			}
			p.wakeLocked(sub)
			if err != nil {
				p.total--
				p.wakeCapacityLocked()
				p.mu.Unlock()
				if c != nil {
					_ = c.Close()
				}
				return nil, err
			}
			pc := &poolConn{client: c, addr: addr, gen: sub.gen, inflight: 1, lastUsed: time.Now()}
			sub.conns = append(sub.conns, pc)
			p.mu.Unlock()
			return pc, nil
		}
		// 全局名额不足的调用同时监听本目标，名册摘除时无需等到超时。
		var capacity <-chan struct{}
		if canDial {
			if p.capacity == nil {
				p.capacity = make(chan struct{})
			}
			capacity = p.capacity
		}
		if sub.wake == nil {
			sub.wake = make(chan struct{})
		}
		wake := sub.wake
		p.mu.Unlock()

		waited = true
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-wake:
			timer.Stop()
		case <-capacity:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

// release 归还连接。断开或换代的连接不再回到空闲队列。
// 多路复用下一条连接可能同时有多个调用，只有最后一个归还时才谈得上关闭或回收空闲。
func (p *connPool) release(pc *poolConn) {
	var toClose []*poolConn
	var stale int
	p.mu.Lock()
	if pc.removed {
		p.mu.Unlock()
		return
	}
	sub := p.subs[pc.addr]
	if pc.inflight > 0 {
		pc.inflight--
	}
	last := pc.inflight == 0
	switch {
	case !last:
		// 还有别的调用在用这条连接：什么都不做。
	case p.closed || pc.gen != sub.gen || p.dead(pc):
		p.detachLocked(sub, pc)
		toClose = append(toClose, pc)
		stale++
	default:
		p.armIdleLocked(pc)
		toClose = append(toClose, p.trimIdleLocked(sub)...)
		p.wakeCapacityLocked()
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
	if pc.removed {
		p.mu.Unlock()
		return
	}
	sub := p.subs[pc.addr]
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
	sub := p.subs[pc.addr]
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

// rosterChanged 与名册更新一起生效。先摘掉空闲和未握手的连接，
// 已可发送业务的连接等最后一次归还。实际关闭和指标回调都放在锁外。
func (p *connPool) rosterChanged(addrs map[string]bool) []*poolConn {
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
		sub.retired = true
		if sub.cancelDial != nil {
			sub.cancelDial()
		}
		for _, pc := range append([]*poolConn(nil), sub.conns...) {
			// 在途连接仅停止借出，仍计入上限，供关停时查找和关闭。
			if pc.inflight == 0 || !pc.client.Handshook() {
				p.detachLocked(sub, pc)
				toClose = append(toClose, pc)
			}
		}
		p.wakeLocked(sub)
	}
	p.rosterAddrs = addrs
	p.mu.Unlock()
	return toClose
}

func (p *connPool) closeStale(toClose []*poolConn) {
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
	p.wakeCapacityLocked()
	for _, sub := range p.subs {
		sub.retired = true
		if sub.cancelDial != nil {
			sub.cancelDial()
		}
		for _, pc := range append([]*poolConn(nil), sub.conns...) {
			p.detachLocked(sub, pc)
			all = append(all, pc)
		}
		p.wakeLocked(sub)
	}
	// 未返回的拨号仍持有预留名额，拨号退出时负责归还。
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
