package reportverify

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

type testSigner struct {
	private ed25519.PrivateKey
	public  ed25519.PublicKey
	fp      string
	label   string
}

func newTestSigner(t *testing.T, start byte, label string) testSigner {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = start + byte(i)
	}
	private := ed25519.NewKeyFromSeed(seed)
	public := private.Public().(ed25519.PublicKey)
	fp, err := KeyFingerprint(public)
	if err != nil {
		t.Fatalf("KeyFingerprint 失败: %v", err)
	}
	return testSigner{private: private, public: public, fp: fp, label: label}
}

func baselineDigestInput(signer testSigner) DigestInput {
	return DigestInput{
		Work:          " work-原样 ",
		CallID:        "call-0001",
		SourceKind:    RoleOwnerTool,
		SourceService: "shell",
		ReportID:      "report-0001",
		ReportSeq:     1,
		RemoteItemID:  " item-1 ",
		RawPhase:      " Rejected ",
		Final:         true,
		BodySHA256:    TextSHA256("原始正文：第一行\n第二行 🚀 \"quoted\" \\ / <>&\u0001"),
		Data:          mustHexString("82a17a9201c3a161c40200ff"),
		SignerKeyFP:   signer.fp,
	}
}

func mustHexString(s string) []byte {
	out, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return out
}

func TestKeyFingerprintRejectsWrongLengthsAndDoesNotMutate(t *testing.T) {
	signer := newTestSigner(t, 0x00, "primary")
	original := append([]byte(nil), signer.public...)
	fp, err := KeyFingerprint(signer.public)
	if err != nil || fp != signer.fp {
		t.Fatalf("KeyFingerprint = %q, %v", fp, err)
	}
	if len(fp) != 64 || strings.ToLower(fp) != fp {
		t.Fatalf("指纹应为 64 位小写十六进制: %q", fp)
	}
	for _, bad := range [][]byte{nil, {}, signer.public[:31], append(append([]byte(nil), signer.public...), 0), make([]byte, 64)} {
		got, err := KeyFingerprint(bad)
		if err == nil || got != "" {
			t.Fatalf("非法公钥长度 %d 应被拒绝，实际 fp=%q err=%v", len(bad), got, err)
		}
	}
	if string(signer.public) != string(original) {
		t.Fatal("KeyFingerprint 不得改写公钥")
	}
	// 指纹对原始 32 字节公钥哈希，而不是对其十六进制或 base64url 文本再哈希。
	sum := sha256.Sum256(signer.public)
	if fp != hex.EncodeToString(sum[:]) {
		t.Fatalf("指纹定义不符")
	}
	hexTextSum := sha256.Sum256([]byte(hex.EncodeToString(signer.public)))
	if hex.EncodeToString(hexTextSum[:]) == fp {
		t.Fatal("指纹不得对十六进制文本再哈希")
	}
}

