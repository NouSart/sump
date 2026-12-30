package store

// 单步认领与提交（第三步 M2 S1a）：step_open / step_commit 的持久化状态机。
//
//   - ClaimTrigger：原子认领。completed 只回 ACK；他人持有未过期租约回 ErrTriggerConflict；
//     否则发新 ULID claim_id + 租约（lease_until），状态置 running。触发不存在时就地建行。
//   - CommitStepAtomic：先校验围栏（claim_id 必须等于当前存活租约的 claim_id），再在
//     **同一个事务**里落消息 / 开账 / 交付意图 / 催办并释放认领（lease_until 清空，
//     claim_id 保留作审计与重放围栏）。围栏不过一律 ErrTriggerConflict 且零副作用。
//     交付围栏：一个 work 同时至多一份待确认交付——非静默 final 落账前在同一事务内查
//     deliveries.state=pending，已有则 ErrTriggerConflict 且整事务回滚零副作用；前一份
//     交付经 CompleteTrigger 收口（sent）后下一份 final 才可落账。
//   - 重放：提交已落账（completed / completing 且 claim_id 匹配、租约已释放）时，
//     同一 claim_id 的再次提交返回既有事实（calls → state=exists；final → 原 deliver_id），
//     不重复写消息、不重复开账；outcome 种类与已落账事实不符仍回 conflict。
//
// outcome=failed（模型失败收口）：与其它 outcome 共用同一 claim_id/租约围栏，通过后在同一
// 事务里落 reasoning 失败原文（meta.step_failed=true）、收口触发 completed、把 work 合法
// 迁移到 stalled；租约已失 / 已被新认领推进 / 已由别的认领收口 → ErrTriggerConflict 零副作用。
//
// 开账去重键是 (work, trigger_kind, trigger_item, call_index)（step_calls 表）：
// 同一触发重放返回既有 call_id，不产生第二行 calls。call_id 的分配复用
// createCallVia（call_open 的同一份内部逻辑），不复制第二套。
//
// 催办计数落账本：同一 work 的 reminder 触发条数（trigger_states 里 kind=reminder 的行），
// 最多两条；超过后按「继续」在 reasoning 消息的 meta 里记账（参照 reasoner 收尾门禁语义）。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/spv2"
)

// ErrDeliveryNotFound 表示该 (work, trigger) 没有交付意图行。
var ErrDeliveryNotFound = errors.New("交付意图不存在")

// TriggerClaim 是 ClaimTrigger 的回执。
// CompletedAck=true 表示触发已 completed：只补 ACK，没有认领（ClaimID 为空）。
type TriggerClaim struct {
	State        string // running / completing / completed
	ClaimID      string
	LeaseUntil   time.Time
	CompletedAck bool
	Redispatch   bool // 已安排过补派发，迟到的回报不能让原触发重新推理。
}

// ClaimTrigger 原子认领一次触发（step_open 的持久化半边）。
// lease 必须为正；now 由调用方给（测试可控时钟）。
func (s *Store) ClaimTrigger(ctx context.Context, work, kind, item string, lease time.Duration, now time.Time) (TriggerClaim, error) {
	return s.claimTrigger(ctx, work, kind, item, lease, now, true)
}

// ClaimFreshTrigger 供尚未声明逐项许可的执行端使用。拒绝恢复时保留原认领状态。
func (s *Store) ClaimFreshTrigger(ctx context.Context, work, kind, item string, lease time.Duration, now time.Time) (TriggerClaim, error) {
	return s.claimTrigger(ctx, work, kind, item, lease, now, false)
}

