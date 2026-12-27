package hub

import (
	"errors"
	"io"
	"log"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NouSart/sump/protocol"
)

func TestSettingReportFollowsHeartbeatLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(log.New(io.Discard, "", 0))
		s, err := NewSettings("", nil)
		if err != nil {
			t.Fatal(err)
		}
		card := protocol.ServiceCard{Name: "svc", HeartbeatMS: 1000}
		s.Declare(card.Name, []protocol.Setting{{Key: "mode", ReadOnly: true}})
		report := func(c Conn, seq int64, value string, wantErr error, actual string) {
			t.Helper()
			p := protocol.ReportSettingPayload{Service: card.Name, Key: "mode", Value: value, Seq: seq}
			_, accepted, err := s.ReportFrom(h, card.Name, c, p)
			if accepted != (err == nil && value == actual) {
				t.Fatalf("seq=%d: accepted=%t", seq, accepted)
			}
			if !errors.Is(err, wantErr) || s.Items(card.Name)[0].Actual != actual {
				t.Fatalf("seq=%d: err=%v, actual=%q, want %v, %q", seq, err, s.Items(card.Name)[0].Actual, wantErr, actual)
			}
		}
		a, b := newRecorder(t), newRecorder(t)
		h.Register(card, a)
		report(&nextCall{a}, 5, "a", nil, "a")
		time.Sleep(2100 * time.Millisecond)
		h.Sweep(time.Now(), time.Second)
		report(a, 8, "offline", ErrRetiredReporter, "a")
		if _, resumed := h.NoteSeen(card.Name, &nextCall{a}); !resumed {
			t.Fatal("原连接未能恢复")
		}
		report(a, 3, "late", nil, "a")
		h.Register(card, &nextCall{a})
		report(a, 4, "late", nil, "a")
		report(a, 6, "current", nil, "current")
		h.Register(card, b)
		report(a, 99, "retired", ErrRetiredReporter, "current")
		report(b, 1, "b", nil, "b")
		_ = a.Close()
		h.Sweep(time.Now(), time.Second)
		if len(h.registered) != 1 {
			t.Fatalf("关闭后的登记数 = %d", len(h.registered))
		}
		report(a, 100, "closed", ErrRetiredReporter, "b")
		h.Stop()
		report(b, 2, "stopped", ErrRetiredReporter, "b")
		if len(h.registered) != 0 {
			t.Fatal("关停后仍保留连接信号")
		}
	})
}

func TestReportRegistrationCleanup(t *testing.T) {
	h := New(log.New(io.Discard, "", 0))
	card := protocol.ServiceCard{Name: "svc"}
	for i := 0; i < 256; i++ {
		c := newRecorder(t)
		h.Register(card, c)
		_ = c.Close()
	}
	h.Sweep(time.Now(), time.Second)
	if len(h.registered) != 0 {
		t.Fatalf("扫描后仍有 %d 条失效连接记录", len(h.registered))
	}
}
