package reportverify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/NouSart/sump/protocol/jcs"
)

const (
	Domain        = "sump.report.sig.v1"
	AlgEd25519    = "ed25519"
	RoleOwnerTool = "owner_tool"
	RoleWorkAgent = "work_agent"
	MaxReportSeq  = int64(1<<53 - 1)
)

// DigestInput 是离线摘要重建的全部输入。BodySHA256 来自回执的 raw_text_sha256
// 原始列，Data 来自回执的原始 Data BLOB；加工后的 phase/payload_hash 不参与。
type DigestInput struct {
	Work          string
	CallID        string
	SourceKind    string
	SourceService string
	ReportID      string
	ReportSeq     int64
	RemoteItemID  string
	RawPhase      string
	Final         bool
	BodySHA256    string
	Data          []byte
	SignerKeyFP   string
}

// DigestResult 是独立重建的中间产物与最终 32 字节摘要。
type DigestResult struct {
	BodySHA256     string
	DataTag        any
	DataWireSHA256 string
	Canonical      []byte
	Digest         [32]byte
}

type digestObject struct {
	Domain         string `json:"domain"`
	Work           string `json:"work"`
	CallID         string `json:"call_id"`
	SourceKind     string `json:"source_kind"`
	SourceService  string `json:"source_service"`
	ReportID       string `json:"report_id"`
	ReportSeq      int64  `json:"report_seq"`
	RemoteItemID   string `json:"remote_item_id"`
	RawPhase       string `json:"raw_phase"`
	Final          bool   `json:"final"`
	BodySHA256     string `json:"body_sha256"`
	Data           any    `json:"data"`
	DataWireSHA256 string `json:"data_wire_sha256"`
	SignerKeyFP    string `json:"signer_key_fp"`
}

// KeyFingerprint 对 32 字节原始 Ed25519 公钥做 SHA-256，输出 64 位小写十六进制。
func KeyFingerprint(publicKey []byte) (string, error) {
	if len(publicKey) != 32 {
		return "", fmt.Errorf("报告签名公钥应为 32 字节原始 Ed25519 公钥，实际 %d 字节", len(publicKey))
	}
	sum := sha256.Sum256(publicKey)
	return hex.EncodeToString(sum[:]), nil
}

// TextSHA256 是正文原始全文（UTF-8 字节）的 SHA-256 小写十六进制。
func TextSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// ComputeDigest 从原始字段重建 v1 域摘要：SHA-256(JCS(十四键对象))。
func ComputeDigest(input DigestInput) (DigestResult, error) {
	return computeDigest(input, Domain)
}

func computeDigest(input DigestInput, domain string) (DigestResult, error) {
	var zero DigestResult
	if input.SourceKind != RoleOwnerTool && input.SourceKind != RoleWorkAgent {
		return zero, fmt.Errorf("报告来源角色必须是 %s 或 %s，收到 %q", RoleOwnerTool, RoleWorkAgent, input.SourceKind)
	}
	if input.ReportSeq < 1 || input.ReportSeq > MaxReportSeq {
		return zero, fmt.Errorf("report_seq 必须是 1..%d 的 JSON 整数，收到 %d", MaxReportSeq, input.ReportSeq)
	}
	if !isCanonicalHash(input.SignerKeyFP) {
		return zero, fmt.Errorf("signer_key_fp 必须为 64 位小写十六进制")
	}
	if !isCanonicalHash(input.BodySHA256) {
		return zero, fmt.Errorf("body_sha256（离线取 raw_text_sha256）必须为 64 位小写十六进制")
	}
	fields := []struct {
		name  string
		value string
	}{
		{"work", input.Work},
		{"call_id", input.CallID},
		{"source_service", input.SourceService},
		{"report_id", input.ReportID},
		{"remote_item_id", input.RemoteItemID},
		{"raw_phase", input.RawPhase},
	}
	for _, field := range fields {
		if !utf8.ValidString(field.value) {
			return zero, fmt.Errorf("报告签名字段 %s 不是合法 UTF-8", field.name)
		}
	}
	dataTag, err := DecodeDataTag(input.Data)
	if err != nil {
		return zero, err
	}
	wireHash := DataWireSHA256(input.Data)
	obj := digestObject{
		Domain:         domain,
		Work:           input.Work,
		CallID:         input.CallID,
		SourceKind:     input.SourceKind,
		SourceService:  input.SourceService,
		ReportID:       input.ReportID,
		ReportSeq:      input.ReportSeq,
		RemoteItemID:   input.RemoteItemID,
		RawPhase:       input.RawPhase,
		Final:          input.Final,
		BodySHA256:     input.BodySHA256,
		Data:           dataTag,
		DataWireSHA256: wireHash,
		SignerKeyFP:    input.SignerKeyFP,
	}
	rawJSON, err := json.Marshal(obj)
	if err != nil {
		return zero, fmt.Errorf("报告签名摘要对象 JSON 编码失败: %w", err)
	}
	canonical, err := jcs.Canonicalize(rawJSON)
	if err != nil {
		return zero, fmt.Errorf("报告签名摘要对象 JCS 规范化失败: %w", err)
	}
	return DigestResult{
		BodySHA256:     input.BodySHA256,
		DataTag:        dataTag,
		DataWireSHA256: wireHash,
		Canonical:      canonical,
		Digest:         sha256.Sum256(canonical),
	}, nil
}

func isCanonicalHash(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
