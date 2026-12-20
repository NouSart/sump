package reportsig

import (
	"crypto/ed25519"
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

type RawFields struct {
	Work          string
	CallID        string
	SourceService string
	ReportID      string
	ReportSeq     int64
	RemoteItemID  string
	RawPhase      string
	Final         bool
	Text          string
	Data          []byte
}

type Envelope struct {
	SigAlg      string `msgpack:"sig_alg,omitempty" json:"sig_alg,omitempty"`
	SignerKeyFP string `msgpack:"signer_key_fp,omitempty" json:"signer_key_fp,omitempty"`
	Sig         []byte `msgpack:"sig,omitempty" json:"sig,omitempty"`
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

type digestParts struct {
	bodySHA256     string
	dataTag        any
	dataWireSHA256 string
	jcs            []byte
	digest         [32]byte
}

func (e Envelope) IsMissing() bool {
	return e.SigAlg == "" && e.SignerKeyFP == "" && len(e.Sig) == 0
}

func (e Envelope) ValidateShape() error {
	if e.SigAlg != AlgEd25519 {
		return fmt.Errorf("报告签名字段畸形: sig_alg 必须为 %q", AlgEd25519)
	}
	if !isKeyFingerprint(e.SignerKeyFP) {
		return fmt.Errorf("报告签名字段畸形: signer_key_fp 必须为 64 位小写十六进制")
	}
	if len(e.Sig) != ed25519.SignatureSize {
		return fmt.Errorf("报告签名字段畸形: sig 应为 %d 字节原始签名，实际 %d 字节", ed25519.SignatureSize, len(e.Sig))
	}
	return nil
}

func KeyFingerprint(publicKey []byte) (string, error) {
	if len(publicKey) != ed25519.PublicKeySize {
		return "", fmt.Errorf("报告签名公钥应为 %d 字节原始 Ed25519 公钥，实际 %d 字节", ed25519.PublicKeySize, len(publicKey))
	}
	sum := sha256.Sum256(publicKey)
	return hex.EncodeToString(sum[:]), nil
}

func TextSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func Digest(raw RawFields, role, signerKeyFP string) ([32]byte, error) {
	parts, err := digestWithDomain(raw, role, signerKeyFP, Domain)
	if err != nil {
		return [32]byte{}, err
	}
	return parts.digest, nil
}

func Sign(raw RawFields, role string, seed []byte) (Envelope, error) {
	if len(seed) != ed25519.SeedSize {
		return Envelope{}, fmt.Errorf("报告签名私钥种子应为 %d 字节，实际 %d 字节", ed25519.SeedSize, len(seed))
	}
	key := ed25519.NewKeyFromSeed(seed)
	publicKey := key.Public().(ed25519.PublicKey)
	fingerprint, err := KeyFingerprint(publicKey)
	if err != nil {
		return Envelope{}, err
	}
	digest, err := Digest(raw, role, fingerprint)
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{
		SigAlg:      AlgEd25519,
		SignerKeyFP: fingerprint,
		Sig:         ed25519.Sign(key, digest[:]),
	}, nil
}

func Verify(publicKey []byte, raw RawFields, role string, env Envelope) error {
	fingerprint, err := KeyFingerprint(publicKey)
	if err != nil {
		return err
	}
	if err := env.ValidateShape(); err != nil {
		return err
	}
	if env.SignerKeyFP != fingerprint {
		return fmt.Errorf("报告签名验签失败: signer_key_fp 与公钥指纹不符")
	}
	digest, err := Digest(raw, role, fingerprint)
	if err != nil {
		return err
	}
	if !ed25519.Verify(ed25519.PublicKey(publicKey), digest[:], env.Sig) {
		return fmt.Errorf("报告签名验签失败: 摘要或签名不匹配")
	}
	return nil
}

func digestWithDomain(raw RawFields, role, signerKeyFP, domain string) (digestParts, error) {
	var parts digestParts
	if err := validateRaw(raw, role, signerKeyFP); err != nil {
		return parts, err
	}
	dataTag, err := DecodeDataTag(raw.Data)
	if err != nil {
		return parts, err
	}
	obj := digestObject{
		Domain:         domain,
		Work:           raw.Work,
		CallID:         raw.CallID,
		SourceKind:     role,
		SourceService:  raw.SourceService,
		ReportID:       raw.ReportID,
		ReportSeq:      raw.ReportSeq,
		RemoteItemID:   raw.RemoteItemID,
		RawPhase:       raw.RawPhase,
		Final:          raw.Final,
		BodySHA256:     TextSHA256(raw.Text),
		Data:           dataTag,
		DataWireSHA256: DataWireSHA256(raw.Data),
		SignerKeyFP:    signerKeyFP,
	}
	rawJSON, err := json.Marshal(obj)
	if err != nil {
		return parts, fmt.Errorf("报告签名摘要对象 JSON 编码失败: %w", err)
	}
	canonical, err := jcs.Canonicalize(rawJSON)
	if err != nil {
		return parts, fmt.Errorf("报告签名摘要对象 JCS 规范化失败: %w", err)
	}
	parts = digestParts{
		bodySHA256:     obj.BodySHA256,
		dataTag:        dataTag,
		dataWireSHA256: obj.DataWireSHA256,
		jcs:            canonical,
		digest:         sha256.Sum256(canonical),
	}
	return parts, nil
}

func validateRaw(raw RawFields, role, signerKeyFP string) error {
	if role != RoleOwnerTool && role != RoleWorkAgent {
		return fmt.Errorf("报告来源角色必须是 %s 或 %s，收到 %q", RoleOwnerTool, RoleWorkAgent, role)
	}
	if raw.ReportSeq < 1 || raw.ReportSeq > MaxReportSeq {
		return fmt.Errorf("report_seq 必须是 1..%d 的 JSON 整数，收到 %d", MaxReportSeq, raw.ReportSeq)
	}
	if !isKeyFingerprint(signerKeyFP) {
		return fmt.Errorf("signer_key_fp 必须为 64 位小写十六进制")
	}
	fields := []struct {
		name  string
		value string
	}{
		{"work", raw.Work},
		{"call_id", raw.CallID},
		{"source_service", raw.SourceService},
		{"report_id", raw.ReportID},
		{"remote_item_id", raw.RemoteItemID},
		{"raw_phase", raw.RawPhase},
	}
	for _, field := range fields {
		if !utf8.ValidString(field.value) {
			return fmt.Errorf("报告签名字段 %s 不是合法 UTF-8", field.name)
		}
	}
	return nil
}

func isKeyFingerprint(s string) bool {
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
