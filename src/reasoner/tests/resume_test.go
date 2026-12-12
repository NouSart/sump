package tests

// 第三步 M1：session → reasoner 的 resume（账本唤醒）端到端行为（真 reasoner 实例 + 真 WS）。
//   - 新路径：假会话发来终态 resume → 结果注入 / 开补报轮并最终交付；期间 reasoner
//     不向会话服务发任何补报相关的 store（账本由 session 直接写）；
//   - 非终态进展 resume → 注入在跑任务并唤醒，收尾轮能看到补报；
//   - accepted 的 resume 无事可做（受理已经同步回执登记）；
//   - 来源不是会话服务 → permission_denied；对不上任务 → ignored + 低基数指标，零副作用。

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
	c := dialReasoner(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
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

// assertNoReportStores 断言 reasoner 没有代写任何补报（新路径的账本职责在 session）。
func assertNoReportStores(t *testing.T, mem *stubMemory) {
	t.Helper()
	if got := reportStores(mem, ""); len(got) != 0 {
		t.Fatalf("新路径不得代写补报 store: %+v", got[0].Report)
	}
}

// TestResumeFinalReportDeliversWithoutStore：终态 resume → 开补报轮并最终交付；
// 全程 reasoner 零补报 store、零 tool_result store。
func TestResumeFinalReportDeliversWithoutStore(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-resume")
	fake := ledgerScript()
	s, boss, mem := startReportEnv(t, sc, fake)
	sendUser(t, s, "跑个 resume 用例")

	select {
	case <-async.got:
	case <-time.After(15 * time.Second):
		t.Fatal("异步工具未被派发")
	}
	frame := <-async.calls
	trace := frame.Work
	waitCallOpens(t, mem, 1)
	if frame.CallID != "call-1" || frame.IdempotencyKey != "call-1" ||
		frame.ReportTo == nil || frame.ReportTo.ID != "session" {
		t.Fatalf("派发帧头不符: call_id=%q report_to=%+v idem=%q", frame.CallID, frame.ReportTo, frame.IdempotencyKey)
	}

	// 第一交付后受理登记必已完成（wait 已过），resume 时序确定。
	waitDelivery(t, boss, "已受理，结果稍后送达")

	out, err := fireResume(t, s, "session", resumePayload(trace, "stub-async", "cmd-resume", "call-1", "done", "命令执行完成", true))
	if err != nil {
		t.Fatalf("终态 resume 未被受理: %v", err)
	}
	if out.Status != "accepted" || out.Delivery != "new_task" {
		t.Fatalf("任务已收尾时终态 resume 应开补报轮: %+v", out)
	}
	waitDelivery(t, boss, "补充：完成")
	last := *fake.LastRequest()
	if !requestHas(last, "[后续补报]", "stub-async__run", "命令执行完成") {
		t.Fatalf("补报轮应看到 resume 送来的结果: %+v", last.Messages)
	}
	assertNoReportStores(t, mem)
	for _, sp := range mem.Stores() {
		if sp.Kind == "tool_result" {
			t.Fatalf("新路径不得向 session 发 tool_result store: %+v", sp)
		}
	}
}

// TestResumeProgressInjectsIntoLiveTask：非终态进展 resume → 注入在跑任务并唤醒；
// 收尾轮同时看到补报、慢工具结果与原用户消息；不代写补报。
func TestResumeProgressInjectsIntoLiveTask(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-resume-live")
	slow := startStubSlowSleep(t, sc, 400*time.Millisecond)
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"echo hi"}`},
		}}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_2", Type: "function",
			Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"},
		}}},
		{Role: "assistant", Content: "（提前收尾：应被拒绝）"},
		{Role: "assistant", Content: "最终交付：hello"},
	}}
	s, boss, mem := startReportEnv(t, sc, fake)
	sendUser(t, s, "跑个命令")
	<-async.got

	// 慢工具真的开始跑 ⇒ 异步受理登记必已完成、任务一定还在。
	deadline := time.Now().Add(15 * time.Second)
	for {
		if calls, _ := slow.Stats(); calls > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("慢工具迟迟未被派发")
		}
		time.Sleep(10 * time.Millisecond)
	}

	trace := (<-async.calls).Work
	out, err := fireResume(t, s, "session", resumePayload(trace, "stub-async", "cmd-resume-live", "call-1", "approved", "审批通过，已开始执行", false))
	if err != nil {
		t.Fatalf("进展 resume 未被受理: %v", err)
	}
	if out.Delivery != "injected" {
		t.Fatalf("任务在跑时进展 resume 应注入同一条链: %+v", out)
	}

	waitDelivery(t, boss, "最终交付：hello")
	last := *fake.LastRequest()
	if !requestHas(last, "[后续补报]", "审批通过，已开始执行", "[工具结果] slow__work", "跑个命令") {
		t.Fatalf("收尾轮应同时看到补报、慢工具结果与原用户消息: %+v", last.Messages)
	}
	assertNoReportStores(t, mem)
}

// TestResumeAcceptedIsNoop：accepted 的 resume 不产生任何动作（不注入、不开轮、不落库）。
func TestResumeAcceptedIsNoop(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-resume-ack")
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"echo hi"}`},
		}}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_wait", Type: "function",
			Function: llm.FunctionCall{Name: "wait", Arguments: "{}"},
		}}},
		{Role: "assistant", Content: "已受理，结果稍后送达"},
	}}
	s, boss, mem := startReportEnv(t, sc, fake)
	sendUser(t, s, "跑个命令")
	<-async.got
	trace := (<-async.calls).Work
	waitDelivery(t, boss, "已受理，结果稍后送达")
	// 等这一轮完全收尾（assistant 落库、work 状态推进都在交付之后）再取快照，
	// 避免把上一轮的收尾落库误算成 accepted 通知的副作用。
	// 收尾时异步调用仍在途（只受理、未终态），work 记 waiting 而非 done——
	// 这正是 M1 出口回归的修复点：提前标 done 会让 session 关掉 resume 通知闸门。
	deadline := time.Now().Add(5 * time.Second)
	for !workStatusSeen(mem, "waiting") {
		if time.Now().After(deadline) {
			t.Fatal("等待任务收尾（work waiting）超时")
		}
		time.Sleep(10 * time.Millisecond)
	}

	callsBefore, storesBefore := fake.CallCount(), len(mem.Stores())
	out, err := fireResume(t, s, "session", resumePayload(trace, "stub-async", "cmd-resume-ack", "call-1", "accepted", "accepted", false))
	if err != nil {
		t.Fatalf("accepted resume 应被受理: %v", err)
	}
	if out.Status != "accepted" || out.Delivery != "" {
		t.Fatalf("accepted 通知应无事可做（无交付动作）: %+v", out)
	}
	if got := fake.CallCount(); got != callsBefore {
		t.Fatalf("accepted 通知不应触发 LLM 轮次: %d → %d", callsBefore, got)
	}
	if got := len(mem.Stores()); got != storesBefore {
		t.Fatalf("accepted 通知不应落库: %d → %d", storesBefore, got)
	}
	select {
	case d := <-boss.delivered:
		t.Fatalf("accepted 通知不应有交付: %+v", d)
	case <-time.After(300 * time.Millisecond):
	}
	assertNoReportStores(t, mem)
}

