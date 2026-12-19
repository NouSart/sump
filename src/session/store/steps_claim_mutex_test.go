package store

// work 级认领互斥与同事务收口的 store 层测试：
//   - ClaimTrigger 同事务检查同 work 其他触发的活租约（running / completing 都算忙，
//     按时间解析不比字符串）与该 work 的待确认交付；忙 → ErrTriggerConflict 零改写、
//     原 pending 原样保留；自己触发的 deliver 重认领放行；work 终态拒绝；过期不算忙。
//   - NextPendingTrigger 按 (created_at, kind, item) 取最早 pending。
//   - completeDeliveryVia（sent + completed + work→done）与静默 final（completed +
//     work→done）在同一事务：注入 work 更新失败时三者一起回滚，去掉注入后一致成功。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

func TestClaimTriggerWorkLevelMutex(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	t.Run("其他触发持有未过期租约（running）→ conflict 零改写，pending 原样保留", func(t *testing.T) {
		const work = "w-mutex-running"
		st, _, _, itemA := newStepStore(t, work)
		const itemB = "20"
		if _, err := st.EnsureTriggerPending(ctx, work, "report", itemB, now); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ClaimTrigger(ctx, work, "user", itemA, 3*time.Minute, now); err != nil {
			t.Fatal(err)
		}
		before := snapshotWholeStore(t, st)
		if _, err := st.ClaimTrigger(ctx, work, "report", itemB, 3*time.Minute, now.Add(time.Second)); !errors.Is(err, ErrTriggerConflict) {
			t.Fatalf("同 work 其他触发持有活租约时应 ErrTriggerConflict，实际: %v", err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("忙碌冲突必须零改写（原 pending 与既有认领原样保留）:\n--- before ---\n%s\n--- after ---\n%s", before, after)
		}
		if state, _, err := st.GetTriggerState(ctx, work, "report", itemB); err != nil || state != TriggerStatePending {
			t.Fatalf("被拒的 pending 触发应原样保留: %q err=%v", state, err)
		}
	})

	t.Run("其他触发 completing 且有活租约也算忙", func(t *testing.T) {
		const work = "w-mutex-completing-lease"
		st, _, _, itemA := newStepStore(t, work)
		if _, err := st.ClaimTrigger(ctx, work, "user", itemA, 3*time.Minute, now); err != nil {
			t.Fatal(err)
		}
		if _, err := st.DB().Exec(`UPDATE trigger_states SET state = ? WHERE work = ? AND trigger_kind = 'user' AND trigger_item = ?`,
			TriggerStateCompleting, work, itemA); err != nil {
			t.Fatal(err)
		}
		before := snapshotWholeStore(t, st)
		if _, err := st.ClaimTrigger(ctx, work, "report", "21", 3*time.Minute, now.Add(time.Second)); !errors.Is(err, ErrTriggerConflict) {
			t.Fatalf("其他触发 completing 且租约未过期也应算忙，实际: %v", err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("忙碌冲突必须零改写:\n--- before ---\n%s\n--- after ---\n%s", before, after)
		}
	})

	t.Run("其他触发有待确认交付（即使无租约）→ conflict 零改写", func(t *testing.T) {
		const work = "w-mutex-pending-delivery"
		st, task, conv, itemA := newStepStore(t, work)
		if _, err := st.EnsureTriggerPending(ctx, work, "report", "22", now); err != nil {
			t.Fatal(err)
		}
		claim, err := st.ClaimTrigger(ctx, work, "user", itemA, 3*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		in := stepCommitInput(work, itemA, claim.ClaimID, conv, task, now.Add(time.Second))
		in.OutcomeKind = "final"
		in.Text = "第一份答复"
		in.DeliverPayload = []byte("payload-first")
		if _, err := st.CommitStepAtomic(ctx, in); err != nil {
			t.Fatalf("第一份 final 应落账: %v", err)
		}
		before := snapshotWholeStore(t, st)
		if _, err := st.ClaimTrigger(ctx, work, "report", "22", 3*time.Minute, now.Add(2*time.Second)); !errors.Is(err, ErrTriggerConflict) {
			t.Fatalf("work 有待确认交付时其他触发应 ErrTriggerConflict，实际: %v", err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("待确认交付挡住的新认领必须零改写:\n--- before ---\n%s\n--- after ---\n%s", before, after)
		}
	})

	t.Run("自己触发 deliver 阶段重认领放行，其他触发仍被挡", func(t *testing.T) {
		const work = "w-mutex-own-deliver"
		st, task, conv, itemA := newStepStore(t, work)
		claim, err := st.ClaimTrigger(ctx, work, "user", itemA, 3*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		in := stepCommitInput(work, itemA, claim.ClaimID, conv, task, now.Add(time.Second))
		in.OutcomeKind = "final"
		in.Text = "答复"
		in.DeliverPayload = []byte("payload")
		if _, err := st.CommitStepAtomic(ctx, in); err != nil {
			t.Fatalf("final 提交失败: %v", err)
		}
		again, err := st.ClaimTrigger(ctx, work, "user", itemA, 3*time.Minute, now.Add(2*time.Second))
		if err != nil || again.State != TriggerStateCompleting || again.ClaimID == "" || again.ClaimID == claim.ClaimID {
			t.Fatalf("自己的 completing 触发 deliver 重认领应放行并换新 claim: %+v err=%v", again, err)
		}
		if leaseClaim, leaseUntil, err := st.TriggerLease(ctx, work, "user", itemA); err != nil || leaseClaim != again.ClaimID || leaseUntil == "" {
			t.Fatalf("deliver 重认领应持有新 claim 与活租约: claim=%q lease=%q err=%v", leaseClaim, leaseUntil, err)
		}
		before := snapshotWholeStore(t, st)
		if _, err := st.ClaimTrigger(ctx, work, "report", "23", 3*time.Minute, now.Add(2*time.Second)); !errors.Is(err, ErrTriggerConflict) {
			t.Fatalf("deliver 重认领持有活租约期间其他触发仍应 conflict，实际: %v", err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("被拒的其他触发必须零改写:\n--- before ---\n%s\n--- after ---\n%s", before, after)
		}
	})

	t.Run("租约过期不算忙（按时间解析，不比字符串）", func(t *testing.T) {
		const work = "w-mutex-expired"
		st, _, _, itemA := newStepStore(t, work)
		if _, err := st.ClaimTrigger(ctx, work, "user", itemA, 3*time.Minute, now); err != nil {
			t.Fatal(err)
		}
		// 过期的一瞬用 +08:00 表示：墙上时间字符串比 now(UTC) 更晚，但时间点已过期。
		expiredWall := now.Add(-time.Hour).In(time.FixedZone("CST", 8*3600)).Format(time.RFC3339Nano)
		if _, err := st.DB().Exec(`UPDATE trigger_states SET lease_until = ? WHERE work = ? AND trigger_kind = 'user' AND trigger_item = ?`,
			expiredWall, work, itemA); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ClaimTrigger(ctx, work, "report", "24", 3*time.Minute, now); err != nil {
			t.Fatalf("已过期租约（非 UTC 表示）不应算忙: %v", err)
		}

		// 未过期的一瞬用 -05:00 表示：墙上时间字符串比 now(UTC) 更早，但时间点仍在未来。
		const work2 = "w-mutex-future-zone"
		st2, _, _, item2 := newStepStore(t, work2)
		if _, err := st2.ClaimTrigger(ctx, work2, "user", item2, 3*time.Minute, now); err != nil {
			t.Fatal(err)
		}
		futureWall := now.Add(time.Hour).In(time.FixedZone("EST", -5*3600)).Format(time.RFC3339Nano)
		if _, err := st2.DB().Exec(`UPDATE trigger_states SET lease_until = ? WHERE work = ? AND trigger_kind = 'user' AND trigger_item = ?`,
			futureWall, work2, item2); err != nil {
			t.Fatal(err)
		}
		before := snapshotWholeStore(t, st2)
		if _, err := st2.ClaimTrigger(ctx, work2, "report", "25", 3*time.Minute, now); !errors.Is(err, ErrTriggerConflict) {
			t.Fatalf("未过期租约（非 UTC 表示，墙上时间更早）应算忙，实际: %v", err)
		}
		if after := snapshotWholeStore(t, st2); after != before {
			t.Fatalf("忙碌冲突必须零改写:\n--- before ---\n%s\n--- after ---\n%s", before, after)
		}
	})

	t.Run("work 已终态拒绝认领零改写", func(t *testing.T) {
		const work = "w-mutex-terminal"
		st, _, _, itemA := newStepStore(t, work)
		if err := st.UpdateStatus(ctx, work, spv2.WorkDone); err != nil {
			t.Fatal(err)
		}
		before := snapshotWholeStore(t, st)
		if _, err := st.ClaimTrigger(ctx, work, "user", itemA, 3*time.Minute, now); !errors.Is(err, ErrTriggerConflict) {
			t.Fatalf("终态 work 不应再被认领，实际: %v", err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("终态拒绝必须零改写:\n--- before ---\n%s\n--- after ---\n%s", before, after)
		}
	})
}

func TestNextPendingTriggerOrder(t *testing.T) {
	const work = "w-next-pending"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	if _, _, ok, err := st.NextPendingTrigger(ctx, work); err != nil || ok {
		t.Fatalf("没有 pending 触发时应 ok=false: ok=%v err=%v", ok, err)
	}
	for _, tr := range []struct {
		kind, item string
		at         time.Time
	}{
		{"user", item, base},
		{"report", "20", base},
		{"report", "10", base},
		{"user", "99", base.Add(-time.Second)},
	} {
		if _, err := st.EnsureTriggerPending(ctx, work, tr.kind, tr.item, tr.at); err != nil {
			t.Fatal(err)
		}
	}
	kind, got, ok, err := st.NextPendingTrigger(ctx, work)
	if err != nil || !ok || kind != "user" || got != "99" {
		t.Fatalf("应取 created_at 最早者 user/99: %s/%s ok=%v err=%v", kind, got, ok, err)
	}
	if _, err := st.ClaimTrigger(ctx, work, "user", "99", 3*time.Minute, base); err != nil {
		t.Fatal(err)
	}
	kind, got, ok, err = st.NextPendingTrigger(ctx, work)
	if err != nil || !ok || kind != "report" || got != "10" {
		t.Fatalf("同一 created_at 应按 (kind,item) 取 report/10: %s/%s ok=%v err=%v", kind, got, ok, err)
	}
}

// TestCompleteDeliveryRollsBackAllOnWorkDoneFailure：交付收口把 sent + 触发 completed +
// work→done 绑在同一事务——注入 work→done 更新失败后三者一起回滚（交付仍 pending、触发仍
// completing、work 仍 running），去掉注入后重试一次三者一致落定。
func TestCompleteDeliveryRollsBackAllOnWorkDoneFailure(t *testing.T) {
	const work = "w-closure-rollback"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, task, now.Add(time.Second))
	in.OutcomeKind = "final"
	in.Text = "最终答复"
	in.DeliverPayload = []byte("payload")
	if _, err := st.CommitStepAtomic(ctx, in); err != nil {
		t.Fatalf("final 提交失败: %v", err)
	}
	if _, err := st.DB().Exec(`CREATE TRIGGER inject_fail_work_done BEFORE UPDATE ON works WHEN NEW.status = 'done' BEGIN SELECT RAISE(ABORT, 'injected work-done failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteTrigger(ctx, work, "user", item); err == nil {
		t.Fatal("注入 work→done 失败后交付收口应报错")
	}
	row, err := st.GetDelivery(ctx, work, "user", item)
	if err != nil || row.State != DeliveryStatePending {
		t.Fatalf("回滚后交付行应仍 pending: %+v err=%v", row, err)
	}
	if state, _, err := st.GetTriggerState(ctx, work, "user", item); err != nil || state != TriggerStateCompleting {
		t.Fatalf("回滚后触发应仍 completing: %q err=%v", state, err)
	}
	if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkRunning {
		t.Fatalf("回滚后 work 应仍 running: %q err=%v", w.Status, err)
	}
	if _, err := st.DB().Exec(`DROP TRIGGER inject_fail_work_done`); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteTrigger(ctx, work, "user", item); err != nil {
		t.Fatalf("去掉注入后重试交付收口应成功: %v", err)
	}
	if row, err := st.GetDelivery(ctx, work, "user", item); err != nil || row.State != DeliveryStateSent {
		t.Fatalf("重试后交付行应 sent: %+v err=%v", row, err)
	}
	if state, _, err := st.GetTriggerState(ctx, work, "user", item); err != nil || state != TriggerStateCompleted {
		t.Fatalf("重试后触发应 completed: %q err=%v", state, err)
	}
	if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("重试后 work 应 done: %q err=%v", w.Status, err)
	}
}

// TestSilentFinalRollsBackOnWorkDoneFailure：静默 final 的触发 completed + work→done
// 同事务——注入 work→done 失败时静默文本、触发状态、租约全部回滚，work 不被收口；
// 去掉注入后重试一致成功。
func TestSilentFinalRollsBackOnWorkDoneFailure(t *testing.T) {
	const work = "w-silent-rollback"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, task, now.Add(time.Second))
	in.OutcomeKind = "final"
	in.Text = "这一轮不说出去"
	in.Silent = true
	if _, err := st.DB().Exec(`CREATE TRIGGER inject_fail_work_done BEFORE UPDATE ON works WHEN NEW.status = 'done' BEGIN SELECT RAISE(ABORT, 'injected work-done failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitStepAtomic(ctx, in); err == nil {
		t.Fatal("注入 work→done 失败后静默 final 应报错")
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id = ? AND content = ?`, work, "这一轮不说出去").Scan(&n); err != nil || n != 0 {
		t.Fatalf("回滚后静默文本不得落账: %d err=%v", n, err)
	}
	if state, _, err := st.GetTriggerState(ctx, work, "user", item); err != nil || state != TriggerStateRunning {
		t.Fatalf("回滚后触发应仍 running: %q err=%v", state, err)
	}
	if leaseClaim, leaseUntil, err := st.TriggerLease(ctx, work, "user", item); err != nil || leaseClaim != claim.ClaimID || leaseUntil == "" {
		t.Fatalf("回滚后认领围栏应原样: claim=%q lease=%q err=%v", leaseClaim, leaseUntil, err)
	}
	if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkRunning {
		t.Fatalf("回滚后 work 应仍 running: %q err=%v", w.Status, err)
	}
	if _, err := st.DB().Exec(`DROP TRIGGER inject_fail_work_done`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitStepAtomic(ctx, in); err != nil {
		t.Fatalf("去掉注入后重试静默 final 应成功: %v", err)
	}
	if state, _, err := st.GetTriggerState(ctx, work, "user", item); err != nil || state != TriggerStateCompleted {
		t.Fatalf("重试后触发应 completed: %q err=%v", state, err)
	}
	if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("重试后 work 应 done: %q err=%v", w.Status, err)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'reasoning' AND content = ?`, work, "这一轮不说出去").Scan(&n); err != nil || n != 1 {
		t.Fatalf("重试后静默文本应落 reasoning 一条: %d err=%v", n, err)
	}
}
