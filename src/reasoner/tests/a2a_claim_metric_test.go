package tests

// M2 S2-2：A2A 入队失败必须可见（不假成功）。reasoner 侧的 claim 已移交 session
// （step_open 的 ClaimA2AForStep），入队失败由 message_post 的错误回执 surfaced。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

func TestA2APostFailureSurfaced(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "收到", ToolCalls: []llm.ToolCall{judgeDone()}}}}
	s, _, mem := startAttrEnv(t, fake)
	mem.SetA2APostError(errors.New("队列坏了"))
	c := dialNative(t, s, "peer-agent")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	msgCall, err := spv2.NewCall("w-src", spv2.AgentRef("peer-agent"), spv2.ServiceRef("reasoner"), "message", protocol.MessagePayload{
		Text: "进展？", Work: "w-target",
	})
	if err != nil {
		t.Fatal(err)
	}
	var ack struct {
		Status string `msgpack:"status"`
		Queued bool   `msgpack:"queued"`
	}
	if err := c.CallDecode(ctx, msgCall, &ack); err == nil {
		t.Fatalf("入队失败时 A2A message 应明确报错，实际受理: %+v", ack)
	}
	if got := mem.A2AQueueLen("w-target"); got != 0 {
		t.Fatalf("入队失败不应留下消息: %d", got)
	}
}
