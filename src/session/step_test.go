package session

// step_open / step_commit 的包内测试（第三步 M2 S1a）。
// 直接构造 Server + 真 SQLite（与 context_base_test.go 同一套助手）：
// 业务语义全在共享实现里，原生 handler 只做解码 / 回包。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// callStepOpenAs 以指定调用方调 step_open 共享实现。
func callStepOpenAs(t *testing.T, s *Server, req protocol.StepOpenRequest, c caller) (protocol.StepOpenResponse, error) {
	t.Helper()
	body, err := protocol.EncodePayload(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.stepOpen(context.Background(), body, c)
	if err != nil {
		return protocol.StepOpenResponse{}, err
	}
	resp, ok := out.(protocol.StepOpenResponse)
	if !ok {
		t.Fatalf("step_open 应返回 protocol.StepOpenResponse，实际 %T", out)
	}
	return resp, nil
}

// callStepOpen 以「本 work 的 agent」调 step_open（生产链路口径）。
func callStepOpen(t *testing.T, s *Server, req protocol.StepOpenRequest) (protocol.StepOpenResponse, error) {
	t.Helper()
	c := testCaller(req.Work, spv2.AgentRef("reasoner"))
	c.idempotencyKey = "dispatch:" + spv2.NewID()
	return callStepOpenAs(t, s, req, c)
}

// callStepCommitAs 以指定调用方调 step_commit 共享实现。
func callStepCommitAs(t *testing.T, s *Server, req protocol.StepCommitRequest, c caller) (protocol.StepCommitResponse, error) {
	t.Helper()
	body, err := protocol.EncodePayload(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.stepCommit(context.Background(), body, c)
	if err != nil {
		return protocol.StepCommitResponse{}, err
	}
	resp, ok := out.(protocol.StepCommitResponse)
	if !ok {
		t.Fatalf("step_commit 应返回 protocol.StepCommitResponse，实际 %T", out)
	}
	return resp, nil
}

func callStepCommit(t *testing.T, s *Server, req protocol.StepCommitRequest) (protocol.StepCommitResponse, error) {
	t.Helper()
	c := testCaller(req.Work, spv2.AgentRef("reasoner"))
	if req.Outcome.Calls != nil {
		c.idempotencyKey = "dispatch:" + req.ClaimID
	}
	return callStepCommitAs(t, s, req, c)
}

func stepCount(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestStepOpenClaimFenceAndLease 认领成功（默认租约 180s）；租约内第二个认领者被拒；
// claim_id 不匹配的提交被拒且零副作用；租约过期后可重新认领。
func TestStepOpenClaimFenceAndLease(t *testing.T) {
	const workID = "w-step-claim"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}

	first, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatalf("首次认领失败: %v", err)
	}
	// M2 S1c-1：正常推理阶段的 phase 词从 "step" 定为 "reason"（与 wake 的 resume 帧同词，
	// 消除同一活动两个名字的概念漂移）；断言随词表更新，不是放宽。
	if !first.Claimed || first.ClaimID == "" || first.Phase != "reason" || first.Scope != "task" {
		t.Fatalf("首次认领回执不对: %+v", first)
	}
	until, err := time.Parse(time.RFC3339Nano, first.LeaseUntil)
	if err != nil || !until.After(time.Now()) {
		t.Fatalf("lease_until 应在将来: %q err=%v", first.LeaseUntil, err)
	}
	if first.Context == nil || first.Context.TriggerState != store.TriggerStateRunning || len(first.Context.Messages) == 0 {
		t.Fatalf("认领应带 running 状态的上下文: %+v", first.Context)
	}
	// 租约内第二个认领者：conflict，且不改既有围栏。
	if _, err := callStepOpen(t, s, req); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("租约内重复认领应 conflict，实际: %v", err)
	}
	claim, lease, err := st.TriggerLease(context.Background(), workID, "user", item)
	if err != nil || claim != first.ClaimID || lease == "" {
		t.Fatalf("被拒认领不得改写围栏: claim=%q lease=%q err=%v", claim, lease, err)
	}

	// claim_id 不匹配的提交：conflict 且零副作用。
	msgBefore := stepCount(t, st, `SELECT COUNT(*) FROM messages`)
	bad := protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: "claim-别人",
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{
			ToolCalls: []protocol.LLMToolCall{{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"pwd"}`}},
		}},
	}
	if _, err := callStepCommit(t, s, bad); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("claim 不匹配应 conflict，实际: %v", err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages`); n != msgBefore {
		t.Fatalf("被拒提交不得写消息: %d → %d", msgBefore, n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM calls`); n != 0 {
		t.Fatalf("被拒提交不得开账: %d", n)
	}
	if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateRunning {
		t.Fatalf("被拒提交不得改触发状态: %q err=%v", state, err)
	}

	// 租约过期后可重新认领（新 claim_id）。
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(`UPDATE trigger_states SET lease_until=? WHERE work=? AND trigger_kind='user' AND trigger_item=?`, past, workID, item); err != nil {
		t.Fatal(err)
	}
	second, err := callStepOpen(t, s, req)
	if err != nil || !second.Claimed || second.ClaimID == "" || second.ClaimID == first.ClaimID {
		t.Fatalf("过期后应可重新认领且换 claim_id: %+v err=%v", second, err)
	}
}

// TestStepOpenCompletedAckOnly completed 只回 ACK：不重新组装、不带上下文。
// 用 calls 收口（触发 completed、work 仍存活）构造 completed 触发——completed-ack
// 分支正是「触发已完成但 work 未终态」；final 收尾会把 work 置 done（终态闸门先拒）。
func TestStepOpenCompletedAckOnly(t *testing.T) {
	const workID = "w-step-ack"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{
			ToolCalls: []protocol.LLMToolCall{{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"pwd"}`}},
		}},
	}); err != nil {
		t.Fatalf("calls 收尾失败: %v", err)
	}
	ack, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatalf("completed 后 step_open 应只回 ACK: %v", err)
	}
	if ack.Claimed || !ack.CompletedAck || ack.Context != nil || ack.ClaimID != "" {
		t.Fatalf("completed 应只回 ACK（不认领、不组装）: %+v", ack)
	}
}

