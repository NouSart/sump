package store

import "context"

// WaitingForResults 供闲置判定使用。批量唤醒在事务内复用同一判据。
func (s *Store) WaitingForResults(ctx context.Context, work string) (bool, error) {
	return waitingForResults(ctx, s.db, work)
}

func waitingForResults(ctx context.Context, ex execer, work string) (bool, error) {
	// 仅执行端明确交付的最终观察可以让 unknown 解除本地等待。
	// 在途统计仍保留这项调用，查询到 unknown 或本地取消均不视为收到结果。
	var waiting bool
	err := ex.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM calls WHERE work = ?
		AND (exec_state NOT IN (?, ?, ?) OR reason = ?)
		AND NOT (exec_state = ? AND observe_state = ? AND reason = ? AND result_ref <> '')
	)`, work, CallExecDone, CallExecFailed, CallExecCancelled, CallReasonReportPending,
		CallExecUnknown, CallObserveClosed, CallReasonOutcomeUnknown).Scan(&waiting)
	return waiting, err
}

// ListCallsForDeadline 只读有执行期限或结果仍在途的调用元数据，不加载输入。
func (s *Store) ListCallsForDeadline(ctx context.Context) ([]CallRow, error) {
	return s.queryCalls(ctx, selectCallMetaSQL+`
		WHERE (c.exec_state = ? AND c.observe_state != ?) OR c.reason = ?
		ORDER BY c.created_at, c.id`, CallExecRunning, CallObserveClosed, CallReasonReportPending)
}
