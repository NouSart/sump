package reportverify

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"strings"
)

// Class 是离线复核的稳定结果类别。
type Class string

const (
	// ClassPassed：signed_verified 回执证据完整、匹配账本外可信候选公钥且 Ed25519 验签成功。
	ClassPassed Class = "passed"
	// ClassUnsignedOrLegacy：legacy 历史行或 unsigned_self_report 未签名自述，永不通过。
	ClassUnsignedOrLegacy Class = "unsigned_or_legacy"
	// ClassEvidenceIncomplete：声称 signed_verified 但缺少必要原始列或原始 Data BLOB，无法完成复核。
	ClassEvidenceIncomplete Class = "evidence_incomplete"
	// ClassUnknown：没有账本外可信候选公钥的指纹与回执 signer_key_fp 相符，不称伪造。
	ClassUnknown Class = "unknown"
	// ClassInvalid：候选相符但签名无效，或 signed_verified 回执/签名信封畸形。
	ClassInvalid Class = "invalid"
)

// Reason 是比 Class 更细的机读原因码。
type Reason string

const (
	ReasonSignatureVerified      Reason = "signature_verified"
	ReasonLegacy                 Reason = "legacy"
	ReasonUnsignedSelfReport     Reason = "unsigned_self_report"
	ReasonEvidenceIncomplete     Reason = "evidence_incomplete"
	ReasonKeyChangedUnverifiable Reason = "key_changed_unverifiable"
	ReasonSignatureInvalid       Reason = "signature_invalid"
	ReasonMalformedReceipt       Reason = "malformed_receipt"
	ReasonProvenanceUnsupported  Reason = "provenance_unsupported"
)

// Result 是一条回执的复核结论。只有 Class==ClassPassed 表示通过。
type Result struct {
	Work            string   `json:"work"`
	SourceService   string   `json:"source_service"`
	ReportID        string   `json:"report_id"`
	Class           Class    `json:"class"`
	Reason          Reason   `json:"reason"`
	Detail          string   `json:"detail,omitempty"`
	MissingFields   []string `json:"missing_fields,omitempty"`
	ClaimedKeyFP    string   `json:"claimed_key_fp,omitempty"`
	MatchedKeyFP    string   `json:"matched_key_fp,omitempty"`
	MatchedKeyLabel string   `json:"matched_key_label,omitempty"`
	Digest          string   `json:"digest,omitempty"`
}

// Passed 只在独立复核完整通过时为真。
func (r Result) Passed() bool {
	return r.Class == ClassPassed
}

// VerifyAll 对每条回执独立执行 VerifyReceipt，不修改输入。
func VerifyAll(receipts []Receipt, root *TrustRoot) []Result {
	results := make([]Result, len(receipts))
	for i, receipt := range receipts {
		results[i] = VerifyReceipt(receipt, root)
	}
	return results
}

// VerifyReceipt 用账本外候选公钥复核一条只读导出回执。
// 它只从 Receipt 的原始列重建摘要；trust root 为唯一公钥来源，回执内声称的公钥、
// 指纹、目击快照与加工列都不能授信。
func VerifyReceipt(receipt Receipt, root *TrustRoot) Result {
	result := Result{
		Work:          stringOrEmpty(receipt.Work),
		SourceService: stringOrEmpty(receipt.SourceService),
		ReportID:      stringOrEmpty(receipt.ReportID),
	}
	provenance := stringOrEmpty(receipt.Provenance)
	switch provenance {
	case "", "legacy":
		result.Class = ClassUnsignedOrLegacy
		result.Reason = ReasonLegacy
		result.Detail = "回执为未签名的历史 legacy 记录，不进入已签核验"
		return result
	case "unsigned_self_report":
		result.Class = ClassUnsignedOrLegacy
		result.Reason = ReasonUnsignedSelfReport
		result.Detail = "回执为未签名自述 unsigned_self_report，不进入已签核验"
		return result
	case "signed_verified":
	default:
		result.Class = ClassInvalid
		result.Reason = ReasonProvenanceUnsupported
		result.Detail = fmt.Sprintf("不支持的 provenance %q", provenance)
		return result
	}

	if receipt.SignerKeyFP != nil {
		result.ClaimedKeyFP = *receipt.SignerKeyFP
	}
	if missing := receipt.missingSignedEvidence(); len(missing) > 0 {
		result.Class = ClassEvidenceIncomplete
		result.Reason = ReasonEvidenceIncomplete
		result.MissingFields = missing
		result.Detail = "signed_verified 回执缺少必要证据列: " + strings.Join(missing, ", ")
		return result
	}

	sig, err := validateSignedColumns(receipt)
	if err != nil {
		return malformedResult(result, err.Error())
	}

	key := root.lookup(*receipt.SignerKeyFP)
	if key == nil {
		result.Class = ClassUnknown
		result.Reason = ReasonKeyChangedUnverifiable
		result.Detail = "没有账本外可信候选公钥的指纹与回执 signer_key_fp 相符；无法用受信公钥核对，保留为不可核验"
		return result
	}
	result.MatchedKeyFP = key.fingerprint
	result.MatchedKeyLabel = key.label

	data, err := hexString(*receipt.DataHex)
	if err != nil {
		return malformedResult(result, fmt.Sprintf("回执畸形: data_hex 不是合法十六进制: %v", err))
	}
	parts, err := ComputeDigest(DigestInput{
		Work:          *receipt.Work,
		CallID:        *receipt.CallID,
		SourceKind:    *receipt.SourceKind,
		SourceService: *receipt.SourceService,
		ReportID:      *receipt.ReportID,
		ReportSeq:     *receipt.ReportSeq,
		RemoteItemID:  *receipt.RemoteItemID,
		RawPhase:      *receipt.RawPhase,
		Final:         *receipt.Final,
		BodySHA256:    *receipt.RawTextSHA256,
		Data:          data,
		SignerKeyFP:   key.fingerprint,
	})
	if err != nil {
		return malformedResult(result, fmt.Sprintf("回执畸形: 无法从原始列重建摘要: %v", err))
	}
	result.Digest = hex.EncodeToString(parts.Digest[:])

	if !ed25519.Verify(key.publicKey, parts.Digest[:], sig) {
		result.Class = ClassInvalid
		result.Reason = ReasonSignatureInvalid
		result.Detail = "Ed25519 验签失败：摘要或签名不匹配"
		return result
	}
	result.Class = ClassPassed
	result.Reason = ReasonSignatureVerified
	result.Detail = ""
	return result
}

func malformedResult(result Result, detail string) Result {
	result.Class = ClassInvalid
	result.Reason = ReasonMalformedReceipt
	result.Detail = detail
	return result
}
