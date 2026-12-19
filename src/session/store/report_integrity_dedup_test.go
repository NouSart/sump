package store

// 批 B S-01～S-09 / §4.4 两层去重的存储层直测（A16 / A17 / C-3）。
// 这些用例只证明存储契约：落库组合、完整身份比较、第一层不早退、冲突零写入。
// 密码学验签与入站授权归生产准入层，不在这里冒充入站安全测试。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol/reportsig"
)

func b3Seed(n byte) []byte {
	return bytes.Repeat([]byte{n}, ed25519.SeedSize)
}

func b3WitnessJSON(t *testing.T, w InboundWitness) string {
	t.Helper()
	raw, err := json.Marshal(w)
	if err != nil {
		t.Fatalf("编码目击快照: %v", err)
	}
	return string(raw)
}

func b3CloneInput(in V2RecordInput) V2RecordInput {
	out := in
	if in.Report != nil {
		r := *in.Report
		r.Sig = append([]byte(nil), in.Report.Sig...)
		r.Data = append([]byte(nil), in.Report.Data...)
		out.Report = &r
	}
	return out
}

// b3Resign 用给定正文和私钥种子重签当前 Report 字段，保证变异后的 strict 输入仍是良形组合。
func b3Resign(t *testing.T, in V2RecordInput, fullText string, seedByte byte) V2RecordInput {
	t.Helper()
	r := in.Report
	raw := reportsig.RawFields{
		Work: in.WorkID, CallID: r.CallID, SourceService: r.SourceService, ReportID: r.ReportID,
		ReportSeq: r.ReportSeq, RemoteItemID: r.RawItemID, RawPhase: r.RawPhase,
		Final: r.Final, Text: fullText, Data: r.Data,
	}
	env, err := reportsig.Sign(raw, r.SourceKind, b3Seed(seedByte))
	if err != nil {
		t.Fatalf("重签补报: %v", err)
	}
	r.SigAlg = env.SigAlg
	r.Sig = append([]byte(nil), env.Sig...)
	r.SignerKeyFP = env.SignerKeyFP
	return in
}

func b3SignedInput(t *testing.T, work, callID, source, reportID string, seq int64, rawPhase, phase string, final bool, content, fullText, rawItem string, data []byte) V2RecordInput {
	t.Helper()
	witness := InboundWitness{
		AuthMode: InboundAuthModeStrict, Authenticated: true, PeerID: source, ClaimedID: source,
		Method: InboundMethodReportResult, FrameID: "frame-1", WorkID: work, CallID: callID,
	}
	in := V2RecordInput{
		ConversationID: "c1", Role: "tool", Kind: "tool_result", Content: content,
		Meta: `{"tool":"` + source + `"}`, TaskID: "", WorkID: work, Visibility: "work",
		ClientItemID: "report:" + source + ":" + reportID, PayloadHash: recHashA,
		Report: &V2ReportInput{
			SourceService: source, ReportID: reportID, ReportSeq: seq, CallID: callID,
			Phase: phase, Final: final, Data: append([]byte(nil), data...),
			RemoteItemID: strings.TrimSpace(rawItem),
			Provenance:   ProvenanceSignedVerified, SourceKind: SourceKindOwnerTool,
			RawPhase: rawPhase, RawItemID: rawItem, RawTextSHA256: reportsig.TextSHA256(fullText),
			InboundWitnessJSON: b3WitnessJSON(t, witness),
		},
	}
	return b3Resign(t, in, fullText, 7)
}

func b3UnsignedInput(t *testing.T, work, callID, source, reportID string, seq int64, rawPhase, phase string, final bool, content, fullText, rawItem string, data []byte) V2RecordInput {
	t.Helper()
	witness := InboundWitness{
		AuthMode: InboundAuthModeOff, Authenticated: false, PeerID: "", ClaimedID: source,
		Method: InboundMethodReportResult, FrameID: "frame-off-1", WorkID: work, CallID: callID,
	}
	return V2RecordInput{
		ConversationID: "c1", Role: "tool", Kind: "tool_result", Content: content,
		Meta: `{"tool":"` + source + `"}`, TaskID: "", WorkID: work, Visibility: "work",
		ClientItemID: "report:" + source + ":" + reportID, PayloadHash: recHashA,
		Report: &V2ReportInput{
			SourceService: source, ReportID: reportID, ReportSeq: seq, CallID: callID,
			Phase: phase, Final: final, Data: append([]byte(nil), data...),
			RemoteItemID: strings.TrimSpace(rawItem),
			Provenance:   ProvenanceUnsignedSelfReport, SourceKind: SourceKindOwnerTool,
			RawPhase: rawPhase, RawItemID: rawItem, RawTextSHA256: reportsig.TextSHA256(fullText),
			InboundWitnessJSON: b3WitnessJSON(t, witness),
		},
	}
}

