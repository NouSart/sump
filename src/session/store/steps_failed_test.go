package store

// outcome=failed（模型失败收口）的账本围栏测试：与其它 outcome 共用 claim_id/租约围栏，
// 通过后在同一事务里落失败原文（reasoning，meta.step_failed=true）、收口触发 completed、
// 把 work 合法迁移到 stalled；租约已失 / 被新认领重派 / 已由别的认领收口 / work 已终态
// 一律 ErrTriggerConflict 且整库零副作用（全表快照比对）。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

// snapshotWholeStore 把会话库里所有用户表的全部行按稳定顺序序列化成字符串，用于
// 「被拒提交零副作用」的整库快照比对（不只数几张表，而是任何一处写入都会被抓住）。
func snapshotWholeStore(t *testing.T, st *Store) string {
	t.Helper()
	rows, err := st.DB().Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatalf("列举表失败: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("读表名失败: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("遍历表名失败: %v", err)
	}
	rows.Close()

	var b strings.Builder
	for _, table := range tables {
		b.WriteString("## " + table + "\n")
		rs, err := st.DB().Query(`SELECT * FROM "` + table + `"`)
		if err != nil {
			t.Fatalf("读表 %s 失败: %v", table, err)
		}
		cols, err := rs.Columns()
		if err != nil {
			rs.Close()
			t.Fatalf("读表 %s 列失败: %v", table, err)
		}
		var lines []string
		for rs.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rs.Scan(ptrs...); err != nil {
				rs.Close()
				t.Fatalf("扫描表 %s 失败: %v", table, err)
			}
			parts := make([]string, len(cols))
			for i, v := range vals {
				parts[i] = fmt.Sprintf("%s=%v", cols[i], v)
			}
			lines = append(lines, strings.Join(parts, " | "))
		}
		if err := rs.Err(); err != nil {
			rs.Close()
			t.Fatalf("遍历表 %s 失败: %v", table, err)
		}
		rs.Close()
		sort.Strings(lines)
		b.WriteString(strings.Join(lines, "\n"))
		b.WriteString("\n")
	}
	return b.String()
}

