package reportverify

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestNewTrustRootValidatesCopiesAndDedupes(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	raw := append([]byte(nil), primary.public...)
	root, err := NewTrustRoot(CandidateKey{Label: "offline-admin", PublicKey: raw})
	if err != nil {
		t.Fatalf("NewTrustRoot 失败: %v", err)
	}
	raw[0] ^= 0xff
	if root.Len() != 1 {
		t.Fatalf("Len = %d", root.Len())
	}
	got := root.Fingerprints()
	if len(got) != 1 || got[0] != primary.fp {
		t.Fatalf("Fingerprints = %v，期望 [%s]", got, primary.fp)
	}
	key := root.lookup(primary.fp)
	if key == nil || key.label != "offline-admin" || !bytes.Equal(key.publicKey, primary.public) {
		t.Fatalf("信任根必须复制并保留原始公钥字节: %+v", key)
	}

	dup, err := NewTrustRoot(
		CandidateKey{Label: "first", PublicKey: primary.public},
		CandidateKey{Label: "second", PublicKey: primary.public},
	)
	if err != nil {
		t.Fatal(err)
	}
	if dup.Len() != 1 || dup.lookup(primary.fp).label != "first" {
		t.Fatalf("相同公钥应去重且保留首个标签: len=%d", dup.Len())
	}

	empty, err := NewTrustRoot()
	if err != nil || empty.Len() != 0 || len(empty.Fingerprints()) != 0 {
		t.Fatalf("空信任根应合法且为空: %+v %v", empty, err)
	}
	var nilRoot *TrustRoot
	if nilRoot.Len() != 0 || len(nilRoot.Fingerprints()) != 0 || nilRoot.lookup(primary.fp) != nil {
		t.Fatalf("nil 信任根必须按空候选集处理")
	}

	for _, bad := range [][]byte{nil, {}, primary.public[:31], append(append([]byte(nil), primary.public...), 0), make([]byte, 64)} {
		root, err := NewTrustRoot(CandidateKey{Label: "bad", PublicKey: bad})
		if err == nil || root != nil {
			t.Fatalf("候选公钥长度 %d 应被拒绝，实际 root=%v err=%v", len(bad), root, err)
		}
	}
}

func TestParseTrustedKeysAcceptsHexAndBase64URL(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	other := newTestSigner(t, 0x40, "other")
	primaryHex := hex.EncodeToString(primary.public)
	otherRawURL := base64.RawURLEncoding.EncodeToString(other.public)
	otherPadded := base64.URLEncoding.EncodeToString(other.public)
	if otherRawURL == otherPadded {
		t.Fatalf("32 字节公钥的带填充 base64url 应不同于无填充形式")
	}
	doc := `{"schema":"` + TrustedKeysSchema + `","keys":[` +
		`{"label":"primary-hex","public_key_hex":"` + strings.ToUpper(primaryHex) + `"},` +
		`{"label":"other-url","public_key_base64url":"` + otherRawURL + `"}`
	doc += `]}`
	root, err := ParseTrustedKeys([]byte(doc))
	if err != nil {
		t.Fatalf("ParseTrustedKeys 失败: %v", err)
	}
	if root.Len() != 2 {
		t.Fatalf("Len = %d", root.Len())
	}
	fps := root.Fingerprints()
	if len(fps) != 2 || fps[0] == fps[1] {
		t.Fatalf("Fingerprints = %v", fps)
	}
	wantSet := map[string]bool{primary.fp: true, other.fp: true}
	for _, fp := range fps {
		if !wantSet[fp] {
			t.Fatalf("未知指纹 %s", fp)
		}
	}
	if key := root.lookup(primary.fp); key == nil || key.label != "primary-hex" || !bytes.Equal(key.publicKey, primary.public) {
		t.Fatalf("hex 公钥解码/标签不符: %+v", key)
	}
	if key := root.lookup(other.fp); key == nil || key.label != "other-url" || !bytes.Equal(key.publicKey, other.public) {
		t.Fatalf("base64url 公钥解码/标签不符: %+v", key)
	}

	paddedDoc := `{"schema":"` + TrustedKeysSchema + `","keys":[{"label":"padded","public_key_base64url":"` + otherPadded + `"}]}`
	paddedRoot, err := ParseTrustedKeys([]byte(paddedDoc))
	if err != nil {
		t.Fatalf("规范带填充 base64url 应可解析: %v", err)
	}
	if paddedRoot.Len() != 1 || paddedRoot.lookup(other.fp) == nil {
		t.Fatalf("带填充 base64url 指纹不符")
	}

	emptyDoc := `{"schema":"` + TrustedKeysSchema + `","keys":[]}`
	emptyRoot, err := ParseTrustedKeys([]byte(emptyDoc))
	if err != nil || emptyRoot.Len() != 0 {
		t.Fatalf("空 keys 数组应得到空信任根: %v", err)
	}
}

