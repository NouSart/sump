package server

import (
	"strings"
	"testing"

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
