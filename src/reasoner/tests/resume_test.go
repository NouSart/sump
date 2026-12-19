package tests

// 第三步 M2 S2-2：resume 切换到无状态单步后的端到端行为（真 reasoner 实例 + 真 WS +
// 扩展出 step_open/step_commit/wake/report_result/work_get 的记忆服务桩）。
//   - 一帧 resume（来源=会话服务）→ step_open 认领 → 调一次模型 → step_commit → 派发/交付；
//   - M1 的 report 摘要不再注入黑板：reasoner 零代写补报 store、零 tool_result store；
//   - 来源不是会话服务 → permission_denied；帧头 work 与载荷不一致 → 明确报错。
// 旧 M1 黑板衔接（injected / new_task / wait 披露）的覆盖随旧实现保留在 server 包
// resume_test.go（resumeReportLegacy）；本文件只钉新无状态契约。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/server"
	"github.com/NouSart/sump/spv2"
)

// resumePayload 组装一条 session 风格的唤醒（trigger.item 是账本消息 id）。
func resumePayload(work, source, item, callID, phase, text string, final bool) protocol.ResumePayload {
	return protocol.ResumePayload{
		Work:    work,
		Trigger: protocol.Trigger{Kind: "report", Item: "msg-" + item},
		Report: &protocol.ResumeReport{
			SourceService: source, RemoteItemID: item, CallID: callID,
			Phase: phase, Text: text, Final: final,
		},
	}
}

