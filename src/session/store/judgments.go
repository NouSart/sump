package store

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

// 本地判断（local_judgments）只追加的存取逻辑：没有 UPDATE / DELETE 入口。
// 判断与可行动通知（trigger_states.kind='judgment', item=judgment_id）在同一 SQLite
// 事务内诞生；修订行只追加并指向 revises_id，不登记新的可行动触发。

const (
	JudgmentProducerSession = "session"
	JudgmentIDPrefix        = "session.judgment:"
	JudgmentTriggerKind     = "judgment"

	JudgmentKindWaitExpired      = "wait_expired"
	JudgmentKindExecutionUnknown = "execution_unknown"

	judgmentDispatchNotGranted = "dispatch_not_granted"

	JudgmentBasisPolicy           = "local_policy"
	JudgmentBasisCallState        = "call_state"
	JudgmentBasisL1Verified       = "l1_verified"
	JudgmentBasisL2SelfReport     = "l2_self_report"
	JudgmentBasisSignedVerified   = "signed_verified"
	JudgmentBasisUnsignedReport   = "unsigned_self_report"
	JudgmentBasisUnknownAttempt   = "unknown_attempt"
	JudgmentBasisLegacyHistory    = "legacy_history"
	JudgmentBasisSessionStatement = "session_assessment"
	JudgmentBasisWatermark        = "evidence_watermark"
	JudgmentBasisPriorJudgment    = "prior_judgment"
)

var (
	ErrJudgmentInvalid  = errors.New("本地判断输入非法")
	ErrJudgmentConflict = errors.New("本地判断修订链冲突")
)

// JudgmentBasisItem 是 basis_json 数组元素（与协议 LocalJudgmentBasis 同形）。
type JudgmentBasisItem struct {
	Category string `json:"category"`
	Summary  string `json:"summary,omitempty"`
	Ref      string `json:"ref,omitempty"`
	At       string `json:"at,omitempty"`
}

// JudgmentRow 是 local_judgments 的一行权威记录。
type JudgmentRow struct {
	JudgmentID        string
	IdempotencyKey    string
	Work              string
	CallID            string
	Kind              string
	Producer          string
	PolicyKey         string
	PolicyValue       string
	BasisJSON         string
	Uncertainty       string
	RecommendedAction string
	RevisesID         string
	CreatedAt         string
}

// JudgmentInput 是追加一条本地判断所需的业务事实；id 与幂等键由存储层生成。
type JudgmentInput struct {
	// 已收到受理或终态时，过期扫描不能再追加“未受理”的判断。
	CheckUnaccepted bool
	// 只有周期检查执行期限时使用，避免旧快照覆盖已经收到的结果或暂停状态。
	CheckDeadlineState bool
	Work               string
	CallID             string
	Kind               string
	PolicyKey          string
	PolicyValue        string
	Cause              string
	Summary            string
	DeadlineAt         string
	Uncertainty        string
	RecommendedAction  string
	RevisesID          string
	Now                time.Time
}

// JudgmentAppendResult 是追加结果：Created=false 表示同一幂等键已存在（返回旧行）。
type JudgmentAppendResult struct {
	Judgment     JudgmentRow
	Created      bool
	TriggerState string
}

type judgmentWatermark struct {
	CallState     string `json:"call_state"`
	ReceiptCount  int    `json:"receipt_count"`
	MaxReportSeq  int64  `json:"max_report_seq"`
	LatestReceipt string `json:"latest_receipt"`
	ReceiptDigest string `json:"receipt_digest"`
}

type judgmentKeyMaterial struct {
	Work        string            `json:"work"`
	CallID      string            `json:"call_id"`
	Kind        string            `json:"kind"`
	PolicyKey   string            `json:"policy_key"`
	PolicyValue string            `json:"policy_value"`
	Watermark   judgmentWatermark `json:"watermark"`
}

