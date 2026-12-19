package reportverify

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

type receiptParams struct {
	Work          string
	CallID        string
	SourceService string
	ReportID      string
	ReportSeq     int64
	SourceKind    string
	RawPhase      string
	RemoteItemID  string
	Final         bool
	BodySHA256    string
	Data          []byte
}

func baselineReceiptParams() receiptParams {
	return receiptParams{
		Work:          " work-原样 ",
		CallID:        "call-0001",
		SourceService: "shell",
		ReportID:      "report-0001",
		ReportSeq:     1,
		SourceKind:    RoleOwnerTool,
		RawPhase:      " Rejected ",
		RemoteItemID:  " item-1 ",
		Final:         true,
		BodySHA256:    TextSHA256("原始正文：第一行\n第二行 🚀 \"quoted\" \\ / <>&\u0001"),
		Data:          mustHexString("82a17a9201c3a161c40200ff"),
	}
}

func digestInputFor(p receiptParams, signerKeyFP string) DigestInput {
	return DigestInput{
		Work:          p.Work,
		CallID:        p.CallID,
		SourceKind:    p.SourceKind,
		SourceService: p.SourceService,
		ReportID:      p.ReportID,
		ReportSeq:     p.ReportSeq,
		RemoteItemID:  p.RemoteItemID,
		RawPhase:      p.RawPhase,
		Final:         p.Final,
		BodySHA256:    p.BodySHA256,
		Data:          p.Data,
		SignerKeyFP:   signerKeyFP,
	}
}

func signedReceipt(t *testing.T, signer testSigner, p receiptParams) Receipt {
	t.Helper()
	parts, err := ComputeDigest(digestInputFor(p, signer.fp))
	if err != nil {
		t.Fatalf("构造测试签名摘要失败: %v", err)
	}
	sig := ed25519.Sign(signer.private, parts.Digest[:])
	return Receipt{
		Work:          strPtr(p.Work),
		CallID:        strPtr(p.CallID),
		SourceService: strPtr(p.SourceService),
		ReportID:      strPtr(p.ReportID),
		ReportSeq:     int64Ptr(p.ReportSeq),
		Provenance:    strPtr("signed_verified"),
		SourceKind:    strPtr(p.SourceKind),
		RawPhase:      strPtr(p.RawPhase),
		RemoteItemID:  strPtr(p.RemoteItemID),
		Final:         boolPtr(p.Final),
		RawTextSHA256: strPtr(p.BodySHA256),
		SigAlg:        strPtr(AlgEd25519),
		SigHex:        strPtr(hex.EncodeToString(sig)),
		SignerKeyFP:   strPtr(signer.fp),
		DataHex:       strPtr(hex.EncodeToString(p.Data)),
	}
}

