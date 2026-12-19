package store

// 交付收口与未受理调用列举（M2 S1c-1）的 store 层测试：
// CompleteTrigger 对 completing 的收口（交付行 sent + 触发 completed，单事务、幂等）、
// 其它状态行为不变；UnacceptedStepCalls 只返回该触发 exec=created 的调用且 input 原样。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// commitFinalForDelivery 建一个 completing 触发（final 非静默），返回 deliver_id。
func commitFinalForDelivery(t *testing.T, st *Store, work, item, conv, task string) string {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, task, now.Add(time.Second))
	in.OutcomeKind = "final"
	in.Text = "最终答复"
	in.DeliverPayload = []byte("payload-bytes")
	out, err := st.CommitStepAtomic(ctx, in)
	if err != nil {
		t.Fatalf("final 提交失败: %v", err)
	}
	return out.DeliverID
}

// TestCompleteTriggerDelivery completing 的触发经 CompleteTrigger 收口：
// 交付行标 sent、触发 completed、租约释放；重复收口幂等且不重复建行。
func TestCompleteTriggerDelivery(t *testing.T) {
	const work = "w-dlv-done"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	deliverID := commitFinalForDelivery(t, st, work, item, conv, task)

	if err := st.CompleteTrigger(ctx, work, "user", item); err != nil {
		t.Fatalf("completing 收口失败: %v", err)
	}
	state, _, err := st.GetTriggerState(ctx, work, "user", item)
	if err != nil || state != TriggerStateCompleted {
		t.Fatalf("收口后触发应 completed: %q err=%v", state, err)
	}
	row, err := st.GetDelivery(ctx, work, "user", item)
	if err != nil || row.DeliverID != deliverID || row.State != DeliveryStateSent {
		t.Fatalf("交付行应标已发送: %+v err=%v", row, err)
	}
	if _, lease, err := st.TriggerLease(ctx, work, "user", item); err != nil || lease != "" {
		t.Fatalf("收口应释放租约: lease=%q err=%v", lease, err)
	}
	// 幂等：重复收口成功，不重复建行、状态不回退。
	if err := st.CompleteTrigger(ctx, work, "user", item); err != nil {
		t.Fatalf("重复收口应幂等成功: %v", err)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("交付行应唯一: %d err=%v", n, err)
	}
}

// TestCompleteTriggerDeliveryConflictPaths 其它状态行为不变：pending / running 仍 conflict；
// completing 但没有交付意图行是显式冲突，不静默收口；冲突路径零副作用。
func TestCompleteTriggerDeliveryConflictPaths(t *testing.T) {
	const work = "w-dlv-conflict"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()

	// pending：conflict（既有行为），状态不动。
	if _, err := st.EnsureTriggerPending(ctx, work, "user", item, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteTrigger(ctx, work, "user", item); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("pending 收口应 conflict: %v", err)
	}
	if state, _, err := st.GetTriggerState(ctx, work, "user", item); err != nil || state != TriggerStatePending {
		t.Fatalf("被拒收口不得改状态: %q err=%v", state, err)
	}

	// running（活租约）：conflict（既有行为）。
	if _, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteTrigger(ctx, work, "user", item); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("running 收口应 conflict: %v", err)
	}

	// completing 但没有交付意图行：显式冲突，状态保持 completing。
	if err := st.SetTriggerState(ctx, work, "user", item, TriggerStateCompleting, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteTrigger(ctx, work, "user", item); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("completing 无交付行应 conflict: %v", err)
	}
	if state, _, err := st.GetTriggerState(ctx, work, "user", item); err != nil || state != TriggerStateCompleting {
		t.Fatalf("被拒收口不得改状态: %q err=%v", state, err)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("被拒收口不得造交付行: %d err=%v", n, err)
	}
}

