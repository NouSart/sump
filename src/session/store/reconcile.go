package store

// 账本对账的持久化入口（第三步 M2 S1c-2）：只做账本读写，不派发任何业务调用。
//
//   - ListTriggerStates：全量触发行投影（对账一轮扫一遍；库规模由会话私有库决定）。
//   - ReopenExpiredTrigger：running 且租约已过期 → pending（可选记一次补派发计数）。
//     围栏写在同一事务里：状态或租约不符一律 ErrTriggerConflict 且零副作用，
//     并发的认领 / 收口不会被对账覆盖。
//   - ReopenCompletedTrigger：completed → pending 并记一次补派发计数。
//     只给「step_commit(calls) 已落账但派发前崩溃」的补派发用（调用是否未受理由
//     调用方先查 UnacceptedStepCalls；这里只负责状态转移与计数）。
//   - CompleteExpiredTrigger：running 且租约已过期 → completed（调用方已为未受理调用
//     写入 wait_expired 本地判断后的收口；不合成 timeout 报告或工具终态）。
//   - MaxReportSeq：某 (work, source_service, call_id) 已落库的最大补报序号；只读，无生产调用。
//
// redispatch_count 落 trigger_states（账本事实，重启不丢）：补派发上限由调用方判定。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/spv2"
)

// TriggerStateRow 是 trigger_states 的一行投影（对账扫描用）。
// LeaseUntil 为空串 = 无租约；RedispatchCount 是已补派发次数。
type TriggerStateRow struct {
	Work            string
	TriggerKind     string
	TriggerItem     string
	State           string
	ClaimID         string
	LeaseUntil      string
	RedispatchCount int
	CreatedAt       string
	UpdatedAt       string
}

// ListTriggerStates 全量列举触发行（按 work / kind / item 稳定排序，对账可复现）。只读。
func (s *Store) ListTriggerStates(ctx context.Context) ([]TriggerStateRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT work, trigger_kind, trigger_item, state, claim_id, lease_until, redispatch_count, created_at, updated_at
		 FROM trigger_states ORDER BY work, trigger_kind, trigger_item`)
	if err != nil {
		return nil, fmt.Errorf("列举触发状态: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []TriggerStateRow
	for rows.Next() {
		var r TriggerStateRow
		if err := rows.Scan(&r.Work, &r.TriggerKind, &r.TriggerItem, &r.State, &r.ClaimID,
			&r.LeaseUntil, &r.RedispatchCount, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("读取触发行: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReopenExpiredTrigger 把「running 且租约已过期」的触发重新打开为待处理。
// countRedispatch=true 时同时记一次补派发（redispatch_count+1）。
// 返回落库后的补派发计数。围栏不符（已被认领 / 已收口 / 租约未过期）→
// ErrTriggerConflict 且零副作用。claim_id 保留作审计；completed_at 清空（不再是完成态）。
func (s *Store) ReopenExpiredTrigger(ctx context.Context, work, kind, item string, now time.Time, countRedispatch bool) (int, error) {
	return s.reopenTriggerVia(ctx, work, kind, item, now, countRedispatch, true)
}

// ReopenCompletedTrigger 把 completed 的触发重新打开为待处理并记一次补派发。
// 用途：step_commit(calls) 已落账（触发 completed）但 reasoner 派发前崩溃，
// 调用停在未受理态且已过受理期限——重新打开后 step_open 以 redispatch 阶段返回，
// 由 reasoner 按原幂等键补派发。非 completed → ErrTriggerConflict 且零副作用。
func (s *Store) ReopenCompletedTrigger(ctx context.Context, work, kind, item string, now time.Time) (int, error) {
	return s.reopenTriggerVia(ctx, work, kind, item, now, true, false)
}

// reopenTriggerVia 是两种重新打开的同一份实现：单事务先验围栏再改写。
// wantExpiredLease=true 要求 state=running 且租约已过期；false 要求 state=completed。
func (s *Store) reopenTriggerVia(ctx context.Context, work, kind, item string, now time.Time, bump, wantExpiredLease bool) (int, error) {
	if strings.TrimSpace(work) == "" || strings.TrimSpace(kind) == "" || strings.TrimSpace(item) == "" {
		return 0, errors.New("ReopenTrigger: work / kind / item 必填")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开始重新打开事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	state, _, leaseUntil, count, err := triggerRowVia(ctx, tx, work, kind, item)
	if err != nil {
		return 0, err
	}
	if wantExpiredLease {
		if state != TriggerStateRunning || leaseUntil.IsZero() || leaseUntil.After(now) {
			return 0, fmt.Errorf("%w: 触发（%s/%s/%s）state=%s，不是「running 且租约已过期」，不能重新打开",
				ErrTriggerConflict, work, kind, item, state)
		}
	} else if state != TriggerStateCompleted {
		return 0, fmt.Errorf("%w: 触发（%s/%s/%s）state=%s，不是 completed，不能按补派发重新打开",
			ErrTriggerConflict, work, kind, item, state)
	}
	if bump {
		count++
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		`UPDATE trigger_states SET state = ?, lease_until = '', completed_at = NULL,
		   redispatch_count = ?, updated_at = ?
		 WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		TriggerStatePending, count, stamp, work, kind, item); err != nil {
		return 0, fmt.Errorf("重新打开触发（%s/%s/%s）: %w", work, kind, item, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交重新打开: %w", err)
	}
	return count, nil
}

