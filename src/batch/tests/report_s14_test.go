package tests

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/NouSart/sump/batch/payloads"
	"github.com/NouSart/sump/batch/server"
	"github.com/NouSart/sump/batch/store"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
)

// S-14 集成验收：B09/B14(batch) 覆盖签一次编码一次、落盘先于发送、跨重启同字节与
// 恢复后续号；B17 覆盖旧任务冲突前探、M 上限和网络不明不换候选；另覆盖 R3 终报启动恢复。
type capturedLedgerReport struct {
	raw     []byte
	payload protocol.AsyncResultPayload
	callID  string
	work    string
	from    spv2.Ref
	to      spv2.Ref
}

type s14Reply struct {
	status    string
	code      string
	message   string
	retryable bool
}

func recordedReply() s14Reply { return s14Reply{status: "recorded"} }

func s14SinkStatus(s string) s14Reply { return s14Reply{status: s} }

func s14SinkError(code string, retryable bool) s14Reply {
	return s14Reply{code: code, message: code + " from sink", retryable: retryable}
}

type s14Sink struct {
	name   string
	srv    *spv2.Server
	http   *httptest.Server
	mu     sync.Mutex
	got    []capturedLedgerReport
	handle func(capturedLedgerReport, int) s14Reply
}

func startS14Sink(t *testing.T, sc *stubCenter, name string, handle func(capturedLedgerReport, int) s14Reply) *s14Sink {
	t.Helper()
	s := &s14Sink{name: name, handle: handle}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "report_result", Shape: spv2.ShapeCall},
			{Name: "cap_verify", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.srv = srv
	srv.Handle("cap_verify", func(_ context.Context, call *spv2.Call) error {
		if call.Frame.Cap == "" {
			return call.Reply(protocol.CapVerifyResult{OK: false})
		}
		return call.Reply(protocol.CapVerifyResult{OK: true, Caps: []string{protocol.CapShell}})
	})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		captured := capturedLedgerReport{
			raw: append([]byte(nil), call.Frame.Body...), callID: call.Frame.CallID,
			work: call.Frame.Work, from: call.Frame.From, to: call.Frame.To,
		}
		_ = protocol.DecodeRaw(captured.raw, &captured.payload)
		s.mu.Lock()
		s.got = append(s.got, captured)
		ordinal := len(s.got)
		handle := s.handle
		s.mu.Unlock()
		reply := handle(captured, ordinal)
		if reply.code != "" {
			return call.ReplyError(reply.code, reply.message, reply.retryable, nil)
		}
		return call.Reply(map[string]string{"status": reply.status})
	})
	s.http = httptest.NewServer(srv.Handler())
	t.Cleanup(s.http.Close)
	registerService(t, sc, name, s.URL(), protocol.CapPortal)
	return s
}

func (s *s14Sink) URL() string {
	return "ws" + strings.TrimPrefix(s.http.URL, "http") + "/spv2"
}

func (s *s14Sink) snapshot() []capturedLedgerReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]capturedLedgerReport, len(s.got))
	copy(out, s.got)
	return out
}

func (s *s14Sink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.got)
}

func (s *s14Sink) waitCount(t *testing.T, want int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if s.count() >= want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("%s 内补报接收数未达到 %d，实际 %d", within, want, s.count())
}

func startS14Batch(t *testing.T, sc *stubCenter, dbPath, keyPath string, over func(*server.Config)) *server.Server {
	t.Helper()
	cfg := batchConfig(t, sc, "batch", dbPath)
	cfg.KeyFile = keyPath
	cfg.ReportSendTimeout = 2 * time.Second
	if over != nil {
		over(&cfg)
	}
	b := server.New(cfg, log.New(testWriter{t}, "[batch] ", 0))
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Shutdown)
	return b
}

func inspectReports(t *testing.T, dbPath, jobID string) []store.Report {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	reports, err := st.ReportsForJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	return reports
}

func inspectWatermark(t *testing.T, dbPath, jobID string) (store.Watermark, bool) {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	wm, ok, err := st.ReportWatermark(jobID)
	if err != nil {
		t.Fatal(err)
	}
	return wm, ok
}

