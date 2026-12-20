package reportverify

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

const ExportSchema = "sump.reportverify.export.v1"

// Receipt 是只读导出的 report_receipts 一行。指针字段区分“列未导出/null”与
// 合法空值（例如空 raw_phase、空 remote_item_id、零长度 Data BLOB）。
// sig_hex/data_hex 是原始 BLOB 的十六进制文本；"" 表示存在的零长度 BLOB。
type Receipt struct {
	Work          *string `json:"work,omitempty"`
	CallID        *string `json:"call_id,omitempty"`
	SourceService *string `json:"source_service,omitempty"`
	ReportID      *string `json:"report_id,omitempty"`
	ReportSeq     *int64  `json:"report_seq,omitempty"`
	Provenance    *string `json:"provenance,omitempty"`
	SourceKind    *string `json:"source_kind,omitempty"`
	RawPhase      *string `json:"raw_phase,omitempty"`
	RemoteItemID  *string `json:"remote_item_id,omitempty"`
	Final         *bool   `json:"final,omitempty"`
	RawTextSHA256 *string `json:"raw_text_sha256,omitempty"`
	SigAlg        *string `json:"sig_alg,omitempty"`
	SigHex        *string `json:"sig_hex,omitempty"`
	SignerKeyFP   *string `json:"signer_key_fp,omitempty"`
	DataHex       *string `json:"data_hex,omitempty"`

	// 以下为加工结果或 session L3 目击列，只为兼容导出形状而接收，认证与摘要重建始终忽略。
	Phase              *string `json:"phase,omitempty"`
	PayloadHash        *string `json:"payload_hash,omitempty"`
	InboundWitnessJSON *string `json:"inbound_witness_json,omitempty"`
}

// Export 是只读回执导出文件的顶层形状。
type Export struct {
	Schema   string    `json:"schema"`
	Receipts []Receipt `json:"receipts"`
}

// ParseExport 解析回执导出；未知附加列被忽略，缺少 receipts 数组或 schema 不符则报错。
func ParseExport(raw []byte) ([]Receipt, error) {
	var document Export
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, fmt.Errorf("回执导出不是合法 JSON 或列类型不符: %w", err)
	}
	if document.Schema != ExportSchema {
		return nil, fmt.Errorf("回执导出 schema 必须为 %q，收到 %q", ExportSchema, document.Schema)
	}
	if document.Receipts == nil {
		return nil, fmt.Errorf("回执导出缺少 receipts 数组")
	}
	return document.Receipts, nil
}

func (r Receipt) missingSignedEvidence() []string {
	missing := make([]string, 0)
	add := func(name string, present bool) {
		if !present {
			missing = append(missing, name)
		}
	}
	add("work", r.Work != nil)
	add("call_id", r.CallID != nil)
	add("source_kind", r.SourceKind != nil)
	add("source_service", r.SourceService != nil)
	add("report_id", r.ReportID != nil)
	add("report_seq", r.ReportSeq != nil)
	add("remote_item_id", r.RemoteItemID != nil)
	add("raw_phase", r.RawPhase != nil)
	add("final", r.Final != nil)
	add("raw_text_sha256", r.RawTextSHA256 != nil)
	add("sig_alg", r.SigAlg != nil)
	add("sig_hex", r.SigHex != nil)
	add("signer_key_fp", r.SignerKeyFP != nil)
	add("data_hex", r.DataHex != nil)
	return missing
}

func stringOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func validateSignedColumns(r Receipt) ([]byte, error) {
	if *r.SigAlg != AlgEd25519 {
		return nil, fmt.Errorf("签名信封畸形: sig_alg 必须为 %q，收到 %q", AlgEd25519, *r.SigAlg)
	}
	if !isCanonicalHash(*r.SignerKeyFP) {
		return nil, fmt.Errorf("签名信封畸形: signer_key_fp 必须为 64 位小写十六进制")
	}
	if !isCanonicalHash(*r.RawTextSHA256) {
		return nil, fmt.Errorf("回执畸形: raw_text_sha256 必须为 64 位小写十六进制")
	}
	if *r.SourceKind != RoleOwnerTool && *r.SourceKind != RoleWorkAgent {
		return nil, fmt.Errorf("回执畸形: source_kind 必须是 %s 或 %s，收到 %q", RoleOwnerTool, RoleWorkAgent, *r.SourceKind)
	}
	if *r.ReportSeq < 1 || *r.ReportSeq > MaxReportSeq {
		return nil, fmt.Errorf("回执畸形: report_seq 必须是 1..%d 的 JSON 整数，收到 %d", MaxReportSeq, *r.ReportSeq)
	}
	textFields := []struct {
		name  string
		value string
	}{
		{"work", *r.Work},
		{"call_id", *r.CallID},
		{"source_service", *r.SourceService},
		{"report_id", *r.ReportID},
		{"remote_item_id", *r.RemoteItemID},
		{"raw_phase", *r.RawPhase},
	}
	for _, field := range textFields {
		if !utf8.ValidString(field.value) {
			return nil, fmt.Errorf("回执畸形: 字段 %s 不是合法 UTF-8", field.name)
		}
	}
	sig, err := hexString(*r.SigHex)
	if err != nil {
		return nil, fmt.Errorf("签名信封畸形: sig_hex 不是合法十六进制: %w", err)
	}
	if len(sig) != 64 {
		return nil, fmt.Errorf("签名信封畸形: sig 应为 64 字节原始签名，实际 %d 字节", len(sig))
	}
	return sig, nil
}

func hexString(s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("长度为奇数 %d", len(s))
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(s); i++ {
		hi, ok := hexNibble(s[i])
		if !ok {
			return nil, fmt.Errorf("偏移 %d 处字符 %q 不是十六进制数字", i, s[i])
		}
		lo, ok := hexNibble(s[i+1])
		if !ok {
			return nil, fmt.Errorf("偏移 %d 处字符 %q 不是十六进制数字", i+1, s[i+1])
		}
		out[i/2] = hi<<4 | lo
		i++
	}
	return out, nil
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
