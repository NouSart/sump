// 派发幂等：同一调用方用同一幂等键重复派发 run 时，只在第一次走受理路径
// （命令只执行一次），后续帧拿回同一份受理回执（句柄相同、phase 相同）。
//
// 为什么这份保证落在 shell 自己身上：SPv2 服务端的重放缓存（spv2.WithIdempotency）
// 只在骨架把它接上时才生效，而服务骨架当前没有接线（见执行记录 s3-m1.md 的 M1-4）。
// 名片上的 idempotent 声明说的是「这个 method 的行为幂等」，所以保证必须由本服务给出，
// 不能只写一个没人生效的标记。键的算法与 SPv2 服务端同形（from.kind + from.id +
// method + idempotency_key）：将来骨架接上缓存后，两层结论一致、互不冲突（外层先命中，
// 内层不再被调用），也不会出现「执行两次」。
package server

import (
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// defaultIdempotencyTTL 是派发重放缓存的保留时长，也是名片上 idempotency_ttl_ms
// 声明的值：一次派发及其回执在 1 小时内保持可重放。
const defaultIdempotencyTTL = time.Hour

// sweepAt 是缓存条数到多少时才顺带清一次过期项（避免每条都全表扫）。
const sweepAt = 64

// dispatchEntry 是一次派发的重放登记：ready 关闭前表示「领跑者仍在受理」，
// 关闭后 ok 说明是否缓存了受理回执。
type dispatchEntry struct {
	ready   chan struct{}
	finish  sync.Once
	res     protocol.ShellRunResult
	ok      bool
	expires time.Time // 仅 ok 时有意义；在 dispatchIdempotency.mu 下读写
}

func (e *dispatchEntry) settle(res protocol.ShellRunResult, ok bool) {
	e.finish.Do(func() {
		e.res, e.ok = res, ok
		close(e.ready)
	})
}

// dispatchIdempotency 是 run 的派发重放缓存（按幂等键）。
type dispatchIdempotency struct {
	ttl time.Duration
	now func() time.Time // 测试可注入

	mu      sync.Mutex
	entries map[string]*dispatchEntry
}

func newDispatchIdempotency(ttl time.Duration) *dispatchIdempotency {
	if ttl <= 0 {
		ttl = defaultIdempotencyTTL
	}
	return &dispatchIdempotency{ttl: ttl, now: time.Now, entries: map[string]*dispatchEntry{}}
}

// dispatchKeyOf 取一帧的派发幂等键；空串表示这帧没带幂等键（不走缓存）。
// 键的组成与 SPv2 服务端 idemKeyOf 同形：同一个人（kind+id）对同一 method 用同一键
// 才算同一次派发，别把不同调用方的同一个键混成一次。
func dispatchKeyOf(f spv2.Frame) string {
	key := strings.TrimSpace(f.IdempotencyKey)
	if key == "" {
		return ""
	}
	return f.From.Kind + "\x00" + f.From.ID + "\x00" + f.Method + "\x00" + key
}

// begin 领一次派发：leader=true 表示由调用方执行受理并在结束时 settle；
// leader=false 时返回的条目会在领跑者收尾（或被放弃）后关闭 ready。
func (c *dispatchIdempotency) begin(key string) (e *dispatchEntry, leader bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if cur, ok := c.entries[key]; ok {
		if cur.expires.IsZero() || now.Before(cur.expires) {
			return cur, false
		}
		delete(c.entries, key) // 过期：让这一帧成为新的领跑者
	}
	e = &dispatchEntry{ready: make(chan struct{})}
	c.entries[key] = e
	c.sweepLocked(now)
	return e, true
}

// complete 记下领跑者的受理回执：之后的重复帧直接拿它，不再执行。
// 在途登记不可能被 sweep 清掉（expires 为零），所以这里只需补上过期时刻。
func (c *dispatchIdempotency) complete(e *dispatchEntry, res protocol.ShellRunResult) {
	c.mu.Lock()
	e.expires = c.now().Add(c.ttl)
	c.mu.Unlock()
	e.settle(res, true)
}

// abandon 撤销一次没受理成的领跑：不缓存结论（未受理没有副作用），
// 放行等待者，让它们自己再试一次。
func (c *dispatchIdempotency) abandon(key string, e *dispatchEntry) {
	c.mu.Lock()
	if c.entries[key] == e {
		delete(c.entries, key)
	}
	c.mu.Unlock()
	e.settle(protocol.ShellRunResult{}, false)
}

// sweepLocked 清掉过期条目，把内存钉在「最近一小时内的派发」这个量级上。
func (c *dispatchIdempotency) sweepLocked(now time.Time) {
	if len(c.entries) < sweepAt {
		return
	}
	for k, e := range c.entries {
		if !e.expires.IsZero() && now.After(e.expires) {
			delete(c.entries, k)
		}
	}
}
