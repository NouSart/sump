package store

// 补报回执的可信度分层写入与完整身份判定（规格书 §4.1 / §4.4）。
//
// 存储层只校验落库组合是否自洽（档位、角色、原始值、签名信封形状与目击快照绑定）；
// 密码学验签与来源授权在生产入口 admitReport 完成。直调存储不获得「已核验」含义，
// 但显式声明 signed_verified 时组合不完整必须拒绝。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol/reportsig"
)

const (
	ProvenanceLegacy             = "legacy"
	ProvenanceSignedVerified     = "signed_verified"
	ProvenanceUnsignedSelfReport = "unsigned_self_report"
	ProvenanceUnsupported        = "unsupported"

	SourceKindOwnerTool = reportsig.RoleOwnerTool
	SourceKindWorkAgent = reportsig.RoleWorkAgent
	SigAlgEd25519       = reportsig.AlgEd25519

	InboundMethodReportResult = "report_result"
	InboundMethodStore        = "store"
	InboundAuthModeStrict     = "strict"
	InboundAuthModeOff        = "off"
)

// InboundWitness 是 report_receipts.inbound_witness_json 记录的当次章只读快照。
// 它只是 session 的 L3 目击记录，不是发送方签名，也不参与补报摘要重建。
type InboundWitness struct {
	AuthMode      string `json:"authMode"`
	Authenticated bool   `json:"authenticated"`
	PeerID        string `json:"peerID"`
	ClaimedID     string `json:"claimedID"`
	Method        string `json:"method"`
	FrameID       string `json:"frameID"`
	WorkID        string `json:"workID"`
	CallID        string `json:"callID"`
}

type normalizedReportInput struct {
	Provenance         string
	SourceKind         string
	RawPhase           string
	RawItemID          string
	RawTextSHA256      string
	SigAlg             string
	Sig                []byte
	SignerKeyFP        string
	InboundWitnessJSON string
}

func isCanonicalSHA256Hex(s string) bool {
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

func normalizeReportProvenance(raw string) string {
	if raw == "" {
		return ProvenanceLegacy
	}
	return raw
}

func parseInboundWitness(raw string) (InboundWitness, error) {
	var w InboundWitness
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		return InboundWitness{}, fmt.Errorf("inbound_witness_json 不是合法 JSON: %w", err)
	}
	return w, nil
}

func validateSignedWitness(raw, work, sourceService, callID string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("RecordV2Atomic: signed_verified 必须携带 strict 入站目击快照 inbound_witness_json")
	}
	w, err := parseInboundWitness(raw)
	if err != nil {
		return fmt.Errorf("RecordV2Atomic: %w", err)
	}
	if w.AuthMode != InboundAuthModeStrict || !w.Authenticated {
		return fmt.Errorf("RecordV2Atomic: signed_verified 的目击快照必须是 strict 已认证（authMode=%q authenticated=%v）", w.AuthMode, w.Authenticated)
	}
	if strings.TrimSpace(w.PeerID) == "" || w.PeerID != sourceService {
		return fmt.Errorf("RecordV2Atomic: signed_verified 的目击快照 peerID=%q 与来源 %q 不一致", w.PeerID, sourceService)
	}
	if w.Method != InboundMethodReportResult && w.Method != InboundMethodStore {
		return fmt.Errorf("RecordV2Atomic: signed_verified 的目击快照方法 %q 不属于两条补报入口", w.Method)
	}
	if strings.TrimSpace(w.FrameID) == "" {
		return errors.New("RecordV2Atomic: signed_verified 的目击快照缺少 frameID")
	}
	if w.WorkID != work {
		return fmt.Errorf("RecordV2Atomic: signed_verified 的目击快照 workID=%q 与落库 work %q 不一致", w.WorkID, work)
	}
	if w.CallID != callID {
		return fmt.Errorf("RecordV2Atomic: signed_verified 的目击快照 callID=%q 与补报 call_id %q 不一致", w.CallID, callID)
	}
	return nil
}

