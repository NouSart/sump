package reportsig

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func testSeed(start byte) []byte {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = start + byte(i)
	}
	return seed
}

func testKey(t *testing.T, seed []byte) (ed25519.PrivateKey, ed25519.PublicKey, string) {
	t.Helper()
	privateKey := ed25519.NewKeyFromSeed(seed)
	publicKey := privateKey.Public().(ed25519.PublicKey)
	fp, err := KeyFingerprint(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	return privateKey, publicKey, fp
}

func baselineRaw(t *testing.T) RawFields {
	t.Helper()
	return RawFields{
		Work:          " work-原样 ",
		CallID:        "call-0001",
		SourceService: "shell",
		ReportID:      "report-0001",
		ReportSeq:     1,
		RemoteItemID:  " item-1 ",
		RawPhase:      " Rejected ",
		Final:         true,
		Text:          "原始正文：第一行\n第二行 🚀 \"quoted\" \\ / <>&\u0001",
		Data:          mustHex(t, "82 a1 7a 92 01 c3 a1 61 c4 02 00 ff"),
	}
}

func TestConstants(t *testing.T) {
	if Domain != "sump.report.sig.v1" {
		t.Fatalf("Domain = %q", Domain)
	}
	if AlgEd25519 != "ed25519" {
		t.Fatalf("AlgEd25519 = %q", AlgEd25519)
	}
	if RoleOwnerTool != "owner_tool" || RoleWorkAgent != "work_agent" {
		t.Fatalf("角色常量不符: %q %q", RoleOwnerTool, RoleWorkAgent)
	}
	if MaxReportSeq != 9007199254740991 {
		t.Fatalf("MaxReportSeq = %d", MaxReportSeq)
	}
}

func TestKeyFingerprint(t *testing.T) {
	_, pub, fp := testKey(t, testSeed(0x00))
	sum := sha256.Sum256(pub)
	want := hex.EncodeToString(sum[:])
	if fp != want || len(fp) != 64 {
		t.Fatalf("指纹 = %q，期望 %q", fp, want)
	}
	if fp != strings.ToLower(fp) {
		t.Fatalf("指纹必须小写: %q", fp)
	}
	hexSum := sha256.Sum256([]byte(hex.EncodeToString(pub)))
	b64Sum := sha256.Sum256([]byte(base64.RawURLEncoding.EncodeToString(pub)))
	if fp == hex.EncodeToString(hexSum[:]) || fp == hex.EncodeToString(b64Sum[:]) {
		t.Fatalf("指纹必须对原始 32 字节公钥哈希，不得对文本再哈希")
	}
	for _, bad := range [][]byte{nil, pub[:31], pub[:31], append(append([]byte(nil), pub...), 0), make([]byte, 64)} {
		if got, err := KeyFingerprint(bad); err == nil || got != "" {
			t.Fatalf("公钥长度 %d 应被拒绝，实际 fp=%q err=%v", len(bad), got, err)
		}
	}
	copyPub := append([]byte(nil), pub...)
	if _, err := KeyFingerprint(copyPub); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(copyPub, pub) {
		t.Fatalf("KeyFingerprint 不得改写公钥")
	}
}

func TestTextSHA256(t *testing.T) {
	cases := []string{
		"",
		"abc",
		"中文 🚀",
		"a\x00b\xff",
	}
	for _, text := range cases {
		sum := sha256.Sum256([]byte(text))
		if got, want := TextSHA256(text), hex.EncodeToString(sum[:]); got != want {
			t.Fatalf("TextSHA256(%q) = %s，期望 %s", text, got, want)
		}
	}
	if got := TextSHA256(""); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("空正文哈希 = %s", got)
	}
	if got := TextSHA256("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("abc 哈希 = %s", got)
	}
}

func TestTextSHA256CoversTailBeyond8000Runes(t *testing.T) {
	prefix := strings.Repeat("可信", 4000)
	if utf8.RuneCountInString(prefix) != 8000 {
		t.Fatalf("前缀应恰好 8000 rune")
	}
	a := prefix + "尾甲"
	b := prefix + "尾乙"
	if utf8.RuneCountInString(a) <= 8000 || utf8.RuneCountInString(a) != utf8.RuneCountInString(b) {
		t.Fatalf("样本应超 8000 rune")
	}
	if []rune(a)[:8000] == nil || string([]rune(a)[:8000]) != string([]rune(b)[:8000]) {
		t.Fatalf("两个样本前 8000 rune 应相同")
	}
	ra, rb := []rune(a), []rune(b)
	if ra[len(ra)-1] == rb[len(rb)-1] {
		t.Fatalf("两个样本的最后 rune 应不同")
	}
	if TextSHA256(a) == TextSHA256(b) {
		t.Fatalf("仅改 8000 rune 之后尾字符，原始全文哈希必须变化")
	}
	if TextSHA256(a) == TextSHA256(prefix) {
		t.Fatalf("尾部字符必须计入原始全文哈希")
	}
}

