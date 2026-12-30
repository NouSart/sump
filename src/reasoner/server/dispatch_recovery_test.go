package server

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

func TestDispatchRequiresPermit(t *testing.T) {
	for _, tc := range []struct {
		name, reply, code string
		failed            bool
	}{
		{"missing", "", "", true}, {"unrelated", "another-call", "", true},
		{"already-issued", "", spv2.CodeConflict, false}, {"unavailable", "", spv2.CodeUnavailable, false},
		{"ledger-error", "", spv2.CodeInternal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := startStepEnv(t, stepEnvOpts{})
			env.sess.mu.Lock()
			env.sess.permitReply = func(string) (string, string) { return tc.reply, tc.code }
			env.sess.mu.Unlock()
			env.fake.Replies = []llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{
				stepToolCall("files__save", "{}"), stepToolCall("worker__run", "{}"),
			}}}
			out, err := runStep(t, env.s)
			if err != nil || out["status"] != "calls" {
				t.Fatalf("step: %v %v", out, err)
			}
			snap := env.sess.snapshot()
			if len(snap.charges) != 2 || len(env.files.framesSnapshot())+len(env.worker.framesSnapshot()) != 0 {
				t.Fatalf("没有匹配的许可不得出站: %+v", snap.charges)
			}
			if tc.failed {
				if len(snap.reports) != 1 || snap.reports[0].CallID != "call-1" || snap.reports[0].Payload.Phase != "failed" || !strings.Contains(snap.reports[0].Payload.Text, "派发许可") {
					t.Fatalf("旧会话服务必须显式报错: %+v", snap.reports)
				}
			} else if len(snap.reports) != 0 {
				t.Fatalf("不能用抢占失败覆盖真实结果: %+v", snap.reports)
			}
		})
	}
}

func TestRedispatchRechecksToolAndPayload(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	open := stepReasonOpen()
	open.Phase = "redispatch"
	open.Redispatch = []protocol.RedispatchItem{
		{CallID: "was-async", Service: "files", Action: "save", Input: []byte{0x80}},
		{CallID: "was-sync", Service: "worker", Action: "run", Sync: true, Input: []byte{0x80}},
		{CallID: "no-payload", Service: "files", Action: "save", Sync: true},
		{CallID: "internal", Service: "session", Action: "work_get", Sync: true, Input: []byte{0x80}},
		{CallID: "valid", Service: "worker", Action: "run", Input: []byte{0x80}},
	}
	env.sess.mu.Lock()
	env.sess.openResp = open
	env.sess.mu.Unlock()
	if _, err := runStep(t, env.s); err != nil {
		t.Fatal(err)
	}
	snap := env.sess.snapshot()
	sent := env.worker.framesSnapshot()
	if len(sent) != 1 || sent[0].CallID != "valid" || len(env.files.framesSnapshot()) != 0 || len(snap.reports) != 0 || len(snap.completes) != 1 || len(snap.charges) != 1 || env.fake.CallCount() != 0 {
		t.Fatalf("仅可派发有效工具，补派发时未预扣的调用须扣减一次: sent=%d charges=%d reports=%d completes=%d", len(sent), len(snap.charges), len(snap.reports), len(snap.completes))
	}
}

func TestRedispatchRosterChangedDuringPermit(t *testing.T) {
	for _, tt := range []string{"revoked", "shortened", "stream", "unchanged"} {
		t.Run(tt, func(t *testing.T) {
			env := startStepEnv(t, stepEnvOpts{})
			open := stepReasonOpen()
			open.Phase = "redispatch"
			open.Redispatch = []protocol.RedispatchItem{{CallID: "prior", Service: "worker", Action: "run", Input: []byte{0x80}, RetrySinceMS: time.Now().Add(-time.Minute).UnixMilli(), RetryUntilMS: time.Now().Add(time.Minute).UnixMilli()}}
			env.sess.mu.Lock()
			env.sess.openResp = open
			env.sess.prepaid = map[string]bool{"prior": true}
			var seen atomic.Bool
			// Session 仍按旧声明同意补发，执行端在收到许可前先收到新名册。
			env.sess.permitReply = func(id string) (string, string) {
				c := env.center
				c.mu.Lock()
				card := c.cards["worker"]
				card.Methods = append([]spv2.Method(nil), card.Methods...)
				var desired spv2.Method
				for i := range card.Methods {
					m := &card.Methods[i]
					if m.Name != "run" {
						continue
					}
					switch tt {
					case "revoked":
						m.Idempotent = false
					case "shortened":
						m.IdempotencyTTLMS = 1000
					case "stream":
						m.Streaming = true
					}
					desired = *m
				}
				c.cards["worker"] = card
				roster := c.rosterLocked()
				conn := c.conns["reasoner"]
				c.mu.Unlock()
				if err := conn.SendEvent("roster", roster); err != nil {
					t.Error(err)
					return "", spv2.CodeConflict
				}
				limit := time.Now().Add(2 * time.Second)
				for time.Now().Before(limit) {
					m, ok := env.s.advertisedTool("worker", "run")
					if ok && m.Idempotent == desired.Idempotent && m.Streaming == desired.Streaming && m.IdempotencyTTLMS == desired.IdempotencyTTLMS {
						seen.Store(true)
						return id, ""
					}
					time.Sleep(time.Millisecond)
				}
				return "", spv2.CodeConflict
			}
			env.sess.mu.Unlock()
			if _, err := runStep(t, env.s); err != nil {
				t.Fatal(err)
			}
			if !seen.Load() {
				t.Fatal("没有在许可返回前观测到名册更新")
			}
			if n := len(env.worker.framesSnapshot()); (tt == "unchanged" && n != 1) || (tt != "unchanged" && n != 0) {
				t.Fatalf("名册变更场景 %s 实际出站 %d", tt, n)
			}
		})
	}
}

func TestRedispatchWindowBoundaries(t *testing.T) {
	m := spv2.Method{Tool: true, Shape: spv2.ShapeCall, Idempotent: true, LongRunning: true, IdempotencyTTLMS: 500}
	for _, c := range []struct {
		name              string
		since, until, now int64
		want              bool
	}{
		{"first-send", 0, 0, 1000, true},
		{"valid", 1000, 2000, 1499, true},
		{"local-expiry", 1000, 2000, 1500, false},
		{"original-expiry", 1000, 1200, 1200, false},
		{"clock-behind", 1000, 1200, 999, false},
		{"missing-start", 0, 1200, 1020, false},
		{"missing-end", 1000, 0, 1020, false},
	} {
		if got := retryAllowed(m, c.since, c.until, c.now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	m.Idempotent = false
	if !retryAllowed(m, 0, 0, 1000) {
		t.Fatal("首次派发无需工具支持去重")
	}
}