type judgmentReceiptEvidence struct {
	SourceService string
	ReportID      string
	ReportSeq     int64
	ItemID        string
	Phase         string
	Final         bool
	Provenance    string
	RawPhase      string
	RemoteItemID  string
	SignerKeyFP   string
	CreatedAt     string
}

type judgmentCallState struct {
	Observe          string
	Exec             string
	Phase            string
	Reason           string
	ResultRef        string
	RemoteItemID     string
	ExecDeadlineMS   int64
	UpdatedAt        string
	AwaitingDispatch bool
}

func nonEmptyJudgmentField(v string) bool { return strings.TrimSpace(v) != "" }

func validateJudgmentInput(in JudgmentInput) error {
	for _, f := range []struct {
		name string
		val  string
	}{
		{"work", in.Work}, {"kind", in.Kind}, {"policy_key", in.PolicyKey},
		{"policy_value", in.PolicyValue}, {"cause", in.Cause}, {"summary", in.Summary},
		{"uncertainty", in.Uncertainty}, {"recommended_action", in.RecommendedAction},
	} {
		if !nonEmptyJudgmentField(f.val) {
			return fmt.Errorf("%w: %s 必填", ErrJudgmentInvalid, f.name)
		}
	}
	return nil
}

func readJudgmentCallStateVia(ctx context.Context, tx *sql.Tx, work, callID string) (judgmentCallState, error) {
	var st judgmentCallState
	if strings.TrimSpace(callID) == "" {
		return st, nil
	}
	var phase, reason, resultRef, remote sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT observe_state, exec_state, phase, reason, result_ref, remote_item_id, exec_deadline_ms, updated_at,
		        CASE WHEN redispatch_until_ms = 0 AND EXISTS (
		            SELECT 1 FROM step_calls sc WHERE sc.work = c.work AND sc.call_id = c.id
		        ) THEN 1 ELSE 0 END
		   FROM calls c WHERE id = ? AND work = ?`, callID, work).
		Scan(&st.Observe, &st.Exec, &phase, &reason, &resultRef, &remote, &st.ExecDeadlineMS, &st.UpdatedAt, &st.AwaitingDispatch)
	if errors.Is(err, sql.ErrNoRows) {
		return st, fmt.Errorf("%w: call %s 不存在或不属于 work %s", ErrJudgmentInvalid, callID, work)
	}
	if err != nil {
		return st, fmt.Errorf("读取 call %s 的判断状态: %w", callID, err)
	}
	st.Phase, st.Reason, st.ResultRef, st.RemoteItemID = phase.String, reason.String, resultRef.String, remote.String
	return st, nil
}

func readJudgmentReceiptsVia(ctx context.Context, tx *sql.Tx, work, callID string) ([]judgmentReceiptEvidence, error) {
	if strings.TrimSpace(callID) == "" {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT source_service, report_id, report_seq, item_id, phase, final, COALESCE(provenance, ''),
		        COALESCE(raw_phase, ''), COALESCE(remote_item_id, ''), COALESCE(signer_key_fp, ''), created_at
		   FROM report_receipts WHERE work = ? AND call_id = ?
		  ORDER BY report_seq, source_service, report_id`, work, callID)
	if err != nil {
		return nil, fmt.Errorf("读取 call %s 的已入账回执: %w", callID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []judgmentReceiptEvidence
	for rows.Next() {
		var r judgmentReceiptEvidence
		var final int
		if err := rows.Scan(&r.SourceService, &r.ReportID, &r.ReportSeq, &r.ItemID, &r.Phase, &final,
			&r.Provenance, &r.RawPhase, &r.RemoteItemID, &r.SignerKeyFP, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("读取 call %s 的回执证据: %w", callID, err)
		}
		r.Final = final != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// watermarkForCallVia 从事务内的权威事实算证据水位：calls 观察/执行/相位元组＋
// 已入账回执的截止标识与全量身份摘要。新回执入账后水位必变。
func watermarkForCallVia(ctx context.Context, tx *sql.Tx, work, callID string) (judgmentWatermark, []judgmentReceiptEvidence, judgmentCallState, error) {
	callState, err := readJudgmentCallStateVia(ctx, tx, work, callID)
	if err != nil {
		return judgmentWatermark{}, nil, judgmentCallState{}, err
	}
	receipts, err := readJudgmentReceiptsVia(ctx, tx, work, callID)
	if err != nil {
		return judgmentWatermark{}, nil, judgmentCallState{}, err
	}
	wm := judgmentWatermark{
		CallState: fmt.Sprintf("observe=%s;exec=%s;phase=%s;reason=%s;result_ref=%s;remote_item_id=%s;exec_deadline_ms=%d;updated_at=%s",
			callState.Observe, callState.Exec, callState.Phase, callState.Reason, callState.ResultRef,
			callState.RemoteItemID, callState.ExecDeadlineMS, callState.UpdatedAt),
		ReceiptCount: len(receipts),
	}
	identity := make([]string, 0, len(receipts))
	for _, r := range receipts {
		if r.ReportSeq > wm.MaxReportSeq {
			wm.MaxReportSeq = r.ReportSeq
		}
		wm.LatestReceipt = fmt.Sprintf("%s/%s#%d@%s[%s]", r.SourceService, r.ReportID, r.ReportSeq, r.ItemID, r.Provenance)
		identity = append(identity, fmt.Sprintf("%s\x1f%s\x1f%d\x1f%s\x1f%s\x1f%t\x1f%s\x1f%s\x1f%s\x1f%s\x1f%s\x1f%s",
			r.SourceService, r.ReportID, r.ReportSeq, r.ItemID, r.Phase, r.Final, r.Provenance,
			r.RawPhase, r.RemoteItemID, r.SignerKeyFP, r.CreatedAt, r.ReportID))
	}
	raw, err := json.Marshal(identity)
	if err != nil {
		return judgmentWatermark{}, nil, judgmentCallState{}, err
	}
	sum := sha256.Sum256(raw)
	wm.ReceiptDigest = hex.EncodeToString(sum[:])
	return wm, receipts, callState, nil
}

func judgmentIdempotencyKey(in JudgmentInput, wm judgmentWatermark) (string, error) {
	raw, err := json.Marshal(judgmentKeyMaterial{
		Work: strings.TrimSpace(in.Work), CallID: strings.TrimSpace(in.CallID), Kind: in.Kind,
		PolicyKey: in.PolicyKey, PolicyValue: in.PolicyValue, Watermark: wm,
	})
	if err != nil {
		return "", fmt.Errorf("编码判断幂等键: %w", err)
	}
	sum := sha256.Sum256(raw)
	return "judgment:" + hex.EncodeToString(sum[:]), nil
}

func receiptBasisCategory(provenance string) string {
	switch provenance {
	case ProvenanceSignedVerified:
		return JudgmentBasisSignedVerified
	case ProvenanceUnsignedSelfReport:
		return JudgmentBasisUnsignedReport
	default:
		return JudgmentBasisLegacyHistory
	}
}

func buildJudgmentBasis(in JudgmentInput, wm judgmentWatermark, receipts []judgmentReceiptEvidence, callState judgmentCallState, prior *JudgmentRow, now string) (string, error) {
	policySummary := fmt.Sprintf("本地策略 %s=%s；原因 %s；判定时间 %s", in.PolicyKey, in.PolicyValue, in.Cause, now)
	if strings.TrimSpace(in.DeadlineAt) != "" {
		policySummary += "；到期时间/时间基线 " + in.DeadlineAt
	}
	items := []JudgmentBasisItem{
		{Category: JudgmentBasisPolicy, Summary: policySummary, Ref: in.PolicyKey + "=" + in.PolicyValue, At: now},
		{Category: JudgmentBasisCallState,
			Summary: fmt.Sprintf("calls 状态元组：observe=%s exec=%s phase=%s reason=%s result_ref=%s remote_item_id=%s exec_deadline_ms=%d updated_at=%s",
				callState.Observe, callState.Exec, callState.Phase, callState.Reason, callState.ResultRef,
				callState.RemoteItemID, callState.ExecDeadlineMS, callState.UpdatedAt),
			Ref: in.CallID, At: now},
		{Category: JudgmentBasisSessionStatement,
			Summary: strings.TrimSpace(in.Summary) + "；这是 session 的本地判断，不是工具终态，也不是结果不会送达的证明。",
			Ref:     in.Kind, At: now},
	}
	if in.Uncertainty != judgmentDispatchNotGranted {
		items = append(items, JudgmentBasisItem{Category: JudgmentBasisUnknownAttempt,
			Summary: fmt.Sprintf("执行真相未获工具终态确认（原因 %s）；保持 calls 原状态，不把未知压成失败/完成。", in.Cause),
			Ref:     in.CallID, At: now})
	}
	for _, r := range receipts {
		cat := receiptBasisCategory(r.Provenance)
		label := "legacy 历史回执（仅历史，不升级为已签）"
		switch cat {
		case JudgmentBasisSignedVerified:
			label = "已签核验回执（signed_verified）"
		case JudgmentBasisUnsignedReport:
			label = "未签名低档自述（unsigned_self_report）"
		}
		items = append(items, JudgmentBasisItem{
			Category: cat,
			Summary: fmt.Sprintf("%s：source_service=%s phase=%s final=%t item_id=%s report_seq=%d provenance=%s raw_phase=%s",
				label, r.SourceService, r.Phase, r.Final, r.ItemID, r.ReportSeq, r.Provenance, r.RawPhase),
			Ref: r.SourceService + "/" + r.ReportID, At: r.CreatedAt,
		})
	}
	if prior != nil {
		items = append(items, JudgmentBasisItem{
			Category: JudgmentBasisPriorJudgment,
			Summary: fmt.Sprintf("被本次新事实修订的旧判断：kind=%s uncertainty=%s policy=%s=%s；旧行原样保留。",
				prior.Kind, prior.Uncertainty, prior.PolicyKey, prior.PolicyValue),
			Ref: prior.JudgmentID, At: prior.CreatedAt,
		})
	}
	wmRaw, err := json.Marshal(wm)
	if err != nil {
		return "", fmt.Errorf("编码判断证据水位: %w", err)
	}
	items = append(items, JudgmentBasisItem{
		Category: JudgmentBasisWatermark,
		Summary: fmt.Sprintf("证据水位：calls 状态元组＋已入账回执集合（receipt_count=%d max_report_seq=%d latest=%s digest=%s）",
			wm.ReceiptCount, wm.MaxReportSeq, wm.LatestReceipt, wm.ReceiptDigest),
		Ref: string(wmRaw), At: now,
	})
	raw, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("编码判断依据: %w", err)
	}
	return string(raw), nil
}

// ParseJudgmentBasis 解出 basis_json；每项必须带非空 category，否则报错（不静默吞掉无类别依据）。
func ParseJudgmentBasis(raw string) ([]JudgmentBasisItem, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("%w: basis_json 为空", ErrJudgmentInvalid)
	}
	var items []JudgmentBasisItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, fmt.Errorf("%w: basis_json 无法解析: %v", ErrJudgmentInvalid, err)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: basis_json 为空数组", ErrJudgmentInvalid)
	}
	for i, it := range items {
		if strings.TrimSpace(it.Category) == "" {
			return nil, fmt.Errorf("%w: basis_json 第 %d 项缺类别", ErrJudgmentInvalid, i)
		}
	}
	return items, nil
}

