package tests

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"
)

type b5OutboxRow struct {
	ID        string
	Seq       int
	State     string
	Attempts  int
	Body      []byte
	LastError string
}

func b5OutboxAt(t *testing.T, db *sql.DB, jobID string, seq int) (b5OutboxRow, bool) {
	t.Helper()
	var r b5OutboxRow
	err := db.QueryRow(`SELECT report_id,report_seq,state,attempts,body,last_error FROM report_outbox WHERE job_item_id=? AND report_seq=?`, jobID, seq).
		Scan(&r.ID, &r.Seq, &r.State, &r.Attempts, &r.Body, &r.LastError)
	if err == sql.ErrNoRows {
		return b5OutboxRow{}, false
	}
	if err != nil {
		t.Fatalf("读 batch outbox %s/%d: %v", jobID, seq, err)
	}
	r.Body = append([]byte(nil), r.Body...)
	return r, true
}

func TestB5ReleaseS14BatchTwoRestartPathsRealSessionE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "reasoner", "batch", "e2e-work", "e2e-boss", "e2e-observer")
	h.Bootstrap(t)
	centerURL, obs, _ := b5StrictCenter(t, h, nil)
	dir := t.TempDir()
	sessionDB := filepath.Join(dir, "session.db")
	batchDB := filepath.Join(dir, "batch.db")
	tg := b5StartBatchTarget(t, h, "auto-1", "manual-1")
	_ = s4StartPortal(t, h)
	h.WaitRosterHas(t, "e2e-boss", 30*time.Second)
	capToken := h.OwnerCap(t, "e2e-boss")
	batchBin := buildService(t, "github.com/NouSart/sump/batch")

	// 真实 strict session1 在线完成派发与能力裁定/开账；随后停掉 session 制造补报网络不可达。
	sessURL1, sessProc1 := b5StartSession(t, h, centerURL, sessionDB)
	waitRosterAddr(t, obs, "session", sessURL1, 30*time.Second)
	const wAuto, wManual = "w-b5-s14-auto", "w-b5-s14-manual"
	callAuto, _ := b5SeedWorkCap(t, h, sessURL1, capToken, wAuto, "reasoner", "conv-"+wAuto, "e2e-boss", "batch", "run", "batch")
	callManual, _ := b5SeedWorkCap(t, h, sessURL1, capToken, wManual, "reasoner", "conv-"+wManual, "e2e-boss", "batch", "run", "batch")
	db := openLedgerDB(t, sessionDB)

	batchURL1, batchProc1 := b5StartBatchProc(t, batchBin, h, centerURL, batchDB, false)
	waitRosterAddr(t, obs, "batch", batchURL1, 30*time.Second)
	batchRO := openLedgerDB(t, batchDB)

	// 1) resume_on_start 自动恢复路径。
	// 先让真实 session 受理 batch.run（cap_verify/开账需要账本在线），随后停 session；
	// key 项被门控在服务端，停 session 后才放行 → progress 报告必定在 session 离线时生成、先落盘再发送失败。
	itemsAuto := []b5BatchItem{
		{Key: true, Input: msgpack.RawMessage(mustB5Encode(t, map[string]any{"id": "auto-1", "gate": "auto-1"}))},
		{Input: msgpack.RawMessage(mustB5Encode(t, map[string]any{"id": "auto-2", "block": true}))},
	}
	jobAuto := b5BatchRunWake(t, h, batchURL1, capToken, wAuto, callAuto, itemsAuto, true)
	b5WaitTargetCalled(t, tg, "auto-1", 15*time.Second)
	sessProc1.Stop()
	tg.ReleaseGate("auto-1")
	b5WaitTargetCalled(t, tg, "auto-2", 15*time.Second)
	b5Wait(t, "auto progress seq=2 先落盘且未确认", 15*time.Second, func() bool {
		r, ok := b5OutboxAt(t, batchRO, jobAuto, 2)
		return ok && r.State == "unconfirmed" && r.Attempts == 1
	})
	progAuto, _ := b5OutboxAt(t, batchRO, jobAuto, 2)
	if len(progAuto.Body) == 0 || progAuto.ID == "" {
		t.Fatalf("auto progress 固定字节/ID 缺失: %+v", progAuto)
	}
	t.Logf("S14 auto 杀前：job=%s 水线 progress=%+v", jobAuto, progAuto)
	batchProc1.Stop()

	// 重启同一真实 session 数据目录 + batch 同库、resume_on_start=true：原样重发未确认，新终报水线+1。
	sessURL2, sessProc2 := b5StartSession(t, h, centerURL, sessionDB)
	waitRosterAddr(t, obs, "session", sessURL2, 30*time.Second)
	batchURL2, batchProc2 := b5StartBatchProc(t, batchBin, h, centerURL, batchDB, true)
	waitRosterAddr(t, obs, "batch", batchURL2, 30*time.Second)
	_ = db.Close()
	db = openLedgerDB(t, sessionDB)
	_ = batchRO.Close()
	batchRO = openLedgerDB(t, batchDB)
	b5Wait(t, "auto 自动恢复后真实 session 收齐 seq1/2/3 三条 signed_verified 回执并收口", 35*time.Second, func() bool {
		return b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND call_id=? AND provenance='signed_verified'`, wAuto, callAuto) == 3 &&
			b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND call_id=? AND report_seq BETWEEN 1 AND 3`, wAuto, callAuto) == 3 &&
			b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE id=? AND observe_state='closed' AND exec_state IN ('done','failed')`, callAuto) == 1
	})
	b5Wait(t, "auto batch outbox 收到明确回执后落 confirmed", 10*time.Second, func() bool {
		r2, ok2 := b5OutboxAt(t, batchRO, jobAuto, 2)
		r3, ok3 := b5OutboxAt(t, batchRO, jobAuto, 3)
		return ok2 && ok3 && r2.State == "confirmed" && r3.State == "confirmed"
	})
	progAuto2, _ := b5OutboxAt(t, batchRO, jobAuto, 2)
	if progAuto2.ID != progAuto.ID || progAuto2.Seq != progAuto.Seq || !bytes.Equal(progAuto2.Body, progAuto.Body) ||
		progAuto2.State != "confirmed" || progAuto2.Attempts != 2 {
		t.Fatalf("auto 跨重启未同 ID/seq/固定字节重发 progress: before=%+v after=%+v bodyEq=%v", progAuto, progAuto2, bytes.Equal(progAuto.Body, progAuto2.Body))
	}
	seq1Auto, ok1 := b5OutboxAt(t, batchRO, jobAuto, 1)
	seq3Auto, ok3 := b5OutboxAt(t, batchRO, jobAuto, 3)
	if !ok1 || !ok3 || seq1Auto.State != "confirmed" || seq3Auto.State != "confirmed" || seq3Auto.Attempts != 1 ||
		seq3Auto.Seq != 3 || seq3Auto.ID == "" || seq3Auto.ID == progAuto.ID || len(seq3Auto.Body) == 0 {
		t.Fatalf("auto 恢复后水线+1 终报/确认状态不符: seq1=%+v seq3=%+v", seq1Auto, seq3Auto)
	}
	var autoWM, autoEst int
	if err := batchRO.QueryRow(`SELECT max_seq,established FROM report_watermarks WHERE job_item_id=?`, jobAuto).Scan(&autoWM, &autoEst); err != nil || autoWM != 3 || autoEst != 1 {
		t.Fatalf("auto 水线应延续到 3/established: max=%d est=%d err=%v", autoWM, autoEst, err)
	}
	// 真实 session 的补报序号严格为 1/2/3 且全部已签；没有 uq_report_seq 冲突或重复写入。
	var autoSeqCount, autoSigned int
	if err := db.QueryRow(`SELECT COUNT(*),SUM(CASE WHEN provenance='signed_verified' THEN 1 ELSE 0 END) FROM report_receipts WHERE work=? AND call_id=?`, wAuto, callAuto).Scan(&autoSeqCount, &autoSigned); err != nil {
		t.Fatal(err)
	}
	if autoSeqCount != 3 || autoSigned != 3 {
		t.Fatalf("auto 真实 session 回执总数/已签数不符: total=%d signed=%d", autoSeqCount, autoSigned)
	}
	for _, seq := range []int{1, 2, 3} {
		var gotSeq int
		if err := db.QueryRow(`SELECT report_seq FROM report_receipts WHERE work=? AND call_id=? AND report_seq=?`, wAuto, callAuto, seq).Scan(&gotSeq); err != nil || gotSeq != seq {
			t.Fatalf("auto 真实 session 缺 seq=%d 回执: seq=%d err=%v", seq, gotSeq, err)
		}
	}
	t.Logf("B09/B14 自动恢复通过：batch 真进程落盘先于发送→kill→resume_on_start 真重启，progress 同 ID=%s/seq=2/%d字节原样重发 confirmed(attempts=2)，新终报 seq=3 ID=%s；真实 session seq1/2/3 全 signed_verified，水线=3", progAuto.ID, len(progAuto.Body), seq3Auto.ID)

	// 2) 暂停后人工恢复路径：真实 session 在线派发 → 停 session 释放 key 项门控 → progress 未确认 →
	//    batch.control pause → 硬杀 → 默认重启仍 paused、启动扫描离线失败 → 恢复 session → 人工 resume。
	itemsManual := []b5BatchItem{
		{Key: true, Input: msgpack.RawMessage(mustB5Encode(t, map[string]any{"id": "manual-1", "gate": "manual-1"}))},
		{Input: msgpack.RawMessage(mustB5Encode(t, map[string]any{"id": "manual-2", "block": true}))},
	}
	jobManual := b5BatchRunWake(t, h, batchURL2, capToken, wManual, callManual, itemsManual, true)
	b5WaitTargetCalled(t, tg, "manual-1", 15*time.Second)
	sessProc2.Stop()
	tg.ReleaseGate("manual-1")
	b5WaitTargetCalled(t, tg, "manual-2", 15*time.Second)
	b5Wait(t, "manual progress seq=2 先落盘未确认", 15*time.Second, func() bool {
		r, ok := b5OutboxAt(t, batchRO, jobManual, 2)
		return ok && r.State == "unconfirmed" && r.Attempts == 1
	})
	progManual, _ := b5OutboxAt(t, batchRO, jobManual, 2)
	if progManual.ID == "" || len(progManual.Body) == 0 {
		t.Fatalf("manual progress 固定字节/ID 缺失: %+v", progManual)
	}
	ctrl := b5BatchControl(t, h, batchURL2, capToken, wManual, "pause", jobManual)
	if ctrl.Affected != 1 {
		t.Fatalf("pause manual affected 应为 1: %+v", ctrl)
	}
	b5Wait(t, "manual 任务 paused 落盘", 10*time.Second, func() bool {
		return b5QueryInt(t, batchRO, `SELECT COUNT(*) FROM jobs WHERE item_id=? AND phase='paused'`, jobManual) == 1
	})
	batchProc2.Stop()

	batchURL3, batchProc3 := b5StartBatchProc(t, batchBin, h, centerURL, batchDB, false)
	waitRosterAddr(t, obs, "batch", batchURL3, 30*time.Second)
	_ = batchRO.Close()
	batchRO = openLedgerDB(t, batchDB)
	_ = db.Close()
	db = openLedgerDB(t, sessionDB)
	// 默认重启不自动执行；启动扫描对未确认 progress 离线重试一次后仍保持 unconfirmed/attempts=2。
	b5Wait(t, "manual 默认重启保持 paused 且启动扫描离线尝试后仍 unconfirmed", 15*time.Second, func() bool {
		r, ok := b5OutboxAt(t, batchRO, jobManual, 2)
		return ok && r.State == "unconfirmed" && r.Attempts == 2 &&
			b5QueryInt(t, batchRO, `SELECT COUNT(*) FROM jobs WHERE item_id=? AND phase='paused'`, jobManual) == 1
	})
	// 启动扫描重试也必须是同 ID/seq/固定字节，不允许换候选/重编码。
	progManualScan, _ := b5OutboxAt(t, batchRO, jobManual, 2)
	if progManualScan.ID != progManual.ID || progManualScan.Seq != 2 || !bytes.Equal(progManualScan.Body, progManual.Body) {
		t.Fatalf("manual 启动扫描离线重试不得改变 progress ID/seq/字节: before=%+v scan=%+v", progManual, progManualScan)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND report_seq>=2`, wManual); n != 0 {
		t.Fatalf("session 离线且任务 paused 时真实账本不应已有 progress/终报回执: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND report_seq=1 AND provenance='signed_verified'`, wManual); n > 1 {
		t.Fatalf("manual accepted 回执不应重复: %d", n)
	}
	sessURL3, _ := b5StartSession(t, h, centerURL, sessionDB)
	waitRosterAddr(t, obs, "session", sessURL3, 30*time.Second)
	_ = db.Close()
	db = openLedgerDB(t, sessionDB)
	time.Sleep(700 * time.Millisecond)
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND report_seq>=2`, wManual); n != 0 {
		t.Fatalf("仅恢复 session 不应自动把 paused 任务跑完/写入 progress 或终报: %d", n)
	}
	ctrl = b5BatchControl(t, h, batchURL3, capToken, wManual, "resume", jobManual)
	if ctrl.Affected != 1 {
		t.Fatalf("manual resume affected 应为 1: %+v", ctrl)
	}
	b5Wait(t, "manual 人工恢复后真实 session 收齐 seq1/2/3 已签回执并收口", 35*time.Second, func() bool {
		return b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND call_id=? AND provenance='signed_verified'`, wManual, callManual) == 3 &&
			b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND call_id=? AND report_seq BETWEEN 1 AND 3`, wManual, callManual) == 3 &&
			b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE id=? AND observe_state='closed' AND exec_state IN ('done','failed')`, callManual) == 1
	})
	b5Wait(t, "manual batch outbox 收到明确回执后落 confirmed", 10*time.Second, func() bool {
		r2, ok2 := b5OutboxAt(t, batchRO, jobManual, 2)
		r3, ok3 := b5OutboxAt(t, batchRO, jobManual, 3)
		return ok2 && ok3 && r2.State == "confirmed" && r3.State == "confirmed"
	})
	progManual2, _ := b5OutboxAt(t, batchRO, jobManual, 2)
	if progManual2.ID != progManual.ID || progManual2.Seq != progManual.Seq || !bytes.Equal(progManual2.Body, progManual.Body) ||
		progManual2.State != "confirmed" || progManual2.Attempts != 3 {
		t.Fatalf("manual 人工恢复未同 ID/seq/固定字节重发 progress: before=%+v after=%+v bodyEq=%v", progManual, progManual2, bytes.Equal(progManual.Body, progManual2.Body))
	}
	seq1Man, ok1m := b5OutboxAt(t, batchRO, jobManual, 1)
	seq3Man, ok3m := b5OutboxAt(t, batchRO, jobManual, 3)
	if !ok1m || !ok3m || seq1Man.State != "confirmed" || seq3Man.State != "confirmed" || seq3Man.Attempts != 1 ||
		seq3Man.Seq != 3 || seq3Man.ID == "" || seq3Man.ID == progManual.ID || len(seq3Man.Body) == 0 {
		t.Fatalf("manual 人工恢复后水线+1 终报/确认状态不符: seq1=%+v seq3=%+v", seq1Man, seq3Man)
	}
	var manWM, manEst int
	if err := batchRO.QueryRow(`SELECT max_seq,established FROM report_watermarks WHERE job_item_id=?`, jobManual).Scan(&manWM, &manEst); err != nil || manWM != 3 || manEst != 1 {
		t.Fatalf("manual 水线应到 3/established: max=%d est=%d err=%v", manWM, manEst, err)
	}
	for _, seq := range []int{1, 2, 3} {
		var prov string
		var gotSeq int
		if err := db.QueryRow(`SELECT report_seq,provenance FROM report_receipts WHERE work=? AND call_id=? AND report_seq=?`, wManual, callManual, seq).Scan(&gotSeq, &prov); err != nil || gotSeq != seq || prov != "signed_verified" {
			t.Fatalf("manual 真实 session 缺 seq=%d/signed_verified: seq=%d prov=%q err=%v", seq, gotSeq, prov, err)
		}
	}
	t.Logf("B09/B14 暂停人工恢复通过：paused→kill→默认重启保持 paused（启动扫描 attempts=2 仍同字节）→恢复 session 不自动跑→batch.control resume 走 rebuildJob 原 ID=%s/seq=2/%d字节重发 confirmed(attempts=3)，新终报 seq=3 ID=%s；真实 session seq1/2/3 全 signed_verified，水线=3", progManual.ID, len(progManual.Body), seq3Man.ID)
	_ = batchProc3
}
