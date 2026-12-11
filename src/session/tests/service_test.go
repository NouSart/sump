package tests

// 从原 _migrated_tests_work/memory_migrated/service_test.go 恢复的会话服务测试：
// context_base 的历史投影、消息排序、系统提示与空记忆块。
// 不 import experience / facade / memory，只通过 WS 调用 session。

import (
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
)

// TestContextProjectsStoredHistory 验证基座组装：库里的历史按 seq 投影到消息链，
// 当前用户消息就是触发条目；未接 experience 时不应出现【记忆】块。
// 原名：TestContextProjectsStoredHistory（原文件第 370 行）。
func TestContextProjectsStoredHistory(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())

	opened := caller.openWork(t, srv.WsURL(), "w-t1", "t1", "历史任务")
	caller.storeV2(t, srv.WsURL(), "w-t1", "t1", opened.TaskID, "user", "上一轮的问题", "reasoner:p1")
	caller.storeV2(t, srv.WsURL(), "w-t1", "t1", opened.TaskID, "assistant", "上一轮的答复", "reasoner:p2")
	current := caller.storeV2(t, srv.WsURL(), "w-t1", "t1", opened.TaskID, "user", "新一轮问题", "reasoner:p3")

	got := caller.contextFor(t, srv.WsURL(), "w-t1", protocol.Trigger{Kind: "user", Item: current.ItemID})
	if got.Task.ID != opened.TaskID {
		t.Fatalf("context 应返回 work_open 建的任务: %+v", got.Task)
	}
	var order []string
	for _, m := range got.Messages {
		if m.Role == "user" || m.Role == "assistant" {
			order = append(order, m.Content)
		}
	}
	want := []string{"上一轮的问题", "上一轮的答复", "新一轮问题"}
	if strings.Join(order, "|") != strings.Join(want, "|") {
		t.Fatalf("历史投影顺序不对: %v，期望 %v（messages=%+v）", order, want, got.Messages)
	}
	if len(got.Messages) == 0 || got.Messages[0].Role != "system" {
		t.Fatalf("第一条应是 memory 的任务提示 system: %+v", got.Messages)
	}
	// 未接 experience 时不应出现【记忆】块。
	if block := memoryBlockText(got.Messages); block != "" {
		t.Fatalf("没有经验时不应注入【记忆】块: %q", block)
	}
}

// memoryBlockText 返回消息链里记忆块的文本（无则空串）。
func memoryBlockText(messages []protocol.LLMMessage) string {
	for _, m := range messages {
		if m.Role == "system" && strings.HasPrefix(m.Content, "【记忆】") {
			return m.Content
		}
	}
	return ""
}
