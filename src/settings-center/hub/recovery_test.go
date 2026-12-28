package hub

import (
	"io"
	"log"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NouSart/sump/protocol"
)

func TestHeartbeatRecoveryOnlyClaimsCurrentUnsentValues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const name = "worker"
		h := New(log.New(io.Discard, "", 0))
		c := newRecorder(t)
		defer c.Close()
		s, err := NewSettings("", nil)
		if err != nil {
			t.Fatal(err)
		}
		decl := []protocol.Setting{
			{Key: "mode", Default: "default"}, {Key: "first"}, {Key: "next"},
			{Key: "secret", Secret: true}, {Key: "read-only", ReadOnly: true}, {Key: "sent"}, {Key: "changed"},
		}
		h.Register(protocol.ServiceCard{Name: name, HeartbeatMS: 1000}, c)
		s.Declare(name, decl)
		change := func(k string, v *string) Push {
			t.Helper()
			_, p, err := s.Change(name, k, v)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		value := "override"
		sent := change("sent", &value)
		if !s.BeginPush(name, &sent) {
			t.Fatal("未开始下发")
		}
		time.Sleep(2100 * time.Millisecond)
		if _, ok := h.Sweep(time.Now(), time.Second); !ok {
			t.Fatal("未进入恢复期")
		}
		save := func(p Push, cause string) {
			t.Helper()
			if _, ok := h.LookupForPush(name, []Push{p}, []int{0}, cause); ok {
				t.Fatal("错误找到离线服务")
			}
		}
		old := change("mode", &value)
		reset := change("mode", nil)
		save(reset, "reset_setting")
		save(old, "set_setting")
		save(sent, "set_setting")
		save(change("secret", &value), "set_setting")
		save(change("changed", &value), "set_setting")
		// 不同键的标记以相反顺序到达。补发时应沿用声明顺序。
		save(change("next", &value), "set_setting")
		save(change("first", &value), "set_setting")
		if _, pending, ok := h.Heartbeat(name, newRecorder(t)); ok || len(pending) > 0 {
			t.Fatal("错误连接领走了补发记录")
		}
		_, missed, ok := h.Heartbeat(name, c)
		if !ok || len(missed) != 4 {
			t.Fatalf("补发标记包含秘密项或已发送的项，或丢失了仍有效的项: %+v", missed)
		}
		if _, pending, ok := h.Heartbeat(name, c); ok || len(pending) > 0 {
			t.Fatal("心跳重复领取同一批记录")
		}
		// 释放名册锁与领取设置锁之间发生更新，旧值不能重发。
		change("changed", nil)
		plans := s.RecoveryPlan(name, missed)
		resetPlan, setPlan := plans["reset_setting"], plans["set_setting"]
		if len(plans) != 2 || len(resetPlan) != 1 || resetPlan[0].Key != "mode" || resetPlan[0].Value != "default" || resetPlan[0].Overridden {
			t.Fatalf("重置没有恢复到预设: %+v", plans)
		}
		if len(setPlan) != 2 || setPlan[0].Key != "first" || setPlan[1].Key != "next" {
			t.Fatalf("已下发、秘密、过时或其他键混入计划: %+v", plans)
		}
		if len(s.RecoveryPlan(name, missed)) != 0 || s.FinishPush(name, reset, false) {
			t.Fatal("重复领取或旧失败覆盖补发")
		}
		if !s.BeginPush(name, &resetPlan[0]) || !s.FinishPush(name, resetPlan[0], true) {
			t.Fatal("补发回执被错误淘汰")
		}
		if _, ok := h.LookupForPush(name, []Push{reset}, []int{0}, "reset_setting"); !ok {
			t.Fatal("心跳在最后一次寻址前恢复，应直接走普通下发")
		}
	})
}

func TestRecoveryPlanCannotCrossRegistration(t *testing.T) {
	for _, order := range []string{"replacement-first", "heartbeat-first", "expired", "bye", "shutdown"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const name = "worker"
				h := New(log.New(io.Discard, "", 0))
				s, err := NewSettings("", nil)
				if err != nil {
					t.Fatal(err)
				}
				join := func(c Conn) {
					t.Helper()
					card := protocol.ServiceCard{Name: name, HeartbeatMS: 1000}
					_, err := h.RegisterService(card, c, s, []protocol.Setting{{Key: "mode"}}, func(protocol.RosterPayload) error { return nil })
					if err != nil {
						t.Fatal(err)
					}
				}
				old := newRecorder(t)
				defer old.Close()
				join(old)
				time.Sleep(2100 * time.Millisecond)
				h.Sweep(time.Now(), time.Second)
				value := "v1"
				_, p, err := s.Change(name, "mode", &value)
				if err != nil {
					t.Fatal(err)
				}
				h.LookupForPush(name, []Push{p}, []int{0}, "set_setting")
				switch order {
				case "heartbeat-first":
					_, m, ok := h.Heartbeat(name, old)
					if !ok || len(m) != 1 {
						t.Fatal("未领取漏送标记")
					}
					join(newRecorder(t))
					if len(s.RecoveryPlan(name, m)) != 0 {
						t.Fatal("上轮计划覆盖新注册")
					}
				case "replacement-first":
					join(newRecorder(t))
				case "bye":
					h.Bye(name, old)
				case "expired":
					time.Sleep(time.Second)
					h.Sweep(time.Now(), time.Second)
				case "shutdown":
					h.Stop()
				}
				if _, m, ok := h.Heartbeat(name, old); ok || len(m) > 0 || len(h.offline) != 0 {
					t.Fatal("遗留旧订阅的漏送标记")
				}
			})
		})
	}
}