func (s *Store) claimTrigger(ctx context.Context, work, kind, item string, lease time.Duration, now time.Time, allowRedispatch bool) (TriggerClaim, error) {
	if strings.TrimSpace(work) == "" || strings.TrimSpace(kind) == "" || strings.TrimSpace(item) == "" {
		return TriggerClaim{}, errors.New("ClaimTrigger: work / kind / item 必填")
	}
	if lease <= 0 {
		return TriggerClaim{}, fmt.Errorf("ClaimTrigger: 租约时长必须为正，收到 %s", lease)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TriggerClaim{}, fmt.Errorf("开始认领事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	state, _, leaseUntil, redispatchCount, err := triggerRowVia(ctx, tx, work, kind, item)
	if err != nil {
		return TriggerClaim{}, err
	}
	switch {
	case state == TriggerStateCompleted:
		// 已完成：只补 ACK，不重新组装、不发新认领。
		return TriggerClaim{State: state, CompletedAck: true}, nil
	case redispatchCount > 0 && !allowRedispatch:
		return TriggerClaim{}, fmt.Errorf("%w: 补派发需要逐项申请许可", ErrTriggerConflict)
	case state == TriggerStateRunning && leaseUntil.After(now):
		return TriggerClaim{}, fmt.Errorf("%w: 触发（%s/%s/%s）已被认领且租约未过期（至 %s）",
			ErrTriggerConflict, work, kind, item, leaseUntil.UTC().Format(time.RFC3339Nano))
	}
	if err := workClaimBusyVia(ctx, tx, work, kind, item, now); err != nil {
		return TriggerClaim{}, err
	}

	claimID := spv2.NewID()
	until := now.Add(lease)
	stamp := now.UTC().Format(time.RFC3339Nano)
	// completing 的触发被认领后仍保持 completing（交付还没被入口确认，
	// 认领只是为了重发同一 deliver_id；改成 running 会丢掉「待确认交付」这个事实）。
	nextState := TriggerStateRunning
	if state == TriggerStateCompleting {
		nextState = TriggerStateCompleting
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO trigger_states(work, trigger_kind, trigger_item, state, snapshot_id, completed_at, claim_id, lease_until, created_at, updated_at)
		 VALUES(?,?,?,?,NULL,NULL,?,?,?,?)
		 ON CONFLICT(work, trigger_kind, trigger_item) DO UPDATE SET
		   state       = excluded.state,
		   claim_id    = excluded.claim_id,
		   lease_until = excluded.lease_until,
		   updated_at  = excluded.updated_at`,
		work, kind, item, nextState, claimID, until.UTC().Format(time.RFC3339Nano), stamp, stamp); err != nil {
		return TriggerClaim{}, fmt.Errorf("认领触发（%s/%s/%s）: %w", work, kind, item, err)
	}
	if err := tx.Commit(); err != nil {
		return TriggerClaim{}, fmt.Errorf("提交认领: %w", err)
	}
	return TriggerClaim{State: nextState, ClaimID: claimID, LeaseUntil: until, Redispatch: redispatchCount > 0}, nil
}

// workClaimBusyVia 是 work 级认领互斥（ClaimTrigger 事务内、任何写入之前）：同一 work 的
// 其他触发只要持有未过期租约（running / completing 都算忙；lease_until 按时间解析比较，
// 不比字符串），或该 work 还有不属于本触发的待确认交付（deliveries.state=pending），就拒绝
// 本次认领——ErrTriggerConflict、零改写，原 pending 触发原样保留。自己触发的 completing
// 重认领（deliver 阶段重发同一 deliver_id）不受阻；已 sent 的交付不阻止（只认 pending）；
// 租约已过期不算忙（由对账重开）；work 已终态拒绝开新步。
func workClaimBusyVia(ctx context.Context, tx *sql.Tx, work, kind, item string, now time.Time) error {
	if err := checkTriggerWork(ctx, tx, work); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT trigger_kind, trigger_item, state, lease_until FROM trigger_states
		 WHERE work = ? AND NOT (trigger_kind = ? AND trigger_item = ?)`, work, kind, item)
	if err != nil {
		return fmt.Errorf("检查 work %s 的其他触发租约: %w", work, err)
	}
	type otherTrigger struct{ kind, item, state, lease string }
	var others []otherTrigger
	for rows.Next() {
		var r otherTrigger
		if err := rows.Scan(&r.kind, &r.item, &r.state, &r.lease); err != nil {
			rows.Close()
			return fmt.Errorf("读 work %s 的其他触发租约: %w", work, err)
		}
		others = append(others, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("遍历 work %s 的其他触发租约: %w", work, err)
	}
	rows.Close()
	for _, r := range others {
		if r.state != TriggerStateRunning && r.state != TriggerStateCompleting {
			continue
		}
		if strings.TrimSpace(r.lease) == "" {
			continue
		}
		until, err := parseSnapshotTime(r.lease)
		if err != nil {
			return fmt.Errorf("解析触发（%s/%s/%s）的 lease_until %q: %w", work, r.kind, r.item, r.lease, err)
		}
		if until.After(now) {
			return fmt.Errorf("%w: work %s 已被其他触发（%s/%s）认领且租约未过期（至 %s），暂不受理 %s/%s",
				ErrTriggerConflict, work, r.kind, r.item, until.UTC().Format(time.RFC3339Nano), kind, item)
		}
	}

	var pendingDeliverID string
	err = tx.QueryRowContext(ctx,
		`SELECT deliver_id FROM deliveries
		 WHERE work = ? AND state = ? AND NOT (trigger_kind = ? AND trigger_item = ?) LIMIT 1`,
		work, DeliveryStatePending, kind, item).Scan(&pendingDeliverID)
	switch {
	case err == nil:
		return fmt.Errorf("%w: work %s 有待确认交付（%s），暂不受理其他触发 %s/%s",
			ErrTriggerConflict, work, pendingDeliverID, kind, item)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("检查 work %s 的待确认交付: %w", work, err)
	}
	return nil
}

// NextPendingTrigger 返回该 work 最早的待处理触发（按 created_at, trigger_kind,
// trigger_item 排序）；没有时 ok=false。只读：提交后的交接 drain 用这一排序口径。
func (s *Store) NextPendingTrigger(ctx context.Context, work string) (kind, item string, ok bool, err error) {
	if strings.TrimSpace(work) == "" {
		return "", "", false, errors.New("NextPendingTrigger: work 必填")
	}
	err = s.db.QueryRowContext(ctx,
		`SELECT trigger_kind, trigger_item FROM trigger_states
		 WHERE work = ? AND state = ? ORDER BY created_at, trigger_kind, trigger_item LIMIT 1`,
		work, TriggerStatePending).Scan(&kind, &item)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("读 work %s 的待处理触发: %w", work, err)
	}
	return kind, item, true, nil
}

// EnsureTriggerPending 把触发持久化为待处理（M2 S1b 的 wake 持久化半边）：
// 不存在时建为 pending（无认领、无租约）；已存在则原样保留——completed 不重新打开，
// running / completing 的既有围栏也不动。返回触发的当前状态（调用方据此决定要不要通知）。
func (s *Store) EnsureTriggerPending(ctx context.Context, work, kind, item string, now time.Time) (string, error) {
	if strings.TrimSpace(work) == "" || strings.TrimSpace(kind) == "" || strings.TrimSpace(item) == "" {
		return "", errors.New("EnsureTriggerPending: work / kind / item 必填")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("开始登记触发: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkTriggerWork(ctx, tx, work); err != nil {
		return "", err
	}
	if err := insertTriggerPendingVia(ctx, tx, work, kind, item, now); err != nil {
		return "", err
	}
	state, _, _, _, err := triggerRowVia(ctx, tx, work, kind, item)
	if err != nil {
		return "", err
	}
	return state, tx.Commit()
}

func insertTriggerPendingVia(ctx context.Context, ex execer, work, kind, item string, now time.Time) error {
	stamp := now.UTC().Format(time.RFC3339Nano)
	if _, err := ex.ExecContext(ctx,
		`INSERT INTO trigger_states(work, trigger_kind, trigger_item, state, snapshot_id, completed_at, claim_id, lease_until, created_at, updated_at)
		 VALUES(?,?,?,'pending',NULL,NULL,'','',?,?)
		 ON CONFLICT(work, trigger_kind, trigger_item) DO NOTHING`,
		work, kind, item, stamp, stamp); err != nil {
		return fmt.Errorf("持久化待处理触发（%s/%s/%s）: %w", work, kind, item, err)
	}
	return nil
}

// 入口检查和事务开始之间，work 也可能已取消或完成。
func checkTriggerWork(ctx context.Context, tx *sql.Tx, work string) error {
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM works WHERE id = ?`, work).Scan(&status); err != nil {
		return fmt.Errorf("读取工作 %s 的唤醒状态: %w", work, err)
	}
	if spv2.IsTerminal(status) {
		return fmt.Errorf("%w: work %s 已终态（%s）", ErrTriggerConflict, work, status)
	}
	return nil
}

// prepareWake 在写入消息的同一事务中检查工作状态和待收结果。
// 两个不同调用并发结束时，只有写下最后一份结果的事务能观察到整批收齐。
// 这里仅登记触发，事务提交后再由调用方发出通知。
func prepareWake(ctx context.Context, tx *sql.Tx, work, kind, item, policy string) (bool, error) {
	if err := checkTriggerWork(ctx, tx, work); err != nil {
		if errors.Is(err, ErrTriggerConflict) {
			// 迟到的补报仍可归档，但不能重新唤醒已经结束的任务。
			return false, nil
		}
		return false, err
	}
	if policy == CallWakeBatch {
		waiting, err := waitingForResults(ctx, tx, work)
		if err != nil || waiting {
			return false, err
		}
	}
	if err := insertTriggerPendingVia(ctx, tx, work, kind, item, time.Now()); err != nil {
		return false, err
	}
	return true, nil
}

// ensureTriggerPendingVia 是 EnsureTriggerPending 的事务内等价形态：同一 SQL 与
// ON CONFLICT DO NOTHING 语义（已存在原样保留，completed 不重新打开），只是改用调用方的
// SQLite 事务，供「判断行＋judgment 触发」同事务写入；校验与返回值口径同外层函数。
func ensureTriggerPendingVia(ctx context.Context, tx *sql.Tx, work, kind, item string, now time.Time) (string, error) {
	if strings.TrimSpace(work) == "" || strings.TrimSpace(kind) == "" || strings.TrimSpace(item) == "" {
		return "", errors.New("EnsureTriggerPending: work / kind / item 必填")
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO trigger_states(work, trigger_kind, trigger_item, state, snapshot_id, completed_at, claim_id, lease_until, created_at, updated_at)
		 VALUES(?,?,?,'pending',NULL,NULL,'','',?,?)
		 ON CONFLICT(work, trigger_kind, trigger_item) DO NOTHING`,
		work, kind, item, stamp, stamp); err != nil {
		return "", fmt.Errorf("持久化待处理触发（%s/%s/%s）: %w", work, kind, item, err)
	}
	state, _, _, _, err := triggerRowVia(ctx, tx, work, kind, item)
	if err != nil {
		return "", err
	}
	return state, nil
}

// TriggerLease 读触发的认领围栏（claim_id / lease_until；无记录时全空）。只读。
func (s *Store) TriggerLease(ctx context.Context, work, kind, item string) (claimID, leaseUntil string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT claim_id, lease_until FROM trigger_states
		 WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		work, kind, item).Scan(&claimID, &leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("读取触发认领（%s/%s/%s）: %w", work, kind, item, err)
	}
	return claimID, leaseUntil, nil
}

// triggerRowVia 读触发行的状态与围栏（ex 可以是库句柄或事务句柄）。
// 无记录时 state 为空串（调用方按待处理处理）。
func triggerRowVia(ctx context.Context, ex execer, work, kind, item string) (state, claimID string, leaseUntil time.Time, retries int, err error) {
	var lease string
	err = ex.QueryRowContext(ctx,
		`SELECT state, claim_id, lease_until, redispatch_count FROM trigger_states
		 WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		work, kind, item).Scan(&state, &claimID, &lease, &retries)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", time.Time{}, 0, nil
	}
	if err != nil {
		return "", "", time.Time{}, 0, fmt.Errorf("读取触发状态（%s/%s/%s）: %w", work, kind, item, err)
	}
	if lease != "" {
		t, perr := parseSnapshotTime(lease)
		if perr != nil {
			return "", "", time.Time{}, 0, fmt.Errorf("解析触发（%s/%s/%s）的 lease_until %q: %w", work, kind, item, lease, perr)
		}
		leaseUntil = t
	}
	return state, claimID, leaseUntil, retries, nil
}

// ---------- step_commit ----------

// StepCallInput 是 outcome=calls 里一次工具调用的开账输入。
// Name 是模型侧工具名（service__action）；Trace 是给人看的轨迹原文；
// Arguments 是 JSON 参数原文（进 meta，供组装回灌）。
type StepCallInput struct {
	Service   string
	Action    string
	Name      string
	Arguments string
	Trace     string
	// M2 S1b：派发选项，开账时随 calls 行落库（wake 空 = each）。
	Wake  string
	Sync  bool
	Input []byte
}

// StepJudgementInput 是判定（protocol.StepJudgement 的持久化形态；meta 里按 snake_case 落）。
type StepJudgementInput struct {
	Status string `json:"status"` // done / continue
	Title  string `json:"title,omitempty"`
	Note   string `json:"note,omitempty"`
	Silent bool   `json:"silent,omitempty"`
}

// StepCommitInput 是 step_commit 单事务落账的全部事实（server 层准备好后传入）。
type StepCommitInput struct {
	Work        string
	TriggerKind string
	TriggerItem string
	ClaimID     string

	ConversationID string
	TaskID         string

	Reasoning         string // 思考文本（空 = 不写）
	OutcomeKind       string // calls / final / parked
	Text              string // calls 伴随文本 / final 正文 / parked 文本
	Silent            bool   // final：静默收尾
	Reason            string // parked：停车原因
	Calls             []StepCallInput
	Judgement         *StepJudgementInput
	UntrackedDispatch bool // 未采用逐项派发许可的提交，恢复时只能核实结果。
	// DeliverPayload 是 final 非静默时的 deliver 载荷（msgpack 字节，原样落 deliveries.payload）。
	DeliverPayload []byte
	Now            time.Time
}

// StepCallReceipt 是一次工具调用的开账回执：State 取 new / exists。
type StepCallReceipt struct {
	Index  int
	CallID string
	State  string
}

// StepCommitReceipt 是 step_commit 的回执。Replayed=true 表示本次是已落账提交的重放，
// 没有新写入；ReminderItem 是 parked 缺判定时登记的催办触发 item（空 = 未登记）。
type StepCommitReceipt struct {
	Calls        []StepCallReceipt
	DeliverID    string
	Replayed     bool
	ReminderItem string
}

// CommitStepAtomic 校验围栏后在单事务里落账本步结果并释放认领。
// 围栏不过（claim_id 不匹配 / 租约过期 / 状态不对）一律 ErrTriggerConflict 且零副作用。
func (s *Store) CommitStepAtomic(ctx context.Context, in StepCommitInput) (StepCommitReceipt, error) {
	if strings.TrimSpace(in.Work) == "" || strings.TrimSpace(in.TriggerKind) == "" || strings.TrimSpace(in.TriggerItem) == "" {
		return StepCommitReceipt{}, errors.New("CommitStepAtomic: work / trigger 必填")
	}
	if strings.TrimSpace(in.ClaimID) == "" {
		return StepCommitReceipt{}, errors.New("CommitStepAtomic: claim_id 必填")
	}
	if strings.TrimSpace(in.ConversationID) == "" {
		return StepCommitReceipt{}, errors.New("CommitStepAtomic: conversation_id 必填")
	}
	switch in.OutcomeKind {
	case "calls":
		if len(in.Calls) == 0 {
			return StepCommitReceipt{}, errors.New("CommitStepAtomic: outcome=calls 必须带 tool_calls")
		}
	case "final":
		if !in.Silent && len(in.DeliverPayload) == 0 {
			return StepCommitReceipt{}, errors.New("CommitStepAtomic: outcome=final 非静默必须带交付载荷")
		}
	case "parked":
	case "failed":
		if strings.TrimSpace(in.Text) == "" {
			return StepCommitReceipt{}, errors.New("CommitStepAtomic: outcome=failed 必须带失败原文 text")
		}
	default:
		return StepCommitReceipt{}, fmt.Errorf("CommitStepAtomic: outcome 种类 %q 非法（calls|final|parked|failed）", in.OutcomeKind)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return StepCommitReceipt{}, fmt.Errorf("开始提交事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	state, claimID, leaseUntil, retries, err := triggerRowVia(ctx, tx, in.Work, in.TriggerKind, in.TriggerItem)
	if err != nil {
		return StepCommitReceipt{}, err
	}
	// 恢复沿用原调用账本，不能凭补派发认领重新提交新一步。
	if retries > 0 {
		return StepCommitReceipt{}, fmt.Errorf("%w: 补派发认领不能提交新结果", ErrTriggerConflict)
	}
	live := state == TriggerStateRunning && claimID == in.ClaimID && leaseUntil.After(in.Now)
	if !live {
		// 重放：提交已落账并释放认领（lease_until 清空），同一 claim_id 再来只回既有事实。
		if (state == TriggerStateCompleted || state == TriggerStateCompleting) && claimID == in.ClaimID && leaseUntil.IsZero() {
			return s.replayStepCommit(ctx, tx, in)
		}
		return StepCommitReceipt{}, fmt.Errorf("%w: 触发（%s/%s/%s）的认领围栏不匹配（state=%s，claim 过期或不属于本次提交）",
			ErrTriggerConflict, in.Work, in.TriggerKind, in.TriggerItem, state)
	}

	if err := checkTriggerWork(ctx, tx, in.Work); err != nil {
		return StepCommitReceipt{}, err
	}
	if in.OutcomeKind == "final" && !in.Silent {
		var existing string
		err := tx.QueryRowContext(ctx,
			`SELECT deliver_id FROM deliveries WHERE work = ? AND state = ? LIMIT 1`,
			in.Work, DeliveryStatePending).Scan(&existing)
		switch {
		case err == nil:
			return StepCommitReceipt{}, fmt.Errorf("%w: work %s 已有待确认的交付（%s），不能再落第二份 final",
				ErrTriggerConflict, in.Work, existing)
		case !errors.Is(err, sql.ErrNoRows):
			return StepCommitReceipt{}, fmt.Errorf("检查 work %s 的待确认交付: %w", in.Work, err)
		}
	}
	if in.OutcomeKind == "final" && in.Silent {
		var existing string
		err := tx.QueryRowContext(ctx,
			`SELECT deliver_id FROM deliveries WHERE work = ? AND state = ? LIMIT 1`,
			in.Work, DeliveryStatePending).Scan(&existing)
		switch {
		case err == nil:
			return StepCommitReceipt{}, fmt.Errorf("%w: work %s 仍有待确认的交付（%s），静默收口不能跨过它",
				ErrTriggerConflict, in.Work, existing)
		case !errors.Is(err, sql.ErrNoRows):
			return StepCommitReceipt{}, fmt.Errorf("检查 work %s 的待确认交付: %w", in.Work, err)
		}
	}

	now := in.Now.UTC().Format(time.RFC3339Nano)
	var out StepCommitReceipt

	if strings.TrimSpace(in.Reasoning) != "" {
		if _, _, _, err := insertMessageV2(ctx, tx, V2RecordInput{
			ConversationID: in.ConversationID, Role: "assistant", Kind: "reasoning",
			Content: in.Reasoning, TaskID: in.TaskID, WorkID: in.Work, Visibility: "work",
		}); err != nil {
			return StepCommitReceipt{}, fmt.Errorf("落 reasoning 消息: %w", err)
		}
	}

	switch in.OutcomeKind {
	case "calls":
		out, err = s.commitCalls(ctx, tx, in, now)
	case "final":
		out, err = s.commitFinal(ctx, tx, in, now)
	case "parked":
		out, err = s.commitParked(ctx, tx, in, now)
	case "failed":
		out, err = s.commitFailed(ctx, tx, in, now)
	}
	if err != nil {
		return StepCommitReceipt{}, err
	}

	// 三个分支都至少落一条消息：会话活跃时间与消息同进同退。
	if err := touchConversationVia(ctx, tx, in.ConversationID, in.Now); err != nil {
		return StepCommitReceipt{}, fmt.Errorf("刷新会话 %s 的活跃时间: %w", in.ConversationID, err)
	}
	if err := tx.Commit(); err != nil {
		return StepCommitReceipt{}, fmt.Errorf("提交 step_commit: %w", err)
	}
	return out, nil
}

// replayStepCommit 是已落账提交的重放路径：只读既有事实，零写入。
// outcome 种类与已落账事实不符（如已开账却改口 final）仍回 conflict。
func (s *Store) replayStepCommit(ctx context.Context, tx *sql.Tx, in StepCommitInput) (StepCommitReceipt, error) {
	rows, err := listStepCallsVia(ctx, tx, in.Work, in.TriggerKind, in.TriggerItem)
	if err != nil {
		return StepCommitReceipt{}, err
	}
	dlv, dlvErr := getDeliveryVia(ctx, tx, in.Work, in.TriggerKind, in.TriggerItem)
	hasDelivery := dlvErr == nil
	if dlvErr != nil && !errors.Is(dlvErr, ErrDeliveryNotFound) {
		return StepCommitReceipt{}, dlvErr
	}
	if len(rows) > 0 && in.OutcomeKind != "calls" {
		return StepCommitReceipt{}, fmt.Errorf("%w: 触发（%s/%s/%s）已按 calls 落账，重放不得改口 %s",
			ErrTriggerConflict, in.Work, in.TriggerKind, in.TriggerItem, in.OutcomeKind)
	}
	if hasDelivery && in.OutcomeKind != "final" {
		return StepCommitReceipt{}, fmt.Errorf("%w: 触发（%s/%s/%s）已按 final 落账，重放不得改口 %s",
			ErrTriggerConflict, in.Work, in.TriggerKind, in.TriggerItem, in.OutcomeKind)
	}
	out := StepCommitReceipt{Replayed: true}
	switch in.OutcomeKind {
	case "calls":
		if len(rows) != len(in.Calls) {
			return StepCommitReceipt{}, fmt.Errorf("%w: 触发（%s/%s/%s）已开账 %d 个调用，重放带来 %d 个",
				ErrTriggerConflict, in.Work, in.TriggerKind, in.TriggerItem, len(rows), len(in.Calls))
		}
		for _, r := range rows {
			out.Calls = append(out.Calls, StepCallReceipt{Index: r.index, CallID: r.callID, State: "exists"})
		}
	case "final":
		if hasDelivery {
			out.DeliverID = dlv.DeliverID
		}
	}
	return out, nil
}

// commitCalls 落 assistant 消息 + 工具调用轨迹 + calls 行，触发置 completed。
func (s *Store) commitCalls(ctx context.Context, tx *sql.Tx, in StepCommitInput, now string) (StepCommitReceipt, error) {
	var out StepCommitReceipt
	// 预检只拒绝整批已明确超额的提交。每次实际派发仍由 lease_charge 扣减。
	rem, _, err := leaseVia(ctx, tx, in.Work)
	if err != nil {
		return out, err
	}
	if len(in.Calls) > rem.ToolCalls {
		return out, spv2.ErrCode(spv2.CodeResourceExhausted,
			fmt.Sprintf("本步需要 %d 次工具调用，剩余 %d 次", len(in.Calls), rem.ToolCalls),
			true, map[string]any{"tool_calls": rem.ToolCalls})
	}
	if strings.TrimSpace(in.Text) != "" {
		if _, _, _, err := insertMessageV2(ctx, tx, V2RecordInput{
			ConversationID: in.ConversationID, Role: "assistant", Kind: "assistant",
			Content: in.Text, Meta: judgementMeta(nil, in.Judgement), TaskID: in.TaskID, WorkID: in.Work, Visibility: "work",
		}); err != nil {
			return out, fmt.Errorf("落 assistant 消息: %w", err)
		}
	}
	for i, c := range in.Calls {
		var existing string
		err := tx.QueryRowContext(ctx,
			`SELECT call_id FROM step_calls WHERE work = ? AND trigger_kind = ? AND trigger_item = ? AND call_index = ?`,
			in.Work, in.TriggerKind, in.TriggerItem, i).Scan(&existing)
		if err == nil {
			out.Calls = append(out.Calls, StepCallReceipt{Index: i, CallID: existing, State: "exists"})
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return out, fmt.Errorf("查开账去重键: %w", err)
		}
		// 异步调用（sync=false，对应名册 long_running）可暂停，与 call_open 的
		// pausable=long_running 同口径；同步调用由 agent 本步执行，不可暂停。
		callID, err := createCallVia(ctx, tx, in.Work, c.Service, c.Action, CallModeOnce, !c.Sync, 0, 0,
			CallOptions{Wake: c.Wake, Sync: c.Sync, Input: c.Input, Untracked: in.UntrackedDispatch})
		if err != nil {
			return out, fmt.Errorf("为工具调用 %d 开账: %w", i, err)
		}
		trace := c.Trace
		if strings.TrimSpace(trace) == "" {
			trace = c.Name + " " + c.Arguments
		}
		meta := map[string]any{"tool": c.Name, "call_id": callID, "arguments": c.Arguments}
		if i == 0 && in.Judgement != nil && strings.TrimSpace(in.Text) == "" {
			// 没有伴随 assistant 文本时，判定记在首条工具轨迹的 meta 里（只记一份）。
			meta["judgement"] = in.Judgement
		}
		if _, _, _, err := insertMessageV2(ctx, tx, V2RecordInput{
			ConversationID: in.ConversationID, Role: "assistant", Kind: "tool_call",
			Content: trace, Meta: metaJSON(meta), TaskID: in.TaskID, WorkID: in.Work, Visibility: "work",
		}); err != nil {
			return out, fmt.Errorf("落工具调用轨迹 %d: %w", i, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO step_calls(work, trigger_kind, trigger_item, call_index, call_id, created_at) VALUES(?,?,?,?,?,?)`,
			in.Work, in.TriggerKind, in.TriggerItem, i, callID, now); err != nil {
			return out, fmt.Errorf("记开账去重键 %d: %w", i, err)
		}
		out.Calls = append(out.Calls, StepCallReceipt{Index: i, CallID: callID, State: "new"})
	}
	if err := finishTriggerVia(ctx, tx, in, TriggerStateCompleted, now); err != nil {
		return out, err
	}
	return out, nil
}