func judgmentWatermarkOfRow(row JudgmentRow) (judgmentWatermark, bool) {
	items, err := ParseJudgmentBasis(row.BasisJSON)
	if err != nil {
		return judgmentWatermark{}, false
	}
	for _, it := range items {
		if it.Category != JudgmentBasisWatermark {
			continue
		}
		var wm judgmentWatermark
		if err := json.Unmarshal([]byte(it.Ref), &wm); err != nil {
			return judgmentWatermark{}, false
		}
		return wm, true
	}
	return judgmentWatermark{}, false
}

func watermarkReceiptsAdvanced(old, next judgmentWatermark) bool {
	return next.ReceiptCount > old.ReceiptCount || next.MaxReportSeq > old.MaxReportSeq || next.ReceiptDigest != old.ReceiptDigest
}

const judgmentColumns = `judgment_id, idempotency_key, work, COALESCE(call_id, ''), kind, producer,
	policy_key, policy_value, basis_json, uncertainty, recommended_action, COALESCE(revises_id, ''), created_at`

type judgmentScanner interface {
	Scan(dest ...any) error
}

func scanJudgmentRow(sc judgmentScanner) (JudgmentRow, error) {
	var r JudgmentRow
	err := sc.Scan(&r.JudgmentID, &r.IdempotencyKey, &r.Work, &r.CallID, &r.Kind, &r.Producer,
		&r.PolicyKey, &r.PolicyValue, &r.BasisJSON, &r.Uncertainty, &r.RecommendedAction, &r.RevisesID, &r.CreatedAt)
	return r, err
}

