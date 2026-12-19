package reportverify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/NouSart/sump/protocol/jcs"
)

const frozenVectorsSHA256 = "b8a141cd0ab12ad70f94acd55ccd6f31d28ff831e779ab73dac9007131526893"

type frozenVectorFile struct {
	Domain        string               `json:"domain"`
	SigAlg        string               `json:"sig_alg"`
	Keys          []frozenKey          `json:"keys"`
	DataVectors   []frozenDataVector   `json:"data_vectors"`
	DigestVectors []frozenDigestVector `json:"digest_vectors"`
	SignVectors   []frozenSignVector   `json:"sign_vectors"`
}

type frozenKey struct {
	Name         string `json:"name"`
	SeedHex      string `json:"seed_hex"`
	PublicKeyHex string `json:"public_key_hex"`
	Fingerprint  string `json:"fingerprint"`
}

type frozenDataVector struct {
	Name       string          `json:"name"`
	WireHex    string          `json:"wire_hex"`
	WireSHA256 string          `json:"wire_sha256"`
	Tag        json.RawMessage `json:"tag"`
}

type frozenRawFields struct {
	Work          string `json:"work"`
	CallID        string `json:"call_id"`
	SourceService string `json:"source_service"`
	ReportID      string `json:"report_id"`
	ReportSeq     int64  `json:"report_seq"`
	RemoteItemID  string `json:"remote_item_id"`
	RawPhase      string `json:"raw_phase"`
	Final         bool   `json:"final"`
	Text          string `json:"text"`
	DataHex       string `json:"data_hex"`
}

type frozenDigestExpected struct {
	BodySHA256     string          `json:"body_sha256"`
	DataWireSHA256 string          `json:"data_wire_sha256"`
	DataTag        json.RawMessage `json:"data_tag"`
	JCS            string          `json:"jcs"`
	Digest         string          `json:"digest"`
}

type frozenDigestVector struct {
	Name        string               `json:"name"`
	Domain      string               `json:"domain"`
	Role        string               `json:"role"`
	SignerKeyFP string               `json:"signer_key_fp"`
	Raw         frozenRawFields      `json:"raw"`
	Expected    frozenDigestExpected `json:"expected"`
}

type frozenSignExpected struct {
	SigAlg      string `json:"sig_alg"`
	SignerKeyFP string `json:"signer_key_fp"`
	SigHex      string `json:"sig_hex"`
	Digest      string `json:"digest"`
}

type frozenSignVector struct {
	Name     string             `json:"name"`
	Role     string             `json:"role"`
	SeedHex  string             `json:"seed_hex"`
	Raw      frozenRawFields    `json:"raw"`
	Expected frozenSignExpected `json:"expected"`
}

func loadFrozenVectors(t *testing.T) (frozenVectorFile, []byte) {
	t.Helper()
	path := filepath.Join("..", "protocol", "reportsig", "testdata", "vectors.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 B2.1 冻结向量失败: %v", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != frozenVectorsSHA256 {
		t.Fatalf("冻结向量文件 SHA-256 = %s，期望 %s（B2.1 冻结版本已变化）", got, frozenVectorsSHA256)
	}
	var file frozenVectorFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("解析冻结向量失败: %v", err)
	}
	if file.Domain != Domain || file.SigAlg != AlgEd25519 {
		t.Fatalf("向量头部 domain/alg = %q/%q，期望 %q/%q", file.Domain, file.SigAlg, Domain, AlgEd25519)
	}
	return file, raw
}

func canonicalJSON(t *testing.T, raw []byte) []byte {
	t.Helper()
	out, err := jcs.Canonicalize(raw)
	if err != nil {
		t.Fatalf("JCS 规范化失败: %v", err)
	}
	return out
}

func tagCanonical(t *testing.T, tag any) []byte {
	t.Helper()
	if tag == nil {
		return canonicalJSON(t, []byte("null"))
	}
	raw, err := json.Marshal(tag)
	if err != nil {
		t.Fatalf("标签树 JSON 编码失败: %v", err)
	}
	return canonicalJSON(t, raw)
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	out, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex 解码失败: %v", err)
	}
	return out
}

