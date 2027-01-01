package store

// 调用账本（S-001 §3.0.2 / §3.4 / §4.5 / §5.1）：call 行、两维状态机、control 幂等记录
// 与常驻目录。这里只做 memory 的持久化与状态校验，不承担执行语义：
//
//   - `created` 是本地意图（call_open 之后、owner 受理之前），不是执行超时；
//   - pause / resume 必须等 owner 确认（会话层注入的 owner 客户端），因此 store **不提供**
//     「直接把状态写成 paused」的快捷入口——那等于允许调用方本地假装控制成功；
//   - calls 表没有 task / owner / instance 列：task 与 owner 从 works 行联表解析，
//     conversation_id 再从 tasks 行取（GetCall / ListResident 都带上）；instance 在当前
//     schema 与协议里都没有落点，不预留列。
//
// 两维状态机（S-001 §5.1）：
//
//	observe: waiting / not_waiting / closed
//	exec:    created / running / paused / done / failed / cancelled / unknown
//
// 状态转移只有 canObserve / canExec 一个口径：补报（record_v2.go 的 applyReportToCall）
// 与本文件的 SetCallState 共用它们，不复制第二套判定。非法转移一律返回 ErrCallConflict
// （哨兵，调用方用 errors.Is 判定）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/spv2"
)

const (
	CallObserveWaiting    = "waiting"
	CallObserveNotWaiting = "not_waiting"
	CallObserveClosed     = "closed"

	CallExecCreated   = "created"
	CallExecRunning   = "running"
	CallExecPaused    = "paused"
	CallExecDone      = "done"
	CallExecFailed    = "failed"
	CallExecCancelled = "cancelled"
	CallExecUnknown   = "unknown"

	CallPhaseDone      = "done"
	CallPhaseFailed    = "failed"
	CallPhaseTimeout   = "timeout"
	CallPhaseCancelled = "cancelled"
	CallPhaseOrphaned  = "orphaned"
	CallPhaseUnknown   = "unknown"

	// 仅用于本地账本：执行已结束，结果仍在等待，或已到期未收到。
	CallReasonReportPending = "report_pending"
	// 执行端明确结束本地观察，远端执行结果未确认。
	CallReasonOutcomeUnknown = "outcome_unknown"
	// 开账后直到派发期限仍无受理证据。
	CallReasonDispatchUnconfirmed = "dispatch_unconfirmed"

	CallModeOnce     = "once"
	CallModeResident = "resident"

	// 补报唤醒策略（M2 S1b）：each = 每条非重复补报即唤醒；
	// batch = 该 work 的调用全部收齐结果或结束观察才唤醒。空值按 each 处理。
	CallWakeEach  = "each"
	CallWakeBatch = "batch"
)

// 调用账本的哨兵错误。非法状态转移一律用 ErrCallConflict 包裹（%w）。
var (
	ErrCallConflict    = errors.New("call 状态冲突")
	ErrCallNotFound    = errors.New("call 不存在")
	ErrControlNotFound = errors.New("call 控制记录不存在")
)

// CallRow 是 calls 表的一行。
//
// Owner / Task / ConversationID 来自联表（calls 表没有这些列）：owner 与 task 取 works 行，
// conversation_id 再沿 works.task 取 tasks 行。它们不是 calls 自己的字段，因此只读，
// 写入永远经由 works / tasks。
type CallRow struct {
	ID             string
	Work           string
	Task           string // works.task（work 关联的任务；可为空）
	ConversationID string // tasks.conversation_id（work 没挂 task 或任务行缺失时为空）
	Owner          string // works.owner_id（常驻目录的隔离键）
	Service        string
	Action         string
	Mode           string
	Pausable       bool

	TTLMS          int64
	ExecDeadlineMS int64

	RemoteItemID      string // 受理后回填；受理前为空
	HandleAmbiguous   bool   // 同一服务的其他调用也登记或报告了该句柄
	Observe           string
	Exec              string
	Phase             string // 空 = NULL（不写 phase）
	Reason            string
	ResultRef         string
	RemoteMayContinue bool

	// M2 S1b 的派发选项（call_open / step_commit 开账时写入，之后只读）：
	// Wake 是补报唤醒策略（each/batch）；Sync 标记同步调用；
	// Input 是派发载荷原样（msgpack 字节，供对账补派发；nil = 未保存）。
	Wake  string
	Sync  bool
	Input []byte

	// 0 表示尚未派发，正值是异步幂等重发截止时间。旧账本或不可重发的调用读作 -1。
	RedispatchUntilMS int64

	CreatedAt string
	UpdatedAt string
}

// CanDispatch 只判断原调用是否有安全派发的依据，最终许可仍由扣减事务裁定。
func (r CallRow) CanDispatch(now time.Time) bool {
	return r.RedispatchUntilMS == 0 || (!r.Sync && r.RedispatchUntilMS > now.UnixMilli())
}

