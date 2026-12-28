package store

// 账本对账的 store 层测试（M2 S1c-2）：重新打开 / 超时收口的围栏与计数、
// 补报序号读取、redispatch_count 的老库迁移。

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestIdleAfterReport(t *testing.T) {
	for _, phase := range []string{"done", "outcome_unknown"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			st := openTemp(t)
			const work = "w1"
			ensureCallsWork(t, st, work, "owner")
			call := createV2Call(t, st, work, "timer")
			ids, err := st.ListWorkIDsByStatus(ctx, "running")
			if err != nil || len(ids) != 1 || ids[0] != work {
				t.Fatalf("扫描前没有运行中的工作: %v %v", ids, err)
			}
			// 扫描之后、恢复之前收到本批最后一条结果。
			in := recReport("final", recHashA, "timer", "final", call, phase, 1, true)
			in.Report.WakePolicy = CallWakeBatch
			ack, err := st.RecordV2Atomic(ctx, in)
			if err != nil || !ack.NotifyAgent {
				t.Fatalf("回报没有登记唤醒: %+v %v", ack, err)
			}
			if item, err := st.QueueIdleContinuation(ctx, ids[0], time.Now()); err != nil || item != "" {
				t.Fatalf("不应再为回报登记继续执行: %s %v", item, err)
			}
			rows, err := st.ListTriggerStates(ctx)
			if err != nil || len(rows) != 1 || rows[0].TriggerKind != "report" || rows[0].TriggerItem != ack.ItemID {
				t.Fatalf("应只保留回报唤醒: %+v %v", rows, err)
			}
		})
	}
}

func TestIdleClaimOnce(t *testing.T) {
	const work = "idle"
	st, _, _, item := newStepStore(t, work)
	ctx := t.Context()
	now := time.Now()
	type result struct {
		item string
		err  error
	}
	start := make(chan struct{})
	out := make(chan result, 8)
	for range cap(out) {
		go func() {
			<-start
			got, err := st.QueueIdleContinuation(ctx, work, now)
			out <- result{got, err}
		}()
	}
	close(start)
	count := 0
	for range cap(out) {
		r := <-out
		if r.err != nil || (r.item != "" && r.item != item) {
			t.Errorf("意外的续步: %s %v", r.item, r.err)
		}
		if r.item != "" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("只应通知一次，实际 %d", count)
	}
	if err := st.SetTriggerState(ctx, work, "continue", item, TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := st.QueueIdleContinuation(ctx, work, now); err != nil || got != "" {
		t.Fatalf("已处理的消息不应重新唤醒: %s %v", got, err)
	}
}

func TestIdleRespectsNewStatus(t *testing.T) {
	for _, status := range []string{"waiting", "stalled", "done"} {
		t.Run(status, func(t *testing.T) {
			const work = "status"
			st, _, _, _ := newStepStore(t, work)
			ctx := t.Context()
			ids, err := st.ListWorkIDsByStatus(ctx, "running")
			if err != nil || len(ids) != 1 {
				t.Fatalf("初始工作状态错误: %v %v", ids, err)
			}
			if err := st.UpdateStatus(ctx, work, status); err != nil {
				t.Fatal(err)
			}
			if got, err := st.QueueIdleContinuation(ctx, ids[0], time.Now()); err != nil || got != "" {
				t.Fatalf("状态变更后不应唤醒: %s %v", got, err)
			}
			if n := countTable(t, st, `SELECT count(*) FROM trigger_states WHERE work=?`, work); n != 0 {
				t.Fatal("状态变化后仍登记了触发")
			}
		})
	}
}

// TestReopenExpiredTriggerFence running+过期 → pending（计数可选）；
// 活租约 / completed / 不存在一律 conflict 且零副作用。
func TestReopenExpiredTriggerFence(t *testing.T) {
	const work = "w-reopen"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	// 不存在：conflict。
	if _, err := st.ReopenExpiredTrigger(ctx, work, "user", item, now, true); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("无记录应 conflict: %v", err)
	}
	// 活租约：conflict，不改围栏。
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReopenExpiredTrigger(ctx, work, "user", item, now.Add(time.Minute), true); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("活租约应 conflict: %v", err)
	}
	if got, _, err := st.GetTriggerState(ctx, work, "user", item); err != nil || got != TriggerStateRunning {
		t.Fatalf("被拒的重新打开不得改状态: %q err=%v", got, err)
	}
	// 过期：重新打开为 pending，不计数时保持 0，claim_id 保留、租约清空。
	count, err := st.ReopenExpiredTrigger(ctx, work, "user", item, now.Add(4*time.Minute), false)
	if err != nil || count != 0 {
		t.Fatalf("过期重新打开应成功且不计数: count=%d err=%v", count, err)
	}
	state, _, err := st.GetTriggerState(ctx, work, "user", item)
	if err != nil || state != TriggerStatePending {
		t.Fatalf("重新打开后应 pending: %q err=%v", state, err)
	}
	gotClaim, lease, err := st.TriggerLease(ctx, work, "user", item)
	if err != nil || gotClaim != claim.ClaimID || lease != "" {
		t.Fatalf("claim_id 应保留、租约应清空: claim=%q lease=%q err=%v", gotClaim, lease, err)
	}
	// 计数路径：再认领→过期→重新打开（计数），连续两次计数递增。
	for i := 1; i <= 2; i++ {
		if _, err := st.ClaimTrigger(ctx, work, "user", item, time.Minute, now); err != nil {
			t.Fatal(err)
		}
		count, err := st.ReopenExpiredTrigger(ctx, work, "user", item, now.Add(2*time.Minute), true)
		if err != nil || count != i {
			t.Fatalf("第 %d 次补派发计数应为 %d: count=%d err=%v", i, i, count, err)
		}
	}
	rows, err := st.ListTriggerStates(ctx)
	if err != nil || len(rows) != 1 || rows[0].RedispatchCount != 2 || rows[0].State != TriggerStatePending {
		t.Fatalf("ListTriggerStates 应带回计数与状态: %+v err=%v", rows, err)
	}
}

