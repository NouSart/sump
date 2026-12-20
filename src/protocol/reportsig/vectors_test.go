package reportsig

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/NouSart/sump/protocol/jcs"
)

type vectorFile struct {
	Domain        string               `json:"domain"`
	SigAlg        string               `json:"sig_alg"`
	Keys          []vectorKey          `json:"keys"`
	DataVectors   []vectorDataVector   `json:"data_vectors"`
	DigestVectors []vectorDigestVector `json:"digest_vectors"`
	SignVectors   []vectorSignVector   `json:"sign_vectors"`
}

type vectorKey struct {
	Name         string `json:"name"`
	SeedHex      string `json:"seed_hex"`
	PublicKeyHex string `json:"public_key_hex"`
	Fingerprint  string `json:"fingerprint"`
}

type vectorDataVector struct {
	Name       string          `json:"name"`
	WireHex    string          `json:"wire_hex"`
	WireSHA256 string          `json:"wire_sha256"`
	Tag        json.RawMessage `json:"tag"`
}

type vectorRawFields struct {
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

type vectorDigestExpected struct {
	BodySHA256     string          `json:"body_sha256"`
	DataWireSHA256 string          `json:"data_wire_sha256"`
	DataTag        json.RawMessage `json:"data_tag"`
	JCS            string          `json:"jcs"`
	Digest         string          `json:"digest"`
}

type vectorDigestVector struct {
	Name        string               `json:"name"`
	Domain      string               `json:"domain"`
	Role        string               `json:"role"`
	SignerKeyFP string               `json:"signer_key_fp"`
	Raw         vectorRawFields      `json:"raw"`
	Expected    vectorDigestExpected `json:"expected"`
}

type vectorSignExpected struct {
	SigAlg      string `json:"sig_alg"`
	SignerKeyFP string `json:"signer_key_fp"`
	SigHex      string `json:"sig_hex"`
	Digest      string `json:"digest"`
}

type vectorSignVector struct {
	Name     string             `json:"name"`
	Role     string             `json:"role"`
	SeedHex  string             `json:"seed_hex"`
	Raw      vectorRawFields    `json:"raw"`
	Expected vectorSignExpected `json:"expected"`
}

func (r vectorRawFields) raw(t *testing.T) RawFields {
	t.Helper()
	data, err := hex.DecodeString(r.DataHex)
	if err != nil {
		t.Fatalf("raw.data_hex 非法: %v", err)
	}
	return RawFields{
		Work:          r.Work,
		CallID:        r.CallID,
		SourceService: r.SourceService,
		ReportID:      r.ReportID,
		ReportSeq:     r.ReportSeq,
		RemoteItemID:  r.RemoteItemID,
		RawPhase:      r.RawPhase,
		Final:         r.Final,
		Text:          r.Text,
		Data:          data,
	}
}

func loadFrozenVectors(t *testing.T) vectorFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "vectors.json"))
	if err != nil {
		t.Fatalf("读取冻结向量失败: %v", err)
	}
	var file vectorFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("解析冻结向量失败: %v", err)
	}
	return file
}

func canonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()
	out, err := jcs.Canonicalize(raw)
	if err != nil {
		t.Fatalf("JCS 规范化失败: %v", err)
	}
	return string(out)
}

func vectorTagCanonical(t *testing.T, tag json.RawMessage) string {
	t.Helper()
	if len(tag) == 0 {
		t.Fatalf("向量缺少 tag")
	}
	return canonicalJSON(t, []byte(tag))
}

func vectorsByName[T any](t *testing.T, items []T, name func(T) string) map[string]T {
	t.Helper()
	out := make(map[string]T, len(items))
	for _, item := range items {
		n := name(item)
		if _, dup := out[n]; dup {
			t.Fatalf("冻结向量出现重复名称 %q", n)
		}
		out[n] = item
	}
	return out
}