func frozenSignVectorByName(t *testing.T, file frozenVectorFile, name string) frozenSignVector {
	t.Helper()
	for _, vec := range file.SignVectors {
		if vec.Name == name {
			return vec
		}
	}
	t.Fatalf("冻结签名向量缺少 %q", name)
	return frozenSignVector{}
}

func frozenKeyByName(t *testing.T, file frozenVectorFile, name string) frozenKey {
	t.Helper()
	for _, key := range file.Keys {
		if key.Name == name {
			return key
		}
	}
	t.Fatalf("冻结密钥缺少 %q", name)
	return frozenKey{}
}

func TestFrozenVectorFilePinnedAndCovered(t *testing.T) {
	file, _ := loadFrozenVectors(t)
	if len(file.Keys) != 2 {
		t.Fatalf("冻结密钥数量 = %d，期望 2", len(file.Keys))
	}
	wantData := []string{
		"empty_missing", "msgpack_nil", "bool_true", "bool_false", "int_zero",
		"int_negative_fixint_minus_one", "int64_min", "int64_max", "uint64_max",
		"uint8_one", "fixint_one", "float32_one", "float32_neg_zero", "float32_nan_payload",
		"float64_one", "float64_neg_zero", "float64_nan_payload", "float64_pos_inf",
		"bin_empty", "bin_url_alphabet", "bin_00ff10", "ext_fixext1_neg1", "ext_fixext2",
		"ext_fixext4", "ext_fixext8", "ext_fixext16", "ext_ext8", "ext_ext16", "ext_ext32",
		"str_unicode", "arr_empty", "arr_fix_nested", "map_empty", "map_int_key",
		"map_str_key_one", "map_duplicate_keys", "map_non_string_keys", "map_nested_baseline",
	}
	dataNames := make(map[string]bool, len(file.DataVectors))
	for _, vec := range file.DataVectors {
		dataNames[vec.Name] = true
	}
	for _, name := range wantData {
		if !dataNames[name] {
			t.Fatalf("冻结 data 向量缺少 %q", name)
		}
	}
	wantDigest := []string{
		"baseline", "field_change_domain_v2", "field_change_work", "field_change_call_id",
		"field_change_source_kind", "field_change_source_service", "field_change_report_id",
		"field_change_report_seq", "field_change_remote_item_id", "field_change_raw_phase",
		"field_change_final", "field_change_body_sha256", "field_change_data",
		"field_change_data_wire_sha256", "field_change_signer_key_fp",
		"data_missing_or_empty", "data_msgpack_nil", "text_tail_beyond_8000_A",
		"text_tail_beyond_8000_B", "report_seq_max_safe_integer", "string_escaping_fields",
	}
	digestNames := make(map[string]bool, len(file.DigestVectors))
	for _, vec := range file.DigestVectors {
		digestNames[vec.Name] = true
	}
	for _, name := range wantDigest {
		if !digestNames[name] {
			t.Fatalf("冻结摘要向量缺少 %q", name)
		}
	}
	wantSign := []string{
		"baseline_owner_tool", "baseline_work_agent", "baseline_other_key",
		"text_tail_beyond_8000_A", "text_tail_beyond_8000_B", "data_msgpack_nil",
		"report_seq_max_safe_integer",
	}
	signNames := make(map[string]bool, len(file.SignVectors))
	for _, vec := range file.SignVectors {
		signNames[vec.Name] = true
	}
	for _, name := range wantSign {
		if !signNames[name] {
			t.Fatalf("冻结签名向量缺少 %q", name)
		}
	}
	t.Logf("冻结向量 %s：keys=%d data=%d digest=%d sign=%d", frozenVectorsSHA256,
		len(file.Keys), len(file.DataVectors), len(file.DigestVectors), len(file.SignVectors))
}

