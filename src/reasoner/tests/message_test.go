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

// TestHumanMessageRegistersAndWakesOnly：human 身份的 message 只做
// work_open → store(wake:true) → 立即返回；不调 context、不调模型、不开黑板。
// 第四步 B4 起来源按账本事实判定：这里的替身把该 work 的入口登记成发送方身份
// （等价于 work_open 的 boss = 发送方）。
func TestHumanMessageRegistersAndWakesOnly(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "好的"}}}
	s, _, mem := startAttrEnv(t, fake)
	mem.setWorkEntry("owner")
	c := dialNative(t, s, "owner")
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

// TestMessageRejectsNonEntrySender：来源不是该 work 的入口就拒绝（自称 owner / runtime 也不认），
// 且零副作用——不建 work、不落消息、不唤醒。
func TestMessageRejectsNonEntrySender(t *testing.T) {
	fake := &llm.Fake{}
	s, _, mem := startAttrEnv(t, fake)
	// 该 work 的入口是 stub-boss（不是下面任何一个发送方身份）。
	mem.setWorkEntry("stub-boss")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cases := []struct {
		name string
		from spv2.Ref
		body protocol.MessagePayload
	}{
		{"human 自称 owner 但不是入口", spv2.HumanRef("owner"), protocol.MessagePayload{Text: "hi", Conversation: "c-x"}},
		{"service 冒充入口", spv2.ServiceRef("mallory"), protocol.MessagePayload{
			Text: "hi", Conversation: "c-x", Sender: &protocol.Sender{Channel: "private", Owner: true},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// strict 下每个 from 一条自己的签名连接：合法登记身份但并非该 work 的入口 → 拒绝。
			c := dialNative(t, s, tc.from.ID)
			call, err := spv2.NewCall("w-non-entry", tc.from, spv2.ServiceRef("reasoner"), "message", tc.body)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Call(ctx, call); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("非入口来源的 message 应 permission_denied，实际: %v", err)
			}
		})
	}
	if n := len(mem.WorkOpens()); n != 0 {
		t.Fatalf("被拒的 message 不得登记 work: %d", n)
	}
	if n := len(mem.Stores()); n != 0 {
		t.Fatalf("被拒的 message 不得落消息: %d", n)
	}
	if n := len(mem.Wakes()); n != 0 {
		t.Fatalf("被拒的 message 不得唤醒: %d", n)
	}
	if n := fake.CallCount(); n != 0 {
		t.Fatalf("被拒的 message 不得调模型: %d", n)
	}
}

// TestA2AMessageEnqueuesAndWakesTarget：agent 消息入队到目标 work，并 wake{kind:message}
// 唤醒目标智能体（原来只在开任务时领取、从不唤醒）。
func TestA2AMessageEnqueuesAndWakesTarget(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "hi"}}}
	s, _, mem := startAttrEnv(t, fake)
	c := dialNative(t, s, "A")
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
