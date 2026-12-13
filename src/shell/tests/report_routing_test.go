package tests

// 第三步 M1（shell 侧）：补报按帧头 report_to 路由、回传 call_id、受理即补 accepted，
// 以及派发按幂等键只执行一次。
//
// 三条契约：
//  1. 帧头带 report_to（走账本）→ accepted / approved / 终态全部发往 report_to，帧头带 call_id，
//     accepted 的 report_seq=1、report_id 非空，终态 seq 更大；派发来源那个调用方一条都收不到。
//  2. 帧头没有 report_to（旧调用方，如网页终端直调）→ 不发 accepted，补报按原路回 frame.from。
//  3. 同一幂等键的重复派发 → 命令只执行一次，两次拿到同一份受理回执。

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/shell/server"
	"github.com/NouSart/sump/spv2"
)

// ledgerFrame 构造一帧带账本帧头的 run 派发：call_id / report_to / idempotency_key
// 由用例决定（nil = 帧头不带 report_to）。
func ledgerFrame(t *testing.T, work, from, callID, idemKey string, reportTo *spv2.Ref, payload protocol.ShellRunPayload) spv2.Frame {
	t.Helper()
	f, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("shell"), "run", payload)
	if err != nil {
		t.Fatal(err)
	}
	f.CallID = callID
	f.ReportTo = reportTo
	f.IdempotencyKey = idemKey
	// 帧是我们自己拼的：先走一遍协议校验，别让 shell 替用例背锅。
	if err := f.Validate(); err != nil {
		t.Fatalf("构造的派发帧不合法: %v", err)
	}
	return f
}

// dispatch 发一帧 run 并解出受理回执（未受理即失败）。
func dispatch(t *testing.T, c *spv2.Client, f spv2.Frame) protocol.ShellRunResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		t.Fatalf("run 未被受理: %v", err)
	}
	var res protocol.ShellRunResult
	if err := protocol.DecodeRaw(resp.Body, &res); err != nil {
		t.Fatalf("受理回执解析失败: %v", err)
	}
	if res.ItemID == "" || res.Phase != "queued" {
		t.Fatalf("受理回执不符: %+v", res)
	}
	return res
}

// TestReportToRoutesAcceptedAndTerminalToTarget：走账本的派发，补报只发往 report_to
// （派发来源那个调用方一条也收不到 = 不双发），帧头回传 call_id，受理补报 seq=1。
func TestReportToRoutesAcceptedAndTerminalToTarget(t *testing.T) {
	sc := startStubCenter(t)
	origin := startCaller(t, sc, "origin")        // 派发来源：只该收到受理回执，不该收到任何补报
	target := startCaller(t, sc, "ledger-target") // 补报目标：帧头 report_to 指到它
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}})
	c := sc.dialAs(t, "origin", s.WsURL())

	reportTo := spv2.ServiceRef("ledger-target")
	res := dispatch(t, c, ledgerFrame(t, "w-ledger", "origin", "call-A", "", &reportTo,
		protocol.ShellRunPayload{Command: echoCommand("sump-ledger-ok")}))

	accepted := waitObserved(t, target, "accepted")
	if accepted.payload.ItemID != res.ItemID {
		t.Fatalf("受理补报的句柄不符: %q != %q", accepted.payload.ItemID, res.ItemID)
	}
	if accepted.callID != "call-A" {
		t.Fatalf("受理补报的帧头 call_id = %q, want call-A", accepted.callID)
	}
	if accepted.payload.ReportSeq != 1 {
		t.Fatalf("受理补报的 report_seq = %d, want 1", accepted.payload.ReportSeq)
	}
	if accepted.payload.ReportID == "" {
		t.Fatal("受理补报的 report_id 不应为空")
	}
	if accepted.payload.Final {
		t.Fatal("accepted 不是终态（其后还有审批与执行结果）")
	}

	approved := waitObserved(t, target, "approved")
	if approved.callID != "call-A" {
		t.Fatalf("approved 的帧头 call_id = %q, want call-A", approved.callID)
	}
	if approved.payload.ReportSeq <= accepted.payload.ReportSeq {
		t.Fatalf("approved 的 report_seq (%d) 应大于 accepted (%d)", approved.payload.ReportSeq, accepted.payload.ReportSeq)
	}
	if approved.payload.ReportID == "" || approved.payload.ReportID == accepted.payload.ReportID {
		t.Fatalf("每条补报应各有自己的 report_id: accepted=%q approved=%q",
			accepted.payload.ReportID, approved.payload.ReportID)
	}
	if approved.payload.Final {
		t.Fatal("approved 不是终态")
	}

	done := waitObserved(t, target, "done")
	if done.payload.ItemID != res.ItemID || !done.payload.Final {
		t.Fatalf("终态补报不符: %+v", done.payload)
	}
	if done.callID != "call-A" {
		t.Fatalf("终态补报的帧头 call_id = %q, want call-A", done.callID)
	}
	if done.payload.ReportSeq <= approved.payload.ReportSeq {
		t.Fatalf("终态的 report_seq (%d) 应大于 approved (%d)", done.payload.ReportSeq, approved.payload.ReportSeq)
	}
	if d := eventData(t, done.payload); d.ExitCode != 0 || !strings.Contains(d.Stdout, "sump-ledger-ok") {
		t.Fatalf("终态补报的执行结果不符: %+v", d)
	}

	// 不双发：派发来源那个调用方一条补报都不该收到。
	assertNoReports(t, origin, 500*time.Millisecond)
}