func waitReports(t *testing.T, dbPath, jobID string, within time.Duration, cond func([]store.Report) bool) []store.Report {
	t.Helper()
	deadline := time.Now().Add(within)
	var last []store.Report
	for time.Now().Before(deadline) {
		last = inspectReports(t, dbPath, jobID)
		if cond(last) {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s 内补报库状态未满足条件: %+v", within, last)
	return nil
}

func waitJobTerminal(t *testing.T, sc *stubCenter, b *server.Server, probe *caller, id string, within time.Duration) payloads.BatchStatusResult {
	t.Helper()
	f := &fixture{batch: b, center: sc, probe: probe}
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		s := f.status(t, id)
		if s.Phase == payloads.BatchPhaseDone || s.Phase == payloads.BatchPhaseFailed || s.Phase == payloads.BatchPhaseCancelled {
			return s
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s 内任务未终态，最后状态 %+v", within, f.status(t, id))
	return payloads.BatchStatusResult{}
}

func slowItems(t *testing.T, specs ...struct {
	ms  int
	key bool
}) []payloads.BatchItem {
	t.Helper()
	out := make([]payloads.BatchItem, 0, len(specs))
	for _, sp := range specs {
		out = append(out, payloads.BatchItem{Input: mustRaw(map[string]any{"ms": sp.ms}), Key: sp.key})
	}
	return out
}

func verifyCapturedReport(t *testing.T, b *server.Server, got capturedLedgerReport, wantTarget, wantCallID string) {
	t.Helper()
	p := got.payload
	if got.from.ID != "batch" || got.from.Kind != "service" {
		t.Fatalf("补报发送方应为 batch 服务，实际 %+v", got.from)
	}
	if got.to.ID != wantTarget || got.callID != wantCallID {
		t.Fatalf("补报目标或 call_id 不符: to=%+v call_id=%q", got.to, got.callID)
	}
	if p.ReportID == "" || p.ReportSeq < 1 || p.ItemID == "" || p.Phase == "" {
		t.Fatalf("补报账本字段缺失: %+v", p)
	}
	pub, err := base64.RawURLEncoding.DecodeString(b.PublicKey())
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("读取批服务公钥失败: len=%d err=%v", len(pub), err)
	}
	env := reportsig.Envelope{SigAlg: p.SigAlg, SignerKeyFP: p.SignerKeyFP, Sig: p.Sig}
	if err := reportsig.Verify(pub, reportsig.RawFields{
		Work: got.work, CallID: got.callID, SourceService: got.from.ID,
		ReportID: p.ReportID, ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID,
		RawPhase: p.Phase, Final: p.Final, Text: p.Text, Data: p.Data,
	}, reportsig.RoleOwnerTool, env); err != nil {
		t.Fatalf("真实线上补报验签失败（id=%s seq=%d work=%q）: %v", p.ReportID, p.ReportSeq, got.work, err)
	}
}

func assertSameStoredBody(t *testing.T, r store.Report, got capturedLedgerReport) {
	t.Helper()
	if !bytes.Equal(r.Body, got.raw) {
		var dbPayload, wirePayload protocol.AsyncResultPayload
		_ = protocol.DecodeRaw(r.Body, &dbPayload)
		_ = protocol.DecodeRaw(got.raw, &wirePayload)
		t.Fatalf("SQLite BLOB 与线上原始 Body 不一致: db len=%d text=%d sig=%d payload=%+v；wire len=%d text=%d sig=%d payload=%+v",
			len(r.Body), len(dbPayload.Text), len(dbPayload.Sig), dbPayload, len(got.raw), len(wirePayload.Text), len(wirePayload.Sig), wirePayload)
	}
	if r.ReportID != got.payload.ReportID || r.ReportSeq != int64(got.payload.ReportSeq) {
		t.Fatalf("库内报告标识与线上不一致: db=%s/%d wire=%s/%d", r.ReportID, r.ReportSeq, got.payload.ReportID, got.payload.ReportSeq)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func execRawSQL(t *testing.T, dbPath, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

func removeWatermarkRaw(t *testing.T, dbPath, jobID string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`DELETE FROM report_watermarks WHERE job_item_id = ?`, jobID); err != nil {
		t.Fatal(err)
	}
}

func seededBatchKey(t *testing.T, keyPath string) []byte {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte(base64.RawURLEncoding.EncodeToString(seed)), 0o600); err != nil {
		t.Fatal(err)
	}
	return seed
}

func seedLegacyTerminalFinal(t *testing.T, dbPath, jobID, callID, work, sinkName, reportID, text string, seed []byte, alreadyConflict bool) []byte {
	t.Helper()
	env, err := reportsig.Sign(reportsig.RawFields{
		Work: work, CallID: callID, SourceService: "batch", ReportID: reportID, ReportSeq: 1,
		RemoteItemID: jobID, RawPhase: payloads.BatchPhaseDone, Final: true, Text: text,
	}, reportsig.RoleOwnerTool, seed)
	if err != nil {
		t.Fatal(err)
	}
	bodyRaw, err := protocol.EncodePayload(protocol.AsyncResultPayload{
		ItemID: jobID, Phase: payloads.BatchPhaseDone, Text: text, Final: true,
		ReportID: reportID, ReportSeq: 1, SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: env.Sig,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.CreateJob(jobID, "worker", "ok", "origin", work, payloads.BatchKindOnce,
		store.Route{CallID: callID, ReportKind: "service", ReportID: sinkName},
		store.Policy{Concurrency: 1, TimeoutMS: 5000, OnError: payloads.BatchOnErrorContinue, WakeMode: payloads.BatchWakeAll},
		items(1), now); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	removeWatermarkRaw(t, dbPath, jobID)
	st, err = store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AllocateReport(store.ReportCandidate{
		ReportID: reportID, JobItemID: jobID, Work: work, SourceService: "batch", CallID: callID,
		ReportSeq: 1, Body: bodyRaw, At: now,
	}, &store.ReportFinish{ItemID: jobID, Phase: payloads.BatchPhaseDone, OK: 1, Summary: text, FinishedAt: now}); err != nil {
		t.Fatal(err)
	}
	if alreadyConflict {
		if ok, err := st.FailReport(reportID, spv2.CodeConflict+": seq occupied", now); err != nil || !ok {
			t.Fatalf("预置冲突终态失败: ok=%v err=%v", ok, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return bodyRaw
}

func TestS14LegacyTerminalConflictRecoveryContinuesProbe(t *testing.T) {
	for _, tc := range []struct {
		name             string
		alreadyConflict  bool
		firstReply       s14Reply
		wantFirstAttempt int
	}{
		{name: "startup retry receives conflict then probes next", alreadyConflict: false,
			firstReply: s14SinkError(spv2.CodeConflict, false), wantFirstAttempt: 2},
		{name: "crash after failed conflict resumes probe next startup", alreadyConflict: true,
			wantFirstAttempt: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := startStubCenter(t)
			sink := startS14Sink(t, sc, "ledger-old-term", func(_ capturedLedgerReport, n int) s14Reply {
				if n == 1 && !tc.alreadyConflict {
					return tc.firstReply
				}
				return recordedReply()
			})
			dir := t.TempDir()
			dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
			seed := seededBatchKey(t, keyPath)
			const jobID, callID, work, reportID, text = "old-terminal-job", "call-old-terminal", "w-old-terminal", "old-terminal-r1", "旧任务终报固定字节"
			seededBody := seedLegacyTerminalFinal(t, dbPath, jobID, callID, work, sink.name, reportID, text, seed, tc.alreadyConflict)
			if wm, ok := inspectWatermark(t, dbPath, jobID); !ok || wm.MaxSeq != 1 || wm.Established {
				t.Fatalf("夹具应是旧任务未建立水线: %+v ok=%v", wm, ok)
			}
			b := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
				cfg.ResumeOnStart = false
				cfg.ReportMaxAttempts = 3
				cfg.ReportProbeLimit = 8
			})
			if tc.alreadyConflict {
				sink.waitCount(t, 1, 5*time.Second)
			} else {
				sink.waitCount(t, 2, 5*time.Second)
			}
			reports := waitReports(t, dbPath, jobID, 5*time.Second, func(rs []store.Report) bool {
				return len(rs) == 2 && rs[0].State == store.ReportStateFailed && rs[1].State == store.ReportStateConfirmed
			})
			if reports[0].ReportID != reportID || reports[0].ReportSeq != 1 || reports[0].Attempts != tc.wantFirstAttempt ||
				!strings.Contains(reports[0].LastError, spv2.CodeConflict) || !bytes.Equal(reports[0].Body, seededBody) {
				t.Fatalf("冲突候选应终态失败并保留原字节/尝试数: %+v", reports[0])
			}
			if reports[1].ReportSeq != 2 || reports[1].Attempts != 1 || reports[1].ReportID == reportID {
				t.Fatalf("冲突后续探必须全新 ID、水线+1: %+v", reports[1])
			}
			got := sink.snapshot()
			wantFrames := 2
			if tc.alreadyConflict {
				wantFrames = 1
			}
			if len(got) != wantFrames {
				t.Fatalf("补报帧数不符: got=%d want=%d", len(got), wantFrames)
			}
			var nextFrame capturedLedgerReport
			if tc.alreadyConflict {
				nextFrame = got[0]
				if got[0].payload.ReportSeq != 2 || got[0].payload.ReportID != reports[1].ReportID {
					t.Fatalf("应在无 unconfirmed 的 failed conflict 上续探 seq=2: %+v", got[0].payload)
				}
			} else {
				if got[0].payload.ReportID != reportID || got[0].payload.ReportSeq != 1 || !bytes.Equal(got[0].raw, seededBody) {
					t.Fatalf("首次恢复应重发旧候选原字节: %+v", got[0].payload)
				}
				verifyCapturedReport(t, b, got[0], sink.name, callID)
				assertSameStoredBody(t, reports[0], got[0])
				nextFrame = got[1]
			}
			for _, c := range []capturedLedgerReport{nextFrame} {
				if c.payload.Phase != payloads.BatchPhaseDone || !c.payload.Final || c.payload.Text != text {
					t.Fatalf("续探候选必须保持原终报语义: %+v", c.payload)
				}
				verifyCapturedReport(t, b, c, sink.name, callID)
			}
			assertSameStoredBody(t, reports[1], nextFrame)
			if reports[0].ReportID == nextFrame.payload.ReportID || bytes.Equal(seededBody, nextFrame.raw) {
				t.Fatal("冲突推进必须换全新 report_id 并重签、重编码")
			}
			wm, ok := inspectWatermark(t, dbPath, jobID)
			if !ok || wm.MaxSeq != 2 || !wm.Established {
				t.Fatalf("续探明确接受后应建立到 seq=2 的水线: %+v ok=%v", wm, ok)
			}
			job, ok, err := func() (store.Job, bool, error) {
				st, err := store.Open(dbPath)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				return st.Job(jobID)
			}()
			if err != nil || !ok || job.Phase != payloads.BatchPhaseDone || job.Ok != 1 {
				t.Fatalf("终报恢复不得改写已完成业务: job=%+v ok=%v err=%v", job, ok, err)
			}
		})
	}
}

func TestS14StoredPausedCancelPersistsAndSendsFinal(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-cancel", func(_ capturedLedgerReport, _ int) s14Reply { return recordedReply() })
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	b1 := startS14Batch(t, sc, dbPath, keyPath, nil)
	origin1 := startCaller(t, sc, "origin-s14-cancel-1", b1.WsURL(), nil)
	reportTo := spv2.ServiceRef(sink.name)
	items := slowItems(t,
		struct {
			ms  int
			key bool
		}{1500, false},
		struct {
			ms  int
			key bool
		}{10, false},
	)
	res := dispatchRun(t, origin1.client, runFrame(t, "w-s14-cancel", "origin-s14-cancel-1", "call-s14-cancel", "", &reportTo,
		payloads.BatchRunPayload{Service: "worker", Action: "slow", Items: items, Concurrency: 1}))
	sink.waitCount(t, 1, 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	b1.Shutdown()
	origin1.client.Close()

	b2 := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) { cfg.ResumeOnStart = false })
	origin2 := startCaller(t, sc, "origin-s14-cancel-2", b2.WsURL(), nil)
	f := &fixture{batch: b2, center: sc, probe: origin2}
	if st := f.status(t, res.ItemID); st.Phase != payloads.BatchPhasePaused {
		t.Fatalf("重启后任务应先处于 paused，实际 %+v", st)
	}
	f.control(t, payloads.BatchControlPayload{Op: payloads.BatchOpCancel, ItemID: res.ItemID})
	sink.waitCount(t, 2, 5*time.Second)
	status := waitJobTerminal(t, sc, b2, origin2, res.ItemID, 5*time.Second)
	if status.Phase != payloads.BatchPhaseCancelled || status.Failed != 1 || status.Skipped != 1 || status.Ok != 0 {
		t.Fatalf("持久暂停任务取消后的业务终态不符: %+v", status)
	}
	reports := waitReports(t, dbPath, res.ItemID, 5*time.Second, func(rs []store.Report) bool {
		return len(rs) == 2 && rs[0].State == store.ReportStateConfirmed && rs[1].State == store.ReportStateConfirmed
	})
	got := sink.snapshot()
	if len(got) != 2 || got[1].payload.Phase != payloads.BatchPhaseCancelled || !got[1].payload.Final ||
		got[1].payload.ReportSeq != 2 || reports[1].ReportSeq != 2 {
		t.Fatalf("持久暂停任务取消必须走终报落盘并发送: got=%+v reports=%+v", got, reports)
	}
	for _, c := range got {
		verifyCapturedReport(t, b2, c, sink.name, "call-s14-cancel")
	}
	assertSameStoredBody(t, reports[1], got[1])
	wm, ok := inspectWatermark(t, dbPath, res.ItemID)
	if !ok || wm.MaxSeq != 2 || !wm.Established {
		t.Fatalf("取消终报应推进水线: %+v ok=%v", wm, ok)
	}
}

func TestS14AutoResumeResendsSameBytesAndContinuesWatermark(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-auto", func(_ capturedLedgerReport, n int) s14Reply {
		if n == 1 {
			return s14SinkStatus("receipt_pending")
		}
		return recordedReply()
	})
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	b1 := startS14Batch(t, sc, dbPath, keyPath, nil)
	origin1 := startCaller(t, sc, "origin-s14-auto-1", b1.WsURL(), nil)
	reportTo := spv2.ServiceRef(sink.name)
	items := slowItems(t,
		struct {
			ms  int
			key bool
		}{1500, false},
		struct {
			ms  int
			key bool
		}{10, true},
		struct {
			ms  int
			key bool
		}{10, false},
	)
	res := dispatchRun(t, origin1.client, runFrame(t, "w-s14-auto", "origin-s14-auto-1", "call-s14-auto", "", &reportTo,
		payloads.BatchRunPayload{Service: "worker", Action: "slow", Items: items, Concurrency: 1,
			Wake: payloads.BatchWakePolicy{Mode: payloads.BatchWakeKey}}))
	sink.waitCount(t, 1, 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	initial := inspectReports(t, dbPath, res.ItemID)
	if len(initial) != 1 || initial[0].State != store.ReportStateUnconfirmed || initial[0].Attempts != 1 ||
		initial[0].ReportSeq != 1 {
		t.Fatalf("首次落盘应先为 seq=1/unconfirmed/attempts=1: %+v", initial)
	}
	b1.Shutdown()
	origin1.client.Close()

	b2 := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
		cfg.ResumeOnStart = true
		cfg.ReportMaxAttempts = 3
		cfg.ReportProbeLimit = 8
	})
	sink.waitCount(t, 4, 15*time.Second)
	origin2 := startCaller(t, sc, "origin-s14-auto-2", b2.WsURL(), nil)
	status := waitJobTerminal(t, sc, b2, origin2, res.ItemID, 10*time.Second)
	if status.Phase != payloads.BatchPhaseFailed || status.Ok+status.Failed+status.Skipped != 3 {
		t.Fatalf("重启自动恢复后的业务终态不符: %+v", status)
	}
	reports := waitReports(t, dbPath, res.ItemID, 5*time.Second, func(rs []store.Report) bool {
		return len(rs) == 3 && rs[0].State == store.ReportStateConfirmed && rs[1].State == store.ReportStateConfirmed && rs[2].State == store.ReportStateConfirmed
	})
	got := sink.snapshot()
	if len(got) != 4 {
		t.Fatalf("应收到 accepted(未知)+accepted(恢复)+progress+final 共 4 帧，实际 %d", len(got))
	}

	if !bytes.Equal(got[0].raw, got[1].raw) || got[0].payload.ReportID != got[1].payload.ReportID ||
		got[0].payload.ReportSeq != 1 || got[1].payload.ReportSeq != 1 || got[0].callID != "call-s14-auto" ||
		got[1].callID != "call-s14-auto" || got[0].work != got[1].work {
		t.Fatalf("跨重启恢复未原样复用固定字节/ID/seq/work/call_id: first=%+v second=%+v", got[0], got[1])
	}
	if got[2].payload.Phase != payloads.BatchPhaseProgress || got[2].payload.ReportSeq != 2 ||
		got[3].payload.Phase != payloads.BatchPhaseFailed || !got[3].payload.Final || got[3].payload.ReportSeq != 3 {
		t.Fatalf("恢复后新进展/终态序号或内容不符: progress=%+v final=%+v", got[2].payload, got[3].payload)
	}
	ids := map[string]bool{}
	for i, c := range got {
		verifyCapturedReport(t, b2, c, sink.name, "call-s14-auto")
		ids[c.payload.ReportID] = true
		if i <= 1 {
			assertSameStoredBody(t, reports[0], c)
		} else {
			assertSameStoredBody(t, reports[i-1], c)
		}
	}
	if ids[got[2].payload.ReportID] == false || got[2].payload.ReportID == got[0].payload.ReportID ||
		got[3].payload.ReportID == got[2].payload.ReportID {
		t.Fatalf("不同报告必须使用全新 report_id: %+v", got)
	}
	if reports[0].Attempts != 2 || reports[1].Attempts != 1 || reports[2].Attempts != 1 {
		t.Fatalf("恢复重发后的尝试数不符: %+v", reports)
	}
	wm, ok := inspectWatermark(t, dbPath, res.ItemID)
	if !ok || wm.MaxSeq != 3 || !wm.Established {
		t.Fatalf("恢复后水线应延续到 3 且已建立: wm=%+v ok=%v", wm, ok)
	}
	if got[3].payload.ReportID != reports[2].ReportID || !bytes.Equal(got[3].raw, reports[2].Body) {
		t.Fatal("恢复后终报线上字节与库内固定字节不一致")
	}
}

func TestS14ManualResumeAfterRestartUsesSameRecovery(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-manual", func(_ capturedLedgerReport, n int) s14Reply {
		if n <= 2 {
			return s14SinkStatus("receipt_pending")
		}
		return recordedReply()
	})
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	b1 := startS14Batch(t, sc, dbPath, keyPath, nil)
	origin1 := startCaller(t, sc, "origin-s14-manual-1", b1.WsURL(), nil)
	reportTo := spv2.ServiceRef(sink.name)
	items := slowItems(t,
		struct {
			ms  int
			key bool
		}{1500, false},
		struct {
			ms  int
			key bool
		}{10, true},
		struct {
			ms  int
			key bool
		}{10, false},
	)
	res := dispatchRun(t, origin1.client, runFrame(t, "w-s14-manual", "origin-s14-manual-1", "call-s14-manual", "", &reportTo,
		payloads.BatchRunPayload{Service: "worker", Action: "slow", Items: items, Concurrency: 1,
			Wake: payloads.BatchWakePolicy{Mode: payloads.BatchWakeKey}}))
	sink.waitCount(t, 1, 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	b1.Shutdown()
	origin1.client.Close()

	b2 := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
		cfg.ResumeOnStart = false
		cfg.ReportMaxAttempts = 3
	})
	sink.waitCount(t, 2, 5*time.Second)
	if wm, ok := inspectWatermark(t, dbPath, res.ItemID); !ok || wm.MaxSeq != 1 {
		t.Fatalf("暂停态启动扫描不应换号: wm=%+v ok=%v", wm, ok)
	}
	origin2 := startCaller(t, sc, "origin-s14-manual-2", b2.WsURL(), nil)
	f := &fixture{batch: b2, center: sc, probe: origin2}
	if st := f.status(t, res.ItemID); st.Phase != payloads.BatchPhasePaused {
		t.Fatalf("默认重启应保持 paused，实际 %+v", st)
	}
	f.control(t, payloads.BatchControlPayload{Op: payloads.BatchOpResume, ItemID: res.ItemID})
	sink.waitCount(t, 5, 15*time.Second)
	status := waitJobTerminal(t, sc, b2, origin2, res.ItemID, 10*time.Second)
	if status.Phase != payloads.BatchPhaseFailed || status.Ok+status.Failed+status.Skipped != 3 {
		t.Fatalf("人工 resume 后业务终态不符: %+v", status)
	}
	reports := waitReports(t, dbPath, res.ItemID, 5*time.Second, func(rs []store.Report) bool {
		return len(rs) == 3 && rs[0].State == store.ReportStateConfirmed && rs[1].State == store.ReportStateConfirmed && rs[2].State == store.ReportStateConfirmed
	})
	got := sink.snapshot()
	if len(got) != 5 {
		t.Fatalf("应收到 accepted 三次（初发/启动扫描/人工恢复）+progress+final，实际 %d", len(got))
	}
	for i := 0; i < 3; i++ {
		if !bytes.Equal(got[0].raw, got[i].raw) || got[i].payload.ReportID != got[0].payload.ReportID ||
			got[i].payload.ReportSeq != 1 || got[i].payload.Phase != payloads.BatchPhaseAccepted {
			t.Fatalf("第 %d 次 accepted 未复用同一固定字节/ID/seq: %+v", i+1, got[i].payload)
		}
	}
	if got[3].payload.Phase != payloads.BatchPhaseProgress || got[3].payload.ReportSeq != 2 ||
		got[4].payload.ReportSeq != 3 || !got[4].payload.Final {
		t.Fatalf("人工恢复后的新进展/终报序号不符: progress=%+v final=%+v", got[3].payload, got[4].payload)
	}
	for _, c := range got {
		verifyCapturedReport(t, b2, c, sink.name, "call-s14-manual")
	}
	if reports[0].Attempts != 3 || reports[0].State != store.ReportStateConfirmed {
		t.Fatalf("accepted 应在第三次尝试明确确认: %+v", reports[0])
	}
	assertSameStoredBody(t, reports[0], got[0])
	wm, ok := inspectWatermark(t, dbPath, res.ItemID)
	if !ok || wm.MaxSeq != 3 || !wm.Established {
		t.Fatalf("人工恢复后水线应延续到 3: %+v ok=%v", wm, ok)
	}
}

