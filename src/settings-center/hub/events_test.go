package hub

import (
	"io"
	"log"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NouSart/sump/protocol"
)

// gate 模拟客户端已经收到首个写入，但不再继续读。
type eventRecorder struct {
	done   chan struct{}
	closed sync.Once
	gate   chan struct{}
	seen   []string
}

func newEventRecorder(t *testing.T, stalled bool) *eventRecorder {
	c := &eventRecorder{done: make(chan struct{}), gate: make(chan struct{})}
	if !stalled {
		close(c.gate)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (c *eventRecorder) ConnectionDone() <-chan struct{} { return c.done }
func (c *eventRecorder) Close() error {
	c.closed.Do(func() { close(c.done) })
	return nil
}
func (c *eventRecorder) SendEvent(typ string, payload any) error {
	name := typ
	if p, ok := payload.(protocol.SettingsEventPayload); ok {
		name = p.Results[0].Key
	}
	c.seen = append(c.seen, name)
	select {
	case <-c.gate:
		return nil
	case <-c.done:
		return io.ErrClosedPipe
	}
}

func settingEvent(key string) protocol.SettingsEventPayload {
	return protocol.SettingsEventPayload{Service: "svc", Cause: "set_setting", Results: []protocol.SettingResult{{Key: key, OK: true}}}
}

func TestSettingsBroadcastDoesNotWaitForSlowReceiver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		a, b := newEventRecorder(t, true), newEventRecorder(t, true)
		defer a.Close()
		defer b.Close()
		h.Register(protocol.ServiceCard{Name: "a"}, a)
		h.Register(protocol.ServiceCard{Name: "b"}, b)
		returned := make(chan struct{})
		go func() {
			h.BroadcastEvent(protocol.TypeSettings, settingEvent("mode"))
			close(returned)
		}()
		synctest.Wait()
		select {
		case <-returned:
		default:
			t.Error("中心广播被慢连接阻塞")
		}
		if len(a.seen) != 1 || len(b.seen) != 1 {
			t.Errorf("两个写入应当独立，收到 %v、%v", a.seen, b.seen)
		}
		close(b.gate)
		r, _ := h.Register(protocol.ServiceCard{Name: "new"}, nil)
		h.Broadcast(r)
		synctest.Wait()
		if len(b.seen) != 2 || b.seen[1] != protocol.TypeRoster {
			t.Errorf("正常连接没有继续接收名册: %v", b.seen)
		}
	})
}

func TestSettingsWaitForRegistrationAndKeepOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		c := newEventRecorder(t, false)
		_, err := h.RegisterAndReply(protocol.ServiceCard{Name: "one"}, c, func(protocol.RosterPayload) error {
			first := settingEvent("first")
			h.BroadcastEvent(protocol.TypeSettings, first)
			synctest.Wait()
			first.Results[0].Key = "mutated"
			h.BroadcastEvent(protocol.TypeSettings, settingEvent("second"))
			synctest.Wait()
			if len(c.seen) != 0 {
				t.Errorf("注册回执之前收到了设置事件: %v", c.seen)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(c.seen) != 2 || c.seen[0] != "first" || c.seen[1] != "second" {
			t.Fatalf("变更丢失或乱序: %v", c.seen)
		}
	})
}

func TestOfflineDropsPendingSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		c := newEventRecorder(t, true)
		defer c.Close()
		h.Register(protocol.ServiceCard{Name: "one", HeartbeatMS: 1000}, c)
		go h.BroadcastEvent(protocol.TypeSettings, settingEvent("first"))
		synctest.Wait()
		go h.BroadcastEvent(protocol.TypeSettings, settingEvent("queued"))
		synctest.Wait()
		time.Sleep(2100 * time.Millisecond)
		h.Sweep(time.Now(), time.Second)
		if _, ok := h.NoteSeen("one", c); !ok {
			t.Fatal("超时后原连接未能恢复")
		}
		close(c.gate)
		synctest.Wait()
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("resumed"))
		synctest.Wait()
		if len(c.seen) != 2 || c.seen[0] != "first" || c.seen[1] != "resumed" {
			t.Fatalf("恢复后不应补发超时前积压的单项状态: %v", c.seen)
		}
	})
}