// commitFinal 落 assistant 消息与交付意图行；静默收尾不建交付意图、直接收口。
// 静默文本按 reasoner 的既有语义落 reasoning（它没有对任何人说过这句话）。
func (s *Store) commitFinal(ctx context.Context, tx *sql.Tx, in StepCommitInput, now string) (StepCommitReceipt, error) {
	var out StepCommitReceipt
	kind := "assistant"
	meta := map[string]any{}
	if in.Judgement != nil {
		meta["judgement"] = in.Judgement
	}
	if in.Silent {
		kind = "reasoning"
		meta["silent"] = true
	}
	if _, _, _, err := insertMessageV2(ctx, tx, V2RecordInput{
		ConversationID: in.ConversationID, Role: "assistant", Kind: kind,
		Content: in.Text, Meta: metaJSON(meta), TaskID: in.TaskID, WorkID: in.Work, Visibility: "work",
	}); err != nil {
		return out, fmt.Errorf("落 final 消息: %w", err)
	}
	if in.Silent {
		if err := finishTriggerVia(ctx, tx, in, TriggerStateCompleted, now); err != nil {
			return out, err
		}
		if err := finishWorkDoneVia(ctx, tx, in.Work, in.Now); err != nil {
			return out, err
		}
		return out, nil
	}
	deliverID := DeliveryIDFor(in.Work, in.TriggerKind, in.TriggerItem)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO deliveries(deliver_id, work, trigger_kind, trigger_item, payload, state, created_at, updated_at)
		 VALUES(?,?,?,?,?,'pending',?,?)
		 ON CONFLICT(deliver_id) DO NOTHING`,
		deliverID, in.Work, in.TriggerKind, in.TriggerItem, in.DeliverPayload, now, now); err != nil {
		return out, fmt.Errorf("落交付意图 %s: %w", deliverID, err)
	}
	out.DeliverID = deliverID
	if err := finishTriggerVia(ctx, tx, in, TriggerStateCompleting, now); err != nil {
		return out, err
	}
	return out, nil
}

// commitParked 落 reasoning 消息；缺判定时登记催办（同一 work 最多两次，
// 超过后按「继续」在 meta 里记账）；触发置 completed。
func (s *Store) commitParked(ctx context.Context, tx *sql.Tx, in StepCommitInput, now string) (StepCommitReceipt, error) {
	var out StepCommitReceipt
	judgement := in.Judgement
	remind := false
	if judgement == nil {
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind = 'reminder'`,
			in.Work).Scan(&n); err != nil {
			return out, fmt.Errorf("统计催办次数: %w", err)
		}
		if n < 2 {
			remind = true
		} else {
			judgement = &StepJudgementInput{Status: "continue", Note: "两次催办仍未判定，按继续记账"}
		}
	}
	content := in.Text
	if strings.TrimSpace(content) == "" {
		content = in.Reason
	}
	meta := map[string]any{"parked_reason": in.Reason}
	if judgement != nil {
		meta["judgement"] = judgement
	}
	itemID, _, _, err := insertMessageV2(ctx, tx, V2RecordInput{
		ConversationID: in.ConversationID, Role: "assistant", Kind: "reasoning",
		Content: content, Meta: metaJSON(meta), TaskID: in.TaskID, WorkID: in.Work, Visibility: "work",
	})
	if err != nil {
		return out, fmt.Errorf("落 parked reasoning 消息: %w", err)
	}
	if remind {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO trigger_states(work, trigger_kind, trigger_item, state, snapshot_id, completed_at, claim_id, lease_until, created_at, updated_at)
			 VALUES(?, 'reminder', ?, 'pending', NULL, NULL, '', '', ?, ?)`,
			in.Work, itemID, now, now); err != nil {
			return out, fmt.Errorf("登记催办触发: %w", err)
		}
		out.ReminderItem = itemID
	}
	if err := finishTriggerVia(ctx, tx, in, TriggerStateCompleted, now); err != nil {
		return out, err
	}
	return out, nil
}

// commitFailed 落本步失败（outcome=failed，仅存活租约 + claim_id 匹配的提交能走到这里）：
// 失败原文以 reasoning 消息入账（meta.step_failed=true）、触发收口 completed、work 经
// 合法迁移置 stalled，全部在同一事务里；迟到的失败在 CommitStepAtomic 围栏处即被拒且
// 零副作用。work 已终态或当前状态不允许迁移到 stalled 时回 ErrTriggerConflict 并整事务回滚。
func (s *Store) commitFailed(ctx context.Context, tx *sql.Tx, in StepCommitInput, now string) (StepCommitReceipt, error) {
	var out StepCommitReceipt
	if _, _, _, err := insertMessageV2(ctx, tx, V2RecordInput{
		ConversationID: in.ConversationID, Role: "assistant", Kind: "reasoning",
		Content: in.Text, Meta: metaJSON(map[string]any{"step_failed": true}), TaskID: in.TaskID, WorkID: in.Work, Visibility: "work",
	}); err != nil {
		return out, fmt.Errorf("落失败原文: %w", err)
	}
	if err := finishTriggerVia(ctx, tx, in, TriggerStateCompleted, now); err != nil {
		return out, err
	}
	if err := stallWorkVia(ctx, tx, in.Work, in.Now); err != nil {
		return out, err
	}
	return out, nil
}

// stallWorkVia 在事务内把 work 合法迁移到 stalled：已 stalled 幂等不动；终态或迁移表
// 不允许的源状态回 ErrTriggerConflict（调用方整事务回滚）。updated_at 与 UpdateStatus 同格式。
func stallWorkVia(ctx context.Context, tx *sql.Tx, work string, now time.Time) error {
	var status string
	err := tx.QueryRowContext(ctx, `SELECT status FROM works WHERE id = ?`, work).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: work %s 不存在，失败收口不能置 stalled", ErrTriggerConflict, work)
	}
	if err != nil {
		return fmt.Errorf("读 work %s 状态: %w", work, err)
	}
	if status == spv2.WorkStalled {
		return nil
	}
	if spv2.IsTerminal(status) || !spv2.CanTransition(status, spv2.WorkStalled) {
		return fmt.Errorf("%w: work %s 当前状态 %s，失败收口不能置 stalled", ErrTriggerConflict, work, status)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE works SET status = ?, updated_at = ? WHERE id = ?`,
		spv2.WorkStalled, now.UTC().Format(time.RFC3339), work); err != nil {
		return fmt.Errorf("work %s 置 stalled: %w", work, err)
	}
	return nil
}

