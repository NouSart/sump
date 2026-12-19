package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NouSart/sump/reportverify"
)

type cliVectorFile struct {
	Keys []struct {
		Name         string `json:"name"`
		SeedHex      string `json:"seed_hex"`
		PublicKeyHex string `json:"public_key_hex"`
		Fingerprint  string `json:"fingerprint"`
	} `json:"keys"`
	SignVectors []struct {
		Name    string `json:"name"`
		Role    string `json:"role"`
		SeedHex string `json:"seed_hex"`
		Raw     struct {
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
		} `json:"raw"`
		Expected struct {
			SigAlg      string `json:"sig_alg"`
			SignerKeyFP string `json:"signer_key_fp"`
			SigHex      string `json:"sig_hex"`
			Digest      string `json:"digest"`
		} `json:"expected"`
	} `json:"sign_vectors"`
}

func loadCLIVectors(t *testing.T) cliVectorFile {
	t.Helper()
	path := filepath.Join("..", "..", "..", "protocol", "reportsig", "testdata", "vectors.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取冻结向量失败: %v", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != "b8a141cd0ab12ad70f94acd55ccd6f31d28ff831e779ab73dac9007131526893" {
		t.Fatalf("冻结向量 SHA-256 漂移: %s", got)
	}
	var file cliVectorFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("解析冻结向量失败: %v", err)
	}
	return file
}

func sp(v string) *string { return &v }
func ip(v int64) *int64   { return &v }
func bp(v bool) *bool     { return &v }

func cliReceipt(t *testing.T, file cliVectorFile, name string) reportverify.Receipt {
	t.Helper()
	for _, vec := range file.SignVectors {
		if vec.Name != name {
			continue
		}
		body := sha256.Sum256([]byte(vec.Raw.Text))
		return reportverify.Receipt{
			Work:          sp(vec.Raw.Work),
			CallID:        sp(vec.Raw.CallID),
			SourceService: sp(vec.Raw.SourceService),
			ReportID:      sp(vec.Raw.ReportID),
			ReportSeq:     ip(vec.Raw.ReportSeq),
			Provenance:    sp("signed_verified"),
			SourceKind:    sp(vec.Role),
			RawPhase:      sp(vec.Raw.RawPhase),
			RemoteItemID:  sp(vec.Raw.RemoteItemID),
			Final:         bp(vec.Raw.Final),
			RawTextSHA256: sp(hex.EncodeToString(body[:])),
			SigAlg:        sp(vec.Expected.SigAlg),
			SigHex:        sp(vec.Expected.SigHex),
			SignerKeyFP:   sp(vec.Expected.SignerKeyFP),
			DataHex:       sp(vec.Raw.DataHex),
		}
	}
	t.Fatalf("缺少冻结签名向量 %q", name)
	return reportverify.Receipt{}
}

func cliKey(t *testing.T, file cliVectorFile, name string) (pubHex, fingerprint string) {
	t.Helper()
	for _, key := range file.Keys {
		if key.Name == name {
			return key.PublicKeyHex, key.Fingerprint
		}
	}
	t.Fatalf("缺少冻结密钥 %q", name)
	return "", ""
}