// TestSecondFinalWhileDeliveryPendingConflicts：同一 work 同时至多一份待确认交付——
// 第一份 final 落账（delivery=pending、触发 completing）后，另一触发的 final 提交被
// 围栏拒绝（ErrTriggerConflict）且零副作用；同 claim 重放仍只读返回原 deliver_id；
// 第一份交付收口（sent/completed）后第二份 final 才可落账。
func TestSecondFinalWhileDeliveryPendingConflicts(t *testing.T) {
	const work = "w-dlv-once"
	st, task, conv, firstItem := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	firstClaim, err := st.ClaimTrigger(ctx, work, "user", firstItem, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	firstIn := stepCommitInput(work, firstItem, firstClaim.ClaimID, conv, task, now.Add(time.Second))
	firstIn.OutcomeKind = "final"
	firstIn.Text = "第一份答复"
	firstIn.DeliverPayload = []byte("payload-first")
	firstOut, err := st.CommitStepAtomic(ctx, firstIn)
	if err != nil || firstOut.DeliverID == "" {
		t.Fatalf("第一份 final 应落账: %+v err=%v", firstOut, err)
	}

	const secondItem = "9"
	secondClaim, err := st.ClaimTrigger(ctx, work, "report", secondItem, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := func() (counts map[string]int, secondTrigger string) {
		counts = map[string]int{}
		for _, q := range []struct{ name, query string }{
			{"messages", `SELECT COUNT(*) FROM messages WHERE work_id = ?`},
			{"deliveries", `SELECT COUNT(*) FROM deliveries WHERE work = ?`},
			{"step_calls", `SELECT COUNT(*) FROM step_calls WHERE work = ?`},
			{"report_receipts", `SELECT COUNT(*) FROM report_receipts WHERE work = ?`},
			{"calls", `SELECT COUNT(*) FROM calls WHERE work = ?`},
			{"trigger_states", `SELECT COUNT(*) FROM trigger_states WHERE work = ?`},
		} {
			var n int
			if err := st.DB().QueryRow(q.query, work).Scan(&n); err != nil {
				t.Fatalf("读 %s 计数失败: %v", q.name, err)
			}
			counts[q.name] = n
		}
		var state, claimID, leaseUntil, updatedAt string
		var redispatch int
		if err := st.DB().QueryRow(
			`SELECT state, claim_id, lease_until, updated_at, redispatch_count FROM trigger_states WHERE work = ? AND trigger_kind = 'report' AND trigger_item = ?`,
			work, secondItem).Scan(&state, &claimID, &leaseUntil, &updatedAt, &redispatch); err != nil {
			t.Fatalf("读第二触发整行失败: %v", err)
		}
		return counts, fmt.Sprintf("%s|%s|%s|%s|%d", state, claimID, leaseUntil, updatedAt, redispatch)
	}
	beforeCounts, beforeTrigger := snapshot()
	secondIn := StepCommitInput{
		Work: work, TriggerKind: "report", TriggerItem: secondItem, ClaimID: secondClaim.ClaimID,
		ConversationID: conv, TaskID: task, OutcomeKind: "final", Text: "第二份答复",
		DeliverPayload: []byte("payload-second"), Reasoning: "不该落账的思考", Now: now.Add(time.Second),
	}
	if _, err := st.CommitStepAtomic(ctx, secondIn); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("已有待确认交付时第二份 final 应 ErrTriggerConflict，实际: %v", err)
	}
	afterCounts, afterTrigger := snapshot()
	for name, before := range beforeCounts {
		if afterCounts[name] != before {
			t.Fatalf("被拒的第二份 final 必须零副作用: %s %d→%d（全表 %+v）", name, before, afterCounts[name], afterCounts)
		}
	}
	if afterTrigger != beforeTrigger {
		t.Fatalf("被拒的第二份 final 不得动其触发整行: %s → %s", beforeTrigger, afterTrigger)
	}
	if afterCounts["deliveries"] != 1 || afterCounts["step_calls"] != 0 {
		t.Fatalf("被拒后应仍只有第一份交付、零开账: %+v", afterCounts)
	}
	var rejectedMsg int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id = ? AND (content LIKE ? OR content LIKE ? OR content LIKE ?)`,
		work, "%第二份答复%", "%不该落账的思考%", "%payload-second%").Scan(&rejectedMsg); err != nil || rejectedMsg != 0 {
		t.Fatalf("被拒的第二份 final 的文本 / reasoning 均不得落库: %d err=%v", rejectedMsg, err)
	}
	// 同 claim 重放：只读返回原交付事实，不重复写。
	replay, err := st.CommitStepAtomic(ctx, firstIn)
	if err != nil || !replay.Replayed || replay.DeliverID != firstOut.DeliverID {
		t.Fatalf("同 claim 重放应返回原 deliver_id 且 Replayed: %+v err=%v", replay, err)
	}
	replayCounts, _ := snapshot()
	for name, before := range beforeCounts {
		if replayCounts[name] != before {
			t.Fatalf("同 claim 重放不得新增任何写入: %s %d→%d（%+v）", name, before, replayCounts[name], replayCounts)
		}
	}
	// 静默 final 不建交付意图：不受这道围栏影响，提交成功且交付行仍只有 1 条。
	const silentItem = "10"
	silentClaim, err := st.ClaimTrigger(ctx, work, "continue", silentItem, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	silentIn := StepCommitInput{
		Work: work, TriggerKind: "continue", TriggerItem: silentItem, ClaimID: silentClaim.ClaimID,
		ConversationID: conv, TaskID: task, OutcomeKind: "final", Text: "静默收尾", Silent: true, Now: now.Add(time.Second),
	}
	if out, err := st.CommitStepAtomic(ctx, silentIn); err != nil || out.DeliverID != "" {
		t.Fatalf("静默 final 不应被交付围栏拦住: %+v err=%v", out, err)
	}
	if state, _, err := st.GetTriggerState(ctx, work, "continue", silentItem); err != nil || state != TriggerStateCompleted {
		t.Fatalf("静默 final 应正常收口触发: %q err=%v", state, err)
	}
	// 第一份交付收口后（delivery=sent、触发 completed），第二份 final 才可落账。
	if err := st.CompleteTrigger(ctx, work, "user", firstItem); err != nil {
		t.Fatalf("第一份交付收口失败: %v", err)
	}
	secondOut, err := st.CommitStepAtomic(ctx, secondIn)
	if err != nil || secondOut.DeliverID == "" || secondOut.DeliverID == firstOut.DeliverID {
		t.Fatalf("前一份交付收口后第二份 final 应可落账: %+v err=%v", secondOut, err)
	}
	var deliveriesFinal int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries WHERE work = ?`, work).Scan(&deliveriesFinal); err != nil || deliveriesFinal != 2 {
		t.Fatalf("应有 2 条交付行: %d err=%v", deliveriesFinal, err)
	}
}

