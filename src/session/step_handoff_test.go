package session

// work 级认领互斥 / 完成交接 drain / 同事务收口的 session 级行为测试（真服务骨架 +
// 真 SQLite + 设置中心替身 + 假 agent 捕获 resume）：
//   - 跨 trigger 的 step_open 在他人活认领 / 待确认交付 / 终态 work 下 conflict 零改写；
//     自己的 completing 触发 deliver 重认领放行；交付收口后 work 同事务 done。
//   - calls / parked 提交成功后按 (created_at, kind, item) 唤醒最早 pending；忙碌时被挡的
//     pending 触发在持有者完成后被交接唤醒（不丢唤醒）；stalled 不自动唤醒，人工 retry
//     不必等租约过期，retry 完成后再交接更早的 pending。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// seedHandoffWork 建一个已挂任务的 work（agent = reasoner，与 callStepOpen/Commit 的
// 调用身份一致；reportEnv 的假 agent 也叫 reasoner，能捕获 drain 发出的 resume）。
func seedHandoffWork(t *testing.T, env *reportEnv, work string) {
	t.Helper()
	seedReportWork(t, env.st, work, "reasoner")
	task, err := env.st.OpenTask("conv-"+work, "交接任务")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.LinkWorkTask(context.Background(), work, task.ID); err != nil {
		t.Fatal(err)
	}
}

