package hub

import (
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// 两个接收端都暂不完成第一次写入，避免测试依赖 map 的遍历顺序。
type rosterRecorder struct {
	received chan int64
	release  chan struct{}
	stop     sync.Once
}

func newRecorder(t *testing.T) *rosterRecorder {
	c := &rosterRecorder{received: make(chan int64, 32), release: make(chan struct{})}
	t.Cleanup(func() { _ = c.Close() })
	return c
}
func (r *rosterRecorder) SendEvent(typ string, payload any) error {
	if typ == protocol.TypeRoster {
		r.received <- payload.(protocol.RosterPayload).Revision
		<-r.release
	}
	return nil
}
func (r *rosterRecorder) Close() error { r.stop.Do(func() { close(r.release) }); return nil }

func wantRoster(t *testing.T, r *rosterRecorder, rev int64) {
	t.Helper()
	select {
	case got := <-r.received:
		if got != rev {
			t.Fatalf("名册版本 = %d，期望 %d", got, rev)
		}
	case <-time.After(time.Second):
		t.Fatalf("未收到版本 %d，可能被其他连接拖住", rev)
	}
}

func TestRosterBroadcastIsolatesSlowConnections(t *testing.T) {
	h := New(log.New(io.Discard, "", 0))
	a, b := newRecorder(t), newRecorder(t)
	h.Register(protocol.ServiceCard{Name: "first"}, a)
	r, _ := h.Register(protocol.ServiceCard{Name: "second"}, b)
	done := make(chan struct{})
	go func() { h.Broadcast(r); close(done) }()
	wantRoster(t, a, r.Revision)
	wantRoster(t, b, r.Revision)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("广播等待接收端完成，注册和离线扫描会一起停住")
	}
	_ = b.Close()
	r2, _ := h.Register(protocol.ServiceCard{Name: "second", Description: "next"}, b)
	h.Broadcast(r2)
	wantRoster(t, b, r2.Revision)
	h.Broadcast(r)
	r3, _ := h.Register(protocol.ServiceCard{Name: "second", Description: "latest"}, b)
	h.Broadcast(r3)
	wantRoster(t, b, r3.Revision)
	_ = a.Close()
	wantRoster(t, a, r3.Revision)
}

type stalledClose struct {
	*rosterRecorder
	closing chan struct{}
}

func (c *stalledClose) Close() error {
	close(c.closing)
	<-c.release
	return nil
}

func TestHubRemovesBeforeClosing(t *testing.T) {
	for _, kind := range []string{"bye", "sweep"} {
		t.Run(kind, func(t *testing.T) {
			h := New(log.New(io.Discard, "", 0))
			old := &stalledClose{newRecorder(t), make(chan struct{})}
			h.Register(protocol.ServiceCard{Name: "worker", HeartbeatMS: 1}, old)
			returned := make(chan struct{})
			go func() {
				if kind == "bye" {
					h.MarkOffline("worker")
				} else {
					h.Sweep(time.Now().Add(time.Minute), time.Second)
				}
				close(returned)
			}()
			select {
			case <-old.closing:
			case <-time.After(time.Second):
				t.Fatal("未关闭旧连接")
			}
			replacement := newRecorder(t)
			ready := make(chan struct{})
			go func() { h.Register(protocol.ServiceCard{Name: "worker"}, replacement); close(ready) }()
			select {
			case <-ready:
			case <-time.After(time.Second):
				t.Fatal("关闭连接时仍占用注册表锁")
			}
			_ = old.rosterRecorder.Close()
			select {
			case <-returned:
			case <-time.After(time.Second):
				t.Fatal("下线没有返回")
			}
			if c, ok := h.Conn("worker"); !ok || c != replacement {
				t.Fatal("旧连接下线导致新注册丢失")
			}
		})
	}
}

type failedWriter struct {
	*rosterRecorder
	closed chan struct{}
}

func (c *failedWriter) SendEvent(typ string, payload any) error {
	_ = c.rosterRecorder.SendEvent(typ, payload)
	return io.ErrClosedPipe
}

func (c *failedWriter) Close() error {
	close(c.closed)
	return c.rosterRecorder.Close()
}

func TestRosterWriteFailureDoesNotDisconnectReplacement(t *testing.T) {
	h := New(log.New(io.Discard, "", 0))
	a := &failedWriter{newRecorder(t), make(chan struct{})}
	b := newRecorder(t)
	first, _ := h.Register(protocol.ServiceCard{Name: "worker"}, a)
	h.Broadcast(first)
	wantRoster(t, a.rosterRecorder, first.Revision)
	next, _ := h.Register(protocol.ServiceCard{Name: "worker", Description: "replacement"}, b)
	h.Broadcast(next)
	wantRoster(t, b, next.Revision)
	_ = a.rosterRecorder.Close()
	select {
	case <-a.closed:
	case <-time.After(time.Second):
		t.Fatal("旧连接写失败后未清理")
	}
	if cur, ok := h.Conn("worker"); !ok || cur != b {
		t.Fatal("旧连接写失败导致新连接丢失")
	}
}

func TestRosterBurstKeepsLatestSnapshot(t *testing.T) {
	h := New(log.New(io.Discard, "", 0))
	c := newRecorder(t)
	card := protocol.ServiceCard{Name: "worker"}
	first, _ := h.Register(card, c)
	h.Broadcast(first)
	wantRoster(t, c, first.Revision)
	for i := range 500 {
		card.HeartbeatMS = int64(i + 1)
		r, _ := h.Register(card, c)
		h.Broadcast(r)
		h.Broadcast(first)
	}
	last := h.Snapshot()
	h.mu.Lock()
	sub := h.conns[card.Name]
	valid := sub.writing && sub.pending != nil && sub.pending.Revision == last.Revision
	h.mu.Unlock()
	if !valid || len(c.received) != 0 {
		t.Fatal("同一订阅应只保留最后一份待发送快照")
	}
	_ = c.Close()
	wantRoster(t, c, last.Revision)
}
