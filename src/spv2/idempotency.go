package spv2

import (
	"sync"
	"time"
)

// IdempotencyCache 是可选的幂等缓存。只缓存 unary reply；stream 不缓存。
type IdempotencyCache struct {
	mu        sync.Mutex
	ttl       time.Duration
	entries   map[idemKey]*idemEntry
	nextSweep time.Time
}

type idemKey struct {
	kind, actor, method, key string
}

type idemEntry struct {
	key     idemKey
	ready   chan struct{}
	frame   Frame
	expires time.Time
}

// NewIdempotencyCache 创建缓存；ttl<=0 用 1h。
func NewIdempotencyCache(ttl time.Duration) *IdempotencyCache {
	if ttl <= 0 {
		ttl = time.Hour
	}
	return &IdempotencyCache{ttl: ttl, entries: make(map[idemKey]*idemEntry)}
}

func idemKeyOf(f Frame) idemKey {
	return idemKey{f.From.Kind, f.From.ID, f.Method, f.IdempotencyKey}
}

// 查重和登记必须同锁。等待者持有本轮条目，唤醒后不能按键重查下一轮的结果。
func (c *IdempotencyCache) begin(key idemKey) (*idemEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !now.Before(c.nextSweep) {
		c.sweep(now)
	}
	if e := c.entries[key]; e != nil && (e.expires.IsZero() || now.Before(e.expires)) {
		return e, false
	}
	e := &idemEntry{key: key, ready: make(chan struct{})}
	c.entries[key] = e
	return e, true
}

// 没有普通回复的流结束时只释放登记。旧调用的清理不能删除同键的新一轮。
func (c *IdempotencyCache) finish(e *idemEntry, f Frame) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[e.key] != e || !e.expires.IsZero() {
		return
	}
	if f.Type == TypeReply {
		f.Body = append([]byte(nil), f.Body...)
		e.frame = f
		e.expires = time.Now().Add(c.ttl)
	} else {
		delete(c.entries, e.key)
	}
	close(e.ready)
}

func (c *IdempotencyCache) sweep(now time.Time) int {
	n := 0
	for key, e := range c.entries {
		if e.expires.IsZero() {
			continue
		}
		if !now.Before(e.expires) {
			delete(c.entries, key)
			continue
		}
		n++
	}
	c.nextSweep = now.Add(c.ttl)
	return n
}

// Len 返回有效的普通回复条数，不计在途调用。
func (c *IdempotencyCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sweep(time.Now())
}
