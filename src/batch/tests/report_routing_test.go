package tests

// 第三步 M1（batch 侧）：补报按帧头 report_to 路由、回传 call_id、受理即补 accepted，
// 以及派发按幂等键只建一个任务。
//
// 三条契约：
//  1. 帧头带 report_to（走账本）→ accepted / 进展 / 终态全部发往 report_to，帧头带 call_id，
//     accepted 的 report_seq=1、report_id 非空，之后 seq 单调且每条各有自己的 report_id；
//     派发来源那个调用方一条补报都收不到（不双发）。
//  2. 帧头没有 report_to（旧调用方）→ 不发 accepted，终态补报按原路回 frame.from，
//     载荷不带 report_id/report_seq（线上形状不变）。
//  3. 同一幂等键的重复派发 → 只建一个任务、只执行一遍、两次拿到同一份受理回执；
//     常驻任务（kind=resident）同样去重；换一个幂等键才另建一个任务。

import (
	"context"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/batch/payloads"
	"github.com/NouSart/sump/batch/server"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// observedReport 是一条到达补报目标的消息：帧头 call_id + 载荷。
type observedReport struct {
	callID  string
	payload protocol.AsyncResultPayload
}

// reportSink 是补报目标替身（走账本时 report_to 指到它），同时收帧头与载荷。
type reportSink struct {
	name string
	srv  *spv2.Server
	http *httptest.Server
	got  chan observedReport
}

func startReportSink(t *testing.T, sc *stubCenter, name string) *reportSink {
	t.Helper()
	rs := &reportSink{name: name, got: make(chan observedReport, 64)}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "report_result", Shape: spv2.ShapeCall},
			// 这个替身同时扮演账本：带 work + report_to 的派发会让 batch 来问 cap_verify
			// （第四步 D 收口：能力由账本裁定，工具有 work 时不再自己猜签发者）。
			{Name: "cap_verify", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	rs.srv = srv
	srv.Handle("cap_verify", func(_ context.Context, call *spv2.Call) error {
		// 本替身不读会话库：带了令牌就回「账本确认、具备 shell」
		// （这些用例验的是补报路由 / 幂等，不是能力口径）。
		if call.Frame.Cap == "" {
			return call.Reply(protocol.CapVerifyResult{OK: false})
		}
		return call.Reply(protocol.CapVerifyResult{OK: true, Caps: []string{protocol.CapShell}})
	})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		var p protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&p); err == nil {
			select {
			case rs.got <- observedReport{callID: call.Frame.CallID, payload: p}:
			default:
			}
		}
		return call.Reply(map[string]string{"status": "accepted"})
	})
	rs.http = httptest.NewServer(srv.Handler())
	t.Cleanup(rs.http.Close)
	registerService(t, sc, name, rs.URL(), protocol.CapPortal)
	return rs
}

func (rs *reportSink) URL() string {
	return "ws" + strings.TrimPrefix(rs.http.URL, "http") + "/spv2"
}

// startLedgerSink 起补报目标替身，并等被测 batch 的名册真的收到它再返回。
//
// 为什么必须等：带 work + report_to 的派发会让 batch 把这一帧交回 report_to 指向的账本问
// cap_verify（service.RequireCap 的账本分支），而目标地址是从 batch 自己的名册里解析的——
// 名册广播是异步事件，骨架从不等待名册（service.Resolve 查不到就立即「未知目标服务」，
// fail-closed）。注册调用返回只代表设置中心收下了，不代表 batch 已经收到 roster 事件；
// 不等就派发，用例会随机撞上「账本无法裁定」。
func startLedgerSink(t *testing.T, s *server.Server, sc *stubCenter, name string) *reportSink {
	t.Helper()
	rs := startReportSink(t, sc, name)
	waitRoster(t, s.Service, name)
	return rs
}