// CallOptions 是开账时的派发选项（M2 S1b）。零值 = each / 非同步 / 不保存派发载荷。
type CallOptions struct {
	Wake      string // each / batch（空 = each）
	Sync      bool
	Input     []byte // 派发载荷原样（msgpack 字节，不改写）
	Untracked bool   // 调用方未使用逐项派发许可，不能推断它尚未发送。
}

// ControlRow 是 call_controls 表的一行（control_id 幂等记录）。
type ControlRow struct {
	ControlID string
	CallID    string
	Work      string
	Op        string
	TTLMS     int64
	Observe   string
	Exec      string
	Reason    string
	Result    string // 首次回执的 JSON（observe/exec/reason），空 = 尚未落库
	CreatedAt string
	UpdatedAt string
}

// ControlResult 是控制操作的首次回执（持久化在 call_controls 的 observe/exec/reason）。
// PutControl 返回的 result 字符串就是这个结构的 JSON：同 control_id 重放时原样返回首次结果。
type ControlResult struct {
	Observe string `json:"observe"`
	Exec    string `json:"exec"`
	Reason  string `json:"reason"`
}

// callTimestamp 固定 9 位小数（纳秒），保证字符串排序 = 时间排序。
func callTimestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------- 状态机 ----------

func validObserve(s string) bool {
	switch s {
	case CallObserveWaiting, CallObserveNotWaiting, CallObserveClosed:
		return true
	}
	return false
}

func validExec(s string) bool {
	switch s {
	case CallExecCreated, CallExecRunning, CallExecPaused, CallExecDone,
		CallExecFailed, CallExecCancelled, CallExecUnknown:
		return true
	}
	return false
}

func validPhase(s string) bool {
	switch s {
	case "", CallPhaseDone, CallPhaseFailed, CallPhaseTimeout,
		CallPhaseCancelled, CallPhaseOrphaned, CallPhaseUnknown:
		return true
	}
	return false
}

// canObserve 判断观察维转移是否合法；closed 是终态，不允许再打开。
func canObserve(from, to string) bool {
	if from == to {
		return true
	}
	switch from {
	case CallObserveWaiting:
		return to == CallObserveNotWaiting || to == CallObserveClosed
	case CallObserveNotWaiting:
		// 对账拿到 owner 的确定答案后可以重新回到等待；closed 之后不行。
		return to == CallObserveWaiting || to == CallObserveClosed
	default:
		return false
	}
}

// canExec 判断执行维转移是否合法（S-001 §5.1）。
// 关键约束：created 不能直接 done（没执行过就不能有结果）；cancelled 不能再 running。
func canExec(from, to string) bool {
	if from == to {
		return true
	}
	switch from {
	case CallExecCreated:
		// 本地意图：只能被派发、本地取消，或对账后变成不可判定。
		return to == CallExecRunning || to == CallExecCancelled || to == CallExecUnknown
	case CallExecRunning:
		return to == CallExecPaused || to == CallExecDone || to == CallExecFailed ||
			to == CallExecCancelled || to == CallExecUnknown
	case CallExecPaused:
		return to == CallExecRunning || to == CallExecCancelled || to == CallExecUnknown
	case CallExecUnknown:
		// 对账可以修正为任意真实状态；但不能退回 created（本地意图只属于派发前）。
		return to == CallExecRunning || to == CallExecPaused || to == CallExecDone ||
			to == CallExecFailed || to == CallExecCancelled
	default:
		// done / failed / cancelled 是终态；对账仍可能把它们修正为 unknown。
		return to == CallExecUnknown
	}
}

// ---------- 调用生命周期 ----------

// CreateCall 在派发前分配 call_id 并落一条本地意图（observe=waiting、exec=created、
// phase=NULL，S-001 §3.0.2 / §4.5）。
//
// 只接受 work / service / action / mode / pausable / 两个时限：task 与 owner 由 works
// 联表解析，不需要调用方声明，也就不存在「调用方声明与账本不一致」这个可撒谎的入口。
func (s *Store) CreateCall(ctx context.Context, work, service, action, mode string,
	pausable bool, ttlMS, execDeadlineMS int64) (string, error) {
	return createCallVia(ctx, s.db, work, service, action, mode, pausable, ttlMS, execDeadlineMS, CallOptions{})
}

// CreateCallWithOptions 是带派发选项的开账入口（M2 S1b）：wake / sync / input
// 随 calls 行落库。CreateCall 是它的零选项便捷形态（旧调用方行为不变）。
func (s *Store) CreateCallWithOptions(ctx context.Context, work, service, action, mode string,
	pausable bool, ttlMS, execDeadlineMS int64, opts CallOptions) (string, error) {
	return createCallVia(ctx, s.db, work, service, action, mode, pausable, ttlMS, execDeadlineMS, opts)
}

