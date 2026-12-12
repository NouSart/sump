package store

// 交付收口与未受理调用列举（M2 S1c-1）的 store 层测试：
// CompleteTrigger 对 completing 的收口（交付行 sent + 触发 completed，单事务、幂等）、
// 其它状态行为不变；UnacceptedStepCalls 只返回该触发 exec=created 的调用且 input 原样。

import (
	"bytes"
	"context"
	"errors"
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
