package store

// work 账本（spec §6.8）：生产 memory 是 work 的唯一登记处。
// 表结构与参考实现同语义（states/lease 字段），但落在 memory 自己的库里，
// 不共享任何进程内状态。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/NouSart/sump/spv2"
)

const workSchema = `
CREATE TABLE IF NOT EXISTS works (
  id TEXT PRIMARY KEY,
  root TEXT NOT NULL DEFAULT "",
  parent TEXT NOT NULL DEFAULT "",
  class TEXT NOT NULL DEFAULT "request",
  owner_kind TEXT NOT NULL DEFAULT "",
  owner_id TEXT NOT NULL DEFAULT "",
  agent_kind TEXT NOT NULL DEFAULT "",
  agent_id TEXT NOT NULL DEFAULT "",
  entry_kind TEXT NOT NULL DEFAULT "",
  entry_id TEXT NOT NULL DEFAULT "",
  goal TEXT NOT NULL DEFAULT "",
  status TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  closed_at TEXT NOT NULL DEFAULT "",
  tools_left INTEGER NOT NULL,
  tokens_left INTEGER NOT NULL,
  approvals_left INTEGER NOT NULL,
  children_left INTEGER NOT NULL,
  depth_left INTEGER NOT NULL,
  max_tools INTEGER NOT NULL,
  max_tokens INTEGER NOT NULL,
  max_approvals INTEGER NOT NULL,
  max_children INTEGER NOT NULL,
  max_depth INTEGER NOT NULL,
  deadline_at TEXT NOT NULL DEFAULT "",
  cap_token TEXT NOT NULL DEFAULT ""
);
CREATE TABLE IF NOT EXISTS work_participants (
  work_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  id TEXT NOT NULL,
  role TEXT NOT NULL DEFAULT "",
  status TEXT NOT NULL DEFAULT "",
  PRIMARY KEY (work_id, kind, id)
);
`