func getJudgmentVia(ctx context.Context, ex execer, work, judgmentID string) (JudgmentRow, bool, error) {
	row, err := scanJudgmentRow(ex.QueryRowContext(ctx,
		`SELECT `+judgmentColumns+` FROM local_judgments WHERE work = ? AND judgment_id = ?`, work, judgmentID))
	if errors.Is(err, sql.ErrNoRows) {
		return JudgmentRow{}, false, nil
	}
	if err != nil {
		return JudgmentRow{}, false, fmt.Errorf("读取本地判断（work=%s judgment=%s）: %w", work, judgmentID, err)
	}
	return row, true, nil
}

func getJudgmentByIdempotencyVia(ctx context.Context, ex execer, key string) (JudgmentRow, bool, error) {
	row, err := scanJudgmentRow(ex.QueryRowContext(ctx,
		`SELECT `+judgmentColumns+` FROM local_judgments WHERE idempotency_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return JudgmentRow{}, false, nil
	}
	if err != nil {
		return JudgmentRow{}, false, fmt.Errorf("读取本地判断幂等行 %s: %w", key, err)
	}
	return row, true, nil
}

func latestJudgmentForCallVia(ctx context.Context, ex execer, work, callID string) (JudgmentRow, bool, error) {
	var (
		row JudgmentRow
		err error
	)
	if strings.TrimSpace(callID) == "" {
		row, err = scanJudgmentRow(ex.QueryRowContext(ctx,
			`SELECT `+judgmentColumns+` FROM local_judgments j
			  WHERE j.work = ? AND j.call_id IS NULL
			    AND NOT EXISTS (SELECT 1 FROM local_judgments n WHERE n.revises_id = j.judgment_id)
			  ORDER BY j.created_at DESC, j.rowid DESC LIMIT 1`, work))
	} else {
		row, err = scanJudgmentRow(ex.QueryRowContext(ctx,
			`SELECT `+judgmentColumns+` FROM local_judgments j
			  WHERE j.work = ? AND j.call_id = ?
			    AND NOT EXISTS (SELECT 1 FROM local_judgments n WHERE n.revises_id = j.judgment_id)
			  ORDER BY j.created_at DESC, j.rowid DESC LIMIT 1`, work, callID))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return JudgmentRow{}, false, nil
	}
	if err != nil {
		return JudgmentRow{}, false, fmt.Errorf("读取 call %s 的最新未取代判断: %w", callID, err)
	}
	return row, true, nil
}

// GetJudgment 按 (work, judgment_id) 精确读权威行；别的 work 与不存在同形。
func (s *Store) GetJudgment(ctx context.Context, work, judgmentID string) (JudgmentRow, bool, error) {
	if strings.TrimSpace(work) == "" || judgmentID == "" || strings.TrimSpace(judgmentID) == "" {
		return JudgmentRow{}, false, nil
	}
	return getJudgmentVia(ctx, s.db, work, judgmentID)
}

// JudgmentExists 只回答该判断是否精确存在且属于该 work（trigger.item 校验用）。
func (s *Store) JudgmentExists(ctx context.Context, work, judgmentID string) (bool, error) {
	if strings.TrimSpace(work) == "" || judgmentID == "" || strings.TrimSpace(judgmentID) == "" {
		return false, nil
	}
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM local_judgments WHERE work = ? AND judgment_id = ?`, work, judgmentID).Scan(&n); err != nil {
		return false, fmt.Errorf("检查 judgment_id %q 是否属于 work %s: %w", judgmentID, work, err)
	}
	return n > 0, nil
}

// HasJudgmentWithPolicy 判断某 call 是否已有指定类别且策略键在给定集合内的判断
// （对账用它识别已经作出等待到期结论的调用，避免去合成后反复重开同一触发）。
func (s *Store) HasJudgmentWithPolicy(ctx context.Context, work, callID, kind string, policyKeys ...string) (bool, error) {
	if strings.TrimSpace(work) == "" || strings.TrimSpace(callID) == "" || strings.TrimSpace(kind) == "" || len(policyKeys) == 0 {
		return false, nil
	}
	args := []any{work, callID, kind}
	marks := make([]string, 0, len(policyKeys))
	for _, k := range policyKeys {
		marks = append(marks, "?")
		args = append(args, k)
	}
	var n int
	q := `SELECT COUNT(*) FROM local_judgments WHERE work = ? AND call_id = ? AND kind = ? AND policy_key IN (` + strings.Join(marks, ",") + `)`
	if err := s.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return false, fmt.Errorf("查询 call %s 的判断策略记录: %w", callID, err)
	}
	return n > 0, nil
}