// CompleteRedispatch 只允许本次补派发的认领者收口。工具可能已经回报，
// 因此检查本触发的开账凭据，而不要求仍有未受理项。
func (s *Store) CompleteRedispatch(ctx context.Context, work, kind, item, claim string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, current, until, retries, err := triggerRowVia(ctx, tx, work, kind, item)
	if err != nil {
		return err
	}
	if claim == "" || current != claim || retries == 0 {
		return fmt.Errorf("%w: 补派发认领不匹配", ErrTriggerConflict)
	}
	if state == TriggerStateCompleted {
		return nil
	}
	if state != TriggerStateRunning || !until.After(now) {
		return fmt.Errorf("%w: 补派发认领已失效", ErrTriggerConflict)
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `UPDATE trigger_states SET state = ?, completed_at = ?, updated_at = ?, lease_until = ''
		WHERE work = ? AND trigger_kind = ? AND trigger_item = ? AND redispatch_count > 0
		  AND EXISTS (SELECT 1 FROM step_calls WHERE work = ? AND trigger_kind = ? AND trigger_item = ?)`,
		TriggerStateCompleted, stamp, stamp, work, kind, item, work, kind, item)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("%w: 触发不属于补派发", ErrTriggerConflict)
	}
	return tx.Commit()
}

// CompleteExpiredTrigger 把「running 且租约已过期」的触发收口为 completed（调用方已为
// 未受理调用写入 wait_expired 本地判断后的收口，不合成 timeout 报告或工具终态）。
// 围栏不符 → ErrTriggerConflict 且零副作用。
func (s *Store) CompleteExpiredTrigger(ctx context.Context, work, kind, item string, now time.Time) error {
	if strings.TrimSpace(work) == "" || strings.TrimSpace(kind) == "" || strings.TrimSpace(item) == "" {
		return errors.New("CompleteExpiredTrigger: work / kind / item 必填")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始过期收口事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	state, _, leaseUntil, _, err := triggerRowVia(ctx, tx, work, kind, item)
	if err != nil {
		return err
	}
	if state != TriggerStateRunning || leaseUntil.IsZero() || leaseUntil.After(now) {
		return fmt.Errorf("%w: 触发（%s/%s/%s）state=%s，不是「running 且租约已过期」，不能按超时收口",
			ErrTriggerConflict, work, kind, item, state)
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		`UPDATE trigger_states SET state = ?, completed_at = ?, lease_until = '', updated_at = ?
		 WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		TriggerStateCompleted, stamp, stamp, work, kind, item); err != nil {
		return fmt.Errorf("超时收口触发（%s/%s/%s）: %w", work, kind, item, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交过期收口: %w", err)
	}
	return nil
}

// ListWorkIDsByStatus 列举某状态的 work id（按 id 稳定排序；对账的闲置 work 扫描用）。只读。
func (s *Store) ListWorkIDsByStatus(ctx context.Context, status string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM works WHERE status = ? ORDER BY id`, status)
	if err != nil {
		return nil, fmt.Errorf("列举状态 %s 的 work: %w", status, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("读取 work id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// QueueIdleContinuation 只为仍然闲置的工作登记一次续步。扫描到登记之间可能有新回报，
// 所以在同一事务中检查任务、触发、交付和调用。返回空串表示本轮无需通知。
func (s *Store) QueueIdleContinuation(ctx context.Context, work string, now time.Time) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var item string
	err = tx.QueryRowContext(ctx, `SELECT CAST(m.id AS TEXT)
		FROM works w JOIN messages m ON m.work_id = w.id
		WHERE w.id = ? AND w.status = ?
		  AND NOT EXISTS (SELECT 1 FROM deliveries WHERE work = w.id)
		  AND NOT EXISTS (SELECT 1 FROM trigger_states WHERE work = w.id AND state IN (?, ?, ?, ?))
		ORDER BY m.seq DESC, m.id DESC LIMIT 1`, work, spv2.WorkRunning,
		TriggerStatePending, TriggerStateCompleting, TriggerStateAssembled, TriggerStateRunning).Scan(&item)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("检查闲置工作 %s: %w", work, err)
	}
	if waiting, err := waitingForResults(ctx, tx, work); err != nil || waiting {
		return "", err
	}
	if state, _, _, _, err := triggerRowVia(ctx, tx, work, "continue", item); err != nil || state != "" {
		return "", err
	}
	if err := insertTriggerPendingVia(ctx, tx, work, "continue", item, now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return item, nil
}

// CountDeliveriesOfWork 统计某 work 的交付意图行数（任意状态；对账判断任务是否
// 已产出交付用——有交付意图 = 任务已收口或在等入口确认，不算闲置）。只读。
func (s *Store) CountDeliveriesOfWork(ctx context.Context, work string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE work = ?`, work).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计 work %s 的交付意图: %w", work, err)
	}
	return n, nil
}

// MaxReportSeq 返回某 (work, source_service, call_id) 已落库的最大补报序号（无记录时 0）。
// 只读，无生产调用。
func (s *Store) MaxReportSeq(ctx context.Context, work, source, callID string) (int64, error) {
	var seq sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT MAX(report_seq) FROM report_receipts WHERE work = ? AND source_service = ? AND call_id = ?`,
		work, source, callID).Scan(&seq); err != nil {
		return 0, fmt.Errorf("读取 call %s 的最大补报序号: %w", callID, err)
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}