func validateUnsignedWitness(raw, work, sourceService, callID string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	w, err := parseInboundWitness(raw)
	if err != nil {
		return fmt.Errorf("RecordV2Atomic: %w", err)
	}
	if w.AuthMode != InboundAuthModeOff || w.Authenticated || w.PeerID != "" {
		return fmt.Errorf("RecordV2Atomic: unsigned_self_report 的目击快照必须是 off 且未认证（authMode=%q authenticated=%v peerID=%q）", w.AuthMode, w.Authenticated, w.PeerID)
	}
	if w.Method != "" && w.Method != InboundMethodReportResult && w.Method != InboundMethodStore {
		return fmt.Errorf("RecordV2Atomic: unsigned_self_report 的目击快照方法 %q 不属于两条补报入口", w.Method)
	}
	if w.WorkID != "" && w.WorkID != work {
		return fmt.Errorf("RecordV2Atomic: unsigned_self_report 的目击快照 workID=%q 与落库 work %q 不一致", w.WorkID, work)
	}
	if w.CallID != "" && w.CallID != callID {
		return fmt.Errorf("RecordV2Atomic: unsigned_self_report 的目击快照 callID=%q 与补报 call_id %q 不一致", w.CallID, callID)
	}
	if w.ClaimedID == "" && sourceService != "" {
		return errors.New("RecordV2Atomic: unsigned_self_report 的目击快照缺少 claimedID")
	}
	return nil
}

func normalizeReportInput(work, content string, r *V2ReportInput) (normalizedReportInput, error) {
	n := normalizedReportInput{
		Provenance:         r.Provenance,
		SourceKind:         r.SourceKind,
		RawPhase:           r.RawPhase,
		RawItemID:          r.RawItemID,
		RawTextSHA256:      r.RawTextSHA256,
		SigAlg:             r.SigAlg,
		Sig:                append([]byte(nil), r.Sig...),
		SignerKeyFP:        r.SignerKeyFP,
		InboundWitnessJSON: r.InboundWitnessJSON,
	}
	switch r.Provenance {
	case "":
		if r.SigAlg != "" || len(r.Sig) != 0 || r.SignerKeyFP != "" {
			return normalizedReportInput{}, errors.New("RecordV2Atomic: 携带签名字段时必须显式声明 provenance=signed_verified")
		}
		n.Provenance = ProvenanceUnsignedSelfReport
		if n.SourceKind == "" {
			n.SourceKind = SourceKindOwnerTool
		}
		if n.RawPhase == "" {
			n.RawPhase = r.Phase
		}
		if n.RawItemID == "" {
			n.RawItemID = r.RemoteItemID
		}
		if n.RawTextSHA256 == "" {
			n.RawTextSHA256 = reportsig.TextSHA256(content)
		}
	case ProvenanceUnsignedSelfReport:
	case ProvenanceSignedVerified:
	case ProvenanceLegacy:
		return normalizedReportInput{}, errors.New("RecordV2Atomic: 新写入的补报不能声明 provenance=legacy")
	default:
		return normalizedReportInput{}, fmt.Errorf("RecordV2Atomic: 不支持的 provenance %q", r.Provenance)
	}

	switch n.Provenance {
	case ProvenanceUnsignedSelfReport:
		if n.SigAlg != "" || len(n.Sig) != 0 || n.SignerKeyFP != "" {
			return normalizedReportInput{}, errors.New("RecordV2Atomic: unsigned_self_report 的签名四列必须为空")
		}
		if n.SourceKind != SourceKindOwnerTool && n.SourceKind != SourceKindWorkAgent {
			return normalizedReportInput{}, fmt.Errorf("RecordV2Atomic: unsigned_self_report 的 source_kind 必须是 %s 或 %s，收到 %q",
				SourceKindOwnerTool, SourceKindWorkAgent, n.SourceKind)
		}
		if n.RawPhase == "" {
			return normalizedReportInput{}, errors.New("RecordV2Atomic: 补报 raw_phase 必填")
		}
		if !isCanonicalSHA256Hex(n.RawTextSHA256) {
			return normalizedReportInput{}, fmt.Errorf("RecordV2Atomic: 补报 raw_text_sha256 必须是 64 位小写十六进制，收到 %q", n.RawTextSHA256)
		}
		if err := validateUnsignedWitness(n.InboundWitnessJSON, work, r.SourceService, r.CallID); err != nil {
			return normalizedReportInput{}, err
		}
	case ProvenanceSignedVerified:
		if n.SourceKind != SourceKindOwnerTool && n.SourceKind != SourceKindWorkAgent {
			return normalizedReportInput{}, fmt.Errorf("RecordV2Atomic: signed_verified 的 source_kind 必须是 %s 或 %s，收到 %q",
				SourceKindOwnerTool, SourceKindWorkAgent, n.SourceKind)
		}
		if n.RawPhase == "" {
			return normalizedReportInput{}, errors.New("RecordV2Atomic: 补报 raw_phase 必填")
		}
		if !isCanonicalSHA256Hex(n.RawTextSHA256) {
			return normalizedReportInput{}, fmt.Errorf("RecordV2Atomic: 补报 raw_text_sha256 必须是 64 位小写十六进制，收到 %q", n.RawTextSHA256)
		}
		if n.SigAlg != SigAlgEd25519 {
			return normalizedReportInput{}, fmt.Errorf("RecordV2Atomic: signed_verified 的 sig_alg 必须是 %q，收到 %q", SigAlgEd25519, n.SigAlg)
		}
		if len(n.Sig) != ed25519.SignatureSize {
			return normalizedReportInput{}, fmt.Errorf("RecordV2Atomic: signed_verified 的 sig 必须是 %d 字节原始签名，收到 %d 字节", ed25519.SignatureSize, len(n.Sig))
		}
		if !isCanonicalSHA256Hex(n.SignerKeyFP) {
			return normalizedReportInput{}, fmt.Errorf("RecordV2Atomic: signed_verified 的 signer_key_fp 必须是 64 位小写十六进制，收到 %q", n.SignerKeyFP)
		}
		if err := validateSignedWitness(n.InboundWitnessJSON, work, r.SourceService, r.CallID); err != nil {
			return normalizedReportInput{}, err
		}
	}
	return n, nil
}

