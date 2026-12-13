package tests

// 第三步 M1（timer 侧）：补报按帧头 report_to 路由、回传 call_id、受理即补 accepted，
// 以及派发按幂等键只受理一次。
//
// 三条契约：
//  1. 帧头带 report_to（走账本）→ accepted 与终态全部发往 report_to，帧头带 call_id，
//     accepted 的 report_seq=1、report_id 非空，终态 seq 更大且 report_id 不同；
//     派发来源那个调用方一条补报都收不到（不双发）。
//  2. 帧头没有 report_to（旧调用方）→ 不发 accepted，终态补报按原路回 frame.from，
//     载荷不带 report_id/report_seq（线上形状不变）。
//  3. 同一幂等键的重复派发 → 只受理一条计时（list 只有一条），两次拿到同一份受理回执，
//     到点只补一条 done；换一个键才另起一条。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
	"github.com/NouSart/sump/timer/payloads"
	"github.com/NouSart/sump/timer/server"
)

// sleepFrame 构造一帧带账本帧头的 sleep 派发：call_id / report_to / idempotency_key
// 由用例决定（reportTo=nil 表示帧头不带 report_to）。
func sleepFrame(t *testing.T, work, from, callID, idemKey string, reportTo *spv2.Ref,
	p protocol.TimerSleepPayload) spv2.Frame {
	t.Helper()
	f, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("timer"), "sleep", p)
	if err != nil {
		t.Fatal(err)
	}
	f.CallID = callID
	f.ReportTo = reportTo
	f.IdempotencyKey = idemKey
	// 帧是用例自己拼的：先走一遍协议校验，别让 timer 替用例背锅。
	if err := f.Validate(); err != nil {
		t.Fatalf("构造的派发帧不合法: %v", err)
	}
	return f
}

// dispatchSleep 发一帧 sleep 并解出受理回执（未受理即失败）。
func dispatchSleep(t *testing.T, c *spv2.Client, f spv2.Frame) protocol.TimerSleepResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		t.Fatalf("sleep 未被受理: %v", err)
	}
	var res protocol.TimerSleepResult
	if err := protocol.DecodeRaw(resp.Body, &res); err != nil {
		t.Fatalf("受理回执解析失败: %v", err)
	}
	if res.ItemID == "" || res.Phase != "queued" || res.FireAt == "" {
		t.Fatalf("受理回执不符: %+v", res)
	}
	return res
}

// assertNoReports 断言窗口期内一条补报都没到（含已缓冲但还没被认领的）。
func assertNoReports(t *testing.T, c *caller, window time.Duration) {
	t.Helper()
	if len(c.seen) > 0 {
		t.Fatalf("不该收到补报，却已有 %v", phasesOf(c.seen))
	}
	deadline := time.After(window)
	for {
		select {
		case a := <-c.got:
			t.Fatalf("不该收到补报，却收到: phase=%s item=%s call_id=%q", a.p.Phase, a.p.ItemID, a.callID)
		case <-deadline:
			return
		}
	}
}

// TestSleepRoutesReportsToReportTo：走账本的派发，补报只发往 report_to，
// 帧头回传 call_id，受理补报 seq=1，终态 seq 更大且各自有自己的 report_id。
func TestSleepRoutesReportsToReportTo(t *testing.T) {
	sc := startStubCenter(t)
	origin := startCaller(t, sc, "origin")        // 派发来源：只该收到受理回执，不该收到任何补报
	target := startCaller(t, sc, "ledger-target") // 补报目标：帧头 report_to 指到它
	startTimer(t, sc, server.Config{})
	cl := sc.dialAs(t, "origin", "ws://"+listenAddr(t, sc))

	reportTo := spv2.ServiceRef("ledger-target")
	res := dispatchSleep(t, cl, sleepFrame(t, "w-ledger", "origin", "call-t1", "", &reportTo,
		protocol.TimerSleepPayload{MS: 200, Note: "账本直报"}))

	accepted := takeReport(t, target, "accepted", res.ItemID)
	if accepted.callID != "call-t1" {
		t.Fatalf("受理补报的帧头 call_id = %q, want call-t1", accepted.callID)
	}
	if accepted.p.ReportSeq != 1 {
		t.Fatalf("受理补报的 report_seq = %d, want 1", accepted.p.ReportSeq)
	}
	if accepted.p.ReportID == "" {
		t.Fatal("受理补报的 report_id 不应为空")
	}
	if accepted.p.Final {
		t.Fatal("accepted 不是终态（到点还会再补一条）")
	}

	done := takeReport(t, target, "done", res.ItemID)
	if done.callID != "call-t1" {
		t.Fatalf("终态补报的帧头 call_id = %q, want call-t1", done.callID)
	}
	if done.p.ReportSeq <= accepted.p.ReportSeq {
		t.Fatalf("终态 report_seq (%d) 应大于受理补报 (%d)", done.p.ReportSeq, accepted.p.ReportSeq)
	}
	if done.p.ReportID == "" || done.p.ReportID == accepted.p.ReportID {
		t.Fatalf("每条补报应各有自己的 report_id: accepted=%q done=%q",
			accepted.p.ReportID, done.p.ReportID)
	}
	if !done.p.Final {
		t.Fatalf("到点补报应是终态: %+v", done.p)
	}
	if !strings.Contains(done.p.Text, "账本直报") {
		t.Fatalf("终态补报应带回 note: %q", done.p.Text)
	}

	// 不双发：派发来源那个调用方一条补报都不该收到。
	assertNoReports(t, origin, 500*time.Millisecond)
}

