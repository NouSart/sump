package tests

// 任务门禁：agent 在任务里工作，出结果必须先判定任务是否完成。
// 1) 有任务但没判定 → 拒绝交付，并把"先判定"的提醒注入下一轮；
// 2) 调 task_status(done) 后再交付 → 通过，且把任务完结推给 session；
// 3) 系统提示里带着任务名（agent 知道自己在为哪个任务工作）。

import (
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/server"
)

func taskStatusCall(id, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: "task_status", Arguments: args}}
}

func TestTaskGate(t *testing.T) {
	sc := startStubCenter(t)
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)
	mem.setTask(&protocol.Task{ID: "task-1", Name: "看看现在几点", Status: "active"})

	fake := &llm.Fake{Replies: []llm.Message{
		// 无状态单步：判定（done，顺手把标题写准）+ 最终答复合一即交付。
		// 缺判定的停车语义由 server 包 TestStepRunParkedWithoutJudgement 覆盖。
		{Role: "assistant", Content: "现在是十点整。", ToolCalls: []llm.ToolCall{taskStatusCall("call_task", `{"status":"done","title":"查一下现在几点","note":"已经答了"}`)}},
	}}

	logger := log.New(os.Stdout, "[task-test] ", log.LstdFlags)
	s := server.New(strictConfig(t, server.Config{
		Name:              "reasoner",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Session:           "session",
		LLM:               fake,
	}), logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	mem.setReasonerURL(s.WsURL())

	sendFrom(t, s, "stub-boss", map[string]any{"text": "现在几点了"})

	// 最终交付必须是"补判定之后"那一轮的内容。
	select {
	case d := <-boss.delivered:
		if d.Text != "现在是十点整。" {
			t.Fatalf("交付内容不符（说明门禁没拦住第一轮）: %q", d.Text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}

	if fake.CallCount() != 1 {
		t.Fatalf("Fake LLM 调用次数 = %d, want 1（判定+答复合一）", fake.CallCount())
	}

	// 请求里应带着任务名；工具列表含内置 task_status。
	first := fake.RequestsSnapshot()[0]
	var hasTaskPrompt, hasTool bool
	for _, m := range first.Messages {
		if strings.Contains(m.Content, "当前任务：《看看现在几点》") {
			hasTaskPrompt = true
		}
	}
	for _, tool := range first.Tools {
		if tool.Function.Name == "task_status" {
			hasTool = true
		}
	}
	if !hasTaskPrompt {
		t.Fatalf("系统提示应带任务名: %+v", first.Messages)
	}
	if !hasTool {
		t.Fatalf("工具列表应包含内置 task_status: %+v", first.Tools)
	}

	// 判定 done → 任务完结推给 session，且带回模型给的新标题。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(mem.Finished()) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	fin := mem.Finished()
	if len(fin) != 1 || fin[0].TaskID != "task-1" || fin[0].Name != "查一下现在几点" {
		t.Fatalf("task_finish 不符: %+v", fin)
	}
}

// TestTaskContinue 验证 continue 判定：任务保持进行中（只改名、不完结）。
func TestTaskContinue(t *testing.T) {
	sc := startStubCenter(t)
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)
	mem.setTask(&protocol.Task{ID: "task-2", Name: "旧标题", Status: "active"})

	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", Content: "先做了第一步。", ToolCalls: []llm.ToolCall{taskStatusCall("call_t", `{"status":"continue","title":"分两步做的事"}`)}},
	}}

	logger := log.New(os.Stdout, "[task-test] ", log.LstdFlags)
	s := server.New(strictConfig(t, server.Config{
		Name: "reasoner", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond, Session: "session", LLM: fake,
	}), logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	mem.setReasonerURL(s.WsURL())

	sendFrom(t, s, "stub-boss", map[string]any{"text": "开始做"})

	select {
	case d := <-boss.delivered:
		if d.Text != "先做了第一步。" {
			t.Fatalf("交付内容不符: %q", d.Text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(mem.Renamed()) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	ren := mem.Renamed()
	if len(ren) != 1 || ren[0].TaskID != "task-2" || ren[0].Name != "分两步做的事" {
		t.Fatalf("task_rename 不符: %+v", ren)
	}
	if len(mem.Finished()) != 0 {
		t.Fatalf("continue 不该完结任务: %+v", mem.Finished())
	}
}