// sameReportIdentity 判定既有回执与本候选是否为同一份记录（§4.4）。
// 目击快照 inbound_witness_json 是每次入站的 L3 记录，重试可能来自新帧，故不参与身份比较。
func sameReportIdentity(stored ReportReceipt, work, sourceService, reportID, payloadHash string, r *V2ReportInput, norm normalizedReportInput) bool {
	if stored.Work != work || stored.SourceService != sourceService || stored.ReportID != reportID {
		return false
	}
	if stored.PayloadHash != payloadHash {
		return false
	}
	if stored.CallID != r.CallID || stored.ReportSeq != r.ReportSeq || stored.Final != r.Final {
		return false
	}
	if stored.Provenance != norm.Provenance || stored.SourceKind != norm.SourceKind {
		return false
	}
	if stored.RawPhase != norm.RawPhase || stored.RemoteItemID != norm.RawItemID || stored.RawTextSHA256 != norm.RawTextSHA256 {
		return false
	}
	if !bytes.Equal(stored.Data, r.Data) {
		return false
	}
	if reportsig.DataWireSHA256(stored.Data) != reportsig.DataWireSHA256(r.Data) {
		return false
	}
	if stored.SigAlg != norm.SigAlg || stored.SignerKeyFP != norm.SignerKeyFP || !bytes.Equal(stored.Sig, norm.Sig) {
		return false
	}
	return true
}

func verifyStoredReportProvenance(ctx context.Context, tx *sql.Tx, work, sourceService, reportID, wantProvenance string) error {
	var (
		provenance string
		sigAlg     string
		sig        []byte
		fp         string
	)
	if err := tx.QueryRowContext(ctx,
		`SELECT provenance, sig_alg, sig, signer_key_fp FROM report_receipts
		 WHERE work = ? AND source_service = ? AND report_id = ?`,
		work, sourceService, reportID).Scan(&provenance, &sigAlg, &sig, &fp); err != nil {
		return fmt.Errorf("RecordV2Atomic: 校验补报回执落库组合: %w", err)
	}
	switch wantProvenance {
	case ProvenanceSignedVerified:
		if provenance != wantProvenance || sigAlg != SigAlgEd25519 || len(sig) != ed25519.SignatureSize || !isCanonicalSHA256Hex(fp) {
			return fmt.Errorf("RecordV2Atomic: signed_verified 回执落库组合不一致（provenance=%q sig_alg=%q sig=%d字节 signer_key_fp合法=%v）",
				provenance, sigAlg, len(sig), isCanonicalSHA256Hex(fp))
		}
	case ProvenanceUnsignedSelfReport:
		if provenance != wantProvenance || sigAlg != "" || len(sig) != 0 || fp != "" {
			return fmt.Errorf("RecordV2Atomic: unsigned_self_report 回执落库组合不一致（provenance=%q sig_alg=%q sig=%d字节 signer_key_fp=%q）",
				provenance, sigAlg, len(sig), fp)
		}
	default:
		return fmt.Errorf("RecordV2Atomic: 新回执不能写入 provenance %q", wantProvenance)
	}
	return nil
}
