package tests

// spec §6.8 A2A 最小闭环：agent 消息带目标 work → session 队列入队；
// 该 work 下一次开任务时 claim→注入→ack（跨 work 消息不丢、不假成功）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

func TestA2AMessageQueuedThenInjected(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "收到", ToolCalls: []llm.ToolCall{judgeDone()}}}}
	s, _, mem := startAttrEnv(t, fake)
	mem.setTask(&protocol.Task{ID: "task-a2a", Name: "A2A"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// strict 下每个 from 一条自己的签名连接：agent 消息与入口消息是两种身份。
	cAgent := dialNative(t, s, "peer-agent")
	cBoss := dialNative(t, s, "stub-boss")

	// 1) agent 带目标 work 发消息：入队，不假装已注入。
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
	if err := cAgent.CallDecode(ctx, msgCall, &ack); err != nil {
		t.Fatalf("A2A message 未被受理: %v", err)
	}
	if ack.Status != "accepted" || !ack.Queued {
		t.Fatalf("A2A message 回执不符: %+v", ack)
	}
	if got := mem.A2AQueueLen("w-target"); got != 1 {
		t.Fatalf("入队数量 = %d, want 1", got)
	}

	// 2) 同一 work 开任务：先 claim/注入/ack，再跑 LLM。
	userCall, err := spv2.NewCall("w-target", spv2.ServiceRef("stub-boss"), spv2.ServiceRef("reasoner"), "message", protocol.MessagePayload{
		Text: "继续", Conversation: "conv-a2a", Sender: &protocol.Sender{Channel: "private", Name: "boss", Owner: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Status string `msgpack:"status"`
	}
	if err := cBoss.CallDecode(ctx, userCall, &rec); err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}
	if rec.Status != "accepted" {
		t.Fatalf("message 回执不符: %+v", rec)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		last := fake.LastRequest()
		if last != nil {
			found := false
			for _, m := range last.Messages {
				if strings.Contains(m.Content, "进展？") && strings.Contains(m.Content, "A2A") {
					found = true
				}
			}
			if found {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	last := fake.LastRequest()
	joined := ""
	if last != nil {
		for _, m := range last.Messages {
			joined += m.Content + "\n"
		}
	}
	if !strings.Contains(joined, "进展？") || !strings.Contains(joined, "A2A") {
		t.Fatalf("队列消息没有注入模型上下文: %q", joined)
	}
	if got := mem.A2AQueueLen("w-target"); got != 0 {
		t.Fatalf("claim 后队列还有 %d 条", got)
	}
	// ack 由收口帧（trigger_complete）带来，它排在这一步的 deliver 之后：上面的等待只等到
	// 「模型看到这条消息」，负载下这之后还有 step_commit → deliver → trigger_complete 三段网络
	// 往返。断言「收口之后不该再有未确认」的前提必须先成立——等这一帧真到账（有界，超时说
	// 明链路没走到收口），等到了仍然要求 0：不放宽断言，只是不去测调度速度。
	waitTriggerComplete(t, mem, "w-target")
	if got := mem.A2AClaimedCount(); got != 0 {
		t.Fatalf("ack 后仍有 %d 条未确认", got)
	}
}

// waitTriggerComplete 等到该 work 的收口帧（trigger_complete）被替身记下再返回。
// 替身在同一个临界区里记载荷并确认（删除）该 work 领取的 A2A 消息，所以「记下了」
// 就意味着 ack 已经发生：断言看得到的就是收口后的状态。
func waitTriggerComplete(t *testing.T, mem *stubMemory, work string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, c := range mem.TriggerCompletes() {
			if c.Work == work {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待 work %q 的 trigger_complete 超时（收口没发生，未确认数量无从断言）", work)
}