// createCallVia 是 CreateCall 的实现，ex 可以是库句柄或事务句柄：
// step_commit（M2 S1a）在单事务里为每个工具调用开账，必须与消息 / 触发状态同进同退，
// 不能复制第二份开账逻辑。opts 是 M2 S1b 的派发选项（wake/sync/input）。
func createCallVia(ctx context.Context, ex execer, work, service, action, mode string,
	pausable bool, ttlMS, execDeadlineMS int64, opts CallOptions) (string, error) {
	work = strings.TrimSpace(work)
	service = strings.TrimSpace(service)
	action = strings.TrimSpace(action)
	if work == "" {
		return "", errors.New("call_open: work 必填")
	}
	if service == "" {
		return "", errors.New("call_open: service 必填")
	}
	if ttlMS < 0 || execDeadlineMS < 0 {
		return "", fmt.Errorf("call_open: ttl_ms / exec_deadline_ms 不能为负（收到 %d / %d）", ttlMS, execDeadlineMS)
	}
	if mode == "" {
		mode = CallModeOnce
	}
	if mode != CallModeOnce && mode != CallModeResident {
		return "", fmt.Errorf("call_open: mode %q 非法（once|resident）", mode)
	}
	wake := strings.TrimSpace(opts.Wake)
	if wake == "" {
		wake = CallWakeEach
	}
	if wake != CallWakeEach && wake != CallWakeBatch {
		return "", fmt.Errorf("call_open: wake %q 非法（each|batch）", opts.Wake)
	}

	// calls 没有外键：不查 work 就会留下无主调用（= 第二份真相）。
	var n int
	if err := ex.QueryRowContext(ctx, `SELECT COUNT(*) FROM works WHERE id = ?`, work).Scan(&n); err != nil {
		return "", fmt.Errorf("call_open: 检查 work %s: %w", work, err)
	}
	if n == 0 {
		return "", fmt.Errorf("%w: %s", ErrWorkNotFound, work)
	}

	now := callTimestamp()
	id := spv2.NewID()
	var inputArg any // nil → SQL NULL（未保存派发载荷）
	if len(opts.Input) > 0 {
		inputArg = opts.Input
	}
	var until any
	if !opts.Untracked {
		until = 0
	}
	if _, err := ex.ExecContext(ctx, `INSERT INTO calls
		(id, work, service, action, mode, pausable, ttl_ms, exec_deadline_ms, remote_item_id,
		 observe_state, exec_state, phase, reason, result_ref, remote_may_continue, wake, sync, redispatch_until_ms, input, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,NULL,?,?,NULL,'','',0,?,?,?,?,?,?)`,
		id, work, service, action, mode, btoi(pausable), ttlMS, execDeadlineMS,
		CallObserveWaiting, CallExecCreated, wake, btoi(opts.Sync), until, inputArg, now, now); err != nil {
		return "", fmt.Errorf("创建 call %s: %w", id, err)
	}
	return id, nil
}

// 回执保留验签原文，索引和比对时才按 applyRemoteItem 的 strings.TrimSpace 去掉两端
// Unicode White_Space。SQLite 默认 trim 只去掉 ASCII 空格。显式转为 TEXT，
// 与 calls.remote_item_id 类型一致，避免按服务扫描全部回执。
const receiptHandle = `CAST(trim(remote_item_id, char(9,10,11,12,13,32,133,160,5760,
	8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288)) AS TEXT)`

// 只有能推进账本的执行端回执才提供绑定证据，进展消息和代理代报不参与。
const ownerReceipt = `source_kind = '` + SourceKindOwnerTool + `' AND remote_item_id <> ''
	AND ((final = 0 AND phase IN ('accepted','approved'))
		OR (final = 1 AND phase IN ('done','failed','timeout','cancelled','outcome_unknown')))`

// owner_status / owner_control 只能指明服务和句柄。跨工作可以重复绑定，同工作第二条
// 绑定虽被唯一索引拦住，报告仍会入账。两处都要检查，不能只信最早绑定的调用。
const ambiguousHandle = `(EXISTS (SELECT 1 FROM calls other
	WHERE other.service = c.service AND other.remote_item_id = c.remote_item_id AND other.work <> c.work)
	OR EXISTS (SELECT 1 FROM report_receipts r WHERE ` + ownerReceipt + `
		AND r.source_service = c.service AND ` + receiptHandle + ` = c.remote_item_id AND r.call_id <> c.id))`

// 对账、补报和控制只用元数据。用 NULL 占据原输入列，与完整读取共用 scanCallRow。
const selectCallFields = `SELECT c.id, c.work, c.service, c.action, c.mode, c.pausable,
	c.ttl_ms, c.exec_deadline_ms, COALESCE(c.remote_item_id, ''), ` + ambiguousHandle + `, c.observe_state, c.exec_state,
	COALESCE(c.phase, ''), c.reason, c.result_ref, c.remote_may_continue, c.wake, c.sync, COALESCE(c.redispatch_until_ms, -1), `