func rootOf(t *testing.T, signers ...testSigner) *TrustRoot {
	t.Helper()
	candidates := make([]CandidateKey, 0, len(signers))
	for _, signer := range signers {
		candidates = append(candidates, CandidateKey{Label: signer.label, PublicKey: signer.public})
	}
	root, err := NewTrustRoot(candidates...)
	if err != nil {
		t.Fatalf("NewTrustRoot 失败: %v", err)
	}
	return root
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneReceipt(r Receipt) Receipt {
	out := r
	out.Work = clonePtr(r.Work)
	out.CallID = clonePtr(r.CallID)
	out.SourceService = clonePtr(r.SourceService)
	out.ReportID = clonePtr(r.ReportID)
	out.ReportSeq = clonePtr(r.ReportSeq)
	out.Provenance = clonePtr(r.Provenance)
	out.SourceKind = clonePtr(r.SourceKind)
	out.RawPhase = clonePtr(r.RawPhase)
	out.RemoteItemID = clonePtr(r.RemoteItemID)
	out.Final = clonePtr(r.Final)
	out.RawTextSHA256 = clonePtr(r.RawTextSHA256)
	out.SigAlg = clonePtr(r.SigAlg)
	out.SigHex = clonePtr(r.SigHex)
	out.SignerKeyFP = clonePtr(r.SignerKeyFP)
	out.DataHex = clonePtr(r.DataHex)
	out.Phase = clonePtr(r.Phase)
	out.PayloadHash = clonePtr(r.PayloadHash)
	out.InboundWitnessJSON = clonePtr(r.InboundWitnessJSON)
	return out
}

func assertPassed(t *testing.T, result Result, wantDigest, wantFP, wantLabel string) {
	t.Helper()
	if result.Class != ClassPassed || result.Reason != ReasonSignatureVerified || !result.Passed() {
		t.Fatalf("期望通过，实际 %+v", result)
	}
	if result.Digest != wantDigest {
		t.Fatalf("重建摘要 = %s，期望 %s", result.Digest, wantDigest)
	}
	if result.MatchedKeyFP != wantFP || result.ClaimedKeyFP != wantFP {
		t.Fatalf("通过结果的指纹不符: %+v", result)
	}
	if wantLabel != "" && result.MatchedKeyLabel != wantLabel {
		t.Fatalf("通过结果标签 = %q，期望 %q", result.MatchedKeyLabel, wantLabel)
	}
	if result.Detail != "" || len(result.MissingFields) != 0 {
		t.Fatalf("通过结果不应带失败细节: %+v", result)
	}
}

func TestResultVocabularyIsStable(t *testing.T) {
	if ClassPassed != "passed" || ClassUnsignedOrLegacy != "unsigned_or_legacy" ||
		ClassEvidenceIncomplete != "evidence_incomplete" || ClassUnknown != "unknown" || ClassInvalid != "invalid" {
		t.Fatalf("结果类别字面值不可漂移")
	}
	if ReasonSignatureVerified != "signature_verified" || ReasonLegacy != "legacy" ||
		ReasonUnsignedSelfReport != "unsigned_self_report" || ReasonEvidenceIncomplete != "evidence_incomplete" ||
		ReasonKeyChangedUnverifiable != "key_changed_unverifiable" || ReasonSignatureInvalid != "signature_invalid" ||
		ReasonMalformedReceipt != "malformed_receipt" || ReasonProvenanceUnsupported != "provenance_unsupported" {
		t.Fatalf("原因码字面值不可漂移")
	}
	if Domain != "sump.report.sig.v1" || AlgEd25519 != "ed25519" || RoleOwnerTool != "owner_tool" || RoleWorkAgent != "work_agent" || MaxReportSeq != 9007199254740991 {
		t.Fatalf("固定协议常量漂移")
	}
	if ExportSchema != "sump.reportverify.export.v1" || TrustedKeysSchema != "sump.reportverify.trusted_keys.v1" {
		t.Fatalf("离线文件 schema 常量漂移")
	}
}

func TestD06OfflinePositiveUsesOnlyExternalKeyAndRawColumns(t *testing.T) {
	file, _ := loadFrozenVectors(t)
	vec := frozenSignVectorByName(t, file, "baseline_owner_tool")
	primaryKey := frozenKeyByName(t, file, "primary")
	otherKey := frozenKeyByName(t, file, "other")
	publicKey := mustHex(t, primaryKey.PublicKeyHex)
	receipt := receiptFromFrozenSign(t, vec)
	receipt.Phase = strPtr("completed")
	receipt.PayloadHash = strPtr("0000000000000000000000000000000000000000000000000000000000000000")
	receipt.InboundWitnessJSON = strPtr(`{"authMode":"not-strict","authenticated":false,"peerID":"forged"}`)
	before := cloneReceipt(receipt)
	beforeMarshal, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}

	root, err := NewTrustRoot(CandidateKey{Label: "admin-offline-primary", PublicKey: publicKey})
	if err != nil {
		t.Fatal(err)
	}
	result := VerifyReceipt(receipt, root)
	assertPassed(t, result, vec.Expected.Digest, primaryKey.Fingerprint, "admin-offline-primary")
	if !reflect.DeepEqual(receipt, before) {
		t.Fatalf("VerifyReceipt 不得改写回执")
	}
	afterMarshal, _ := json.Marshal(receipt)
	if string(beforeMarshal) != string(afterMarshal) {
		t.Fatalf("VerifyReceipt 不得改写回执原始字节")
	}

	// 加工 phase、payload_hash 与 L3 目击快照不是重建输入：任意改写仍应通过。
	derivedChanged := cloneReceipt(receipt)
	derivedChanged.Phase = strPtr("rejected")
	derivedChanged.PayloadHash = strPtr("deadbeef")
	derivedChanged.InboundWitnessJSON = strPtr(`{"tampered":true}`)
	assertPassed(t, VerifyReceipt(derivedChanged, root), vec.Expected.Digest, primaryKey.Fingerprint, "admin-offline-primary")
	derivedDropped := cloneReceipt(receipt)
	derivedDropped.Phase = nil
	derivedDropped.PayloadHash = nil
	derivedDropped.InboundWitnessJSON = nil
	assertPassed(t, VerifyReceipt(derivedDropped, root), vec.Expected.Digest, primaryKey.Fingerprint, "admin-offline-primary")

	// 信任根中有多把账本外公钥时必须按指纹选中相符者，而不是取第一把。
	otherPublic := mustHex(t, otherKey.PublicKeyHex)
	rootBoth, err := NewTrustRoot(
		CandidateKey{Label: "other", PublicKey: otherPublic},
		CandidateKey{Label: "primary-offline", PublicKey: publicKey},
	)
	if err != nil {
		t.Fatal(err)
	}
	assertPassed(t, VerifyReceipt(receipt, rootBoth), vec.Expected.Digest, primaryKey.Fingerprint, "primary-offline")

	// 通过只证明受信钥签署了摘要；结果不携带章/内容真实性的通过位。
	if result.Reason != ReasonSignatureVerified {
		t.Fatalf("通过原因码 = %q", result.Reason)
	}
}