func TestA16SignedReportColumnsAndExactReplay(t *testing.T) {
	st := openTemp(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")
	callID := createV2Call(t, st, "w1", "shell")

	content := strings.Repeat("a", 8000)
	fullText := content + "X"
	data := []byte{0x81, 0xa1, 'z', 0x01}
	in := b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)

	first, err := st.RecordV2Atomic(ctx, in)
	if err != nil {
		t.Fatalf("首次 signed 补报入账失败: %v", err)
	}
	if first.Deduped || first.ItemID == "" || first.Seq != 1 {
		t.Fatalf("首次入账应返回新回执: %+v", first)
	}
	got, found, err := st.GetReportReceipt(ctx, "w1", "shell", "r1")
	if err != nil || !found {
		t.Fatalf("读回 signed 回执: found=%v err=%v", found, err)
	}
	if got.Provenance != ProvenanceSignedVerified || got.Class() != ProvenanceSignedVerified || !got.IsSignedVerified() {
		t.Fatalf("signed 回执档位不对: provenance=%q class=%q", got.Provenance, got.Class())
	}
	if got.SourceKind != SourceKindOwnerTool || got.RawPhase != " Done " || got.RemoteItemID != " item-raw " {
		t.Fatalf("原始字段未精确保存: source_kind=%q raw_phase=%q remote_item_id=%q", got.SourceKind, got.RawPhase, got.RemoteItemID)
	}
	if got.RawTextSHA256 != reportsig.TextSHA256(fullText) {
		t.Fatalf("raw_text_sha256 = %q，期望原始全文哈希 %q", got.RawTextSHA256, reportsig.TextSHA256(fullText))
	}
	if got.Phase != "done" || !got.Final || got.CallID != callID || got.ReportSeq != 1 {
		t.Fatalf("原有加工/账本列语义被改动: phase=%q final=%v call=%q seq=%d", got.Phase, got.Final, got.CallID, got.ReportSeq)
	}
	if got.SigAlg != SigAlgEd25519 || !bytes.Equal(got.Sig, in.Report.Sig) || got.SignerKeyFP != in.Report.SignerKeyFP {
		t.Fatalf("签名列未原样落库: alg=%q siglen=%d fp=%q", got.SigAlg, len(got.Sig), got.SignerKeyFP)
	}
	if got.InboundWitnessJSON != in.Report.InboundWitnessJSON {
		t.Fatalf("目击快照未原样落库: %q", got.InboundWitnessJSON)
	}
	if !bytes.Equal(got.Data, data) {
		t.Fatalf("原始 Data BLOB 未原样落库: %x", got.Data)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM messages`); n != 1 {
		t.Fatalf("messages = %d，期望 1", n)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM store_receipts`); n != 1 {
		t.Fatalf("store_receipts = %d，期望 1", n)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts`); n != 1 {
		t.Fatalf("report_receipts = %d，期望 1", n)
	}
	if remote := callRemote(t, st, callID); remote != "item-raw" {
		t.Fatalf("calls 账本仍按原语义回填 trim 后的句柄，实际 %q", remote)
	}

	before := snapshotWholeStore(t, st)
	again, err := st.RecordV2Atomic(ctx, in)
	if err != nil {
		t.Fatalf("同键同完整身份重放不应失败: %v", err)
	}
	if !again.Deduped || again.ItemID != first.ItemID || again.Seq != first.Seq {
		t.Fatalf("完整重放应回原回执: first=%+v again=%+v", first, again)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("完整重放改写了库:\nbefore=%s\nafter=%s", before, after)
	}

	// 换 client_item_id 仍是同一次补报：由补报层完整身份判定重放，不新增第一层别名行。
	alias := b3CloneInput(in)
	alias.ClientItemID = "report:shell:r1:alias"
	replayed, err := st.RecordV2Atomic(ctx, alias)
	if err != nil || !replayed.Deduped || replayed.ItemID != first.ItemID {
		t.Fatalf("换 client_item_id 的完整身份重放应回原回执: %+v err=%v", replayed, err)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("换 client_item_id 重放不应写任何行（含第一层别名）:\nbefore=%s\nafter=%s", before, after)
	}
}

func TestA16SignedReportIdentityConflictMatrix(t *testing.T) {
	st := openTemp(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")
	callID := createV2Call(t, st, "w1", "shell")
	otherCall := createV2Call(t, st, "w1", "shell")

	content := strings.Repeat("a", 8000)
	fullText := content + "X"
	data := []byte{0x01}
	base := b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
	first, err := st.RecordV2Atomic(ctx, base)
	if err != nil {
		t.Fatalf("基线 signed 补报入账失败: %v", err)
	}
	original, _, err := st.GetReportReceipt(ctx, "w1", "shell", "r1")
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotWholeStore(t, st)

	cases := []struct {
		name   string
		mutate func(t *testing.T, in V2RecordInput) V2RecordInput
	}{
		{"raw_text_tail_resigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			tail := content + "Y"
			in.Report.RawTextSHA256 = reportsig.TextSHA256(tail)
			return b3Resign(t, in, tail, 7)
		}},
		{"raw_text_sha256_only", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.RawTextSHA256 = strings.Repeat("b", 64)
			return in
		}},
		{"data_raw_bytes_resigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.Data = []byte{0xcc, 0x01}
			return b3Resign(t, in, fullText, 7)
		}},
		{"raw_phase_resigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.RawPhase = "done"
			return b3Resign(t, in, fullText, 7)
		}},
		{"remote_item_id_raw_resigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.RawItemID = "item-raw"
			in.Report.RemoteItemID = "item-raw"
			return b3Resign(t, in, fullText, 7)
		}},
		{"source_kind_resigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.SourceKind = SourceKindWorkAgent
			return b3Resign(t, in, fullText, 7)
		}},
		{"provenance_downgraded_unsigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			return b3UnsignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
		}},
		{"other_key_resigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			return b3Resign(t, in, fullText, 9)
		}},
		{"sig_bytes_only", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.Sig = bytes.Repeat([]byte{0x5a}, ed25519.SignatureSize)
			return in
		}},
		{"signer_key_fp_only", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.SignerKeyFP = strings.Repeat("f", 64)
			return in
		}},
		{"call_id_resigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.CallID = otherCall
			w := InboundWitness{
				AuthMode: InboundAuthModeStrict, Authenticated: true, PeerID: "shell", ClaimedID: "shell",
				Method: InboundMethodReportResult, FrameID: "frame-1", WorkID: "w1", CallID: otherCall,
			}
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, w)
			return b3Resign(t, in, fullText, 7)
		}},
		{"report_seq_resigned", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.ReportSeq = 2
			return b3Resign(t, in, fullText, 7)
		}},
		{"payload_hash_only", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.PayloadHash = recHashB
			return in
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate(t, b3CloneInput(base))
			res, err := st.RecordV2Atomic(ctx, mutated)
			if !errors.Is(err, ErrPayloadConflict) {
				t.Fatalf("应回 ErrPayloadConflict，实际 res=%+v err=%v", res, err)
			}
			if after := snapshotWholeStore(t, st); after != before {
				t.Fatalf("冲突必须零写入:\nbefore=%s\nafter=%s", before, after)
			}
			got, found, err := st.GetReportReceipt(ctx, "w1", "shell", "r1")
			if err != nil || !found || got.Provenance != ProvenanceSignedVerified || !bytes.Equal(got.Sig, original.Sig) {
				t.Fatalf("原回执被改写: found=%v err=%v provenance=%q", found, err, got.Provenance)
			}
		})
	}
	if _, err := st.RecordV2Atomic(ctx, base); err != nil {
		t.Fatalf("矩阵后原样重放仍应成功: %v", err)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("矩阵后原样重放不应改写库")
	}
	_ = first
}

func TestA16FirstLayerDoesNotShortCircuitReport(t *testing.T) {
	ctx := context.Background()
	content := strings.Repeat("a", 8000)
	fullText := content + "X"
	data := []byte{0x01}

	t.Run("alias_without_report_receipt_conflicts", func(t *testing.T) {
		for _, signed := range []bool{true, false} {
			name := "unsigned"
			if signed {
				name = "signed"
			}
			t.Run(name, func(t *testing.T) {
				st := openTemp(t)
				ensureCallsWork(t, st, "w1", "alice")
				callID := createV2Call(t, st, "w1", "shell")
				ordinary := V2RecordInput{
					ConversationID: "c1", Role: "tool", Kind: "tool_result", Content: "普通 store 先占位",
					WorkID: "w1", Visibility: "work", ClientItemID: "report:shell:r1", PayloadHash: recHashA,
				}
				if _, err := st.RecordV2Atomic(ctx, ordinary); err != nil {
					t.Fatal(err)
				}
				var report V2RecordInput
				if signed {
					report = b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
				} else {
					report = b3UnsignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
				}
				before := snapshotWholeStore(t, st)
				res, err := st.RecordV2Atomic(ctx, report)
				if !errors.Is(err, ErrPayloadConflict) {
					t.Fatalf("第一层有非空 item 而补报层无同键回执应 conflict，实际 res=%+v err=%v", res, err)
				}
				if after := snapshotWholeStore(t, st); after != before {
					t.Fatalf("不得凭第一层返回 Deduped 或回填他行:\nbefore=%s\nafter=%s", before, after)
				}
				if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
					t.Fatalf("冲突不应写补报回执，实际 %d 行", n)
				}
			})
		}
	})

	t.Run("two_tables_item_mismatch_conflicts", func(t *testing.T) {
		st := openTemp(t)
		ensureCallsWork(t, st, "w1", "alice")
		callID := createV2Call(t, st, "w1", "shell")
		report := b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
		report.ClientItemID = ""
		first, err := st.RecordV2Atomic(ctx, report)
		if err != nil {
			t.Fatal(err)
		}
		ordinary := V2RecordInput{
			ConversationID: "c1", Role: "tool", Kind: "tool_result", Content: "另一条消息",
			WorkID: "w1", Visibility: "work", ClientItemID: "report:shell:r1", PayloadHash: recHashA,
		}
		other, err := st.RecordV2Atomic(ctx, ordinary)
		if err != nil {
			t.Fatal(err)
		}
		if other.ItemID == first.ItemID {
			t.Fatal("夹具应让两表指向不同消息")
		}
		before := snapshotWholeStore(t, st)
		replay := b3CloneInput(report)
		replay.ClientItemID = "report:shell:r1"
		res, err := st.RecordV2Atomic(ctx, replay)
		if !errors.Is(err, ErrPayloadConflict) {
			t.Fatalf("两表 item 不一致应 conflict，实际 res=%+v err=%v", res, err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("两表不一致的拒绝必须零写入")
		}
	})

	t.Run("placeholder_filled_when_report_identity_matches", func(t *testing.T) {
		st := openTemp(t)
		ensureCallsWork(t, st, "w1", "alice")
		callID := createV2Call(t, st, "w1", "shell")
		report := b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
		report.ClientItemID = ""
		first, err := st.RecordV2Atomic(ctx, report)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(`INSERT INTO store_receipts(work, client_item_id, payload_hash, item_id, created_at)
			VALUES('w1','report:shell:r1',?,'','2026-01-01T00:00:00Z')`, recHashA); err != nil {
			t.Fatal(err)
		}
		replay := b3CloneInput(report)
		replay.ClientItemID = "report:shell:r1"
		res, err := st.RecordV2Atomic(ctx, replay)
		if err != nil {
			t.Fatalf("占位空 + 补报层完整身份一致应成功重放: %v", err)
		}
		if !res.Deduped || res.ItemID != first.ItemID || res.Seq != first.Seq {
			t.Fatalf("应回补报层原回执: first=%+v res=%+v", first, res)
		}
		var storeItem, reportItem string
		if err := st.db.QueryRow(`SELECT item_id FROM store_receipts WHERE work='w1' AND client_item_id='report:shell:r1'`).Scan(&storeItem); err != nil {
			t.Fatal(err)
		}
		if err := st.db.QueryRow(`SELECT item_id FROM report_receipts WHERE work='w1' AND source_service='shell' AND report_id='r1'`).Scan(&reportItem); err != nil {
			t.Fatal(err)
		}
		if storeItem != first.ItemID || reportItem != first.ItemID {
			t.Fatalf("两表应指向同一行: store=%q report=%q item=%q", storeItem, reportItem, first.ItemID)
		}
		if n := countTable(t, st, `SELECT COUNT(*) FROM messages`); n != 1 {
			t.Fatalf("重放不应新增消息，实际 %d", n)
		}
		if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts`); n != 1 {
			t.Fatalf("重放不应新增或改写补报回执，实际 %d", n)
		}
	})

	t.Run("placeholder_with_different_identity_conflicts", func(t *testing.T) {
		st := openTemp(t)
		ensureCallsWork(t, st, "w1", "alice")
		callID := createV2Call(t, st, "w1", "shell")
		report := b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
		report.ClientItemID = ""
		if _, err := st.RecordV2Atomic(ctx, report); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(`INSERT INTO store_receipts(work, client_item_id, payload_hash, item_id, created_at)
			VALUES('w1','report:shell:r1',?,'','2026-01-01T00:00:00Z')`, recHashA); err != nil {
			t.Fatal(err)
		}
		before := snapshotWholeStore(t, st)
		replay := b3CloneInput(report)
		replay.ClientItemID = "report:shell:r1"
		replay.Report.RawPhase = "done"
		replay = b3Resign(t, replay, fullText, 7)
		res, err := st.RecordV2Atomic(ctx, replay)
		if !errors.Is(err, ErrPayloadConflict) {
			t.Fatalf("占位行 + 不同完整身份应 conflict，实际 res=%+v err=%v", res, err)
		}
		if after := snapshotWholeStore(t, st); after != before {
			t.Fatalf("冲突不得回填占位行")
		}
	})

	t.Run("placeholder_without_report_receipt_is_backfilled", func(t *testing.T) {
		st := openTemp(t)
		ensureCallsWork(t, st, "w1", "alice")
		callID := createV2Call(t, st, "w1", "shell")
		if _, err := st.db.Exec(`INSERT INTO store_receipts(work, client_item_id, payload_hash, item_id, created_at)
			VALUES('w1','report:shell:r1',?,'','2026-01-01T00:00:00Z')`, recHashA); err != nil {
			t.Fatal(err)
		}
		report := b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
		res, err := st.RecordV2Atomic(ctx, report)
		if err != nil {
			t.Fatalf("占位空 + 补报层无同键应按新补报落库: %v", err)
		}
		if res.Deduped {
			t.Fatal("占位空且补报层无同键不应判重放")
		}
		var storeItem string
		if err := st.db.QueryRow(`SELECT item_id FROM store_receipts WHERE work='w1' AND client_item_id='report:shell:r1'`).Scan(&storeItem); err != nil {
			t.Fatal(err)
		}
		if storeItem != res.ItemID {
			t.Fatalf("占位行应回填为本次新消息 %q，实际 %q", res.ItemID, storeItem)
		}
		if n := countTable(t, st, `SELECT COUNT(*) FROM store_receipts`); n != 1 {
			t.Fatalf("回填不应新增第一层回执行，实际 %d", n)
		}
	})
}

