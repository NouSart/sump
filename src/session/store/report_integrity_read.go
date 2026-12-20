package store

// report_receipts 的显式读取与分类投影（T8）。
//
// 查询结果必须能区分 legacy 历史、unsigned_self_report 未签名自述与 signed_verified 已签回执；
// legacy 行的 raw_* 为空是历史默认值，不是「空原始值的新格式记录」。展示、复核与离线导出
// 只能按 Class() 分栏，已签查询只返回 provenance=signed_verified 的行。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ReportReceipt 是 report_receipts 的一行完整投影。
// Provenance 在读取时把空值归一为 legacy；RemoteItemID 是报告原始 ItemID 的精确值（不 trim）。
type ReportReceipt struct {
	Work               string
	SourceService      string
	ReportID           string
	PayloadHash        string
	ItemID             string
	CallID             string
	ReportSeq          int64
	Phase              string
	Final              bool
	Data               []byte
	CreatedAt          string
	Provenance         string
	SourceKind         string
	RawPhase           string
	RemoteItemID       string
	RawTextSHA256      string
	SigAlg             string
	Sig                []byte
	SignerKeyFP        string
	InboundWitnessJSON string
}

const reportReceiptColumns = `work, source_service, report_id, payload_hash, item_id, call_id,
	report_seq, phase, final, data, created_at, provenance, source_kind, raw_phase,
	remote_item_id, raw_text_sha256, sig_alg, sig, signer_key_fp, inbound_witness_json`

func scanReportReceipt(scanner rowScanner) (ReportReceipt, error) {
	var (
		r     ReportReceipt
		final int
	)
	if err := scanner.Scan(
		&r.Work, &r.SourceService, &r.ReportID, &r.PayloadHash, &r.ItemID, &r.CallID,
		&r.ReportSeq, &r.Phase, &final, &r.Data, &r.CreatedAt, &r.Provenance,
		&r.SourceKind, &r.RawPhase, &r.RemoteItemID, &r.RawTextSHA256, &r.SigAlg,
		&r.Sig, &r.SignerKeyFP, &r.InboundWitnessJSON,
	); err != nil {
		return ReportReceipt{}, err
	}
	r.Final = final != 0
	r.Provenance = normalizeReportProvenance(r.Provenance)
	return r, nil
}

// Class 返回这条回执的唯一可信度分类：legacy / unsigned_self_report / signed_verified；
// 未知或空值以外的异常 provenance 归为 unsupported，绝不当作已签。
func (r ReportReceipt) Class() string {
	switch normalizeReportProvenance(r.Provenance) {
	case ProvenanceLegacy:
		return ProvenanceLegacy
	case ProvenanceUnsignedSelfReport:
		return ProvenanceUnsignedSelfReport
	case ProvenanceSignedVerified:
		return ProvenanceSignedVerified
	default:
		return ProvenanceUnsupported
	}
}

// IsSignedVerified 只在 provenance 明确为 signed_verified 时为真。
func (r ReportReceipt) IsSignedVerified() bool {
	return r.Class() == ProvenanceSignedVerified
}

func getReportReceiptTx(ctx context.Context, tx *sql.Tx, work, sourceService, reportID string) (ReportReceipt, bool, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+reportReceiptColumns+` FROM report_receipts
		 WHERE work = ? AND source_service = ? AND report_id = ?`,
		work, sourceService, reportID)
	r, err := scanReportReceipt(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ReportReceipt{}, false, nil
	}
	if err != nil {
		return ReportReceipt{}, false, err
	}
	return r, true, nil
}

func (s *Store) GetReportReceipt(ctx context.Context, work, sourceService, reportID string) (ReportReceipt, bool, error) {
	work = strings.TrimSpace(work)
	if work == "" {
		return ReportReceipt{}, false, errors.New("GetReportReceipt: work 必填")
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+reportReceiptColumns+` FROM report_receipts
		 WHERE work = ? AND source_service = ? AND report_id = ?`,
		work, sourceService, reportID)
	r, err := scanReportReceipt(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ReportReceipt{}, false, nil
	}
	if err != nil {
		return ReportReceipt{}, false, fmt.Errorf("读取补报回执 %s/%s/%s: %w", work, sourceService, reportID, err)
	}
	return r, true, nil
}

func (s *Store) ListReportReceipts(ctx context.Context, work string) ([]ReportReceipt, error) {
	work = strings.TrimSpace(work)
	if work == "" {
		return nil, errors.New("ListReportReceipts: work 必填")
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+reportReceiptColumns+` FROM report_receipts
		 WHERE work = ? ORDER BY created_at, source_service, report_id`, work)
	if err != nil {
		return nil, fmt.Errorf("列出 work %s 的补报回执: %w", work, err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]ReportReceipt, 0)
	for rows.Next() {
		r, err := scanReportReceipt(rows)
		if err != nil {
			return nil, fmt.Errorf("读取 work %s 的补报回执: %w", work, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历 work %s 的补报回执: %w", work, err)
	}
	return out, nil
}

// ListReportReceiptsByProvenance 只返回指定分类的回执；provenance 必须显式为三类之一。
// legacy 查询同时兼容列值为空串的历史行（逻辑上同为 legacy）。
func (s *Store) ListReportReceiptsByProvenance(ctx context.Context, work, provenance string) ([]ReportReceipt, error) {
	work = strings.TrimSpace(work)
	if work == "" {
		return nil, errors.New("ListReportReceiptsByProvenance: work 必填")
	}
	var (
		where string
		args  []any
	)
	switch provenance {
	case ProvenanceLegacy:
		where = `work = ? AND provenance IN ('', 'legacy')`
		args = []any{work}
	case ProvenanceUnsignedSelfReport, ProvenanceSignedVerified:
		where = `work = ? AND provenance = ?`
		args = []any{work, provenance}
	default:
		return nil, fmt.Errorf("ListReportReceiptsByProvenance: provenance 必须是 %s / %s / %s，收到 %q",
			ProvenanceLegacy, ProvenanceUnsignedSelfReport, ProvenanceSignedVerified, provenance)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+reportReceiptColumns+` FROM report_receipts
		 WHERE `+where+` ORDER BY created_at, source_service, report_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("按分类 %s 列出 work %s 的补报回执: %w", provenance, work, err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]ReportReceipt, 0)
	for rows.Next() {
		r, err := scanReportReceipt(rows)
		if err != nil {
			return nil, fmt.Errorf("按分类 %s 读取 work %s 的补报回执: %w", provenance, work, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("按分类 %s 遍历 work %s 的补报回执: %w", provenance, work, err)
	}
	return out, nil
}

// ListSignedReportReceipts 是已签回执的显式查询：legacy 与 unsigned 永不出现。
func (s *Store) ListSignedReportReceipts(ctx context.Context, work string) ([]ReportReceipt, error) {
	return s.ListReportReceiptsByProvenance(ctx, work, ProvenanceSignedVerified)
}