// finishWorkDoneVia 在事务内把 work 经合法迁移收口到 done（与 workFinishDone 同一迁移表）：
// running→done 直达；waiting / stalled / open 先回 running 再 done；orphaned 直达 done。
// 已 done 幂等不动；其它终态回 ErrTriggerConflict（调用方整事务回滚）。时间格式同 UpdateStatus。
func finishWorkDoneVia(ctx context.Context, tx *sql.Tx, work string, at time.Time) error {
	var status string
	err := tx.QueryRowContext(ctx, `SELECT status FROM works WHERE id = ?`, work).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: work %s 不存在，不能收口 done", ErrTriggerConflict, work)
	}
	if err != nil {
		return fmt.Errorf("读 work %s 状态: %w", work, err)
	}
	if status == spv2.WorkDone {
		return nil
	}
	if spv2.IsTerminal(status) {
		return fmt.Errorf("%w: work %s 已终态（%s），不能收口 done", ErrTriggerConflict, work, status)
	}
	ts := at.UTC().Format(time.RFC3339)
	if status != spv2.WorkRunning && !spv2.CanTransition(status, spv2.WorkDone) {
		if !spv2.CanTransition(status, spv2.WorkRunning) {
			return fmt.Errorf("%w: work %s 状态 %s 无法经合法迁移到 done", ErrTriggerConflict, work, status)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE works SET status = ?, updated_at = ? WHERE id = ?`, spv2.WorkRunning, ts, work); err != nil {
			return fmt.Errorf("work %s 置 running: %w", work, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE works SET status = ?, updated_at = ?, closed_at = ? WHERE id = ?`,
		spv2.WorkDone, ts, ts, work); err != nil {
		return fmt.Errorf("work %s 置 done: %w", work, err)
	}
	return nil
}