func TestD07CandidateMismatchIsUnknownAndNotForgery(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	other := newTestSigner(t, 0x40, "other")
	receipt := signedReceipt(t, primary, baselineReceiptParams())

	emptyRoot, err := NewTrustRoot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		root *TrustRoot
	}{
		{"empty_root", emptyRoot},
		{"nil_root", nil},
		{"only_other_trusted_key", rootOf(t, other)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := VerifyReceipt(receipt, tc.root)
			if result.Class != ClassUnknown || result.Reason != ReasonKeyChangedUnverifiable || result.Passed() {
				t.Fatalf("没有可信候选相符应得 key_changed_unverifiable/unknown，实际 %+v", result)
			}
			if result.MatchedKeyFP != "" || result.MatchedKeyLabel != "" || result.Digest != "" {
				t.Fatalf("unknown 不得声称匹配或已重建摘要: %+v", result)
			}
			if result.ClaimedKeyFP != primary.fp {
				t.Fatalf("unknown 应保留声称指纹供诊断: %+v", result)
			}
			if strings.Contains(result.Detail, "伪造") {
				t.Fatalf("unknown 说明不得称伪造: %q", result.Detail)
			}
		})
	}

	// 账本行里自己写一个规范格式但无外部候选的指纹，不能自证。
	unknownFP := cloneReceipt(receipt)
	unknownFP.SignerKeyFP = strPtr(strings.Repeat("c", 64))
	result := VerifyReceipt(unknownFP, rootOf(t, primary))
	if result.Class != ClassUnknown || result.Reason != ReasonKeyChangedUnverifiable || result.Passed() {
		t.Fatalf("只有账本内指纹时不能自证，期望 unknown，实际 %+v", result)
	}
}

func TestD07MatchedFingerprintStillRunsFullVerify(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	other := newTestSigner(t, 0x40, "other")
	params := baselineReceiptParams()
	receipt := signedReceipt(t, primary, params)
	parts, err := ComputeDigest(digestInputFor(params, primary.fp))
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := hex.EncodeToString(parts.Digest[:])
	rootPrimary := rootOf(t, primary)

	t.Run("flipped_signature_bit", func(t *testing.T) {
		mutated := cloneReceipt(receipt)
		sig, err := hexString(*mutated.SigHex)
		if err != nil {
			t.Fatal(err)
		}
		sig[0] ^= 0x01
		mutated.SigHex = strPtr(hex.EncodeToString(sig))
		result := VerifyReceipt(mutated, rootPrimary)
		if result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid || result.Passed() {
			t.Fatalf("指纹相符但签名坏应得 invalid/signature_invalid，实际 %+v", result)
		}
		if result.MatchedKeyFP != primary.fp || result.ClaimedKeyFP != primary.fp || result.Digest != wantDigest {
			t.Fatalf("invalid 结果应保留匹配钥与重建摘要: %+v", result)
		}
	})

	t.Run("all_zero_signature", func(t *testing.T) {
		mutated := cloneReceipt(receipt)
		mutated.SigHex = strPtr(strings.Repeat("00", 64))
		result := VerifyReceipt(mutated, rootPrimary)
		if result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid || result.Passed() {
			t.Fatalf("指纹相符但全零签名应得 invalid，实际 %+v", result)
		}
	})

	t.Run("fingerprint_matches_but_signed_by_another_key", func(t *testing.T) {
		forged := cloneReceipt(receipt)
		forged.SigHex = strPtr(hex.EncodeToString(ed25519.Sign(other.private, parts.Digest[:])))
		forged.SignerKeyFP = strPtr(primary.fp)
		result := VerifyReceipt(forged, rootPrimary)
		if result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid || result.Passed() {
			t.Fatalf("用别的私钥签同一摘要、声称相符指纹必须 invalid，实际 %+v", result)
		}
		if result.Digest != wantDigest {
			t.Fatalf("重建摘要应正确但签名不合格: %+v", result)
		}
	})

	t.Run("claimed_fp_points_to_other_trusted_key", func(t *testing.T) {
		mutated := cloneReceipt(receipt)
		mutated.SignerKeyFP = strPtr(other.fp)
		unknown := VerifyReceipt(mutated, rootPrimary)
		if unknown.Class != ClassUnknown || unknown.Reason != ReasonKeyChangedUnverifiable || unknown.Passed() {
			t.Fatalf("仅改声称指纹而可信根无该钥应 unknown，实际 %+v", unknown)
		}
		both := VerifyReceipt(mutated, rootOf(t, primary, other))
		if both.Class != ClassInvalid || both.Reason != ReasonSignatureInvalid || both.Passed() {
			t.Fatalf("声称指纹指向另一把可信钥时仍必须完整 Verify 并失败，实际 %+v", both)
		}
		if both.MatchedKeyFP != other.fp {
			t.Fatalf("应匹配到其他可信钥并运行 Verify: %+v", both)
		}
	})

	t.Run("unknown_key_takes_precedence_over_data_reconstruction", func(t *testing.T) {
		mutated := cloneReceipt(receipt)
		mutated.DataHex = strPtr("c1")
		result := VerifyReceipt(mutated, rootOf(t, other))
		if result.Class != ClassUnknown || result.Reason != ReasonKeyChangedUnverifiable || result.Passed() {
			t.Fatalf("候选指纹不符应先得 unknown，不进入摘要重建，实际 %+v", result)
		}
	})
}