// TestStepCommitCallsAndReplayExists calls 落账后 assistant 消息、轨迹与 calls 行齐全；
// 同一触发重放返回 exists 且不重复开账。
func TestStepCommitCallsAndReplayExists(t *testing.T) {
	const workID = "w-step-calls"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	commit := protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Reasoning: &protocol.LLMMessage{Role: "assistant", Content: "想了一下"},
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{
			Text: "先看看目录",
			ToolCalls: []protocol.LLMToolCall{
				{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"pwd"}`},
				{ID: "tc-2", Name: "files__read", Arguments: `{"id":"f1"}`},
			},
			Judgement: &protocol.StepJudgement{Status: "continue"},
		}},
	}
	resp, err := callStepCommit(t, s, commit)
	if err != nil {
		t.Fatalf("calls 提交失败: %v", err)
	}
	if len(resp.Calls) != 2 || resp.Calls[0].State != "new" || resp.Calls[1].State != "new" ||
		resp.Calls[0].CallID == "" || resp.Calls[0].Index != 0 || resp.Calls[1].Index != 1 {
		t.Fatalf("开账回执不对: %+v", resp.Calls)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='assistant' AND content='先看看目录'`, workID); n != 1 {
		t.Fatalf("assistant 消息缺失: %d", n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_call'`, workID); n != 2 {
		t.Fatalf("工具轨迹应 2 条: %d", n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='reasoning'`, workID); n != 1 {
		t.Fatalf("reasoning 消息缺失: %d", n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM calls WHERE work=?`, workID); n != 2 {
		t.Fatalf("calls 行应 2 条: %d", n)
	}
	if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateCompleted {
		t.Fatalf("calls 提交后触发应 completed: %q err=%v", state, err)
	}
	// 重放：exists、原 call_id、不重复开账。
	replay, err := callStepCommit(t, s, commit)
	if err != nil {
		t.Fatalf("同 claim 重放应成功: %v", err)
	}
	for i, c := range replay.Calls {
		if c.State != "exists" || c.CallID != resp.Calls[i].CallID {
			t.Fatalf("重放应返回既有行: %+v vs %+v", c, resp.Calls[i])
		}
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM calls`); n != 2 {
		t.Fatalf("重放不得重复开账: %d", n)
	}
}

// TestStepCommitFinalDeliveryIntent final 建唯一 deliver_id 的交付意图并置 completing；
// completing 的 step_open 回 phase=deliver 带原交付意图；静默收尾直接 completed。
func TestStepCommitFinalDeliveryIntent(t *testing.T) {
	const workID = "w-step-final"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{
			Text: "最终答复", Judgement: &protocol.StepJudgement{Status: "done", Title: "答复"},
		}},
	})
	if err != nil {
		t.Fatalf("final 提交失败: %v", err)
	}
	wantID := store.DeliveryIDFor(workID, "user", item)
	if resp.Deliver == nil || resp.Deliver.DeliverID != wantID || resp.Deliver.Payload.Text != "最终答复" ||
		resp.Deliver.Payload.ConversationID != "conv-"+workID || resp.Deliver.Payload.TaskID != taskID {
		t.Fatalf("交付意图不对: %+v（期望 id=%s）", resp.Deliver, wantID)
	}
	if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateCompleting {
		t.Fatalf("final 后触发应 completing: %q err=%v", state, err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM deliveries`); n != 1 {
		t.Fatalf("交付意图应唯一: %d", n)
	}
	// completing 的 step_open：phase=deliver，带同一 deliver_id，不重新组装。
	again, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatalf("completing 的 step_open 应成功: %v", err)
	}
	if !again.Claimed || again.Phase != "deliver" || again.Context != nil ||
		again.Deliver == nil || again.Deliver.DeliverID != wantID {
		t.Fatalf("completing 应回 phase=deliver 带原交付意图: %+v", again)
	}

	// work 级认领互斥：触发 user/1 仍在 completing（交付待确认 / deliver 重认领持有租约），
	// 换一份触发 user/2 的 step_open 必须 conflict 且零改写（不建行、不动 user/1 的认领）。
	item2 := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "第二条", "", 2)
	req2 := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item2}}
	if _, err := callStepOpen(t, s, req2); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("交付未收口时其他触发的 step_open 应 conflict，实际: %v", err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_item=?`, workID, item2); n != 0 {
		t.Fatalf("被拒认领不得给第二触发建行: %d", n)
	}
	if claimID, lease, err := st.TriggerLease(context.Background(), workID, "user", item); err != nil || claimID != again.ClaimID || lease == "" {
		t.Fatalf("被拒认领不得改写既有触发围栏: claim=%q lease=%q err=%v", claimID, lease, err)
	}

	// 交付收口：delivery=sent、触发 completed、work→done 同一事务。
	if _, err := callTriggerComplete(t, s, protocol.TriggerCompletePayload{Work: workID, Trigger: req.Trigger}); err != nil {
		t.Fatalf("交付收口失败: %v", err)
	}
	if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateCompleted {
		t.Fatalf("交付收口后触发应 completed: %q err=%v", state, err)
	}
	row, err := st.GetDelivery(context.Background(), workID, "user", item)
	if err != nil || row.State != store.DeliveryStateSent {
		t.Fatalf("交付行应 sent: %+v err=%v", row, err)
	}
	if w, err := st.GetWork(context.Background(), workID); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("交付收口应与 work→done 同事务: %q err=%v", w.Status, err)
	}
	// work 已终态：第二触发的 step_open 被拒（不再有 sent 之后还能开新步的窗口）。
	if _, err := callStepOpen(t, s, req2); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("work 终态后 step_open 应 conflict，实际: %v", err)
	}
}

// TestStepCommitSilentFinalWorkDoneAtomically 静默 final 收尾：触发 completed、不建交付意图、
// work→done 都在同一事务；重放幂等不重复写。
func TestStepCommitSilentFinalWorkDoneAtomically(t *testing.T) {
	const workID = "w-step-silent"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	commit := protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{Text: "这一轮不说出去", Silent: true}},
	}
	sresp, err := callStepCommit(t, s, commit)
	if err != nil || sresp.Deliver != nil {
		t.Fatalf("静默收尾不应建交付意图: %+v err=%v", sresp, err)
	}
	if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateCompleted {
		t.Fatalf("静默收尾应直接 completed: %q err=%v", state, err)
	}
	if w, err := st.GetWork(context.Background(), workID); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("静默收尾应在同一事务把 work 置 done: %q err=%v", w.Status, err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM deliveries`); n != 0 {
		t.Fatalf("静默不得建交付意图: %d", n)
	}
	msgs := stepCount(t, st, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='reasoning' AND content='这一轮不说出去'`, workID)
	if msgs != 1 {
		t.Fatalf("静默文本应落 reasoning 一条: %d", msgs)
	}
}

// TestStepCommitParkedReminderCap parked 落 reasoning；缺判定登记催办、计数有上限（2 次），
// 超过后按「继续」记账；带判定不催办。
func TestStepCommitParkedReminderCap(t *testing.T) {
	const workID = "w-step-parked"
	s, st, taskID := newContextBaseTestServer(t, workID)

	park := func(seq int64, judgement *protocol.StepJudgement) {
		t.Helper()
		item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", fmt.Sprintf("触发%d", seq), "", seq)
		req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
		open, err := callStepOpen(t, s, req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := callStepCommit(t, s, protocol.StepCommitRequest{
			Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
			Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{
				Text: fmt.Sprintf("停车%d", seq), Reason: "等工具结果", Judgement: judgement,
			}},
		}); err != nil {
			t.Fatalf("parked 提交失败: %v", err)
		}
		if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateCompleted {
			t.Fatalf("parked 后触发应 completed: %q err=%v", state, err)
		}
	}
	reminders := func() int {
		return stepCount(t, st, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='reminder'`, workID)
	}

	park(10, nil)
	if reminders() != 1 {
		t.Fatalf("第一次 parked 应登记催办: %d", reminders())
	}
	park(11, nil)
	if reminders() != 2 {
		t.Fatalf("第二次 parked 应再登记催办: %d", reminders())
	}
	park(12, nil)
	if reminders() != 2 {
		t.Fatalf("第三次不应再催办: %d", reminders())
	}
	var meta string
	if err := st.DB().QueryRow(`SELECT meta FROM messages WHERE work_id=? AND kind='reasoning' AND content='停车12'`, workID).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(meta, `"status":"continue"`) {
		t.Fatalf("超过两次应按继续记账: %s", meta)
	}
	park(13, &protocol.StepJudgement{Status: "continue"})
	if reminders() != 2 {
		t.Fatalf("带判定不应催办: %d", reminders())
	}
}