// finishTriggerVia 收口本步：置目标状态并释放认领（lease_until 清空；claim_id 保留，
// 供审计与同 claim 重放围栏）。completed_at 只在 completed 时落。
func finishTriggerVia(ctx context.Context, tx *sql.Tx, in StepCommitInput, state, now string) error {
	var completedAt any
	if state == TriggerStateCompleted {
		completedAt = now
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE trigger_states SET state = ?, completed_at = COALESCE(?, completed_at), lease_until = '', updated_at = ?
		 WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		state, completedAt, now, in.Work, in.TriggerKind, in.TriggerItem); err != nil {
		return fmt.Errorf("收口触发（%s/%s/%s → %s）: %w", in.Work, in.TriggerKind, in.TriggerItem, state, err)
	}
	return nil
}

// judgementMeta 把判定（可空）合进 meta JSON；base 可空。全空时返回空串。
func judgementMeta(base map[string]any, j *StepJudgementInput) string {
	if base == nil {
		base = map[string]any{}
	}
	if j != nil {
		base["judgement"] = j
	}
	return metaJSON(base)
}

// metaJSON 把 meta 序列化成 JSON 文本（空 map → 空串，与既有记录口径一致）。
func metaJSON(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(raw)
}

// ---------- 交付意图 ----------

// DeliveryRow 是 deliveries 表的一行。
type DeliveryRow struct {
	DeliverID   string
	Work        string
	TriggerKind string
	TriggerItem string
	Payload     []byte
	State       string
	CreatedAt   string
	UpdatedAt   string
}