// TestCommitStepFailedFencesAndStalls 存活认领提交 failed：同一事务里失败原文落 reasoning
// （meta.step_failed=true）、触发 completed 并释放租约、work 置 stalled；不建交付意图、
// 不开账；同 claim 重放只读返回 Replayed=true，整库零新增写入。
func TestCommitStepFailedFencesAndStalls(t *testing.T) {
	const work = "w-failed-live"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "report", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	const failText = "（本轮推理失败）\n模型接口炸了"
	in := StepCommitInput{
		Work: work, TriggerKind: "report", TriggerItem: item, ClaimID: claim.ClaimID,
		ConversationID: conv, TaskID: task, OutcomeKind: "failed", Text: failText, Now: now.Add(time.Second),
	}
	out, err := st.CommitStepAtomic(ctx, in)
	if err != nil || out.Replayed || out.DeliverID != "" || len(out.Calls) != 0 {
		t.Fatalf("存活认领的 failed 提交应成功且不建交付/开账: %+v err=%v", out, err)
	}
	if state, _, err := st.GetTriggerState(ctx, work, "report", item); err != nil || state != TriggerStateCompleted {
		t.Fatalf("failed 后触发应 completed: %q err=%v", state, err)
	}
	if leaseClaim, leaseUntil, err := st.TriggerLease(ctx, work, "report", item); err != nil || leaseClaim != claim.ClaimID || leaseUntil != "" {
		t.Fatalf("failed 后应释放租约、保留 claim_id: claim=%q lease=%q err=%v", leaseClaim, leaseUntil, err)
	}
	w, err := st.GetWork(ctx, work)
	if err != nil || w.Status != spv2.WorkStalled {
		t.Fatalf("failed 后 work 应置 stalled: %+v err=%v", w.Status, err)
	}
	var n int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM messages WHERE work_id = ? AND role = 'assistant' AND kind = 'reasoning' AND content = ? AND meta LIKE '%"step_failed":true%'`,
		work, failText).Scan(&n); err != nil || n != 1 {
		t.Fatalf("失败原文应以 reasoning + meta.step_failed=true 落账恰好一条: %d err=%v", n, err)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries WHERE work = ?`, work).Scan(&n); err != nil || n != 0 {
		t.Fatalf("failed 不得建交付意图: %d err=%v", n, err)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM calls WHERE work = ?`, work).Scan(&n); err != nil || n != 0 {
		t.Fatalf("failed 不得开账: %d err=%v", n, err)
	}

	// 同 claim 重放：只读返回 Replayed=true，整库快照不变（不重复落失败原文、不重复改状态）。
	before := snapshotWholeStore(t, st)
	replay, err := st.CommitStepAtomic(ctx, in)
	if err != nil || !replay.Replayed || replay.DeliverID != "" {
		t.Fatalf("failed 同 claim 重放应 Replayed=true: %+v err=%v", replay, err)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("failed 重放不得有任何写入:\n--- before ---\n%s\n--- after ---\n%s", before, after)
	}
}

// TestCommitStepFailedOnTerminalWorkConflicts work 已终态时 failed 提交回 ErrTriggerConflict，
// 整事务回滚（失败原文不入账、触发不被收口、租约围栏不动、work 保持终态）。
func TestCommitStepFailedOnTerminalWorkConflicts(t *testing.T) {
	const work = "w-failed-terminal"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	// 认领之后 work 才变为终态（例如被取消 / 别的路径收口）：提交期的 stalled 收口也不能越权。
	if err := st.UpdateStatus(ctx, work, spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	before := snapshotWholeStore(t, st)
	in := StepCommitInput{
		Work: work, TriggerKind: "user", TriggerItem: item, ClaimID: claim.ClaimID,
		ConversationID: conv, TaskID: task, OutcomeKind: "failed", Text: "终态 work 的迟到失败原文", Now: now.Add(time.Second),
	}
	if _, err := st.CommitStepAtomic(ctx, in); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("终态 work 的 failed 提交应 ErrTriggerConflict，实际: %v", err)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("被拒的 failed 提交必须整库零副作用:\n--- before ---\n%s\n--- after ---\n%s", before, after)
	}
	if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("work 应保持 done: %q err=%v", w.Status, err)
	}
}

// TestCommitStepFailedStaleClaimZeroSideEffects 迟到的 failed（旧认领）在两种已推进事实下
// 一律 ErrTriggerConflict 且整库零副作用：租约已失并被新认领重派；触发已由别的认领正常收口。
func TestCommitStepFailedStaleClaimZeroSideEffects(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	t.Run("租约已失且被新认领重派", func(t *testing.T) {
		const work = "w-failed-stale-reclaim"
		st, task, conv, item := newStepStore(t, work)
		first, err := st.ClaimTrigger(ctx, work, "report", item, 3*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		second, err := st.ClaimTrigger(ctx, work, "report", item, 3*time.Minute, now.Add(4*time.Minute))
		if err != nil || second.ClaimID == first.ClaimID {
			t.Fatalf("旧租约过期后应可被新认领重派且换 claim_id: %+v err=%v", second, err)
		}
		before := snapshotWholeStore(t, st)
		stale := StepCommitInput{
			Work: work, TriggerKind: "report", TriggerItem: item, ClaimID: first.ClaimID,
			ConversationID: conv, TaskID: task, OutcomeKind: "failed", Text: "旧认领迟到的失败原文", Now: now.Add(5 * time.Minute),
		}
		if _, err := st.CommitStepAtomic(ctx, stale); !errors.Is(err, ErrTriggerConflict) {
			t.Fatalf("旧认领迟到的 failed 应 ErrTriggerConflict，实际: %v", err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("被拒的迟到 failed 必须整库零副作用（活 work 不被误拍 stalled）:\n--- before ---\n%s\n--- after ---\n%s", before, after)
		}
		if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkRunning {
			t.Fatalf("被拒后 work 应保持 running: %q err=%v", w.Status, err)
		}
		var n int
		if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id = ? AND content LIKE '%旧认领迟到%'`, work).Scan(&n); err != nil || n != 0 {
			t.Fatalf("迟到失败原文不得落账: %d err=%v", n, err)
		}

		// 新认领自己提交 failed：围栏通过，正常落 stalled。
		fresh := stale
		fresh.ClaimID = second.ClaimID
		fresh.Text = "新认领的失败原文"
		if out, err := st.CommitStepAtomic(ctx, fresh); err != nil || out.Replayed {
			t.Fatalf("新认领的 failed 应成功: %+v err=%v", out, err)
		}
		if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkStalled {
			t.Fatalf("新认领 failed 后 work 应 stalled: %q err=%v", w.Status, err)
		}
		if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id = ? AND content LIKE '%旧认领迟到%'`, work).Scan(&n); err != nil || n != 0 {
			t.Fatalf("被拒的迟到失败原文仍不得落账: %d err=%v", n, err)
		}
		if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id = ? AND content = ?`, work, "新认领的失败原文").Scan(&n); err != nil || n != 1 {
			t.Fatalf("新认领的失败原文应落账一条: %d err=%v", n, err)
		}
	})

	t.Run("触发已由别的认领收口", func(t *testing.T) {
		const work = "w-failed-stale-closed"
		st, task, conv, item := newStepStore(t, work)
		first, err := st.ClaimTrigger(ctx, work, "report", item, 3*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		second, err := st.ClaimTrigger(ctx, work, "report", item, 3*time.Minute, now.Add(4*time.Minute))
		if err != nil || second.ClaimID == first.ClaimID {
			t.Fatalf("重派认领失败: %+v err=%v", second, err)
		}
		closed := StepCommitInput{
			Work: work, TriggerKind: "report", TriggerItem: item, ClaimID: second.ClaimID,
			ConversationID: conv, TaskID: task, OutcomeKind: "parked", Reason: "empty_response",
			Text: "新认领正常停车", Now: now.Add(5 * time.Minute),
		}
		if _, err := st.CommitStepAtomic(ctx, closed); err != nil {
			t.Fatalf("新认领的正常收口应成功: %v", err)
		}
		before := snapshotWholeStore(t, st)
		stale := StepCommitInput{
			Work: work, TriggerKind: "report", TriggerItem: item, ClaimID: first.ClaimID,
			ConversationID: conv, TaskID: task, OutcomeKind: "failed", Text: "已收口触发后迟到的失败原文", Now: now.Add(6 * time.Minute),
		}
		if _, err := st.CommitStepAtomic(ctx, stale); !errors.Is(err, ErrTriggerConflict) {
			t.Fatalf("触发已由别的认领收口时迟到 failed 应 ErrTriggerConflict，实际: %v", err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("被拒的迟到 failed 必须整库零副作用:\n--- before ---\n%s\n--- after ---\n%s", before, after)
		}
		if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkRunning {
			t.Fatalf("work 应保持 running（不被迟到 stalled 覆盖）: %q err=%v", w.Status, err)
		}
		var n int
		if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id = ? AND content LIKE '%已收口触发后迟到%'`, work).Scan(&n); err != nil || n != 0 {
			t.Fatalf("迟到失败原文不得落账: %d err=%v", n, err)
		}
	})
}

// TestCommitStepFailedWithPendingDelivery：Q2/F1/work 级互斥的交互——第一份 final 落账
// （delivery=pending）后：正常认领第二个触发被 work 级互斥拒；绕过认领强行持有 claim 的
// failed 不受 F1 交付围栏影响（不建交付，照常落 stalled）；其后的 final 仍被 F1 拦（零
// 副作用）；第一份交付收口后 delivery=sent、触发 completed、work→done 同事务，终态 work
// 不再受理新认领。
func TestCommitStepFailedWithPendingDelivery(t *testing.T) {
	const work = "w-failed-pending-delivery"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	first, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	finalIn := stepCommitInput(work, item, first.ClaimID, conv, task, now.Add(time.Second))
	finalIn.OutcomeKind = "final"
	finalIn.Text = "第一份答复"
	finalIn.DeliverPayload = []byte("payload-first")
	if _, err := st.CommitStepAtomic(ctx, finalIn); err != nil {
		t.Fatalf("第一份 final 应落账: %v", err)
	}

	// work 级互斥：有待确认交付时不能正常认领第二个触发。
	if _, err := st.ClaimTrigger(ctx, work, "report", "77", 3*time.Minute, now); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("有待确认交付时认领其他触发应 ErrTriggerConflict，实际: %v", err)
	}
	const secondClaimID = "claim-racing-failed"
	forceClaimTrigger(t, st, work, "report", "77", secondClaimID, now.Add(10*time.Minute), now)
	failedIn := StepCommitInput{
		Work: work, TriggerKind: "report", TriggerItem: "77", ClaimID: secondClaimID,
		ConversationID: conv, TaskID: task, OutcomeKind: "failed", Text: "（本轮推理失败）\n模型接口炸了", Now: now.Add(time.Second),
	}
	if out, err := st.CommitStepAtomic(ctx, failedIn); err != nil || out.Replayed || out.DeliverID != "" {
		t.Fatalf("有待确认交付时 failed 仍应落账（不建交付）: %+v err=%v", out, err)
	}
	if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkStalled {
		t.Fatalf("failed 后 work 应 stalled: %q err=%v", w.Status, err)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries WHERE work = ? AND state = ?`, work, DeliveryStatePending).Scan(&n); err != nil || n != 1 {
		t.Fatalf("原待确认交付应保持一条: %d err=%v", n, err)
	}

	// F1 围栏照旧：待确认交付未收口前，第三个（强行持 claim 的）final 仍被拒、零副作用。
	const thirdClaimID = "claim-racing-final"
	forceClaimTrigger(t, st, work, "continue", "88", thirdClaimID, now.Add(10*time.Minute), now)
	lateFinal := StepCommitInput{
		Work: work, TriggerKind: "continue", TriggerItem: "88", ClaimID: thirdClaimID,
		ConversationID: conv, TaskID: task, OutcomeKind: "final", Text: "第二份答复",
		DeliverPayload: []byte("payload-second"), Now: now.Add(time.Second),
	}
	before := snapshotWholeStore(t, st)
	if _, err := st.CommitStepAtomic(ctx, lateFinal); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("待确认交付未收口时 final 仍应被 F1 围栏拒绝，实际: %v", err)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("被 F1 拒绝的 final 必须整库零副作用:\n--- before ---\n%s\n--- after ---\n%s", before, after)
	}
	// 第一份交付收口：sent + 触发 completed + work→done（从 stalled 经合法迁移）同事务。
	if err := st.CompleteTrigger(ctx, work, "user", item); err != nil {
		t.Fatalf("第一份交付收口失败: %v", err)
	}
	if w, err := st.GetWork(ctx, work); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("交付收口应与 work→done 同事务: %q err=%v", w.Status, err)
	}
	if row, err := st.GetDelivery(ctx, work, "user", item); err != nil || row.State != DeliveryStateSent {
		t.Fatalf("交付行应 sent: %+v err=%v", row, err)
	}
	if _, err := st.ClaimTrigger(ctx, work, "continue", "99", 3*time.Minute, now.Add(2*time.Minute)); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("work 已终态后不应再认领新触发，实际: %v", err)
	}
}