// EnsureWork 幂等登记一个 work；缺省字段按 spec 默认值补齐。
func (s *Store) EnsureWork(ctx context.Context, w spv2.Work) (spv2.Work, error) {
	now := time.Now().UTC()
	if w.Root == "" {
		w.Root = w.ID
	}
	if w.Class == "" {
		w.Class = spv2.ClassRequest
	}
	if w.Status == "" {
		w.Status = spv2.WorkOpen
	}
	def := spv2.DefaultLease(now)
	if w.Lease.MaxToolCalls == 0 {
		w.Lease.MaxToolCalls = def.MaxToolCalls
	}
	if w.Lease.MaxTokens == 0 {
		w.Lease.MaxTokens = def.MaxTokens
	}
	if w.Lease.MaxApprovals == 0 {
		w.Lease.MaxApprovals = def.MaxApprovals
	}
	if w.Lease.MaxChildren == 0 {
		w.Lease.MaxChildren = def.MaxChildren
	}
	if w.Lease.MaxDepth == 0 {
		w.Lease.MaxDepth = def.MaxDepth
	}
	if w.Lease.DeadlineAt == "" {
		w.Lease.DeadlineAt = def.DeadlineAt
	}
	if w.CreatedAt == "" {
		w.CreatedAt = now.Format(time.RFC3339)
	}
	w.UpdatedAt = w.CreatedAt
	if err := w.Validate(); err != nil {
		return spv2.Work{}, spv2.ErrCode(spv2.CodeInvalidArgument, "work: "+err.Error(), false, nil)
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO works
		(id, root, parent, class, owner_kind, owner_id, agent_kind, agent_id, entry_kind, entry_id,
		 goal, status, created_at, updated_at, closed_at,
		 tools_left, tokens_left, approvals_left, children_left, depth_left,
		 max_tools, max_tokens, max_approvals, max_children, max_depth, deadline_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		w.ID, w.Root, w.Parent, w.Class, w.Owner.Kind, w.Owner.ID, w.Agent.Kind, w.Agent.ID,
		w.Entry.Kind, w.Entry.ID, w.Goal, w.Status, w.CreatedAt, w.UpdatedAt, "",
		w.Lease.MaxToolCalls, w.Lease.MaxTokens, w.Lease.MaxApprovals, w.Lease.MaxChildren, w.Lease.MaxDepth,
		w.Lease.MaxToolCalls, w.Lease.MaxTokens, w.Lease.MaxApprovals, w.Lease.MaxChildren, w.Lease.MaxDepth,
		w.Lease.DeadlineAt)
	if err != nil {
		return spv2.Work{}, fmt.Errorf("登记 work %s: %w", w.ID, err)
	}
	return s.GetWork(ctx, w.ID)
}

// ---------- 能力令牌随任务落账（第四步 D3-2） ----------
//
// reasoner 是无状态单步：触发后续步骤的是会话服务的唤醒，那时它拿不到最初那一帧的
// 能力令牌。令牌因此必须由账本保存：work_open 与每条用户消息入账时把帧头的令牌原样
// 写进 works.cap_token，step_open / work_get 的回执再把它带回给需要转发的调用方。
//
// 两处口径：
//   - 原样保存：令牌是凭据原文，不做任何规范化（验签对象是原样的 payload 字节）；
//   - 空令牌不覆盖：没有令牌的调用（reasoner 以 agent 身份写消息、内部维护调用）
//     说明「这次没人授权」，不是「把已有授权撤掉」——撤权的路径是令牌过期。

// SetWorkCapToken 把调用方帧头的能力令牌写进该 work；token 为空时什么都不做。
//
// work 不存在时回 not_found（不静默 no-op：写不进去的事实必须可见）。调用方都已先
// 确认过 work 存在（EnsureWork / authorizeTargetWork），这条错误只会在竞态或代码缺陷时出现。
func (s *Store) SetWorkCapToken(ctx context.Context, id, token string) error {
	return setWorkCapTokenVia(ctx, s.db, id, token)
}

func setWorkCapTokenVia(ctx context.Context, ex execer, id, token string) error {
	if token == "" {
		return nil
	}
	res, err := ex.ExecContext(ctx, `UPDATE works SET cap_token = ? WHERE id = ?`, token, id)
	if err != nil {
		return fmt.Errorf("写入 work %s 的能力令牌: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("写入 work %s 的能力令牌: %w", id, err)
	}
	if n == 0 {
		return spv2.ErrCode(spv2.CodeNotFound, "work "+id+" 不存在", false, nil)
	}
	return nil
}

// WorkCapToken 读该 work 当前的帧头能力令牌（空串 = 没有保存过，或保存的是空令牌）。
func (s *Store) WorkCapToken(ctx context.Context, id string) (string, error) {
	var token string
	err := s.db.QueryRowContext(ctx, `SELECT cap_token FROM works WHERE id = ?`, id).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", spv2.ErrCode(spv2.CodeNotFound, "work "+id+" 不存在", false, nil)
	}
	if err != nil {
		return "", fmt.Errorf("读取 work %s 的能力令牌: %w", id, err)
	}
	return token, nil
}

// GetWork 读取 work（含 lease 余额与参与者）。
func (s *Store) GetWork(ctx context.Context, id string) (spv2.Work, error) {
	var w spv2.Work
	var tools, tokens, approvals, children, depth int
	var maxTools, maxTokens, maxApprovals, maxChildren, maxDepth int
	err := s.db.QueryRowContext(ctx, `SELECT id, root, parent, class, owner_kind, owner_id,
		agent_kind, agent_id, entry_kind, entry_id, goal, status, created_at, updated_at, closed_at,
		tools_left, tokens_left, approvals_left, children_left, depth_left,
		max_tools, max_tokens, max_approvals, max_children, max_depth, deadline_at
		FROM works WHERE id = ?`, id).Scan(
		&w.ID, &w.Root, &w.Parent, &w.Class, &w.Owner.Kind, &w.Owner.ID,
		&w.Agent.Kind, &w.Agent.ID, &w.Entry.Kind, &w.Entry.ID, &w.Goal, &w.Status,
		&w.CreatedAt, &w.UpdatedAt, &w.ClosedAt,
		&tools, &tokens, &approvals, &children, &depth,
		&maxTools, &maxTokens, &maxApprovals, &maxChildren, &maxDepth, &w.Lease.DeadlineAt)
	if errors.Is(err, sql.ErrNoRows) {
		return spv2.Work{}, spv2.ErrCode(spv2.CodeNotFound, "work "+id+" 不存在", false, nil)
	}
	if err != nil {
		return spv2.Work{}, fmt.Errorf("读取 work %s: %w", id, err)
	}
	w.Lease.MaxToolCalls = maxTools
	w.Lease.MaxTokens = maxTokens
	w.Lease.MaxApprovals = maxApprovals
	w.Lease.MaxChildren = maxChildren
	w.Lease.MaxDepth = maxDepth
	parts, err := s.participants(ctx, id)
	if err != nil {
		return spv2.Work{}, err
	}
	w.Participants = parts
	return w, nil
}

func (s *Store) participants(ctx context.Context, id string) ([]spv2.Participant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, id, role, status FROM work_participants WHERE work_id = ? ORDER BY kind, id`, id)
	if err != nil {
		return nil, fmt.Errorf("读取 work %s 参与者: %w", id, err)
	}
	defer rows.Close()
	var out []spv2.Participant
	for rows.Next() {
		var p spv2.Participant
		if err := rows.Scan(&p.Actor.Kind, &p.Actor.ID, &p.Role, &p.Status); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AddParticipant 幂等加入参与者。
func (s *Store) AddParticipant(ctx context.Context, workID string, p spv2.Participant) error {
	if p.Actor.Kind == "" || p.Actor.ID == "" {
		return spv2.ErrCode(spv2.CodeInvalidArgument, "participant.actor 必填", false, nil)
	}
	if _, err := s.GetWork(ctx, workID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO work_participants (work_id, kind, id, role, status) VALUES (?,?,?,?,?)`,
		workID, p.Actor.Kind, p.Actor.ID, p.Role, p.Status)
	if err != nil {
		return fmt.Errorf("登记 work %s 参与者: %w", workID, err)
	}
	return nil
}

