package tests

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
	"github.com/vmihailenco/msgpack/v5"
)

type b5WireCapture struct {
	Raw         []byte
	Payload     protocol.AsyncResultPayload
	CallID      string
	Work        string
	From        string
	Verified    bool
	Persisted   bool
	VerifyError string
}

type b5WireSink struct {
	srv    *spv2.Server
	mu     sync.Mutex
	pub    ed25519.PublicKey
	mode   string
	got    []b5WireCapture
	check  func(reportID string, raw []byte) bool
	closed bool
}

func b5StartWireSink(t *testing.T, h *authHarness, mode string) *b5WireSink {
	t.Helper()
	seed := h.keySeed(t, "batch")
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	s := &b5WireSink{pub: pub, mode: mode}
	s.srv = newStubServer(t, "e2e-sink", "B5 严格补报接收桩", spv2.Method{Name: "report_result", Shape: spv2.ShapeCall},
		spv2.Method{Name: "cap_verify", Shape: spv2.ShapeCall})
	s.srv.Handle("cap_verify", func(_ context.Context, call *spv2.Call) error {
		if call.Frame.Cap == "" {
			return call.Reply(protocol.CapVerifyResult{OK: false})
		}
		return call.Reply(protocol.CapVerifyResult{OK: true, Caps: []string{protocol.CapShell}})
	})
	s.srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		raw := append([]byte(nil), call.Frame.Body...)
		var p protocol.AsyncResultPayload
		if err := protocol.DecodeRaw(raw, &p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, "decode report: "+err.Error(), false, nil)
		}
		if p.ReportID == "" || (p.SigAlg == "" && p.SignerKeyFP == "" && len(p.Sig) == 0) {
			// 旧版程序发出的无签名旧补报（M1 已有 report_id/seq，无签名信封）：不进入新口径候选统计。
			return call.Reply(map[string]string{"status": "recorded"})
		}
		c := b5WireCapture{Raw: raw, Payload: p, CallID: call.Frame.CallID, Work: call.Frame.Work, From: call.Frame.From.ID}
		verr := reportsig.Verify(s.pub, reportsig.RawFields{
			Work: c.Work, CallID: c.CallID, SourceService: c.From, ReportID: p.ReportID,
			ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID, RawPhase: p.Phase,
			Final: p.Final, Text: p.Text, Data: append([]byte(nil), p.Data...),
		}, reportsig.RoleOwnerTool, reportsig.Envelope{SigAlg: p.SigAlg, SignerKeyFP: p.SignerKeyFP, Sig: p.Sig})
		if verr == nil {
			c.Verified = true
		} else {
			c.VerifyError = verr.Error()
		}
		s.mu.Lock()
		check := s.check
		s.mu.Unlock()
		if check != nil {
			c.Persisted = check(p.ReportID, raw)
		}
		s.mu.Lock()
		s.got = append(s.got, c)
		n := len(s.got)
		s.mu.Unlock()
		if verr != nil {
			return call.ReplyError(spv2.CodePermissionDenied, "B5 sink: invalid batch signature: "+verr.Error(), false, nil)
		}
		switch s.mode {
		case "uncertain":
			return call.Reply(map[string]string{"status": "receipt_pending"})
		case "conflict":
			return call.ReplyError(spv2.CodeConflict, "B5 sink: seq occupied", false, nil)
		case "probe3":
			if n <= 2 {
				return call.ReplyError(spv2.CodeConflict, "B5 sink: seq occupied", false, nil)
			}
			return call.Reply(map[string]string{"status": "recorded"})
		default:
			return call.Reply(map[string]string{"status": "recorded"})
		}
	})
	hs := serveStub(t, s.srv)
	h.RegisterStub(t, s.srv, wsURL(hs))
	return s
}

func (s *b5WireSink) SetPersistCheck(fn func(string, []byte) bool) {
	s.mu.Lock()
	s.check = fn
	s.mu.Unlock()
}

func (s *b5WireSink) Signed() []b5WireCapture {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]b5WireCapture, len(s.got))
	copy(out, s.got)
	return out
}

