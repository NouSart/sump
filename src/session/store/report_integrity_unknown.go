package store

// 未知补报的隔离审计（S-10 / I-07 / §4.2）。
//
// 两层键各司其职：
//   - 幂等键 unknown_key 覆盖完整元组 (work, source_service, report_id, claimed_fp, sig)；
//     同一元组重试不新增、不刷新审计行，也不再次占用限额额度。
//   - 限额键按 (work, source_service) + 时间窗 W 分桶，桶内新审计行上限 K；
//     超限时同一判定结果照常返回，只是不写审计、不增计数（由调用方限频记录日志）。
//
// K/W 初值只是待 Q8 压测校准的实施策略参数，不是实测事实。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol/jcs"
	"github.com/NouSart/sump/protocol/reportsig"
)

const (
	UnknownAuditDomain = "sump.unknown_audit.v1\n"

	DefaultReportAdmissionUnknownLimit  = 8
	DefaultReportAdmissionUnknownWindow = time.Minute
)

// UnknownAuditKey 计算审计幂等键：
// SHA-256("sump.unknown_audit.v1\n" ‖ JCS({work, source_service, report_id, claimed_fp, sig}))，
// 其中 sig 是原始字节的无填充 base64url。
func UnknownAuditKey(work, sourceService, reportID, claimedFP string, sig []byte) (string, error) {
	tuple := map[string]any{
		"work":           work,
		"source_service": sourceService,
		"report_id":      reportID,
		"claimed_fp":     claimedFP,
		"sig":            base64.RawURLEncoding.EncodeToString(sig),
	}
	raw, err := json.Marshal(tuple)
	if err != nil {
		return "", fmt.Errorf("编码未知补报审计键元组: %w", err)
	}
	canonical, err := jcs.Canonicalize(raw)
	if err != nil {
		return "", fmt.Errorf("规范化未知补报审计键元组: %w", err)
	}
	h := sha256.New()
	_, _ = h.Write([]byte(UnknownAuditDomain))
	_, _ = h.Write(canonical)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// UnknownAdmissionInput 是一次不可核验准入的首次原始快照。
// 章字段与候选字段都保留原值；StampWorkID / StampCallID 为空时回退为 Work / CallID。
type UnknownAdmissionInput struct {
	AttemptID      string
	Now            time.Time
	AuthMode       string
	Authenticated  bool
	PeerID         string
	ClaimedID      string
	Method         string
	FrameID        string
	StampWorkID    string
	StampCallID    string
	Work           string
	CallID         string
	SourceKind     string
	SourceService  string
	ReportID       string
	ReportSeq      int64
	RemoteItemID   string
	RawPhase       string
	Final          bool
	RawTextSHA256  string
	DataWireSHA256 string
	Data           []byte
	Sig            []byte
	ClaimedFP      string
	RosterFP       string
	Reason         string
	Class          string
}

type UnknownAdmissionOutcome string

const (
	UnknownAdmissionRecorded  UnknownAdmissionOutcome = "recorded"
	UnknownAdmissionDuplicate UnknownAdmissionOutcome = "duplicate"
	UnknownAdmissionThrottled UnknownAdmissionOutcome = "throttled"
)

type UnknownAdmissionResult struct {
	UnknownKey  string
	Outcome     UnknownAdmissionOutcome
	WindowStart int64
	BucketCount int64
	Limit       int
}

func (s *Store) ReportAdmissionUnknownPolicy() (int, time.Duration) {
	return s.unknownAuditLimit, s.unknownAuditWindow
}

func reportSigArg(sig []byte) any {
	if len(sig) == 0 {
		return nil
	}
	return sig
}

// RecordReportAdmissionUnknown 尝试记录一次不可核验的补报准入：
//   - recorded：新元组且桶未满，同事务写一条审计行并把 (work, source_service, 当前窗口) 计数 +1；
//   - duplicate：unknown_key 已存在，零写入、不占用桶额度，保留首次快照；
//   - throttled：当前窗口桶计数已达 K，零写入，调用方仍返回原 unknown 判定结果。
func (s *Store) RecordReportAdmissionUnknown(ctx context.Context, in UnknownAdmissionInput) (UnknownAdmissionResult, error) {
	if strings.TrimSpace(in.AttemptID) == "" {
		return UnknownAdmissionResult{}, errors.New("RecordReportAdmissionUnknown: attempt_id 必填")
	}
	if strings.TrimSpace(in.Work) == "" || strings.TrimSpace(in.SourceService) == "" || strings.TrimSpace(in.ReportID) == "" {
		return UnknownAdmissionResult{}, errors.New("RecordReportAdmissionUnknown: work / source_service / report_id 必填")
	}
	if strings.TrimSpace(in.Reason) == "" {
		return UnknownAdmissionResult{}, errors.New("RecordReportAdmissionUnknown: reason 必填")
	}
	class := in.Class
	if class == "" {
		class = "unknown"
	}
	if class != "unknown" {
		return UnknownAdmissionResult{}, fmt.Errorf("RecordReportAdmissionUnknown: class 只能是 unknown，收到 %q", class)
	}
	key, err := UnknownAuditKey(in.Work, in.SourceService, in.ReportID, in.ClaimedFP, in.Sig)
	if err != nil {
		return UnknownAdmissionResult{}, err
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	windowNanos := int64(s.unknownAuditWindow)
	windowStart := now.UnixNano() / windowNanos * windowNanos
	stampWorkID := in.StampWorkID
	if stampWorkID == "" {
		stampWorkID = in.Work
	}
	stampCallID := in.StampCallID
	if stampCallID == "" {
		stampCallID = in.CallID
	}
	dataWire := in.DataWireSHA256
	if dataWire == "" {
		dataWire = reportsig.DataWireSHA256(in.Data)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UnknownAdmissionResult{}, fmt.Errorf("开始未知补报审计事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existing int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM report_admission_unknown WHERE unknown_key = ?`, key).Scan(&existing)
	switch {
	case err == nil:
		var count int64
		_ = tx.QueryRowContext(ctx,
			`SELECT count FROM report_admission_unknown_buckets
			 WHERE work = ? AND source_service = ? AND window_start = ?`,
			in.Work, in.SourceService, windowStart).Scan(&count)
		return UnknownAdmissionResult{
			UnknownKey: key, Outcome: UnknownAdmissionDuplicate,
			WindowStart: windowStart, BucketCount: count, Limit: s.unknownAuditLimit,
		}, nil
	case !errors.Is(err, sql.ErrNoRows):
		return UnknownAdmissionResult{}, fmt.Errorf("查询未知补报审计键: %w", err)
	}

	var count int64
	err = tx.QueryRowContext(ctx,
		`SELECT count FROM report_admission_unknown_buckets
		 WHERE work = ? AND source_service = ? AND window_start = ?`,
		in.Work, in.SourceService, windowStart).Scan(&count)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return UnknownAdmissionResult{}, fmt.Errorf("读取未知补报限额桶: %w", err)
	}
	if count >= int64(s.unknownAuditLimit) {
		return UnknownAdmissionResult{
			UnknownKey: key, Outcome: UnknownAdmissionThrottled,
			WindowStart: windowStart, BucketCount: count, Limit: s.unknownAuditLimit,
		}, nil
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO report_admission_unknown (
		   unknown_key, attempt_id, first_seen_at, auth_mode, authenticated, peer_id, claimed_id,
		   method, frame_id, stamp_work_id, stamp_call_id, work, call_id, source_kind, source_service,
		   report_id, report_seq, remote_item_id, raw_phase, final, raw_text_sha256, data_wire_sha256,
		   data, sig, claimed_fp, roster_fp, reason, class
		 ) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key, in.AttemptID, now.Format(time.RFC3339Nano), in.AuthMode, btoi(in.Authenticated), in.PeerID, in.ClaimedID,
		in.Method, in.FrameID, stampWorkID, stampCallID, in.Work, in.CallID, in.SourceKind, in.SourceService,
		in.ReportID, in.ReportSeq, in.RemoteItemID, in.RawPhase, btoi(in.Final), in.RawTextSHA256, dataWire,
		reportDataArg(in.Data), reportSigArg(in.Sig), in.ClaimedFP, in.RosterFP, in.Reason, class); err != nil {
		return UnknownAdmissionResult{}, fmt.Errorf("写入未知补报审计: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO report_admission_unknown_buckets(work, source_service, window_start, count, updated_at)
		 VALUES (?,?,?,?,?)
		 ON CONFLICT(work, source_service, window_start) DO UPDATE SET
		   count = count + 1, updated_at = excluded.updated_at`,
		in.Work, in.SourceService, windowStart, 1, now.Format(time.RFC3339Nano)); err != nil {
		return UnknownAdmissionResult{}, fmt.Errorf("更新未知补报限额桶: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return UnknownAdmissionResult{}, fmt.Errorf("提交未知补报审计: %w", err)
	}
	return UnknownAdmissionResult{
		UnknownKey: key, Outcome: UnknownAdmissionRecorded,
		WindowStart: windowStart, BucketCount: count + 1, Limit: s.unknownAuditLimit,
	}, nil
}