func cloneCLIReceipt(r reportverify.Receipt) reportverify.Receipt {
	cp := func(p *string) *string {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	r.Work, r.CallID, r.SourceService, r.ReportID = cp(r.Work), cp(r.CallID), cp(r.SourceService), cp(r.ReportID)
	r.Provenance, r.SourceKind, r.RawPhase, r.RemoteItemID = cp(r.Provenance), cp(r.SourceKind), cp(r.RawPhase), cp(r.RemoteItemID)
	r.RawTextSHA256, r.SigAlg, r.SigHex, r.SignerKeyFP, r.DataHex = cp(r.RawTextSHA256), cp(r.SigAlg), cp(r.SigHex), cp(r.SignerKeyFP), cp(r.DataHex)
	r.Phase, r.PayloadHash, r.InboundWitnessJSON = cp(r.Phase), cp(r.PayloadHash), cp(r.InboundWitnessJSON)
	if r.ReportSeq != nil {
		v := *r.ReportSeq
		r.ReportSeq = &v
	}
	if r.Final != nil {
		v := *r.Final
		r.Final = &v
	}
	return r
}

func writeJSONFile(t *testing.T, dir, name string, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("序列化 %s 失败: %v", name, err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("写入 %s 失败: %v", name, err)
	}
	return path
}

func keysDocument(entries ...map[string]any) map[string]any {
	return map[string]any{"schema": reportverify.TrustedKeysSchema, "keys": entries}
}

func hexKey(label, pubHex string) map[string]any {
	return map[string]any{"label": label, "public_key_hex": pubHex}
}

func exportDocument(receipts ...reportverify.Receipt) map[string]any {
	if receipts == nil {
		receipts = []reportverify.Receipt{}
	}
	return map[string]any{"schema": reportverify.ExportSchema, "receipts": receipts}
}

type cliOutput struct {
	Schema                 string   `json:"schema"`
	TrustedKeyFingerprints []string `json:"trusted_key_fingerprints"`
	Results                []struct {
		Work          string   `json:"work"`
		ReportID      string   `json:"report_id"`
		Class         string   `json:"class"`
		Reason        string   `json:"reason"`
		Detail        string   `json:"detail"`
		MissingFields []string `json:"missing_fields"`
		ClaimedKeyFP  string   `json:"claimed_key_fp"`
		MatchedKeyFP  string   `json:"matched_key_fp"`
		Digest        string   `json:"digest"`
	} `json:"results"`
	Summary struct {
		Total              int `json:"total"`
		Passed             int `json:"passed"`
		UnsignedOrLegacy   int `json:"unsigned_or_legacy"`
		EvidenceIncomplete int `json:"evidence_incomplete"`
		Unknown            int `json:"unknown"`
		Invalid            int `json:"invalid"`
	} `json:"summary"`
}

func runCLI(t *testing.T, args []string, stdin string) (code int, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code = run(args, strings.NewReader(stdin), &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

func parseOutput(t *testing.T, stdout string) cliOutput {
	t.Helper()
	var out cliOutput
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("stdout 不是合法 JSON: %v\n%s", err, stdout)
	}
	return out
}

func TestCLIPassExitZeroAndReadOnlyInputs(t *testing.T) {
	file := loadCLIVectors(t)
	pubHex, fp := cliKey(t, file, "primary")
	receipt := cliReceipt(t, file, "baseline_owner_tool")
	receipt.Phase = sp("completed")
	receipt.PayloadHash = sp("ignored-derived-hash")
	exportPath := writeJSONFile(t, t.TempDir(), "export.json", exportDocument(receipt))
	keysPath := writeJSONFile(t, t.TempDir(), "keys.json", keysDocument(hexKey("offline-primary", pubHex)))

	read := func(path string) []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	exportBefore, keysBefore := read(exportPath), read(keysPath)
	entriesBefore, err := os.ReadDir(filepath.Dir(exportPath))
	if err != nil {
		t.Fatal(err)
	}
	keyEntriesBefore, err := os.ReadDir(filepath.Dir(keysPath))
	if err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runCLI(t, []string{"-export", exportPath, "-keys", keysPath}, "")
	if code != 0 {
		t.Fatalf("合法回执应 exit 0，实际 %d，stderr=%s", code, stderr)
	}
	if stderr != "" {
		t.Fatalf("通过时 stderr 应为空，实际 %q", stderr)
	}
	out := parseOutput(t, stdout)
	if out.Schema != "sump.reportverify.result.v1" {
		t.Fatalf("结果 schema = %q", out.Schema)
	}
	if len(out.TrustedKeyFingerprints) != 1 || out.TrustedKeyFingerprints[0] != fp {
		t.Fatalf("可信指纹列表 = %v，期望 [%s]", out.TrustedKeyFingerprints, fp)
	}
	if len(out.Results) != 1 {
		t.Fatalf("结果数量 = %d", len(out.Results))
	}
	got := out.Results[0]
	if got.Class != "passed" || got.Reason != "signature_verified" || got.MatchedKeyFP != fp || got.ClaimedKeyFP != fp {
		t.Fatalf("通过结果不符: %+v", got)
	}
	if got.Digest != "f176b3d92ad6a4672c081efd709b09aacd7b9281067e01711c5a0ac2d1c22af3" {
		t.Fatalf("digest = %s", got.Digest)
	}
	if out.Summary.Total != 1 || out.Summary.Passed != 1 || out.Summary.UnsignedOrLegacy != 0 || out.Summary.EvidenceIncomplete != 0 || out.Summary.Unknown != 0 || out.Summary.Invalid != 0 {
		t.Fatalf("summary = %+v", out.Summary)
	}
	if !bytes.Equal(read(exportPath), exportBefore) || !bytes.Equal(read(keysPath), keysBefore) {
		t.Fatal("CLI 不得改写导出或可信公钥输入文件")
	}
	entriesAfter, _ := os.ReadDir(filepath.Dir(exportPath))
	keyEntriesAfter, _ := os.ReadDir(filepath.Dir(keysPath))
	if len(entriesAfter) != len(entriesBefore) || len(keyEntriesAfter) != len(keyEntriesBefore) {
		t.Fatal("CLI 不得在输入目录写入新文件")
	}
}

func TestCLIEmptyExportIsNotPass(t *testing.T) {
	file := loadCLIVectors(t)
	pubHex, _ := cliKey(t, file, "primary")
	dir := t.TempDir()
	exportPath := writeJSONFile(t, dir, "export.json", exportDocument())
	keysPath := writeJSONFile(t, dir, "keys.json", keysDocument(hexKey("primary", pubHex)))
	code, stdout, stderr := runCLI(t, []string{"-export", exportPath, "-keys", keysPath}, "")
	if code != 1 {
		t.Fatalf("空导出不得 vacuously pass，应 exit 1，实际 %d", code)
	}
	out := parseOutput(t, stdout)
	if out.Summary.Total != 0 || out.Summary.Passed != 0 || len(out.Results) != 0 {
		t.Fatalf("空导出 summary 不符: %+v", out.Summary)
	}
	if !strings.Contains(stderr, "没有回执") {
		t.Fatalf("空导出 stderr 应明确说明: %q", stderr)
	}
}

func TestCLIAllClassesAndSummaryCounts(t *testing.T) {
	file := loadCLIVectors(t)
	pubHex, _ := cliKey(t, file, "primary")
	valid := cliReceipt(t, file, "baseline_owner_tool")
	otherReceipt := cliReceipt(t, file, "baseline_other_key")

	legacy := cloneCLIReceipt(valid)
	legacy.ReportID = sp("report-legacy")
	legacy.Provenance = sp("legacy")

	unsigned := cloneCLIReceipt(valid)
	unsigned.ReportID = sp("report-unsigned")
	unsigned.Provenance = sp("unsigned_self_report")

	incomplete := cloneCLIReceipt(valid)
	incomplete.ReportID = sp("report-incomplete")
	incomplete.DataHex = nil

	unknown := otherReceipt

	invalid := cloneCLIReceipt(valid)
	invalid.ReportID = sp("report-invalid")
	sig, err := hex.DecodeString(*invalid.SigHex)
	if err != nil {
		t.Fatal(err)
	}
	sig[0] ^= 0x01
	invalid.SigHex = sp(hex.EncodeToString(sig))

	dir := t.TempDir()
	exportPath := writeJSONFile(t, dir, "export.json", exportDocument(valid, legacy, unsigned, incomplete, unknown, invalid))
	keysPath := writeJSONFile(t, dir, "keys.json", keysDocument(hexKey("primary", pubHex)))
	code, stdout, stderr := runCLI(t, []string{"-export", exportPath, "-keys", keysPath}, "")
	if code != 1 {
		t.Fatalf("存在未通过项应 exit 1，实际 %d", code)
	}
	if stderr == "" {
		t.Fatal("未通过时 stderr 应有摘要提示")
	}
	out := parseOutput(t, stdout)
	if out.Summary.Total != 6 || out.Summary.Passed != 1 || out.Summary.UnsignedOrLegacy != 2 || out.Summary.EvidenceIncomplete != 1 || out.Summary.Unknown != 1 || out.Summary.Invalid != 1 {
		t.Fatalf("summary = %+v", out.Summary)
	}
	if len(out.Results) != 6 {
		t.Fatalf("results 数量 = %d", len(out.Results))
	}
	wantClasses := []string{"passed", "unsigned_or_legacy", "unsigned_or_legacy", "evidence_incomplete", "unknown", "invalid"}
	wantReasons := []string{"signature_verified", "legacy", "unsigned_self_report", "evidence_incomplete", "key_changed_unverifiable", "signature_invalid"}
	for i := range wantClasses {
		if out.Results[i].Class != wantClasses[i] || out.Results[i].Reason != wantReasons[i] {
			t.Fatalf("results[%d] = class %q reason %q，期望 %q/%q", i, out.Results[i].Class, out.Results[i].Reason, wantClasses[i], wantReasons[i])
		}
	}
	if len(out.Results[3].MissingFields) != 1 || out.Results[3].MissingFields[0] != "data_hex" {
		t.Fatalf("证据不全缺失列 = %v", out.Results[3].MissingFields)
	}
	if out.Results[4].MatchedKeyFP != "" || out.Results[4].ClaimedKeyFP == "" {
		t.Fatalf("unknown 结果字段不符: %+v", out.Results[4])
	}
}

func TestCLIKeyFormatsAndEmbeddedKeyNotTrusted(t *testing.T) {
	file := loadCLIVectors(t)
	pubHex, fp := cliKey(t, file, "primary")
	otherHex, _ := cliKey(t, file, "other")
	rawPub, err := hex.DecodeString(pubHex)
	if err != nil {
		t.Fatal(err)
	}
	valid := cliReceipt(t, file, "baseline_owner_tool")
	dir := t.TempDir()
	exportPath := writeJSONFile(t, dir, "export.json", exportDocument(valid))

	for _, tc := range []struct {
		name string
		key  map[string]any
	}{
		{"base64url_unpadded", map[string]any{"label": "primary-url", "public_key_base64url": base64.RawURLEncoding.EncodeToString(rawPub)}},
		{"base64url_padded", map[string]any{"label": "primary-padded", "public_key_base64url": base64.URLEncoding.EncodeToString(rawPub)}},
		{"hex_uppercase", map[string]any{"label": "primary-upper", "public_key_hex": strings.ToUpper(pubHex)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keysPath := writeJSONFile(t, t.TempDir(), "keys.json", keysDocument(tc.key))
			code, stdout, stderr := runCLI(t, []string{"-export", exportPath, "-keys", keysPath}, "")
			if code != 0 {
				t.Fatalf("exit = %d stderr=%s", code, stderr)
			}
			out := parseOutput(t, stdout)
			if len(out.TrustedKeyFingerprints) != 1 || out.TrustedKeyFingerprints[0] != fp || out.Results[0].Class != "passed" {
				t.Fatalf("公钥编码解析不符: %+v", out)
			}
		})
	}

	t.Run("embedded_in_receipt_not_trusted", func(t *testing.T) {
		raw, err := json.Marshal(valid)
		if err != nil {
			t.Fatal(err)
		}
		var receiptMap map[string]any
		if err := json.Unmarshal(raw, &receiptMap); err != nil {
			t.Fatal(err)
		}
		receiptMap["public_key_hex"] = pubHex
		receiptMap["public_key_base64url"] = base64.RawURLEncoding.EncodeToString(rawPub)
		receiptMap["trusted"] = true
		exportPath := writeJSONFile(t, t.TempDir(), "forged-export.json", map[string]any{"schema": reportverify.ExportSchema, "receipts": []any{receiptMap}})
		keysPath := writeJSONFile(t, t.TempDir(), "keys.json", keysDocument(hexKey("other-only", otherHex)))
		code, stdout, _ := runCLI(t, []string{"-export", exportPath, "-keys", keysPath}, "")
		if code != 1 {
			t.Fatalf("回执内嵌公钥不得授信，应 exit 1，实际 %d", code)
		}
		out := parseOutput(t, stdout)
		if len(out.Results) != 1 || out.Results[0].Class != "unknown" || out.Results[0].Reason != "key_changed_unverifiable" || out.Results[0].MatchedKeyFP != "" {
			t.Fatalf("回执内嵌公钥/自述得到意外结果: %+v", out.Results)
		}
	})
}

func TestCLIStdinExport(t *testing.T) {
	file := loadCLIVectors(t)
	pubHex, fp := cliKey(t, file, "primary")
	dir := t.TempDir()
	keysPath := writeJSONFile(t, dir, "keys.json", keysDocument(hexKey("primary", pubHex)))
	exportRaw, err := json.Marshal(exportDocument(cliReceipt(t, file, "baseline_owner_tool")))
	if err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLI(t, []string{"-export", "-", "-keys", keysPath}, string(exportRaw))
	if code != 0 {
		t.Fatalf("stdin 导出应通过，exit=%d stderr=%s", code, stderr)
	}
	out := parseOutput(t, stdout)
	if len(out.Results) != 1 || out.Results[0].Class != "passed" || out.Results[0].MatchedKeyFP != fp {
		t.Fatalf("stdin 导出结果不符: %+v", out)
	}
}

func TestCLIUsageAndInputErrorsExitTwo(t *testing.T) {
	file := loadCLIVectors(t)
	pubHex, _ := cliKey(t, file, "primary")
	dir := t.TempDir()
	goodExport := writeJSONFile(t, dir, "good-export.json", exportDocument(cliReceipt(t, file, "baseline_owner_tool")))
	goodKeys := writeJSONFile(t, dir, "good-keys.json", keysDocument(hexKey("primary", pubHex)))
	badExport := filepath.Join(dir, "bad-export.json")
	if err := os.WriteFile(badExport, []byte(`{"schema":"wrong","receipts":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	brokenExport := filepath.Join(dir, "broken-export.json")
	if err := os.WriteFile(brokenExport, []byte(`{`), 0o644); err != nil {
		t.Fatal(err)
	}
	badKeys := filepath.Join(dir, "bad-keys.json")
	if err := os.WriteFile(badKeys, []byte(`{"schema":"wrong","keys":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	shortKeys := filepath.Join(dir, "short-keys.json")
	if err := os.WriteFile(shortKeys, []byte(`{"schema":"`+reportverify.TrustedKeysSchema+`","keys":[{"public_key_hex":"00"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "does-not-exist.json")

	cases := []struct {
		name string
		args []string
	}{
		{"no_args", nil},
		{"missing_export_flag", []string{"-keys", goodKeys}},
		{"missing_keys_flag", []string{"-export", goodExport}},
		{"positional_arg", []string{"-export", goodExport, "-keys", goodKeys, "extra"}},
		{"unknown_flag", []string{"-bogus", "x"}},
		{"export_file_missing", []string{"-export", missing, "-keys", goodKeys}},
		{"keys_file_missing", []string{"-export", goodExport, "-keys", missing}},
		{"keys_path_is_dash", []string{"-export", goodExport, "-keys", "-"}},
		{"export_dir_path", []string{"-export", dir, "-keys", goodKeys}},
		{"bad_export_schema", []string{"-export", badExport, "-keys", goodKeys}},
		{"broken_export_json", []string{"-export", brokenExport, "-keys", goodKeys}},
		{"bad_keys_schema", []string{"-export", goodExport, "-keys", badKeys}},
		{"short_keys_length", []string{"-export", goodExport, "-keys", shortKeys}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCLI(t, tc.args, "")
			if code != 2 {
				t.Fatalf("配置/输入错误应 exit 2，实际 %d stdout=%q stderr=%q", code, stdout, stderr)
			}
			if stdout != "" {
				t.Fatalf("输入错误时不得输出部分结果: %q", stdout)
			}
			if stderr == "" {
				t.Fatal("输入错误时应在 stderr 说明")
			}
		})
	}
}