func TestFrozenKeysCrossCheck(t *testing.T) {
	file, _ := loadFrozenVectors(t)
	seen := map[string]bool{}
	for _, key := range file.Keys {
		t.Run(key.Name, func(t *testing.T) {
			seed := mustHex(t, key.SeedHex)
			if len(seed) != ed25519.SeedSize {
				t.Fatalf("seed 长度 = %d", len(seed))
			}
			privateKey := ed25519.NewKeyFromSeed(seed)
			publicKey := privateKey.Public().(ed25519.PublicKey)
			if got := hex.EncodeToString(publicKey); got != key.PublicKeyHex {
				t.Fatalf("公钥 = %s，期望 %s", got, key.PublicKeyHex)
			}
			fingerprint, err := KeyFingerprint(publicKey)
			if err != nil {
				t.Fatalf("KeyFingerprint 失败: %v", err)
			}
			if fingerprint != key.Fingerprint {
				t.Fatalf("指纹 = %s，期望 %s", fingerprint, key.Fingerprint)
			}
			sum := sha256.Sum256(publicKey)
			if fingerprint != hex.EncodeToString(sum[:]) {
				t.Fatalf("指纹必须等于对 32 字节原始公钥的 SHA-256")
			}
			encoded := base64.RawURLEncoding.EncodeToString(publicKey)
			decoded, err := base64.RawURLEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatalf("base64url 往返失败: %v", err)
			}
			fromCard, err := KeyFingerprint(decoded)
			if err != nil || fromCard != key.Fingerprint {
				t.Fatalf("从名册 base64url 解码后的原始公钥指纹 = %q，期望 %q (err=%v)", fromCard, key.Fingerprint, err)
			}
			textSum := sha256.Sum256([]byte(encoded))
			if hex.EncodeToString(textSum[:]) == fingerprint {
				t.Fatalf("指纹不得对 base64url 文本再哈希")
			}
			if seen[fingerprint] {
				t.Fatalf("冻结密钥指纹重复: %s", fingerprint)
			}
			seen[fingerprint] = true
		})
	}
}

func TestFrozenDataVectorsByteExact(t *testing.T) {
	file, _ := loadFrozenVectors(t)
	matched := 0
	for _, vec := range file.DataVectors {
		t.Run(vec.Name, func(t *testing.T) {
			wire := mustHex(t, vec.WireHex)
			if got := DataWireSHA256(wire); got != vec.WireSHA256 {
				t.Fatalf("wire_sha256 = %s，期望 %s", got, vec.WireSHA256)
			}
			tag, err := DecodeDataTag(wire)
			if err != nil {
				t.Fatalf("DecodeDataTag 失败: %v", err)
			}
			got := tagCanonical(t, tag)
			want := canonicalJSON(t, vec.Tag)
			if !bytes.Equal(got, want) {
				t.Fatalf("标签树规范化字节不一致:\n得到 %s\n期望 %s", got, want)
			}
			if tag == nil && string(want) != "null" {
				t.Fatalf("空字节只能对应 null 标签，实际期望 %s", want)
			}
			matched++
		})
	}
	if matched != len(file.DataVectors) || matched == 0 {
		t.Fatalf("data 向量校验数 = %d，总数 = %d", matched, len(file.DataVectors))
	}
	t.Logf("独立标签解码器逐字匹配全部 %d 条冻结 data_vectors", matched)
}

func frozenDigestInput(t *testing.T, vec frozenDigestVector) (DigestInput, []byte) {
	t.Helper()
	data := mustHex(t, vec.Raw.DataHex)
	bodyHash := TextSHA256(vec.Raw.Text)
	if bodyHash != vec.Expected.BodySHA256 {
		t.Fatalf("原始正文 UTF-8 SHA-256 = %s，期望 %s", bodyHash, vec.Expected.BodySHA256)
	}
	return DigestInput{
		Work:          vec.Raw.Work,
		CallID:        vec.Raw.CallID,
		SourceKind:    vec.Role,
		SourceService: vec.Raw.SourceService,
		ReportID:      vec.Raw.ReportID,
		ReportSeq:     vec.Raw.ReportSeq,
		RemoteItemID:  vec.Raw.RemoteItemID,
		RawPhase:      vec.Raw.RawPhase,
		Final:         vec.Raw.Final,
		BodySHA256:    bodyHash,
		Data:          data,
		SignerKeyFP:   vec.SignerKeyFP,
	}, data
}