func TestFrozenVectorKeysAndCoverage(t *testing.T) {
	file := loadFrozenVectors(t)
	if file.Domain != Domain || file.SigAlg != AlgEd25519 {
		t.Fatalf("向量头部 domain/alg = %q/%q", file.Domain, file.SigAlg)
	}
	if len(file.Keys) < 2 {
		t.Fatalf("向量至少需要两把钥匙")
	}
	for _, key := range file.Keys {
		seed, err := hex.DecodeString(key.SeedHex)
		if err != nil || len(seed) != ed25519.SeedSize {
			t.Fatalf("钥匙 %s seed_hex 非 32 字节: %v", key.Name, err)
		}
		privateKey := ed25519.NewKeyFromSeed(seed)
		publicKey := privateKey.Public().(ed25519.PublicKey)
		if hex.EncodeToString(publicKey) != key.PublicKeyHex {
			t.Fatalf("钥匙 %s 公钥与种子不对应", key.Name)
		}
		fp, err := KeyFingerprint(publicKey)
		if err != nil || fp != key.Fingerprint {
			t.Fatalf("钥匙 %s 指纹 = %q，期望 %q (err=%v)", key.Name, fp, key.Fingerprint, err)
		}
		if !isKeyFingerprint(key.Fingerprint) {
			t.Fatalf("钥匙 %s 指纹格式非法: %q", key.Name, key.Fingerprint)
		}
	}

	dataNames := vectorsByName(t, file.DataVectors, func(v vectorDataVector) string { return v.Name })
	for _, name := range []string{
		"empty_missing", "msgpack_nil", "int64_min", "int64_max", "uint64_max",
		"float32_one", "float32_neg_zero", "float32_nan_payload",
		"float64_one", "float64_neg_zero", "float64_nan_payload",
		"bin_url_alphabet", "ext_fixext1_neg1", "ext_ext32", "ext_ext8",
		"map_int_key", "map_str_key_one", "map_duplicate_keys", "map_non_string_keys",
	} {
		if _, ok := dataNames[name]; !ok {
			t.Fatalf("冻结 data 向量缺少必含样本 %q", name)
		}
	}

	digestNames := vectorsByName(t, file.DigestVectors, func(v vectorDigestVector) string { return v.Name })
	for _, name := range []string{
		"baseline", "field_change_domain_v2", "field_change_work", "field_change_call_id",
		"field_change_source_kind", "field_change_source_service", "field_change_report_id",
		"field_change_report_seq", "field_change_remote_item_id", "field_change_raw_phase",
		"field_change_final", "field_change_body_sha256", "field_change_data",
		"field_change_data_wire_sha256", "field_change_signer_key_fp",
		"data_missing_or_empty", "data_msgpack_nil", "text_tail_beyond_8000_A",
		"text_tail_beyond_8000_B", "report_seq_max_safe_integer", "string_escaping_fields",
	} {
		if _, ok := digestNames[name]; !ok {
			t.Fatalf("冻结摘要向量缺少必含样本 %q", name)
		}
	}

	signNames := vectorsByName(t, file.SignVectors, func(v vectorSignVector) string { return v.Name })
	for _, name := range []string{
		"baseline_owner_tool", "baseline_work_agent", "baseline_other_key",
		"text_tail_beyond_8000_A", "text_tail_beyond_8000_B",
	} {
		if _, ok := signNames[name]; !ok {
			t.Fatalf("冻结签名向量缺少必含样本 %q", name)
		}
	}
}

func TestFrozenDataVectors(t *testing.T) {
	file := loadFrozenVectors(t)
	for _, vec := range file.DataVectors {
		t.Run(vec.Name, func(t *testing.T) {
			wire, err := hex.DecodeString(vec.WireHex)
			if err != nil {
				t.Fatalf("wire_hex 非法: %v", err)
			}
			if got := DataWireSHA256(wire); got != vec.WireSHA256 {
				t.Fatalf("wire_sha256 = %s，期望 %s", got, vec.WireSHA256)
			}
			tag, err := DecodeDataTag(wire)
			if err != nil {
				t.Fatalf("DecodeDataTag 失败: %v", err)
			}
			var actual json.RawMessage
			if tag == nil {
				actual = json.RawMessage("null")
			} else {
				encoded, err := json.Marshal(tag)
				if err != nil {
					t.Fatalf("标签 JSON 编码失败: %v", err)
				}
				actual = encoded
			}
			if got, want := canonicalJSON(t, actual), vectorTagCanonical(t, vec.Tag); got != want {
				t.Fatalf("tag = %s，期望 %s", got, want)
			}
		})
	}
}