// DeliveryIDFor 由 (work, trigger) 确定交付意图 id：同一触发重发永远是同一个 id
// （reasoner 发 deliver 时以它作幂等键，入口侧按键去重）。
func DeliveryIDFor(work, kind, item string) string {
	sum := sha256.Sum256([]byte(work + "\x00" + kind + "\x00" + item))
	return "dlv-" + hex.EncodeToString(sum[:])
}

// GetDelivery 按触发读交付意图；没有行时返回 ErrDeliveryNotFound。
func (s *Store) GetDelivery(ctx context.Context, work, kind, item string) (DeliveryRow, error) {
	return getDeliveryVia(ctx, s.db, work, kind, item)
}

// DeliveryStatePending 是交付意图的「待确认」状态（建表默认值）：交付已落账、还没
// 经 trigger_complete 收口。同一 work 同时至多一份待确认交付（第二份 final 被围栏拒绝）。
const DeliveryStatePending = "pending"

// DeliveryStateSent 是交付意图的「已发送」状态（M2 S1c）：trigger_complete 收口
// completing 触发时落；pending（建表默认值）表示交付已落账、还没送达入口。
const DeliveryStateSent = "sent"

// completeDeliveryVia 把 completing 的触发收口为 completed，把交付意图行标为已发送，并把
// work 经合法迁移收口到 done（M2 S1c：reasoner 交付成功后调 trigger_complete）。三者在
// 同一事务里同进同退——不存在「交付已 sent、trigger 已 completed、work 还 running」的窗口。
// 已 completed 幂等成功（并发收口 / 重试）；completing 却没有交付意图行是显式冲突
// （不静默收口一个不存在的交付）；其它状态一律 ErrTriggerConflict 且零副作用。
func (s *Store) completeDeliveryVia(ctx context.Context, work, kind, item string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始交付收口事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	state, _, _, _, err := triggerRowVia(ctx, tx, work, kind, item)
	if err != nil {
		return err
	}
	if state == TriggerStateCompleted {
		return nil
	}
	if state != TriggerStateCompleting {
		return fmt.Errorf("触发（%s/%s/%s）当前状态 %s，不能按交付收口: %w", work, kind, item, state, ErrTriggerConflict)
	}
	row, err := getDeliveryVia(ctx, tx, work, kind, item)
	if errors.Is(err, ErrDeliveryNotFound) {
		return fmt.Errorf("触发（%s/%s/%s）处于 completing 但没有交付意图行: %w", work, kind, item, ErrTriggerConflict)
	}
	if err != nil {
		return err
	}
	nowTS := time.Now().UTC()
	now := nowTS.Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		`UPDATE deliveries SET state = ?, updated_at = ? WHERE deliver_id = ?`,
		DeliveryStateSent, now, row.DeliverID); err != nil {
		return fmt.Errorf("标交付意图 %s 为已发送: %w", row.DeliverID, err)
	}
	// 收口同时释放认领（lease_until 清空；claim_id 保留作审计），与 finishTriggerVia 同口径。
	if _, err := tx.ExecContext(ctx,
		`UPDATE trigger_states SET state = ?, completed_at = ?, lease_until = '', updated_at = ?
		 WHERE work = ? AND trigger_kind = ? AND trigger_item = ? AND state = ?`,
		TriggerStateCompleted, now, now, work, kind, item, TriggerStateCompleting); err != nil {
		return fmt.Errorf("收口触发（%s/%s/%s → completed）: %w", work, kind, item, err)
	}
	// 交付 sent、触发 completed、work→done 同一事务：关掉「已 sent 但 work 仍 running」窗口。
	if err := finishWorkDoneVia(ctx, tx, work, nowTS); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交交付收口: %w", err)
	}
	return nil
}

