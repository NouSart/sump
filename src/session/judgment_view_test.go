package session

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func viewSeedWorkAndJudgment(t *testing.T, env *reconcileEnv, work string, now time.Time) (item, callID string, row store.JudgmentRow) {
	t.Helper()
	item = seedReconcileWork(t, env, work)
	ctx := context.Background()
	callID, err := env.st.CreateCall(ctx, work, "shell", "run", store.CallModeOnce, false, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetCallState(ctx, callID, store.CallObserveWaiting, store.CallExecRunning, "", "dispatched"); err != nil {
		t.Fatal(err)
	}
	res, err := env.st.AppendJudgmentWithTrigger(ctx, waitExpiredJudgmentInput(
		store.CallRow{ID: callID, Work: work, Service: "shell", Action: "run"},
		"exec_timeout", judgmentPolicyExecTimeout, "1000", now.Format(time.RFC3339Nano), now))
	if err != nil {
		t.Fatalf("种判断: %v", err)
	}
	return item, callID, res.Judgment
}

func viewStepOpen(t *testing.T, s *Server, work, kind, item string) (protocol.StepOpenResponse, error) {
	t.Helper()
	body, err := protocol.EncodePayload(protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.stepOpen(context.Background(), body, testCaller(work, spv2.AgentRef("agent-r")))
	if err != nil {
		return protocol.StepOpenResponse{}, err
	}
	resp, ok := out.(protocol.StepOpenResponse)
	if !ok {
		t.Fatalf("step_open 应返回 protocol.StepOpenResponse，实际 %T", out)
	}
	return resp, nil
}

func viewStepCommit(t *testing.T, s *Server, work, kind, item, claim, text string) protocol.StepCommitResponse {
	t.Helper()
	body, err := protocol.EncodePayload(protocol.StepCommitRequest{
		Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}, ClaimID: claim,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{Text: text}},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.stepCommit(context.Background(), body, testCaller(work, spv2.AgentRef("agent-r")))
	if err != nil {
		t.Fatalf("step_commit(final): %v", err)
	}
	return out.(protocol.StepCommitResponse)
}

func viewStepParked(t *testing.T, s *Server, work, kind, item, claim, reason string) {
	t.Helper()
	body, err := protocol.EncodePayload(protocol.StepCommitRequest{
		Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}, ClaimID: claim,
		Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{Reason: reason, Judgement: &protocol.StepJudgement{Status: "continue"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.stepCommit(context.Background(), body, testCaller(work, spv2.AgentRef("agent-r"))); err != nil {
		t.Fatalf("step_commit(parked): %v", err)
	}
}

func viewContext(t *testing.T, s *Server, work, kind, item string) (protocol.ContextResponse, error) {
	t.Helper()
	body, err := protocol.EncodePayload(protocol.ContextRequest{Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.contextBase(context.Background(), body, testCaller(work, spv2.AgentRef("agent-r")))
	if err != nil {
		return protocol.ContextResponse{}, err
	}
	return out.(protocol.ContextResponse), nil
}

// F14：step_open 顶层携带判断只读投影（嵌入 Context 不重复），直接 context 携带自身投影；
// 快照保存时剥离判断，修订后旧快照不返回过期判断；completed ACK / deliver 分支也活读投影；
// 投影不进入 messages/tool_results/report_receipts，非 judgment/未知/别 work 不填。
func TestF14JudgmentLiveProjectionAndSnapshotStripping(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	const work = "w-view-1"
	_, callID, j := viewSeedWorkAndJudgment(t, env, work, now)

	beforeMsgs := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ?`, work)
	beforeReceipts := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work)
	beforeTriggers := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work = ?`, work)

	resp, err := viewStepOpen(t, env.srv, work, "judgment", j.JudgmentID)
	if err != nil {
		t.Fatalf("step_open(judgment) 应成功（TriggerItemExists 按 kind 放行）: %v", err)
	}
	if !resp.Claimed || resp.Judgment == nil {
		t.Fatalf("step_open 顶层应带 judgment 投影: %+v", resp)
	}
	v := resp.Judgment
	if v.JudgmentID != j.JudgmentID || v.Work != work || v.CallID != callID || v.Kind != store.JudgmentKindWaitExpired ||
		v.Producer != "session" || v.PolicyKey != judgmentPolicyExecTimeout || v.PolicyValue != "1000" ||
		v.Uncertainty != judgmentUncertaintyUnknown || v.RecommendedAction == "" || v.RevisesID != "" || v.CreatedAt != j.CreatedAt {
		t.Fatalf("step_open 投影字段不对: %+v", v)
	}
	if len(v.Basis) == 0 {
		t.Fatalf("投影 basis 不应为空")
	}
	var sawPolicy, sawStatement bool
	for _, b := range v.Basis {
		if strings.TrimSpace(b.Category) == "" {
			t.Fatalf("投影 basis 项缺类别: %+v", b)
		}
		if b.Category == store.JudgmentBasisPolicy {
			sawPolicy = true
		}
		if b.Category == store.JudgmentBasisSessionStatement && strings.Contains(b.Summary, "不是工具终态") {
			sawStatement = true
		}
	}
	if !sawPolicy || !sawStatement {
		t.Fatalf("投影 basis 应带策略与 session 声明: %+v", v.Basis)
	}
	if resp.Context == nil {
		t.Fatalf("step_open 应带上下文")
	}
	if resp.Context.Judgment != nil {
		t.Fatalf("嵌在 step_open 里的 Context 不得重复填 judgment: %+v", resp.Context.Judgment)
	}
	for _, m := range resp.Context.Messages {
		if strings.Contains(m.Content, j.JudgmentID) || strings.Contains(m.Content, "这是 session 的本地判断") {
			t.Fatalf("判断投影不得混入 messages/tool_results: %+v", m)
		}
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ?`, work); n != beforeMsgs {
		t.Fatalf("投影不得写消息: %d -> %d", beforeMsgs, n)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != beforeReceipts {
		t.Fatalf("投影不得写 report_receipts: %d -> %d", beforeReceipts, n)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 0 {
		t.Fatalf("判断不得生成 tool_result 消息: %d", n)
	}
	// 编码往返保留顶层投影。
	raw, err := protocol.EncodePayload(resp)
	if err != nil {
		t.Fatal(err)
	}
	var decoded protocol.StepOpenResponse
	if err := protocol.DecodeRaw(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Judgment == nil || decoded.Judgment.JudgmentID != j.JudgmentID || len(decoded.Judgment.Basis) != len(v.Basis) {
		t.Fatalf("编码往返后顶层 judgment 不一致: %+v", decoded.Judgment)
	}
	if decoded.Context == nil || decoded.Context.Judgment != nil {
		t.Fatalf("编码往返后嵌入 Context 不应重复判断")
	}

	// 当前步 parked 释放认领 → judgment 触发 completed。
	viewStepParked(t, env.srv, work, "judgment", j.JudgmentID, resp.ClaimID, "让位")
	if row := triggerRow(t, env.st, work, "judgment", j.JudgmentID); row.State != store.TriggerStateCompleted {
		t.Fatalf("parked 后 judgment 触发应 completed: %+v", row)
	}
	// completed ACK 分支：step_open 顶层仍活读投影，Context 为空。
	ack, err := viewStepOpen(t, env.srv, work, "judgment", j.JudgmentID)
	if err != nil {
		t.Fatalf("completed step_open 应成功: %v", err)
	}
	if !ack.CompletedAck || ack.Judgment == nil || ack.Judgment.JudgmentID != j.JudgmentID || ack.Context != nil {
		t.Fatalf("completed ACK 也应带顶层只读投影且不带 Context: %+v", ack)
	}
	// 直接 context completed 分支：补 ACK 且活读投影，不重建消息。
	ctxAck, err := viewContext(t, env.srv, work, "judgment", j.JudgmentID)
	if err != nil {
		t.Fatalf("completed context 应成功: %v", err)
	}
	if !ctxAck.Completed || ctxAck.Judgment == nil || ctxAck.Judgment.JudgmentID != j.JudgmentID || len(ctxAck.Messages) != 0 {
		t.Fatalf("completed context 应补 ACK 并带只读投影: %+v", ctxAck)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work = ?`, work); n != beforeTriggers {
		t.Fatalf("只读投影不得新增触发: %d -> %d", beforeTriggers, n)
	}

	// 第二个 work：直接 context 首次组装落快照（剥离判断）→ 修订后旧快照仍返回最新权威判断。
	const work2 = "w-view-2"
	_, _, j2 := viewSeedWorkAndJudgment(t, env, work2, now)
	first, err := viewContext(t, env.srv, work2, "judgment", j2.JudgmentID)
	if err != nil {
		t.Fatalf("context 首次组装应成功: %v", err)
	}
	if first.Judgment == nil || first.Judgment.JudgmentID != j2.JudgmentID || first.TriggerState != store.TriggerStateAssembled {
		t.Fatalf("context 首次组装应带投影且为 assembled: %+v", first)
	}
	// 快照原始载荷不得含 judgment 字段。
	_, snapPayload, _, err := env.st.LoadSnapshot(ctx, work2, "judgment", j2.JudgmentID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	var snapView protocol.ContextResponse
	if err := protocol.DecodeRaw(snapPayload, &snapView); err != nil {
		t.Fatal(err)
	}
	if snapView.Judgment != nil {
		t.Fatalf("快照保存时必须剥离 judgment: %+v", snapView.Judgment)
	}
	if strings.Contains(string(snapPayload), j2.JudgmentID) {
		// 消息正文/trigger_item 不存判断 ID；若出现说明判断字段被写进快照。
		t.Fatalf("快照载荷不应缓存判断内容: %s", string(snapPayload))
	}
	// 修订 j2（新证据推进水位 → 新行 revises_id 指旧，旧行不变，不登记新触发）。
	if _, err := env.st.DB().Exec(`UPDATE calls SET updated_at = ? WHERE work = ?`, now.Add(2*time.Second).Format(time.RFC3339Nano), work2); err != nil {
		t.Fatal(err)
	}
	revIn := waitExpiredJudgmentInput(store.CallRow{ID: first.Judgment.CallID, Work: work2, Service: "shell", Action: "run"},
		"exec_timeout", judgmentPolicyExecTimeout, "1000", now.Add(3*time.Second).Format(time.RFC3339Nano), now.Add(3*time.Second))
	revIn.RevisesID = j2.JudgmentID
	revIn.Cause = "late_signed_receipt"
	rev, err := env.st.AppendJudgmentWithTrigger(ctx, revIn)
	if err != nil || !rev.Created || rev.Judgment.RevisesID != j2.JudgmentID {
		t.Fatalf("追加修订: %+v err=%v", rev, err)
	}
	if rev.TriggerState != "" || countRowsSQL(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind='judgment'`, work2) != 1 {
		t.Fatalf("修订不得新增 judgment 触发")
	}
	// 旧快照重读：按权威行返回新修订，绝不返回已取代的旧判断。
	second, err := viewContext(t, env.srv, work2, "judgment", j2.JudgmentID)
	if err != nil {
		t.Fatalf("修订后读 context: %v", err)
	}
	if second.Judgment == nil || second.Judgment.JudgmentID != rev.Judgment.JudgmentID || second.Judgment.RevisesID != j2.JudgmentID {
		t.Fatalf("旧快照重读应返回最新修订判断: %+v", second.Judgment)
	}
	// step_open 旧 judgment 触发也返回最新修订（顶层单一位置）。
	revOpen, err := viewStepOpen(t, env.srv, work2, "judgment", j2.JudgmentID)
	if err != nil {
		t.Fatalf("step_open 修订后旧触发: %v", err)
	}
	if revOpen.Judgment == nil || revOpen.Judgment.JudgmentID != rev.Judgment.JudgmentID || revOpen.Judgment.RevisesID != j2.JudgmentID || revOpen.Context.Judgment != nil {
		t.Fatalf("step_open 应按权威行返回最新修订且嵌入 Context 不重复: %+v", revOpen)
	}

	// 非 judgment 触发不填投影：新建一个 user 触发走 context。
	const work3 = "w-view-3"
	msgItem := seedReconcileWork(t, env, work3)
	if _, err := env.st.EnsureTriggerPending(ctx, work3, "user", msgItem, now); err != nil {
		t.Fatal(err)
	}
	plain, err := viewContext(t, env.srv, work3, "user", msgItem)
	if err != nil {
		t.Fatalf("非 judgment context 应照旧成功: %v", err)
	}
	if plain.Judgment != nil {
		t.Fatalf("非 judgment 触发不得填 judgment: %+v", plain.Judgment)
	}
	// 未知/别 work/数字消息 id 作为 judgment item 一律 invalid_argument（零触发写入）。
	for _, tc := range []struct {
		work, kind, item string
	}{
		{work3, "judgment", msgItem},
		{work3, "judgment", "session.judgment:NOPE"},
		{work3, "judgment", j.JudgmentID},
		{work3, "user", j2.JudgmentID},
		{work3, "report", j2.JudgmentID},
	} {
		if _, err := viewContext(t, env.srv, tc.work, tc.kind, tc.item); err == nil {
			t.Fatalf("context(%s/%s/%s) 应拒绝", tc.work, tc.kind, tc.item)
		}
		if _, err := viewStepOpen(t, env.srv, tc.work, tc.kind, tc.item); err == nil {
			t.Fatalf("step_open(%s/%s/%s) 应拒绝", tc.work, tc.kind, tc.item)
		}
		body, _ := protocol.EncodePayload(protocol.WakePayload{Work: tc.work, Trigger: protocol.Trigger{Kind: tc.kind, Item: tc.item}})
		if _, err := env.srv.wake(ctx, body, testCaller(tc.work, spv2.AgentRef("agent-r"))); err == nil {
			t.Fatalf("wake(%s/%s/%s) 应拒绝", tc.work, tc.kind, tc.item)
		}
		commitBody, _ := protocol.EncodePayload(protocol.StepCommitRequest{
			Work: tc.work, Trigger: protocol.Trigger{Kind: tc.kind, Item: tc.item}, ClaimID: "fake-claim",
			Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{Reason: "x", Judgement: &protocol.StepJudgement{Status: "continue"}}},
		})
		if _, err := env.srv.stepCommit(ctx, commitBody, testCaller(tc.work, spv2.AgentRef("agent-r"))); err == nil {
			t.Fatalf("step_commit(%s/%s/%s) 应拒绝", tc.work, tc.kind, tc.item)
		}
		completeBody, _ := protocol.EncodePayload(protocol.TriggerCompletePayload{Work: tc.work, Trigger: protocol.Trigger{Kind: tc.kind, Item: tc.item}})
		if _, err := env.srv.triggerComplete(ctx, completeBody, testCaller(tc.work, spv2.AgentRef("agent-r"))); err == nil {
			t.Fatalf("trigger_complete(%s/%s/%s) 应拒绝", tc.work, tc.kind, tc.item)
		}
	}
}

// F14 补充分支：judgment 触发处于 completing 时 step_open(deliver) 顶层带最新投影。
func TestF14DeliverBranchKeepsJudgmentProjection(t *testing.T) {
	env := startReconcileEnv(t)
	now := time.Now().UTC()
	const work = "w-view-deliver"
	_, _, j := viewSeedWorkAndJudgment(t, env, work, now)
	open, err := viewStepOpen(t, env.srv, work, "judgment", j.JudgmentID)
	if err != nil || !open.Claimed {
		t.Fatalf("step_open judgment: %+v err=%v", open, err)
	}
	commit := viewStepCommit(t, env.srv, work, "judgment", j.JudgmentID, open.ClaimID, "已看见判断，等待人工核实。")
	if commit.Deliver == nil {
		t.Fatalf("final 应落交付意图: %+v", commit)
	}
	again, err := viewStepOpen(t, env.srv, work, "judgment", j.JudgmentID)
	if err != nil {
		t.Fatalf("completing 的 judgment 触发 step_open 应成功: %v", err)
	}
	if again.Phase != "deliver" || again.Deliver == nil || again.Judgment == nil || again.Judgment.JudgmentID != j.JudgmentID {
		t.Fatalf("deliver 分支应只重发交付且顶层带投影: %+v", again)
	}
	if again.Context != nil {
		t.Fatalf("deliver 分支不应组装 Context: %+v", again.Context)
	}
	// trigger_complete 也按 kind=judgment 校验 item：合法 judgment_id 可收口交付，错 kind 被拒。
	badComplete, _ := protocol.EncodePayload(protocol.TriggerCompletePayload{
		Work: work, Trigger: protocol.Trigger{Kind: "user", Item: j.JudgmentID},
	})
	if _, err := env.srv.triggerComplete(context.Background(), badComplete, testCaller(work, spv2.AgentRef("agent-r"))); err == nil {
		t.Fatalf("trigger_complete(user, judgment_id) 应拒绝")
	}
	completeBody, err := protocol.EncodePayload(protocol.TriggerCompletePayload{
		Work: work, Trigger: protocol.Trigger{Kind: "judgment", Item: j.JudgmentID},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := env.srv.triggerComplete(context.Background(), completeBody, testCaller(work, spv2.AgentRef("agent-r")))
	if err != nil {
		t.Fatalf("trigger_complete(judgment) 应成功: %v", err)
	}
	if res, ok := out.(protocol.TriggerCompleteResult); !ok || !res.Completed {
		t.Fatalf("trigger_complete 回执应 completed: %+v", out)
	}
	if w, err := env.st.GetWork(context.Background(), work); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("交付收口后 work 应 done: %+v err=%v", w, err)
	}
}