func decodeJCSObject(t *testing.T, canonical []byte) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(canonical, &obj); err != nil {
		t.Fatalf("规范化摘要对象不是合法 JSON: %v", err)
	}
	return obj
}

func TestDigestFixedKeyObject(t *testing.T) {
	_, _, fp := testKey(t, testSeed(0x00))
	raw := baselineRaw(t)
	parts, err := digestWithDomain(raw, RoleOwnerTool, fp, Domain)
	if err != nil {
		t.Fatalf("摘要计算失败: %v", err)
	}
	if got := mustCanonical(t, []byte(`{}`)); got != `{}` {
		t.Fatalf("jcs 自检失败: %s", got)
	}
	obj := decodeJCSObject(t, parts.jcs)
	wantKeys := []string{
		"domain", "work", "call_id", "source_kind", "source_service", "report_id",
		"report_seq", "remote_item_id", "raw_phase", "final", "body_sha256", "data",
		"data_wire_sha256", "signer_key_fp",
	}
	if len(obj) != len(wantKeys) {
		t.Fatalf("固定键对象应恰有 %d 个键，实际 %d: %v", len(wantKeys), len(obj), reflect.ValueOf(obj).MapKeys())
	}
	for _, key := range wantKeys {
		if _, ok := obj[key]; !ok {
			t.Fatalf("固定键对象缺少键 %q", key)
		}
	}
	expectString := func(key, want string) {
		t.Helper()
		var got string
		if err := json.Unmarshal(obj[key], &got); err != nil {
			t.Fatalf("键 %s 不是字符串: %s", key, obj[key])
		}
		if got != want {
			t.Fatalf("键 %s = %q，期望 %q", key, got, want)
		}
	}
	expectString("domain", Domain)
	expectString("work", raw.Work)
	expectString("call_id", raw.CallID)
	expectString("source_kind", RoleOwnerTool)
	expectString("source_service", raw.SourceService)
	expectString("report_id", raw.ReportID)
	expectString("remote_item_id", raw.RemoteItemID)
	expectString("raw_phase", raw.RawPhase)
	expectString("body_sha256", TextSHA256(raw.Text))
	expectString("data_wire_sha256", DataWireSHA256(raw.Data))
	expectString("signer_key_fp", fp)
	if string(obj["report_seq"]) != "1" {
		t.Fatalf("report_seq 应为 JSON 整数 1，实际 %s", obj["report_seq"])
	}
	if string(obj["final"]) != "true" {
		t.Fatalf("final 应为 JSON 布尔 true，实际 %s", obj["final"])
	}
	tag, err := DecodeDataTag(raw.Data)
	if err != nil {
		t.Fatal(err)
	}
	wantData := mustCanonical(t, func() []byte {
		b, err := json.Marshal(tag)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}())
	if string(obj["data"]) != wantData {
		t.Fatalf("data 标签 = %s，期望 %s", obj["data"], wantData)
	}
	if parts.bodySHA256 != TextSHA256(raw.Text) || parts.dataWireSHA256 != DataWireSHA256(raw.Data) {
		t.Fatalf("摘要部件与哈希函数不一致")
	}
	sum := sha256.Sum256(parts.jcs)
	if parts.digest != sum {
		t.Fatalf("digest 不是 canonical 的 SHA-256")
	}
	digest, err := Digest(raw, RoleOwnerTool, fp)
	if err != nil || digest != parts.digest {
		t.Fatalf("Digest 与内部规范化结果不一致: err=%v", err)
	}
}