// TestNoReportToFallsBackToCallerWithoutAccepted：帧头没有 report_to 的派发保持原样——
// 不发 accepted，补报回 frame.from，帧头照常回传 call_id（有则带、无则不带）。
func TestNoReportToFallsBackToCallerWithoutAccepted(t *testing.T) {
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}})
	c := sc.dialAs(t, "caller", s.WsURL())

	// 带 call_id 但没有 report_to：证明「发不发 accepted」由 report_to 决定，不看 call_id。
	res := dispatch(t, c, ledgerFrame(t, "w-plain", "caller", "call-B", "",
		nil, protocol.ShellRunPayload{Command: echoCommand("sump-plain-ok")}))

	approved := waitObserved(t, cl, "approved")
	if approved.payload.ItemID != res.ItemID {
		t.Fatalf("approved 的句柄不符: %q != %q", approved.payload.ItemID, res.ItemID)
	}
	if approved.callID != "call-B" {
		t.Fatalf("补报帧头应回传派发帧的 call_id: got %q, want call-B", approved.callID)
	}
	done := waitObserved(t, cl, "done")
	if done.payload.ItemID != res.ItemID || !done.payload.Final {
		t.Fatalf("终态补报不符: %+v", done.payload)
	}
	if done.callID != "call-B" {
		t.Fatalf("终态补报的帧头 call_id = %q, want call-B", done.callID)
	}

	// 旧调用方不期望 accepted（它先于 approved 发出，若发了这里必然看得到）。
	assertNoReports(t, cl, 400*time.Millisecond)
}

// appendLineCommand 给出「往 path 追加一行」的可移植命令，并返回钉住哪个解释器执行它。
// 用一个会留下可数副作用的命令来取证「只执行一次」。
func appendLineCommand(t *testing.T, path string) (shellExe, command string) {
	t.Helper()
	slash := filepath.ToSlash(path)
	if exe, err := exec.LookPath("bash"); err == nil {
		return exe, fmt.Sprintf("printf 'x\\n' >> '%s'", slash)
	}
	if exe, err := exec.LookPath("sh"); err == nil {
		return exe, fmt.Sprintf("printf 'x\\n' >> '%s'", slash)
	}
	if exe, err := exec.LookPath("pwsh"); err == nil {
		return exe, fmt.Sprintf("Add-Content -LiteralPath '%s' -Value x", path)
	}
	if exe, err := exec.LookPath("powershell"); err == nil {
		return exe, fmt.Sprintf("Add-Content -LiteralPath '%s' -Value x", path)
	}
	if exe, err := exec.LookPath("cmd"); err == nil {
		return exe, fmt.Sprintf("echo x>>\"%s\"", path)
	}
	t.Skip("找不到可用的 shell，跳过需要真子进程的用例")
	return "", ""
}