func TestD09LegacyAndUnsignedNeverPass(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	root := rootOf(t, primary)
	valid := signedReceipt(t, primary, baselineReceiptParams())

	cases := []struct {
		name   string
		mutate func(*Receipt)
		class  Class
		reason Reason
	}{
		{"missing_provenance_reads_legacy", func(r *Receipt) { r.Provenance = nil }, ClassUnsignedOrLegacy, ReasonLegacy},
		{"empty_provenance_reads_legacy", func(r *Receipt) { r.Provenance = strPtr("") }, ClassUnsignedOrLegacy, ReasonLegacy},
		{"legacy_even_with_valid_signature_fields", func(r *Receipt) { r.Provenance = strPtr("legacy") }, ClassUnsignedOrLegacy, ReasonLegacy},
		{"unsigned_self_report_even_with_valid_signature_fields", func(r *Receipt) { r.Provenance = strPtr("unsigned_self_report") }, ClassUnsignedOrLegacy, ReasonUnsignedSelfReport},
		{"unsupported_provenance_never_passes", func(r *Receipt) { r.Provenance = strPtr("signed") }, ClassInvalid, ReasonProvenanceUnsupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			receipt := cloneReceipt(valid)
			tc.mutate(&receipt)
			result := VerifyReceipt(receipt, root)
			if result.Passed() || result.Class != tc.class || result.Reason != tc.reason {
				t.Fatalf("期望 class=%s reason=%s 且不通过，实际 %+v", tc.class, tc.reason, result)
			}
			if result.Digest != "" || result.MatchedKeyFP != "" {
				t.Fatalf("未签名/历史回执不进入已签核验: %+v", result)
			}
		})
	}

	legacyBare := VerifyReceipt(Receipt{}, root)
	if legacyBare.Passed() || legacyBare.Class != ClassUnsignedOrLegacy || legacyBare.Reason != ReasonLegacy {
		t.Fatalf("缺省旧行必须报 legacy: %+v", legacyBare)
	}
	unsignedBare := VerifyReceipt(Receipt{Provenance: strPtr("unsigned_self_report")}, root)
	if unsignedBare.Passed() || unsignedBare.Class != ClassUnsignedOrLegacy || unsignedBare.Reason != ReasonUnsignedSelfReport {
		t.Fatalf("未签名自述必须报 unsigned，不得误报证据不全或通过: %+v", unsignedBare)
	}

	// L3 目击快照不能替代发送方签名信封。
	noEnvelope := cloneReceipt(valid)
	noEnvelope.SigAlg = nil
	noEnvelope.SigHex = nil
	noEnvelope.SignerKeyFP = nil
	noEnvelope.InboundWitnessJSON = strPtr(`{"authMode":"strict","authenticated":true,"peerID":"shell","claimedID":"shell","method":"report_result","workID":"work","callID":"call-0001","frameID":"f"}`)
	incomplete := VerifyReceipt(noEnvelope, root)
	if incomplete.Passed() || incomplete.Class != ClassEvidenceIncomplete || incomplete.Reason != ReasonEvidenceIncomplete {
		t.Fatalf("只有目击快照而缺签名信封应报证据不全且不通过: %+v", incomplete)
	}
	legacyWitness := Receipt{
		Provenance:         strPtr("legacy"),
		SigAlg:             strPtr(AlgEd25519),
		SigHex:             strPtr(*valid.SigHex),
		SignerKeyFP:        strPtr(primary.fp),
		InboundWitnessJSON: strPtr(`{"authMode":"strict","authenticated":true}`),
	}
	witnessResult := VerifyReceipt(legacyWitness, root)
	if witnessResult.Passed() || witnessResult.Class != ClassUnsignedOrLegacy {
		t.Fatalf("legacy 带目击快照/签名列仍不得通过: %+v", witnessResult)
	}
}