func TestS14TerminalReportUnconfirmedRecoversOnStartup(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-terminal", func(_ capturedLedgerReport, n int) s14Reply {
		switch n {
		case 1:
			return recordedReply()
		case 2:
			return s14SinkStatus("receipt_pending")
		default:
			return recordedReply()
		}
	})
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	b1 := startS14Batch(t, sc, dbPath, keyPath, nil)
	origin1 := startCaller(t, sc, "origin-s14-terminal-1", b1.WsURL(), nil)
	reportTo := spv2.ServiceRef(sink.name)
	res := dispatchRun(t, origin1.client, runFrame(t, "w-s14-terminal", "origin-s14-terminal-1", "call-s14-terminal", "", &reportTo,
		payloads.BatchRunPayload{Service: "worker", Action: "ok", Items: items(2), Concurrency: 2}))
	sink.waitCount(t, 2, 5*time.Second)
	before := waitReports(t, dbPath, res.ItemID, 5*time.Second, func(rs []store.Report) bool {
		return len(rs) == 2 && rs[1].State == store.ReportStateUnconfirmed && rs[1].Attempts == 1
	})
	jobBefore, ok, err := func() (store.Job, bool, error) {
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		return st.Job(res.ItemID)
	}()
	if err != nil || !ok || jobBefore.Phase != payloads.BatchPhaseDone || jobBefore.FinishedAt.IsZero() {
		t.Fatalf("终报未确认时任务仍应已如实落终态: job=%+v ok=%v err=%v", jobBefore, ok, err)
	}
	b1.Shutdown()
	origin1.client.Close()

	b2 := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
		cfg.ResumeOnStart = false
	})
	sink.waitCount(t, 3, 5*time.Second)
	reports := waitReports(t, dbPath, res.ItemID, 5*time.Second, func(rs []store.Report) bool {
		return len(rs) == 2 && rs[1].State == store.ReportStateConfirmed && rs[1].Attempts == 2
	})
	got := sink.snapshot()
	if len(got) != 3 || !bytes.Equal(got[1].raw, got[2].raw) || got[1].payload.ReportID != got[2].payload.ReportID ||
		got[2].payload.ReportSeq != 2 || !got[2].payload.Final || !bytes.Equal(before[1].Body, got[2].raw) {
		t.Fatalf("启动扫描未原样重发已完成任务的未确认终报: before=%+v after=%+v", got[1].payload, got[2].payload)
	}
	for _, c := range got {
		verifyCapturedReport(t, b2, c, sink.name, "call-s14-terminal")
	}
	assertSameStoredBody(t, reports[1], got[1])
	assertSameStoredBody(t, reports[1], got[2])
	jobAfter, ok, err := func() (store.Job, bool, error) {
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		return st.Job(res.ItemID)
	}()
	if err != nil || !ok || jobAfter.Phase != payloads.BatchPhaseDone || !jobAfter.FinishedAt.Equal(jobBefore.FinishedAt) {
		t.Fatalf("重发终报不得更改业务终态/完成时间: before=%+v after=%+v err=%v", jobBefore, jobAfter, err)
	}
}