func TestEventQueueOverflowIsLocal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		slow, fast := newEventRecorder(t, true), newEventRecorder(t, false)
		defer slow.Close()
		card := protocol.ServiceCard{Name: "slow"}
		h.Register(card, slow)
		h.Register(protocol.ServiceCard{Name: "fast"}, fast)
		for i := 0; i <= maxPendingEvents; i++ {
			h.BroadcastEvent(protocol.TypeSettings, settingEvent(strconv.Itoa(i)))
			synctest.Wait()
		}
		if !connected(slow) || len(slow.seen) != 1 || len(fast.seen) != maxPendingEvents+1 {
			t.Fatal("达到等待上限前不应断开，正在写入的一项不计入等待队列")
		}
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("overflow"))
		synctest.Wait()
		if _, ok := h.Conn(card.Name); ok || connected(slow) || !connected(fast) {
			t.Fatal("应只断开积压的订阅")
		}
		if _, ok := h.Lookup(card.Name); !ok {
			t.Fatal("发送失败不能直接删除名片")
		}
		next := newEventRecorder(t, false)
		h.Register(card, next)
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("current"))
		synctest.Wait()
		if !slices.Equal(next.seen, []string{"current"}) || len(fast.seen) != maxPendingEvents+3 {
			t.Fatalf("替换后误投旧事件或其他订阅受损: %v, %d", next.seen, len(fast.seen))
		}
	})
}

func TestEventQueuesShareOneWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		c := newEventRecorder(t, true)
		defer c.Close()
		h.Register(protocol.ServiceCard{Name: "a"}, c)
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("first"))
		synctest.Wait()
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("second"))
		for i := 1; i <= 10; i++ {
			r, _ := h.Register(protocol.ServiceCard{Name: "b", HeartbeatMS: int64(i)}, nil)
			h.Broadcast(r)
		}
		synctest.Wait()
		if !slices.Equal(c.seen, []string{"first"}) {
			t.Fatalf("同一连接并发写入: %v", c.seen)
		}
		close(c.gate)
		synctest.Wait()
		if !slices.Equal(c.seen, []string{"first", protocol.TypeRoster, "second"}) {
			t.Fatalf("设置应按序，名册应合并: %v", c.seen)
		}
	})
}

func TestRefreshKeepsOneWriterAndPendingEvents(t *testing.T) {
	for _, stage := range []string{"online", "recovering"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := New(log.New(io.Discard, "", 0))
				c := newEventRecorder(t, true)
				defer c.Close()
				card := protocol.ServiceCard{Name: "watch", HeartbeatMS: 1000}
				reply := func(protocol.RosterPayload) error { return nil }
				if _, err := h.RegisterAndReply(card, c, reply); err != nil {
					t.Fatal(err)
				}
				h.BroadcastEvent(protocol.TypeSettings, settingEvent("sending"))
				synctest.Wait()
				want := []string{"sending"}
				if stage == "online" {
					h.BroadcastEvent(protocol.TypeSettings, settingEvent("queued"))
					want = append(want, "queued")
				} else if _, changed := h.Sweep(time.Now().Add(2500*time.Millisecond), time.Second); !changed {
					t.Fatal("未形成超时窗口")
				}
				// 第二次调用有新的发送句柄，但共享原连接的生命周期。
				wrapped := struct{ Conn }{c}
				_, err := h.RegisterAndReply(card, wrapped, func(protocol.RosterPayload) error {
					h.BroadcastEvent(protocol.TypeSettings, settingEvent("during"))
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				h.BroadcastEvent(protocol.TypeSettings, settingEvent("after"))
				synctest.Wait()
				if !slices.Equal(c.seen, []string{"sending"}) {
					t.Errorf("原发送阻塞时另开了发送者: %v", c.seen)
				}
				close(c.gate)
				synctest.Wait()
				want = append(want, "during", "after")
				if !slices.Equal(c.seen, want) {
					t.Errorf("重注册前后事件顺序: %v, 期望 %v", c.seen, want)
				}
			})
		})
	}
}