func TestComputeDigestAcceptsEmptyStringsAndMaxSeq(t *testing.T) {
	signer := newTestSigner(t, 0x00, "primary")
	input := DigestInput{
		ReportSeq:   1,
		SourceKind:  RoleOwnerTool,
		BodySHA256:  TextSHA256(""),
		SignerKeyFP: signer.fp,
	}
	parts, err := ComputeDigest(input)
	if err != nil {
		t.Fatalf("空字符串字段应可计算摘要: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(parts.Canonical, &obj); err != nil {
		t.Fatal(err)
	}
	if len(obj) != 14 {
		t.Fatalf("固定键对象应恰有 14 键，实际 %d", len(obj))
	}
	for _, key := range []string{"work", "call_id", "source_service", "report_id", "remote_item_id", "raw_phase"} {
		if string(obj[key]) != `""` {
			t.Fatalf("键 %s 应为空字符串，实际 %s", key, obj[key])
		}
	}
	if string(obj["body_sha256"]) != `"`+TextSHA256("")+`"` || string(obj["data_wire_sha256"]) != `"`+DataWireSHA256(nil)+`"` {
		t.Fatalf("空正文/空 Data 哈希不符: %s / %s", obj["body_sha256"], obj["data_wire_sha256"])
	}
	if string(obj["data"]) != "null" || string(obj["final"]) != "false" || string(obj["report_seq"]) != "1" {
		t.Fatalf("data/final/report_seq 规范形式不符: %s %s %s", obj["data"], obj["final"], obj["report_seq"])
	}
	if string(obj["domain"]) != `"`+Domain+`"` || string(obj["source_kind"]) != `"owner_tool"` || string(obj["signer_key_fp"]) != `"`+signer.fp+`"` {
		t.Fatalf("domain/source_kind/signer_key_fp 不符")
	}

	input.ReportSeq = MaxReportSeq
	parts, err = ComputeDigest(input)
	if err != nil {
		t.Fatalf("最大安全整数应可计算摘要: %v", err)
	}
	if !strings.Contains(string(parts.Canonical), `"report_seq":9007199254740991`) {
		t.Fatalf("最大安全整数的规范形式不符: %s", parts.Canonical)
	}
}

func TestComputeDigestRejectsMalformedInputs(t *testing.T) {
	signer := newTestSigner(t, 0x00, "primary")
	base := baselineDigestInput(signer)
	valid, err := ComputeDigest(base)
	if err != nil || valid.Digest == ([32]byte{}) {
		t.Fatalf("基线摘要应成功: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*DigestInput)
	}{
		{"role_empty", func(in *DigestInput) { in.SourceKind = "" }},
		{"role_camel", func(in *DigestInput) { in.SourceKind = "Owner_Tool" }},
		{"role_from_kind", func(in *DigestInput) { in.SourceKind = "from.kind" }},
		{"seq_zero", func(in *DigestInput) { in.ReportSeq = 0 }},
		{"seq_negative", func(in *DigestInput) { in.ReportSeq = -1 }},
		{"seq_over_max_safe", func(in *DigestInput) { in.ReportSeq = MaxReportSeq + 1 }},
		{"seq_int64_max", func(in *DigestInput) { in.ReportSeq = 1<<63 - 1 }},
		{"fp_empty", func(in *DigestInput) { in.SignerKeyFP = "" }},
		{"fp_uppercase", func(in *DigestInput) { in.SignerKeyFP = strings.ToUpper(in.SignerKeyFP) }},
		{"fp_short", func(in *DigestInput) { in.SignerKeyFP = in.SignerKeyFP[:63] }},
		{"fp_long", func(in *DigestInput) { in.SignerKeyFP += "0" }},
		{"fp_non_hex", func(in *DigestInput) { in.SignerKeyFP = strings.Repeat("g", 64) }},
		{"body_empty", func(in *DigestInput) { in.BodySHA256 = "" }},
		{"body_uppercase", func(in *DigestInput) { in.BodySHA256 = strings.ToUpper(in.BodySHA256) }},
		{"body_short", func(in *DigestInput) { in.BodySHA256 = in.BodySHA256[:63] }},
		{"body_long", func(in *DigestInput) { in.BodySHA256 += "0" }},
		{"body_non_hex", func(in *DigestInput) { in.BodySHA256 = strings.Repeat("z", 64) }},
		{"utf8_work", func(in *DigestInput) { in.Work = "\xff" }},
		{"utf8_call_id", func(in *DigestInput) { in.CallID = "\xff" }},
		{"utf8_source_service", func(in *DigestInput) { in.SourceService = "\xff" }},
		{"utf8_report_id", func(in *DigestInput) { in.ReportID = "\xff" }},
		{"utf8_remote_item_id", func(in *DigestInput) { in.RemoteItemID = "\xff" }},
		{"utf8_raw_phase", func(in *DigestInput) { in.RawPhase = "\xff" }},
		{"utf8_surrogate", func(in *DigestInput) { in.Work = "\xed\xa0\x80" }},
		{"data_reserved", func(in *DigestInput) { in.Data = []byte{0xc1} }},
		{"data_trailing", func(in *DigestInput) { in.Data = []byte{0x01, 0x02} }},
		{"data_invalid_utf8", func(in *DigestInput) { in.Data = []byte{0xa1, 0xff} }},
		{"data_truncated_ext", func(in *DigestInput) { in.Data = []byte{0xd4, 0x01} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := base
			input.Data = append([]byte(nil), base.Data...)
			tc.mutate(&input)
			parts, err := ComputeDigest(input)
			if err == nil {
				t.Fatalf("畸形输入应返回错误，实际 digest=%x", parts.Digest)
			}
			if parts.Digest != ([32]byte{}) || len(parts.Canonical) != 0 || parts.DataTag != nil {
				t.Fatalf("失败时应返回零结果，实际 %+v", parts)
			}
		})
	}
}

func TestComputeDigestDataMissingVsNilAndWireReexpression(t *testing.T) {
	signer := newTestSigner(t, 0x00, "primary")
	missing := baselineDigestInput(signer)
	missing.Data = nil
	empty := baselineDigestInput(signer)
	empty.Data = []byte{}
	nilValue := baselineDigestInput(signer)
	nilValue.Data = []byte{0xc0}
	missingParts, err := ComputeDigest(missing)
	if err != nil {
		t.Fatal(err)
	}
	emptyParts, err := ComputeDigest(empty)
	if err != nil {
		t.Fatal(err)
	}
	nilParts, err := ComputeDigest(nilValue)
	if err != nil {
		t.Fatal(err)
	}
	if missingParts.DataTag != nil || missingParts.Digest != emptyParts.Digest {
		t.Fatalf("缺失与零长度 BLOB 应同为 null 标签与同一摘要")
	}
	if missingParts.DataWireSHA256 != DataWireSHA256(nil) {
		t.Fatalf("空 Data 线上哈希不符")
	}
	if nilParts.Digest == missingParts.Digest || nilParts.DataWireSHA256 == missingParts.DataWireSHA256 {
		t.Fatalf("msgpack nil 非空字节必须与缺失 Data 摘要不同")
	}
	if got := string(tagCanonical(t, nilParts.DataTag)); got != `{"t":"nil"}` {
		t.Fatalf("msgpack nil 标签 = %s", got)
	}

	base := baselineDigestInput(signer)
	baseParts, err := ComputeDigest(base)
	if err != nil {
		t.Fatal(err)
	}
	semantic := baselineDigestInput(signer)
	semantic.Data = mustHexString("82a17a9202c3a161c40200ff")
	semanticParts, err := ComputeDigest(semantic)
	if err != nil {
		t.Fatal(err)
	}
	wireOnly := baselineDigestInput(signer)
	wireOnly.Data = mustHexString("82a17a92cc01c3a161c40200ff")
	wireOnlyParts, err := ComputeDigest(wireOnly)
	if err != nil {
		t.Fatal(err)
	}
	if semanticParts.Digest == baseParts.Digest || semanticParts.DataWireSHA256 == baseParts.DataWireSHA256 {
		t.Fatalf("语义改动必须改变摘要")
	}
	if string(tagCanonical(t, semanticParts.DataTag)) == string(tagCanonical(t, baseParts.DataTag)) {
		t.Fatalf("语义改动必须改变标签树")
	}
	if wireOnlyParts.Digest == baseParts.Digest {
		t.Fatalf("仅重编码原始字节也必须改变摘要")
	}
	if string(tagCanonical(t, wireOnlyParts.DataTag)) != string(tagCanonical(t, baseParts.DataTag)) {
		t.Fatalf("重编码样本应保持标签树相同，仅 wire 哈希不同")
	}
	if wireOnlyParts.DataWireSHA256 != "dc82b5ff3285e59b082082bfcad2f9fc810ce58811e583303a41b504312af79c" {
		t.Fatalf("重编码样本 data_wire_sha256 = %s", wireOnlyParts.DataWireSHA256)
	}
}

func TestComputeDigestFieldMatrixChangesOnlyIntendedKeys(t *testing.T) {
	signer := newTestSigner(t, 0x00, "primary")
	other := newTestSigner(t, 0x40, "other")
	base := baselineDigestInput(signer)
	baseParts, err := ComputeDigest(base)
	if err != nil {
		t.Fatal(err)
	}
	var baseObj map[string]json.RawMessage
	if err := json.Unmarshal(baseParts.Canonical, &baseObj); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(*DigestInput)
		want   []string
	}{
		{"work", func(in *DigestInput) { in.Work = "work-other" }, []string{"work"}},
		{"call_id", func(in *DigestInput) { in.CallID = "call-0002" }, []string{"call_id"}},
		{"source_kind", func(in *DigestInput) { in.SourceKind = RoleWorkAgent }, []string{"source_kind"}},
		{"source_service", func(in *DigestInput) { in.SourceService = "timer" }, []string{"source_service"}},
		{"report_id", func(in *DigestInput) { in.ReportID = "report-0002" }, []string{"report_id"}},
		{"report_seq", func(in *DigestInput) { in.ReportSeq = 2 }, []string{"report_seq"}},
		{"remote_item_id", func(in *DigestInput) { in.RemoteItemID = "item-2" }, []string{"remote_item_id"}},
		{"raw_phase", func(in *DigestInput) { in.RawPhase = "rejected" }, []string{"raw_phase"}},
		{"final", func(in *DigestInput) { in.Final = false }, []string{"final"}},
		{"body_sha256", func(in *DigestInput) { in.BodySHA256 = TextSHA256("changed") }, []string{"body_sha256"}},
		{"data_semantic", func(in *DigestInput) { in.Data = mustHexString("82a17a9202c3a161c40200ff") }, []string{"data", "data_wire_sha256"}},
		{"data_wire_only", func(in *DigestInput) { in.Data = mustHexString("82a17a92cc01c3a161c40200ff") }, []string{"data_wire_sha256"}},
		{"signer_key_fp", func(in *DigestInput) { in.SignerKeyFP = other.fp }, []string{"signer_key_fp"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := base
			input.Data = append([]byte(nil), base.Data...)
			tc.mutate(&input)
			parts, err := ComputeDigest(input)
			if err != nil {
				t.Fatal(err)
			}
			if parts.Digest == baseParts.Digest {
				t.Fatalf("单改 %s 摘要不应相同", tc.name)
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(parts.Canonical, &obj); err != nil {
				t.Fatal(err)
			}
			var changed []string
			for key, before := range baseObj {
				if string(before) != string(obj[key]) {
					changed = append(changed, key)
				}
			}
			sort.Strings(changed)
			if !reflect.DeepEqual(changed, tc.want) {
				t.Fatalf("单改 %s 变化键 = %v，期望 %v", tc.name, changed, tc.want)
			}
		})
	}
}

func TestTextSHA256KnownValuesAndTail(t *testing.T) {
	if got := TextSHA256(""); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("空正文 = %s", got)
	}
	if got := TextSHA256("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("abc = %s", got)
	}
	prefix := strings.Repeat("可信", 4000)
	if utf8.RuneCountInString(prefix) != 8000 {
		t.Fatal("前缀应恰为 8000 rune")
	}
	a := prefix + "尾甲"
	b := prefix + "尾乙"
	if TextSHA256(a) == TextSHA256(b) || TextSHA256(a) == TextSHA256(prefix) {
		t.Fatal("第 8000 rune 之后的尾字符必须计入原始全文哈希")
	}
	sum := sha256.Sum256([]byte("中文 🚀"))
	if TextSHA256("中文 🚀") != hex.EncodeToString(sum[:]) {
		t.Fatal("正文哈希必须对 UTF-8 字节计算")
	}
}