func TestDigestIgnoresKeyOrderAndWhitespace(t *testing.T) {
	_, _, fp := testKey(t, testSeed(0x00))
	raw := baselineRaw(t)
	parts, err := digestWithDomain(raw, RoleOwnerTool, fp, Domain)
	if err != nil {
		t.Fatal(err)
	}
	obj := decodeJCSObject(t, parts.jcs)
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	var shuffled bytes.Buffer
	shuffled.WriteString("{\n")
	for i, key := range keys {
		if i > 0 {
			shuffled.WriteString(" ,\r\n\t")
		}
		keyJSON, err := json.Marshal(key)
		if err != nil {
			t.Fatal(err)
		}
		shuffled.Write(keyJSON)
		shuffled.WriteString(" :\t ")
		shuffled.Write(obj[key])
	}
	shuffled.WriteString("\n}")
	canonical := mustCanonical(t, shuffled.Bytes())
	if canonical != string(parts.jcs) {
		t.Fatalf("键序或空白改变了 JCS 字节:\n%s\n%s", canonical, parts.jcs)
	}
	if sha256.Sum256([]byte(canonical)) != parts.digest {
		t.Fatalf("同值的不同键序/空白应得到同一摘要")
	}
}

func changedKeys(before, after map[string]json.RawMessage) []string {
	var changed []string
	for key, beforeVal := range before {
		if !bytes.Equal(beforeVal, after[key]) {
			changed = append(changed, key)
		}
	}
	sort.Strings(changed)
	return changed
}

func TestDigestFieldMatrix(t *testing.T) {
	_, _, fp := testKey(t, testSeed(0x00))
	_, _, otherFP := testKey(t, testSeed(0x40))
	base := baselineRaw(t)
	baseParts, err := digestWithDomain(base, RoleOwnerTool, fp, Domain)
	if err != nil {
		t.Fatal(err)
	}
	baseObj := decodeJCSObject(t, baseParts.jcs)
	cases := []struct {
		name      string
		role      string
		fp        string
		domain    string
		mutate    func(*RawFields)
		wantDelta []string
	}{
		{name: "domain", role: RoleOwnerTool, fp: fp, domain: "sump.report.sig.v2", mutate: func(r *RawFields) {}, wantDelta: []string{"domain"}},
		{name: "work", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.Work = "work-other" }, wantDelta: []string{"work"}},
		{name: "call_id", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.CallID = "call-0002" }, wantDelta: []string{"call_id"}},
		{name: "source_kind", role: RoleWorkAgent, fp: fp, domain: Domain, mutate: func(r *RawFields) {}, wantDelta: []string{"source_kind"}},
		{name: "source_service", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.SourceService = "timer" }, wantDelta: []string{"source_service"}},
		{name: "report_id", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.ReportID = "report-0002" }, wantDelta: []string{"report_id"}},
		{name: "report_seq", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.ReportSeq = 2 }, wantDelta: []string{"report_seq"}},
		{name: "remote_item_id", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.RemoteItemID = "item-2" }, wantDelta: []string{"remote_item_id"}},
		{name: "raw_phase", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.RawPhase = "rejected" }, wantDelta: []string{"raw_phase"}},
		{name: "final", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.Final = false }, wantDelta: []string{"final"}},
		{name: "body_sha256", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) { r.Text += "!" }, wantDelta: []string{"body_sha256"}},
		{name: "data", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) {
			r.Data = mustHex(t, "82 a1 7a 92 02 c3 a1 61 c4 02 00 ff")
		}, wantDelta: []string{"data", "data_wire_sha256"}},
		{name: "data_wire_sha256", role: RoleOwnerTool, fp: fp, domain: Domain, mutate: func(r *RawFields) {
			r.Data = mustHex(t, "82 a1 7a 92 cc 01 c3 a1 61 c4 02 00 ff")
		}, wantDelta: []string{"data_wire_sha256"}},
		{name: "signer_key_fp", role: RoleOwnerTool, fp: otherFP, domain: Domain, mutate: func(r *RawFields) {}, wantDelta: []string{"signer_key_fp"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := base
			raw.Data = append([]byte(nil), base.Data...)
			tc.mutate(&raw)
			parts, err := digestWithDomain(raw, tc.role, tc.fp, tc.domain)
			if err != nil {
				t.Fatalf("变体摘要失败: %v", err)
			}
			if parts.digest == baseParts.digest {
				t.Fatalf("单改 %s 后摘要不应与基线相同", tc.name)
			}
			obj := decodeJCSObject(t, parts.jcs)
			if got := changedKeys(baseObj, obj); !reflect.DeepEqual(got, tc.wantDelta) {
				t.Fatalf("单改 %s 的 JCS 变化键 = %v，期望 %v", tc.name, got, tc.wantDelta)
			}
		})
	}
}

