package reportverify

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const TrustedKeysSchema = "sump.reportverify.trusted_keys.v1"

// CandidateKey 是账本之外信任根给出的一把候选原始 Ed25519 公钥。
type CandidateKey struct {
	Label     string
	PublicKey []byte
}

// TrustRoot 只保存调用者显式提供的账本外候选公钥；构造后不可变。
type TrustRoot struct {
	keys []trustedKey
}

type trustedKey struct {
	label       string
	publicKey   ed25519.PublicKey
	fingerprint string
}

// NewTrustRoot 校验并复制候选原始公钥（必须为 32 字节）。空候选集合法，
// 但此时任何已签回执都只能得到 unknown，绝不会通过。
func NewTrustRoot(candidates ...CandidateKey) (*TrustRoot, error) {
	root := &TrustRoot{}
	seen := make(map[string]bool, len(candidates))
	for i, candidate := range candidates {
		fingerprint, err := KeyFingerprint(candidate.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("可信候选公钥 #%d: %w", i+1, err)
		}
		if seen[fingerprint] {
			continue
		}
		seen[fingerprint] = true
		publicKey := append(ed25519.PublicKey(nil), candidate.PublicKey...)
		root.keys = append(root.keys, trustedKey{
			label:       candidate.Label,
			publicKey:   publicKey,
			fingerprint: fingerprint,
		})
	}
	return root, nil
}

// Fingerprints 返回按字典序排列的候选公钥指纹副本。
func (r *TrustRoot) Fingerprints() []string {
	out := make([]string, 0)
	if r == nil {
		return out
	}
	for _, key := range r.keys {
		out = append(out, key.fingerprint)
	}
	sort.Strings(out)
	return out
}

// Len 返回去重后的候选公钥数量。
func (r *TrustRoot) Len() int {
	if r == nil {
		return 0
	}
	return len(r.keys)
}

func (r *TrustRoot) lookup(fingerprint string) *trustedKey {
	if r == nil {
		return nil
	}
	for i := range r.keys {
		if r.keys[i].fingerprint == fingerprint {
			return &r.keys[i]
		}
	}
	return nil
}

type trustedKeysDocument struct {
	Schema string            `json:"schema"`
	Keys   []trustedKeyEntry `json:"keys"`
}

type trustedKeyEntry struct {
	Label              string  `json:"label,omitempty"`
	PublicKeyHex       *string `json:"public_key_hex,omitempty"`
	PublicKeyBase64URL *string `json:"public_key_base64url,omitempty"`
}

// ParseTrustedKeys 解析账本外候选公钥文件。每把钥匙必须且只能给出
// public_key_hex 或 public_key_base64url（无填充或规范带填充的 URL 编码）。
func ParseTrustedKeys(raw []byte) (*TrustRoot, error) {
	var document trustedKeysDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, fmt.Errorf("可信公钥文件不是合法 JSON: %w", err)
	}
	if document.Schema != TrustedKeysSchema {
		return nil, fmt.Errorf("可信公钥文件 schema 必须为 %q，收到 %q", TrustedKeysSchema, document.Schema)
	}
	if document.Keys == nil {
		return nil, fmt.Errorf("可信公钥文件缺少 keys 数组")
	}
	candidates := make([]CandidateKey, 0, len(document.Keys))
	for i, entry := range document.Keys {
		publicKey, err := entry.decodePublicKey()
		if err != nil {
			return nil, fmt.Errorf("可信公钥文件 keys[%d] 非法: %w", i, err)
		}
		candidates = append(candidates, CandidateKey{Label: entry.Label, PublicKey: publicKey})
	}
	return NewTrustRoot(candidates...)
}

func (e trustedKeyEntry) decodePublicKey() ([]byte, error) {
	if (e.PublicKeyHex == nil) == (e.PublicKeyBase64URL == nil) {
		return nil, fmt.Errorf("必须且只能提供 public_key_hex 或 public_key_base64url 之一")
	}
	if e.PublicKeyHex != nil {
		raw, err := hex.DecodeString(*e.PublicKeyHex)
		if err != nil {
			return nil, fmt.Errorf("public_key_hex 不是合法十六进制: %w", err)
		}
		return raw, nil
	}
	text := *e.PublicKeyBase64URL
	if strings.ContainsAny(text, "\r\n") {
		return nil, fmt.Errorf("public_key_base64url 含空白字符")
	}
	var (
		raw []byte
		err error
	)
	if strings.Contains(text, "=") {
		raw, err = base64.URLEncoding.Strict().DecodeString(text)
	} else {
		raw, err = base64.RawURLEncoding.Strict().DecodeString(text)
	}
	if err != nil {
		return nil, fmt.Errorf("public_key_base64url 不是合法无填充/带填充 base64url: %w", err)
	}
	return raw, nil
}