// TestReopenCompletedTrigger completed → pending 且计数 +1；其它状态 conflict。
func TestReopenCompletedTrigger(t *testing.T) {
	const work = "w-reopen-completed"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	if _, err := st.EnsureTriggerPending(ctx, work, "user", item, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReopenCompletedTrigger(ctx, work, "user", item, now); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("pending 应 conflict: %v", err)
	}
	if err := st.SetTriggerState(ctx, work, "user", item, TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	count, err := st.ReopenCompletedTrigger(ctx, work, "user", item, now)
	if err != nil || count != 1 {
		t.Fatalf("completed 重新打开应计数 1: count=%d err=%v", count, err)
	}
	state, _, err := st.GetTriggerState(ctx, work, "user", item)
	if err != nil || state != TriggerStatePending {
		t.Fatalf("重新打开后应 pending: %q err=%v", state, err)
	}
	var completedAt sql.NullString
	if err := st.DB().QueryRow(
		`SELECT completed_at FROM trigger_states WHERE work=? AND trigger_kind='user' AND trigger_item=?`,
		work, item).Scan(&completedAt); err != nil {
		t.Fatal(err)
	}
	if completedAt.Valid && completedAt.String != "" {
		t.Fatalf("重新打开后 completed_at 应清空: %+v", completedAt)
	}
}

// TestCompleteExpiredTriggerFence running+过期 → completed；活租约 / pending conflict。
func TestCompleteExpiredTriggerFence(t *testing.T) {
	const work = "w-expire-complete"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	if _, err := st.ClaimTrigger(ctx, work, "user", item, time.Minute, now); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteExpiredTrigger(ctx, work, "user", item, now.Add(30*time.Second)); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("活租约应 conflict: %v", err)
	}
	if err := st.CompleteExpiredTrigger(ctx, work, "user", item, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("过期收口应成功: %v", err)
	}
	state, _, err := st.GetTriggerState(ctx, work, "user", item)
	if err != nil || state != TriggerStateCompleted {
		t.Fatalf("收口后应 completed: %q err=%v", state, err)
	}
	if _, lease, err := st.TriggerLease(ctx, work, "user", item); err != nil || lease != "" {
		t.Fatalf("收口应释放租约: lease=%q err=%v", lease, err)
	}
}