func TestA17UnsignedReportColumnsAndFullIdentityDedup(t *testing.T) {
	st := openTemp(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")
	callID := createV2Call(t, st, "w1", "shell")
	otherCall := createV2Call(t, st, "w1", "shell")

	content := strings.Repeat("u", 8000)
	fullText := content + "Z"
	data := []byte{0x01}
	base := b3UnsignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-u ", data)
	first, err := st.RecordV2Atomic(ctx, base)
	if err != nil {
		t.Fatalf("首次 unsigned 补报入账失败: %v", err)
	}
	if first.Deduped || first.ItemID == "" {
		t.Fatalf("首次 unsigned 入账应返回新回执: %+v", first)
	}
	got, found, err := st.GetReportReceipt(ctx, "w1", "shell", "r1")
	if err != nil || !found {
		t.Fatalf("读回 unsigned 回执: found=%v err=%v", found, err)
	}
	if got.Provenance != ProvenanceUnsignedSelfReport || got.Class() != ProvenanceUnsignedSelfReport || got.IsSignedVerified() {
		t.Fatalf("off 低档档位不对: provenance=%q class=%q", got.Provenance, got.Class())
	}
	if got.SourceKind != SourceKindOwnerTool || got.RawPhase != " Done " || got.RemoteItemID != " item-u " || got.RawTextSHA256 != reportsig.TextSHA256(fullText) {
		t.Fatalf("off 原始值未精确落库: source_kind=%q raw_phase=%q remote=%q raw_text=%q", got.SourceKind, got.RawPhase, got.RemoteItemID, got.RawTextSHA256)
	}
	if got.SigAlg != "" || len(got.Sig) != 0 || got.SignerKeyFP != "" {
		t.Fatalf("unsigned 签名字段必须为空/NULL: alg=%q siglen=%d fp=%q", got.SigAlg, len(got.Sig), got.SignerKeyFP)
	}
	if got.InboundWitnessJSON != base.Report.InboundWitnessJSON || got.Phase != "done" || !got.Final {
		t.Fatalf("目击快照或加工列不对: witness=%q phase=%q final=%v", got.InboundWitnessJSON, got.Phase, got.Final)
	}
	if !bytes.Equal(got.Data, data) {
		t.Fatalf("原始 Data 未原样落库: %x", got.Data)
	}
	var sigIsNull int
	if err := st.db.QueryRow(`SELECT sig IS NULL FROM report_receipts WHERE work='w1' AND source_service='shell' AND report_id='r1'`).Scan(&sigIsNull); err != nil {
		t.Fatal(err)
	}
	if sigIsNull != 1 {
		t.Fatalf("unsigned 的 sig 应为 NULL，IS NULL=%d", sigIsNull)
	}

	before := snapshotWholeStore(t, st)
	replay, err := st.RecordV2Atomic(ctx, base)
	if err != nil || !replay.Deduped || replay.ItemID != first.ItemID || replay.Seq != first.Seq {
		t.Fatalf("unsigned 完整身份重放应回原回执: %+v err=%v", replay, err)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("unsigned 完整重放不得写盘")
	}

	cases := []struct {
		name   string
		mutate func(t *testing.T, in V2RecordInput) V2RecordInput
	}{
		{"raw_text_tail", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.RawTextSHA256 = reportsig.TextSHA256(content + "W")
			return in
		}},
		{"data_raw_bytes", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.Data = []byte{0xcc, 0x01}
			return in
		}},
		{"raw_phase_original_value", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.RawPhase = "  done "
			return in
		}},
		{"remote_item_id_original_value", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.RawItemID = "item-u"
			in.Report.RemoteItemID = "item-u"
			return in
		}},
		{"source_kind", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.SourceKind = SourceKindWorkAgent
			return in
		}},
		{"provenance_upgraded_signed", func(t *testing.T, in V2RecordInput) V2RecordInput {
			return b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-u ", data)
		}},
		{"payload_hash", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.PayloadHash = recHashB
			return in
		}},
		{"call_id", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.CallID = otherCall
			w := InboundWitness{
				AuthMode: InboundAuthModeOff, Authenticated: false, PeerID: "", ClaimedID: "shell",
				Method: InboundMethodReportResult, FrameID: "frame-off-1", WorkID: "w1", CallID: otherCall,
			}
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, w)
			return in
		}},
		{"report_seq", func(t *testing.T, in V2RecordInput) V2RecordInput {
			in.Report.ReportSeq = 2
			return in
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate(t, b3CloneInput(base))
			res, err := st.RecordV2Atomic(ctx, mutated)
			if !errors.Is(err, ErrPayloadConflict) {
				t.Fatalf("应回 ErrPayloadConflict，实际 res=%+v err=%v", res, err)
			}
			if after := snapshotWholeStore(t, st); after != before {
				t.Fatalf("冲突必须零写入且不得把低档改高档:\nbefore=%s\nafter=%s", before, after)
			}
			still, found, err := st.GetReportReceipt(ctx, "w1", "shell", "r1")
			if err != nil || !found || still.Provenance != ProvenanceUnsignedSelfReport || still.IsSignedVerified() {
				t.Fatalf("原 unsigned 回执被改写: found=%v err=%v provenance=%q", found, err, still.Provenance)
			}
		})
	}
}

