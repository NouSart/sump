package server

// 上下文消息链的形状（M2 S2-3 改写为无状态单步的特征化测试）：
//
// 任务提示由 session 的 assemble 写进基座（system），reasoner **不再二次插入**。
// 旧黑板版（startTask + boardGet）已删除；这里对 stepRun 钉住同一组事实：
//   - 基座消息一条不丢、一条不被覆盖（内容逐字保留）；
//   - 角色顺序 = 基座原样（reasoner 只前置自己的单步系统提示；experience 缺席时
//     的降级提示按 injectSystemAfterFirst 的固定位置插入，不断言为基座内容）；
//   - 落账归属（work / boss / task）取自帧头 work 与基座，不来自内存任务。

import (
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
)

// runChainStep 用给定基座消息链跑一次单步（experience 缺席：降级提示位置固定，
// 便于把「基座原样」与「reasoner 插入」分开断言），返回模型看到的消息链。
func runChainStep(t *testing.T, base []protocol.LLMMessage, task *protocol.Task) []llm.Message {
	t.Helper()
	env := startStepEnv(t, stepEnvOpts{noExperience: true})
	open := stepReasonOpen()
	open.Context.Messages = base
	if task != nil {
		open.Context.Task = *task
	} else {
		open.Context.Task = protocol.Task{ConversationID: "c1"}
	}
	env.sess.mu.Lock()
	env.sess.openResp = open
	env.sess.mu.Unlock()
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: "答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
	}}
	if out, err := runStep(t, env.s); err != nil || out["status"] != "final" {
		t.Fatalf("单步应完成: out=%v err=%v", out, err)
	}
	req := env.fake.LastRequest()
	if req == nil {
		t.Fatal("模型应被调用")
	}
	return req.Messages
}

// rolesOf 把消息链压成角色序列，便于把「顺序」这件事一次说清。
func rolesOf(msgs []llm.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Role
	}
	return out
}

// assertKept 断言 got[i] 就是基座里的 want：角色与正文逐字相同，没被覆盖、没被改写。
func assertKept(t *testing.T, got []llm.Message, i int, want protocol.LLMMessage) {
	t.Helper()
	if i >= len(got) {
		t.Fatalf("第 %d 条被丢了：整条链 %+v（want %+v）", i, rolesOf(got), want)
	}
	if got[i].Role != want.Role || got[i].Content != want.Content {
		t.Fatalf("第 %d 条不是原样：得到 role=%q content=%q，应为 role=%q content=%q",
			i, got[i].Role, got[i].Content, want.Role, want.Content)
	}
}

// TestStepChainUserFirstKeepsFirstMessage：基座以 user 开头时，reasoner 不得插任务提示，
// 用户消息原样留着（任务提示由 session 基座提供）。reasoner 只前置单步系统提示；
// experience 缺席的降级提示插在最前（基座没有 system 时 injectSystemAfterFirst 的位置）。
func TestStepChainUserFirstKeepsFirstMessage(t *testing.T) {
	in := []protocol.LLMMessage{
		{Role: "user", Content: "第一条就是用户先开口"},
		{Role: "assistant", Content: "上一轮的助手发言"},
		{Role: "user", Content: "这一轮用户又说了"},
	}
	got := runChainStep(t, in, &protocol.Task{ID: "task-7", Name: "排查端口", ConversationID: "c1"})

	if strings.Join(rolesOf(got), ",") != "system,system,user,assistant,user" {
		t.Fatalf("reasoner 不应再插入任务提示，实际 %+v（消息 %+v）", rolesOf(got), got)
	}
	if got[0].Content != stepSystemPrompt {
		t.Fatalf("索引 0 应是 reasoner 的单步系统提示: %q", got[0].Content)
	}
	if got[1].Content != MemoryDegradedNotice {
		t.Fatalf("索引 1 应是 experience 缺席的降级提示: %q", got[1].Content)
	}
	for i := range in {
		assertKept(t, got, i+2, in[i])
	}
	for _, m := range got {
		if strings.Contains(m.Content, "当前任务：") {
			t.Fatalf("任务提示应由 session 基座提供，reasoner 不得自己插: %q", m.Content)
		}
	}
}

// TestStepChainSystemFirstKeepsSystemPromptAtZero：基座第一条 system（任务提示）原样
// 保留在 reasoner 系统提示之后，reasoner 不再插第二条任务提示。
func TestStepChainSystemFirstKeepsSystemPromptAtZero(t *testing.T) {
	in := []protocol.LLMMessage{
		{Role: "system", Content: "当前任务：《查时间》（id=task-8）。"},
		{Role: "user", Content: "现在几点了"},
	}
	got := runChainStep(t, in, &protocol.Task{ID: "task-8", Name: "查时间", ConversationID: "c1"})

	if strings.Join(rolesOf(got), ",") != "system,system,system,user" {
		t.Fatalf("reasoner 不应再插入任务提示，实际 %+v", rolesOf(got))
	}
	assertKept(t, got, 1, in[0])
	if got[2].Content != MemoryDegradedNotice {
		t.Fatalf("降级提示应紧跟基座第一条 system: %q", got[2].Content)
	}
	assertKept(t, got, 3, in[1])
	n := 0
	for _, m := range got {
		if strings.Contains(m.Content, "当前任务：") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("任务提示只该有基座那一条，实际 %d 条", n)
	}
}

// TestStepChainWithoutTaskInsertsNothing 钉住门禁：没有任务 id 就不插任务提示，
// 基座消息原样进模型上下文。
func TestStepChainWithoutTaskInsertsNothing(t *testing.T) {
	in := []protocol.LLMMessage{
		{Role: "user", Content: "用户先开口"},
		{Role: "assistant", Content: "助手回了一句"},
	}
	got := runChainStep(t, in, nil)

	if strings.Join(rolesOf(got), ",") != "system,system,user,assistant" {
		t.Fatalf("没有任务时不该插入任务提示，实际 %+v", rolesOf(got))
	}
	assertKept(t, got, 2, in[0])
	assertKept(t, got, 3, in[1])
}

// TestStepRecordAdoptsFrameWorkAndBaseOwnership 说明单步落账的归属从哪来：
// work 取帧头（runStep 的 w-step），boss 取基座 work.entry，task 取基座任务——
// 不来自任何内存任务状态。
func TestStepRecordAdoptsFrameWorkAndBaseOwnership(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{noExperience: true})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Reasoning: "想一下", Content: "答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
	}}
	if out, err := runStep(t, env.s); err != nil || out["status"] != "final" {
		t.Fatalf("单步应完成: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	found := false
	for _, sp := range snap.stores {
		if sp.Kind != "reasoning" || sp.Content != "想一下" {
			continue
		}
		found = true
		if sp.Work != "w-step" {
			t.Fatalf("落账 work 应等于帧头 work，实际 %q", sp.Work)
		}
		if sp.Boss != "portal" {
			t.Fatalf("落账 boss 应取基座 work.entry，实际 %q", sp.Boss)
		}
		if sp.TaskID != "task-1" {
			t.Fatalf("落账 task 应取基座任务 id，实际 %q", sp.TaskID)
		}
		if sp.ConversationID != "c1" {
			t.Fatalf("落账会话应取基座会话号，实际 %q", sp.ConversationID)
		}
	}
	if !found {
		t.Fatal("思考轨迹应落账")
	}
}
