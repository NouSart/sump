package tests

// R-030 / 第三步 M1：reasoner 派发接 session 调用账本的端到端行为（真 reasoner 进程内实例 + 真 WS 对端）。
//   - 派发前 call_open：载荷带 work / service / action / mode / pausable / exec_deadline；
//   - 新路径（有 call_id）：派发帧头带 call_id / report_to（会话服务名）/ idempotency_key，
//     受理与补报由工具直报 session 入账，reasoner 不再代写（零 report store、零 tool_result store）；
//   - 回退路径（call_open 失败）：派发不带账本帧头，补报回到入站处理器照常交付，
//     不用假 call_id 写账本，终态正文仍落会话记录。
//
// M1 等价修改（2026-12-11）：原 TestDispatchOpensCallAndRelaysReports 断言 reasoner 把
// 受理 / 补报代写成 report store——该职责已按出口标准移交 session（直报入账 + resume 通知，
// 见 src/session/report_result_test.go）。此处改为断言新契约：派发帧头三字段 + 补报交付
// 语义不变 + reasoner 零代写。resume 驱动的新路径用例见 resume_test.go。

import (
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
)

// reportStores 返回已收到的、带 report 的 store 请求快照（可选按 phase 过滤）。
func reportStores(mem *stubMemory, phase string) []protocol.StorePayload {
	var out []protocol.StorePayload
	for _, sp := range mem.Stores() {
		if sp.Report == nil {
			continue
		}
		if phase != "" && sp.Report.Phase != phase {
			continue
		}
		out = append(out, sp)
	}
	return out
}

// waitReportStores 等到至少 n 条匹配的补报 store；超时即失败。
func waitReportStores(t *testing.T, mem *stubMemory, phase string, n int) []protocol.StorePayload {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := reportStores(mem, phase); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待 %d 条 phase=%q 的补报 store 超时；已有 %d 条 report store",
		n, phase, len(reportStores(mem, "")))
	return nil
}

// waitCallOpens 等到至少 n 次 call_open；超时即失败。
func waitCallOpens(t *testing.T, mem *stubMemory, n int) []protocol.CallOpenPayload {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := mem.CallOpens(); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待 %d 次 call_open 超时（实际 %d）", n, len(mem.CallOpens()))
	return nil
}

// ledgerScript 是这两个用例共用的剧本（M2 S2-2 无状态单步）：派发一次异步工具；
// 工具直报 session 入账唤醒后，判定+最终答复合一交付（无 wait）。
func ledgerScript() *llm.Fake {
	return &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"echo ledger"}`},
		}}},
		{Role: "assistant", Content: "补充：完成", ToolCalls: []llm.ToolCall{taskStatusCall("call_judge", `{"status":"done"}`)}},
	}}
}

// TestDispatchOpensCallWithLedgerHeader：新路径的派发契约——call_open 成功后，
// 派发帧头带 call_id / report_to（会话服务名）/ idempotency_key = call_id；
// 补报交付语义不变（受理 / 重试 / 终态 / 终态重发），但 reasoner 不再代写账本：
// 一条 report store、一条 tool_result store 都不发（入账职责在 session）。
func TestDispatchOpensCallWithLedgerHeader(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-ledger")
	s, boss, mem := startReportEnv(t, sc, ledgerScript())
	sendUser(t, s, "跑个账本用例")

	select {
	case <-async.got:
	case <-time.After(15 * time.Second):
		t.Fatal("异步工具未被派发")
	}
	frame := <-async.calls
	trace := frame.Work

	// M2 S2-2：开账经 step_commit(calls)（session 侧），不再由 reasoner 调 call_open。
	commits := mem.StepCommits()
	if len(commits) == 0 || commits[0].Outcome.Calls == nil {
		t.Fatalf("应经 step_commit(calls) 开账: %+v", commits)
	}
	tc := commits[0].Outcome.Calls.ToolCalls[0]
	if tc.Name != "stub-async__run" || tc.Sync {
		t.Fatalf("异步工具调用项应 sync=false: %+v", tc)
	}

	// 派发帧头三字段：call_id 来自 step_commit 开账，report_to 指向会话服务，幂等键 = call_id。
	if frame.CallID != "call-1" || frame.IdempotencyKey != "call-1" {
		t.Fatalf("派发帧头 call_id/idempotency_key 不符: call_id=%q idempotency_key=%q",
			frame.CallID, frame.IdempotencyKey)
	}
	if frame.ReportTo == nil || frame.ReportTo.Kind != "service" || frame.ReportTo.ID != "session" {
		t.Fatalf("派发帧头 report_to 应指向会话服务: %+v", frame.ReportTo)
	}

	// 工具直报 session 终态 → 唤醒下一步 → 交付。
	fireSessionReport(t, mem, trace, "call-1", "cmd-ledger", "done", "命令执行完成", true)
	waitDelivery(t, boss, "补充：完成")

	// 新路径零代写：没有 report store，也没有 tool_result store——
	// 工具输出消息由 session 在直报入账时写，reasoner 只保留 tool_call / assistant 等轨迹。
	if got := reportStores(mem, ""); len(got) != 0 {
		t.Fatalf("新路径不得代写补报: %+v", got[0].Report)
	}
	for _, sp := range mem.Stores() {
		if sp.Kind == "tool_result" {
			t.Fatalf("新路径不得向 session 发 tool_result store: %+v", sp)
		}
	}
}

// TestDispatchSyncToolExecutesInStep：同步工具（名册未声明 long_running）在本步内执行，
// 由 reasoner 用同一个 report_result 入账（帧头带 call_id），不重发派发帧。
func TestDispatchSyncToolExecutesInStep(t *testing.T) {
	sc := startStubCenter(t)
	slow := startStubSlow(t, sc) // slow__work：同步工具
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"},
		}}},
		{Role: "assistant", Content: "同步完成", ToolCalls: []llm.ToolCall{taskStatusCall("call_judge", `{"status":"done"}`)}},
	}}
	s, boss, mem := startReportEnv(t, sc, fake)
	sendUser(t, s, "跑个同步工具")

	waitDelivery(t, boss, "同步完成")
	if calls, _ := slow.Stats(); calls != 1 {
		t.Fatalf("同步工具应在本步内执行一次: %d", calls)
	}
	// 同步调用项 sync=true；reasoner 用 report_result 入账（syncReports 非空）。
	commits := mem.StepCommits()
	if len(commits) == 0 || commits[0].Outcome.Calls == nil || !commits[0].Outcome.Calls.ToolCalls[0].Sync {
		t.Fatalf("同步工具调用项应 sync=true: %+v", commits)
	}
	if len(mem.SyncReports()) == 0 {
		t.Fatal("同步工具结果应经 report_result 入账")
	}
	// 同步执行扣一次工具租约。
	if charges := mem.LeaseCharges(); len(charges) != 1 || charges[0].ToolCalls != 1 {
		t.Fatalf("同步执行应扣一次工具租约: %+v", charges)
	}
}
