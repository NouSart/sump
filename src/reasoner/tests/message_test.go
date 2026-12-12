package tests

// 生产入口验证（M2 S2-2 无状态入口）：human(authority=owner) 的 message 只做
// work_open → store(wake:true) → 立即返回；不调 context、不调模型、不开黑板。
// A2A（agent）消息入队到目标 work 并 wake{kind:message} 唤醒它。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

func TestHumanMessageRegistersAndWakesOnly(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "好的"}}}
	s, _, mem := startAttrEnv(t, fake)
	c := dialNative(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, err := spv2.NewCall("w-msg-human", spv2.HumanRef("owner"), spv2.ServiceRef("reasoner"), "message", protocol.MessagePayload{
		Text: "帮我看看", Conversation: "c-msg-human",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Status string `msgpack:"status"`
	}
	if err := c.CallDecode(ctx, call, &out); err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}
	if out.Status != "accepted" {
		t.Fatalf("回执不符: %+v", out)
	}
	if wo := mem.WorkOpens()["w-msg-human"]; wo.ConversationID != "c-msg-human" || wo.TaskName != "帮我看看" {
		t.Fatalf("work_open 应带上会话与任务名: %+v", wo)
	}
	// 用户消息 store 必须带 wake:true（由会话服务创建触发并唤醒），且带 work / 幂等键。
	var userStore protocol.StorePayload
	for _, sp := range mem.Stores() {
		if sp.Role == "user" {
			userStore = sp
		}
	}
	if userStore.Work != "w-msg-human" || userStore.ClientItemID == "" || !userStore.Wake {
		t.Fatalf("用户消息 store 应带 work / 非空 client_item_id / wake:true: %+v", userStore)
	}
	// 入口只登记+唤醒：不调 context（无 recall）、不调模型、不留黑板。
	if mem.Recalls() != 0 {
		t.Fatalf("无状态入口不应调 context: recalls=%d", mem.Recalls())
	}
	if n := fake.CallCount(); n != 0 {
		t.Fatalf("无状态入口不应调模型: %d", n)
	}
	// 黑板零残留由 server 包同包断言覆盖（assertNoStepState）；这里以「无 recall / 无模型」
	// 证明入口没有启动旧的黑板轮次。
}

// TestA2AMessageEnqueuesAndWakesTarget：agent 消息入队到目标 work，并 wake{kind:message}
// 唤醒目标智能体（原来只在开任务时领取、从不唤醒）。
func TestA2AMessageEnqueuesAndWakesTarget(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "hi"}}}
	s, _, mem := startAttrEnv(t, fake)
	c := dialNative(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, err := spv2.NewCall("w-src", spv2.AgentRef("A"), spv2.ServiceRef("reasoner"), "message", protocol.MessagePayload{
		Text: "进展如何", Work: "w-target",
	})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Status string `msgpack:"status"`
		Queued bool   `msgpack:"queued"`
	}
	if err := c.CallDecode(ctx, call, &out); err != nil {
		t.Fatalf("A2A message 未被受理: %v", err)
	}
	if out.Status != "accepted" || !out.Queued {
		t.Fatalf("回执应标 queued: %+v", out)
	}
	if mem.A2AQueueLen("w-target") != 1 {
		t.Fatalf("消息应入队到目标 work: %d", mem.A2AQueueLen("w-target"))
	}
	wakes := mem.Wakes()
	if len(wakes) != 1 || wakes[0].Work != "w-target" || wakes[0].Trigger.Kind != "message" || wakes[0].Trigger.Item == "" {
		t.Fatalf("应 wake{kind:message} 唤醒目标 work: %+v", wakes)
	}
	if n := fake.CallCount(); n != 0 {
		t.Fatalf("A2A 入队不应调模型: %d", n)
	}
}
