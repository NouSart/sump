package store

import (
	"context"
	"fmt"
	"strconv"
)

// recentLimit 保留普通历史查询的默认窗口。构造当前单步时，0 必须按原值传入。
func recentLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	return limit
}

// ContextMessages 一次读取可选的历史和本步必需的输入。limit 为 0 只取当前输入。
// task 非空仅扩大历史范围。补齐的输入始终限于触发所属 work。
func (s *Store) ContextMessages(ctx context.Context, work, task, item string, limit int) ([]MessageRow, error) {
	if limit <= 0 && (item == "" || work == "") {
		return nil, nil
	}
	scope, id := "work_id = ?1", work
	if task != "" {
		scope, id = "task_id = ?1 AND work_id <> ''", task
	}
	query := `WITH RECURSIVE recent AS (
		SELECT id FROM messages WHERE ` + scope + ` ORDER BY seq DESC, id DESC LIMIT ?2
	)`
	args := []any{id, max(limit, 0)}
	ids := "SELECT id FROM recent"
	current := "0"
	if item != "" && work != "" {
		query += currentInputSQL
		args = append(args, work, item, task)
		ids += " UNION SELECT id FROM related"
		current = "m.id IN (SELECT id FROM related)"
	}
	rows, err := s.db.QueryContext(ctx, query+`
		SELECT m.id, m.role, m.kind, m.content, m.meta, m.work_id, m.visibility, m.seq,
		       COALESCE(c.result_ref,''), COALESCE(c.reason,''),
		       `+current+`
		FROM messages m LEFT JOIN calls c ON c.work=m.work_id AND c.id=
		  CASE WHEN m.kind='tool_result' AND json_valid(m.meta) THEN json_extract(m.meta,'$.call_id') END
		WHERE m.id IN (`+ids+`) ORDER BY m.seq, m.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("读取上下文消息: %w", err)
	}
	defer rows.Close()
	var out []MessageRow
	for rows.Next() {
		var key int64
		var m MessageRow
		if err := rows.Scan(&key, &m.Role, &m.Kind, &m.Content, &m.Meta, &m.WorkID,
			&m.Visibility, &m.Seq, &m.ResultRef, &m.CallReason, &m.Current); err != nil {
			return nil, err
		}
		m.ItemID = strconv.FormatInt(key, 10)
		out = append(out, m)
	}
	return out, rows.Err()
}

// origin 找到本批调用，ancestors 沿同一 work 的开账记录找回最初的用户输入。
// 只补最后一批的工具配对。用 UNION 避免重复访问同一触发，不按时间猜归属。
const currentInputSQL = `,
	origin AS (
		SELECT s.trigger_kind, s.trigger_item
		FROM messages m JOIN step_calls s ON s.work=m.work_id
		WHERE m.id=?4 AND m.work_id=?3 AND m.kind='tool_result'
		  AND (?5='' OR m.task_id=?5)
		  AND s.call_id=CASE WHEN json_valid(m.meta) THEN json_extract(m.meta,'$.call_id') END
		UNION
		SELECT s.trigger_kind, s.trigger_item
		FROM local_judgments j JOIN step_calls s ON s.work=j.work AND s.call_id=j.call_id
		WHERE j.work=?3 AND j.judgment_id=?4
	),
	ancestors(trigger_kind, trigger_item) AS (
		SELECT trigger_kind, trigger_item FROM origin
		UNION
		SELECT s.trigger_kind, s.trigger_item
		FROM ancestors a JOIN messages m ON m.id=a.trigger_item
		JOIN step_calls s ON s.work=m.work_id
		WHERE a.trigger_kind IN ('report','retry','continue')
		  AND m.work_id=?3 AND (?5='' OR m.task_id=?5) AND m.kind='tool_result'
		  AND s.call_id=CASE WHEN json_valid(m.meta) THEN json_extract(m.meta,'$.call_id') END
		UNION
		SELECT s.trigger_kind, s.trigger_item
		FROM ancestors a JOIN local_judgments j ON j.work=?3 AND j.judgment_id=a.trigger_item
		JOIN step_calls s ON s.work=j.work AND s.call_id=j.call_id
		WHERE a.trigger_kind='judgment'
	),
	batch AS (
		SELECT c.id, c.result_ref
		FROM origin o JOIN step_calls s ON s.work=?3
		  AND s.trigger_kind=o.trigger_kind AND s.trigger_item=o.trigger_item
		JOIN calls c ON c.work=s.work AND c.id=s.call_id
	),
	related AS (
		SELECT id FROM messages WHERE id=?4 AND work_id=?3 AND (?5='' OR task_id=?5)
		UNION SELECT m.id FROM messages m JOIN batch b ON b.id=
		  CASE WHEN json_valid(m.meta) THEN json_extract(m.meta,'$.call_id') END
		WHERE m.work_id=?3 AND (?5='' OR m.task_id=?5)
		  AND (m.kind='tool_call' OR (m.kind='tool_result' AND m.id=b.result_ref))
		UNION SELECT m.id FROM messages m JOIN ancestors o ON m.id=o.trigger_item
		WHERE m.work_id=?3 AND (?5='' OR m.task_id=?5) AND m.kind='user'
		  AND o.trigger_kind IN ('user','retry','continue')
	)`