// UnacceptedStepCalls 列举该触发「已开账、未受理」的调用（M2 S1c 补派发的数据来源）：
// step_calls 去重键联 calls 行，exec 仍停在 created（受理补报会推进 created→running）。
// 跳过已经有等待到期判断的调用。按开账下标排序，重发不得换 call_id 或 Input。
func (s *Store) UnacceptedStepCalls(ctx context.Context, work, kind, item string) ([]CallRow, error) {
	rows, err := s.db.QueryContext(ctx, selectCallSQL+
		` JOIN step_calls sc ON sc.call_id = c.id
		 WHERE sc.work = ? AND sc.trigger_kind = ? AND sc.trigger_item = ? AND c.exec_state = ?
		   AND NOT EXISTS (SELECT 1 FROM local_judgments j WHERE j.work = c.work AND j.call_id = c.id AND j.kind = ?)
		 ORDER BY sc.call_index`, work, kind, item, CallExecCreated, JudgmentKindWaitExpired)
	if err != nil {
		return nil, fmt.Errorf("列举触发（%s/%s/%s）的未受理调用: %w", work, kind, item, err)
	}
	defer func() { _ = rows.Close() }()
	var out []CallRow
	for rows.Next() {
		r, err := scanCallRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func getDeliveryVia(ctx context.Context, ex execer, work, kind, item string) (DeliveryRow, error) {
	var out DeliveryRow
	err := ex.QueryRowContext(ctx,
		`SELECT deliver_id, work, trigger_kind, trigger_item, payload, state, created_at, updated_at
		 FROM deliveries WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		work, kind, item).Scan(&out.DeliverID, &out.Work, &out.TriggerKind, &out.TriggerItem,
		&out.Payload, &out.State, &out.CreatedAt, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DeliveryRow{}, fmt.Errorf("%w: %s/%s/%s", ErrDeliveryNotFound, work, kind, item)
	}
	if err != nil {
		return DeliveryRow{}, fmt.Errorf("读取交付意图（%s/%s/%s）: %w", work, kind, item, err)
	}
	return out, nil
}

// ---------- 开账去重键 ----------

type stepCallRow struct {
	index  int
	callID string
}

func listStepCallsVia(ctx context.Context, tx *sql.Tx, work, kind, item string) ([]stepCallRow, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT call_index, call_id FROM step_calls
		 WHERE work = ? AND trigger_kind = ? AND trigger_item = ? ORDER BY call_index`,
		work, kind, item)
	if err != nil {
		return nil, fmt.Errorf("列举开账去重键: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []stepCallRow
	for rows.Next() {
		var r stepCallRow
		if err := rows.Scan(&r.index, &r.callID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------- 任务范围组装的读路径 ----------

// RecentMessagesByTask 取某任务最近的消息（跨该任务的全部 work，按 seq 升序返回）。
// work_id 为空的行不属于任何 work（R-014 T4），不进来。limit<=0 用默认 50。
func (s *Store) RecentMessagesByTask(ctx context.Context, taskID string, limit int) ([]MessageRow, error) {
	return s.ContextMessages(ctx, "", taskID, "", recentLimit(limit))
}

// CountWorksOfTask 统计登记到该任务的 work 数（step_open 回执的来源范围说明用）。
func (s *Store) CountWorksOfTask(ctx context.Context, taskID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM works WHERE task = ?`, taskID).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计任务 %s 的 work 数: %w", taskID, err)
	}
	return n, nil
}