// countLines 数文件里有几行（读不到算 0 行：命令还没跑完）。
func countLines(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

// TestDuplicateDispatchRunsOnce：同一幂等键的派发帧发两次 → 命令只执行一次、
// 两次拿到同一份受理回执；换一个幂等键则应再执行一次（证明去重是按键的，不是「只跑一次」）。
func TestDuplicateDispatchRunsOnce(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "runs.txt")
	shellExe, command := appendLineCommand(t, marker)
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: root, Shell: shellExe, Approver: allowAll{}})
	c := sc.dialAs(t, "caller", s.WsURL())
	payload := protocol.ShellRunPayload{Command: command}

	first := dispatch(t, c, ledgerFrame(t, "w-idem", "caller", "call-idem-1", "call-idem-1", nil, payload))
	// 重试帧：新帧、新帧 id，同样的幂等键（真实重试就是这样）。
	second := dispatch(t, c, ledgerFrame(t, "w-idem", "caller", "call-idem-1", "call-idem-1", nil, payload))
	if second != first {
		t.Fatalf("同一幂等键的重复派发应拿回同一份受理回执: first=%+v second=%+v", first, second)
	}

	// 第一次执行自己的两条补报（approved 非终态 + done 终态）——先把它们取走，
	// 之后剩下的任何补报都只能来自「重复帧又起了一个任务」。
	waitReportItem(t, cl, "approved", first.ItemID)
	waitReportItem(t, cl, "done", first.ItemID)
	// 重复帧不该起第二个任务：它的 approved / done 一条都不该到。
	assertNoReports(t, cl, 600*time.Millisecond)
	if n := countLines(t, marker); n != 1 {
		t.Fatalf("同一幂等键重复派发后命令执行了 %d 次（应恰好 1 次）", n)
	}

	// 负对照：换一个幂等键 = 另一次派发，必须真的再执行一次。
	third := dispatch(t, c, ledgerFrame(t, "w-idem", "caller", "call-idem-2", "call-idem-2", nil, payload))
	if third.ItemID == first.ItemID {
		t.Fatalf("不同幂等键不应复用同一受理句柄: %+v", third)
	}
	waitReportItem(t, cl, "done", third.ItemID)
	if n := countLines(t, marker); n != 2 {
		t.Fatalf("不同幂等键应各自执行一次，实际累计 %d 行（应 2 行）", n)
	}
}

// TestRunCardDeclaresDispatchIdempotency：名片上 run 声明 idempotent + 保留时长，
// 与实现（dispatch_idempotency.go）同一份保证。
func TestRunCardDeclaresDispatchIdempotency(t *testing.T) {
	sc := startStubCenter(t)
	s := startShell(t, sc, server.Config{Root: t.TempDir()})
	c := sc.dialAs(t, "tester", s.WsURL())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	card, err := c.Hello(ctx, spv2.ServiceRef("tester"), spv2.ServiceRef("shell"))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := card.Method("run")
	if !ok {
		t.Fatalf("服务卡里没有 run: %+v", card.Methods)
	}
	if !m.Idempotent {
		t.Fatal("run 应在名片上声明 idempotent: true")
	}
	if m.IdempotencyTTLMS != time.Hour.Milliseconds() {
		t.Fatalf("run 的 idempotency_ttl_ms = %d, want %d", m.IdempotencyTTLMS, time.Hour.Milliseconds())
	}
}