func TestFrozenDigestVectorsByteExact(t *testing.T) {
	file, _ := loadFrozenVectors(t)
	var baseline map[string]json.RawMessage
	matched := 0
	for _, vec := range file.DigestVectors {
		t.Run(vec.Name, func(t *testing.T) {
			input, _ := frozenDigestInput(t, vec)
			parts, err := computeDigest(input, vec.Domain)
			if err != nil {
				t.Fatalf("独立摘要重建失败: %v", err)
			}
			if parts.BodySHA256 != vec.Expected.BodySHA256 {
				t.Fatalf("body_sha256 = %s，期望 %s", parts.BodySHA256, vec.Expected.BodySHA256)
			}
			if parts.DataWireSHA256 != vec.Expected.DataWireSHA256 {
				t.Fatalf("data_wire_sha256 = %s，期望 %s", parts.DataWireSHA256, vec.Expected.DataWireSHA256)
			}
			if got, want := tagCanonical(t, parts.DataTag), canonicalJSON(t, vec.Expected.DataTag); !bytes.Equal(got, want) {
				t.Fatalf("data_tag 不一致:\n得到 %s\n期望 %s", got, want)
			}
			if got := string(parts.Canonical); got != vec.Expected.JCS {
				t.Fatalf("JCS 字节不一致:\n得到 %s\n期望 %s", got, vec.Expected.JCS)
			}
			if got := hex.EncodeToString(parts.Digest[:]); got != vec.Expected.Digest {
				t.Fatalf("digest = %s，期望 %s", got, vec.Expected.Digest)
			}
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(parts.Canonical, &keys); err != nil {
				t.Fatalf("摘要对象不是合法 JSON: %v", err)
			}
			if len(keys) != 14 {
				t.Fatalf("摘要对象应恰有 14 键，实际 %d", len(keys))
			}
			for _, key := range []string{
				"domain", "work", "call_id", "source_kind", "source_service", "report_id",
				"report_seq", "remote_item_id", "raw_phase", "final", "body_sha256", "data",
				"data_wire_sha256", "signer_key_fp",
			} {
				if _, ok := keys[key]; !ok {
					t.Fatalf("摘要对象缺少键 %q", key)
				}
			}
			if vec.Name == "baseline" {
				baseline = keys
			}
			if vec.Domain == Domain {
				public, err := ComputeDigest(input)
				if err != nil {
					t.Fatalf("公共 ComputeDigest 失败: %v", err)
				}
				if hex.EncodeToString(public.Digest[:]) != vec.Expected.Digest || string(public.Canonical) != vec.Expected.JCS {
					t.Fatalf("v1 公共摘要与冻结向量不一致")
				}
			} else {
				public, err := ComputeDigest(input)
				if err != nil {
					t.Fatalf("公共 ComputeDigest 失败: %v", err)
				}
				if hex.EncodeToString(public.Digest[:]) == vec.Expected.Digest {
					t.Fatalf("异域 %q 摘要不得等于 v1 公共摘要", vec.Domain)
				}
			}
			matched++
		})
	}
	if matched != len(file.DigestVectors) || matched == 0 {
		t.Fatalf("digest 向量校验数 = %d，总数 = %d", matched, len(file.DigestVectors))
	}
	if baseline == nil {
		t.Fatalf("缺少 baseline 摘要向量")
	}

	byName := make(map[string]frozenDigestVector, len(file.DigestVectors))
	for _, vec := range file.DigestVectors {
		byName[vec.Name] = vec
	}
	wantDelta := map[string][]string{
		"field_change_domain_v2":        {"domain"},
		"field_change_work":             {"work"},
		"field_change_call_id":          {"call_id"},
		"field_change_source_kind":      {"source_kind"},
		"field_change_source_service":   {"source_service"},
		"field_change_report_id":        {"report_id"},
		"field_change_report_seq":       {"report_seq"},
		"field_change_remote_item_id":   {"remote_item_id"},
		"field_change_raw_phase":        {"raw_phase"},
		"field_change_final":            {"final"},
		"field_change_body_sha256":      {"body_sha256"},
		"field_change_data":             {"data", "data_wire_sha256"},
		"field_change_data_wire_sha256": {"data_wire_sha256"},
		"field_change_signer_key_fp":    {"signer_key_fp"},
		"text_tail_beyond_8000_A":       {"body_sha256"},
		"text_tail_beyond_8000_B":       {"body_sha256"},
		"data_missing_or_empty":         {"data", "data_wire_sha256"},
		"data_msgpack_nil":              {"data", "data_wire_sha256"},
		"report_seq_max_safe_integer":   {"report_seq"},
		"string_escaping_fields":        {"raw_phase", "work"},
	}
	for name, want := range wantDelta {
		vec, ok := byName[name]
		if !ok {
			t.Fatalf("缺少字段变化向量 %q", name)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(vec.Expected.JCS), &obj); err != nil {
			t.Fatalf("向量 %s JCS 非法: %v", name, err)
		}
		var changed []string
		for key, before := range baseline {
			if !bytes.Equal(before, obj[key]) {
				changed = append(changed, key)
			}
		}
		sort.Strings(changed)
		if !reflect.DeepEqual(changed, want) {
			t.Fatalf("向量 %s 相对 baseline 的变化键 = %v，期望 %v", name, changed, want)
		}
	}
	t.Logf("独立摘要实现逐字匹配全部 %d 条冻结 digest_vectors（JCS/SHA-256/标签树/字段变化矩阵）", matched)
}