func TestD09TamperingAnySignedRawFieldSignatureOrFingerprintFails(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	other := newTestSigner(t, 0x40, "other")
	params := baselineReceiptParams()
	valid := signedReceipt(t, primary, params)
	root := rootOf(t, primary)
	parts, err := ComputeDigest(digestInputFor(params, primary.fp))
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := hex.EncodeToString(parts.Digest[:])
	assertPassed(t, VerifyReceipt(valid, root), wantDigest, primary.fp, "primary")

	rawFieldMutations := []struct {
		name   string
		mutate func(*Receipt)
	}{
		{"work", func(r *Receipt) { r.Work = strPtr("work-other") }},
		{"call_id", func(r *Receipt) { r.CallID = strPtr("call-0002") }},
		{"source_service", func(r *Receipt) { r.SourceService = strPtr("timer") }},
		{"report_id", func(r *Receipt) { r.ReportID = strPtr("report-0002") }},
		{"report_seq", func(r *Receipt) { r.ReportSeq = int64Ptr(2) }},
		{"remote_item_id", func(r *Receipt) { r.RemoteItemID = strPtr("item-2") }},
		{"raw_phase_case_change", func(r *Receipt) { r.RawPhase = strPtr("rejected") }},
		{"raw_phase_trim", func(r *Receipt) { r.RawPhase = strPtr("Rejected") }},
		{"final", func(r *Receipt) { r.Final = boolPtr(false) }},
		{"source_kind_role", func(r *Receipt) { r.SourceKind = strPtr(RoleWorkAgent) }},
		{"raw_text_sha256", func(r *Receipt) { r.RawTextSHA256 = strPtr(TextSHA256("different original text")) }},
		{"data_semantic_value", func(r *Receipt) { r.DataHex = strPtr("82a17a9202c3a161c40200ff") }},
		{"data_wire_reexpression_only", func(r *Receipt) { r.DataHex = strPtr("82a17a92cc01c3a161c40200ff") }},
		{"data_empty_blob", func(r *Receipt) { r.DataHex = strPtr("") }},
		{"data_msgpack_nil", func(r *Receipt) { r.DataHex = strPtr("c0") }},
	}
	for _, tc := range rawFieldMutations {
		t.Run("raw_"+tc.name, func(t *testing.T) {
			mutated := cloneReceipt(valid)
			tc.mutate(&mutated)
			result := VerifyReceipt(mutated, root)
			if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid {
				t.Fatalf("篡改 %s 必须 invalid 且不通过，实际 %+v", tc.name, result)
			}
			if result.MatchedKeyFP != primary.fp || result.Digest == "" || result.Digest == wantDigest {
				t.Fatalf("篡改 %s 应重建出不同摘要并验签失败: %+v", tc.name, result)
			}
		})
	}

	t.Run("fingerprint_changed_to_other", func(t *testing.T) {
		mutated := cloneReceipt(valid)
		mutated.SignerKeyFP = strPtr(other.fp)
		result := VerifyReceipt(mutated, root)
		if result.Passed() || result.Class != ClassUnknown || result.Reason != ReasonKeyChangedUnverifiable {
			t.Fatalf("改指纹指向不受信候选应 unknown 且不通过: %+v", result)
		}
		withOther, err := NewTrustRoot(
			CandidateKey{Label: "primary", PublicKey: primary.public},
			CandidateKey{Label: "other", PublicKey: other.public},
		)
		if err != nil {
			t.Fatal(err)
		}
		result = VerifyReceipt(mutated, withOther)
		if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid {
			t.Fatalf("改指纹指向另一把可信钥仍必须 invalid 且不通过: %+v", result)
		}
	})

	t.Run("signature_bit_flip", func(t *testing.T) {
		mutated := cloneReceipt(valid)
		sig, err := hexString(*mutated.SigHex)
		if err != nil {
			t.Fatal(err)
		}
		sig[len(sig)-1] ^= 0x80
		mutated.SigHex = strPtr(hex.EncodeToString(sig))
		result := VerifyReceipt(mutated, root)
		if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid {
			t.Fatalf("改签名必须 invalid 且不通过: %+v", result)
		}
	})

	t.Run("signature_missing_is_incomplete_not_invalid", func(t *testing.T) {
		mutated := cloneReceipt(valid)
		mutated.SigHex = nil
		result := VerifyReceipt(mutated, root)
		if result.Passed() || result.Class != ClassEvidenceIncomplete || result.Reason != ReasonEvidenceIncomplete {
			t.Fatalf("缺 sig 原始列应证据不全且不通过: %+v", result)
		}
	})

	t.Run("signature_empty_present_is_malformed", func(t *testing.T) {
		mutated := cloneReceipt(valid)
		mutated.SigHex = strPtr("")
		result := VerifyReceipt(mutated, root)
		if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonMalformedReceipt {
			t.Fatalf("空 sig 值不是缺列，应畸形 invalid: %+v", result)
		}
	})

	t.Run("witness_snapshot_is_not_signature_coverage", func(t *testing.T) {
		witness := `{"authMode":"strict","authenticated":true,"peerID":"shell","claimedID":"shell","method":"report_result"}`
		withWitness := cloneReceipt(valid)
		withWitness.InboundWitnessJSON = strPtr(witness)
		assertPassed(t, VerifyReceipt(withWitness, root), wantDigest, primary.fp, "primary")
		tampered := cloneReceipt(withWitness)
		tampered.Work = strPtr("work-other")
		result := VerifyReceipt(tampered, root)
		if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid {
			t.Fatalf("完整目击快照不能覆盖被改的发送方原文: %+v", result)
		}
	})
}

func TestD09TailBeyond8000RunesOffline(t *testing.T) {
	file, _ := loadFrozenVectors(t)
	primaryKey := frozenKeyByName(t, file, "primary")
	publicKey := mustHex(t, primaryKey.PublicKeyHex)
	root, err := NewTrustRoot(CandidateKey{Label: "primary", PublicKey: publicKey})
	if err != nil {
		t.Fatal(err)
	}
	vecA := frozenSignVectorByName(t, file, "text_tail_beyond_8000_A")
	vecB := frozenSignVectorByName(t, file, "text_tail_beyond_8000_B")
	hashA, hashB := TextSHA256(vecA.Raw.Text), TextSHA256(vecB.Raw.Text)
	if hashA == hashB {
		t.Fatalf("A/B 原始全文哈希应不同")
	}
	if len(vecA.Raw.Text) <= 8000 || string([]rune(vecA.Raw.Text)[:8000]) != string([]rune(vecB.Raw.Text)[:8000]) {
		t.Fatalf("A/B 样本应共享前 8000 rune 且总长更长")
	}
	receiptA := receiptFromFrozenSign(t, vecA)
	receiptB := receiptFromFrozenSign(t, vecB)
	assertPassed(t, VerifyReceipt(receiptA, root), vecA.Expected.Digest, primaryKey.Fingerprint, "primary")
	assertPassed(t, VerifyReceipt(receiptB, root), vecB.Expected.Digest, primaryKey.Fingerprint, "primary")

	// 显示文本的前 8000 rune 相同，但只改第 8000 rune 之后的尾字符也必须失败。
	swapped := cloneReceipt(receiptA)
	swapped.RawTextSHA256 = strPtr(hashB)
	result := VerifyReceipt(swapped, root)
	if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid {
		t.Fatalf("只改 8000 rune 后尾字符的 raw_text_sha256 必须 invalid: %+v", result)
	}
	if *receiptA.RawTextSHA256 == *swapped.RawTextSHA256 {
		t.Fatalf("尾部哈希应不同")
	}
}