func TestDigestDataMissingVsMsgpackNil(t *testing.T) {
	_, _, fp := testKey(t, testSeed(0x00))
	missing := baselineRaw(t)
	missing.Data = nil
	nilValue := missing
	nilValue.Data = []byte{0xc0}
	missingParts, err := digestWithDomain(missing, RoleOwnerTool, fp, Domain)
	if err != nil {
		t.Fatal(err)
	}
	nilParts, err := digestWithDomain(nilValue, RoleOwnerTool, fp, Domain)
	if err != nil {
		t.Fatal(err)
	}
	missingObj := decodeJCSObject(t, missingParts.jcs)
	nilObj := decodeJCSObject(t, nilParts.jcs)
	if string(missingObj["data"]) != "null" {
		t.Fatalf("缺失 Data 的标签应为 null，实际 %s", missingObj["data"])
	}
	if string(nilObj["data"]) != `{"t":"nil"}` {
		t.Fatalf("msgpack nil 的标签应为 nil 标签，实际 %s", nilObj["data"])
	}
	if missingParts.digest == nilParts.digest {
		t.Fatalf("缺失 Data 与 msgpack nil 的摘要必须不同")
	}
	if missingParts.dataWireSHA256 == nilParts.dataWireSHA256 {
		t.Fatalf("缺失 Data 与 msgpack nil 的线上哈希必须不同")
	}
}

func TestDigestRejectsInvalidInputs(t *testing.T) {
	_, _, fp := testKey(t, testSeed(0x00))
	cases := []struct {
		name   string
		role   string
		fp     string
		mutate func(*RawFields)
	}{
		{name: "role_empty", role: "", fp: fp},
		{name: "role_spoofed_camel", role: "Owner_Tool", fp: fp},
		{name: "role_from_kind", role: "from.kind", fp: fp},
		{name: "seq_zero", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.ReportSeq = 0 }},
		{name: "seq_negative", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.ReportSeq = -1 }},
		{name: "seq_over_max_safe", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.ReportSeq = MaxReportSeq + 1 }},
		{name: "seq_int64_max", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.ReportSeq = 1<<63 - 1 }},
		{name: "fp_empty", role: RoleOwnerTool, fp: ""},
		{name: "fp_uppercase", role: RoleOwnerTool, fp: strings.ToUpper(fp)},
		{name: "fp_short", role: RoleOwnerTool, fp: fp[:63]},
		{name: "fp_long", role: RoleOwnerTool, fp: fp + "0"},
		{name: "fp_non_hex", role: RoleOwnerTool, fp: strings.Repeat("g", 64)},
		{name: "utf8_work", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.Work = "\xff" }},
		{name: "utf8_call_id", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.CallID = "\xff" }},
		{name: "utf8_source_service", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.SourceService = "\xff" }},
		{name: "utf8_report_id", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.ReportID = "\xff" }},
		{name: "utf8_remote_item_id", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.RemoteItemID = "\xff" }},
		{name: "utf8_raw_phase", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.RawPhase = "\xff" }},
		{name: "data_reserved", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.Data = []byte{0xc1} }},
		{name: "data_trailing", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.Data = []byte{0x01, 0x02} }},
		{name: "data_invalid_utf8", role: RoleOwnerTool, fp: fp, mutate: func(r *RawFields) { r.Data = []byte{0xa1, 0xff} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := baselineRaw(t)
			if tc.mutate != nil {
				tc.mutate(&raw)
			}
			digest, err := Digest(raw, tc.role, tc.fp)
			if err == nil || digest != ([32]byte{}) {
				t.Fatalf("Digest 应返回错误与零摘要，实际 digest=%x err=%v", digest, err)
			}
			env, signErr := Sign(raw, tc.role, testSeed(0x00))
			if tc.fp != fp {
				if signErr != nil {
					t.Fatalf("Sign 自行计算指纹，不应受测试输入 fp 影响: %v", signErr)
				}
				return
			}
			if signErr == nil || !reflect.DeepEqual(env, Envelope{}) {
				t.Fatalf("Sign 应返回错误与零信封，实际 env=%+v err=%v", env, signErr)
			}
		})
	}
}

