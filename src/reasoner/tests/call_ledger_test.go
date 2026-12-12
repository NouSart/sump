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

// ledgerScript 是这两个用例共用的剧本：派发一次异步工具 → wait → 说“已受理”。
func ledgerScript() *llm.Fake {
	return &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"echo ledger"}`},
		}}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_wait", Type: "function",
			Function: llm.FunctionCall{Name: "wait", Arguments: "{}"},
		}}},
		{Role: "assistant", Content: "已受理，结果稍后送达"},
		{Role: "assistant", Content: "补充：完成"},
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

	opens := waitCallOpens(t, mem, 1)
	op := opens[0]
	if op.Work != trace || op.Service != "stub-async" || op.Action != "run" {
		t.Fatalf("call_open 的归属/动作不符: %+v（trace=%s）", op, trace)
	}
	if op.Mode != "once" || !op.Pausable || op.ExecDeadlineMS <= 0 {
		t.Fatalf("call_open 的 mode/pausable/exec_deadline 不符: %+v", op)
	}

	// 派发帧头三字段：call_id 来自 call_open，report_to 指向会话服务，幂等键 = call_id。
	if frame.CallID != "call-1" || frame.IdempotencyKey != "call-1" {
		t.Fatalf("派发帧头 call_id/idempotency_key 不符: call_id=%q idempotency_key=%q",
			frame.CallID, frame.IdempotencyKey)
	}
	if frame.ReportTo == nil || frame.ReportTo.Kind != "service" || frame.ReportTo.ID != "session" {
		t.Fatalf("派发帧头 report_to 应指向会话服务: %+v", frame.ReportTo)
	}

	// 等第一交付（wait 已过、受理登记必已完成），补报时序确定。
	waitDelivery(t, boss, "已受理，结果稍后送达")

	// 非终态补报与其重试：仍被受理交付（新路径下不产生任何代写）。
	first := reportUntilAccepted(t, s, trace, "cmd-ledger", "approved", "审批通过，已开始执行", false)
	if first.Status != "accepted" {
		t.Fatalf("approved 补报未被受理: %+v", first)
	}
	again := fireReport(t, s, trace, "cmd-ledger", "approved", "审批通过，已开始执行", false)
	if again.Status != "accepted" {
		t.Fatalf("重试的 approved 补报应仍被受理: %+v", again)
	}

	// 终态：仍被受理交付。
	done := reportUntilAccepted(t, s, trace, "cmd-ledger", "done", "命令执行完成", true)
	if done.Status != "accepted" {
		t.Fatalf("done 补报未被受理: %+v", done)
	}

	// 终态重发：reasoner 回 duplicate（内存记账不重复）。
	dup := fireReport(t, s, trace, "cmd-ledger", "done", "命令执行完成", true)
	if dup.Status != "duplicate" {
		t.Fatalf("终态补报重发应回 duplicate: %+v", dup)
	}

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

// TestCallOpenFailureKeepsDispatchAndSkipsLedger：call_open 失败只降级账本，
// 派发与补报交付照常；不得用假 call_id 写 report。
func TestCallOpenFailureKeepsDispatchAndSkipsLedger(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-no-ledger")
	s, _, mem := startReportEnv(t, sc, ledgerScript(), func(_ *stubBoss, m *stubMemory) {
		m.setCallOpenError("账本不可用")
	})
	sendUser(t, s, "跑个失败降级用例")

	select {
	case <-async.got:
	case <-time.After(15 * time.Second):
		t.Fatal("call_open 失败不应阻塞工具派发")
	}
	frame := <-async.calls
	trace := frame.Work
	waitCallOpens(t, mem, 1) // 确实尝试过 call_open

	// 回退路径的派发帧头：不带 call_id / report_to / idempotency_key，
	// 工具的补报按 SPv2 约定回退发给原调用方（reasoner 的入站处理器）。
	if frame.CallID != "" || frame.ReportTo != nil || frame.IdempotencyKey != "" {
		t.Fatalf("call_open 失败时派发不得带账本帧头: call_id=%q report_to=%+v idempotency_key=%q",
			frame.CallID, frame.ReportTo, frame.IdempotencyKey)
	}

	// 补报仍交付给模型（受理成功），但账本里一条 report 都不能有。
	out := reportUntilAccepted(t, s, trace, "cmd-no-ledger", "done", "命令执行完成", true)
	if out.Status != "accepted" {
		t.Fatalf("没有 call_id 时补报仍应交付: %+v", out)
	}
	if got := reportStores(mem, ""); len(got) != 0 {
		t.Fatalf("没有 call_id 时不得写补报（假 id）：%+v", got[0].Report)
	}
	if got := mem.Stores(); len(got) == 0 {
		t.Fatal("补报正文仍应落进会话记录（只是不驱动账本）")
	}
}