func TestParseTrustedKeysRejectsMalformedDocuments(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	shortHex := hex.EncodeToString(primary.public[:31])
	longHex := hex.EncodeToString(append(append([]byte(nil), primary.public...), 0))
	shortURL := base64.RawURLEncoding.EncodeToString(primary.public[:31])
	goodHex := hex.EncodeToString(primary.public)
	cases := []struct {
		name string
		raw  string
	}{
		{"invalid_json", `{`},
		{"missing_schema", `{"keys":[{"public_key_hex":"` + goodHex + `"}]}`},
		{"wrong_schema", `{"schema":"sump.reportverify.trusted_keys.v2","keys":[]}`},
		{"missing_keys", `{"schema":"` + TrustedKeysSchema + `"}`},
		{"keys_null", `{"schema":"` + TrustedKeysSchema + `","keys":null}`},
		{"entry_neither_encoding", `{"schema":"` + TrustedKeysSchema + `","keys":[{"label":"x"}]}`},
		{"entry_both_encodings", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_hex":"` + goodHex + `","public_key_base64url":"` + base64.RawURLEncoding.EncodeToString(primary.public) + `"}]}`},
		{"hex_invalid_chars", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_hex":"zz"}]}`},
		{"hex_odd_length", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_hex":"abc"}]}`},
		{"hex_empty", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_hex":""}]}`},
		{"hex_31_bytes", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_hex":"` + shortHex + `"}]}`},
		{"hex_33_bytes", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_hex":"` + longHex + `"}]}`},
		{"base64url_31_bytes", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_base64url":"` + shortURL + `"}]}`},
		{"base64url_std_alphabet", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_base64url":"+////w"}]}`},
		{"base64url_with_newline", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_base64url":"` + base64.RawURLEncoding.EncodeToString(primary.public) + `\n"}]}`},
		{"base64url_wrong_padding", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_base64url":"` + base64.URLEncoding.EncodeToString(primary.public) + `="}]}`},
		{"wrong_field_type", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_hex":123}]}`},
		{"nil_hex_with_good_base64_length_checked", `{"schema":"` + TrustedKeysSchema + `","keys":[{"public_key_hex":null,"public_key_base64url":null}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, err := ParseTrustedKeys([]byte(tc.raw))
			if err == nil || root != nil {
				t.Fatalf("畸形可信公钥文件应被拒绝，实际 root=%v err=%v", root, err)
			}
		})
	}
}

func TestParseExportPreservesMissingVersusEmpty(t *testing.T) {
	doc := `{
	  "schema": "` + ExportSchema + `",
	  "receipts": [
	    {
	      "work": "w",
	      "call_id": "c",
	      "source_service": "shell",
	      "report_id": "r",
	      "report_seq": 1,
	      "provenance": "signed_verified",
	      "source_kind": "owner_tool",
	      "raw_phase": "",
	      "remote_item_id": "",
	      "final": true,
	      "raw_text_sha256": "` + strings.Repeat("a", 64) + `",
	      "sig_alg": "ed25519",
	      "sig_hex": "",
	      "signer_key_fp": "` + strings.Repeat("b", 64) + `",
	      "data_hex": "",
	      "phase": "ignored-phase",
	      "payload_hash": "ignored-hash",
	      "inbound_witness_json": "{\"authenticated\":true}",
	      "public_key_hex": "` + hex.EncodeToString(newTestSigner(t, 0x00, "primary").public) + `",
	      "unknown_extra": {"nested": [1,2,3]}
	    },
	    {
	      "schema_extra": true,
	      "data_hex": null
	    }
	  ]
	}`
	receipts, err := ParseExport([]byte(doc))
	if err != nil {
		t.Fatalf("ParseExport 失败: %v", err)
	}
	if len(receipts) != 2 {
		t.Fatalf("receipts 数量 = %d", len(receipts))
	}
	first := receipts[0]
	if first.RawPhase == nil || *first.RawPhase != "" {
		t.Fatalf("空 raw_phase 必须保留为存在的空字符串: %v", first.RawPhase)
	}
	if first.RemoteItemID == nil || *first.RemoteItemID != "" {
		t.Fatalf("空 remote_item_id 必须保留为存在的空字符串: %v", first.RemoteItemID)
	}
	if first.DataHex == nil || *first.DataHex != "" {
		t.Fatalf("data_hex:\"\" 必须保留为零长度 BLOB 的存在证据: %v", first.DataHex)
	}
	if first.SigHex == nil || *first.SigHex != "" {
		t.Fatalf("sig_hex:\"\" 必须保留为存在证据: %v", first.SigHex)
	}
	if first.Phase == nil || *first.Phase != "ignored-phase" || first.PayloadHash == nil {
		t.Fatalf("加工列应被接收但不参与校验: %+v", first)
	}
	second := receipts[1]
	if second.Provenance != nil || second.DataHex != nil || second.Work != nil || second.Final != nil {
		t.Fatalf("缺失/null 列必须保持 nil: %+v", second)
	}

	roundtrip, err := json.Marshal(Export{Schema: ExportSchema, Receipts: receipts})
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParseExport(roundtrip)
	if err != nil {
		t.Fatalf("导出往返失败: %v", err)
	}
	if again[0].DataHex == nil || *again[0].DataHex != "" || again[0].RawPhase == nil || *again[0].RawPhase != "" || again[1].DataHex != nil {
		t.Fatalf("往返后缺失/空值语义改变: %s", roundtrip)
	}
}

func TestParseExportRejectsMalformedDocument(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"invalid_json", `{`},
		{"missing_schema", `{"receipts":[]}`},
		{"wrong_schema", `{"schema":"sump.reportverify.export.v2","receipts":[]}`},
		{"missing_receipts", `{"schema":"` + ExportSchema + `"}`},
		{"receipts_null", `{"schema":"` + ExportSchema + `","receipts":null}`},
		{"receipts_object", `{"schema":"` + ExportSchema + `","receipts":{}}`},
		{"report_seq_string", `{"schema":"` + ExportSchema + `","receipts":[{"report_seq":"1"}]}`},
		{"report_seq_fraction", `{"schema":"` + ExportSchema + `","receipts":[{"report_seq":1.5}]}`},
		{"final_string", `{"schema":"` + ExportSchema + `","receipts":[{"final":"true"}]}`},
		{"trailing_json", `{"schema":"` + ExportSchema + `","receipts":[]} {}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			receipts, err := ParseExport([]byte(tc.raw))
			if err == nil || receipts != nil {
				t.Fatalf("畸形导出应被拒绝，实际 receipts=%v err=%v", receipts, err)
			}
		})
	}
	empty, err := ParseExport([]byte(`{"schema":"` + ExportSchema + `","receipts":[]}`))
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("空 receipts 数组合法且非 nil: %v %v", empty, err)
	}
}

func TestTrustRootNeverAcceptsReceiptEmbeddedKey(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	receipt := signedReceipt(t, primary, baselineReceiptParams())
	receiptJSON, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var receiptMap map[string]any
	if err := json.Unmarshal(receiptJSON, &receiptMap); err != nil {
		t.Fatal(err)
	}
	receiptMap["public_key_hex"] = hex.EncodeToString(primary.public)
	receiptMap["public_key"] = base64.RawURLEncoding.EncodeToString(primary.public)
	receiptMap["public_key_base64url"] = base64.RawURLEncoding.EncodeToString(primary.public)
	receiptMap["trusted"] = true
	receiptMap["self_verified"] = true
	exportJSON, err := json.Marshal(map[string]any{"schema": ExportSchema, "receipts": []any{receiptMap}})
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := ParseExport(exportJSON)
	if err != nil {
		t.Fatalf("带附加字段的导出应可解析: %v", err)
	}
	emptyRoot, err := NewTrustRoot()
	if err != nil {
		t.Fatal(err)
	}
	result := VerifyReceipt(receipts[0], emptyRoot)
	if result.Class != ClassUnknown || result.Reason != ReasonKeyChangedUnverifiable || result.Passed() {
		t.Fatalf("回执内嵌公钥/自述不得授信，期望 unknown，实际 %+v", result)
	}
	if result.MatchedKeyFP != "" || result.MatchedKeyLabel != "" {
		t.Fatalf("未匹配到账本外可信钥时不得填 matched 字段: %+v", result)
	}
}

func TestTrustRootRejectsNonCanonicalFingerprintInKeyLookup(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	root, err := NewTrustRoot(CandidateKey{Label: "primary", PublicKey: primary.public})
	if err != nil {
		t.Fatal(err)
	}
	receipt := signedReceipt(t, primary, baselineReceiptParams())
	receipt.SignerKeyFP = strPtr(strings.ToUpper(primary.fp))
	result := VerifyReceipt(receipt, root)
	if result.Class != ClassInvalid || result.Reason != ReasonMalformedReceipt {
		t.Fatalf("非规范指纹应判回执畸形 invalid，而不是 unknown: %+v", result)
	}
}