func TestS14AttemptsExhaustionIsPersistentAndBounded(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-exhaust", func(_ capturedLedgerReport, _ int) s14Reply {
		return s14SinkStatus("receipt_pending")
	})
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	b1 := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) { cfg.ReportMaxAttempts = 2 })
	origin1 := startCaller(t, sc, "origin-s14-exhaust-1", b1.WsURL(), nil)
	reportTo := spv2.ServiceRef(sink.name)
	items := slowItems(t,
		struct {
			ms  int
			key bool
		}{1500, false},
		struct {
			ms  int
			key bool
		}{10, false},
	)
	res := dispatchRun(t, origin1.client, runFrame(t, "w-s14-exhaust", "origin-s14-exhaust-1", "call-s14-exhaust", "", &reportTo,
		payloads.BatchRunPayload{Service: "worker", Action: "slow", Items: items, Concurrency: 1}))
	sink.waitCount(t, 1, 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	b1.Shutdown()
	origin1.client.Close()

	b2 := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
		cfg.ResumeOnStart = true
		cfg.ReportMaxAttempts = 2
	})
	sink.waitCount(t, 3, 10*time.Second)
	origin2 := startCaller(t, sc, "origin-s14-exhaust-2", b2.WsURL(), nil)
	status := waitJobTerminal(t, sc, b2, origin2, res.ItemID, 10*time.Second)
	if status.Phase != payloads.BatchPhaseFailed || status.Ok+status.Failed+status.Skipped != 2 {
		t.Fatalf("第二次启动后业务终态不符: %+v", status)
	}
	reports := waitReports(t, dbPath, res.ItemID, 5*time.Second, func(rs []store.Report) bool {
		return len(rs) == 2 && rs[0].State == store.ReportStateDeliveryUnknown && rs[1].State == store.ReportStateUnconfirmed
	})
	if reports[0].Attempts != 2 || reports[1].Attempts != 1 || !strings.Contains(reports[0].LastError, "L2 缺口") {
		t.Fatalf("尝试耗尽后状态不符: %+v", reports)
	}
	got := sink.snapshot()
	if len(got) != 3 || got[0].payload.ReportID != got[1].payload.ReportID || got[0].payload.ReportSeq != 1 ||
		!bytes.Equal(got[0].raw, got[1].raw) {
		t.Fatalf("accepted 初发+恢复各一次应同字节，终报应另起 seq=2: %+v", got)
	}
	b2.Shutdown()

	b3 := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
		cfg.ResumeOnStart = true
		cfg.ReportMaxAttempts = 2
	})
	sink.waitCount(t, 4, 5*time.Second)
	reports = waitReports(t, dbPath, res.ItemID, 5*time.Second, func(rs []store.Report) bool {
		return len(rs) == 2 && rs[0].State == store.ReportStateDeliveryUnknown && rs[1].State == store.ReportStateDeliveryUnknown
	})
	if reports[0].Attempts != 2 || reports[1].Attempts != 2 {
		t.Fatalf("最终尝试数必须停在 R=2: %+v", reports)
	}
	got = sink.snapshot()
	if len(got) != 4 || got[3].payload.ReportID != got[2].payload.ReportID || got[3].payload.ReportSeq != 2 ||
		!bytes.Equal(got[2].raw, got[3].raw) {
		t.Fatalf("终报恢复应复用同字节且只再试一次: %+v", got)
	}
	b3.Shutdown()
	countAtStop := sink.count()
	b4 := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) { cfg.ReportMaxAttempts = 2 })
	time.Sleep(250 * time.Millisecond)
	if sink.count() != countAtStop || sink.count() != 4 {
		t.Fatalf("delivery_unknown 不得在后续重启继续发送: before=%d after=%d", countAtStop, sink.count())
	}
	reports = inspectReports(t, dbPath, res.ItemID)
	if len(reports) != 2 || reports[0].Attempts != 2 || reports[1].Attempts != 2 {
		t.Fatalf("后续重启不得再消耗尝试或生成候选: %+v", reports)
	}
	for _, r := range reports {
		if len(r.Body) == 0 {
			t.Fatalf("投递未知必须保留固定字节: %+v", r)
		}
	}
	_ = b4
}