func TestEvidenceIncompleteWhenRequiredColumnOrDataBlobAbsent(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	root := rootOf(t, primary)
	valid := signedReceipt(t, primary, baselineReceiptParams())
	cases := []struct {
		name   string
		field  string
		mutate func(*Receipt)
	}{
		{"work", "work", func(r *Receipt) { r.Work = nil }},
		{"call_id", "call_id", func(r *Receipt) { r.CallID = nil }},
		{"source_kind", "source_kind", func(r *Receipt) { r.SourceKind = nil }},
		{"source_service", "source_service", func(r *Receipt) { r.SourceService = nil }},
		{"report_id", "report_id", func(r *Receipt) { r.ReportID = nil }},
		{"report_seq", "report_seq", func(r *Receipt) { r.ReportSeq = nil }},
		{"remote_item_id", "remote_item_id", func(r *Receipt) { r.RemoteItemID = nil }},
		{"raw_phase", "raw_phase", func(r *Receipt) { r.RawPhase = nil }},
		{"final", "final", func(r *Receipt) { r.Final = nil }},
		{"raw_text_sha256", "raw_text_sha256", func(r *Receipt) { r.RawTextSHA256 = nil }},
		{"sig_alg", "sig_alg", func(r *Receipt) { r.SigAlg = nil }},
		{"sig_hex", "sig_hex", func(r *Receipt) { r.SigHex = nil }},
		{"signer_key_fp", "signer_key_fp", func(r *Receipt) { r.SignerKeyFP = nil }},
		{"data_hex", "data_hex", func(r *Receipt) { r.DataHex = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := cloneReceipt(valid)
			tc.mutate(&mutated)
			result := VerifyReceipt(mutated, root)
			if result.Passed() || result.Class != ClassEvidenceIncomplete || result.Reason != ReasonEvidenceIncomplete {
				t.Fatalf("缺 %s 应报证据不全且非通过，实际 %+v", tc.field, result)
			}
			if !reflect.DeepEqual(result.MissingFields, []string{tc.field}) {
				t.Fatalf("缺失列 = %v，期望 [%s]", result.MissingFields, tc.field)
			}
			if result.MatchedKeyFP != "" || result.Digest != "" {
				t.Fatalf("证据不全不得声称匹配或完成重建: %+v", result)
			}
		})
	}

	allMissing := VerifyReceipt(Receipt{Provenance: strPtr("signed_verified")}, root)
	wantMissing := []string{
		"work", "call_id", "source_kind", "source_service", "report_id", "report_seq",
		"remote_item_id", "raw_phase", "final", "raw_text_sha256", "sig_alg", "sig_hex",
		"signer_key_fp", "data_hex",
	}
	if allMissing.Class != ClassEvidenceIncomplete || !reflect.DeepEqual(allMissing.MissingFields, wantMissing) {
		t.Fatalf("全缺列清单不符: %+v", allMissing)
	}

	t.Run("data_null_in_json_is_incomplete", func(t *testing.T) {
		raw, err := json.Marshal(Export{Schema: ExportSchema, Receipts: []Receipt{valid}})
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]any
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		receiptObj := document["receipts"].([]any)[0].(map[string]any)
		delete(receiptObj, "data_hex")
		raw, err = json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		receipts, err := ParseExport(raw)
		if err != nil {
			t.Fatal(err)
		}
		result := VerifyReceipt(receipts[0], root)
		if result.Passed() || result.Class != ClassEvidenceIncomplete || result.Reason != ReasonEvidenceIncomplete || !reflect.DeepEqual(result.MissingFields, []string{"data_hex"}) {
			t.Fatalf("导出未带原始 Data BLOB 应报证据不全且非通过: %+v", result)
		}
		receiptObj["data_hex"] = nil
		raw, _ = json.Marshal(document)
		receipts, err = ParseExport(raw)
		if err != nil {
			t.Fatal(err)
		}
		result = VerifyReceipt(receipts[0], root)
		if result.Passed() || result.Class != ClassEvidenceIncomplete || result.Reason != ReasonEvidenceIncomplete {
			t.Fatalf("data_hex:null 应报证据不全且非通过: %+v", result)
		}
	})

	t.Run("empty_raw_phase_and_remote_item_id_are_present_values", func(t *testing.T) {
		params := baselineReceiptParams()
		params.RawPhase = ""
		params.RemoteItemID = ""
		receipt := signedReceipt(t, primary, params)
		parts, err := ComputeDigest(digestInputFor(params, primary.fp))
		if err != nil {
			t.Fatal(err)
		}
		wantDigest := hex.EncodeToString(parts.Digest[:])
		assertPassed(t, VerifyReceipt(receipt, root), wantDigest, primary.fp, "primary")
		for _, tc := range []struct {
			field string
			set   func(*Receipt)
		}{
			{"raw_phase", func(r *Receipt) { r.RawPhase = nil }},
			{"remote_item_id", func(r *Receipt) { r.RemoteItemID = nil }},
		} {
			mutated := cloneReceipt(receipt)
			tc.set(&mutated)
			result := VerifyReceipt(mutated, root)
			if result.Class != ClassEvidenceIncomplete || !reflect.DeepEqual(result.MissingFields, []string{tc.field}) {
				t.Fatalf("空值存在与缺列必须区分: %s -> %+v", tc.field, result)
			}
		}
	})

	t.Run("zero_length_data_blob_is_present_not_missing", func(t *testing.T) {
		params := baselineReceiptParams()
		params.Data = []byte{}
		receipt := signedReceipt(t, primary, params)
		if receipt.DataHex == nil || *receipt.DataHex != "" {
			t.Fatalf("零长度 Data BLOB 导出应保留空字符串证据: %v", receipt.DataHex)
		}
		parts, err := ComputeDigest(digestInputFor(params, primary.fp))
		if err != nil {
			t.Fatal(err)
		}
		assertPassed(t, VerifyReceipt(receipt, root), hex.EncodeToString(parts.Digest[:]), primary.fp, "primary")

		missing := cloneReceipt(receipt)
		missing.DataHex = nil
		result := VerifyReceipt(missing, root)
		if result.Passed() || result.Class != ClassEvidenceIncomplete || !reflect.DeepEqual(result.MissingFields, []string{"data_hex"}) {
			t.Fatalf("零长度 Data 存在但缺失列时必须证据不全: %+v", result)
		}

		// 同一签名配存在但非零的 Data 是完整证据下的验签失败，不是证据不全。
		wrongData := cloneReceipt(receipt)
		wrongData.DataHex = strPtr("00")
		result = VerifyReceipt(wrongData, root)
		if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid {
			t.Fatalf("存在但内容不匹配的 Data 应得 invalid: %+v", result)
		}

		// 基线非空 Data 改成存在但为零长度也是验签失败，不是缺证据。
		baselineEmpty := cloneReceipt(valid)
		baselineEmpty.DataHex = strPtr("")
		result = VerifyReceipt(baselineEmpty, root)
		if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonSignatureInvalid {
			t.Fatalf("基线 Data 改成空 BLOB 应得 invalid: %+v", result)
		}
	})

	t.Run("msgpack_nil_is_distinct_from_missing_data", func(t *testing.T) {
		file, _ := loadFrozenVectors(t)
		vec := frozenSignVectorByName(t, file, "data_msgpack_nil")
		receipt := receiptFromFrozenSign(t, vec)
		key := frozenKeyByName(t, file, "primary")
		vecRoot, err := NewTrustRoot(CandidateKey{Label: "primary", PublicKey: mustHex(t, key.PublicKeyHex)})
		if err != nil {
			t.Fatal(err)
		}
		assertPassed(t, VerifyReceipt(receipt, vecRoot), vec.Expected.Digest, key.Fingerprint, "primary")
		missing := cloneReceipt(receipt)
		missing.DataHex = nil
		result := VerifyReceipt(missing, vecRoot)
		if result.Passed() || result.Class != ClassEvidenceIncomplete || !reflect.DeepEqual(result.MissingFields, []string{"data_hex"}) {
			t.Fatalf("msgpack nil 向量抽掉 Data 列应证据不全: %+v", result)
		}
	})
}