// 未挂任务时仍保留调用，conversation_id 为空。
const callOrigin = `, c.created_at, c.updated_at,
	COALESCE(w.owner_id, ''), COALESCE(w.task, ''), COALESCE(t.conversation_id, '')
	FROM calls c
	LEFT JOIN works w ON w.id = c.work
	LEFT JOIN tasks t ON t.id = w.task`

const (
	selectCallSQL     = selectCallFields + "c.input" + callOrigin
	selectCallMetaSQL = selectCallFields + "NULL" + callOrigin
)

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCallRow(r rowScanner) (CallRow, error) {
	var out CallRow
	var pausable, remoteMayContinue, sync int
	if err := r.Scan(&out.ID, &out.Work, &out.Service, &out.Action, &out.Mode, &pausable,
		&out.TTLMS, &out.ExecDeadlineMS, &out.RemoteItemID, &out.HandleAmbiguous, &out.Observe, &out.Exec,
		&out.Phase, &out.Reason, &out.ResultRef, &remoteMayContinue, &out.Wake, &sync, &out.RedispatchUntilMS, &out.Input,
		&out.CreatedAt, &out.UpdatedAt,
		&out.Owner, &out.Task, &out.ConversationID); err != nil {
		return CallRow{}, err
	}
	out.Pausable = pausable != 0
	out.RemoteMayContinue = remoteMayContinue != 0
	out.Sync = sync != 0
	return out, nil
}

// DispatchTarget 只读开账后不变的工具标识，不为每次扣减复制整份输入载荷。
// 派发资格、认领和预算仍在 ReserveDispatch 的同一事务内检查。
func (s *Store) DispatchTarget(ctx context.Context, work, id string) (service, action string, sync bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT service, action, sync FROM calls WHERE work=? AND id=?", work, id).Scan(&service, &action, &sync)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrCallNotFound
	}
	return
}

// GetCall 读一条 call（含 works / tasks 联表的 owner / task / conversation_id）。
func (s *Store) GetCall(ctx context.Context, id string) (CallRow, error) {
	return s.getCall(ctx, id, selectCallSQL)
}

// GetCallMeta 只读取控制、补报和对账所需的调用信息，Input 恒为空。
func (s *Store) GetCallMeta(ctx context.Context, id string) (CallRow, error) {
	return s.getCall(ctx, id, selectCallMetaSQL)
}

func (s *Store) getCall(ctx context.Context, id, projection string) (CallRow, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return CallRow{}, fmt.Errorf("%w: id 必填", ErrCallNotFound)
	}
	out, err := scanCallRow(s.db.QueryRowContext(ctx, projection+` WHERE c.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return CallRow{}, fmt.Errorf("%w: %s", ErrCallNotFound, id)
	}
	if err != nil {
		return CallRow{}, fmt.Errorf("读取 call %s: %w", id, err)
	}
	return out, nil
}

// StatusRows 用一次读取核对整批归属，不加载工具输入。请求前后各取一次，
// 等待远端期间不占用连接。调用方按原始 id 顺序还原缺项和重复项。
func (s *Store) StatusRows(ctx context.Context, ids []string) (map[string]CallRow, error) {
	out := make(map[string]CallRow, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	marks := strings.Repeat("?,", len(ids)-1) + "?"
	rows, err := s.db.QueryContext(ctx, `SELECT c.id, c.work, c.service, COALESCE(c.remote_item_id, ''),
		c.observe_state, c.exec_state, COALESCE(c.phase, ''), c.updated_at, c.remote_may_continue, `+ambiguousHandle+`
		FROM calls c WHERE c.id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row CallRow
		if err := rows.Scan(&row.ID, &row.Work, &row.Service, &row.RemoteItemID,
			&row.Observe, &row.Exec, &row.Phase, &row.UpdatedAt, &row.RemoteMayContinue, &row.HandleAmbiguous); err != nil {
			return nil, err
		}
		out[row.ID] = row
	}
	return out, rows.Err()
}

// ---------- works.task 关联（call 账本解析 work → task 用） ----------

