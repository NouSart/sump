package session

// outcome=failed（模型失败收口）经 step_commit 共享实现的测试：形状校验（failed.text
// 必填、与其它 outcome 互斥）、存活认领落 reasoning + 收口 + work stalled、同 claim
// 重放幂等、迟到旧认领被围栏拒绝且零副作用、work 已终态 conflict。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// TestStepCommitFailedOutcomeValidationAndStall failed 形状非法 → invalid_argument 零副作用；
// 合法 failed → 失败原文落 reasoning（meta.step_failed=true）、触发 completed 释放租约、
// work 置 stalled、不建交付意图；同 claim 重放不再写第二条。
func TestStepCommitFailedOutcomeValidationAndStall(t *testing.T) {
	const workID = "w-step-failed-live"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	msgBefore := stepCount(t, st, `SELECT COUNT(*) FROM messages`)
	for name, oc := range map[string]protocol.StepOutcome{
		"failed.text 为空":     {Failed: &protocol.StepFailed{Text: "  "}},
		"failed 与 parked 并存": {Parked: &protocol.StepParked{Reason: "empty_response"}, Failed: &protocol.StepFailed{Text: "失败"}},
		"failed 与 final 并存":  {Final: &protocol.StepFinal{Text: "答复"}, Failed: &protocol.StepFailed{Text: "失败"}},
	} {
		_, err := callStepCommit(t, s, protocol.StepCommitRequest{Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID, Outcome: oc})
		if !spv2.IsCode(err, spv2.CodeInvalidArgument) {
			t.Fatalf("%s 应 invalid_argument，实际: %v", name, err)
		}
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages`); n != msgBefore {
		t.Fatalf("形状非法的 failed 不得写消息: %d → %d", msgBefore, n)
	}
	if state, _, _ := st.GetTriggerState(context.Background(), workID, "user", item); state != store.TriggerStateRunning {
		t.Fatalf("形状非法不得改触发状态: %q", state)
	}
	if claim, lease, _ := st.TriggerLease(context.Background(), workID, "user", item); claim != open.ClaimID || lease == "" {
		t.Fatalf("形状非法不得动认领围栏: claim=%q lease=%q", claim, lease)
	}
	if w, _ := st.GetWork(context.Background(), workID); w.Status != spv2.WorkRunning {
		t.Fatalf("形状非法不得改 work 状态: %q", w.Status)
	}

	const failText = "（本轮推理失败）\n模型接口炸了"
	commit := protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Failed: &protocol.StepFailed{Text: failText}},
	}
	if _, err := callStepCommit(t, s, commit); err != nil {
		t.Fatalf("合法 failed 提交失败: %v", err)
	}
	w, err := st.GetWork(context.Background(), workID)
	if err != nil || w.Status != spv2.WorkStalled {
		t.Fatalf("failed 后 work 应 stalled: %q err=%v", w.Status, err)
	}
	if state, _, _ := st.GetTriggerState(context.Background(), workID, "user", item); state != store.TriggerStateCompleted {
		t.Fatalf("failed 后触发应 completed: %q", state)
	}
	if claim, lease, _ := st.TriggerLease(context.Background(), workID, "user", item); claim != open.ClaimID || lease != "" {
		t.Fatalf("failed 后应释放租约并保留 claim_id: claim=%q lease=%q", claim, lease)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND role = 'assistant' AND kind = 'reasoning' AND content = ?`, workID, failText); n != 1 {
		t.Fatalf("失败原文应落 reasoning 恰好一条: %d", n)
	}
	var meta string
	if err := st.DB().QueryRow(`SELECT meta FROM messages WHERE work_id = ? AND content = ?`, workID, failText).Scan(&meta); err != nil || !strings.Contains(meta, `"step_failed":true`) {
		t.Fatalf("失败原文 meta 应带 step_failed=true: %q err=%v", meta, err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM deliveries WHERE work = ?`, workID); n != 0 {
		t.Fatalf("failed 不得建交付意图: %d", n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM calls WHERE work = ?`, workID); n != 0 {
		t.Fatalf("failed 不得开账: %d", n)
	}

	// 同 claim 重放：幂等成功，不重复写失败原文、不改状态。
	msgs := stepCount(t, st, `SELECT COUNT(*) FROM messages`)
	if _, err := callStepCommit(t, s, commit); err != nil {
		t.Fatalf("failed 同 claim 重放应幂等成功: %v", err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages`); n != msgs {
		t.Fatalf("failed 重放不得重复写消息: %d → %d", msgs, n)
	}
	if w, _ := st.GetWork(context.Background(), workID); w.Status != spv2.WorkStalled {
		t.Fatalf("重放后 work 应仍为 stalled: %q", w.Status)
	}
}

// TestStepCommitStaleFailedConflictZeroSideEffects 旧认领租约过期并被新认领重派后，
// 迟到的 failed 提交回 conflict 且零副作用：活 work 仍 running、不写失败原文、触发围栏
// 仍是新 claim；新认领自己的 failed 才能把 work 置 stalled。
func TestStepCommitStaleFailedConflictZeroSideEffects(t *testing.T) {
	const workID = "w-step-failed-stale"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	first, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(`UPDATE trigger_states SET lease_until=? WHERE work=? AND trigger_kind='user' AND trigger_item=?`, past, workID, item); err != nil {
		t.Fatal(err)
	}
	second, err := callStepOpen(t, s, req)
	if err != nil || !second.Claimed || second.ClaimID == first.ClaimID {
		t.Fatalf("租约过期后应可被新认领重派: %+v err=%v", second, err)
	}
	msgsBefore := stepCount(t, st, `SELECT COUNT(*) FROM messages`)
	stale := protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: first.ClaimID,
		Outcome: protocol.StepOutcome{Failed: &protocol.StepFailed{Text: "旧认领迟到的失败原文"}},
	}
	if _, err := callStepCommit(t, s, stale); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("旧认领迟到的 failed 应 conflict，实际: %v", err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages`); n != msgsBefore {
		t.Fatalf("被拒的迟到 failed 不得写消息: %d → %d", msgsBefore, n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND content LIKE '%旧认领迟到%'`, workID); n != 0 {
		t.Fatalf("被拒的迟到失败原文不得落账: %d", n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM deliveries WHERE work = ?`, workID); n != 0 {
		t.Fatalf("被拒的迟到 failed 不得建交付: %d", n)
	}
	if w, _ := st.GetWork(context.Background(), workID); w.Status != spv2.WorkRunning {
		t.Fatalf("活 work 不得被迟到的 stalled 误拍: %q", w.Status)
	}
	if state, _, _ := st.GetTriggerState(context.Background(), workID, "user", item); state != store.TriggerStateRunning {
		t.Fatalf("被拒的迟到 failed 不得改触发状态: %q", state)
	}
	if claim, lease, _ := st.TriggerLease(context.Background(), workID, "user", item); claim != second.ClaimID || lease == "" {
		t.Fatalf("触发围栏应仍是新认领: claim=%q lease=%q", claim, lease)
	}

	// 新认领自己提交 failed：围栏通过，正常落 stalled。
	fresh := stale
	fresh.ClaimID = second.ClaimID
	fresh.Outcome = protocol.StepOutcome{Failed: &protocol.StepFailed{Text: "新认领的失败原文"}}
	if _, err := callStepCommit(t, s, fresh); err != nil {
		t.Fatalf("新认领的 failed 应成功: %v", err)
	}
	if w, _ := st.GetWork(context.Background(), workID); w.Status != spv2.WorkStalled {
		t.Fatalf("新认领 failed 后 work 应 stalled: %q", w.Status)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND content = ?`, workID, "新认领的失败原文"); n != 1 {
		t.Fatalf("新认领失败原文应落账一条: %d", n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND content LIKE '%旧认领迟到%'`, workID); n != 0 {
		t.Fatalf("被拒的迟到失败原文仍不得落账: %d", n)
	}
}

// TestStepCommitFailedOnTerminalWork conflict 零副作用：work 已终态时即使 claim 存活，
// failed 也被拒绝——不写失败原文、不收口触发、不改 work 状态。
func TestStepCommitFailedOnTerminalWork(t *testing.T) {
	const workID = "w-step-failed-terminal"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateStatus(context.Background(), workID, spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	msgsBefore := stepCount(t, st, `SELECT COUNT(*) FROM messages`)
	_, err = callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Failed: &protocol.StepFailed{Text: "终态 work 的失败原文"}},
	})
	if !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("work 已终态时 failed 应 conflict，实际: %v", err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages`); n != msgsBefore {
		t.Fatalf("被拒的 failed 不得写消息: %d → %d", msgsBefore, n)
	}
	if state, _, _ := st.GetTriggerState(context.Background(), workID, "user", item); state != store.TriggerStateRunning {
		t.Fatalf("被拒的 failed 不得收口触发: %q", state)
	}
	if w, _ := st.GetWork(context.Background(), workID); w.Status != spv2.WorkDone {
		t.Fatalf("被拒的 failed 不得改 work 状态: %q", w.Status)
	}
}
