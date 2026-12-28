package hub

import (
	"io"
	"log"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NouSart/sump/protocol"
)

func TestReplacementUsesItsOwnHeartbeat(t *testing.T) {
	h := New(log.New(io.Discard, "", 0))
	old, current := newRecorder(t), newRecorder(t)
	card := protocol.ServiceCard{Name: "one", HeartbeatMS: 1000}
	h.Register(card, old)
	h.Register(card, current)
	// 上一条连接的心跳晚于新注册到达，不能替新连接续期。
	fixed := time.Unix(1, 0)
	h.lastSeen[card.Name] = fixed
	if _, change := h.NoteSeen(card.Name, old); change || h.lastSeen[card.Name] != fixed {
		t.Fatal("迟到的旧连接心跳续期了新注册")
	}
	if _, change := h.NoteSeen(card.Name, current); change || !h.lastSeen[card.Name].After(fixed) {
		t.Fatal("当前连接的心跳未续期")
	}
	if _, ok := h.Bye(card.Name, old); ok {
		t.Fatal("旧连接的告别摘除了新注册")
	}
	if c, ok := h.Conn(card.Name); !ok || c != current || !connected(current) {
		t.Fatal("新注册连接已变更或被关闭")
	}
}

func TestHeartbeatAfterByeKeepsServiceOffline(t *testing.T) {
	h := New(log.New(io.Discard, "", 0))
	old := newRecorder(t)
	h.Register(protocol.ServiceCard{Name: "one"}, old)
	off, ok := h.MarkOffline("one")
	if !ok {
		t.Fatal("下线失败")
	}
	for _, c := range []Conn{nil, old} {
		if _, changed := h.NoteSeen("one", c); changed || h.Snapshot().Revision != off.Revision {
			t.Fatal("告别后仍被延迟心跳拉回")
		}
	}
}

// 注册、心跳和告别是三次调用，在同一连接上共享关闭信号。
type nextCall struct{ *rosterRecorder }

func TestStopDuringRegistration(t *testing.T) {
	h := New(log.New(io.Discard, "", 0))
	late, ready, fresh := newRecorder(t), newRecorder(t), newRecorder(t)
	h.Register(protocol.ServiceCard{Name: "late", HeartbeatMS: 10000}, late)
	h.mu.Lock()
	h.lastSeen["late"] = time.Now().Add(-21 * time.Second)
	h.mu.Unlock()
	if _, changed := h.Sweep(time.Now(), time.Second); !changed || len(h.offline) != 1 {
		t.Fatal("未进入恢复窗口")
	}
	h.Register(protocol.ServiceCard{Name: "ready"}, ready)
	card := protocol.ServiceCard{Name: "joining"}
	_, err := h.RegisterAndReply(card, fresh, func(r protocol.RosterPayload) error {
		next, _ := h.Register(protocol.ServiceCard{Name: "other"}, nil)
		h.Broadcast(next)
		h.Stop()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.RegisterAndReply(card, fresh, func(protocol.RosterPayload) error {
		t.Fatal("关停后仍尝试注册")
		return nil
	}); err == nil {
		t.Fatal("关停后仍接受注册")
	}
	if _, changed := h.NoteSeen("late", late); changed {
		t.Fatal("停止后仍可恢复")
	}
	h.Stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.conns)+len(h.offline)+len(h.lastSeen)+len(h.cards) != 0 || len(fresh.received) != 0 {
		t.Fatal("关停时仍有订阅、待恢复服务或待推送名册")
	}
}

func TestHeartbeatRecoveryWindow(t *testing.T) {
	for _, tc := range []string{"resume", "bye", "expired", "closed", "replace", "reregister", "missed-scan"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := New(log.New(io.Discard, "", 0))
				c, other := newRecorder(t), newRecorder(t)
				call := &nextCall{c}
				card := protocol.ServiceCard{Name: "one", HeartbeatMS: 1000}
				r, _ := h.Register(card, c)
				time.Sleep(2 * time.Second)
				if _, changed := h.Sweep(time.Now(), time.Second); changed {
					t.Fatal("正好两个周期时提前摘除")
				}
				if tc == "missed-scan" {
					time.Sleep(time.Second)
				}
				time.Sleep(time.Millisecond)
				off, changed := h.Sweep(time.Now(), time.Second)
				if !changed || len(off.Services) != 0 || off.Revision != r.Revision+1 {
					t.Fatal("超时摘除或版本号错误")
				}
				if _, ok := h.Conn(card.Name); ok {
					t.Fatal("离线连接仍接受广播")
				}
				if tc == "missed-scan" {
					if connected(c) || len(h.offline) != 0 {
						t.Fatal("扫描较晚时不应额外延长恢复窗口")
					}
					return
				}
				if !connected(c) {
					t.Fatal("允许恢复时连接被提前关闭")
				}
				if _, changed := h.NoteSeen(card.Name, other); changed {
					t.Fatal("非原注册连接恢复了服务")
				}
				switch tc {
				case "resume":
					restored, ok := h.NoteSeen(card.Name, call)
					if !ok || restored.Revision != off.Revision+1 || len(restored.Services) != 1 {
						t.Fatal("原连接没有复归")
					}
					if got, ok := h.Conn(card.Name); !ok || got != c {
						t.Fatal("复归后未沿用注册发送端")
					}
					h.Broadcast(restored)
					wantRoster(t, c, restored.Revision)
					if _, changed := h.NoteSeen(card.Name, call); changed {
						t.Fatal("同一连接多次复归")
					}
					return
				case "bye":
					if _, ok := h.Bye(card.Name, other); ok {
						t.Fatal("其他连接终止了恢复窗口")
					}
					if got, ok := h.Bye(card.Name, call); !ok || got.Revision != off.Revision {
						t.Fatal("离线期间告别不应再次推进版本")
					}
				case "expired":
					time.Sleep(999 * time.Millisecond)
				case "closed":
					_ = c.Close()
				case "replace":
					h.Register(card, other)
					if _, ok := h.Bye(card.Name, call); ok {
						t.Fatal("旧连接终止了替代连接")
					}
					off = h.Snapshot()
				case "reregister":
					changed, err := h.RegisterAndReply(card, call, func(r protocol.RosterPayload) error {
						if r.Revision != off.Revision+1 {
							t.Fatal("重注册没有恢复名片")
						}
						return nil
					})
					if err != nil || !changed || !connected(c) || len(h.offline) != 0 {
						t.Fatal("同一连接重新注册时被错误关闭")
					}
					return
				}
				if _, changed := h.NoteSeen(card.Name, call); changed {
					t.Fatal("无效心跳错误恢复了服务")
				}
				if _, changed := h.Sweep(time.Now(), time.Second); changed || h.Snapshot().Revision != off.Revision {
					t.Fatal("清理旧订阅不应产生名册变化")
				}
				if len(h.offline) != 0 || connected(c) {
					t.Fatal("遗留超时连接")
				}
			})
		})
	}
}