// LinkWorkTask 把 work 关联到一个已存在的 task（幂等；已关联别的 task 返回 ErrCallConflict）。
// 语义与 af6cfc8:src/memory/store/calls.go:629 一致：work 是归属键，一个 work 只能对上一个 task。
func (s *Store) LinkWorkTask(ctx context.Context, work, task string) error {
	work = strings.TrimSpace(work)
	task = strings.TrimSpace(task)
	if work == "" {
		return fmt.Errorf("%w: work id 必填", ErrWorkNotFound)
	}
	if task == "" {
		return fmt.Errorf("%w: task id 必填", ErrTaskNotFound)
	}
	// 先确认 work 存在：UPDATE 一行不存在会「成功改 0 行」，不能当成关联成功。
	var current string
	err := s.db.QueryRowContext(ctx, `SELECT task FROM works WHERE id = ?`, work).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrWorkNotFound, work)
	}
	if err != nil {
		return fmt.Errorf("读取 work %s 的任务: %w", work, err)
	}
	// 先确认 task 存在，再判断是否与既有归属冲突：不存在的 id 应报 ErrTaskNotFound，
	// 而不是拿「已关联别的 task」掩盖掉「这个 task 根本不存在」。
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id = ?`, task).Scan(&n); err != nil {
		return fmt.Errorf("检查 task %s: %w", task, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrTaskNotFound, task)
	}
	if current != "" && current != task {
		return fmt.Errorf("%w: work %s 已关联 task %s，不能再关联 %s", ErrCallConflict, work, current, task)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE works SET task = ?, updated_at = ? WHERE id = ?`,
		task, time.Now().UTC().Format(time.RFC3339), work); err != nil {
		return fmt.Errorf("关联 work %s → task %s: %w", work, task, err)
	}
	return nil
}

// SetCallState 按两维状态机更新状态；任何一维非法转移都返回 ErrCallConflict 且不落库。
// phase 为空串 = 写 NULL（S-001 §3.0.2：不可判定时「不写 phase」）。
func (s *Store) SetCallState(ctx context.Context, id, observe, exec, phase, reason string) error {
	return s.setCallState(ctx, id, observe, exec, phase, reason, nil)
}

// MergeOwnerState 只合并仍然属于同一调用快照的查询结果。
func (s *Store) MergeOwnerState(ctx context.Context, before CallRow, observe, exec, phase, reason string) error {
	return s.setCallState(ctx, before.ID, observe, exec, phase, reason, &before)
}

func (s *Store) setCallState(ctx context.Context, id, observe, exec, phase, reason string, before *CallRow) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id 必填", ErrCallNotFound)
	}
	if !validObserve(observe) {
		return fmt.Errorf("call %s: observe 取值非法 %q", id, observe)
	}
	if !validExec(exec) {
		return fmt.Errorf("call %s: exec 取值非法 %q", id, exec)
	}
	if !validPhase(phase) {
		return fmt.Errorf("call %s: phase 取值非法 %q", id, phase)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始 call 状态事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curObserve, curExec, curReason string
	query := `SELECT observe_state, exec_state, reason FROM calls c WHERE id = ?`
	args := []any{id}
	if before != nil {
		query += ` AND work = ? AND service = ? AND remote_item_id = ? AND updated_at = ?
			AND observe_state = ? AND exec_state = ? AND NOT ` + ambiguousHandle
		args = append(args, before.Work, before.Service, before.RemoteItemID, before.UpdatedAt, before.Observe, before.Exec)
	}
	err = tx.QueryRowContext(ctx, query, args...).Scan(&curObserve, &curExec, &curReason)
	if before != nil && errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: 查询目标或调用状态已变化", ErrCallConflict)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrCallNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("读取 call %s 状态: %w", id, err)
	}
	// 到期扫描读到 created 后，执行端仍可能抢先提交受理。running → unknown
	// 在普通对账中合法，但不能再由旧的派发到期判断触发。
	if reason == CallReasonDispatchUnconfirmed && curExec != CallExecCreated {
		return fmt.Errorf("%w: call %s 已离开待受理状态", ErrCallConflict, id)
	}
	if curObserve == CallObserveClosed && (reason == CallReasonReportPending || curReason == CallReasonOutcomeUnknown) {
		// 迟到的查询或控制响应不能恢复等待，也不能抹掉最终观察。真实结果仍可从补报路径归档。
		return fmt.Errorf("%w: call %s 已收口", ErrCallConflict, id)
	}
	if !canObserve(curObserve, observe) {
		return fmt.Errorf("%w: call %s observe %s → %s", ErrCallConflict, id, curObserve, observe)
	}
	// owner 直接回答终态也证明已受理。仍校验 created → running → 目标两跳，
	// 在同一事务提交，避免中间状态被并发补报或控制抢占。
	if before != nil && curExec == CallExecCreated && !canExec(curExec, exec) && canExec(curExec, CallExecRunning) {
		curExec = CallExecRunning
	}
	if !canExec(curExec, exec) {
		return fmt.Errorf("%w: call %s exec %s → %s", ErrCallConflict, id, curExec, exec)
	}

	var phaseArg any // nil → SQL NULL
	if phase != "" {
		phaseArg = phase
	}
	if _, err := tx.ExecContext(ctx, `UPDATE calls
		SET observe_state = ?, exec_state = ?, phase = ?, reason = ?, updated_at = ?
		WHERE id = ?`, observe, exec, phaseArg, reason, callTimestamp(), id); err != nil {
		return fmt.Errorf("更新 call %s 状态: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交 call %s 状态: %w", id, err)
	}
	return nil
}