func TestDigestMaxSafeReportSeqAccepted(t *testing.T) {
	_, _, fp := testKey(t, testSeed(0x00))
	raw := baselineRaw(t)
	raw.ReportSeq = MaxReportSeq
	parts, err := digestWithDomain(raw, RoleOwnerTool, fp, Domain)
	if err != nil {
		t.Fatalf("最大安全整数应可签: %v", err)
	}
	obj := decodeJCSObject(t, parts.jcs)
	if string(obj["report_seq"]) != strconv.FormatInt(MaxReportSeq, 10) {
		t.Fatalf("report_seq 规范形式 = %s，期望精确整数 %d", obj["report_seq"], MaxReportSeq)
	}
}

func TestDigestEmptyStringsStillFixedKeys(t *testing.T) {
	_, _, fp := testKey(t, testSeed(0x00))
	raw := RawFields{ReportSeq: 1}
	parts, err := digestWithDomain(raw, RoleOwnerTool, fp, Domain)
	if err != nil {
		t.Fatalf("空字符串字段应可计算摘要: %v", err)
	}
	obj := decodeJCSObject(t, parts.jcs)
	if len(obj) != 14 {
		t.Fatalf("空字段时仍应有 14 个固定键，实际 %d", len(obj))
	}
	for _, key := range []string{"work", "call_id", "source_service", "report_id", "remote_item_id", "raw_phase"} {
		if string(obj[key]) != `""` {
			t.Fatalf("键 %s 应为空字符串，实际 %s", key, obj[key])
		}
	}
	if string(obj["source_kind"]) != `"owner_tool"` {
		t.Fatalf("source_kind 应为角色 owner_tool，实际 %s", obj["source_kind"])
	}
	if string(obj["final"]) != "false" || string(obj["data"]) != "null" {
		t.Fatalf("空输入的 final/data 规范形式不符: %s %s", obj["final"], obj["data"])
	}
	if string(obj["body_sha256"]) != `"`+TextSHA256("")+`"` || string(obj["data_wire_sha256"]) != `"`+DataWireSHA256(nil)+`"` {
		t.Fatalf("空正文/空 Data 应取空字节串哈希")
	}
}

func TestEnvelopeShape(t *testing.T) {
	_, _, fp := testKey(t, testSeed(0x00))
	validSig := bytes.Repeat([]byte{0x5a}, ed25519.SignatureSize)
	cases := []struct {
		name    string
		env     Envelope
		missing bool
		ok      bool
	}{
		{"zero", Envelope{}, true, false},
		{"empty_slices", Envelope{Sig: []byte{}}, true, false},
		{"only_alg", Envelope{SigAlg: AlgEd25519}, false, false},
		{"only_fp", Envelope{SignerKeyFP: fp}, false, false},
		{"only_sig", Envelope{Sig: validSig}, false, false},
		{"alg_fp", Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp}, false, false},
		{"alg_sig", Envelope{SigAlg: AlgEd25519, Sig: validSig}, false, false},
		{"fp_sig", Envelope{SignerKeyFP: fp, Sig: validSig}, false, false},
		{"alg_other", Envelope{SigAlg: "EdDSA", SignerKeyFP: fp, Sig: validSig}, false, false},
		{"alg_empty_with_rest", Envelope{SignerKeyFP: fp, Sig: validSig}, false, false},
		{"fp_uppercase", Envelope{SigAlg: AlgEd25519, SignerKeyFP: strings.ToUpper(fp), Sig: validSig}, false, false},
		{"fp_short", Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp[:63], Sig: validSig}, false, false},
		{"fp_long", Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp + "a", Sig: validSig}, false, false},
		{"fp_non_hex", Envelope{SigAlg: AlgEd25519, SignerKeyFP: strings.Repeat("z", 64), Sig: validSig}, false, false},
		{"sig_short", Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp, Sig: validSig[:63]}, false, false},
		{"sig_long", Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp, Sig: append(append([]byte(nil), validSig...), 0)}, false, false},
		{"complete", Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp, Sig: validSig}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.env.IsMissing(); got != tc.missing {
				t.Fatalf("IsMissing = %v，期望 %v", got, tc.missing)
			}
			err := tc.env.ValidateShape()
			if (err == nil) != tc.ok {
				t.Fatalf("ValidateShape err=%v，期望 ok=%v", err, tc.ok)
			}
		})
	}
}