// TestMaxReportSeq 无记录 0；有补报取最大值（按 work/source/call 维度隔离）。
func TestMaxReportSeq(t *testing.T) {
	const work = "w-maxseq"
	st, task, conv, _ := newStepStore(t, work)
	ctx := context.Background()
	callID, err := st.CreateCall(ctx, work, "shell", "run", CallModeOnce, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if seq, err := st.MaxReportSeq(ctx, work, "shell", callID); err != nil || seq != 0 {
		t.Fatalf("无补报应为 0: %d err=%v", seq, err)
	}
	for i := int64(1); i <= 2; i++ {
		if _, err := st.RecordV2Atomic(ctx, V2RecordInput{
			ConversationID: conv, Role: "tool", Kind: "tool_result", Content: "进展",
			TaskID: task, WorkID: work, Visibility: "work", PayloadHash: "hash-" + string(rune('0'+i)),
			Report: &V2ReportInput{
				SourceService: "shell", ReportID: "r" + string(rune('0'+i)), ReportSeq: i,
				CallID: callID, Phase: "accepted",
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if seq, err := st.MaxReportSeq(ctx, work, "shell", callID); err != nil || seq != 2 {
		t.Fatalf("最大序号应为 2: %d err=%v", seq, err)
	}
	if seq, err := st.MaxReportSeq(ctx, work, "timer", callID); err != nil || seq != 0 {
		t.Fatalf("别的 source 应为 0: %d err=%v", seq, err)
	}
}

// TestListWorkIDsByStatusAndCountDeliveries 状态筛选与交付意图计数（闲置 work 判据）。
func TestListWorkIDsByStatusAndCountDeliveries(t *testing.T) {
	const work = "w-idle-scan"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	ids, err := st.ListWorkIDsByStatus(ctx, "running")
	if err != nil || len(ids) != 1 || ids[0] != work {
		t.Fatalf("running 筛选: %+v err=%v", ids, err)
	}
	if n, err := st.CountDeliveriesOfWork(ctx, work); err != nil || n != 0 {
		t.Fatalf("无交付应计 0: %d err=%v", n, err)
	}
	claim, err := st.ClaimTrigger(ctx, work, "user", item, time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("payload")
	if _, err := st.CommitStepAtomic(ctx, StepCommitInput{
		Work: work, TriggerKind: "user", TriggerItem: item, ClaimID: claim.ClaimID,
		ConversationID: conv, TaskID: task, Now: time.Now(),
		OutcomeKind: "final", Text: "答复", DeliverPayload: payload,
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountDeliveriesOfWork(ctx, work); err != nil || n != 1 {
		t.Fatalf("final 落账后应计 1: %d err=%v", n, err)
	}
	if err := st.UpdateStatus(ctx, work, "stalled"); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ListWorkIDsByStatus(ctx, "running"); err != nil || len(ids) != 0 {
		t.Fatalf("stalled 不应出现在 running 筛选: %+v err=%v", ids, err)
	}
}

// TestTriggerStatesMigrationAddsRedispatchCount 老库（无 redispatch_count 列、
// 带存量行）Open 后幂等补列，存量行计数 0、原样可用。
func TestTriggerStatesMigrationAddsRedispatchCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// 手工造一个「S1c-2 之前」的库：version=1、trigger_states 无 redispatch_count。
	if _, err := db.Exec(`
		CREATE TABLE trigger_states (
		  work TEXT NOT NULL, trigger_kind TEXT NOT NULL, trigger_item TEXT NOT NULL,
		  state TEXT NOT NULL, snapshot_id TEXT, completed_at TEXT,
		  claim_id TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '',
		  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
		  PRIMARY KEY (work, trigger_kind, trigger_item)
		);
		INSERT INTO trigger_states(work, trigger_kind, trigger_item, state, created_at, updated_at)
		  VALUES('w-old', 'user', '1', 'pending', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
		PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatalf("老库应可打开并补列: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rows, err := st.ListTriggerStates(context.Background())
	if err != nil || len(rows) != 1 || rows[0].Work != "w-old" || rows[0].RedispatchCount != 0 {
		t.Fatalf("存量行应原样可用且计数 0: %+v err=%v", rows, err)
	}
	// 补列后计数可正常推进。
	if _, err := st.ClaimTrigger(context.Background(), "w-old", "user", "1", time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	count, err := st.ReopenExpiredTrigger(context.Background(), "w-old", "user", "1", time.Now().Add(2*time.Minute), true)
	if err != nil || count != 1 {
		t.Fatalf("迁移后计数应可用: %d err=%v", count, err)
	}
}