func TestMalformedSignedVerifiedReceiptIsInvalid(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	other := newTestSigner(t, 0x40, "other")
	root := rootOf(t, primary)
	valid := signedReceipt(t, primary, baselineReceiptParams())
	validFP := primary.fp

	cases := []struct {
		name   string
		mutate func(*Receipt)
	}{
		{"sig_alg_empty_present", func(r *Receipt) { r.SigAlg = strPtr("") }},
		{"sig_alg_other", func(r *Receipt) { r.SigAlg = strPtr("EdDSA") }},
		{"sig_alg_case", func(r *Receipt) { r.SigAlg = strPtr("ED25519") }},
		{"fp_uppercase", func(r *Receipt) { r.SignerKeyFP = strPtr(strings.ToUpper(validFP)) }},
		{"fp_short", func(r *Receipt) { r.SignerKeyFP = strPtr(validFP[:63]) }},
		{"fp_long", func(r *Receipt) { r.SignerKeyFP = strPtr(validFP + "0") }},
		{"fp_non_hex", func(r *Receipt) { r.SignerKeyFP = strPtr(strings.Repeat("g", 64)) }},
		{"fp_empty_present", func(r *Receipt) { r.SignerKeyFP = strPtr("") }},
		{"raw_text_hash_empty_present", func(r *Receipt) { r.RawTextSHA256 = strPtr("") }},
		{"raw_text_hash_uppercase", func(r *Receipt) { r.RawTextSHA256 = strPtr(strings.ToUpper(*r.RawTextSHA256)) }},
		{"raw_text_hash_short", func(r *Receipt) { r.RawTextSHA256 = strPtr((*r.RawTextSHA256)[:63]) }},
		{"raw_text_hash_non_hex", func(r *Receipt) { r.RawTextSHA256 = strPtr(strings.Repeat("q", 64)) }},
		{"sig_hex_invalid", func(r *Receipt) { r.SigHex = strPtr("zz") }},
		{"sig_hex_odd", func(r *Receipt) { r.SigHex = strPtr("abc") }},
		{"sig_hex_63_bytes", func(r *Receipt) { r.SigHex = strPtr(strings.Repeat("ab", 63)) }},
		{"sig_hex_65_bytes", func(r *Receipt) { r.SigHex = strPtr(strings.Repeat("ab", 65)) }},
		{"sig_hex_empty_present", func(r *Receipt) { r.SigHex = strPtr("") }},
		{"source_kind_empty_present", func(r *Receipt) { r.SourceKind = strPtr("") }},
		{"source_kind_camel", func(r *Receipt) { r.SourceKind = strPtr("Owner_Tool") }},
		{"source_kind_from_kind", func(r *Receipt) { r.SourceKind = strPtr("from.kind") }},
		{"report_seq_zero", func(r *Receipt) { r.ReportSeq = int64Ptr(0) }},
		{"report_seq_negative", func(r *Receipt) { r.ReportSeq = int64Ptr(-1) }},
		{"report_seq_over_max_safe", func(r *Receipt) { r.ReportSeq = int64Ptr(MaxReportSeq + 1) }},
		{"report_seq_int64_max", func(r *Receipt) { r.ReportSeq = int64Ptr(1<<63 - 1) }},
		{"work_invalid_utf8", func(r *Receipt) { r.Work = strPtr("\xff") }},
		{"call_id_invalid_utf8", func(r *Receipt) { r.CallID = strPtr("\xff") }},
		{"source_service_invalid_utf8", func(r *Receipt) { r.SourceService = strPtr("\xff") }},
		{"report_id_invalid_utf8", func(r *Receipt) { r.ReportID = strPtr("\xff") }},
		{"remote_item_id_invalid_utf8", func(r *Receipt) { r.RemoteItemID = strPtr("\xff") }},
		{"raw_phase_invalid_utf8", func(r *Receipt) { r.RawPhase = strPtr("\xff") }},
		{"data_hex_invalid", func(r *Receipt) { r.DataHex = strPtr("zz") }},
		{"data_hex_odd", func(r *Receipt) { r.DataHex = strPtr("0") }},
		{"data_reserved_byte", func(r *Receipt) { r.DataHex = strPtr("c1") }},
		{"data_trailing_bytes", func(r *Receipt) { r.DataHex = strPtr("0102") }},
		{"data_truncated", func(r *Receipt) { r.DataHex = strPtr("a1") }},
		{"data_invalid_utf8_str", func(r *Receipt) { r.DataHex = strPtr("a1ff") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := cloneReceipt(valid)
			tc.mutate(&mutated)
			result := VerifyReceipt(mutated, root)
			if result.Passed() || result.Class != ClassInvalid || result.Reason != ReasonMalformedReceipt {
				t.Fatalf("畸形 signed_verified 回执应 invalid/malformed_receipt，实际 %+v", result)
			}
			if len(result.MissingFields) != 0 {
				t.Fatalf("存在但畸形的列不是缺列: %+v", result)
			}
		})
	}

	// 形状畸形先于候选钥选择，不得被误报为 key_changed unknown。
	badShape := cloneReceipt(valid)
	badShape.SigAlg = strPtr("EdDSA")
	result := VerifyReceipt(badShape, rootOf(t, other))
	if result.Class != ClassInvalid || result.Reason != ReasonMalformedReceipt {
		t.Fatalf("畸形信封不得因候选不匹配改判 unknown: %+v", result)
	}

	// 缺证据先于候选钥选择：缺 Data 时无论有无相符钥都是证据不全。
	missingData := cloneReceipt(valid)
	missingData.DataHex = nil
	result = VerifyReceipt(missingData, rootOf(t, other))
	if result.Class != ClassEvidenceIncomplete || result.Reason != ReasonEvidenceIncomplete {
		t.Fatalf("缺 Data 时应先报证据不全: %+v", result)
	}
}

func TestVerifyAllAndPassedConvenience(t *testing.T) {
	primary := newTestSigner(t, 0x00, "primary")
	root := rootOf(t, primary)
	valid := signedReceipt(t, primary, baselineReceiptParams())
	legacy := Receipt{Work: strPtr("w"), ReportID: strPtr("r"), Provenance: strPtr("legacy")}
	results := VerifyAll([]Receipt{valid, legacy}, root)
	if len(results) != 2 {
		t.Fatalf("VerifyAll 数量 = %d", len(results))
	}
	if !results[0].Passed() || results[0].Work != " work-原样 " || results[0].ReportID != "report-0001" || results[0].SourceService != "shell" {
		t.Fatalf("通过结果标识不符: %+v", results[0])
	}
	if results[1].Passed() || results[1].Class != ClassUnsignedOrLegacy || results[1].Reason != ReasonLegacy || results[1].Work != "w" || results[1].ReportID != "r" {
		t.Fatalf("legacy 结果不符: %+v", results[1])
	}
}