// 摘牌后的核对通知只能排给刚恢复的那个连接，不广播，也不能转交给接替者。
func TestRecheckTargetsOriginalSubscriber(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		defer h.Stop()
		old, current, other := newEventRecorder(t, false), newEventRecorder(t, false), newEventRecorder(t, false)
		h.Register(protocol.ServiceCard{Name: "worker"}, old)
		h.Register(protocol.ServiceCard{Name: "observer"}, other)
		h.Register(protocol.ServiceCard{Name: "worker"}, current)
		h.RecheckSettings("worker", old, []protocol.SettingResult{{Key: "stale"}})
		results := []protocol.SettingResult{{Key: "current"}}
		h.RecheckSettings("worker", current, results)
		results[0].Key = "changed"
		synctest.Wait()
		if !slices.Equal(current.seen, []string{"current"}) || len(old.seen)+len(other.seen) != 0 {
			t.Fatalf("通知归属有误: %v %v %v", old.seen, current.seen, other.seen)
		}
	})
}

func TestSameConnectionLateReceiptDoesNotRetireRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		c := newEventRecorder(t, false)
		defer c.Close()
		card := protocol.ServiceCard{Name: "watch"}
		_, err := h.RegisterAndReply(card, c, func(protocol.RosterPayload) error {
			if _, err := h.RegisterAndReply(card, c, func(protocol.RosterPayload) error { return nil }); err != nil {
				t.Fatal(err)
			}
			return io.ErrClosedPipe
		})
		if err != io.ErrClosedPipe {
			t.Fatal("未返回首次回执错误")
		}
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("latest"))
		synctest.Wait()
		if !slices.Equal(c.seen, []string{"latest"}) {
			t.Fatal("旧回执误删了同连接上的新订阅")
		}
	})
}

func TestPendingSettingsDoNotFollowReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		a, b := newEventRecorder(t, true), newEventRecorder(t, false)
		card := protocol.ServiceCard{Name: "a"}
		h.Register(card, a)
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("active"))
		synctest.Wait()
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("old"))
		h.Register(card, b)
		_ = a.Close()
		synctest.Wait()
		h.BroadcastEvent(protocol.TypeSettings, settingEvent("new"))
		synctest.Wait()
		if !slices.Equal(a.seen, []string{"active"}) || !slices.Equal(b.seen, []string{"new"}) {
			t.Fatalf("设置事件串到其他连接: %v, %v", a.seen, b.seen)
		}
	})
}

// Close 已开始、底层 WebSocket 还未返回时，不能重新确认这条即将失效的连接。
func TestRegistrationDuringSubscriptionClose(t *testing.T) {
	for _, cause := range []string{"overflow", "bye", "expired"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := New(log.New(io.Discard, "", 0))
				old := &stalledClose{newRecorder(t), make(chan struct{})}
				defer old.rosterRecorder.Close()
				card := protocol.ServiceCard{Name: "one", HeartbeatMS: 1000}
				r, _ := h.Register(card, old)
				switch cause {
				case "overflow":
					h.Broadcast(r)
					synctest.Wait()
					for i := 0; i <= maxPendingEvents; i++ {
						h.BroadcastEvent(protocol.TypeSettings, settingEvent("update"))
					}
				case "bye":
					go h.Bye(card.Name, old)
				case "expired":
					go h.Sweep(time.Now().Add(4*time.Second), time.Second)
				}
				synctest.Wait()
				select {
				case <-old.closing:
				default:
					t.Fatal("未开始关闭")
				}
				replied := false
				if _, err := h.RegisterAndReply(card, &nextCall{old.rosterRecorder}, func(protocol.RosterPayload) error {
					replied = true
					return nil
				}); err == nil || replied {
					t.Error("正在关闭的连接被重新登记")
				}
				fresh := newEventRecorder(t, false)
				_, err := h.RegisterAndReply(card, fresh, func(protocol.RosterPayload) error { return nil })
				if err != nil {
					t.Fatal(err)
				}
				_ = old.rosterRecorder.Close()
				synctest.Wait()
				if cur, ok := h.Conn(card.Name); !ok || cur != fresh || !connected(fresh) {
					t.Fatal("旧连接收尾影响了新注册")
				}
			})
		})
	}
}
