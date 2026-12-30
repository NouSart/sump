package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func countRowsSQL(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("统计查询失败: %v\nSQL: %s", err, query)
	}
	return n
}

func judgmentRawSnapshot(t *testing.T, st *store.Store, work, id string) string {
	t.Helper()
	var line string
	if err := st.DB().QueryRow(
		`SELECT judgment_id||'|'||idempotency_key||'|'||work||'|'||COALESCE(call_id,'')||'|'||kind||'|'||producer||'|'||policy_key||'|'||policy_value||'|'||basis_json||'|'||uncertainty||'|'||recommended_action||'|'||COALESCE(revises_id,'')||'|'||created_at
		   FROM local_judgments WHERE work = ? AND judgment_id = ?`, work, id).Scan(&line); err != nil {
		t.Fatalf("读判断 %s/%s: %v", work, id, err)
	}
	return line
}

// F02/F03（执行未知）：owner 失联落 unknown/orphaned 后产生 execution_unknown 判断与
// pending judgment 触发；不合成工具终态；重复对账不重复追加。
func TestOrphanProducesExecutionUnknownJudgmentIdempotent(t *testing.T) {
	s, st := newReconcileServer(t)
	const work = "w-orphan-judge"
	seedCallsWork(t, st, work, "alice", "reasoner")
	fake := &fakeReconcileOwner{complete: true}
	s.SetOwnerClient(fake)
	ctx := context.Background()

	callID := openReconcileCall(t, s, work, "svc", 300000)
	markReconcileRunning(t, st, callID, "r-lost")
	reg := spv2.NewRegistry()
	s.reconcileCallsTo(ctx, reg)
	row := reconcileRow(t, st, callID)
	if row.Observe != store.CallObserveNotWaiting || row.Exec != store.CallExecUnknown || row.Phase != store.CallPhaseOrphaned {
		t.Fatalf("应落 unknown/orphaned: %+v", row)
	}
	j, found, err := st.LatestJudgmentForCall(ctx, work, callID)
	if err != nil || !found {
		t.Fatalf("应产生 execution_unknown 判断: found=%v err=%v", found, err)
	}
	if j.Kind != store.JudgmentKindExecutionUnknown || j.CallID != callID || j.Producer != "session" ||
		j.PolicyKey != judgmentPolicyOwner || j.PolicyValue != "orphaned" || j.Uncertainty != judgmentUncertaintyUnknown {
		t.Fatalf("执行未知判断字段不对: %+v", j)
	}
	items, err := store.ParseJudgmentBasis(j.BasisJSON)
	if err != nil {
		t.Fatal(err)
	}
	var sawUnknown bool
	for _, it := range items {
		if it.Category == store.JudgmentBasisUnknownAttempt {
			sawUnknown = true
		}
		if strings.TrimSpace(it.Category) == "" {
			t.Fatalf("basis 项缺类别: %+v", it)
		}
	}
	if !sawUnknown {
		t.Fatalf("执行未知判断应带 unknown_attempt 依据: %s", j.BasisJSON)
	}
	if n := countRowsSQL(t, st, `SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind = 'judgment' AND trigger_item = ? AND state = 'pending'`, work, j.JudgmentID); n != 1 {
		t.Fatalf("应同事务登记 pending judgment 触发: %d", n)
	}
	if n := countRowsSQL(t, st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
		t.Fatalf("执行未知不得写 report_receipts: %d", n)
	}
	if n := countRowsSQL(t, st, `SELECT COUNT(*) FROM messages WHERE kind = 'tool_result'`); n != 0 {
		t.Fatalf("执行未知不得写工具终态消息: %d", n)
	}
	if got := reconcileRow(t, st, callID); got.Exec != store.CallExecUnknown || got.Phase != store.CallPhaseOrphaned || got.Observe != store.CallObserveNotWaiting {
		t.Fatalf("判断不得改写 calls 状态: %+v", got)
	}

	// 重复对账：幂等键命中，不新增判断/触发。
	raw := judgmentRawSnapshot(t, st, work, j.JudgmentID)
	s.reconcileCallsTo(ctx, reg)
	again, found, err := st.LatestJudgmentForCall(ctx, work, callID)
	if err != nil || !found || again.JudgmentID != j.JudgmentID {
		t.Fatalf("重复对账不得新增执行未知判断: %+v found=%v err=%v", again, found, err)
	}
	if got := judgmentRawSnapshot(t, st, work, j.JudgmentID); got != raw {
		t.Fatalf("执行未知判断行被改写")
	}
	if n := countRowsSQL(t, st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("重复对账后应恰 1 条判断: %d", n)
	}
	if n := countRowsSQL(t, st, `SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind = 'judgment'`, work); n != 1 {
		t.Fatalf("重复对账后应恰 1 个 judgment 触发: %d", n)
	}
}