// SetCallRemoteMayContinue 标记「取消已发出，但 owner 不可暂停、远端可能还在继续」
// （S-001 §3.4：不可暂停调用的 cancel）。
func (s *Store) SetCallRemoteMayContinue(ctx context.Context, id string, mayContinue bool) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: id 必填", ErrCallNotFound)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE calls SET remote_may_continue = ?, updated_at = ? WHERE id = ?`,
		btoi(mayContinue), callTimestamp(), id)
	if err != nil {
		return fmt.Errorf("更新 call %s remote_may_continue: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrCallNotFound, id)
	}
	return nil
}

// SetCallRemote 在 owner 受理后回填 remote_item_id（受理前为 NULL）。
// 同一 service + work 下重复回填同一个 remote id 会撞部分唯一索引，按 conflict 返回。
func (s *Store) SetCallRemote(ctx context.Context, id, remoteItemID string) error {
	id = strings.TrimSpace(id)
	remoteItemID = strings.TrimSpace(remoteItemID)
	if id == "" {
		return fmt.Errorf("%w: id 必填", ErrCallNotFound)
	}
	if remoteItemID == "" {
		return errors.New("SetCallRemote: remote_item_id 必填")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE calls SET remote_item_id = ?, updated_at = ? WHERE id = ?`,
		remoteItemID, callTimestamp(), id)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: remote_item_id %q 已被同一 service/work 的其它 call 占用", ErrCallConflict, remoteItemID)
		}
		return fmt.Errorf("回填 call %s remote_item_id: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrCallNotFound, id)
	}
	return nil
}

// ---------- call_controls（control_id 幂等） ----------

func encodeControlResult(observe, exec, reason string) (string, error) {
	raw, err := json.Marshal(ControlResult{Observe: observe, Exec: exec, Reason: reason})
	if err != nil {
		return "", fmt.Errorf("编码 control 回执: %w", err)
	}
	return string(raw), nil
}

// DecodeControlResult 解析 PutControl 返回的首次回执（JSON）。
func DecodeControlResult(raw string) (ControlResult, error) {
	var out ControlResult
	if strings.TrimSpace(raw) == "" {
		return out, errors.New("control 回执为空")
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return out, fmt.Errorf("解析 control 回执: %w", err)
	}
	return out, nil
}

// 取消只要求目标未结束、归属和受理句柄不变，允许与暂停、恢复交错。
// 暂停和恢复还要与发出请求时的状态一致，避免过期回执把新状态改回去。
const controlTarget = `id = ? AND work = ? AND COALESCE(remote_item_id, '') = ? AND result_ref = ''
		AND observe_state <> ? AND exec_state NOT IN (?, ?, ?)
		AND ((pausable = 0 AND ?) OR NOT ` + ambiguousHandle + `)
		AND (? OR (observe_state = ? AND exec_state = ? AND updated_at = ?))`

func (c CallRow) controlArgs(op string) []any {
	return []any{c.ID, c.Work, c.RemoteItemID, CallObserveClosed, CallExecDone, CallExecFailed, CallExecCancelled,
		op == "cancel", op == "cancel", c.Observe, c.Exec, c.UpdatedAt}
}

// ClaimControl 在一次写入中核对调用快照并独立提交占位。等待 owner 时不占用事务。
// 进程中断后，未决占位只允许核查，不允许自动重发。
func (s *Store) ClaimControl(ctx context.Context, controlID, op string, before CallRow) (bool, error) {
	now := callTimestamp()
	args := []any{controlID, op, now, now}
	res, err := s.db.ExecContext(ctx, `INSERT INTO call_controls
		(control_id, call_id, work, op, ttl_ms, observe, exec, reason, created_at, updated_at)
		SELECT ?, id, work, ?, 0, '', '', '', ?, ? FROM calls c
		WHERE `+controlTarget+` ON CONFLICT(control_id) DO NOTHING`, append(args, before.controlArgs(op)...)...)
	if err != nil {
		return false, fmt.Errorf("登记控制请求: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// PutControl 供只持有 call_id 的调用方使用。占位后用 SetControlResult 记录首次回执。
func (s *Store) PutControl(ctx context.Context, controlID, callID, op string) (string, bool, error) {
	controlID, callID, op = strings.TrimSpace(controlID), strings.TrimSpace(callID), strings.TrimSpace(op)
	if controlID == "" || callID == "" || op == "" {
		return "", false, errors.New("PutControl: control_id / call_id / op 必填")
	}
	before, err := s.GetCallMeta(ctx, callID)
	if err != nil {
		return "", false, err
	}
	claimed, err := s.ClaimControl(ctx, controlID, op, before)
	if err != nil || claimed {
		return "", false, err
	}
	row, ok, err := s.GetControl(ctx, controlID)
	if err != nil {
		return "", true, err
	}
	if !ok || row.CallID != callID || row.Op != op || row.Result == "" || row.Reason == ControlSuperseded {
		return "", true, fmt.Errorf("%w: 控制编号不可重放", ErrCallConflict)
	}
	return row.Result, true, nil
}

// ControlSuperseded 表示控制在途时账本已收口或快照已失效。重放仍返回冲突。
const ControlSuperseded = "control_superseded"

// ControlChange 将控制回执与对应的调用状态一起提交。
type ControlChange struct {
	ControlResult
	Phase             string
	RemoteMayContinue bool
}

// CommitControl 在一个短事务内合并当前账本与首次回执。只有持有匹配占位的请求能提交。
func (s *Store) CommitControl(ctx context.Context, controlID, op string, before CallRow, next ControlChange) error {
	if !canObserve(before.Observe, next.Observe) || !canExec(before.Exec, next.Exec) || !validPhase(next.Phase) {
		return fmt.Errorf("%w: 控制状态转移无效", ErrCallConflict)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := callTimestamp()
	applied, err := applyControl(ctx, tx, before, op, next, now)
	if err != nil {
		return fmt.Errorf("提交控制状态: %w", err)
	}
	if !applied {
		next.ControlResult = ControlResult{Reason: ControlSuperseded}
	}
	res, err := tx.ExecContext(ctx, `UPDATE call_controls SET observe = ?, exec = ?, reason = ?, updated_at = ?
		WHERE control_id = ? AND call_id = ? AND work = ? AND op = ? AND observe = '' AND exec = '' AND reason = ''`,
		next.Observe, next.Exec, next.Reason, now, controlID, before.ID, before.Work, op)
	if err != nil {
		return fmt.Errorf("提交控制回执: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("%w: 控制占位已失效", ErrCallConflict)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("%w: 控制返回前调用状态已变化", ErrCallConflict)
	}
	return nil
}

func applyControl(ctx context.Context, tx *sql.Tx, before CallRow, op string, next ControlChange, now string) (bool, error) {
	args := []any{next.Observe, next.Exec, next.Phase, next.Reason, op == "cancel", next.RemoteMayContinue, now}
	res, err := tx.ExecContext(ctx, `UPDATE calls AS c SET observe_state = ?, exec_state = ?, phase = NULLIF(?, ''), reason = ?,
		remote_may_continue = CASE WHEN ? THEN ? ELSE remote_may_continue END, updated_at = ?
		WHERE `+controlTarget, append(args, before.controlArgs(op)...)...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 1 || op != "cancel" || before.RemoteItemID == "" {
		return n == 1, err
	}

	// 两条已经在途的取消，只有明确的停止确认可以补齐先落库的未确认结果。
	// result_ref 非空时已收到最终观察，不允许再改动调用行。
	if next.Exec == CallExecCancelled {
		res, err := tx.ExecContext(ctx, `UPDATE calls AS c SET exec_state = ?, phase = ?, reason = ?, remote_may_continue = 0, updated_at = ?
		WHERE id = ? AND work = ? AND remote_item_id = ? AND observe_state = ? AND exec_state = ?
		  AND reason = 'cancel_unconfirmed' AND result_ref = '' AND NOT `+ambiguousHandle,
			next.Exec, next.Phase, next.Reason, now, before.ID, before.Work, before.RemoteItemID, CallObserveClosed, CallExecUnknown)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n == 1, err
	}
	// 执行端先报告结果未知，随后取消也未获确认。两者相容，仅保存控制回执。
	if next.Reason == "cancel_unconfirmed" {
		var matches bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM calls c
		WHERE id = ? AND work = ? AND remote_item_id = ? AND observe_state = ? AND exec_state = ?
		  AND reason = ? AND result_ref <> '' AND NOT `+ambiguousHandle+`)`,
			before.ID, before.Work, before.RemoteItemID, CallObserveClosed, CallExecUnknown, CallReasonOutcomeUnknown).Scan(&matches)
		return matches, err
	}
	return false, nil
}