// LatestJudgmentForCall 返回 (work, call_id) 最新未被取代的判断（只读）。
func (s *Store) LatestJudgmentForCall(ctx context.Context, work, callID string) (JudgmentRow, bool, error) {
	if strings.TrimSpace(work) == "" {
		return JudgmentRow{}, false, nil
	}
	return latestJudgmentForCallVia(ctx, s.db, work, callID)
}

// LatestJudgmentInChain 沿 revises_id 找到该判断所在的未被取代链头（投影用）。
func (s *Store) LatestJudgmentInChain(ctx context.Context, work, judgmentID string) (JudgmentRow, bool, error) {
	row, found, err := s.GetJudgment(ctx, work, judgmentID)
	if err != nil || !found {
		return row, found, err
	}
	for i := 0; i < 10000; i++ {
		next, err := scanJudgmentRow(s.db.QueryRowContext(ctx,
			`SELECT `+judgmentColumns+` FROM local_judgments WHERE work = ? AND revises_id = ? ORDER BY rowid DESC LIMIT 1`,
			work, row.JudgmentID))
		if errors.Is(err, sql.ErrNoRows) {
			return row, true, nil
		}
		if err != nil {
			return JudgmentRow{}, false, fmt.Errorf("沿修订链读取判断（work=%s judgment=%s）: %w", work, row.JudgmentID, err)
		}
		row = next
	}
	return JudgmentRow{}, false, fmt.Errorf("本地判断修订链超过深度上限（work=%s judgment=%s）", work, judgmentID)
}