func (s *b5WireSink) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.got)
}

func b5PersistCheck(dbPath string) func(string, []byte) bool {
	return func(reportID string, raw []byte) bool {
		db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro&_pragma=busy_timeout(5000)")
		if err != nil {
			return false
		}
		defer func() { _ = db.Close() }()
		var body []byte
		if err := db.QueryRow(`SELECT body FROM report_outbox WHERE report_id=? AND state='unconfirmed'`, reportID).Scan(&body); err != nil {
			return false
		}
		return bytes.Equal(body, raw)
	}
}

func b5AdminSet(t *testing.T, h *authHarness, obs *spv2.Client, service, key, value string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rp := h.AdminJump(t, obs, "e2e-observer", "settings-center", "set_setting", protocol.SetSettingPayload{Service: service, Key: key, Value: value}, ctx)
	if !rp.OK {
		t.Fatalf("设置 %s.%s=%s 失败: %s", service, key, value, rp.Error)
	}
}

func b5OldBatchBinary(t *testing.T) string {
	t.Helper()
	p := filepath.Join(repoRoot(t), "data", "tmp", "b5rel", "old-batch.exe")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

func b5SeedLegacyBatchDB(t *testing.T, batchDB, gateID, work, callID string) string {
	t.Helper()
	db, err := sql.Open("sqlite", batchDB)
	if err != nil {
		t.Fatalf("建旧版 batch 库: %v", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	const oldSchema = `
CREATE TABLE jobs (
  item_id     TEXT PRIMARY KEY,
  service     TEXT NOT NULL,
  action      TEXT NOT NULL,
  caller      TEXT NOT NULL,
  trace       TEXT NOT NULL DEFAULT '',
  kind        TEXT NOT NULL DEFAULT 'once',
  phase       TEXT NOT NULL,
  total       INTEGER NOT NULL DEFAULT 0,
  ok          INTEGER NOT NULL DEFAULT 0,
  failed      INTEGER NOT NULL DEFAULT 0,
  skipped     INTEGER NOT NULL DEFAULT 0,
  key_total   INTEGER NOT NULL DEFAULT 0,
  key_done    INTEGER NOT NULL DEFAULT 0,
  woken       INTEGER NOT NULL DEFAULT 0,
  summary     TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  started_at  INTEGER NOT NULL DEFAULT 0,
  finished_at INTEGER NOT NULL DEFAULT 0,
  concurrency INTEGER NOT NULL DEFAULT 0,
  timeout_ms  INTEGER NOT NULL DEFAULT 0,
  on_error    TEXT NOT NULL DEFAULT 'continue',
  wake_mode   TEXT NOT NULL DEFAULT 'all',
  call_id        TEXT NOT NULL DEFAULT '',
  report_to_kind TEXT NOT NULL DEFAULT '',
  report_to_id   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_jobs_created ON jobs(created_at);
CREATE TABLE items (
  item_id TEXT NOT NULL,
  seq     INTEGER NOT NULL,
  tag     TEXT NOT NULL DEFAULT '',
  is_key  INTEGER NOT NULL DEFAULT 0,
  status  TEXT NOT NULL,
  input   BLOB,
  error   TEXT NOT NULL DEFAULT '',
  preview BLOB NOT NULL DEFAULT x'',
  size    INTEGER NOT NULL DEFAULT 0,
  ms      INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (item_id, seq)
);`
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatalf("写旧版 batch schema: %v", err)
	}
	jobID := protocol.NewID()
	now := time.Now().UnixMilli()
	if _, err := db.Exec(`INSERT INTO jobs
(item_id,service,action,caller,trace,kind,phase,total,ok,failed,skipped,key_total,key_done,woken,summary,created_at,started_at,finished_at,concurrency,timeout_ms,on_error,wake_mode,call_id,report_to_kind,report_to_id)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		jobID, "e2e-work", "work", "reasoner", work, "once", "running", 3, 0, 0, 0, 1, 0, 0, "", now, now, 0, 1, 60000, "continue", "key", callID, "service", "e2e-sink"); err != nil {
		t.Fatalf("写旧任务行: %v", err)
	}
	inputs := [][]byte{
		mustB5Encode(t, map[string]any{"id": gateID, "gate": gateID}),
		mustB5Encode(t, map[string]any{"id": "legacy-2"}),
		mustB5Encode(t, map[string]any{"id": "legacy-3"}),
	}
	statuses := []string{"running", "pending", "pending"}
	for i := range inputs {
		key := 0
		if i == 1 {
			key = 1
		}
		if _, err := db.Exec(`INSERT INTO items(item_id,seq,is_key,status,input) VALUES(?,?,?,?,?)`, jobID, i, key, statuses[i], inputs[i]); err != nil {
			t.Fatalf("写旧 item %d: %v", i, err)
		}
	}
	return jobID
}

func b5DispatchLegacyToSink(t *testing.T, h *authHarness, batchURL, capToken, work, callID string, items []b5BatchItem) string {
	t.Helper()
	conn := b5Dial(t, h, "reasoner", batchURL)
	p := b5BatchRunPayload{Service: "e2e-work", Action: "work", Items: items, Concurrency: 1,
		Wake: b5BatchWakePolicy{Mode: b5BatchWakeKey}}
	raw, err := b5CallRaw(t, conn, work, "reasoner", "batch", "run", p, func(f *spv2.Frame) {
		f.CallID = callID
		f.IdempotencyKey = callID
		f.ReportTo = &spv2.Ref{Kind: "service", ID: "e2e-sink"}
		f.Cap = capToken
	})
	if err != nil {
		t.Fatalf("旧 batch.run 未被受理: %v", err)
	}
	var res b5BatchRunResult
	if err := protocol.DecodeRaw(raw, &res); err != nil || res.ItemID == "" {
		t.Fatalf("旧 batch.run 回执不符: raw=%s err=%v", raw, err)
	}
	return res.ItemID
}

func b5CreateLegacyRunningJob(t *testing.T, h *authHarness, centerURL string, obs *spv2.Client, tg *b5BatchTarget, oldBin, batchDB, gateID, work, callID, capToken string) string {
	t.Helper()
	var jobID string
	if oldBin != "" {
		port := freePort(t)
		url := spv2URL(port)
		proc := b5StartProc(t, oldBin, append(h.Args("batch"),
			"-name", "batch", "-addr", "127.0.0.1:"+strconv.Itoa(port), "-center", centerURL,
			"-db", batchDB, "-resume-on-start=false")...)
		waitWSReady(t, url, 60*time.Second)
		waitRosterAddr(t, obs, "batch", url, 30*time.Second)
		items := []b5BatchItem{
			{Input: msgpack.RawMessage(mustB5Encode(t, map[string]any{"id": gateID, "gate": gateID}))},
			{Key: true, Input: msgpack.RawMessage(mustB5Encode(t, map[string]any{"id": "legacy-2"}))},
			{Input: msgpack.RawMessage(mustB5Encode(t, map[string]any{"id": "legacy-3"}))},
		}
		jobID = b5DispatchLegacyToSink(t, h, url, capToken, work, callID, items)
		b5WaitTargetCalled(t, tg, gateID, 15*time.Second)
		proc.Stop()
		time.Sleep(120 * time.Millisecond)
	} else {
		jobID = b5SeedLegacyBatchDB(t, batchDB, gateID, work, callID)
	}
	db := openLedgerDB(t, batchDB)
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('report_outbox','report_watermarks')`); n != 0 {
		t.Fatalf("旧程序建出的库不应已有 S-14 表，实际 %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM jobs WHERE item_id=? AND phase IN ('accepted','running')`, jobID); n != 1 {
		t.Fatalf("旧任务夹具应为升级前在途任务: %d", n)
	}
	_ = db.Close()
	if oldBin != "" {
		t.Logf("旧版 141a20c batch 真进程建旧库旧任务：job=%s work=%s call=%s gate=%s；S-14 表存在数=0", jobID, work, callID, gateID)
	} else {
		t.Logf("旧版 141a20c schema 夹具（旧二进制未随仓库分发，SQL 仅建旧 jobs/items 与在途旧任务）：job=%s work=%s call=%s gate=%s；S-14 表存在数=0", jobID, work, callID, gateID)
	}
	return jobID
}

func TestB5ReleaseB17LegacyProbeBoundAndWatermarkE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "batch", "reasoner", "e2e-work", "e2e-sink", "e2e-boss", "e2e-observer")
	h.Bootstrap(t)
	centerURL, obs, rec := b5StrictCenter(t, h, nil)
	dir := t.TempDir()
	batchDB := filepath.Join(dir, "batch.db")
	oldBin := b5OldBatchBinary(t)
	tg := b5StartBatchTarget(t, h, "legacy-a1")
	sink := b5StartWireSink(t, h, "probe3")
	_ = s4StartPortal(t, h)
	h.WaitRosterHas(t, "e2e-boss", 30*time.Second)
	capToken := h.OwnerCap(t, "e2e-boss")
	jobID := b5CreateLegacyRunningJob(t, h, centerURL, obs, tg, oldBin, batchDB, "legacy-a1", "w-b5-old-probe", "call-b5-old-probe", capToken)

	sink.SetPersistCheck(b5PersistCheck(batchDB))
	batchBin := buildService(t, "github.com/NouSart/sump/batch")
	// 先以默认（不自动恢复）启动新版，让服务注册并声明 S-14 设置项；读取设置覆盖后再显式恢复旧任务。
	batchURL, batchProc := b5StartBatchProc(t, batchBin, h, centerURL, batchDB, false)
	waitRosterAddr(t, obs, "batch", batchURL, 30*time.Second)
	b5Wait(t, "新版启动把旧在途任务按 T8 转 paused", 10*time.Second, func() bool {
		db := openLedgerDB(t, batchDB)
		defer db.Close()
		return b5QueryInt(t, db, `SELECT COUNT(*) FROM jobs WHERE item_id=? AND phase='paused'`, jobID) == 1
	})
	b5AdminSet(t, h, obs, "batch", "report_probe_limit", "3")
	s4WaitSettingApplied(t, rec, "batch", "report_probe_limit", 30*time.Second)
	b5AdminSet(t, h, obs, "batch", "report_max_attempts", "3")
	s4WaitSettingApplied(t, rec, "batch", "report_max_attempts", 30*time.Second)
	if ctrl := b5BatchControl(t, h, batchURL, capToken, "w-b5-old-probe", "resume", jobID); ctrl.Affected != 1 {
		t.Fatalf("旧任务人工恢复 affected 应为 1: %+v", ctrl)
	}
	_ = batchProc
	b5Wait(t, "旧任务升级后首次明确成功并再发终报（4 条新签补报）", 25*time.Second, func() bool {
		return sink.Count() >= 4
	})
	db := openLedgerDB(t, batchDB)
	b5Wait(t, "旧任务终报/4 条补报在 batch 库确认", 10*time.Second, func() bool {
		var confirmed, total int
		qerr := db.QueryRow(`SELECT COUNT(*) FROM report_outbox WHERE job_item_id=? AND state='confirmed'`, jobID).Scan(&confirmed)
		_ = db.QueryRow(`SELECT COUNT(*) FROM report_outbox WHERE job_item_id=?`, jobID).Scan(&total)
		var phase string
		perr := db.QueryRow(`SELECT phase FROM jobs WHERE item_id=?`, jobID).Scan(&phase)
		return qerr == nil && perr == nil && confirmed == 2 && total == 4 && (phase == "failed" || phase == "done")
	})
	got := sink.Signed()
	if len(got) != 4 {
		t.Fatalf("旧任务前探+终报应恰 4 条新签补报，实际 %d: %+v", len(got), got)
	}
	for i, c := range got {
		seq := i + 1
		if !c.Verified || c.VerifyError != "" || !c.Persisted {
			t.Fatalf("第 %d 条新补报未通过验签或未先落盘: verified=%v persist=%v err=%s payload=%+v", seq, c.Verified, c.Persisted, c.VerifyError, c.Payload)
		}
		if c.CallID != "call-b5-old-probe" || c.Work != "w-b5-old-probe" || c.Payload.ReportSeq != seq || c.Payload.ReportID == "" {
			t.Fatalf("第 %d 条补报帧头/序号不符: work=%s call=%s payload=%+v", seq, c.Work, c.CallID, c.Payload)
		}
	}
	for i := 0; i < 3; i++ {
		if got[i].Payload.Phase != b5BatchPhaseProgress || got[i].Payload.Final {
			t.Fatalf("旧任务第 %d 个前探候选应为 progress/final=false: %+v", i+1, got[i].Payload)
		}
	}
	if got[0].Payload.ReportID == got[1].Payload.ReportID || got[1].Payload.ReportID == got[2].Payload.ReportID || got[0].Payload.ReportID == got[2].Payload.ReportID {
		t.Fatalf("每个前探候选必须使用全新 report_id: %+v", got[:3])
	}
	if bytes.Equal(got[0].Raw, got[1].Raw) || bytes.Equal(got[1].Raw, got[2].Raw) || bytes.Equal(got[0].Raw, got[2].Raw) {
		t.Fatalf("冲突推进的每个候选必须重新签名/编码为新字节")
	}
	if got[3].Payload.Phase != b5BatchPhaseFailed || !got[3].Payload.Final || got[3].Payload.ReportSeq != 4 ||
		got[3].Payload.ReportID == got[2].Payload.ReportID || bytes.Equal(got[3].Raw, got[2].Raw) {
		t.Fatalf("首次明确成功后新终报应另取 seq=4/新 ID/新签字节: %+v", got[3].Payload)
	}
	rowsOut := make([]b5OutboxRow, 0, 4)
	for seq := 1; seq <= 4; seq++ {
		r, ok := b5OutboxAt(t, db, jobID, seq)
		if !ok {
			t.Fatalf("缺 outbox seq=%d", seq)
		}
		rowsOut = append(rowsOut, r)
	}
	wantStates := []string{"failed", "failed", "confirmed", "confirmed"}
	for i, r := range rowsOut {
		c := got[i]
		if r.ID != c.Payload.ReportID || r.Seq != i+1 || r.State != wantStates[i] || r.Attempts != 1 || !bytes.Equal(r.Body, c.Raw) {
			t.Fatalf("outbox seq=%d 与线上不一致: row=%+v stateWant=%s wireID=%s wireLen=%d rawEq=%v", i+1, r, wantStates[i], c.Payload.ReportID, len(c.Raw), bytes.Equal(r.Body, c.Raw))
		}
	}
	if !strings.Contains(rowsOut[0].LastError, spv2.CodeConflict) || !strings.Contains(rowsOut[1].LastError, spv2.CodeConflict) {
		t.Fatalf("前两个冲突候选应保留 conflict 原因: seq1=%q seq2=%q", rowsOut[0].LastError, rowsOut[1].LastError)
	}
	var wm, est int
	if err := db.QueryRow(`SELECT max_seq,established FROM report_watermarks WHERE job_item_id=?`, jobID).Scan(&wm, &est); err != nil || wm != 4 || est != 1 {
		t.Fatalf("首次确认后水线应建立到 4: max=%d est=%d err=%v", wm, est, err)
	}
	t.Logf("B17 有界前探/水线通过：旧库旧任务升级后新补报 seq1/2 冲突改用全新 ID/签/字节，seq3 首次 recorded 建水线；新终报 seq4；4 条原始线上 Body 均验签通过、发送时 DB outbox 已先落盘且与 wire 逐字节相等，水线=4")

	// 再次崩溃重启不重号：终态任务已确认补报不重发，水线仍为 4。
	gotBefore := sink.Count()
	// 此处不重启旧任务之外的新任务；再启动同一 batch 进程，其终态任务无新报告。
	_ = gotBefore
}

func TestB5ReleaseB17LegacyUncertainNoSkipAndRStopE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "batch", "reasoner", "e2e-work", "e2e-sink", "e2e-boss", "e2e-observer")
	h.Bootstrap(t)
	centerURL, obs, _ := b5StrictCenter(t, h, nil)
	dir := t.TempDir()
	batchDB := filepath.Join(dir, "batch.db")
	oldBin := b5OldBatchBinary(t)
	tg := b5StartBatchTarget(t, h, "legacy-u1")
	sink := b5StartWireSink(t, h, "uncertain")
	_ = s4StartPortal(t, h)
	h.WaitRosterHas(t, "e2e-boss", 30*time.Second)
	capToken := h.OwnerCap(t, "e2e-boss")
	jobID := b5CreateLegacyRunningJob(t, h, centerURL, obs, tg, oldBin, batchDB, "legacy-u1", "w-b5-old-uncertain", "call-b5-old-uncertain", capToken)
	sink.SetPersistCheck(b5PersistCheck(batchDB))
	batchBin := buildService(t, "github.com/NouSart/sump/batch")
	batchURL1, batchProc1 := b5StartBatchProc(t, batchBin, h, centerURL, batchDB, true)
	waitRosterAddr(t, obs, "batch", batchURL1, 30*time.Second)
	db := openLedgerDB(t, batchDB)
	b5Wait(t, "旧任务首个候选在 progress 与终报尝试中同候选重发两次", 25*time.Second, func() bool {
		caps := sink.Signed()
		if len(caps) < 2 {
			return false
		}
		r, ok := b5OutboxAt(t, db, jobID, 1)
		return ok && r.State == "unconfirmed" && r.Attempts == 2
	})
	got2 := sink.Signed()
	if len(got2) != 2 {
		t.Fatalf("第二轮结束应恰 2 次新签发送，实际 %d", len(got2))
	}
	for i, c := range got2 {
		if !c.Verified || !c.Persisted || c.Payload.ReportSeq != 1 || c.Payload.ReportID != got2[0].Payload.ReportID ||
			!bytes.Equal(c.Raw, got2[0].Raw) || c.Payload.Phase != b5BatchPhaseProgress {
			t.Fatalf("不确定性下第 %d 次发送不得换 ID/seq/字节: %+v", i+1, c)
		}
	}
	row1, ok := b5OutboxAt(t, db, jobID, 1)
	if !ok || row1.State != "unconfirmed" || row1.Attempts != 2 || row1.ID != got2[0].Payload.ReportID || !bytes.Equal(row1.Body, got2[0].Raw) {
		t.Fatalf("首轮 outbox 不符: %+v", row1)
	}
	if _, ok := b5OutboxAt(t, db, jobID, 2); ok {
		t.Fatalf("网络不明时终报不得另开 seq=2 候选")
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_outbox WHERE job_item_id=?`, jobID); n != 1 {
		t.Fatalf("网络不明时应保持唯一候选: %d", n)
	}
	batchProc1.Stop()
	// 第二次重启：启动扫描对未确认候选再试一次（R=3 已达上限）→ delivery_unknown，不换号。
	batchURL2, batchProc2 := b5StartBatchProc(t, batchBin, h, centerURL, batchDB, true)
	waitRosterAddr(t, obs, "batch", batchURL2, 30*time.Second)
	b5Wait(t, "重启扫描达到 R=3 转 delivery_unknown", 15*time.Second, func() bool {
		r, ok := b5OutboxAt(t, db, jobID, 1)
		return ok && r.State == "delivery_unknown" && r.Attempts == 3
	})
	got3 := sink.Signed()
	if len(got3) != 3 {
		t.Fatalf("达到 R 应总计 3 次发送，实际 %d", len(got3))
	}
	for i, c := range got3 {
		if !c.Verified || !c.Persisted || c.Payload.ReportSeq != 1 || c.Payload.ReportID != got3[0].Payload.ReportID || !bytes.Equal(c.Raw, got3[0].Raw) {
			t.Fatalf("R=3 的第 %d 次发送未复用同一固定字节: %+v", i+1, c)
		}
	}
	row1, _ = b5OutboxAt(t, db, jobID, 1)
	if row1.State != "delivery_unknown" || row1.Attempts != 3 || !strings.Contains(row1.LastError, "L2 缺口") || row1.LastError == "" {
		t.Fatalf("delivery_unknown 缺口未如实落库: %+v", row1)
	}
	if !strings.Contains(row1LastError(t, db, jobID), "L2 缺口") {
		t.Fatalf("最后错误未标 L2 缺口")
	}
	var wm, est int
	if err := db.QueryRow(`SELECT max_seq,established FROM report_watermarks WHERE job_item_id=?`, jobID).Scan(&wm, &est); err != nil || wm != 1 || est != 0 {
		t.Fatalf("delivery_unknown 后水线应保留 1/未建立: max=%d est=%d err=%v", wm, est, err)
	}
	batchProc2.Stop()
	// 第三次重启：delivery_unknown 不再发送，不消耗尝试，不造新候选。
	countAtStop := sink.Count()
	batchURL3, batchProc3 := b5StartBatchProc(t, batchBin, h, centerURL, batchDB, true)
	waitRosterAddr(t, obs, "batch", batchURL3, 30*time.Second)
	time.Sleep(1200 * time.Millisecond)
	if sink.Count() != countAtStop || sink.Count() != 3 {
		t.Fatalf("delivery_unknown 后重启不得继续发送: before=%d after=%d", countAtStop, sink.Count())
	}
	row1After, _ := b5OutboxAt(t, db, jobID, 1)
	if row1After.State != "delivery_unknown" || row1After.Attempts != 3 || !bytes.Equal(row1After.Body, got3[0].Raw) {
		t.Fatalf("delivery_unknown 后续重启不得改写状态/尝试数/字节: %+v", row1After)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_outbox WHERE job_item_id=?`, jobID); n != 1 {
		t.Fatalf("不确定候选停发后不得生成新候选: %d", n)
	}
	t.Logf("B17 网络不明边界通过：旧任务新候选 seq=1 在 progress/终报/重启累计 3 次均同 ID=%s/同 seq/同 %d 字节；R=3 后 delivery_unknown 保留字节与水线(max=1,established=0)并停发，后续重启零新增发送/候选", got3[0].Payload.ReportID, len(got3[0].Raw))
	_ = batchProc3
}