// TestSleepWithoutReportToKeepsLegacyPath：帧头没有 report_to 的派发保持原样——
// 不发 accepted，终态补报回 frame.from，载荷不带账本标识。
func TestSleepWithoutReportToKeepsLegacyPath(t *testing.T) {
	sc := startStubCenter(t)
	c := startCaller(t, sc, "caller")
	startTimer(t, sc, server.Config{})
	cl := sc.dialAs(t, "caller", "ws://"+listenAddr(t, sc))

	// 带 call_id 但没有 report_to：证明「发不发 accepted」由 report_to 决定，不看 call_id。
	res := dispatchSleep(t, cl, sleepFrame(t, "w-plain", "caller", "call-t2", "", nil,
		protocol.TimerSleepPayload{MS: 200, Note: "旧调用方"}))

	done := takeReport(t, c, "done", res.ItemID)
	if done.p.ItemID != res.ItemID || !done.p.Final {
		t.Fatalf("终态补报不符: %+v", done.p)
	}
	if done.p.ReportID != "" || done.p.ReportSeq != 0 {
		t.Fatalf("非账本调用的补报不该带 report_id/report_seq: id=%q seq=%d",
			done.p.ReportID, done.p.ReportSeq)
	}
	// 旧调用方不期望 accepted（它先于到点发出，若发了这里必然看得到）。
	assertNoReports(t, c, 400*time.Millisecond)
}

// TestDuplicateSleepDispatchAcceptsOnce：同一幂等键的派发帧发两次 → 只受理一条计时、
// 两次拿到同一份受理回执、到点只补一条 done；换一个幂等键才另起一条计时。
func TestDuplicateSleepDispatchAcceptsOnce(t *testing.T) {
	sc := startStubCenter(t)
	c := startCaller(t, sc, "caller")
	startTimer(t, sc, server.Config{})
	cl := sc.dialAs(t, "caller", "ws://"+listenAddr(t, sc))

	payload := protocol.TimerSleepPayload{MS: 400, Note: "只该响一次"}
	first := dispatchSleep(t, cl, sleepFrame(t, "w-idem", "caller", "call-idem-1", "call-idem-1", nil, payload))
	// 重试帧：新帧、新帧 id，同样的幂等键（真实重试就是这样）。
	second := dispatchSleep(t, cl, sleepFrame(t, "w-idem", "caller", "call-idem-1", "call-idem-1", nil, payload))
	if second != first {
		t.Fatalf("同一幂等键的重复派发应拿回同一份受理回执: first=%+v second=%+v", first, second)
	}

	// 只受理了一条计时：在计时器表里只能看到它。
	rp := request(t, cl, "caller", "list", map[string]any{})
	if !rp.OK {
		t.Fatalf("list 被拒: %s", rp.Error)
	}
	var lr payloads.TimerListResult
	if err := protocol.DecodeRaw(rp.Data, &lr); err != nil {
		t.Fatal(err)
	}
	if len(lr.Timers) != 1 || lr.Timers[0].ItemID != first.ItemID {
		t.Fatalf("同一幂等键只应受理一条计时: %+v", lr.Timers)
	}

	// 第一次派发自己的 done 先取走；之后剩下的任何补报都只能来自「重复帧又起了一条计时」。
	takeReport(t, c, "done", first.ItemID)
	assertNoReports(t, c, 500*time.Millisecond)

	// 负对照：换一个幂等键 = 另一次派发，必须真的再起一条计时。
	third := dispatchSleep(t, cl, sleepFrame(t, "w-idem", "caller", "call-idem-2", "call-idem-2", nil,
		protocol.TimerSleepPayload{MS: 150}))
	if third.ItemID == first.ItemID {
		t.Fatalf("不同幂等键不应复用同一受理句柄: %+v", third)
	}
	takeReport(t, c, "done", third.ItemID)
}

// TestSleepCardDeclaresDispatchIdempotency：名片上 sleep 声明 idempotent + 保留时长，
// 与实现（骨架的 SPv2 重放缓存）同一份保证。
func TestSleepCardDeclaresDispatchIdempotency(t *testing.T) {
	sc := startStubCenter(t)
	startTimer(t, sc, server.Config{})

	sc.mu.Lock()
	card := sc.cards["timer"]
	sc.mu.Unlock()
	byName := map[string]spv2.Method{}
	for _, m := range card.Methods {
		byName[m.Name] = m
	}
	m, ok := byName["sleep"]
	if !ok {
		t.Fatalf("服务卡里没有 sleep: %+v", card.Methods)
	}
	if !m.Idempotent {
		t.Fatal("sleep 应在名片上声明 idempotent: true")
	}
	if m.IdempotencyTTLMS != time.Hour.Milliseconds() {
		t.Fatalf("sleep 的 idempotency_ttl_ms = %d, want %d", m.IdempotencyTTLMS, time.Hour.Milliseconds())
	}
	if byName["cancel"].Idempotent {
		t.Fatal("cancel 是同步控制动作，不应声明派发幂等（重复撤销本来就回 unknown，不重复补报）")
	}
}