func TestS14ManagedReceiptClassificationPersistsWithoutChangingTaskOutcome(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reply      s14Reply
		wantState  string
		wantReason string
	}{
		{name: "deterministic nonretryable rejection", reply: s14SinkError(spv2.CodeInvalidArgument, false),
			wantState: store.ReportStateFailed, wantReason: spv2.CodeInvalidArgument},
		{name: "retryable error stays unconfirmed", reply: s14SinkError(spv2.CodeUnavailable, true),
			wantState: store.ReportStateUnconfirmed, wantReason: spv2.CodeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := startStubCenter(t)
			startTarget(t, sc)
			sink := startS14Sink(t, sc, "ledger-classify", func(_ capturedLedgerReport, n int) s14Reply {
				if n == 1 {
					return tc.reply
				}
				return recordedReply()
			})
			dir := t.TempDir()
			dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
			b := startS14Batch(t, sc, dbPath, keyPath, nil)
			origin := startCaller(t, sc, "origin-s14-classify", b.WsURL(), nil)
			reportTo := spv2.ServiceRef(sink.name)
			res := dispatchRun(t, origin.client, runFrame(t, "w-s14-classify", "origin-s14-classify", "call-s14-classify", "", &reportTo,
				payloads.BatchRunPayload{Service: "worker", Action: "ok", Items: items(1), Concurrency: 1}))
			sink.waitCount(t, 2, 5*time.Second)
			status := waitJobTerminal(t, sc, b, origin, res.ItemID, 5*time.Second)
			if status.Phase != payloads.BatchPhaseDone || status.Ok != 1 {
				t.Fatalf("补报回执分类不得改写任务执行终态: %+v", status)
			}
			reports := waitReports(t, dbPath, res.ItemID, 5*time.Second, func(rs []store.Report) bool {
				return len(rs) == 2 && rs[0].State == tc.wantState && rs[1].State == store.ReportStateConfirmed
			})
			if reports[0].Attempts != 1 || !strings.Contains(reports[0].LastError, tc.wantReason) ||
				reports[0].ReportSeq != 1 || reports[1].ReportSeq != 2 || reports[1].Attempts != 1 {
				t.Fatalf("分类持久化状态/水线延续不符: %+v", reports)
			}
			got := sink.snapshot()
			for _, c := range got {
				verifyCapturedReport(t, b, c, sink.name, "call-s14-classify")
			}
			assertSameStoredBody(t, reports[0], got[0])
			assertSameStoredBody(t, reports[1], got[1])
			wm, ok := inspectWatermark(t, dbPath, res.ItemID)
			if !ok || wm.MaxSeq != 2 || !wm.Established {
				t.Fatalf("回执分类不应回收或扰乱水线: %+v ok=%v", wm, ok)
			}
		})
	}
}