// AppendJudgmentWithTrigger 在一个 SQLite 事务内追加判断；非修订行同时登记
// trigger_states(work, 'judgment', judgment_id, 'pending')。同一幂等键重放返回旧行且零写入；
// revises_id 非空的修订行不登记新触发。事务回滚时判断与触发都不存在。
func (s *Store) AppendJudgmentWithTrigger(ctx context.Context, in JudgmentInput) (JudgmentAppendResult, error) {
	in.Work = strings.TrimSpace(in.Work)
	in.CallID = strings.TrimSpace(in.CallID)
	in.RevisesID = strings.TrimSpace(in.RevisesID)
	if err := validateJudgmentInput(in); err != nil {
		return JudgmentAppendResult{}, err
	}
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return JudgmentAppendResult{}, fmt.Errorf("开始判断写入事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if in.CheckDeadlineState || in.CheckUnaccepted {
		current, err := readJudgmentCallStateVia(ctx, tx, in.Work, in.CallID)
		if err != nil {
			return JudgmentAppendResult{}, err
		}
		if in.CheckUnaccepted && (current.ResultRef != "" || current.Exec != CallExecCreated) {
			return JudgmentAppendResult{}, nil
		}
		if in.CheckDeadlineState && (current.ResultRef != "" || (current.Reason != CallReasonReportPending &&
			(current.Exec != CallExecRunning || current.Observe == CallObserveClosed))) {
			return JudgmentAppendResult{}, nil
		}
	}
	res, err := appendJudgmentVia(ctx, tx, in)
	if err != nil {
		return JudgmentAppendResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return JudgmentAppendResult{}, fmt.Errorf("提交判断写入: %w", err)
	}
	return res, nil
}