func TestSignVerifyRoundTrip(t *testing.T) {
	seed := testSeed(0x00)
	_, pub, fp := testKey(t, seed)
	seedBefore := append([]byte(nil), seed...)
	raw := baselineRaw(t)
	rawBefore := raw
	rawBefore.Data = append([]byte(nil), raw.Data...)

	env, err := Sign(raw, RoleOwnerTool, seed)
	if err != nil {
		t.Fatalf("Sign 失败: %v", err)
	}
	if env.SigAlg != AlgEd25519 || env.SignerKeyFP != fp || len(env.Sig) != ed25519.SignatureSize {
		t.Fatalf("信封形状不符: alg=%q fp=%q siglen=%d", env.SigAlg, env.SignerKeyFP, len(env.Sig))
	}
	if env.IsMissing() || env.ValidateShape() != nil {
		t.Fatalf("完整信封不应缺失或畸形")
	}
	if !bytes.Equal(seed, seedBefore) || raw.Work != rawBefore.Work || !bytes.Equal(raw.Data, rawBefore.Data) || raw.Text != rawBefore.Text {
		t.Fatalf("Sign 不得改写输入种子或原始字段")
	}
	if err := Verify(pub, raw, RoleOwnerTool, env); err != nil {
		t.Fatalf("有效签名验签失败: %v", err)
	}
	digest, err := Digest(raw, RoleOwnerTool, fp)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(pub, digest[:], env.Sig) {
		t.Fatalf("签名必须针对 32 字节摘要")
	}
	if ed25519.Verify(pub, []byte(hex.EncodeToString(digest[:])), env.Sig) {
		t.Fatalf("签名不得针对摘要十六进制文本")
	}
	again, err := Sign(raw, RoleOwnerTool, seed)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(env, again) {
		t.Fatalf("同一输入与种子应得到确定性同一信封")
	}

	agentEnv, err := Sign(raw, RoleWorkAgent, seed)
	if err != nil {
		t.Fatal(err)
	}
	if agentEnv.SignerKeyFP != fp || bytes.Equal(agentEnv.Sig, env.Sig) {
		t.Fatalf("角色变化必须改变被签摘要与签名")
	}
	if err := Verify(pub, raw, RoleWorkAgent, agentEnv); err != nil {
		t.Fatalf("work_agent 有效签名验签失败: %v", err)
	}
	if err := Verify(pub, raw, RoleOwnerTool, agentEnv); err == nil {
		t.Fatalf("按 owner_tool 重建摘要不得通过 work_agent 签名")
	}
	if err := Verify(pub, raw, RoleWorkAgent, env); err == nil {
		t.Fatalf("按 work_agent 重建摘要不得通过 owner_tool 签名")
	}

	_, otherPub, otherFP := testKey(t, testSeed(0x40))
	otherEnv, err := Sign(raw, RoleOwnerTool, testSeed(0x40))
	if err != nil {
		t.Fatal(err)
	}
	if otherEnv.SignerKeyFP == fp || otherEnv.SignerKeyFP != otherFP || bytes.Equal(otherEnv.Sig, env.Sig) {
		t.Fatalf("换钥必须改变指纹与签名")
	}
	if err := Verify(otherPub, raw, RoleOwnerTool, otherEnv); err != nil {
		t.Fatalf("换钥后的有效签名应通过新公钥验签: %v", err)
	}
	if err := Verify(pub, raw, RoleOwnerTool, otherEnv); err == nil {
		t.Fatalf("旧公钥不得验证新钥签名")
	}
	if err := Verify(otherPub, raw, RoleOwnerTool, env); err == nil {
		t.Fatalf("新公钥不得验证旧钥签名")
	}
}