func TestS14TerminalOutboxFailureStillFinishesBusinessAndLeavesGap(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-term-fail", func(_ capturedLedgerReport, _ int) s14Reply { return recordedReply() })
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	const jobID = "terminal-outbox-fail-job"
	items := slowItems(t, struct {
		ms  int
		key bool
	}{10, false})
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.CreateJob(jobID, "worker", "slow", "origin", "w-term-fail", payloads.BatchKindOnce,
		store.Route{CallID: "call-term-fail", ReportKind: "service", ReportID: sink.name},
		store.Policy{Concurrency: 1, TimeoutMS: 5000, OnError: payloads.BatchOnErrorContinue, WakeMode: payloads.BatchWakeAll},
		items, now); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkStarted(jobID, now); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	execRawSQL(t, dbPath, `CREATE TRIGGER reject_terminal_outbox BEFORE INSERT ON report_outbox
WHEN NEW.job_item_id = '`+jobID+`' BEGIN SELECT RAISE(ABORT, 'outbox persistence boom'); END`)
	b := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) { cfg.ResumeOnStart = true })
	origin := startCaller(t, sc, "origin-term-fail", b.WsURL(), nil)
	status := waitJobTerminal(t, sc, b, origin, jobID, 10*time.Second)
	if status.Phase != payloads.BatchPhaseDone || status.Ok != 1 || status.Failed != 0 {
		t.Fatalf("终报持久化失败不得伪成功补报或阻断业务终态: %+v", status)
	}
	time.Sleep(150 * time.Millisecond)
	if sink.count() != 0 {
		t.Fatalf("终报未持久化成功不得发送帧: %d", sink.count())
	}
	if reports := inspectReports(t, dbPath, jobID); len(reports) != 0 {
		t.Fatalf("outbox 写失败应整体回滚，不留半条补报: %+v", reports)
	}
}