func TestFrozenDigestVectors(t *testing.T) {
	file := loadFrozenVectors(t)
	vectors := vectorsByName(t, file.DigestVectors, func(v vectorDigestVector) string { return v.Name })
	baseline := vectors["baseline"]
	if baseline.Domain != Domain || baseline.Role != RoleOwnerTool || baseline.SignerKeyFP != file.Keys[0].Fingerprint {
		t.Fatalf("baseline 向量头部不符: %+v", baseline)
	}
	baseObj := decodeJCSObject(t, []byte(baseline.Expected.JCS))
	if len(baseObj) != 14 {
		t.Fatalf("baseline JCS 对象应恰有 14 键，实际 %d", len(baseObj))
	}
	for _, vec := range file.DigestVectors {
		t.Run(vec.Name, func(t *testing.T) {
			raw := vec.Raw.raw(t)
			if !utf8.ValidString(raw.Text) {
				t.Fatalf("向量正文不是合法 UTF-8")
			}
			parts, err := digestWithDomain(raw, vec.Role, vec.SignerKeyFP, vec.Domain)
			if err != nil {
				t.Fatalf("重建摘要失败: %v", err)
			}
			if got := parts.bodySHA256; got != vec.Expected.BodySHA256 {
				t.Fatalf("body_sha256 = %s，期望 %s", got, vec.Expected.BodySHA256)
			}
			if got := parts.dataWireSHA256; got != vec.Expected.DataWireSHA256 {
				t.Fatalf("data_wire_sha256 = %s，期望 %s", got, vec.Expected.DataWireSHA256)
			}
			var actualTag json.RawMessage
			if parts.dataTag == nil {
				actualTag = json.RawMessage("null")
			} else {
				encoded, err := json.Marshal(parts.dataTag)
				if err != nil {
					t.Fatalf("标签 JSON 编码失败: %v", err)
				}
				actualTag = encoded
			}
			if got, want := canonicalJSON(t, actualTag), vectorTagCanonical(t, vec.Expected.DataTag); got != want {
				t.Fatalf("data_tag = %s，期望 %s", got, want)
			}
			if got := string(parts.jcs); got != vec.Expected.JCS {
				t.Fatalf("JCS 字节不符:\n得到 %s\n期望 %s", got, vec.Expected.JCS)
			}
			if got := hex.EncodeToString(parts.digest[:]); got != vec.Expected.Digest {
				t.Fatalf("digest = %s，期望 %s", got, vec.Expected.Digest)
			}
			if parts.bodySHA256 != TextSHA256(raw.Text) || parts.dataWireSHA256 != DataWireSHA256(raw.Data) {
				t.Fatalf("摘要中的哈希字段与原始全文/线上字节不对应")
			}
			publicDigest, err := Digest(raw, vec.Role, vec.SignerKeyFP)
			if err != nil {
				t.Fatalf("公共 Digest 失败: %v", err)
			}
			if vec.Domain == Domain {
				if hex.EncodeToString(publicDigest[:]) != vec.Expected.Digest {
					t.Fatalf("公共 Digest 与冻结向量不一致")
				}
			} else if hex.EncodeToString(publicDigest[:]) == vec.Expected.Digest {
				t.Fatalf("非 v1 域向量不得等于公共 v1 摘要")
			}
			if vec.Name != "baseline" {
				if vec.Expected.Digest == baseline.Expected.Digest {
					t.Fatalf("变体 %s 的摘要不得等于基线", vec.Name)
				}
				if vec.Expected.JCS == baseline.Expected.JCS {
					t.Fatalf("变体 %s 的 JCS 不得等于基线", vec.Name)
				}
			}
		})
	}

	fieldDeltas := map[string][]string{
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
	for name, wantDelta := range fieldDeltas {
		vec, ok := vectors[name]
		if !ok {
			continue
		}
		obj := decodeJCSObject(t, []byte(vec.Expected.JCS))
		if got := changedKeys(baseObj, obj); !reflect.DeepEqual(got, wantDelta) {
			t.Fatalf("向量 %s 相对基线的 JCS 变化键 = %v，期望 %v", name, got, wantDelta)
		}
	}

	baseA := vectors["text_tail_beyond_8000_A"]
	baseB := vectors["text_tail_beyond_8000_B"]
	prefix := strings.Repeat("可信", 4000)
	if baseA.Raw.Text != prefix+"尾甲" || baseB.Raw.Text != prefix+"尾乙" {
		t.Fatalf("超 8000 rune 尾字符样本不符")
	}
	if utf8.RuneCountInString(baseA.Raw.Text) <= 8000 || string([]rune(baseA.Raw.Text)[:8000]) != string([]rune(baseB.Raw.Text)[:8000]) {
		t.Fatalf("尾字符样本应共享前 8000 rune 且总长超 8000")
	}
	if baseA.Expected.BodySHA256 == baseB.Expected.BodySHA256 || baseA.Expected.Digest == baseB.Expected.Digest {
		t.Fatalf("只改超 8000 rune 尾部字符时正文哈希与摘要都必须改变")
	}
	objA := decodeJCSObject(t, []byte(baseA.Expected.JCS))
	objB := decodeJCSObject(t, []byte(baseB.Expected.JCS))
	if got := changedKeys(objA, objB); !reflect.DeepEqual(got, []string{"body_sha256"}) {
		t.Fatalf("A/B 尾字符样本的 JCS 应只差 body_sha256，实际 %v", got)
	}

	missingObj := decodeJCSObject(t, []byte(vectors["data_missing_or_empty"].Expected.JCS))
	if string(missingObj["data"]) != "null" || vectors["data_missing_or_empty"].Expected.DataWireSHA256 != DataWireSHA256(nil) {
		t.Fatalf("data_missing_or_empty 应为 null 标签与空字节串哈希")
	}
	nilObj := decodeJCSObject(t, []byte(vectors["data_msgpack_nil"].Expected.JCS))
	if string(nilObj["data"]) != `{"t":"nil"}` {
		t.Fatalf("data_msgpack_nil 应为 nil 标签，实际 %s", nilObj["data"])
	}
	maxSeqObj := decodeJCSObject(t, []byte(vectors["report_seq_max_safe_integer"].Expected.JCS))
	if string(maxSeqObj["report_seq"]) != strconv.FormatInt(MaxReportSeq, 10) {
		t.Fatalf("最大安全整数 report_seq 规范形式 = %s", maxSeqObj["report_seq"])
	}
}

func TestFrozenSignVectors(t *testing.T) {
	file := loadFrozenVectors(t)
	vectors := vectorsByName(t, file.SignVectors, func(v vectorSignVector) string { return v.Name })
	for _, vec := range file.SignVectors {
		t.Run(vec.Name, func(t *testing.T) {
			seed, err := hex.DecodeString(vec.SeedHex)
			if err != nil || len(seed) != ed25519.SeedSize {
				t.Fatalf("seed_hex 非法: %v", err)
			}
			_, pub, fp := testKey(t, seed)
			raw := vec.Raw.raw(t)
			env, err := Sign(raw, vec.Role, seed)
			if err != nil {
				t.Fatalf("Sign 失败: %v", err)
			}
			if env.SigAlg != vec.Expected.SigAlg || env.SigAlg != AlgEd25519 {
				t.Fatalf("sig_alg = %q，期望 %q", env.SigAlg, vec.Expected.SigAlg)
			}
			if env.SignerKeyFP != vec.Expected.SignerKeyFP || env.SignerKeyFP != fp {
				t.Fatalf("signer_key_fp = %q，期望 %q (derived=%q)", env.SignerKeyFP, vec.Expected.SignerKeyFP, fp)
			}
			if got := hex.EncodeToString(env.Sig); got != vec.Expected.SigHex {
				t.Fatalf("sig_hex = %s，期望 %s", got, vec.Expected.SigHex)
			}
			if len(env.Sig) != ed25519.SignatureSize {
				t.Fatalf("签名长度 = %d", len(env.Sig))
			}
			if err := Verify(pub, raw, vec.Role, env); err != nil {
				t.Fatalf("冻结签名向量验签失败: %v", err)
			}
			digest, err := Digest(raw, vec.Role, fp)
			if err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(digest[:]); got != vec.Expected.Digest {
				t.Fatalf("digest = %s，期望 %s", got, vec.Expected.Digest)
			}
			if !ed25519.Verify(pub, digest[:], env.Sig) {
				t.Fatalf("签名必须对 32 字节摘要有效")
			}
		})
	}
	if vectors["baseline_work_agent"].Expected.SigHex == vectors["baseline_owner_tool"].Expected.SigHex {
		t.Fatalf("角色变化必须改变签名")
	}
	if vectors["baseline_work_agent"].Expected.SignerKeyFP != vectors["baseline_owner_tool"].Expected.SignerKeyFP {
		t.Fatalf("仅换角色不应改变签名者指纹")
	}
	if vectors["baseline_other_key"].Expected.SignerKeyFP == vectors["baseline_owner_tool"].Expected.SignerKeyFP ||
		vectors["baseline_other_key"].Expected.SigHex == vectors["baseline_owner_tool"].Expected.SigHex {
		t.Fatalf("换钥必须改变指纹与签名")
	}
	if vectors["text_tail_beyond_8000_A"].Expected.SigHex == vectors["text_tail_beyond_8000_B"].Expected.SigHex {
		t.Fatalf("仅改 8000 rune 后尾字符必须改变签名")
	}
	if bytes.Equal(mustVectorHex(t, vectors["text_tail_beyond_8000_A"].Expected.SigHex), mustVectorHex(t, vectors["text_tail_beyond_8000_B"].Expected.SigHex)) {
		t.Fatalf("尾字符样本签名字节不应相同")
	}
}

func mustVectorHex(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("向量 hex 非法: %v", err)
	}
	return raw
}
