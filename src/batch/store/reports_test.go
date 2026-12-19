package store

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/batch/payloads"
)

func countRows(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func createReportJob(t *testing.T, s *Store, id, callID string, now time.Time) {
	t.Helper()
	route := Route{}
	if callID != "" {
		route = Route{CallID: callID, ReportKind: "service", ReportID: "ledger"}
	}
	if err := s.CreateJob(id, "worker", "ok", "caller", "w-"+id, "once", route, pol, twoItems(), now); err != nil {
		t.Fatalf("CreateJob(%s): %v", id, err)
	}
}

func candidateFor(id, callID, reportID string, seq int64, body []byte, now time.Time) ReportCandidate {
	return ReportCandidate{
		ReportID: reportID, JobItemID: id, Work: "w-" + id, SourceService: "batch",
		CallID: callID, ReportSeq: seq, Body: body, At: now,
	}
}

func TestCreateJobWritesWatermarkAtomically(t *testing.T) {
	s := newStore(t)
	now := time.UnixMilli(1700000000123)
	createReportJob(t, s, "j-new", "call-new", now)

	wm, ok, err := s.ReportWatermark("j-new")
	if err != nil || !ok {
		t.Fatalf("新任务应有水线: ok=%v err=%v", ok, err)
	}
	if wm.CallID != "call-new" || wm.MaxSeq != 0 || !wm.Established {
		t.Fatalf("新任务水线不符: %+v", wm)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM report_outbox`); n != 0 {
		t.Fatalf("新任务不应凭空有出站行: %d", n)
	}
	createReportJob(t, s, "j-plain", "", now)
	if wm, ok, err := s.ReportWatermark("j-plain"); err != nil || !ok || wm.CallID != "" || !wm.Established {
		t.Fatalf("非账本新任务同样应有受管水线: wm=%+v ok=%v err=%v", wm, ok, err)
	}

	if _, err := s.db.Exec(`CREATE TRIGGER fail_item_insert BEFORE INSERT ON items
WHEN NEW.item_id = 'j-rollback' BEGIN SELECT RAISE(ABORT, 'items insert boom'); END`); err != nil {
		t.Fatal(err)
	}
	err = s.CreateJob("j-rollback", "worker", "ok", "caller", "", "once", Route{CallID: "c", ReportKind: "service", ReportID: "ledger"},
		pol, twoItems(), now)
	if err == nil {
		t.Fatal("items 插入被触发器拒绝时 CreateJob 必须失败")
	}
	if _, ok, err := s.Job("j-rollback"); err != nil || ok {
		t.Fatalf("CreateJob 失败后不应留下半条任务: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.ReportWatermark("j-rollback"); err != nil || ok {
		t.Fatalf("CreateJob 失败后水线必须同事务回滚: ok=%v err=%v", ok, err)
	}
}

func TestLegacyJobsAreNotBackfilled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(1700000000200)
	createReportJob(t, s, "j-old", "call-old", now)
	// 模拟升级前的库：只有 jobs/items，没有补报表。
	if _, err := s.db.Exec(`DROP TABLE report_outbox`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE report_watermarks`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, ok, err := s.Job("j-old"); err != nil || !ok {
		t.Fatalf("升级不得改动旧任务行: ok=%v err=%v", ok, err)
	}
	if wm, ok, err := s.ReportWatermark("j-old"); err != nil || ok {
		t.Fatalf("迁移不得给旧任务补水线: wm=%+v ok=%v err=%v", wm, ok, err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM report_watermarks`); n != 0 {
		t.Fatalf("迁移不得给任何旧任务补水线行: %d", n)
	}

	body := []byte{0x81, 0xa1, 0x61, 0x01, 0x00, 0xff}
	cand := candidateFor("j-old", "call-old", "legacy-r1", 1, body, now)
	if _, err := s.AllocateReport(cand, nil); err != nil {
		t.Fatalf("旧任务首次候选应创建水线: %v", err)
	}
	wm, ok, err := s.ReportWatermark("j-old")
	if err != nil || !ok || wm.MaxSeq != 1 || wm.Established {
		t.Fatalf("旧任务首次候选应建未建立水线 max=1: wm=%+v ok=%v err=%v", wm, ok, err)
	}
	unestablished, err := s.UnestablishedReportWatermarks()
	if err != nil || len(unestablished) != 1 || unestablished[0].JobItemID != "j-old" || unestablished[0].MaxSeq != 1 {
		t.Fatalf("未建立水线扫描应只返回旧任务前探行: %+v err=%v", unestablished, err)
	}
	if ok, err := s.ConfirmReport("legacy-r1", now.Add(time.Second)); err != nil || !ok {
		t.Fatalf("明确接受应确认旧候选: ok=%v err=%v", ok, err)
	}
	wm, ok, err = s.ReportWatermark("j-old")
	if err != nil || !ok || wm.MaxSeq != 1 || !wm.Established {
		t.Fatalf("首次明确接受后水线应建立: wm=%+v ok=%v err=%v", wm, ok, err)
	}
	if rest, err := s.UnestablishedReportWatermarks(); err != nil || len(rest) != 0 {
		t.Fatalf("已建立水线不应再出现在前探续跑扫描: %+v err=%v", rest, err)
	}
}

func TestAllocateReportFixedBytesAndWatermark(t *testing.T) {
	s := newStore(t)
	now := time.UnixMilli(1700000000300)
	createReportJob(t, s, "j1", "call-1", now)
	if wm, ok, err := s.ReportWatermark("j1"); err != nil || !ok || wm.MaxSeq != 0 {
		t.Fatalf("新任务水线应为 0: wm=%+v ok=%v err=%v", wm, ok, err)
	}

	body1 := []byte{0x83, 0xa4, 't', 'e', 's', 't', 0xc1, 0x00, 0xfe}
	r1, err := s.AllocateReport(candidateFor("j1", "call-1", "r1", 1, body1, now), nil)
	if err != nil {
		t.Fatalf("首条补报落盘失败: %v", err)
	}
	if r1.ReportSeq != 1 || r1.Attempts != 1 || r1.State != ReportStateUnconfirmed || r1.LastError != "" {
		t.Fatalf("首条补报状态不符: %+v", r1)
	}
	body1[0] = 0
	got, ok, err := s.Report("r1")
	if err != nil || !ok {
		t.Fatalf("读取首条补报失败: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got.Body, []byte{0x83, 0xa4, 't', 'e', 's', 't', 0xc1, 0x00, 0xfe}) {
		t.Fatalf("出站字节必须独立保存原始值，实际 %x", got.Body)
	}
	if !got.CreatedAt.Equal(time.UnixMilli(now.UnixMilli())) || !got.UpdatedAt.Equal(got.CreatedAt) {
		t.Fatalf("时间戳应按毫秒往返: created=%v updated=%v", got.CreatedAt, got.UpdatedAt)
	}
	if _, err := s.AllocateReport(candidateFor("j1", "call-1", "r-bad", 1, []byte{1}, now), nil); err == nil {
		t.Fatal("取号不从水线+1 必须在事务内被拒")
	}
	if wm, _, _ := s.ReportWatermark("j1"); wm.MaxSeq != 1 {
		t.Fatalf("被拒候选不得推进水线: %+v", wm)
	}

	// report_id 主键冲突必须回滚水线推进与出站行。
	if _, err := s.AllocateReport(candidateFor("j1", "call-1", "r1", 2, []byte{2}, now), nil); err == nil {
		t.Fatal("重复 report_id 应被主键拒绝")
	}
	if wm, _, _ := s.ReportWatermark("j1"); wm.MaxSeq != 1 {
		t.Fatalf("重复 report_id 失败后水线应回滚为 1: %+v", wm)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM report_outbox WHERE job_item_id = 'j1'`); n != 1 {
		t.Fatalf("重复 report_id 不得留下第二条出站行: %d", n)
	}

	r2, err := s.AllocateReport(candidateFor("j1", "call-1", "r2", 2, []byte{0x82, 0xff}, now.Add(time.Millisecond)), nil)
	if err != nil {
		t.Fatalf("即使前一条未确认，新报告仍必须取水线+1: %v", err)
	}
	if r2.ReportSeq != 2 {
		t.Fatalf("第二条序号应为 2: %+v", r2)
	}
	if wm, _, _ := s.ReportWatermark("j1"); wm.MaxSeq != 2 || !wm.Established {
		t.Fatalf("水线应推进到 2 且保持已建立: %+v", wm)
	}
	reports, err := s.ReportsForJob("j1")
	if err != nil || len(reports) != 2 || reports[0].ReportID != "r1" || reports[1].ReportID != "r2" {
		t.Fatalf("按 seq 升序读回不符: %+v err=%v", reports, err)
	}
	if reports[0].State != ReportStateUnconfirmed || reports[0].Attempts != 1 {
		t.Fatalf("新报告不应改写旧候选状态: %+v", reports[0])
	}
	if _, err := s.AllocateReport(candidateFor("j1", "other-call", "r3", 3, []byte{3}, now), nil); err == nil {
		t.Fatal("call_id 与水线不一致应拒绝")
	}
}

func TestPrepareReportAttemptStatesAndTerminalGuards(t *testing.T) {
	s := newStore(t)
	now := time.UnixMilli(1700000000400)
	createReportJob(t, s, "j1", "call-1", now)
	if _, err := s.AllocateReport(candidateFor("j1", "call-1", "r1", 1, []byte{1}, now), nil); err != nil {
		t.Fatal(err)
	}
	for want := 2; want <= 3; want++ {
		r, err := s.PrepareReportAttempt("r1", 3, "L2 达上限", now.Add(time.Duration(want)*time.Second))
		if err != nil || r.State != ReportStateUnconfirmed || r.Attempts != want {
			t.Fatalf("发送前尝试应递增到 %d 且保持未确认: %+v err=%v", want, r, err)
		}
	}
	unknownAt := now.Add(4 * time.Second)
	r, err := s.PrepareReportAttempt("r1", 3, "L2 达上限", unknownAt)
	if err != nil || r.State != ReportStateDeliveryUnknown || r.Attempts != 3 || r.LastError != "L2 达上限" {
		t.Fatalf("到 R 应转 delivery_unknown 且不再递增: %+v err=%v", r, err)
	}
	if ok, err := s.ConfirmReport("r1", unknownAt); err != nil || ok {
		t.Fatalf("已投递未知不能被迟到的确认改写: ok=%v err=%v", ok, err)
	}
	if ok, err := s.FailReport("r1", "late fail", unknownAt); err != nil || ok {
		t.Fatalf("终态不能回退为 failed: ok=%v err=%v", ok, err)
	}
	if ok, err := s.MarkReportUnconfirmed("r1", "late", unknownAt); err != nil || ok {
		t.Fatalf("终态不能再回 unconfirmed: ok=%v err=%v", ok, err)
	}
	got, _, _ := s.Report("r1")
	if got.Body[0] != 1 || got.State != ReportStateDeliveryUnknown || got.Attempts != 3 {
		t.Fatalf("投递未知必须保留固定字节与原次数: %+v", got)
	}

	if _, err := s.AllocateReport(candidateFor("j1", "call-1", "r2", 2, []byte{2}, now), nil); err != nil {
		t.Fatal(err)
	}
	prepared, err := s.PrepareReportAttempt("r2", 3, "L2", now)
	if err != nil || prepared.Attempts != 2 {
		t.Fatalf("首条未确认不阻止新序号尝试: %+v err=%v", prepared, err)
	}
	if ok, err := s.ConfirmReport("r2", now.Add(time.Second)); err != nil || !ok {
		t.Fatalf("确认应成功: ok=%v err=%v", ok, err)
	}
	if got, _, _ := s.Report("r2"); got.State != ReportStateConfirmed || got.LastError != "" || got.Attempts != 2 {
		t.Fatalf("确认终态不符: %+v", got)
	}
	if again, err := s.PrepareReportAttempt("r2", 3, "L2", now); err != nil || again.State != ReportStateConfirmed || again.Attempts != 2 {
		t.Fatalf("已确认候选不得再消耗尝试: %+v err=%v", again, err)
	}
	if ok, err := s.ConfirmReport("r2", now); err != nil || ok {
		t.Fatalf("重复确认不应重复报告变更: ok=%v err=%v", ok, err)
	}
	if ok, err := s.FailReport("r2", "late conflict", now); err != nil || ok {
		t.Fatalf("已确认不能被失败覆盖: ok=%v err=%v", ok, err)
	}

	if _, err := s.AllocateReport(candidateFor("j1", "call-1", "r3", 3, []byte{3}, now), nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.FailReport("r3", "conflict: seq occupied", now); err != nil || !ok {
		t.Fatalf("确定性失败应写入: ok=%v err=%v", ok, err)
	}
	if got, _, _ := s.Report("r3"); got.State != ReportStateFailed || got.LastError != "conflict: seq occupied" || got.Attempts != 1 {
		t.Fatalf("失败终态不符: %+v", got)
	}
	if ok, err := s.ConfirmReport("r3", now); err != nil || ok {
		t.Fatalf("确定失败不能被确认覆盖: ok=%v err=%v", ok, err)
	}
	if wm, _, _ := s.ReportWatermark("j1"); wm.MaxSeq != 3 {
		t.Fatalf("失败候选不得回收水线: %+v", wm)
	}
}

func TestAllocateReportWithFinishIsAtomic(t *testing.T) {
	s := newStore(t)
	now := time.UnixMilli(1700000000500)
	createReportJob(t, s, "j1", "call-1", now)
	cand := candidateFor("j1", "call-1", "rf1", 1, []byte{0x81, 0x01}, now)
	fin := ReportFinish{ItemID: "j1", Phase: payloads.BatchPhaseDone, OK: 2, Failed: 0, Skipped: 0,
		Summary: "批量结束", FinishedAt: now.Add(time.Second)}
	out, err := s.AllocateReport(cand, &fin)
	if err != nil || out.State != ReportStateUnconfirmed || out.Attempts != 1 {
		t.Fatalf("终报与终态同事务落盘失败: out=%+v err=%v", out, err)
	}
	job, ok, err := s.Job("j1")
	if err != nil || !ok || job.Phase != payloads.BatchPhaseDone || job.Ok != 2 || job.Summary != "批量结束" ||
		!job.FinishedAt.Equal(time.UnixMilli(fin.FinishedAt.UnixMilli())) {
		t.Fatalf("终态字段不符: job=%+v ok=%v err=%v", job, ok, err)
	}

	createReportJob(t, s, "j2", "call-2", now)
	if _, err := s.db.Exec(`CREATE TRIGGER fail_finish_update BEFORE UPDATE OF phase ON jobs
WHEN NEW.item_id = 'j2' BEGIN SELECT RAISE(ABORT, 'finish boom'); END`); err != nil {
		t.Fatal(err)
	}
	cand2 := candidateFor("j2", "call-2", "rf2", 1, []byte{0x82}, now)
	fin2 := ReportFinish{ItemID: "j2", Phase: payloads.BatchPhaseDone, OK: 2, Summary: "不应提交", FinishedAt: now}
	if _, err := s.AllocateReport(cand2, &fin2); err == nil {
		t.Fatal("终态更新失败时 AllocateReport 必须返回错误")
	}
	if wm, ok, err := s.ReportWatermark("j2"); err != nil || !ok || wm.MaxSeq != 0 {
		t.Fatalf("终报事务失败必须回滚水线: wm=%+v ok=%v err=%v", wm, ok, err)
	}
	if _, ok, err := s.Report("rf2"); err != nil || ok {
		t.Fatalf("终报事务失败必须回滚出站行: ok=%v err=%v", ok, err)
	}
	if job, _, _ := s.Job("j2"); job.Phase != payloads.BatchPhaseAccepted {
		t.Fatalf("终报事务失败不得修改任务终态: %+v", job)
	}
}

func TestUnconfirmedReportsAllIncludesTerminalJobs(t *testing.T) {
	s := newStore(t)
	now := time.UnixMilli(1700000000600)
	createReportJob(t, s, "j-terminal", "call-t", now)
	createReportJob(t, s, "j-active", "call-a", now)
	for _, c := range []ReportCandidate{
		candidateFor("j-terminal", "call-t", "rt1", 1, []byte{1}, now),
		candidateFor("j-terminal", "call-t", "rt2", 2, []byte{2}, now),
		candidateFor("j-active", "call-a", "ra1", 1, []byte{3}, now),
	} {
		if _, err := s.AllocateReport(c, nil); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.ConfirmReport("rt1", now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := s.Finish("j-terminal", payloads.BatchPhaseDone, 2, 0, 0, "done", now); err != nil {
		t.Fatal(err)
	}
	got, err := s.UnconfirmedReportsAll()
	if err != nil || len(got) != 2 || got[0].ReportID != "ra1" || got[1].ReportID != "rt2" {
		t.Fatalf("全局未确认扫描应含终态任务并按任务/seq 排序: %+v err=%v", got, err)
	}
	jobUnconf, err := s.UnconfirmedReports("j-terminal")
	if err != nil || len(jobUnconf) != 1 || jobUnconf[0].ReportID != "rt2" {
		t.Fatalf("单任务未确认扫描不符: %+v err=%v", jobUnconf, err)
	}
}

func TestRunningReturnsPersistedPolicyForRecovery(t *testing.T) {
	s := newStore(t)
	now := time.UnixMilli(1700000000650)
	pol := Policy{Concurrency: 3, TimeoutMS: 4321, OnError: payloads.BatchOnErrorStop, WakeMode: payloads.BatchWakeKey}
	route := Route{CallID: "call-running", ReportKind: "service", ReportID: "ledger"}
	items := []payloads.BatchItem{{Input: []byte("a"), Key: true}, {Input: []byte("b")}}
	if err := s.CreateJob("j-running", "worker", "ok", "caller", "w-running", "once", route, pol, items, now); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.Running()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("Running() 失败: jobs=%+v err=%v", jobs, err)
	}
	got := jobs[0]
	if got.Concurrency != pol.Concurrency || got.TimeoutMS != pol.TimeoutMS || got.OnError != pol.OnError ||
		got.WakeMode != pol.WakeMode || got.KeyTotal != 1 || got.CallID != route.CallID || got.ReportToID != route.ReportID {
		t.Fatalf("Running() 未带回恢复所需的完整策略/路由: %+v", got)
	}
}

func TestPruneRetainsPendingOutboxAndCascadesResolved(t *testing.T) {
	s := newStore(t)
	now := time.UnixMilli(1700000000700)
	old := now.Add(-2 * time.Hour)
	for _, id := range []string{"j-confirmed", "j-unconfirmed", "j-unknown"} {
		createReportJob(t, s, id, "call-"+id, old)
	}
	if _, err := s.AllocateReport(candidateFor("j-confirmed", "call-j-confirmed", "rp1", 1, []byte{1}, old), nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ConfirmReport("rp1", old); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := s.AllocateReport(candidateFor("j-unconfirmed", "call-j-unconfirmed", "rp2", 1, []byte{2}, old), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AllocateReport(candidateFor("j-unknown", "call-j-unknown", "rp3", 1, []byte{3}, old), nil); err != nil {
		t.Fatal(err)
	}
	if r, err := s.PrepareReportAttempt("rp3", 1, "L2 缺口", old); err != nil || r.State != ReportStateDeliveryUnknown {
		t.Fatalf("制备投递未知失败: %+v err=%v", r, err)
	}
	for _, id := range []string{"j-confirmed", "j-unconfirmed", "j-unknown"} {
		if err := s.Finish(id, payloads.BatchPhaseDone, 2, 0, 0, "done", old); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.Prune(now, time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("只应清理已有明确终态的旧任务，实际 n=%d err=%v", n, err)
	}
	if _, ok, _ := s.Job("j-confirmed"); ok {
		t.Fatal("已确认旧任务应被清理")
	}
	if wm, ok, _ := s.ReportWatermark("j-confirmed"); ok || wm.JobItemID != "" {
		t.Fatalf("清理任务应移除对应水线: %+v", wm)
	}
	if _, ok, _ := s.Report("rp1"); ok {
		t.Fatal("清理任务应级联移除已确认出站行")
	}
	for _, id := range []string{"j-unconfirmed", "j-unknown"} {
		if _, ok, _ := s.Job(id); !ok {
			t.Fatalf("存在未确认或投递未知出站行的任务不得被清理: %s", id)
		}
		if _, ok, _ := s.ReportWatermark(id); !ok {
			t.Fatalf("保留审计的任务水线不得被清理: %s", id)
		}
	}
}