// F02：created 超期转 unknown（dispatch_unconfirmed）与 owner 直接报 unknown 也产生
// execution_unknown 判断；不写工具终态。
func TestCreatedExpiredAndOwnerUnknownProduceExecutionUnknownJudgment(t *testing.T) {
	s, st := newReconcileServer(t)
	const work = "w-unknown-kinds"
	seedCallsWork(t, st, work, "alice", "reasoner")
	fake := &fakeReconcileOwner{complete: true, states: map[string]string{"r-says-unknown": "unknown"}}
	s.SetOwnerClient(fake)
	ctx := context.Background()

	createdID := openReconcileCall(t, s, work, "svc", 60000)
	backdateCreated(t, st, createdID, 2*time.Minute)
	unknownID := openReconcileCall(t, s, work, "svc", 300000)
	markReconcileRunning(t, st, unknownID, "r-says-unknown")

	s.reconcileCallsTo(ctx, spv2.NewRegistry())
	if row := reconcileRow(t, st, createdID); row.Exec != store.CallExecUnknown || row.Reason != "dispatch_unconfirmed" || row.Phase != "" {
		t.Fatalf("created 超期应转 unknown/dispatch_unconfirmed 且不写 phase: %+v", row)
	}
	if row := reconcileRow(t, st, unknownID); row.Exec != store.CallExecUnknown || row.Phase != "" {
		t.Fatalf("owner 报 unknown 应落 exec=unknown 保留 phase 空: %+v", row)
	}
	for _, tc := range []struct {
		callID, policyKey, policyValue string
	}{
		{createdID, judgmentPolicyExecDeadline, "60000"},
		{unknownID, judgmentPolicyOwner, "owner_reported_unknown"},
	} {
		j, found, err := st.LatestJudgmentForCall(ctx, work, tc.callID)
		if err != nil || !found || j.Kind != store.JudgmentKindExecutionUnknown || j.PolicyKey != tc.policyKey || j.PolicyValue != tc.policyValue {
			t.Fatalf("call %s 应有 execution_unknown 判断（%s）: %+v found=%v err=%v", tc.callID, tc.policyValue, j, found, err)
		}
		if n := countRowsSQL(t, st, `SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind='judgment' AND trigger_item = ?`, work, j.JudgmentID); n != 1 {
			t.Fatalf("judgment 触发应存在: %d", n)
		}
	}
	if n := countRowsSQL(t, st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 2 {
		t.Fatalf("应恰 2 条执行未知判断: %d", n)
	}
	if n := countRowsSQL(t, st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
		t.Fatalf("不得写工具回执: %d", n)
	}
}

// F13 + work 级互斥排队：在途调用 CountInFlightCalls>0（batch 策略）时，running 超期仍
// 写出并送达 judgment 唤醒（豁免 in-flight 闸门，不清 unknown/在途计数）；同时 judgment
// 不得绕过 work 级认领互斥：同 work 活跃步持有租约时 ClaimTrigger 冲突让位、pending 留存，
// 当前步释放后交接 drain 再唤醒同一 judgment 触发。其它 kind 的 batch 闸门不变。
func TestJudgmentWakeExemptInFlightButWaitsWorkMutex(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-judge-mutex"
	item := seedReconcileWork(t, env, work)
	ctx := context.Background()

	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil || !open.Claimed || open.ClaimID == "" {
		t.Fatalf("先开一个活跃步: %+v err=%v", open, err)
	}
	rp := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}
	callID, err := env.st.CreateCallWithOptions(ctx, work, "shell", "run", store.CallModeOnce, false, 0, 1000,
		store.CallOptions{Wake: store.CallWakeBatch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doReport(t, rp, work, callID, spv2.ServiceRef("shell"), acceptedReport("r-batch", 1)); err != nil {
		t.Fatal(err)
	}
	if n, err := env.st.CountInFlightCalls(ctx, work); err != nil || n != 1 {
		t.Fatalf("应有一个在途调用: n=%d err=%v", n, err)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind = 'report'`, work); n != 0 {
		t.Fatalf("batch 受理补报在 in-flight>0 时仍不得建 report 触发: %d", n)
	}
	if extra := drainResumes(env); len(extra) != 0 {
		t.Fatalf("batch 受理补报不应唤醒: %+v", extra)
	}

	env.srv.nowFn = func() time.Time { return time.Now().Add(2 * time.Second) }
	env.srv.reconcileLedger(ctx)
	got := waitReconcileResume(t, env)
	if got.Work != work || got.Trigger.Kind != "judgment" || got.Report != nil {
		t.Fatalf("in-flight>0 时 judgment 仍应发出 resume（只带 kind/item）: %+v", got)
	}
	j, found, err := env.st.GetJudgment(ctx, work, got.Trigger.Item)
	if err != nil || !found || j.Kind != store.JudgmentKindWaitExpired || j.CallID != callID {
		t.Fatalf("judgment resume item 应指向 wait_expired 判断: %+v found=%v err=%v", j, found, err)
	}
	if n, err := env.st.CountInFlightCalls(ctx, work); err != nil || n != 1 {
		t.Fatalf("judgment 唤醒不得清零或忽略在途计数: n=%d err=%v", n, err)
	}
	// judgment 受 work 级认领互斥约束：活跃步租约未过期 → 冲突零改写，pending 留存。
	if _, err := env.st.ClaimTrigger(ctx, work, "judgment", j.JudgmentID, time.Minute, time.Now()); err == nil {
		t.Fatal("同 work 活跃步持租约时 judgment 认领应冲突")
	} else if !errors.Is(err, store.ErrTriggerConflict) {
		t.Fatalf("应为 ErrTriggerConflict: %v", err)
	}
	if row := triggerRow(t, env.st, work, "judgment", j.JudgmentID); row.State != store.TriggerStatePending || row.LeaseUntil != "" || row.ClaimID != "" {
		t.Fatalf("冲突不得改写 pending judgment 触发: %+v", row)
	}

	// 当前步释放（parked）后，交接 drain 唤醒最早的 pending（judgment）同一触发。
	body, err := protocol.EncodePayload(protocol.StepCommitRequest{
		Work: work, Trigger: protocol.Trigger{Kind: "user", Item: item}, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{Reason: "让位给判断", Judgement: &protocol.StepJudgement{Status: "continue"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.srv.stepCommit(ctx, body, testCaller(work, spv2.AgentRef("agent-r"))); err != nil {
		t.Fatalf("释放活跃步失败: %v", err)
	}
	next := waitReconcileResume(t, env)
	if next.Trigger.Kind != "judgment" || next.Trigger.Item != j.JudgmentID || next.Report != nil {
		t.Fatalf("交接 drain 应唤醒同一 judgment 触发: %+v", next)
	}
	if _, err := env.st.ClaimTrigger(ctx, work, "judgment", j.JudgmentID, time.Minute, time.Now()); err != nil {
		t.Fatalf("当前步释放后 judgment 应可认领: %v", err)
	}
	assertNoBusinessCalls(t, env)
}

// R8 残留边界（已接受，不私改 completed / 不重开触发 / 不放松 ON CONFLICT）：
// judgment 触发上的判断步自身失败（Q2 fenced Failed）→ 触发 completed、work stalled；
// 人工 retry 打开新 kind=retry 的步时，不回投影旧 judgment（旧判断只在库里留审计），
// 也不重新打开已 completed 的 judgment 触发。R9：stalled 期间无自动唤醒，人工 retry 才继续。
func TestR8FailedJudgmentStepNotProjectedOnRetry(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-r8-boundary"
	item := seedReconcileWork(t, env, work)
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
		"exec_timeout", judgmentPolicyExecDeadline, "1000", time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	j := res.Judgment
	rawOld := judgmentRawSnapshot(t, env.st, work, j.JudgmentID)

	open, err := reconcileStepOpen(t, env, work, "judgment", j.JudgmentID)
	if err != nil || !open.Claimed || open.Judgment == nil || open.Judgment.JudgmentID != j.JudgmentID {
		t.Fatalf("judgment 步应可认领并带只读投影: %+v err=%v", open, err)
	}
	failBody, err := protocol.EncodePayload(protocol.StepCommitRequest{
		Work: work, Trigger: protocol.Trigger{Kind: "judgment", Item: j.JudgmentID}, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Failed: &protocol.StepFailed{Text: "判断步模型调用失败"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.srv.stepCommit(ctx, failBody, testCaller(work, spv2.AgentRef("agent-r"))); err != nil {
		t.Fatalf("判断步 failed 收口应成功: %v", err)
	}
	if w, err := env.st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkStalled {
		t.Fatalf("判断步失败后 work 应 stalled: %+v err=%v", w, err)
	}
	if row := triggerRow(t, env.st, work, "judgment", j.JudgmentID); row.State != store.TriggerStateCompleted {
		t.Fatalf("判断步失败后 judgment 触发应 completed: %+v", row)
	}
	drainResumes(env)

	// stalled 期间再对账一轮：不自动唤醒、不重开 completed judgment 触发。
	env.srv.nowFn = func() time.Time { return time.Now().Add(2 * time.Second) }
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)
	if row := triggerRow(t, env.st, work, "judgment", j.JudgmentID); row.State != store.TriggerStateCompleted {
		t.Fatalf("对账不得重开 completed 的 judgment 触发: %+v", row)
	}
	// 人工 retry：新 kind=retry 的触发可登记并推进；R8 接受边界——不投影旧 judgment。
	wakeBody, err := protocol.EncodePayload(protocol.WakePayload{
		Work: work, Trigger: protocol.Trigger{Kind: "retry", Item: item},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.srv.wake(ctx, wakeBody, testCaller(work, spv2.AgentRef("agent-r"))); err != nil {
		t.Fatalf("人工 retry 应可登记: %v", err)
	}
	retryWake := waitReconcileResume(t, env)
	if retryWake.Trigger.Kind != "retry" {
		t.Fatalf("人工 retry 应唤醒 retry 触发: %+v", retryWake)
	}
	retryOpen, err := reconcileStepOpen(t, env, work, "retry", item)
	if err != nil || !retryOpen.Claimed {
		t.Fatalf("人工 retry 后新步应可认领: %+v err=%v", retryOpen, err)
	}
	if retryOpen.Judgment != nil {
		t.Fatalf("R8 已接受边界：retry 新 kind 不投影旧 judgment，实际 %+v", retryOpen.Judgment)
	}
	if retryOpen.Context != nil && retryOpen.Context.Judgment != nil {
		t.Fatalf("R8 边界：retry 的上下文也不投影旧 judgment")
	}
	if got := judgmentRawSnapshot(t, env.st, work, j.JudgmentID); got != rawOld {
		t.Fatalf("旧判断行应只留审计且不可变")
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("retry 不得追加或覆盖判断: %d", n)
	}
	assertNoBusinessCalls(t, env)
}

// R9/F13：stalled work 仍照常写判断与 pending 触发，但零自动 resume（含规则 c 重派）；
// 在途计数不被清；人工 retry 触发可照常登记（后续由人工重试推进）。
func TestStalledWorkWritesJudgmentButDoesNotAutoWake(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-judge-stalled"
	item := seedReconcileWork(t, env, work)
	ctx := context.Background()
	rp := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}
	callID, err := env.st.CreateCallWithOptions(ctx, work, "shell", "run", store.CallModeOnce, false, 0, 1000,
		store.CallOptions{Wake: store.CallWakeBatch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doReport(t, rp, work, callID, spv2.ServiceRef("shell"), acceptedReport("r-stalled", 1)); err != nil {
		t.Fatal(err)
	}
	drainResumes(env)
	if err := env.st.UpdateStatus(ctx, work, spv2.WorkStalled); err != nil {
		t.Fatalf("置 stalled: %v", err)
	}

	env.srv.nowFn = func() time.Time { return time.Now().Add(2 * time.Second) }
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)

	j, found, err := env.st.LatestJudgmentForCall(ctx, work, callID)
	if err != nil || !found || j.Kind != store.JudgmentKindWaitExpired {
		t.Fatalf("stalled work 仍应写 wait_expired 判断: %+v found=%v err=%v", j, found, err)
	}
	if row := triggerRow(t, env.st, work, "judgment", j.JudgmentID); row.State != store.TriggerStatePending {
		t.Fatalf("stalled work 仍应有 pending judgment 触发: %+v", row)
	}
	if n, err := env.st.CountInFlightCalls(ctx, work); err != nil || n != 1 {
		t.Fatalf("stalled 判断不得清在途计数: n=%d err=%v", n, err)
	}
	if _, exec, phase, _ := callState(t, env.st, callID); exec != store.CallExecRunning || phase != "" {
		t.Fatalf("stalled 判断不得把 calls 压成终态: (%s,%s)", exec, phase)
	}
	// 规则 c 周期重派也不得自动唤醒 stalled work。
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("重复对账不得新增判断: %d", n)
	}
	// 边界：stalled 不自动唤醒，但人工发起新的 retry 触发仍可登记并推进下一步。
	wakeBody, err := protocol.EncodePayload(protocol.WakePayload{
		Work: work, Trigger: protocol.Trigger{Kind: "retry", Item: item},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := env.srv.wake(ctx, wakeBody, testCaller(work, spv2.AgentRef("agent-r")))
	if err != nil {
		t.Fatalf("人工 retry 应可登记: %v", err)
	}
	if wr, ok := out.(protocol.WakeResult); !ok || !wr.Pending {
		t.Fatalf("人工 retry 回执应 pending: %+v", out)
	}
	retryWake := waitReconcileResume(t, env)
	if retryWake.Trigger.Kind != "retry" || retryWake.Trigger.Item != item {
		t.Fatalf("人工 retry 应发 resume(retry): %+v", retryWake)
	}
	retryOpen, err := reconcileStepOpen(t, env, work, "retry", item)
	if err != nil || !retryOpen.Claimed || retryOpen.Phase != "reason" {
		t.Fatalf("人工 retry 后应可认领新一步: %+v err=%v", retryOpen, err)
	}
	assertNoBusinessCalls(t, env)
}

// F15 正向闭环：判断已产出并经 judgment 触发走完终稿交付（delivery sent / work done）后，
// 工具迟到真实 signed_verified 终态补报经 strict 真身份＋有效签入账：账本回执一条、
// 工具结果消息一条、终稿交付一次；旧判断不变，新判断 revises_id 指旧且 basis 标 signed_verified；
// 不新建 judgment/report 触发，不产生二次交付或重复终稿。
func TestF15LateSignedReportRevisesJudgmentAfterFinalDelivery(t *testing.T) {
	const work = "w-f15-late"
	env, fx := t9Fresh(t, t9ModeStrict, work, "shell", "frontend")
	ctx := context.Background()

	callID, err := env.st.CreateCall(ctx, work, "shell", "run", store.CallModeOnce, false, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetCallState(ctx, callID, store.CallObserveWaiting, store.CallExecRunning, "", "dispatched"); err != nil {
		t.Fatal(err)
	}
	// 先把判断走到终稿交付：judgment 触发认领 → final（交付 pending）→ trigger_complete（sent/done）。
	initial, err := env.st.AppendJudgmentWithTrigger(ctx, waitExpiredJudgmentInput(
		store.CallRow{ID: callID, Work: work, Service: "shell", Action: "run"},
		"exec_timeout", judgmentPolicyExecTimeout, "1000", time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC()))
	if err != nil {
		t.Fatalf("种初始判断: %v", err)
	}
	old := initial.Judgment
	oldRaw := judgmentRawSnapshot(t, env.st, work, old.JudgmentID)
	now := time.Now()
	claim, err := env.st.ClaimTrigger(ctx, work, "judgment", old.JudgmentID, time.Minute, now)
	if err != nil || claim.ClaimID == "" {
		t.Fatalf("judgment 触发应可认领: %+v err=%v", claim, err)
	}
	finalText := "已收到执行未知判断：等待人工核实，不自动重试有副作用操作。"
	deliverPayload, err := protocol.EncodePayload(protocol.DeliverPayload{
		Text: finalText, ConversationID: fx.conv, TaskID: fx.task,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.CommitStepAtomic(ctx, store.StepCommitInput{
		Work: work, TriggerKind: "judgment", TriggerItem: old.JudgmentID, ClaimID: claim.ClaimID,
		ConversationID: fx.conv, TaskID: fx.task, OutcomeKind: "final", Text: finalText,
		DeliverPayload: deliverPayload, Now: now,
	}); err != nil {
		t.Fatalf("judgment 步 final: %v", err)
	}
	if err := env.st.CompleteTrigger(ctx, work, "judgment", old.JudgmentID); err != nil {
		t.Fatalf("judgment 交付收口: %v", err)
	}
	if w, err := env.st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("终稿交付收口后 work 应 done: %+v err=%v", w, err)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM deliveries WHERE work = ? AND state = 'sent'`, work); n != 1 {
		t.Fatalf("终稿交付应恰一条且已发送: %d", n)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'assistant'`, work); n != 1 {
		t.Fatalf("终稿 assistant 消息应恰一条: %d", n)
	}

	// 工具迟到真实已签终态补报：strict 真连接 + shell 本人有效签。
	conn := env.conn(t, "shell")
	p := protocol.AsyncResultPayload{
		ItemID: "late-item-1", Phase: "done", Text: "迟到真实终态：命令已完成。", Final: true,
		ReportID: "r-late-signed", ReportSeq: 1,
	}
	receipt, err := admSendResult(t, env, conn, t9Fixture{work: work, call: callID}, "shell", reportsig.RoleOwnerTool, p)
	if err != nil {
		t.Fatalf("迟到已签 report_result 应正常入账: %v", err)
	}
	if receipt.Status != "recorded" || !receipt.Ledgered {
		t.Fatalf("迟到已签回执应 recorded/ledgered: %+v", receipt)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND call_id = ?`, work, callID); n != 1 {
		t.Fatalf("账本应恰一条已签回执: %d", n)
	}
	var provenance string
	if err := env.st.DB().QueryRow(`SELECT provenance FROM report_receipts WHERE work = ? AND report_id = ?`, work, "r-late-signed").Scan(&provenance); err != nil || provenance != store.ProvenanceSignedVerified {
		t.Fatalf("回执应落 signed_verified: %q err=%v", provenance, err)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 1 {
		t.Fatalf("工具结果消息应恰一条: %d", n)
	}
	if observe, exec, phase, resultRef := callState(t, env.st, callID); observe != store.CallObserveClosed || exec != store.CallExecDone || phase != store.CallPhaseDone || resultRef != receipt.ItemID {
		t.Fatalf("calls 应按真实报告推进: (%s,%s,%s,%s)", observe, exec, phase, resultRef)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM deliveries WHERE work = ?`, work); n != 1 {
		t.Fatalf("迟到补报不得产生第二份交付: %d", n)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'assistant'`, work); n != 1 {
		t.Fatalf("迟到补报不得产生第二份终稿: %d", n)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 2 {
		t.Fatalf("应恰两条判断（旧＋修订）: %d", n)
	}
	if got := judgmentRawSnapshot(t, env.st, work, old.JudgmentID); got != oldRaw {
		t.Fatalf("旧判断行必须原样不变:\n旧: %s\n今: %s", oldRaw, got)
	}
	latest, found, err := env.st.LatestJudgmentForCall(ctx, work, callID)
	if err != nil || !found {
		t.Fatalf("读修订判断: found=%v err=%v", found, err)
	}
	if latest.JudgmentID == old.JudgmentID || latest.RevisesID != old.JudgmentID || latest.Kind != old.Kind {
		t.Fatalf("新判断应 revises_id 指旧判断并保持类别: %+v", latest)
	}
	items, err := store.ParseJudgmentBasis(latest.BasisJSON)
	if err != nil {
		t.Fatal(err)
	}
	var signedRef, priorRef string
	for _, it := range items {
		switch it.Category {
		case store.JudgmentBasisSignedVerified:
			signedRef = it.Ref
		case store.JudgmentBasisPriorJudgment:
			priorRef = it.Ref
		}
	}
	if signedRef != "shell/r-late-signed" || priorRef != old.JudgmentID {
		t.Fatalf("修订依据应引用 signed_verified 回执并指回旧判断: signed=%q prior=%q basis=%s", signedRef, priorRef, latest.BasisJSON)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind = 'judgment'`, work); n != 1 {
		t.Fatalf("修订不得登记新的 judgment 触发: %d", n)
	}
	if n := countRowsSQL(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind = 'report'`, work); n != 0 {
		t.Fatalf("终态 work 的迟到补报不得新建 report 触发: %d", n)
	}
	if w, err := env.st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("终态 work 不得被迟到补报/修订唤醒或改写: %+v err=%v", w, err)
	}
}

// 过期扫描与写入之间，真实受理或终报可以先到。不能让旧扫描回退状态或再次唤醒。
func TestReconcileYieldsToNewEvidence(t *testing.T) {
	env := startReportEnv(t, "agent")
	s, st, ctx := env.srv, env.st, t.Context()
	const work = "reconcile"
	seedReportWork(t, st, work, "agent")
	ensureStoreV2Work(t, st, work, "agent")
	id, err := st.CreateCallWithOptions(ctx, work, "lookup", "run", store.CallModeOnce, true, 0, 1000, store.CallOptions{Wake: store.CallWakeBatch})
	if err != nil {
		t.Fatal(err)
	}
	send := func(p protocol.AsyncResultPayload) {
		t.Helper()
		if r, err := doReport(t, env, work, id, spv2.ServiceRef("lookup"), p); err != nil || !r.Ledgered {
			t.Fatalf("回执未入账 %+v %v", r, err)
		}
	}
	backdateCreated(t, st, id, time.Hour)
	before := mustCallRow(t, st, id)
	send(acceptedReport("accept", 1))
	err = st.SetCallState(ctx, before.ID, store.CallObserveNotWaiting, store.CallExecUnknown, "", store.CallReasonDispatchUnconfirmed)
	if !errors.Is(err, store.ErrCallConflict) || mustCallRow(t, st, id).Exec != store.CallExecRunning {
		t.Fatalf("到期扫描应让位给新受理，得到 %v", err)
	}
	if err := st.MergeOwnerState(ctx, mustCallRow(t, st, id), store.CallObserveNotWaiting, store.CallExecUnknown, "", ""); err != nil {
		t.Fatal(err)
	}
	unknown := mustCallRow(t, st, id)
	if err := st.MergeOwnerState(ctx, unknown, store.CallObserveNotWaiting, store.CallExecUnknown, store.CallPhaseOrphaned, "orphaned"); err != nil {
		t.Fatal(err)
	}
	orphan := mustCallRow(t, st, id)
	s.mergeOwnerExec(ctx, unknown, protocol.OwnerExecUnknown, nil)
	send(doneReport("done", 2))
	s.mergeOrphan(ctx, orphan, nil)
	if row := mustCallRow(t, st, id); row.Exec != store.CallExecDone || row.ResultRef == "" {
		t.Fatalf("终报没有保留 %+v", row)
	}
	if _, found, err := st.LatestJudgmentForCall(ctx, work, id); err != nil || found {
		t.Fatalf("过期状态不应产生新判断 found=%v err=%v", found, err)
	}
	if n := countRowsSQL(t, st, "SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind='judgment'", work); n != 0 {
		t.Fatalf("登记了 %d 个过期触发", n)
	}
}

func TestLateAcceptanceClearsUnknownObservation(t *testing.T) {
	for _, reason := range []string{store.CallPhaseOrphaned, store.CallReasonDispatchUnconfirmed} {
		t.Run(reason, func(t *testing.T) {
			env := startReportEnv(t, "agent")
			s, st, ctx := env.srv, env.st, t.Context()
			seedReportWork(t, st, "late", "agent")
			ensureStoreV2Work(t, st, "late", "agent")
			id, err := st.CreateCallWithOptions(ctx, "late", "worker", "run", store.CallModeOnce, true, 0, 1000, store.CallOptions{Wake: store.CallWakeBatch})
			if err != nil {
				t.Fatal(err)
			}
			send := func(p protocol.AsyncResultPayload) {
				t.Helper()
				got, err := doReport(t, env, "late", id, spv2.ServiceRef("worker"), p)
				if err != nil || !got.Ledgered {
					t.Fatalf("报告未入账 %+v %v", got, err)
				}
			}
			p := acceptedReport("late", 1)
			if reason == store.CallPhaseOrphaned {
				send(acceptedReport("early", 1))
				s.SetOwnerClient(&fakeOwner{statusRecovery: true})
				p.Phase, p.ReportSeq = "approved", 2
			} else {
				backdateCreated(t, st, id, time.Hour)
			}
			s.reconcileCallsTo(ctx, nil)
			if prior := mustCallRow(t, st, id); prior.Exec != store.CallExecUnknown || prior.Reason != reason {
				t.Fatalf("前置状态 %s/%s/%s", prior.Exec, prior.Phase, prior.Reason)
			}
			priorJudgment, found, err := st.LatestJudgmentForCall(ctx, "late", id)
			if err != nil || !found {
				t.Fatalf("原始判断不存在 %v", err)
			}
			send(p)
			if j, ok, e := st.LatestJudgmentForCall(ctx, "late", id); e != nil || !ok || j.JudgmentID != priorJudgment.JudgmentID {
				t.Error("新受理不能改写历史判断")
			}
			row := mustCallRow(t, st, id)
			if row.Exec != store.CallExecRunning || row.Observe != store.CallObserveWaiting || row.Phase != "" || row.Reason != "" || row.ResultRef != "" {
				t.Errorf("新受理后仍保留过期状态 %s/%s/%s", row.Exec, row.Phase, row.Reason)
			}
			s.SetOwnerClient(&fakeOwner{statusRecovery: false})
			status, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: []string{id}})
			if err != nil || len(status.Items) != 1 || status.Items[0].Exec != store.CallExecRunning || status.Items[0].Phase != "" {
				t.Errorf("只读状态未使用新的受理 %+v %v", status, err)
			}
			send(doneReport("done", p.ReportSeq+1))
			if final := mustCallRow(t, st, id); final.Exec != store.CallExecDone || final.ResultRef == "" {
				t.Fatal("真实终报未归档")
			}
		})
	}
}