// SetControlResult 落 control_id 的首次回执（observe/exec/reason）。
func (s *Store) SetControlResult(ctx context.Context, controlID, observe, exec, reason string) error {
	controlID = strings.TrimSpace(controlID)
	if controlID == "" {
		return fmt.Errorf("%w: control_id 必填", ErrControlNotFound)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE call_controls
		SET observe = ?, exec = ?, reason = ?, updated_at = ? WHERE control_id = ? AND observe = '' AND exec = '' AND reason = ''`,
		observe, exec, reason, callTimestamp(), controlID)
	if err != nil {
		return fmt.Errorf("更新 control %s 回执: %w", controlID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrControlNotFound, controlID)
	}
	return nil
}

// GetControl 读一条 control 记录；ok=false 表示 control_id 尚未出现过。
func (s *Store) GetControl(ctx context.Context, controlID string) (ControlRow, bool, error) {
	controlID = strings.TrimSpace(controlID)
	if controlID == "" {
		return ControlRow{}, false, nil
	}
	var out ControlRow
	var observe, exec, reason string
	err := s.db.QueryRowContext(ctx, `SELECT control_id, call_id, work, op, ttl_ms,
		observe, exec, reason, created_at, updated_at
		FROM call_controls WHERE control_id = ?`, controlID).Scan(
		&out.ControlID, &out.CallID, &out.Work, &out.Op, &out.TTLMS,
		&observe, &exec, &reason, &out.CreatedAt, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ControlRow{}, false, nil
	}
	if err != nil {
		return ControlRow{}, false, fmt.Errorf("读取 control %s: %w", controlID, err)
	}
	out.Observe, out.Exec, out.Reason = observe, exec, reason
	if observe != "" || exec != "" || reason != "" {
		out.Result, err = encodeControlResult(observe, exec, reason)
		if err != nil {
			return ControlRow{}, false, err
		}
	}
	return out, true, nil
}

// ---------- 常驻目录 ----------

// ListResident 列出某个 owner 名下的常驻调用（mode=resident，按 created_at 倒序）。
// owner 来自 works.owner_id（S-001 §9）；limit 默认 50、上限 200；
// cursor 是上一页最后一条 call id（下一页从它之后继续，空 = 第一页）。
// conversation_id 沿 works.task → tasks 联表带出（resident_list 的 origin_session 来源）；
// work 没挂 task 或任务行缺失时为空串，不报错。
func (s *Store) ListResident(ctx context.Context, owner string, limit int, cursor string) ([]CallRow, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, errors.New("ListResident: owner 必填")
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	query := selectCallSQL + ` WHERE c.mode = ? AND w.owner_id = ?`
	args := []any{CallModeResident, owner}
	if cursor = strings.TrimSpace(cursor); cursor != "" {
		// created_at 可能相同（同一纳秒），用 id 做稳定的二级游标。
		query += ` AND (c.created_at < (SELECT created_at FROM calls WHERE id = ?)
			OR (c.created_at = (SELECT created_at FROM calls WHERE id = ?) AND c.id < ?))`
		args = append(args, cursor, cursor, cursor)
	}
	query += ` ORDER BY c.created_at DESC, c.id DESC LIMIT ?`
	args = append(args, limit)
	return s.queryCalls(ctx, query, args...)
}

// ListCallsForReconcile 返回周期对账要看的 call：未关闭、且执行维不是终态（done / failed /
// cancelled 已是结果，不需要 owner 再回答）。只读；按 created_at 升序（老的先看）。
//
// 仅扫描元数据，派发载荷由 UnacceptedStepCalls 在恢复派发时单独读取。
func (s *Store) ListCallsForReconcile(ctx context.Context) ([]CallRow, error) {
	return s.queryCalls(ctx, selectCallMetaSQL+`
		WHERE c.observe_state != ? AND c.exec_state NOT IN (?, ?, ?)
		ORDER BY c.created_at ASC, c.id ASC`,
		CallObserveClosed, CallExecDone, CallExecFailed, CallExecCancelled)
}

// CountInFlightCalls 统计某 work 的在途调用数：
// 已开账、执行维未到终态（done / failed / cancelled 之外，含 created / running /
// paused / unknown）。批量唤醒另外考虑已执行完毕但还未收到结果的调用。
func (s *Store) CountInFlightCalls(ctx context.Context, work string) (int, error) {
	work = strings.TrimSpace(work)
	if work == "" {
		return 0, errors.New("CountInFlightCalls: work 必填")
	}
	return countInFlightCallsVia(ctx, s.db, work)
}

func countInFlightCallsVia(ctx context.Context, ex execer, work string) (int, error) {
	var n int
	if err := ex.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM calls WHERE work = ? AND exec_state NOT IN (?, ?, ?)`,
		work, CallExecDone, CallExecFailed, CallExecCancelled).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计 work %s 的在途调用: %w", work, err)
	}
	return n, nil
}

func (s *Store) queryCalls(ctx context.Context, query string, args ...any) ([]CallRow, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询 calls: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]CallRow, 0, 16)
	for rows.Next() {
		row, err := scanCallRow(rows)
		if err != nil {
			return nil, fmt.Errorf("读取 calls 行: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历 calls: %w", err)
	}
	return out, nil
}

// isUniqueViolation 判断 SQLite 唯一约束错误（modernc.org/sqlite 没暴露稳定错误码，
// 这里只看驱动错误文本；判断范围仅用于把冲突翻成 ErrCallConflict）。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToUpper(err.Error()), "UNIQUE CONSTRAINT FAILED")
}