func TestS14CommittedUnsentReportConsumesAttemptConservatively(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxAttempts  int
		wantSent     int
		wantState    string
		wantAttempts int
	}{
		{name: "R=3 permits one recovery resend", maxAttempts: 3, wantSent: 1, wantState: store.ReportStateConfirmed, wantAttempts: 2},
		{name: "R=1 already exhausted before send", maxAttempts: 1, wantSent: 0, wantState: store.ReportStateDeliveryUnknown, wantAttempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := startStubCenter(t)
			sink := startS14Sink(t, sc, "ledger-crash", func(_ capturedLedgerReport, _ int) s14Reply { return recordedReply() })
			dir := t.TempDir()
			dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
			jobID := "committed-unsent-job"
			reportID := "committed-unsent-report"
			bodyRaw, err := protocol.EncodePayload(protocol.AsyncResultPayload{
				ItemID: jobID, Phase: payloads.BatchPhaseDone, Text: "提交后的终报", Final: true,
				ReportID: reportID, ReportSeq: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			if err := st.CreateJob(jobID, "worker", "ok", "origin", "w-committed-unsent", "once",
				store.Route{CallID: "call-committed-unsent", ReportKind: "service", ReportID: sink.name},
				store.Policy{Concurrency: 1, TimeoutMS: 5000, OnError: payloads.BatchOnErrorContinue, WakeMode: payloads.BatchWakeAll},
				items(1), now); err != nil {
				t.Fatal(err)
			}
			if _, err := st.AllocateReport(store.ReportCandidate{
				ReportID: reportID, JobItemID: jobID, Work: "w-committed-unsent", SourceService: "batch",
				CallID: "call-committed-unsent", ReportSeq: 1, Body: bodyRaw, At: now,
			}, &store.ReportFinish{ItemID: jobID, Phase: payloads.BatchPhaseDone, OK: 1, Summary: "done", FinishedAt: now}); err != nil {
				t.Fatal(err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			// 此刻就是「事务已提交、首次网络发送尚未发生」的崩溃窗口：attempts 已经保守计 1。
			b := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
				cfg.ResumeOnStart = false
				cfg.ReportMaxAttempts = tc.maxAttempts
			})
			if tc.wantSent > 0 {
				sink.waitCount(t, tc.wantSent, 5*time.Second)
			} else {
				time.Sleep(200 * time.Millisecond)
			}
			if sink.count() != tc.wantSent {
				t.Fatalf("崩溃窗口恢复发送次数不符: got=%d want=%d", sink.count(), tc.wantSent)
			}
			if tc.wantSent > 0 {
				got := sink.snapshot()[0]
				if !bytes.Equal(got.raw, bodyRaw) || got.payload.ReportID != reportID || got.callID != "call-committed-unsent" ||
					got.work != "w-committed-unsent" {
					t.Fatalf("恢复未原样发送已落盘固定字节: %+v", got)
				}
			}
			reports := inspectReports(t, dbPath, jobID)
			if len(reports) != 1 || reports[0].State != tc.wantState || reports[0].Attempts != tc.wantAttempts ||
				!bytes.Equal(reports[0].Body, bodyRaw) {
				t.Fatalf("提交后未发送的首次尝试应保守计入 R: %+v", reports)
			}
			_ = b
		})
	}
}

func precreateOldJob(t *testing.T, dbPath, jobID, callID, work, sinkName string, items []payloads.BatchItem, wake string) {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.CreateJob(jobID, "worker", "slow", "origin", work, payloads.BatchKindOnce,
		store.Route{CallID: callID, ReportKind: "service", ReportID: sinkName},
		store.Policy{Concurrency: 1, TimeoutMS: 5000, OnError: payloads.BatchOnErrorContinue, WakeMode: wake},
		items, now); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkStarted(jobID, now); err != nil {
		t.Fatal(err)
	}
	job, _, _ := st.Job(jobID)
	pending, _ := st.PendingItems(jobID)
	if job.KeyTotal != 1 || job.WakeMode != wake || len(pending) != 2 || !pending[0].Key || pending[1].Key {
		t.Fatalf("旧任务夹具的唤醒策略不符: job=%+v pending=%+v", job, pending)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	removeWatermarkRaw(t, dbPath, jobID)
}

func TestS14LegacyProbeAdvancesOnlyOnConflictAndPersistsEstablished(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-old-conflict", func(_ capturedLedgerReport, n int) s14Reply {
		if n == 1 {
			return s14SinkError(spv2.CodeConflict, false)
		}
		return recordedReply()
	})
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	const jobID, callID, work = "old-conflict-job", "call-old-conflict", "w-old-conflict"
	items := slowItems(t,
		struct {
			ms  int
			key bool
		}{20, true},
		struct {
			ms  int
			key bool
		}{20, false},
	)
	precreateOldJob(t, dbPath, jobID, callID, work, sink.name, items, payloads.BatchWakeKey)
	if wm, ok := inspectWatermark(t, dbPath, jobID); ok {
		t.Fatalf("旧任务夹具必须没有水线行: %+v", wm)
	}
	b := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) { cfg.ResumeOnStart = true })
	sink.waitCount(t, 3, 10*time.Second)
	origin := startCaller(t, sc, "origin-old-conflict", b.WsURL(), nil)
	status := waitJobTerminal(t, sc, b, origin, jobID, 10*time.Second)
	if status.Phase != payloads.BatchPhaseDone {
		t.Fatalf("旧任务业务应正常完成，实际 %+v", status)
	}
	reports := waitReports(t, dbPath, jobID, 5*time.Second, func(rs []store.Report) bool {
		return len(rs) == 3 && rs[0].State == store.ReportStateFailed && rs[1].State == store.ReportStateConfirmed && rs[2].State == store.ReportStateConfirmed
	})
	got := sink.snapshot()
	if len(got) != 3 {
		t.Fatalf("旧任务冲突后应继续同一新报告的下一候选，再发终报，共 3 帧，实际 %d", len(got))
	}
	for i := 0; i < 2; i++ {
		if got[i].payload.Phase != payloads.BatchPhaseProgress || got[i].payload.ReportSeq != i+1 {
			t.Fatalf("前探候选 %d 的 phase/seq 不符: %+v", i+1, got[i].payload)
		}
	}
	if got[0].payload.ReportID == got[1].payload.ReportID || bytes.Equal(got[0].raw, got[1].raw) {
		t.Fatal("冲突推进的每个候选必须使用全新 report_id、重签并重新编码")
	}
	if got[2].payload.Phase != payloads.BatchPhaseDone || !got[2].payload.Final || got[2].payload.ReportSeq != 3 ||
		got[2].payload.ReportID == got[1].payload.ReportID {
		t.Fatalf("首次明确接受后新终报应取水线+1=3 且全新 ID: %+v", got[2].payload)
	}
	ids := map[string]bool{}
	for i, c := range got {
		verifyCapturedReport(t, b, c, sink.name, callID)
		if c.work != work {
			t.Fatalf("线上 work=%q，应与恢复任务一致 %q", c.work, work)
		}
		if ids[c.payload.ReportID] {
			t.Fatalf("report_id 重复: %s", c.payload.ReportID)
		}
		ids[c.payload.ReportID] = true
		assertSameStoredBody(t, reports[i], c)
	}
	if reports[0].Attempts != 1 || !strings.Contains(reports[0].LastError, spv2.CodeConflict) {
		t.Fatalf("冲突候选应终态 failed 并保留 code/reason: %+v", reports[0])
	}
	wm, ok := inspectWatermark(t, dbPath, jobID)
	if !ok || wm.MaxSeq != 3 || !wm.Established || wm.CallID != callID {
		t.Fatalf("首次成功后水线应建立并延续到 3: %+v ok=%v", wm, ok)
	}
}