func TestReportIntegritySignedShapeRejected(t *testing.T) {
	st := openTemp(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")
	callID := createV2Call(t, st, "w1", "shell")
	content := "补报正文"
	fullText := content
	data := []byte{0x01}
	baseSigned := b3SignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
	baseUnsigned := b3UnsignedInput(t, "w1", callID, "shell", "r1", 1, " Done ", "done", true, content, fullText, " item-raw ", data)
	before := snapshotWholeStore(t, st)

	cases := []struct {
		name string
		in   V2RecordInput
	}{
		{"signed_missing_alg", func() V2RecordInput { in := b3CloneInput(baseSigned); in.Report.SigAlg = ""; return in }()},
		{"signed_wrong_alg", func() V2RecordInput { in := b3CloneInput(baseSigned); in.Report.SigAlg = "rsa"; return in }()},
		{"signed_short_sig", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.Sig = in.Report.Sig[:63]
			return in
		}()},
		{"signed_missing_sig", func() V2RecordInput { in := b3CloneInput(baseSigned); in.Report.Sig = nil; return in }()},
		{"signed_short_fp", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.SignerKeyFP = in.Report.SignerKeyFP[:63]
			return in
		}()},
		{"signed_uppercase_fp", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.SignerKeyFP = strings.ToUpper(in.Report.SignerKeyFP)
			return in
		}()},
		{"signed_invalid_raw_text_hash", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.RawTextSHA256 = strings.ToUpper(in.Report.RawTextSHA256)
			return in
		}()},
		{"signed_missing_source_kind", func() V2RecordInput { in := b3CloneInput(baseSigned); in.Report.SourceKind = ""; return in }()},
		{"signed_bad_source_kind", func() V2RecordInput { in := b3CloneInput(baseSigned); in.Report.SourceKind = "other"; return in }()},
		{"signed_empty_raw_phase", func() V2RecordInput { in := b3CloneInput(baseSigned); in.Report.RawPhase = ""; return in }()},
		{"signed_missing_witness", func() V2RecordInput { in := b3CloneInput(baseSigned); in.Report.InboundWitnessJSON = ""; return in }()},
		{"signed_malformed_witness", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.InboundWitnessJSON = "{"
			return in
		}()},
		{"signed_witness_off", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, InboundWitness{AuthMode: InboundAuthModeOff, Authenticated: false, ClaimedID: "shell", Method: InboundMethodReportResult, FrameID: "f", WorkID: "w1", CallID: callID})
			return in
		}()},
		{"signed_witness_unauthenticated", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, InboundWitness{AuthMode: InboundAuthModeStrict, Authenticated: false, PeerID: "shell", ClaimedID: "shell", Method: InboundMethodReportResult, FrameID: "f", WorkID: "w1", CallID: callID})
			return in
		}()},
		{"signed_witness_peer_mismatch", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, InboundWitness{AuthMode: InboundAuthModeStrict, Authenticated: true, PeerID: "timer", ClaimedID: "shell", Method: InboundMethodReportResult, FrameID: "f", WorkID: "w1", CallID: callID})
			return in
		}()},
		{"signed_witness_work_mismatch", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, InboundWitness{AuthMode: InboundAuthModeStrict, Authenticated: true, PeerID: "shell", ClaimedID: "shell", Method: InboundMethodReportResult, FrameID: "f", WorkID: "w2", CallID: callID})
			return in
		}()},
		{"signed_witness_call_mismatch", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, InboundWitness{AuthMode: InboundAuthModeStrict, Authenticated: true, PeerID: "shell", ClaimedID: "shell", Method: InboundMethodReportResult, FrameID: "f", WorkID: "w1", CallID: "other-call"})
			return in
		}()},
		{"signed_witness_bad_method", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, InboundWitness{AuthMode: InboundAuthModeStrict, Authenticated: true, PeerID: "shell", ClaimedID: "shell", Method: "work_open", FrameID: "f", WorkID: "w1", CallID: callID})
			return in
		}()},
		{"signed_witness_missing_frame", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, InboundWitness{AuthMode: InboundAuthModeStrict, Authenticated: true, PeerID: "shell", ClaimedID: "shell", Method: InboundMethodReportResult, FrameID: "", WorkID: "w1", CallID: callID})
			return in
		}()},
		{"unsigned_with_alg", func() V2RecordInput { in := b3CloneInput(baseUnsigned); in.Report.SigAlg = SigAlgEd25519; return in }()},
		{"unsigned_with_sig", func() V2RecordInput {
			in := b3CloneInput(baseUnsigned)
			in.Report.Sig = bytes.Repeat([]byte{1}, 64)
			return in
		}()},
		{"unsigned_with_fp", func() V2RecordInput {
			in := b3CloneInput(baseUnsigned)
			in.Report.SignerKeyFP = strings.Repeat("a", 64)
			return in
		}()},
		{"explicit_legacy", func() V2RecordInput {
			in := b3CloneInput(baseUnsigned)
			in.Report.Provenance = ProvenanceLegacy
			return in
		}()},
		{"unknown_provenance", func() V2RecordInput { in := b3CloneInput(baseUnsigned); in.Report.Provenance = "bogus"; return in }()},
		{"omitted_provenance_with_sig", func() V2RecordInput {
			in := b3CloneInput(baseSigned)
			in.Report.Provenance = ""
			return in
		}()},
		{"unsigned_missing_source_kind", func() V2RecordInput { in := b3CloneInput(baseUnsigned); in.Report.SourceKind = ""; return in }()},
		{"unsigned_missing_raw_phase", func() V2RecordInput { in := b3CloneInput(baseUnsigned); in.Report.RawPhase = ""; return in }()},
		{"unsigned_empty_raw_text_hash", func() V2RecordInput { in := b3CloneInput(baseUnsigned); in.Report.RawTextSHA256 = ""; return in }()},
		{"unsigned_witness_strict", func() V2RecordInput {
			in := b3CloneInput(baseUnsigned)
			in.Report.InboundWitnessJSON = b3WitnessJSON(t, InboundWitness{AuthMode: InboundAuthModeStrict, Authenticated: true, PeerID: "shell", ClaimedID: "shell", Method: InboundMethodReportResult, FrameID: "f", WorkID: "w1", CallID: callID})
			return in
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := st.RecordV2Atomic(ctx, tc.in)
			if err == nil {
				t.Fatalf("显式不一致组合必须拒绝，实际 res=%+v", res)
			}
			if after := snapshotWholeStore(t, st); after != before {
				t.Fatalf("拒绝必须零写入:\nbefore=%s\nafter=%s", before, after)
			}
		})
	}
}