// TestStepOpenScopeTaskVsWork 根 work 按任务组装（同一任务的第二个根 work 能看到
// 第一个 work 的消息，回执带来源范围说明）；有父 work 的子 work 仍按 work 组装。
func TestStepOpenScopeTaskVsWork(t *testing.T) {
	const rootID = "w-step-root"
	s, st, taskID := newContextBaseTestServer(t, rootID)
	ctx := context.Background()
	insertContextBaseMessage(t, st, rootID, taskID, "user", "user", "问题一", "", 1)
	insertContextBaseMessage(t, st, rootID, taskID, "assistant", "assistant", "答复一", "", 2)

	// 子 work（有父 work）：仍按 work 组装。
	if _, err := st.EnsureWork(ctx, spv2.Work{
		ID: "w-step-child", Root: rootID, Parent: rootID, Class: spv2.ClassSpawn,
		Owner: spv2.HumanRef("owner"), Agent: spv2.AgentRef("reasoner"),
		Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.LinkWorkTask(ctx, "w-step-child", taskID); err != nil {
		t.Fatal(err)
	}
	childItem := insertContextBaseMessage(t, st, "w-step-child", taskID, "user", "user", "子 work 的触发", "", 3)

	// 同一任务的第二个根 work：按任务组装，能看到第一个 work 的消息。
	if _, err := st.EnsureWork(ctx, spv2.Work{
		ID: "w-step-root2", Root: "w-step-root2", Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("owner"), Agent: spv2.AgentRef("reasoner"),
		Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.LinkWorkTask(ctx, "w-step-root2", taskID); err != nil {
		t.Fatal(err)
	}
	root2Item := insertContextBaseMessage(t, st, "w-step-root2", taskID, "user", "user", "第二个根 work 的触发", "", 4)

	root2, err := callStepOpen(t, s, protocol.StepOpenRequest{
		Work: "w-step-root2", Trigger: protocol.Trigger{Kind: "user", Item: root2Item},
	})
	if err != nil {
		t.Fatalf("第二个根 work 认领失败: %v", err)
	}
	if root2.Scope != "task" || root2.Context == nil {
		t.Fatalf("根 work 应按任务组装: %+v", root2)
	}
	if !hasMessage(root2.Context.Messages, "assistant", "答复一") || !hasMessage(root2.Context.Messages, "user", "子 work 的触发") {
		t.Fatalf("任务范围应看到其它 work 的消息: %+v", root2.Context.Messages)
	}
	noted := false
	for _, w := range root2.Context.Warnings {
		if strings.Contains(w, "本任务含 3 个 work") {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("回执应带来源范围说明: %+v", root2.Context.Warnings)
	}

	child, err := callStepOpen(t, s, protocol.StepOpenRequest{
		Work: "w-step-child", Trigger: protocol.Trigger{Kind: "user", Item: childItem},
	})
	if err != nil {
		t.Fatalf("子 work 认领失败: %v", err)
	}
	if child.Scope != "work" || child.Context == nil {
		t.Fatalf("子 work 应按 work 组装: %+v", child)
	}
	if hasMessage(child.Context.Messages, "assistant", "答复一") {
		t.Fatalf("子 work 不得看到其它 work 的消息: %+v", child.Context.Messages)
	}
	if !hasMessage(child.Context.Messages, "user", "子 work 的触发") {
		t.Fatalf("子 work 应看到自己的消息: %+v", child.Context.Messages)
	}
}

// TestStepAuthRejectsNonAgentZeroSideEffects 非 agent（入口服务 / 匿名 / 跨 work / work 的
// owner）调用 step_open / step_commit 一律被拒且零副作用：单步推理是 agent 的职责，
// 认领围栏也只有在 agent 手里才有意义（第四步 B4：不再有 owner / runtime 的跨 work 通道）。
func TestStepAuthRejectsNonAgentZeroSideEffects(t *testing.T) {
	const workID = "w-step-auth"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	msgBefore := stepCount(t, st, `SELECT COUNT(*) FROM messages`)

	for _, tc := range []struct {
		name string
		c    caller
	}{
		{"入口服务不是 agent", testCaller(workID, spv2.ServiceRef("frontend"))},
		{"匿名", testCaller(workID, spv2.Ref{})},
		{"跨 work 的 agent", testCaller("w-other", spv2.AgentRef("reasoner"))},
		{"work 的 owner 也不是 agent", testCaller("w-别的", spv2.HumanRef("owner"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := callStepOpenAs(t, s, req, tc.c); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("step_open 应 permission_denied，实际: %v", err)
			}
			if _, err := callStepCommitAs(t, s, protocol.StepCommitRequest{
				Work: workID, Trigger: req.Trigger, ClaimID: "claim-任意",
				Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{Reason: "停"}},
			}, tc.c); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("step_commit 应 permission_denied，实际: %v", err)
			}
			if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != "" {
				t.Fatalf("越权请求不得改触发状态: %q err=%v", state, err)
			}
			if n := stepCount(t, st, `SELECT COUNT(*) FROM messages`); n != msgBefore {
				t.Fatalf("越权请求不得写消息: %d → %d", msgBefore, n)
			}
			if n := stepCount(t, st, `SELECT COUNT(*) FROM calls`); n != 0 {
				t.Fatalf("越权请求不得开账: %d", n)
			}
		})
	}
	// 该 work 的 agent 正常认领（拒绝路径没有把正常链路一起挡掉）。
	owner, err := callStepOpenAs(t, s, req, testCaller(workID, spv2.AgentRef("reasoner")))
	if err != nil || !owner.Claimed {
		t.Fatalf("work 的 agent 应可认领: %+v err=%v", owner, err)
	}
}

// TestStepCommitRejectsBadOutcome outcome 形状错误一律 invalid_argument，且零副作用。
func TestStepCommitRejectsBadOutcome(t *testing.T) {
	const workID = "w-step-bad"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	base := protocol.StepCommitRequest{Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID}
	for _, tc := range []struct {
		name string
		oc   protocol.StepOutcome
	}{
		{"全空", protocol.StepOutcome{}},
		{"两个分支", protocol.StepOutcome{
			Calls: &protocol.StepCalls{ToolCalls: []protocol.LLMToolCall{{Name: "shell__run"}}},
			Final: &protocol.StepFinal{Text: "x"},
		}},
		{"calls 无工具", protocol.StepOutcome{Calls: &protocol.StepCalls{}}},
		{"工具名不是 service__action", protocol.StepOutcome{Calls: &protocol.StepCalls{
			ToolCalls: []protocol.LLMToolCall{{Name: "pwd"}},
		}}},
		{"final 无文本", protocol.StepOutcome{Final: &protocol.StepFinal{}}},
		{"parked 无原因", protocol.StepOutcome{Parked: &protocol.StepParked{Text: "停"}}},
		{"判定状态非法", protocol.StepOutcome{Parked: &protocol.StepParked{
			Reason: "停", Judgement: &protocol.StepJudgement{Status: "maybe"},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := base
			bad.Outcome = tc.oc
			if _, err := callStepCommit(t, s, bad); !spv2.IsCode(err, spv2.CodeInvalidArgument) {
				t.Fatalf("应 invalid_argument，实际: %v", err)
			}
			if n := stepCount(t, st, `SELECT COUNT(*) FROM calls`); n != 0 {
				t.Fatalf("形状错误不得开账: %d", n)
			}
			if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateRunning {
				t.Fatalf("形状错误不得改触发状态: %q err=%v", state, err)
			}
		})
	}
}

// TestStepMethodDeclarations 方法名、非工具、schema 必填项与注册可调用。
func TestStepMethodDeclarations(t *testing.T) {
	for _, m := range []spv2.Method{stepOpenMethod(), stepCommitMethod()} {
		if m.Tool {
			t.Errorf("%s 不应暴露给模型（Tool 必须为 false）", m.Name)
		}
		if m.Input == nil || m.Input["type"] != "object" || m.Output["type"] != "object" {
			t.Errorf("%s 的 input/output 必须是 object schema: %+v / %+v", m.Name, m.Input, m.Output)
		}
		if !schemaRequires(m.Input, "work") || !schemaRequires(m.Input, "trigger") {
			t.Errorf("%s 的 input 应必填 work 与 trigger: %+v", m.Name, m.Input)
		}
	}
	if stepOpenMethod().Name != "step_open" || stepCommitMethod().Name != "step_commit" {
		t.Fatal("method 名不符合契约（step_open / step_commit）")
	}
	if !schemaRequires(stepOpenMethod().Output, "claimed") || !schemaRequires(stepOpenMethod().Output, "phase") {
		t.Fatalf("step_open 的 output 应必填 claimed 与 phase: %+v", stepOpenMethod().Output)
	}
	if !schemaRequires(stepCommitMethod().Input, "claim_id") || !schemaRequires(stepCommitMethod().Input, "outcome") {
		t.Fatalf("step_commit 的 input 应必填 claim_id 与 outcome: %+v", stepCommitMethod().Input)
	}
}