func TestS14LegacyProbeStopsAtMConflictsWithoutInfiniteSend(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-old-limit", func(_ capturedLedgerReport, _ int) s14Reply {
		return s14SinkError(spv2.CodeConflict, false)
	})
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	const jobID, callID, work = "old-limit-job", "call-old-limit", "w-old-limit"
	items := slowItems(t,
		struct {
			ms  int
			key bool
		}{20, true},
		struct {
			ms  int
			key bool
		}{20, false},
	)
	precreateOldJob(t, dbPath, jobID, callID, work, sink.name, items, payloads.BatchWakeKey)
	b := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
		cfg.ResumeOnStart = true
		cfg.ReportProbeLimit = 2
	})
	sink.waitCount(t, 2, 10*time.Second)
	origin := startCaller(t, sc, "origin-old-limit", b.WsURL(), nil)
	status := waitJobTerminal(t, sc, b, origin, jobID, 10*time.Second)
	if status.Phase != payloads.BatchPhaseDone {
		t.Fatalf("前探耗尽不应改写业务终态，实际 %+v", status)
	}
	time.Sleep(250 * time.Millisecond)
	if sink.count() != 2 {
		t.Fatalf("M=2 全部冲突后不得继续发送（含后续终报重试）: %d", sink.count())
	}
	reports := inspectReports(t, dbPath, jobID)
	if len(reports) != 2 || reports[0].ReportSeq != 1 || reports[1].ReportSeq != 2 ||
		reports[0].State != store.ReportStateFailed || reports[1].State != store.ReportStateFailed ||
		!strings.Contains(reports[0].LastError, spv2.CodeConflict) || !strings.Contains(reports[1].LastError, spv2.CodeConflict) {
		t.Fatalf("M 耗尽后应仅保留两个终态失败候选: %+v", reports)
	}
	got := sink.snapshot()
	for i, c := range got {
		verifyCapturedReport(t, b, c, sink.name, callID)
		assertSameStoredBody(t, reports[i], c)
		if c.payload.ReportSeq != i+1 || c.payload.Phase != payloads.BatchPhaseProgress {
			t.Fatalf("前探候选 %d 不符: %+v", i+1, c.payload)
		}
	}
	if bytes.Equal(got[0].raw, got[1].raw) || got[0].payload.ReportID == got[1].payload.ReportID {
		t.Fatal("M 次前探的每个候选必须全新 ID/签/字节")
	}
	wm, ok := inspectWatermark(t, dbPath, jobID)
	if !ok || wm.MaxSeq != 2 || wm.Established {
		t.Fatalf("全冲突耗尽后应保留未建立水线 max=2: %+v ok=%v", wm, ok)
	}
}

func TestS14LegacyUncertainKeepsSameCandidateAcrossRestartAndNewReports(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	sink := startS14Sink(t, sc, "ledger-old-unknown", func(_ capturedLedgerReport, _ int) s14Reply {
		return s14SinkStatus("receipt_pending")
	})
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "batch.db"), filepath.Join(dir, "batch.key")
	seed := seededBatchKey(t, keyPath)
	const jobID, callID, work, reportID = "old-unknown-job", "call-old-unknown", "w-old-unknown", "old-fixed-r1"
	items := slowItems(t,
		struct {
			ms  int
			key bool
		}{20, true},
		struct {
			ms  int
			key bool
		}{20, false},
	)
	precreateOldJob(t, dbPath, jobID, callID, work, sink.name, items, payloads.BatchWakeKey)
	env, err := reportsig.Sign(reportsig.RawFields{
		Work: work, CallID: callID, SourceService: "batch", ReportID: reportID, ReportSeq: 1,
		RemoteItemID: jobID, RawPhase: payloads.BatchPhaseProgress, Final: false, Text: "旧任务首次候选",
	}, reportsig.RoleOwnerTool, seed)
	if err != nil {
		t.Fatal(err)
	}
	bodyRaw, err := protocol.EncodePayload(protocol.AsyncResultPayload{
		ItemID: jobID, Phase: payloads.BatchPhaseProgress, Text: "旧任务首次候选",
		ReportID: reportID, ReportSeq: 1, SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: env.Sig,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AllocateReport(store.ReportCandidate{
		ReportID: reportID, JobItemID: jobID, Work: work, SourceService: "batch", CallID: callID,
		ReportSeq: 1, Body: bodyRaw, At: time.Now(),
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if wm, ok := inspectWatermark(t, dbPath, jobID); !ok || wm.MaxSeq != 1 || wm.Established {
		t.Fatalf("旧任务首次落候选应为未建立水线: %+v ok=%v", wm, ok)
	}

	b := startS14Batch(t, sc, dbPath, keyPath, func(cfg *server.Config) {
		cfg.ResumeOnStart = true
		cfg.ReportMaxAttempts = 3
		cfg.ReportProbeLimit = 8
	})
	sink.waitCount(t, 2, 10*time.Second)
	origin := startCaller(t, sc, "origin-old-unknown", b.WsURL(), nil)
	status := waitJobTerminal(t, sc, b, origin, jobID, 10*time.Second)
	if status.Phase != payloads.BatchPhaseDone {
		t.Fatalf("旧任务前探未知不应改写业务终态: %+v", status)
	}
	time.Sleep(200 * time.Millisecond)
	got := sink.snapshot()
	if len(got) != 2 {
		t.Fatalf("R=3 且首条已计 attempts=1，恢复/新进展只应再发同一候选两次，实际 %d", len(got))
	}
	for i, c := range got {
		if !bytes.Equal(c.raw, bodyRaw) || c.payload.ReportID != reportID || c.payload.ReportSeq != 1 ||
			c.payload.Phase != payloads.BatchPhaseProgress {
			t.Fatalf("网络不明后第 %d 次不得换 ID/seq/重编码: %+v", i+1, c.payload)
		}
		verifyCapturedReport(t, b, c, sink.name, callID)
	}
	reports := inspectReports(t, dbPath, jobID)
	if len(reports) != 1 || reports[0].ReportID != reportID || reports[0].ReportSeq != 1 ||
		reports[0].State != store.ReportStateDeliveryUnknown || reports[0].Attempts != 3 ||
		!bytes.Equal(reports[0].Body, bodyRaw) {
		t.Fatalf("旧任务候选应停在同一条 delivery_unknown 且无新候选: %+v", reports)
	}
	wm, ok := inspectWatermark(t, dbPath, jobID)
	if !ok || wm.MaxSeq != 1 || wm.Established {
		t.Fatalf("不确定未解决时水线不得前进或标记已建立: %+v ok=%v", wm, ok)
	}
}