func TestReportIntegrityDirectStoreDefaultsLowTier(t *testing.T) {
	st := openTemp(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")
	callID := createV2Call(t, st, "w1", "shell")

	in := recReport("k-old", recHashA, "shell", "r-old", callID, "accepted", 1, false)
	in.Report.RemoteItemID = " owner-item-1 "
	in.Content = "旧直调正文"
	res, err := st.RecordV2Atomic(ctx, in)
	if err != nil {
		t.Fatalf("缺省批 B 字段的旧直调应可落库: %v", err)
	}
	got, found, err := st.GetReportReceipt(ctx, "w1", "shell", "r-old")
	if err != nil || !found {
		t.Fatalf("读回旧直调回执: found=%v err=%v", found, err)
	}
	if got.Provenance != ProvenanceUnsignedSelfReport || got.Class() != ProvenanceUnsignedSelfReport || got.IsSignedVerified() {
		t.Fatalf("直调缺省只能落低档 unsigned_self_report，实际 provenance=%q class=%q", got.Provenance, got.Class())
	}
	if got.SourceKind != SourceKindOwnerTool || got.RawPhase != "accepted" || got.RemoteItemID != " owner-item-1 " {
		t.Fatalf("旧直调低档默认原始值不对: source_kind=%q raw_phase=%q remote=%q", got.SourceKind, got.RawPhase, got.RemoteItemID)
	}
	if got.RawTextSHA256 != reportsig.TextSHA256("旧直调正文") {
		t.Fatalf("旧直调 raw_text_sha256 默认应为落库正文哈希，实际 %q", got.RawTextSHA256)
	}
	if got.SigAlg != "" || len(got.Sig) != 0 || got.SignerKeyFP != "" {
		t.Fatalf("旧直调不得获得签名信用: alg=%q siglen=%d fp=%q", got.SigAlg, len(got.Sig), got.SignerKeyFP)
	}
	if got.Work != "w1" || got.ItemID != res.ItemID || got.ReportSeq != 1 {
		t.Fatalf("旧直调回执基础列不对: %+v", got)
	}
}