// UpdateStatus 按 §6.3 状态机改状态；非法转移回 conflict。
func (s *Store) UpdateStatus(ctx context.Context, id, status string) error {
	w, err := s.GetWork(ctx, id)
	if err != nil {
		return err
	}
	return s.UpdateStatusFrom(ctx, id, w.Status, status)
}

// UpdateStatusFrom 只推进刚刚核对过的状态。并发取消、完成或超时先提交时，
// 较早的读取结果不得覆盖新状态，调用方须根据最新事实决定下一步。
func (s *Store) UpdateStatusFrom(ctx context.Context, id, from, status string) error {
	if !spv2.CanTransition(from, status) {
		return spv2.ErrCode(spv2.CodeConflict, "work "+id+" 非法状态转移: "+from+" → "+status, false, nil)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	closed := ""
	if spv2.IsTerminal(status) {
		closed = now
	}
	res, err := s.db.ExecContext(ctx, `UPDATE works SET status = ?, updated_at = ?,
		closed_at = CASE WHEN ? = '' OR status = ? THEN closed_at ELSE ? END
		WHERE id = ? AND status = ?`, status, now, closed, status, closed, id, from)
	if err != nil {
		return fmt.Errorf("更新 work %s 状态: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("核对 work %s 状态更新: %w", id, err)
	}
	if n == 0 {
		return spv2.ErrCode(spv2.CodeConflict, "work "+id+" 状态已变化", false, nil)
	}
	return nil
}

// Charge 原子扣减租约；预算不足、过期、已 stalled 分别回 §8 错误码。
func (s *Store) Charge(ctx context.Context, id string, c spv2.Charge) (spv2.Remaining, error) {
	return s.charge(ctx, id, c, nil)
}

// DispatchRequest 指向本次工具扣减。补派发必须提供当前认领，只有声明
// 幂等的异步方法才有正的重发窗口。以开账时间为保守起点，重试不能延长。
type DispatchRequest struct {
	CallID  string
	ClaimID string
	TTLMS   int64
}

func (s *Store) ReserveDispatch(ctx context.Context, id string, req DispatchRequest) (spv2.Remaining, error) {
	if req.CallID == "" {
		return spv2.Remaining{}, spv2.ErrCode(spv2.CodeInvalidArgument, "派发缺少 call_id", false, nil)
	}
	return s.charge(ctx, id, spv2.Charge{ToolCalls: 1}, &req)
}

// reserveVia 与余额扣减共用事务。返回值指示该调用是否首次获得派发许可。
func reserveVia(ctx context.Context, tx *sql.Tx, work string, req DispatchRequest) (bool, error) {
	var sync bool
	var until int64
	var claim, lease, state, created string
	var retries int
	err := tx.QueryRowContext(ctx, `SELECT c.sync, COALESCE(c.redispatch_until_ms,-1),
		t.claim_id,t.lease_until,t.state,t.redispatch_count,c.created_at
		FROM calls c JOIN step_calls sc ON sc.call_id=c.id AND sc.work=c.work
		JOIN trigger_states t ON t.work=sc.work AND t.trigger_kind=sc.trigger_kind AND t.trigger_item=sc.trigger_item
		WHERE c.id=? AND c.work=? AND c.exec_state=? AND c.observe_state=? AND c.result_ref=''
		  AND NOT EXISTS (SELECT 1 FROM local_judgments j WHERE j.work=c.work AND j.call_id=c.id AND j.kind=?)`,
		req.CallID, work, CallExecCreated, CallObserveWaiting, JudgmentKindWaitExpired).Scan(&sync, &until, &claim, &lease, &state, &retries, &created)
	conflict := spv2.ErrCode(spv2.CodeConflict, "调用不可再次派发", false, nil)
	if errors.Is(err, sql.ErrNoRows) {
		return false, conflict
	}
	if err != nil {
		return false, fmt.Errorf("核对工具派发记录: %w", err)
	}
	now := time.Now()
	if req.ClaimID != "" {
		expires, ok := parseTS(lease)
		if req.ClaimID != claim || state != TriggerStateRunning || retries == 0 || !ok || !expires.After(now) {
			return false, conflict
		}
	} else if retries != 0 || state != TriggerStateCompleted {
		// 补派发已接手时，原进程里迟到的排队项不能再拿首次许可。
		return false, conflict
	}
	// 重试必须同时落在首次记录与当前声明的窗口内。无明确时长不推测。
	windowEnd := int64(-1)
	if !sync && req.TTLMS > 0 {
		if start, ok := parseTS(created); ok && !start.After(now) {
			windowEnd = start.UnixMilli() + min(req.TTLMS, time.Hour.Milliseconds())
		}
	}
	if until != 0 {
		if req.ClaimID == "" || min(until, windowEnd) <= now.UnixMilli() {
			return false, conflict
		}
		return false, nil
	}
	until = windowEnd
	res, err := tx.ExecContext(ctx, `UPDATE calls SET redispatch_until_ms=? WHERE work=? AND id=? AND redispatch_until_ms=0`, until, work, req.CallID)
	if err != nil {
		return false, fmt.Errorf("登记工具派发: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, err
	} else if n != 1 {
		return false, conflict
	}
	return true, nil
}

func (s *Store) charge(ctx context.Context, id string, c spv2.Charge, req *DispatchRequest) (spv2.Remaining, error) {
	if !nonnegativeCharge(c) {
		return spv2.Remaining{}, spv2.ErrCode(spv2.CodeInvalidArgument, "租约扣减量不能为负", false, nil)
	}
	// 状态、余额与回执必须来自同一笔事务，避免并发写入时把别人的余额当成自己的成功回执。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return spv2.Remaining{}, err
	}
	defer tx.Rollback()
	rem, status, err := leaseVia(ctx, tx, id)
	if err != nil {
		return spv2.Remaining{}, err
	}
	if req != nil {
		first, err := reserveVia(ctx, tx, id, *req)
		if err != nil {
			return rem, err
		}
		if !first {
			c.ToolCalls = 0
		}
	}
	if spv2.IsTerminal(status) {
		return rem, spv2.ErrCode(spv2.CodeConflict, "work "+id+" 已结束", false, nil)
	}
	if status == spv2.WorkStalled {
		return rem, spv2.ErrCode(spv2.CodeStalled, "work "+id+" 已 stalled（先 renew/resume）", false, nil)
	}
	if t, ok := parseTS(rem.DeadlineAt); ok && time.Now().After(t) {
		return rem, spv2.ErrCode(spv2.CodeDeadlineExceeded, "work "+id+" deadline exceeded", true, nil)
	}
	if req != nil && c.ToolCalls == 0 {
		// 复用旧许可，不写余额。状态和期限仍须检查。
		return rem, nil
	}
	if c.ToolCalls > rem.ToolCalls || c.Tokens > rem.Tokens || c.Approvals > rem.Approvals || c.Children > rem.Children || c.Depth > rem.Depth {
		return rem, spv2.ErrCode(spv2.CodeResourceExhausted, "work "+id+" lease 预算不足", true, nil)
	}
	res, err := tx.ExecContext(ctx, `UPDATE works SET tools_left = tools_left - ?, tokens_left = tokens_left - ?,
		approvals_left = approvals_left - ?, children_left = children_left - ?, depth_left = depth_left - ?
		WHERE id = ? AND tools_left >= ? AND tokens_left >= ? AND approvals_left >= ? AND children_left >= ? AND depth_left >= ?`,
		c.ToolCalls, c.Tokens, c.Approvals, c.Children, c.Depth, id,
		c.ToolCalls, c.Tokens, c.Approvals, c.Children, c.Depth)
	if err != nil {
		return spv2.Remaining{}, fmt.Errorf("扣减 work %s 租约: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return spv2.Remaining{}, err
	}
	if n == 0 {
		return rem, spv2.ErrCode(spv2.CodeResourceExhausted, "work "+id+" lease 预算不足", true, nil)
	}
	rem, _, err = leaseVia(ctx, tx, id)
	if err != nil {
		return spv2.Remaining{}, err
	}
	if err := tx.Commit(); err != nil {
		return spv2.Remaining{}, err
	}
	return rem, nil
}

func nonnegativeCharge(c spv2.Charge) bool {
	return c.ToolCalls >= 0 && c.Tokens >= 0 && c.Approvals >= 0 && c.Children >= 0 && c.Depth >= 0
}

// Release 归还租约（不超过初始上限）。
func (s *Store) Release(ctx context.Context, id string, c spv2.Charge) error {
	if !nonnegativeCharge(c) {
		return spv2.ErrCode(spv2.CodeInvalidArgument, "租约归还量不能为负", false, nil)
	}
	if _, err := s.GetWork(ctx, id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE works SET
		tools_left = MIN(tools_left + ?, max_tools),
		tokens_left = MIN(tokens_left + ?, max_tokens),
		approvals_left = MIN(approvals_left + ?, max_approvals),
		children_left = MIN(children_left + ?, max_children),
		depth_left = MIN(depth_left + ?, max_depth) WHERE id = ?`,
		c.ToolCalls, c.Tokens, c.Approvals, c.Children, c.Depth, id)
	if err != nil {
		return fmt.Errorf("归还 work %s 租约: %w", id, err)
	}
	return nil
}

// Remaining 读租约余额。
func (s *Store) Remaining(ctx context.Context, id string) (spv2.Remaining, error) {
	rem, _, err := leaseVia(ctx, s.db, id)
	return rem, err
}

func leaseVia(ctx context.Context, ex execer, id string) (spv2.Remaining, string, error) {
	var rem spv2.Remaining
	var status string
	err := ex.QueryRowContext(ctx, `SELECT deadline_at, tools_left, tokens_left, approvals_left, children_left, depth_left, status FROM works WHERE id = ?`, id).Scan(
		&rem.DeadlineAt, &rem.ToolCalls, &rem.Tokens, &rem.Approvals, &rem.Children, &rem.Depth, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return spv2.Remaining{}, "", spv2.ErrCode(spv2.CodeNotFound, "work "+id+" 不存在", false, nil)
	}
	if err != nil {
		return spv2.Remaining{}, "", fmt.Errorf("读取 work %s 租约: %w", id, err)
	}
	return rem, status, nil
}

func parseTS(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

// SweepExpired 执行 spec §6.9 的第 1 条维护规则：deadline 已过且未终态的 work → stalled。
// sweep 只做维护、不派活（memory 是账本 owner，不是中央调度器）。
func (s *Store) SweepExpired(ctx context.Context, now time.Time) (int, error) {
	ts := now.UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `UPDATE works SET status = ?, updated_at = ?
		WHERE status IN (?, ?, ?) AND deadline_at != "" AND deadline_at < ?`,
		spv2.WorkStalled, ts, spv2.WorkOpen, spv2.WorkRunning, spv2.WorkWaiting, ts)
	if err != nil {
		return 0, fmt.Errorf("sweep 过期 work: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// LatestWorkByConversation 返回会话里最近更新的 work 及其最近一条消息 id（M2 S2-2）。
// 门户的 retry / user_hold 只带 conversation_id，reasoner 经此解析出目标 work 与一个
// 已落库的 trigger.item。work 沿 works.task → tasks.conversation_id 归属；item 取该 work
// 最近一条消息（messages.work_id）。没有 work 时 ok=false；work 没有消息时 item 为空。
func (s *Store) LatestWorkByConversation(ctx context.Context, conversationID string) (work string, item string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT w.id FROM works w JOIN tasks t ON t.id = w.task
		 WHERE t.conversation_id = ? ORDER BY w.updated_at DESC, w.id DESC LIMIT 1`,
		conversationID).Scan(&work)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("按会话查最近 work: %w", err)
	}
	var id int64
	err = s.db.QueryRowContext(ctx,
		`SELECT id FROM messages WHERE work_id = ? ORDER BY seq DESC, id DESC LIMIT 1`, work).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return work, "", true, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("查 work %s 最近消息: %w", work, err)
	}
	return work, strconv.FormatInt(id, 10), true, nil
}