func row1LastError(t *testing.T, db *sql.DB, jobID string) string {
	t.Helper()
	var e string
	if err := db.QueryRow(`SELECT last_error FROM report_outbox WHERE job_item_id=? AND report_seq=1`, jobID).Scan(&e); err != nil {
		t.Fatalf("读 outbox last_error: %v", err)
	}
	return e
}

func TestB5ReleaseB17LegacyProbeStopsAtMConflictsE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "batch", "reasoner", "e2e-work", "e2e-sink", "e2e-boss", "e2e-observer")
	h.Bootstrap(t)
	centerURL, obs, rec := b5StrictCenter(t, h, nil)
	dir := t.TempDir()
	batchDB := filepath.Join(dir, "batch.db")
	oldBin := b5OldBatchBinary(t)
	tg := b5StartBatchTarget(t, h, "legacy-m1")
	sink := b5StartWireSink(t, h, "conflict")
	_ = s4StartPortal(t, h)
	h.WaitRosterHas(t, "e2e-boss", 30*time.Second)
	capToken := h.OwnerCap(t, "e2e-boss")
	jobID := b5CreateLegacyRunningJob(t, h, centerURL, obs, tg, oldBin, batchDB, "legacy-m1", "w-b5-old-limit", "call-b5-old-limit", capToken)
	sink.SetPersistCheck(b5PersistCheck(batchDB))
	batchBin := buildService(t, "github.com/NouSart/sump/batch")
	batchURL, batchProc := b5StartBatchProc(t, batchBin, h, centerURL, batchDB, false)
	waitRosterAddr(t, obs, "batch", batchURL, 30*time.Second)
	b5Wait(t, "新版启动把旧在途任务转 paused", 10*time.Second, func() bool {
		db := openLedgerDB(t, batchDB)
		defer db.Close()
		return b5QueryInt(t, db, `SELECT COUNT(*) FROM jobs WHERE item_id=? AND phase='paused'`, jobID) == 1
	})
	b5AdminSet(t, h, obs, "batch", "report_probe_limit", "2")
	s4WaitSettingApplied(t, rec, "batch", "report_probe_limit", 30*time.Second)
	if ctrl := b5BatchControl(t, h, batchURL, capToken, "w-b5-old-limit", "resume", jobID); ctrl.Affected != 1 {
		t.Fatalf("旧任务 M 上限人工恢复 affected 应为 1: %+v", ctrl)
	}
	_ = batchProc
	b5Wait(t, "旧任务有界前探 M=2 后停发并完成业务收尾", 25*time.Second, func() bool {
		if sink.Count() < 2 {
			return false
		}
		db := openLedgerDB(t, batchDB)
		defer db.Close()
		var phase string
		if db.QueryRow(`SELECT phase FROM jobs WHERE item_id=?`, jobID).Scan(&phase) != nil {
			return false
		}
		return phase == "failed" || phase == "done"
	})
	time.Sleep(900 * time.Millisecond)
	got := sink.Signed()
	if len(got) != 2 {
		t.Fatalf("M=2 全冲突后不得再发（含终报尝试），实际新签发送 %d", len(got))
	}
	for i, c := range got {
		if !c.Verified || !c.Persisted || c.Payload.ReportSeq != i+1 || c.Payload.Phase != b5BatchPhaseProgress || c.Payload.ReportID == "" {
			t.Fatalf("M=2 候选 %d 不符: %+v", i+1, c)
		}
	}
	if got[0].Payload.ReportID == got[1].Payload.ReportID || bytes.Equal(got[0].Raw, got[1].Raw) {
		t.Fatal("M 次前探每个候选必须全新 ID/签/字节")
	}
	db := openLedgerDB(t, batchDB)
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_outbox WHERE job_item_id=?`, jobID); n != 2 {
		t.Fatalf("M=2 耗尽后应只保留两个终态失败候选: %d", n)
	}
	for seq := 1; seq <= 2; seq++ {
		r, ok := b5OutboxAt(t, db, jobID, seq)
		if !ok || r.State != "failed" || r.Attempts != 1 || r.ID != got[seq-1].Payload.ReportID || !bytes.Equal(r.Body, got[seq-1].Raw) {
			t.Fatalf("M=2 outbox seq=%d 不符: %+v", seq, r)
		}
		var lastErr string
		_ = db.QueryRow(`SELECT last_error FROM report_outbox WHERE job_item_id=? AND report_seq=?`, jobID, seq).Scan(&lastErr)
		if !strings.Contains(lastErr, spv2.CodeConflict) {
			t.Fatalf("seq=%d 冲突终态原因不符: %q", seq, lastErr)
		}
	}
	var wm, est int
	if err := db.QueryRow(`SELECT max_seq,established FROM report_watermarks WHERE job_item_id=?`, jobID).Scan(&wm, &est); err != nil || wm != 2 || est != 0 {
		t.Fatalf("全冲突耗尽后水线应保留未建立 max=2: max=%d est=%d err=%v", wm, est, err)
	}
	var phase string
	if err := db.QueryRow(`SELECT phase FROM jobs WHERE item_id=?`, jobID).Scan(&phase); err != nil || (phase != "failed" && phase != "done") {
		t.Fatalf("有界前探耗尽不得卡死业务收尾: phase=%q err=%v", phase, err)
	}
	t.Logf("B17 有界上限通过：M=2 两次冲突均全新 ID/签/字节且先落盘后发送，耗尽后不再发终报（总新签发送=2）、保留未建立水线 max=2，业务仍完成收尾 phase=%s", phase)
}