// waitPhase 等指定阶段的一条补报（补报按发送顺序到达：accepted → 进展 → 终态）。
func (rs *reportSink) waitPhase(t *testing.T, phase string) observedReport {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case got := <-rs.got:
			if got.payload.Phase == phase {
				return got
			}
			t.Fatalf("等 phase=%s 时先收到 phase=%s（顺序不对或漏发）", phase, got.payload.Phase)
		case <-deadline:
			t.Fatalf("等补报 phase=%s 超时", phase)
		}
	}
}

// assertQuiet 断言窗口期内该目标不再收到补报。
func (rs *reportSink) assertQuiet(t *testing.T, window time.Duration) {
	t.Helper()
	select {
	case got := <-rs.got:
		t.Fatalf("不该再收到补报，却收到: phase=%s call_id=%q", got.payload.Phase, got.callID)
	case <-time.After(window):
	}
}

// runFrame 构造一帧带账本帧头的 run 派发：call_id / report_to / idempotency_key
// 由用例决定（reportTo=nil 表示帧头不带 report_to）。
func runFrame(t *testing.T, work, from, callID, idemKey string, reportTo *spv2.Ref,
	p payloads.BatchRunPayload) spv2.Frame {
	t.Helper()
	f, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("batch"), "run", p)
	if err != nil {
		t.Fatal(err)
	}
	f.CallID = callID
	f.ReportTo = reportTo
	f.IdempotencyKey = idemKey
	// 帧是用例自己拼的：先走一遍协议校验，别让 batch 替用例背锅。
	if err := f.Validate(); err != nil {
		t.Fatalf("构造的派发帧不合法: %v", err)
	}
	return f
}

// dispatchRun 发一帧 run 并解出受理回执（未受理即失败）。
func dispatchRun(t *testing.T, c *testClient, f spv2.Frame) payloads.BatchRunResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		t.Fatalf("run 未被受理: %v", err)
	}
	var res payloads.BatchRunResult
	if err := protocol.DecodeRaw(resp.Body, &res); err != nil {
		t.Fatalf("受理回执解析失败: %v", err)
	}
	if res.ItemID == "" || res.Phase != payloads.BatchPhaseAccepted {
		t.Fatalf("受理回执不符: %+v", res)
	}
	return res
}