func receiptFromFrozenSign(t *testing.T, vec frozenSignVector) Receipt {
	t.Helper()
	bodyHash := TextSHA256(vec.Raw.Text)
	return Receipt{
		Work:          strPtr(vec.Raw.Work),
		CallID:        strPtr(vec.Raw.CallID),
		SourceService: strPtr(vec.Raw.SourceService),
		ReportID:      strPtr(vec.Raw.ReportID),
		ReportSeq:     int64Ptr(vec.Raw.ReportSeq),
		Provenance:    strPtr("signed_verified"),
		SourceKind:    strPtr(vec.Role),
		RawPhase:      strPtr(vec.Raw.RawPhase),
		RemoteItemID:  strPtr(vec.Raw.RemoteItemID),
		Final:         boolPtr(vec.Raw.Final),
		RawTextSHA256: strPtr(bodyHash),
		SigAlg:        strPtr(vec.Expected.SigAlg),
		SigHex:        strPtr(vec.Expected.SigHex),
		SignerKeyFP:   strPtr(vec.Expected.SignerKeyFP),
		DataHex:       strPtr(vec.Raw.DataHex),
	}
}

func TestFrozenSignVectorsByteExactAndOfflineVerify(t *testing.T) {
	file, _ := loadFrozenVectors(t)
	matched := 0
	for _, vec := range file.SignVectors {
		t.Run(vec.Name, func(t *testing.T) {
			seed := mustHex(t, vec.SeedHex)
			privateKey := ed25519.NewKeyFromSeed(seed)
			publicKey := privateKey.Public().(ed25519.PublicKey)
			fingerprint, err := KeyFingerprint(publicKey)
			if err != nil {
				t.Fatalf("KeyFingerprint 失败: %v", err)
			}
			if vec.Expected.SigAlg != AlgEd25519 || vec.Expected.SignerKeyFP != fingerprint {
				t.Fatalf("冻结签名信封 alg/fp = %q/%q，期望 %q/%q", vec.Expected.SigAlg, vec.Expected.SignerKeyFP, AlgEd25519, fingerprint)
			}
			data := mustHex(t, vec.Raw.DataHex)
			input := DigestInput{
				Work:          vec.Raw.Work,
				CallID:        vec.Raw.CallID,
				SourceKind:    vec.Role,
				SourceService: vec.Raw.SourceService,
				ReportID:      vec.Raw.ReportID,
				ReportSeq:     vec.Raw.ReportSeq,
				RemoteItemID:  vec.Raw.RemoteItemID,
				RawPhase:      vec.Raw.RawPhase,
				Final:         vec.Raw.Final,
				BodySHA256:    TextSHA256(vec.Raw.Text),
				Data:          data,
				SignerKeyFP:   fingerprint,
			}
			parts, err := ComputeDigest(input)
			if err != nil {
				t.Fatalf("ComputeDigest 失败: %v", err)
			}
			if got := hex.EncodeToString(parts.Digest[:]); got != vec.Expected.Digest {
				t.Fatalf("digest = %s，期望 %s", got, vec.Expected.Digest)
			}
			signature := ed25519.Sign(privateKey, parts.Digest[:])
			if got := hex.EncodeToString(signature); got != vec.Expected.SigHex {
				t.Fatalf("sig_hex = %s，期望 %s", got, vec.Expected.SigHex)
			}
			if !ed25519.Verify(publicKey, parts.Digest[:], signature) {
				t.Fatalf("对 32 字节摘要的 Ed25519 验签失败")
			}

			receipt := receiptFromFrozenSign(t, vec)
			root, err := NewTrustRoot(CandidateKey{Label: "external:" + vec.Name, PublicKey: publicKey})
			if err != nil {
				t.Fatalf("NewTrustRoot 失败: %v", err)
			}
			result := VerifyReceipt(receipt, root)
			if result.Class != ClassPassed || result.Reason != ReasonSignatureVerified || !result.Passed() {
				t.Fatalf("离线复核正例未通过: %+v", result)
			}
			if result.MatchedKeyFP != fingerprint || result.ClaimedKeyFP != fingerprint {
				t.Fatalf("通过结果的钥指纹不符: %+v", result)
			}
			if result.Digest != vec.Expected.Digest {
				t.Fatalf("离线重建摘要 = %s，期望 %s", result.Digest, vec.Expected.Digest)
			}
			if result.MatchedKeyLabel != "external:"+vec.Name {
				t.Fatalf("通过结果未标出所匹配的可信钥标签: %+v", result)
			}

			var otherPublic ed25519.PublicKey
			for _, key := range file.Keys {
				otherSeed := mustHex(t, key.SeedHex)
				candidate := ed25519.NewKeyFromSeed(otherSeed).Public().(ed25519.PublicKey)
				if _, err := KeyFingerprint(candidate); err == nil {
					otherFP, _ := KeyFingerprint(candidate)
					if otherFP != fingerprint {
						otherPublic = candidate
						break
					}
				}
			}
			if otherPublic == nil {
				t.Fatalf("缺少另一把冻结公钥")
			}
			wrongRoot, err := NewTrustRoot(CandidateKey{Label: "wrong", PublicKey: otherPublic})
			if err != nil {
				t.Fatal(err)
			}
			unknown := VerifyReceipt(receipt, wrongRoot)
			if unknown.Class != ClassUnknown || unknown.Reason != ReasonKeyChangedUnverifiable || unknown.Passed() {
				t.Fatalf("可信候选不匹配应得 unknown，实际 %+v", unknown)
			}

			tampered := receipt
			tamperedSig := append([]byte(nil), signature...)
			tamperedSig[0] ^= 0x01
			tampered.SigHex = strPtr(hex.EncodeToString(tamperedSig))
			invalid := VerifyReceipt(tampered, root)
			if invalid.Class != ClassInvalid || invalid.Reason != ReasonSignatureInvalid || invalid.Passed() {
				t.Fatalf("可信公钥指纹相符但签名被改应得 invalid，实际 %+v", invalid)
			}
			matched++
		})
	}
	if matched != len(file.SignVectors) || matched == 0 {
		t.Fatalf("sign 向量校验数 = %d，总数 = %d", matched, len(file.SignVectors))
	}
	t.Logf("独立实现逐字复现并离线验签全部 %d 条冻结 sign_vectors（摘要+Ed25519签名完全一致）", matched)
}
