package store

// 批 B T8 读法、F06 旧库升级与 S-11 空表 DDL 的存储层测试。

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestT8ReportReceiptReadClassification(t *testing.T) {
	st := openTemp(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")
	callSigned := createV2Call(t, st, "w1", "shell")
	callUnsigned := createV2Call(t, st, "w1", "shell")

	signedIn := b3SignedInput(t, "w1", callSigned, "shell", "r-signed", 1, " Done ", "done", true,
		strings.Repeat("s", 8000), strings.Repeat("s", 8000)+"!", " item-s ", []byte{0x01})
	if _, err := st.RecordV2Atomic(ctx, signedIn); err != nil {
		t.Fatal(err)
	}
	unsignedIn := b3UnsignedInput(t, "w1", callUnsigned, "shell", "r-unsigned", 1, " Done ", "done", true,
		"off 正文", "off 正文", " item-u ", []byte{0x02})
	if _, err := st.RecordV2Atomic(ctx, unsignedIn); err != nil {
		t.Fatal(err)
	}
	// 旧格式行：只写旧列，新列取 DDL 逻辑默认值。
	if _, err := st.db.Exec(`INSERT INTO report_receipts
		(work, source_service, report_id, payload_hash, item_id, call_id, report_seq, phase, final, data, created_at)
		VALUES('w1','shell','reconcile-timeout:call-old','oldhash','91','call-old',1,'timeout',1,?, '2026-01-01T00:00:00Z')`,
		[]byte{0xde, 0xad}); err != nil {
		t.Fatal(err)
	}
	// 即使 legacy 行内碰巧带着形状完整的签名列，也只能按 provenance 归为 legacy。
	if _, err := st.db.Exec(`INSERT INTO report_receipts
		(work, source_service, report_id, payload_hash, item_id, call_id, report_seq, phase, final, data, created_at,
		 provenance, source_kind, raw_phase, remote_item_id, raw_text_sha256, sig_alg, sig, signer_key_fp, inbound_witness_json)
		VALUES('w1','batch','r-legacy-stray','oldhash2','92','call-old2',2,'done',1,NULL,'2026-01-02T00:00:00Z',
		 'legacy','owner_tool','done','item','`+strings.Repeat("a", 64)+`','ed25519',?, '`+b3FP1+`','{}')`,
		[]byte(strings.Repeat("z", 64))); err != nil {
		t.Fatal(err)
	}
	// 未知 provenance 不能被当作已签。
	if _, err := st.db.Exec(`INSERT INTO report_receipts
		(work, source_service, report_id, payload_hash, item_id, call_id, report_seq, phase, final, created_at, provenance)
		VALUES('w1','timer','r-weird','h-weird','93','call-weird',1,'done',1,'2026-01-03T00:00:00Z','weird_future_tier')`); err != nil {
		t.Fatal(err)
	}

	signed, found, err := st.GetReportReceipt(ctx, "w1", "shell", "r-signed")
	if err != nil || !found {
		t.Fatalf("读 signed 回执: found=%v err=%v", found, err)
	}
	if signed.Class() != ProvenanceSignedVerified || !signed.IsSignedVerified() {
		t.Fatalf("signed 分类不对: %+v", signed)
	}
	unsigned, found, err := st.GetReportReceipt(ctx, "w1", "shell", "r-unsigned")
	if err != nil || !found {
		t.Fatalf("读 unsigned 回执: found=%v err=%v", found, err)
	}
	if unsigned.Class() != ProvenanceUnsignedSelfReport || unsigned.IsSignedVerified() {
		t.Fatalf("unsigned 分类不对: %+v", unsigned)
	}
	legacy, found, err := st.GetReportReceipt(ctx, "w1", "shell", "reconcile-timeout:call-old")
	if err != nil || !found {
		t.Fatalf("读 legacy 回执: found=%v err=%v", found, err)
	}
	if legacy.Class() != ProvenanceLegacy || legacy.IsSignedVerified() || legacy.Provenance != ProvenanceLegacy {
		t.Fatalf("旧行应读为 legacy: %+v", legacy)
	}
	if legacy.RawPhase != "" || legacy.RemoteItemID != "" || legacy.RawTextSHA256 != "" ||
		legacy.SigAlg != "" || len(legacy.Sig) != 0 || legacy.SignerKeyFP != "" || legacy.SourceKind != "" {
		t.Fatalf("legacy 新列应为空默认值而不是新格式空原值: %+v", legacy)
	}
	if legacy.Phase != "timeout" || !legacy.Final || string(legacy.Data) != string([]byte{0xde, 0xad}) {
		t.Fatalf("legacy 旧列内容被改变: %+v", legacy)
	}
	stray, found, err := st.GetReportReceipt(ctx, "w1", "batch", "r-legacy-stray")
	if err != nil || !found {
		t.Fatalf("读带残留签名列的 legacy 行: found=%v err=%v", found, err)
	}
	if stray.Class() != ProvenanceLegacy || stray.IsSignedVerified() {
		t.Fatalf("legacy 即使带签名列也不得计为 signed: class=%q", stray.Class())
	}
	weird, found, err := st.GetReportReceipt(ctx, "w1", "timer", "r-weird")
	if err != nil || !found {
		t.Fatalf("读未知 provenance 行: found=%v err=%v", found, err)
	}
	if weird.Class() != ProvenanceUnsupported || weird.IsSignedVerified() {
		t.Fatalf("未知 provenance 应归 unsupported，不得计 signed: class=%q", weird.Class())
	}
	if _, found, err := st.GetReportReceipt(ctx, "w1", "shell", "missing"); err != nil || found {
		t.Fatalf("不存在的回执应 (false,nil): found=%v err=%v", found, err)
	}

	all, err := st.ListReportReceipts(ctx, "w1")
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, r := range all {
		counts[r.Class()]++
	}
	if len(all) != 5 || counts[ProvenanceSignedVerified] != 1 || counts[ProvenanceUnsignedSelfReport] != 1 ||
		counts[ProvenanceLegacy] != 2 || counts[ProvenanceUnsupported] != 1 {
		t.Fatalf("全量投影分类计数不对: len=%d counts=%v", len(all), counts)
	}

	signedOnly, err := st.ListSignedReportReceipts(ctx, "w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(signedOnly) != 1 || signedOnly[0].ReportID != "r-signed" || !signedOnly[0].IsSignedVerified() {
		t.Fatalf("已签查询只能返回 signed_verified 行: %+v", signedOnly)
	}
	for _, class := range []string{ProvenanceLegacy, ProvenanceUnsignedSelfReport, ProvenanceSignedVerified} {
		rows, err := st.ListReportReceiptsByProvenance(ctx, "w1", class)
		if err != nil {
			t.Fatalf("按分类 %s 查询失败: %v", class, err)
		}
		for _, r := range rows {
			if r.Class() != class {
				t.Errorf("分类 %s 查询返回了 %s 行 %s", class, r.Class(), r.ReportID)
			}
		}
		want := counts[class]
		if len(rows) != want {
			t.Errorf("分类 %s 返回 %d 行，期望 %d", class, len(rows), want)
		}
	}
	legacyOnly, err := st.ListReportReceiptsByProvenance(ctx, "w1", ProvenanceLegacy)
	if err != nil || len(legacyOnly) != 2 {
		t.Fatalf("legacy 分类应返回两条历史行: len=%d err=%v", len(legacyOnly), err)
	}
	for _, r := range legacyOnly {
		if r.IsSignedVerified() || r.Class() != ProvenanceLegacy {
			t.Errorf("legacy 查询返回非 legacy 行: %+v", r)
		}
	}
	if _, err := st.ListReportReceiptsByProvenance(ctx, "w1", ""); err == nil {
		t.Fatal("分类必须显式给出，空值应报错")
	}
	if _, err := st.ListReportReceiptsByProvenance(ctx, "w1", ProvenanceUnsupported); err == nil {
		t.Fatal("未支持分类不应作为查询枚举放行")
	}
	if _, err := st.ListReportReceipts(ctx, " "); err == nil {
		t.Fatal("全量查询必须限定 work，空 work 应报错")
	}
}

func b3LegacyReceiptRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT work, source_service, report_id, payload_hash, item_id, call_id,
		report_seq, phase, final, data, created_at
		FROM report_receipts ORDER BY work, source_service, report_id`)
	if err != nil {
		t.Fatalf("读旧 report_receipts 行: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var b strings.Builder
	for rows.Next() {
		var (
			work, source, reportID, hash, item, call, phase, created string
			seq, final                                               int64
			data                                                     []byte
		)
		if err := rows.Scan(&work, &source, &reportID, &hash, &item, &call, &seq, &phase, &final, &data, &created); err != nil {
			t.Fatalf("扫描旧 report_receipts 行: %v", err)
		}
		fmt.Fprintf(&b, "%q|%q|%q|%q|%q|%q|%d|%q|%d|%x|%q\n",
			work, source, reportID, hash, item, call, seq, phase, final, data, created)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历旧 report_receipts 行: %v", err)
	}
	return b.String()
}

const b3OldReportReceiptsDDL = `
CREATE TABLE report_receipts (
  work           TEXT NOT NULL,
  source_service TEXT NOT NULL,
  report_id      TEXT NOT NULL,
  payload_hash   TEXT NOT NULL,
  item_id        TEXT NOT NULL,
  call_id        TEXT NOT NULL,
  report_seq     INTEGER NOT NULL,
  phase          TEXT NOT NULL DEFAULT '',
  final          INTEGER NOT NULL DEFAULT 0,
  data           BLOB,
  created_at     TEXT NOT NULL,
  PRIMARY KEY (work, source_service, report_id)
);
CREATE UNIQUE INDEX uq_report_seq
  ON report_receipts(work, source_service, call_id, report_seq);
`

func TestF06LegacyDatabaseUpgradePreservesRowsAndDefaultsLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(b3OldReportReceiptsDDL); err != nil {
		t.Fatalf("造旧形态 report_receipts 失败: %v", err)
	}
	if _, err := raw.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion)); err != nil {
		t.Fatalf("写旧库版本号失败: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO report_receipts
		(work, source_service, report_id, payload_hash, item_id, call_id, report_seq, phase, final, data, created_at)
		VALUES('w1','shell','reconcile-timeout:call-old','oldhash','5','call-old',1,'timeout',1,?, '2026-01-01T00:00:00Z')`,
		[]byte{0xde, 0xad, 0xbe, 0xef}); err != nil {
		t.Fatalf("写旧 timeout 行失败: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO report_receipts
		(work, source_service, report_id, payload_hash, item_id, call_id, report_seq, phase, final, data, created_at)
		VALUES('w1','batch','r-old-progress','oldhash2','6','call-old-2',2,'progress',0,NULL,'2026-01-02T00:00:00Z')`); err != nil {
		t.Fatalf("写旧进展行失败: %v", err)
	}
	beforeRows := b3LegacyReceiptRows(t, raw)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("同版本旧形态库应走幂等补列迁移: %v", err)
	}
	wantCols := map[string]bool{
		"work": true, "source_service": true, "report_id": true, "payload_hash": true, "item_id": true,
		"call_id": true, "report_seq": true, "phase": true, "final": true, "data": true, "created_at": true,
		"provenance": true, "source_kind": true, "raw_phase": true, "remote_item_id": true,
		"raw_text_sha256": true, "sig_alg": true, "sig": true, "signer_key_fp": true, "inbound_witness_json": true,
	}
	have := columnNames(t, st.db, "report_receipts")
	for col := range wantCols {
		if !have[col] {
			t.Errorf("迁移后 report_receipts 缺少列 %s", col)
		}
	}
	if len(have) != len(wantCols) {
		t.Errorf("迁移后 report_receipts 列数 = %d，期望 %d", len(have), len(wantCols))
	}
	if afterRows := b3LegacyReceiptRows(t, st.db); afterRows != beforeRows {
		t.Fatalf("升级改写或回填了旧行内容:\nbefore=%s\nafter=%s", beforeRows, afterRows)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts`); n != 2 {
		t.Fatalf("升级后旧行数应仍为 2，实际 %d", n)
	}
	rows, err := st.db.Query(`SELECT report_id, provenance, source_kind, raw_phase, remote_item_id,
		raw_text_sha256, sig_alg, sig IS NULL, signer_key_fp, inbound_witness_json
		FROM report_receipts ORDER BY report_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, provenance, kind, rawPhase, remote, rawText, alg, fp, witness string
		var sigNull int
		if err := rows.Scan(&id, &provenance, &kind, &rawPhase, &remote, &rawText, &alg, &sigNull, &fp, &witness); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		if provenance != ProvenanceLegacy || kind != "" || rawPhase != "" || remote != "" || rawText != "" ||
			alg != "" || sigNull != 1 || fp != "" || witness != "" {
			t.Errorf("旧行 %s 的新列逻辑默认不对: provenance=%q kind=%q raw_phase=%q remote=%q raw_text=%q alg=%q sigNull=%d fp=%q witness=%q",
				id, provenance, kind, rawPhase, remote, rawText, alg, sigNull, fp, witness)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatal(err)
	}
	_ = rows.Close()

	var idxSQL string
	if err := st.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name='uq_report_seq'`).Scan(&idxSQL); err != nil {
		t.Fatalf("uq_report_seq 应保留: %v", err)
	}
	if !strings.Contains(idxSQL, "(work, source_service, call_id, report_seq)") {
		t.Fatalf("uq_report_seq 语义被改动: %s", idxSQL)
	}
	for _, table := range []string{"report_admission_unknown", "report_admission_unknown_buckets", "local_judgments"} {
		if !tableExists(t, st.db, table) {
			t.Errorf("升级后缺少新表 %s", table)
		}
	}

	ctx := context.Background()
	all, err := st.ListReportReceipts(ctx, "w1")
	if err != nil || len(all) != 2 {
		t.Fatalf("升级后旧行应可读: len=%d err=%v", len(all), err)
	}
	for _, r := range all {
		if r.Class() != ProvenanceLegacy || r.IsSignedVerified() {
			t.Errorf("升级后旧行只能是 legacy: %+v", r)
		}
	}
	signed, err := st.ListSignedReportReceipts(ctx, "w1")
	if err != nil || len(signed) != 0 {
		t.Fatalf("旧 timeout/progress 行不得被已签查询采信: rows=%+v err=%v", signed, err)
	}
	timeoutRow, found, err := st.GetReportReceipt(ctx, "w1", "shell", "reconcile-timeout:call-old")
	if err != nil || !found || timeoutRow.Class() != ProvenanceLegacy || timeoutRow.Phase != "timeout" ||
		string(timeoutRow.Data) != string([]byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("旧 timeout 行读取内容不符: found=%v err=%v row=%+v", found, err, timeoutRow)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("重复 Open 应幂等: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if got := b3LegacyReceiptRows(t, reopened.db); got != beforeRows {
		t.Fatalf("重复 Open 改写了旧行:\nbefore=%s\nafter=%s", beforeRows, got)
	}
	if got := columnNames(t, reopened.db, "report_receipts"); len(got) != len(wantCols) {
		t.Fatalf("重复 Open 后列数变了: %d", len(got))
	}
}

func TestS11LocalJudgmentsEmptyTableDDL(t *testing.T) {
	st := openTemp(t)
	if n := countTable(t, st, `SELECT COUNT(*) FROM local_judgments`); n != 0 {
		t.Fatalf("S-11 只建空表，初始应 0 行，实际 %d", n)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
		t.Fatalf("建 local_judgments 不应写 report_receipts，实际 %d", n)
	}
	if _, err := st.db.Exec(`INSERT INTO local_judgments
		(judgment_id, idempotency_key, work, call_id, kind, policy_key, policy_value, basis_json, uncertainty, recommended_action, created_at)
		VALUES('session.judgment:j1', 'idem-1', 'w1', NULL, 'wait_expired', 'call_wait', '{"ms":30000}', '{"basis":"calls.state"}', 'execution_outcome_unknown', 'wait', '2026-12-19T00:00:00Z')`); err != nil {
		t.Fatalf("local_judgments 最小行应可写: %v", err)
	}
	var producer, judgmentID, idem, kind, uncertainty, action string
	var callID, revises sql.NullString
	if err := st.db.QueryRow(`SELECT producer, judgment_id, idempotency_key, kind, uncertainty, recommended_action, call_id, revises_id
		FROM local_judgments WHERE judgment_id = ?`, "session.judgment:j1").Scan(
		&producer, &judgmentID, &idem, &kind, &uncertainty, &action, &callID, &revises); err != nil {
		t.Fatal(err)
	}
	if producer != "session" || judgmentID != "session.judgment:j1" || idem != "idem-1" || kind != "wait_expired" ||
		uncertainty != "execution_outcome_unknown" || action != "wait" || callID.Valid || revises.Valid {
		t.Fatalf("local_judgments 列默认/可空语义不对: producer=%q id=%q idem=%q kind=%q uncertainty=%q action=%q callValid=%v revisesValid=%v",
			producer, judgmentID, idem, kind, uncertainty, action, callID.Valid, revises.Valid)
	}
	// (work, judgment_id) 只读查询索引存在。
	var idxCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_local_judgments_work'`).Scan(&idxCount); err != nil || idxCount != 1 {
		t.Fatalf("缺少 idx_local_judgments_work: n=%d err=%v", idxCount, err)
	}
	// 唯一幂等键：换 judgment_id 同 idempotency_key 必须被拒；同 judgment_id 也必须被拒。
	if _, err := st.db.Exec(`INSERT INTO local_judgments(judgment_id, idempotency_key, work, kind, created_at)
		VALUES('session.judgment:j2', 'idem-1', 'w1', 'execution_unknown', '2026-12-19T00:00:01Z')`); err == nil {
		t.Fatal("idempotency_key 应唯一")
	}
	if _, err := st.db.Exec(`INSERT INTO local_judgments(judgment_id, idempotency_key, work, kind, created_at)
		VALUES('session.judgment:j1', 'idem-2', 'w1', 'execution_unknown', '2026-12-19T00:00:01Z')`); err == nil {
		t.Fatal("judgment_id 应为主键")
	}
	// 修正靠追加：新行可带 revises_id 指向旧判断，旧行不被改写。
	if _, err := st.db.Exec(`INSERT INTO local_judgments
		(judgment_id, idempotency_key, work, call_id, kind, producer, basis_json, uncertainty, recommended_action, revises_id, created_at)
		VALUES('session.judgment:j2', 'idem-2', 'w1', 'call-1', 'execution_unknown', 'session', '{"ref":"signed_verified"}', 'execution_outcome_unknown', 'ask_human', 'session.judgment:j1', '2026-12-19T00:00:02Z')`); err != nil {
		t.Fatalf("追加修正判断应成功: %v", err)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM local_judgments`); n != 2 {
		t.Fatalf("local_judgments 应 2 行，实际 %d", n)
	}

	// S-10 审计表的 unknown_key UNIQUE 约束。
	insertUnknown := func(attempt string) error {
		_, err := st.db.Exec(`INSERT INTO report_admission_unknown
			(unknown_key, attempt_id, first_seen_at, work, source_service, report_id, reason)
			VALUES('same-key', ?, '2026-12-19T00:00:00Z', 'w1', 'shell', 'r1', 'key_unavailable')`, attempt)
		return err
	}
	if err := insertUnknown("a1"); err != nil {
		t.Fatalf("首次写审计键失败: %v", err)
	}
	if err := insertUnknown("a2"); err == nil {
		t.Fatal("report_admission_unknown.unknown_key 应唯一")
	}
	var class string
	if err := st.db.QueryRow(`SELECT class FROM report_admission_unknown WHERE unknown_key='same-key'`).Scan(&class); err != nil || class != "unknown" {
		t.Fatalf("审计行 class 默认应为 unknown: %q err=%v", class, err)
	}
}