func appendJudgmentVia(ctx context.Context, tx *sql.Tx, in JudgmentInput) (JudgmentAppendResult, error) {
	now := in.Now.UTC().Format(time.RFC3339Nano)
	wm, receipts, callState, err := watermarkForCallVia(ctx, tx, in.Work, in.CallID)
	if err != nil {
		return JudgmentAppendResult{}, err
	}
	// 逐项派发许可与判断共用账本。以本事务里的值为准，扫描后仍可能有许可抢先提交。
	// 旧账本、未跟踪步骤和独立 call_open 都缺少许可证明。
	if in.CheckUnaccepted && callState.AwaitingDispatch && callState.RemoteItemID == "" && len(receipts) == 0 {
		in.Uncertainty = judgmentDispatchNotGranted
		in.Summary = fmt.Sprintf("调用 %s 到期时仍未获派发许可（原因 %s），原调用不再自动派发。", in.CallID, in.Cause)
		in.RecommendedAction = "核对派发条件和剩余额度，必要时由用户决定是否重新发起。"
	}
	key, err := judgmentIdempotencyKey(in, wm)
	if err != nil {
		return JudgmentAppendResult{}, err
	}
	if existing, found, err := getJudgmentByIdempotencyVia(ctx, tx, key); err != nil {
		return JudgmentAppendResult{}, err
	} else if found {
		return JudgmentAppendResult{Judgment: existing, Created: false}, nil
	}
	var prior *JudgmentRow
	if in.RevisesID != "" {
		target, found, err := getJudgmentVia(ctx, tx, in.Work, in.RevisesID)
		if err != nil {
			return JudgmentAppendResult{}, err
		}
		if !found {
			return JudgmentAppendResult{}, fmt.Errorf("%w: revises_id %s 不存在或不属于 work %s", ErrJudgmentConflict, in.RevisesID, in.Work)
		}
		if target.CallID != in.CallID {
			return JudgmentAppendResult{}, fmt.Errorf("%w: revises_id %s 的 call_id=%q 与本次 %q 不一致", ErrJudgmentConflict, in.RevisesID, target.CallID, in.CallID)
		}
		var successors int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM local_judgments WHERE revises_id = ?`, in.RevisesID).Scan(&successors); err != nil {
			return JudgmentAppendResult{}, fmt.Errorf("检查判断 %s 是否已被修订: %w", in.RevisesID, err)
		}
		if successors > 0 {
			return JudgmentAppendResult{}, fmt.Errorf("%w: 判断 %s 已被修订，不能形成分叉", ErrJudgmentConflict, in.RevisesID)
		}
		prior = &target
	}
	basisJSON, err := buildJudgmentBasis(in, wm, receipts, callState, prior, now)
	if err != nil {
		return JudgmentAppendResult{}, err
	}
	judgmentID := JudgmentIDPrefix + spv2.NewID()
	var callArg, revisesArg any
	if in.CallID != "" {
		callArg = in.CallID
	}
	if in.RevisesID != "" {
		revisesArg = in.RevisesID
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO local_judgments(judgment_id, idempotency_key, work, call_id, kind, producer,
		   policy_key, policy_value, basis_json, uncertainty, recommended_action, revises_id, created_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		judgmentID, key, in.Work, callArg, in.Kind, JudgmentProducerSession,
		in.PolicyKey, in.PolicyValue, basisJSON, in.Uncertainty, in.RecommendedAction, revisesArg, now); err != nil {
		return JudgmentAppendResult{}, fmt.Errorf("写入本地判断 %s: %w", judgmentID, err)
	}
	row := JudgmentRow{
		JudgmentID: judgmentID, IdempotencyKey: key, Work: in.Work, CallID: in.CallID, Kind: in.Kind,
		Producer: JudgmentProducerSession, PolicyKey: in.PolicyKey, PolicyValue: in.PolicyValue,
		BasisJSON: basisJSON, Uncertainty: in.Uncertainty, RecommendedAction: in.RecommendedAction,
		RevisesID: in.RevisesID, CreatedAt: now,
	}
	res := JudgmentAppendResult{Judgment: row, Created: true}
	if in.RevisesID == "" {
		state, err := ensureTriggerPendingVia(ctx, tx, in.Work, JudgmentTriggerKind, judgmentID, in.Now)
		if err != nil {
			return JudgmentAppendResult{}, err
		}
		res.TriggerState = state
	}
	return res, nil
}

// reviseJudgmentForSignedReportVia 在已签真实终态报告入账的同一事务里修订该 call 的
// 最新未取代判断：新回执水位更高才追加 revises_id 新行（不登记新触发）。
// 写失败返回错误，由调用方整笔回滚（报告与修订同生共死）。
func reviseJudgmentForSignedReportVia(ctx context.Context, tx *sql.Tx, work string, r *V2ReportInput, provenance string, now time.Time) error {
	// 观察结束不证明执行结果，不能修订成“结果已核实”。
	if r == nil || r.SkipLedger || !r.Final || r.Phase == CallReasonOutcomeUnknown || provenance != ProvenanceSignedVerified {
		return nil
	}
	latest, found, err := latestJudgmentForCallVia(ctx, tx, work, r.CallID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	wm, _, _, err := watermarkForCallVia(ctx, tx, work, r.CallID)
	if err != nil {
		return err
	}
	if oldWM, ok := judgmentWatermarkOfRow(latest); ok && !watermarkReceiptsAdvanced(oldWM, wm) {
		return nil
	}
	in := JudgmentInput{
		Work: work, CallID: r.CallID, Kind: latest.Kind,
		PolicyKey: latest.PolicyKey, PolicyValue: latest.PolicyValue,
		Cause:             "late_signed_receipt",
		Summary:           fmt.Sprintf("迟到已签真实终态回执 %s（phase=%s，final=true）已入账并推进真实账本，修订先前判断。", r.SourceService+"/"+r.ReportID, r.Phase),
		Uncertainty:       "outcome_verified_by_signed_receipt",
		RecommendedAction: "查证并上报人工：已收到已签真实报告并推进真实账本，此修订仅作信息更新，不自动重放有副作用的操作。",
		RevisesID:         latest.JudgmentID,
		Now:               now,
	}
	if _, err := appendJudgmentVia(ctx, tx, in); err != nil {
		return fmt.Errorf("迟到已签回执修订本地判断（work=%s call=%s report=%s）: %w", work, r.CallID, r.ReportID, err)
	}
	return nil
}