// TestReportToRoutesAcceptedAndTerminalToTarget：走账本的派发，补报只发往 report_to，
// 帧头回传 call_id，受理补报 seq=1，终态 seq 更大且各自有自己的 report_id。
func TestReportToRoutesAcceptedAndTerminalToTarget(t *testing.T) {
	sc := startStubCenter(t)
	tg := startTarget(t, sc)
	s := startBatchWithCenter(t, sc)
	originReports := make(chan protocol.AsyncResultPayload, 64)
	origin := startCaller(t, sc, "origin", s.WsURL(), originReports) // 派发来源：不该收到任何补报
	target := startLedgerSink(t, s, sc, "ledger-target")

	reportTo := spv2.ServiceRef("ledger-target")
	res := dispatchRun(t, origin.client, runFrame(t, "w-ledger", "origin", "call-b1", "", &reportTo,
		payloads.BatchRunPayload{Service: "worker", Action: "ok", Items: items(2), Concurrency: 2}))

	accepted := target.waitPhase(t, payloads.BatchPhaseAccepted)
	if accepted.payload.ItemID != res.ItemID {
		t.Fatalf("受理补报的句柄不符: %q != %q", accepted.payload.ItemID, res.ItemID)
	}
	if accepted.callID != "call-b1" {
		t.Fatalf("受理补报的帧头 call_id = %q, want call-b1", accepted.callID)
	}
	if accepted.payload.ReportSeq != 1 {
		t.Fatalf("受理补报的 report_seq = %d, want 1", accepted.payload.ReportSeq)
	}
	if accepted.payload.ReportID == "" {
		t.Fatal("受理补报的 report_id 不应为空")
	}
	if accepted.payload.Final {
		t.Fatal("accepted 不是终态（其后还有终态补报）")
	}

	done := target.waitPhase(t, payloads.BatchPhaseDone)
	if done.payload.ItemID != res.ItemID || !done.payload.Final {
		t.Fatalf("终态补报不符: %+v", done.payload)
	}
	if done.callID != "call-b1" {
		t.Fatalf("终态补报的帧头 call_id = %q, want call-b1", done.callID)
	}
	if done.payload.ReportSeq <= accepted.payload.ReportSeq {
		t.Fatalf("终态的 report_seq (%d) 应大于受理补报 (%d)", done.payload.ReportSeq, accepted.payload.ReportSeq)
	}
	if done.payload.ReportID == "" || done.payload.ReportID == accepted.payload.ReportID {
		t.Fatalf("每条补报应各有自己的 report_id: accepted=%q done=%q",
			accepted.payload.ReportID, done.payload.ReportID)
	}
	// 终态到达 = 两项都执行完了。
	if n := tg.count("ok"); n != 2 {
		t.Fatalf("走账本的派发应执行 2 项，实际 %d", n)
	}
	target.assertQuiet(t, 300*time.Millisecond)

	// 不双发：派发来源那个调用方一条补报都不该收到。
	select {
	case p := <-originReports:
		t.Fatalf("派发来源不该收到补报，却收到: phase=%s", p.Phase)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestProgressReportGoesToReportTo：key 唤醒这类「进展」补报也走 report_to，
// 帧头带 call_id、seq 单调、不是终态。
func TestProgressReportGoesToReportTo(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	s := startBatchWithCenter(t, sc)
	origin := startCaller(t, sc, "origin", s.WsURL(), nil)
	target := startLedgerSink(t, s, sc, "ledger-target")

	reportTo := spv2.ServiceRef("ledger-target")
	list := []payloads.BatchItem{
		{Input: mustRaw(map[string]any{"ms": 100}), Key: true},
		{Input: mustRaw(map[string]any{"ms": 700})},
	}
	dispatchRun(t, origin.client, runFrame(t, "w-progress", "origin", "call-b2", "", &reportTo,
		payloads.BatchRunPayload{Service: "worker", Action: "slow", Items: list, Concurrency: 2,
			Wake: payloads.BatchWakePolicy{Mode: payloads.BatchWakeKey}}))

	accepted := target.waitPhase(t, payloads.BatchPhaseAccepted)
	progress := target.waitPhase(t, payloads.BatchPhaseProgress)
	if progress.callID != "call-b2" {
		t.Fatalf("进展补报的帧头 call_id = %q, want call-b2", progress.callID)
	}
	if progress.payload.Final {
		t.Fatalf("进展补报不是终态: %+v", progress.payload)
	}
	if progress.payload.ReportSeq <= accepted.payload.ReportSeq {
		t.Fatalf("进展的 report_seq (%d) 应大于受理补报 (%d)", progress.payload.ReportSeq, accepted.payload.ReportSeq)
	}
	if progress.payload.ReportID == "" || progress.payload.ReportID == accepted.payload.ReportID {
		t.Fatalf("每条补报应各有自己的 report_id: accepted=%q progress=%q",
			accepted.payload.ReportID, progress.payload.ReportID)
	}

	done := target.waitPhase(t, payloads.BatchPhaseDone)
	if done.callID != "call-b2" || !done.payload.Final {
		t.Fatalf("终态补报不符: call_id=%q %+v", done.callID, done.payload)
	}
	if done.payload.ReportSeq <= progress.payload.ReportSeq {
		t.Fatalf("终态的 report_seq (%d) 应大于进展 (%d)", done.payload.ReportSeq, progress.payload.ReportSeq)
	}
}

// TestNoReportToFallsBackToCallerWithoutAccepted：帧头没有 report_to 的派发保持原样——
// 不发 accepted，终态补报回 frame.from，载荷不带账本标识。
func TestNoReportToFallsBackToCallerWithoutAccepted(t *testing.T) {
	sc := startStubCenter(t)
	startTarget(t, sc)
	s := startBatchWithCenter(t, sc)
	reports := make(chan protocol.AsyncResultPayload, 64)
	c := startCaller(t, sc, "caller", s.WsURL(), reports)

	// 带 call_id 但没有 report_to：证明「发不发 accepted」由 report_to 决定，不看 call_id。
	res := dispatchRun(t, c.client, runFrame(t, "w-plain", "caller", "call-b3", "", nil,
		payloads.BatchRunPayload{Service: "worker", Action: "ok", Items: items(2)}))

	done := waitReport(t, reports, payloads.BatchPhaseDone)
	if done.ItemID != res.ItemID || !done.Final {
		t.Fatalf("终态补报不符: %+v", done)
	}
	if done.ReportID != "" || done.ReportSeq != 0 {
		t.Fatalf("非账本调用的补报不该带 report_id/report_seq: id=%q seq=%d",
			done.ReportID, done.ReportSeq)
	}
	// 旧调用方不期望 accepted（它先于终态发出，若发了这里必然看得到）。
	assertNoMoreReports(t, reports, 300*time.Millisecond)
}

// TestDuplicateRunDispatchCreatesOneJob：同一幂等键的派发帧发两次 → 只建一个任务、
// 只执行一遍、两次拿到同一份受理回执；换一个幂等键才另建一个任务。
func TestDuplicateRunDispatchCreatesOneJob(t *testing.T) {
	sc := startStubCenter(t)
	tg := startTarget(t, sc)
	s := startBatchWithCenter(t, sc)
	origin := startCaller(t, sc, "origin", s.WsURL(), nil)
	target := startLedgerSink(t, s, sc, "ledger-target")

	reportTo := spv2.ServiceRef("ledger-target")
	payload := payloads.BatchRunPayload{Service: "worker", Action: "ok", Items: items(2), Concurrency: 2}
	first := dispatchRun(t, origin.client, runFrame(t, "w-idem", "origin", "call-idem-1", "call-idem-1", &reportTo, payload))
	// 重试帧：新帧、新帧 id，同样的幂等键（真实重试就是这样）。
	second := dispatchRun(t, origin.client, runFrame(t, "w-idem", "origin", "call-idem-1", "call-idem-1", &reportTo, payload))
	if second != first {
		t.Fatalf("同一幂等键的重复派发应拿回同一份受理回执: first=%+v second=%+v", first, second)
	}

	// 第一次派发自己的两条补报（accepted + done）先取走；之后剩下的任何补报都只能来自
	// 「重复帧又建了一个任务」。
	target.waitPhase(t, payloads.BatchPhaseAccepted)
	target.waitPhase(t, payloads.BatchPhaseDone)
	target.assertQuiet(t, 400*time.Millisecond)

	// 重复帧不该起第二个任务：目标动作恰好执行 items 次，不是两倍。
	if n := tg.count("ok"); n != 2 {
		t.Fatalf("同一幂等键重复派发后目标执行了 %d 次（应恰好 2 次）", n)
	}

	// 负对照：换一个幂等键 = 另一次派发，必须真的再建一个任务。
	third := dispatchRun(t, origin.client, runFrame(t, "w-idem", "origin", "call-idem-2", "call-idem-2", &reportTo, payload))
	if third.ItemID == first.ItemID {
		t.Fatalf("不同幂等键不应复用同一受理句柄: %+v", third)
	}
	target.waitPhase(t, payloads.BatchPhaseAccepted)
	target.waitPhase(t, payloads.BatchPhaseDone)
	if n := tg.count("ok"); n != 4 {
		t.Fatalf("不同幂等键应各自执行一遍，实际累计 %d 次（应 4 次）", n)
	}
}

// TestDuplicateResidentDispatchCreatesOneJob：常驻任务（kind=resident）同样按幂等键去重——
// 它只是唤醒聚合上的声明，执行模型与 once 相同，重复派发不该把同一批工作真做两遍。
func TestDuplicateResidentDispatchCreatesOneJob(t *testing.T) {
	sc := startStubCenter(t)
	tg := startTarget(t, sc)
	s := startBatchWithCenter(t, sc)
	origin := startCaller(t, sc, "origin", s.WsURL(), nil)
	target := startLedgerSink(t, s, sc, "ledger-target")

	reportTo := spv2.ServiceRef("ledger-target")
	payload := payloads.BatchRunPayload{Service: "worker", Action: "ok", Items: items(3),
		Concurrency: 3, Kind: payloads.BatchKindResident}
	first := dispatchRun(t, origin.client, runFrame(t, "w-res", "origin", "call-res-1", "call-res-1", &reportTo, payload))
	second := dispatchRun(t, origin.client, runFrame(t, "w-res", "origin", "call-res-1", "call-res-1", &reportTo, payload))
	if second != first || first.Kind != payloads.BatchKindResident {
		t.Fatalf("常驻任务的重复派发应拿回同一份受理回执: first=%+v second=%+v", first, second)
	}
	target.waitPhase(t, payloads.BatchPhaseAccepted)
	target.waitPhase(t, payloads.BatchPhaseDone)
	target.assertQuiet(t, 300*time.Millisecond)
	if n := tg.count("ok"); n != 3 {
		t.Fatalf("常驻任务重复派发后目标执行了 %d 次（应恰好 3 次）", n)
	}
}

// TestRunCardDeclaresDispatchIdempotency：名片上 run 声明 idempotent + 保留时长，
// 与实现（骨架的 SPv2 重放缓存）同一份保证。
func TestRunCardDeclaresDispatchIdempotency(t *testing.T) {
	sc := startStubCenter(t)
	startBatchWithCenter(t, sc)

	sc.mu.Lock()
	card := sc.cards["batch"]
	sc.mu.Unlock()
	byName := map[string]spv2.Method{}
	for _, m := range card.Methods {
		byName[m.Name] = m
	}
	m, ok := byName["run"]
	if !ok {
		t.Fatalf("服务卡里没有 run: %+v", card.Methods)
	}
	if !m.Idempotent {
		t.Fatal("run 应在名片上声明 idempotent: true")
	}
	if m.IdempotencyTTLMS != time.Hour.Milliseconds() {
		t.Fatalf("run 的 idempotency_ttl_ms = %d, want %d", m.IdempotencyTTLMS, time.Hour.Milliseconds())
	}
	for _, name := range []string{"status", "result", "list", "control"} {
		if byName[name].Idempotent {
			t.Fatalf("%s 不补报，不应声明派发幂等", name)
		}
	}
}

// ---------- 本地夹具 / 助手 ----------

// startBatchWithCenter 起一个 batch 实例（设置中心用调用方给的替身）。
func startBatchWithCenter(t *testing.T, sc *stubCenter) *server.Server {
	t.Helper()
	b := server.New(batchConfig(t, sc, "batch", t.TempDir()+"/batch.db"), log.New(testWriter{t}, "[batch] ", 0))
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Shutdown)
	return b
}

// waitReport 等一条指定阶段的补报（旧调用方目标的通道）。
func waitReport(t *testing.T, reports <-chan protocol.AsyncResultPayload, phase string) protocol.AsyncResultPayload {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case p := <-reports:
			if p.Phase == phase {
				return p
			}
			t.Fatalf("等 phase=%s 时先收到 phase=%s（顺序不对或漏发）", phase, p.Phase)
		case <-deadline:
			t.Fatalf("等补报 phase=%s 超时", phase)
		}
	}
}

// assertNoMoreReports 断言窗口期内不再有补报到达。
func assertNoMoreReports(t *testing.T, reports <-chan protocol.AsyncResultPayload, window time.Duration) {
	t.Helper()
	select {
	case p := <-reports:
		t.Fatalf("不该再收到补报，却收到: phase=%s text=%q", p.Phase, p.Text)
	case <-time.After(window):
	}
}