// fireResume 以 from 的身份向 reasoner 发一帧 resume（帧头 work = 载荷 Work）。
func fireResume(t *testing.T, s *server.Server, from string, p protocol.ResumePayload) (asyncOutcome, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := dialAs(t, ctx, s.WsURL(), "reasoner", from)
	call, err := spv2.NewCall(p.Work, spv2.ServiceRef(from), spv2.ServiceRef("reasoner"), "resume", p)
	if err != nil {
		t.Fatal(err)
	}
	response, err := c.Call(ctx, call)
	if err != nil {
		return asyncOutcome{}, err
	}
	var out asyncOutcome
	if err := protocol.DecodeRaw(response.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

// waitResumeLedger 轮询等待后台单步在账本上落定（resume 回执只表示受理，结局以账本为准）。
func waitResumeLedger(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", what)
}

// assertNoReportStores 断言 reasoner 没有代写任何补报（新路径的账本职责在 session）。
func assertNoReportStores(t *testing.T, mem *stubMemory) {
	t.Helper()
	if got := reportStores(mem, ""); len(got) != 0 {
		t.Fatalf("新路径不得代写补报 store: %+v", got[0].Report)
	}
}

// TestResumeStatelessFinalDelivers：resume → step_open → 模型最终答复+判定 →
// step_commit(final) → 入口 deliver；全程零代写补报 store、零 tool_result store。
func TestResumeStatelessFinalDelivers(t *testing.T) {
	sc := startStubCenter(t)
	fake := &llm.Fake{Replies: []llm.Message{{
		Role: "assistant", Content: "最终答复",
		ToolCalls: []llm.ToolCall{taskStatusCall("judge", `{"status":"done"}`)},
	}}}
	s, boss, mem := startReportEnv(t, sc, fake, func(_ *stubBoss, m *stubMemory) {
		m.setTask(&protocol.Task{ID: "task-1", Name: "resume 任务", Status: "active"})
		m.seedWork("w-resume", "default")
	})
	out, err := fireResume(t, s, "session", resumePayload("w-resume", "stub-async", "x", "call-1", "done", "命令执行完成", true))
	if err != nil || out.Status != "accepted" {
		t.Fatalf("resume 应立即受理（accepted）: out=%+v err=%v", out, err)
	}
	waitDelivery(t, boss, "最终答复")
	waitResumeLedger(t, "后台单步 step_commit(final)", func() bool {
		commits := mem.StepCommits()
		return len(commits) == 1 && commits[0].Outcome.Final != nil
	})
	if opens := mem.StepOpens(); len(opens) != 1 || opens[0].Work != "w-resume" || opens[0].Trigger.Kind != "report" {
		t.Fatalf("应经 step_open 认领（trigger 原样）: %+v", opens)
	}
	if commits := mem.StepCommits(); len(commits) != 1 || commits[0].Outcome.Final == nil {
		t.Fatalf("应 step_commit(final): %+v", commits)
	}
	if n := fake.CallCount(); n != 1 {
		t.Fatalf("单步只调一次模型: %d", n)
	}
	assertNoReportStores(t, mem)
	for _, sp := range mem.Stores() {
		if sp.Kind == "tool_result" {
			t.Fatalf("新路径不得向 session 发 tool_result store: %+v", sp)
		}
	}
}

// TestResumeStatelessDrivesCalls：resume → 模型异步工具调用 → step_commit(calls) →
// 派发帧头带 call_id / report_to / 幂等键；reasoner 零代写补报。
func TestResumeStatelessDrivesCalls(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-resume")
	fake := &llm.Fake{Replies: []llm.Message{{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"echo hi"}`},
		}},
	}}}
	s, _, mem := startReportEnv(t, sc, fake, func(_ *stubBoss, m *stubMemory) {
		m.setTask(&protocol.Task{ID: "task-1", Name: "resume 任务", Status: "active"})
		m.seedWork("w-resume", "default")
	})
	out, err := fireResume(t, s, "session", resumePayload("w-resume", "stub-async", "x", "call-1", "done", "命令执行完成", true))
	if err != nil || out.Status != "accepted" {
		t.Fatalf("resume 应立即受理（accepted）: out=%+v err=%v", out, err)
	}
	select {
	case frame := <-async.calls:
		if frame.Work != "w-resume" || frame.CallID != "call-1" || frame.IdempotencyKey != "call-1" ||
			frame.ReportTo == nil || frame.ReportTo.ID != "session" {
			t.Fatalf("派发帧头不符: work=%q call_id=%q idem=%q report_to=%+v", frame.Work, frame.CallID, frame.IdempotencyKey, frame.ReportTo)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("异步工具未被派发")
	}
	waitResumeLedger(t, "后台单步 step_commit(calls)", func() bool {
		commits := mem.StepCommits()
		return len(commits) == 1 && commits[0].Outcome.Calls != nil
	})
	if commits := mem.StepCommits(); len(commits) != 1 || commits[0].Outcome.Calls == nil {
		t.Fatalf("应 step_commit(calls): %+v", commits)
	}
	assertNoReportStores(t, mem)
}

// TestResumeRejectsNonSessionSource：来源不是会话服务一律 permission_denied，零副作用。
func TestResumeRejectsNonSessionSource(t *testing.T) {
	sc := startStubCenter(t)
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "hi"}}}
	s, boss, mem := startReportEnv(t, sc, fake)
	for _, from := range []string{"stub-async", "intruder", "stub-boss"} {
		_, err := fireResume(t, s, from, resumePayload("w-resume", "stub-async", "item-x", "call-1", "done", "伪造结果", true))
		if !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("来源 %q 应回 permission_denied，得到 %v", from, err)
		}
	}
	if n := fake.CallCount(); n != 0 {
		t.Fatalf("被拒绝的 resume 不应触发 LLM 调用: %d", n)
	}
	if len(mem.StepOpens()) != 0 {
		t.Fatal("被拒绝的 resume 不应认领")
	}
	select {
	case d := <-boss.delivered:
		t.Fatalf("被拒绝的 resume 不应有交付: %+v", d)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestResumeWorkMismatch：帧头 work 与载荷不一致 → 明确报错，零副作用。
func TestResumeWorkMismatch(t *testing.T) {
	sc := startStubCenter(t)
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "hi"}}}
	s, _, mem := startReportEnv(t, sc, fake)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := dialAs(t, ctx, s.WsURL(), "reasoner", "session")
	call, err := spv2.NewCall("other-work", spv2.ServiceRef("session"), spv2.ServiceRef("reasoner"), "resume",
		protocol.ResumePayload{Work: "w-resume", Trigger: protocol.Trigger{Kind: "report", Item: "msg-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(ctx, call); err == nil {
		t.Fatal("帧头 work 与载荷不一致应报错")
	}
	if n := fake.CallCount(); n != 0 {
		t.Fatalf("形状错误不应触发模型: %d", n)
	}
	if len(mem.StepOpens()) != 0 {
		t.Fatal("形状错误不应认领")
	}
}
