package tests

// M2 S2-2：user_hold 改语义为「停手落到账本」——对 paused_items 逐个 call_control{cancel}，
// 并把 work 状态推进到 cancelled。不再维护内存停手表（旧次级停手兜底唤醒已退役）。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

func TestUserHoldCancelsCallAndWork(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "hold-item", protocol.BatchKindOnce)
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"echo hi"}`}}}},
		{Role: "assistant", Content: "完成", ToolCalls: []llm.ToolCall{judgeDone()}},
	}}
	s, _, mem := startReportEnv(t, sc, fake)
	sendUser(t, s, "hold receipt test")
	var original spv2.Frame
	select {
	case original = <-async.calls:
	case <-time.After(5 * time.Second):
		t.Fatal("tool was not dispatched")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialAs(t, ctx, s.WsURL(), "reasoner", "stub-boss")
	call, err := spv2.NewCall(original.Work, spv2.ServiceRef("stub-boss"), spv2.ServiceRef("reasoner"), "user_hold",
		protocol.UserHoldPayload{ConversationID: "default", Hold: protocol.UserHoldSecondary, PausedItems: []string{"call-1"}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Call(ctx, call)
	if err != nil {
		t.Fatalf("hold rejected: %v", err)
	}
	var result struct {
		Status string `msgpack:"status"`
		Level  string `msgpack:"level"`
	}
	if err := protocol.DecodeRaw(resp.Body, &result); err != nil || result.Status != "accepted" || result.Level != "secondary" {
		t.Fatalf("hold 回执不符: %v %+v", err, result)
	}
	// work 状态推进到 cancelled（停手落账）。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !containsStr(mem.WorkStatuses(), "cancelled") {
		time.Sleep(20 * time.Millisecond)
	}
	if !containsStr(mem.WorkStatuses(), "cancelled") {
		t.Fatalf("停手应把 work 推进到 cancelled: %v", mem.WorkStatuses())
	}
}