func TestVerifyRejectsTamperingAndWrongDomain(t *testing.T) {
	seed := testSeed(0x00)
	priv, pub, fp := testKey(t, seed)
	raw := baselineRaw(t)
	env, err := Sign(raw, RoleOwnerTool, seed)
	if err != nil {
		t.Fatal(err)
	}
	mutations := []struct {
		name   string
		mutate func(*RawFields)
	}{
		{"work", func(r *RawFields) { r.Work = "work-other" }},
		{"call_id", func(r *RawFields) { r.CallID = "call-0002" }},
		{"source_service", func(r *RawFields) { r.SourceService = "timer" }},
		{"report_id", func(r *RawFields) { r.ReportID = "report-0002" }},
		{"report_seq", func(r *RawFields) { r.ReportSeq = 2 }},
		{"remote_item_id", func(r *RawFields) { r.RemoteItemID = "item-2" }},
		{"raw_phase", func(r *RawFields) { r.RawPhase = "rejected" }},
		{"final", func(r *RawFields) { r.Final = false }},
		{"text", func(r *RawFields) { r.Text += "!" }},
		{"data_semantic", func(r *RawFields) { r.Data = mustHex(t, "82 a1 7a 92 02 c3 a1 61 c4 02 00 ff") }},
		{"data_wire_reexpress", func(r *RawFields) { r.Data = mustHex(t, "82 a1 7a 92 cc 01 c3 a1 61 c4 02 00 ff") }},
		{"data_missing", func(r *RawFields) { r.Data = nil }},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			mutated := raw
			mutated.Data = append([]byte(nil), raw.Data...)
			tc.mutate(&mutated)
			if err := Verify(pub, mutated, RoleOwnerTool, env); err == nil {
				t.Fatalf("改动 %s 后不重签必须验签失败", tc.name)
			}
		})
	}

	badEnv := env
	badEnv.Sig = append([]byte(nil), env.Sig...)
	badEnv.Sig[0] ^= 0x01
	if err := Verify(pub, raw, RoleOwnerTool, badEnv); err == nil {
		t.Fatalf("签名翻转一位必须验签失败")
	}
	if env.Sig[0] == badEnv.Sig[0] {
		t.Fatalf("测试自身异常")
	}
	if err := Verify(pub, raw, RoleOwnerTool, Envelope{}); err == nil {
		t.Fatalf("缺失信封必须验签失败")
	}
	if err := Verify(pub[:31], raw, RoleOwnerTool, env); err == nil {
		t.Fatalf("非法公钥长度必须失败")
	}

	v2, err := digestWithDomain(raw, RoleOwnerTool, fp, "sump.report.sig.v2")
	if err != nil {
		t.Fatal(err)
	}
	v2Env := Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp, Sig: ed25519.Sign(priv, v2.digest[:])}
	if err := Verify(pub, raw, RoleOwnerTool, v2Env); err == nil {
		t.Fatalf("异域摘要签名不得通过 v1 验签")
	}
	helloEnv := Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp, Sig: ed25519.Sign(priv, []byte("hello.auth"))}
	if err := Verify(pub, raw, RoleOwnerTool, helloEnv); err == nil {
		t.Fatalf("hello 域签名不得通过补报验签")
	}
	digest, err := Digest(raw, RoleOwnerTool, fp)
	if err != nil {
		t.Fatal(err)
	}
	hexTextEnv := Envelope{SigAlg: AlgEd25519, SignerKeyFP: fp, Sig: ed25519.Sign(priv, []byte(hex.EncodeToString(digest[:])))}
	if err := Verify(pub, raw, RoleOwnerTool, hexTextEnv); err == nil {
		t.Fatalf("摘要十六进制文本签名不得通过验签")
	}
}

func TestVerifyRejectsTailChangeBeyond8000(t *testing.T) {
	seed := testSeed(0x00)
	_, pub, _ := testKey(t, seed)
	rawA := baselineRaw(t)
	prefix := strings.Repeat("可信", 4000)
	rawA.Text = prefix + "尾甲"
	rawB := rawA
	rawB.Text = prefix + "尾乙"
	if utf8.RuneCountInString(rawA.Text) <= 8000 || string([]rune(rawA.Text)[:8000]) != string([]rune(rawB.Text)[:8000]) {
		t.Fatalf("样本应超 8000 rune 且前 8000 rune 相同")
	}
	env, err := Sign(rawA, RoleOwnerTool, seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(pub, rawA, RoleOwnerTool, env); err != nil {
		t.Fatalf("原文 A 应验签通过: %v", err)
	}
	if err := Verify(pub, rawB, RoleOwnerTool, env); err == nil {
		t.Fatalf("只改第 8000 rune 之后尾字符也必须验签失败")
	}
}

func TestSignRejectsBadSeedAndInvalidRaw(t *testing.T) {
	for _, seed := range [][]byte{nil, {}, make([]byte, 31), make([]byte, 33), make([]byte, 64)} {
		env, err := Sign(baselineRaw(t), RoleOwnerTool, seed)
		if err == nil || !reflect.DeepEqual(env, Envelope{}) {
			t.Fatalf("非法种子长度 %d 应返回错误与零信封，实际 %+v err=%v", len(seed), env, err)
		}
	}
}