// TestResumeRejectsNonSessionSource：来源不是会话服务一律 permission_denied，零副作用。
func TestResumeRejectsNonSessionSource(t *testing.T) {
	sc := startStubCenter(t)
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "hi"}}}
	s, boss, _ := startReportEnv(t, sc, fake)
	for _, from := range []string{"stub-async", "frontend", "intruder"} {
		_, err := fireResume(t, s, from, resumePayload("w-resume", "stub-async", "item-x", "call-1", "done", "伪造结果", true))
		if !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("来源 %q 应回 permission_denied，得到 %v", from, err)
		}
	}
	if n := fake.CallCount(); n != 0 {
		t.Fatalf("被拒绝的 resume 不应触发 LLM 调用: %d", n)
	}
	select {
	case d := <-boss.delivered:
		t.Fatalf("被拒绝的 resume 不应有交付: %+v", d)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestResumeUnmatchedIgnored：对不上任务（如 reasoner 刚重启）→ ignored + 低基数指标，零副作用。
func TestResumeUnmatchedIgnored(t *testing.T) {
	sc := startStubCenter(t)
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "hi"}}}
	s, boss, mem := startReportEnv(t, sc, fake)

	before := resumeUnmatchedCount(s)
	out, err := fireResume(t, s, "session", resumePayload("w-unknown", "stub-async", "no-such-item", "call-1", "done", "迟到的结果", true))
	if err != nil {
		t.Fatalf("对不上任务的 resume 不应报错: %v", err)
	}
	if out.Status != "ignored" {
		t.Fatalf("对不上任务应回 ignored: %+v", out)
	}
	if got := resumeUnmatchedCount(s); got != before+1 {
		t.Fatalf("未命中指标应 +1：%v → %v", before, got)
	}
	if n := fake.CallCount(); n != 0 {
		t.Fatalf("ignored 的 resume 不应触发 LLM 调用: %d", n)
	}
	if got := len(mem.Stores()); got != 0 {
		t.Fatalf("ignored 的 resume 不应落库: %+v", mem.Stores())
	}
	select {
	case d := <-boss.delivered:
		t.Fatalf("ignored 的 resume 不应有交付: %+v", d)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestResumeApprovalFeedbackKeepsWorkOpen 钉住 M1 出口回归（需要审批的异步调用）：
// 受理后任务不得把 work 标终态——否则 session 的终态闸门会吞掉后续 approved/done 的
// resume 通知，模型永远等不到执行结果（TestLLMReviewChain / TestRealReasoner… 由绿变红的根因）。
// 必须等终态补报经 resume 注入后才收尾交付；模型上下文里 approved 与 done 两条反馈都要到达。
func TestResumeApprovalFeedbackKeepsWorkOpen(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-approval-regression")
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"Get-Process"}`},
		}}},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_wait", Type: "function", Function: llm.FunctionCall{Name: "wait", Arguments: "{}"},
		}}},
		{Role: "assistant", Content: "已受理，结果稍后送达"},
		{Role: "assistant", Content: "审批已通过，等待执行结果"},
		{Role: "assistant", Content: "执行完成，补充答复"},
	}}
	s, boss, mem := startReportEnv(t, sc, fake)
	sendUser(t, s, "跑个需要审批的命令")

	<-async.got
	trace := (<-async.calls).Work
	waitCallOpens(t, mem, 1)

	// 受理后的阶段性答复交付（wait 已过 ⇒ 受理登记必已完成，异步调用仍在途）。
	waitDelivery(t, boss, "已受理，结果稍后送达")

	// 回归核心：异步调用尚未终态，work 不得标 done（只能 waiting），否则 session 不再通知。
	// work_update 是异步 Fire，等它到达再断言（与 TestResumeAcceptedIsNoop 同一锚点口径）。
	deadline := time.Now().Add(5 * time.Second)
	for !workStatusSeen(mem, "waiting") {
		if time.Now().After(deadline) {
			t.Fatalf("受理后异步在途，work 应记 waiting: %v", mem.WorkStatuses())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if workStatusSeen(mem, "done") {
		t.Fatalf("受理后异步仍在途，work 不得标终态 done: %v", mem.WorkStatuses())
	}

	// approved（非终态）经 resume 注入：模型必须看到审批通过反馈。
	out, err := fireResume(t, s, "session", resumePayload(trace, "stub-async", "cmd-approval-regression", "call-1", "approved", "审批通过 USER_APPROVED，已开始执行", false))
	if err != nil {
		t.Fatalf("approved resume 未被受理: %v", err)
	}
	if out.Status != "accepted" || out.Delivery != "new_task" {
		t.Fatalf("任务已收尾时 approved resume 应开补报轮: %+v", out)
	}
	waitDelivery(t, boss, "审批已通过，等待执行结果")
	if last := fake.LastRequest(); last == nil || !requestHas(*last, "USER_APPROVED") {
		t.Fatalf("模型上下文应含审批通过反馈: %+v", last)
	}
	if workStatusSeen(mem, "done") {
		t.Fatalf("approved 非终态，work 仍不得标 done: %v", mem.WorkStatuses())
	}

	// done（终态）经 resume 注入：模型看到执行结果，任务这才收尾，work 推进到 done。
	out, err = fireResume(t, s, "session", resumePayload(trace, "stub-async", "cmd-approval-regression", "call-1", "done", "命令执行完成 llm-regression-ok", true))
	if err != nil {
		t.Fatalf("done resume 未被受理: %v", err)
	}
	if out.Status != "accepted" || out.Delivery != "new_task" {
		t.Fatalf("终态 resume 应开补报轮交付结果: %+v", out)
	}
	waitDelivery(t, boss, "执行完成，补充答复")
	if last := fake.LastRequest(); last == nil || !requestHas(*last, "phase=done", "llm-regression-ok") {
		t.Fatalf("模型上下文应含执行结果反馈: %+v", last)
	}
	deadline = time.Now().Add(5 * time.Second)
	for !workStatusSeen(mem, "done") {
		if time.Now().After(deadline) {
			t.Fatalf("终态补报交付后 work 应推进到 done: %v", mem.WorkStatuses())
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertNoReportStores(t, mem)
}

// workStatusSeen 判断记忆替身是否收到过某个 work 状态（收尾时序的确定性锚点）。
func workStatusSeen(mem *stubMemory, status string) bool {
	for _, st := range mem.WorkStatuses() {
		if st == status {
			return true
		}
	}
	return false
}

// resumeUnmatchedCount 读 resume 未命中指标（无标签，低基数）。
func resumeUnmatchedCount(s *server.Server) float64 {
	reg := s.Metrics()
	if reg == nil {
		return 0
	}
	var v float64
	for _, m := range reg.Snapshot() {
		if m.Name == "sump_resume_unmatched_total" {
			v += m.Value
		}
	}
	return v
}