// TestStepCommitClosureAndWorkMutexOverService：经真服务走一遍 max 路径——final 后
// completing/pending 交付挡住其他触发；deliver 重认领放行；trigger_complete 同事务把
// delivery=sent、触发=completed、work=done 一起落定，之后任何触发都不再被认领。
func TestStepCommitClosureAndWorkMutexOverService(t *testing.T) {
	env := startReportEnv(t, "reasoner")
	const work = "w-wire-mutex"
	seedHandoffWork(t, env, work)
	ctx := context.Background()
	msg1 := insertContextBaseMessage(t, env.st, work, "", "user", "user", "第一条", "", 1)
	msg2 := insertContextBaseMessage(t, env.st, work, "", "user", "user", "第二条", "", 2)

	req := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: msg1}}
	open, err := callStepOpen(t, env.srv, req)
	if err != nil || !open.Claimed {
		t.Fatalf("首个认领应成功: %+v err=%v", open, err)
	}
	resp, err := callStepCommit(t, env.srv, protocol.StepCommitRequest{
		Work: work, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{
			Text: "最终答复", Judgement: &protocol.StepJudgement{Status: "done"},
		}},
	})
	if err != nil || resp.Deliver == nil {
		t.Fatalf("final 应落账并给交付意图: %+v err=%v", resp, err)
	}
	// completing + pending 交付：另一触发的 step_open conflict、不建行、不动围栏。
	req2 := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: msg2}}
	if _, err := callStepOpen(t, env.srv, req2); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("交付未收口时其他触发 step_open 应 conflict，实际: %v", err)
	}
	if n := stepCount(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_item=?`, work, msg2); n != 0 {
		t.Fatalf("被拒认领不得建第二触发行: %d", n)
	}
	if claim, lease, err := env.st.TriggerLease(ctx, work, "user", msg1); err != nil || claim != open.ClaimID || lease != "" {
		t.Fatalf("被拒认领不得改写既有触发围栏: claim=%q lease=%q err=%v", claim, lease, err)
	}

	// 自己触发 deliver 阶段重认领放行（同一 deliver_id），期间其他触发仍被挡。
	again, err := callStepOpen(t, env.srv, req)
	if err != nil || !again.Claimed || again.Phase != "deliver" || again.Deliver == nil || again.Deliver.DeliverID != resp.Deliver.DeliverID {
		t.Fatalf("deliver 重认领应放行并带同一交付意图: %+v err=%v", again, err)
	}
	if _, err := callStepOpen(t, env.srv, req2); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("deliver 重认领持有活租约期间其他触发仍应 conflict，实际: %v", err)
	}

	// 交付收口：sent + 触发 completed + work→done 同事务。
	if _, err := callTriggerComplete(t, env.srv, protocol.TriggerCompletePayload{Work: work, Trigger: req.Trigger}); err != nil {
		t.Fatalf("交付收口失败: %v", err)
	}
	if row, err := env.st.GetDelivery(ctx, work, "user", msg1); err != nil || row.State != store.DeliveryStateSent {
		t.Fatalf("交付行应 sent: %+v err=%v", row, err)
	}
	if state, _, err := env.st.GetTriggerState(ctx, work, "user", msg1); err != nil || state != store.TriggerStateCompleted {
		t.Fatalf("触发应 completed: %q err=%v", state, err)
	}
	if w, err := env.st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("work 应与交付收口同事务 done: %q err=%v", w.Status, err)
	}
	if _, err := callStepOpen(t, env.srv, req2); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("work 终态后 step_open 应 conflict，实际: %v", err)
	}
	assertNoResume(t, env)
}

// TestStepCommitDrainHandsOffEarliestPending：calls / parked 提交成功后交接最早 pending；
// 忙碌时被挡的 pending 触发不丢唤醒；Failed 后 work=stalled 不自动唤醒；人工 retry 的
// 触发可直接认领（Failed 已清租约，不必等租约过期），其完成后再交接更早的 pending。
func TestStepCommitDrainHandsOffEarliestPending(t *testing.T) {
	env := startReportEnv(t, "reasoner")
	const work = "w-wire-drain"
	seedHandoffWork(t, env, work)
	ctx := context.Background()
	now := time.Now()

	mActive := insertContextBaseMessage(t, env.st, work, "", "user", "user", "当前触发", "", 1)
	mReport := insertContextBaseMessage(t, env.st, work, "", "tool", "tool_result", "补报触发", "", 2)
	mUser := insertContextBaseMessage(t, env.st, work, "", "user", "user", "排队触发", "", 3)
	mPark := insertContextBaseMessage(t, env.st, work, "", "assistant", "reasoning", "更晚的 continue 触发", "", 4)
	mRetry := insertContextBaseMessage(t, env.st, work, "", "user", "user", "人工重试", "", 5)

	// 三个排队中的 pending：report/mReport（最早）→ user/mUser → continue/mPark（最晚）。
	if _, err := env.st.EnsureTriggerPending(ctx, work, "continue", mPark, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.EnsureTriggerPending(ctx, work, "user", mUser, now.Add(1*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.EnsureTriggerPending(ctx, work, "report", mReport, now); err != nil {
		t.Fatal(err)
	}

	// 当前触发认领为 running（活租约）。
	reqActive := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: mActive}}
	active, err := callStepOpen(t, env.srv, reqActive)
	if err != nil || !active.Claimed {
		t.Fatalf("当前触发认领失败: %+v err=%v", active, err)
	}
	// 忙碌期间来了 pending 最早触发的 step_open：conflict 零改写（这次唤醒没能推进）。
	reqReport := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "report", Item: mReport}}
	if _, err := callStepOpen(t, env.srv, reqReport); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("他人持有活认领时 step_open 应 conflict，实际: %v", err)
	}
	if state, _, err := env.st.GetTriggerState(ctx, work, "report", mReport); err != nil || state != store.TriggerStatePending {
		t.Fatalf("被挡的 pending 触发应原样保留: %q err=%v", state, err)
	}

	// 当前触发提交 calls 成功清租约 → 交接唤醒最早的 pending：report/mReport。
	if _, err := callStepCommit(t, env.srv, protocol.StepCommitRequest{
		Work: work, Trigger: reqActive.Trigger, ClaimID: active.ClaimID,
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{
			ToolCalls: []protocol.LLMToolCall{{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"echo hi"}`}},
		}},
	}); err != nil {
		t.Fatalf("calls 提交失败: %v", err)
	}
	got := waitResume(t, env)
	if got.Work != work || got.Trigger.Kind != "report" || got.Trigger.Item != mReport || got.Phase != "reason" {
		t.Fatalf("calls 完成后应交接最早的 pending（report/mReport）: %+v", got)
	}
	assertNoResume(t, env)

	// 被交接的 report 触发被认领并 parked（带判定，不登记催办）→ 交接下一个 user/mUser。
	openReport, err := callStepOpen(t, env.srv, reqReport)
	if err != nil || !openReport.Claimed {
		t.Fatalf("被交接的 report 触发应可认领: %+v err=%v", openReport, err)
	}
	if _, err := callStepCommit(t, env.srv, protocol.StepCommitRequest{
		Work: work, Trigger: reqReport.Trigger, ClaimID: openReport.ClaimID,
		Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{
			Text: "阶段结果", Reason: "empty_response", Judgement: &protocol.StepJudgement{Status: "continue"},
		}},
	}); err != nil {
		t.Fatalf("parked 提交失败: %v", err)
	}
	got = waitResume(t, env)
	if got.Work != work || got.Trigger.Kind != "user" || got.Trigger.Item != mUser {
		t.Fatalf("parked 完成后应交接下一个 pending（user/mUser）: %+v", got)
	}

	// user/mUser 认领后提交 Failed：触发 completed、work→stalled、清租约；stalled 不自动
	// 唤醒剩余 pending（continue/mPark 仍 pending、没有新的 resume）。
	reqUser := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: mUser}}
	openUser, err := callStepOpen(t, env.srv, reqUser)
	if err != nil || !openUser.Claimed {
		t.Fatalf("user 触发应可认领: %+v err=%v", openUser, err)
	}
	if _, err := callStepCommit(t, env.srv, protocol.StepCommitRequest{
		Work: work, Trigger: reqUser.Trigger, ClaimID: openUser.ClaimID,
		Outcome: protocol.StepOutcome{Failed: &protocol.StepFailed{Text: "（本轮推理失败）\n模型接口炸了"}},
	}); err != nil {
		t.Fatalf("failed 提交失败: %v", err)
	}
	if w, err := env.st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkStalled {
		t.Fatalf("failed 后 work 应 stalled: %q err=%v", w.Status, err)
	}
	if claim, lease, err := env.st.TriggerLease(ctx, work, "user", mUser); err != nil || lease != "" || claim != openUser.ClaimID {
		t.Fatalf("failed 后应清租约保留 claim_id: claim=%q lease=%q err=%v", claim, lease, err)
	}
	if state, _, err := env.st.GetTriggerState(ctx, work, "continue", mPark); err != nil || state != store.TriggerStatePending {
		t.Fatalf("stalled 时剩余 pending 应保留: %q err=%v", state, err)
	}
	assertNoResume(t, env)

	// 人工 retry：wake 一个 retry 触发（新消息条目作 item）并通知 agent；它可直接认领，
	// 不必等任何租约过期（Failed 已清租约）。完成后再交接更早的 pending continue/mPark。
	if res, err := callWakeAs(t, env.srv, protocol.WakePayload{
		Work: work, Trigger: protocol.Trigger{Kind: "retry", Item: mRetry},
	}, testCaller(work, spv2.AgentRef("reasoner"))); err != nil || !res.Pending {
		t.Fatalf("人工 retry 的 wake 应持久化 pending=true: %+v err=%v", res, err)
	}
	got = waitResume(t, env)
	if got.Work != work || got.Trigger.Kind != "retry" || got.Trigger.Item != mRetry {
		t.Fatalf("retry wake 应通知 agent 新触发: %+v", got)
	}
	reqRetry := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "retry", Item: mRetry}}
	openRetry, err := callStepOpen(t, env.srv, reqRetry)
	if err != nil || !openRetry.Claimed {
		t.Fatalf("人工 retry 触发应可直接认领（不必等租约过期）: %+v err=%v", openRetry, err)
	}
	if _, err := callStepCommit(t, env.srv, protocol.StepCommitRequest{
		Work: work, Trigger: reqRetry.Trigger, ClaimID: openRetry.ClaimID,
		Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{
			Text: "重试后继续", Reason: "empty_response", Judgement: &protocol.StepJudgement{Status: "continue"},
		}},
	}); err != nil {
		t.Fatalf("retry 触发 parked 提交失败: %v", err)
	}
	got = waitResume(t, env)
	if got.Work != work || got.Trigger.Kind != "continue" || got.Trigger.Item != mPark {
		t.Fatalf("retry 步完成后应交接更早的 pending（continue/mPark）: %+v", got)
	}
	assertNoResume(t, env)
}