// TestUnacceptedStepCalls 只返回该触发「已开账、未受理」（exec=created）的调用，
// 按开账下标排序，input 原样；受理（created→running）后不再出现；别的触发不串进来。
func TestUnacceptedStepCalls(t *testing.T) {
	const work = "w-redispatch"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, task, now.Add(time.Second))
	in.OutcomeKind = "calls"
	in.Calls = []StepCallInput{
		{Service: "shell", Action: "run", Name: "shell__run", Arguments: `{"command":"pwd"}`, Input: []byte("input-0")},
		{Service: "files", Action: "read", Name: "files__read", Arguments: `{"id":"f1"}`, Sync: true, Input: []byte("input-1")},
	}
	out, err := st.CommitStepAtomic(ctx, in)
	if err != nil {
		t.Fatalf("calls 提交失败: %v", err)
	}

	rows, err := st.UnacceptedStepCalls(ctx, work, "user", item)
	if err != nil || len(rows) != 2 {
		t.Fatalf("应列出 2 个未受理调用: %+v err=%v", rows, err)
	}
	for i, r := range rows {
		if r.ID != out.Calls[i].CallID || r.Service != in.Calls[i].Service || r.Action != in.Calls[i].Action ||
			!bytes.Equal(r.Input, in.Calls[i].Input) {
			t.Fatalf("第 %d 项应与开账一致: %+v vs %+v", i, r, in.Calls[i])
		}
	}

	// 受理第一个调用（created→running）：只剩第二个。
	if err := st.SetCallState(ctx, out.Calls[0].CallID, CallObserveWaiting, CallExecRunning, "", ""); err != nil {
		t.Fatal(err)
	}
	rows, err = st.UnacceptedStepCalls(ctx, work, "user", item)
	if err != nil || len(rows) != 1 || rows[0].ID != out.Calls[1].CallID {
		t.Fatalf("受理后应只剩未受理的那个: %+v err=%v", rows, err)
	}

	// 全部终态后：空（created 不能直达终态，先受理再完成，与状态机同口径）。
	if err := st.SetCallState(ctx, out.Calls[1].CallID, CallObserveWaiting, CallExecRunning, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallState(ctx, out.Calls[1].CallID, CallObserveClosed, CallExecDone, CallPhaseDone, ""); err != nil {
		t.Fatal(err)
	}
	rows, err = st.UnacceptedStepCalls(ctx, work, "user", item)
	if err != nil || len(rows) != 0 {
		t.Fatalf("全部终态后应为空: %+v err=%v", rows, err)
	}

	// 别的触发（直接 call_open 开账、无 step_calls 关联）不串进来。
	other, err := st.CreateCall(ctx, work, "shell", "run", CallModeOnce, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = st.UnacceptedStepCalls(ctx, work, "user", item)
	if err != nil || len(rows) != 0 {
		t.Fatalf("无 step_calls 关联的调用不得混入: %+v err=%v（other=%s）", rows, err, other)
	}
}
