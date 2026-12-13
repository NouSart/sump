package server

// 第三步 M1（mcp 侧）：补报按帧头 report_to 路由、回传 call_id、受理即补 accepted，
// 以及异步导入按幂等键只提交一次。
//
// 三条契约：
//  1. 帧头带 report_to（走账本）→ 受理补报与终态补报全部发往 report_to，帧头带 call_id；
//     受理补报 report_seq=1、report_id 非空，终态 seq 更大且各自有自己的 report_id；
//     派发来源那个调用方一条补报都收不到（不双发）。
//  2. 帧头没有 report_to（旧调用方）→ 不发受理补报，终态补报按原路回 frame.from，
//     帧头不带 call_id、载荷不带 report_id/report_seq（线上形状不变）。
//  3. 同一幂等键的重复派发 → 远端工具只执行一次，两次拿回同一份受理回执，
//     只有一条受理补报与一条终态补报。

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// importReportSink 是补报接收方替身：一个只有 report_result 的原生对端。
// 补报按到达顺序进通道（带着帧头，用来核对 call_id）；已到但当前断言还用不上的
// 补报留在 seen 里，按句柄认领、不丢。
type importReportSink struct {
	peer *nativePeer
	got  chan receivedImportReport
	seen []receivedImportReport
}

func startImportReportSink(t *testing.T, name string) *importReportSink {
	t.Helper()
	sink := &importReportSink{got: make(chan receivedImportReport, 16)}
	sink.peer = newNativePeer(t, name, []string{"report_result"}, func(call *spv2.Call) (any, error) {
		var p protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return nil, err
		}
		sink.got <- receivedImportReport{frame: call.Frame, result: p}
		return map[string]any{"received": true}, nil
	})
	return sink
}

// card 把这个替身登记成名册里的一项（补报目标必须能从名册解析出地址）。
func (s *importReportSink) card(name string) protocol.ServiceCard {
	return protocol.ServiceCard{Name: name, Addr: s.peer.URL(),
		Methods: []spv2.Method{{Name: "report_result"}}}
}

// takeImportReport 认领指定句柄、指定阶段的补报。
func takeImportReport(t *testing.T, sink *importReportSink, phase, itemID string) receivedImportReport {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		for i, report := range sink.seen {
			if report.result.Phase == phase && (itemID == "" || report.result.ItemID == itemID) {
				sink.seen = append(sink.seen[:i], sink.seen[i+1:]...)
				return report
			}
		}
		select {
		case report := <-sink.got:
			sink.seen = append(sink.seen, report)
		case <-deadline:
			t.Fatalf("等待补报超时：phase=%s item=%q；已收到 %v", phase, itemID, importPhasesOf(sink.seen))
		}
	}
}

// assertNoImportReports 断言窗口期内一条补报都没到（不双发的对照）。
func assertNoImportReports(t *testing.T, sink *importReportSink, window time.Duration) {
	t.Helper()
	if len(sink.seen) > 0 {
		t.Fatalf("不该收到补报，却已有 %v", importPhasesOf(sink.seen))
	}
	deadline := time.After(window)
	for {
		select {
		case report := <-sink.got:
			t.Fatalf("不该收到补报，却收到: phase=%s item=%s call_id=%q",
				report.result.Phase, report.result.ItemID, report.frame.CallID)
		case <-deadline:
			return
		}
	}
}

func importPhasesOf(reports []receivedImportReport) []string {
	out := make([]string, 0, len(reports))
	for _, r := range reports {
		out = append(out, r.result.Phase+"/"+r.result.ItemID)
	}
	return out
}

// startLedgerImportGateway 起一个异步 import 网关：endpoint 是远端 MCP 工具，cards 是名册
// （补报目标要在里面，mcp 按名册解析目标地址）。
func startLedgerImportGateway(t *testing.T, endpoint string, cards []protocol.ServiceCard) *Server {
	t.Helper()
	c := lookupImport()
	c.Async = true
	policy, err := json.Marshal(exportPolicy{
		Exports: []string{},
		Remotes: []RemoteConfig{{ID: "demo", URL: endpoint}},
		Imports: []ImportConfig{c},
	})
	if err != nil {
		t.Fatal(err)
	}
	return startGateway(t, Config{AsyncTimeout: 5 * time.Second}, cards, string(policy))
}

// dialGateway 以 SUMP 调用方身份（identity）连上 mcp 的原生 /spv2，用来发带账本帧头的
// 派发帧。strict：一条连接只有一个身份，帧的 from.id 必须等于 identity。
func dialGateway(t *testing.T, s *Server, identity string) *spv2.Client {
	t.Helper()
	return dialIdentity(t, s.WsURL(), identity)
}

// importDispatchFrame 构造一帧带账本帧头的导入派发：from 是派发来源，
// reportTo=nil 表示帧头不带 report_to（旧调用方路径）。
func importDispatchFrame(t *testing.T, work, from, callID, idemKey string, reportTo *spv2.Ref) spv2.Frame {
	t.Helper()
	f, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("mcp"), "remote_lookup",
		map[string]any{"key": "x"})
	if err != nil {
		t.Fatal(err)
	}
	f.CallID = callID
	f.ReportTo = reportTo
	f.IdempotencyKey = idemKey
	// 第四步 D：导入方法要求 shell 能力（签发者 = 帧头 from 那个连接身份）。
	f.Cap = testIdentityShellToken(t, from)
	// 帧是用例自己拼的：先走一遍协议校验，别让 mcp 替用例背锅。
	if err := f.Validate(); err != nil {
		t.Fatalf("构造的派发帧不合法: %v", err)
	}
	return f
}

// dispatchImport 发一帧导入派发并解出受理回执（未受理即失败）。
func dispatchImport(t *testing.T, cl *spv2.Client, f spv2.Frame) importReceipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := cl.Call(ctx, f)
	if err != nil {
		t.Fatalf("导入未被受理: %v", err)
	}
	var receipt importReceipt
	if err := protocol.DecodeRaw(resp.Body, &receipt); err != nil {
		t.Fatalf("受理回执解析失败: %v", err)
	}
	if receipt.ItemID == "" || receipt.Phase != "accepted" {
		t.Fatalf("受理回执不符: %+v", receipt)
	}
	return receipt
}

// TestAsyncImportRoutesReportsToReportTo：走账本的派发，补报只发往 report_to，
// 帧头回传 call_id，受理补报 seq=1，终态 seq 更大且各自有自己的 report_id。
func TestAsyncImportRoutesReportsToReportTo(t *testing.T) {
	remote := importFixture(t, lookupTool(), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: "远端结果"}},
			StructuredContent: map[string]any{"value": "done"},
		}, nil
	})
	origin := startImportReportSink(t, "origin")
	target := startImportReportSink(t, "ledger-target")
	s := startLedgerImportGateway(t, remote.URL, []protocol.ServiceCard{
		origin.card("origin"),
		target.card("ledger-target"),
	})
	cl := dialGateway(t, s, "origin")

	reportTo := spv2.ServiceRef("ledger-target")
	receipt := dispatchImport(t, cl, importDispatchFrame(t, "w-ledger", "origin", "call-m1", "call-m1", &reportTo))

	accepted := takeImportReport(t, target, "accepted", receipt.ItemID)
	if accepted.frame.CallID != "call-m1" {
		t.Fatalf("受理补报的帧头 call_id = %q, want call-m1", accepted.frame.CallID)
	}
	if accepted.result.ReportSeq != 1 {
		t.Fatalf("受理补报的 report_seq = %d, want 1", accepted.result.ReportSeq)
	}
	if accepted.result.ReportID == "" {
		t.Fatal("受理补报的 report_id 不应为空")
	}
	if accepted.result.Final {
		t.Fatal("受理补报不是终态（执行结束还会再补一条）")
	}

	done := takeImportReport(t, target, "completed", receipt.ItemID)
	if done.frame.CallID != "call-m1" {
		t.Fatalf("终态补报的帧头 call_id = %q, want call-m1", done.frame.CallID)
	}
	if done.result.ReportSeq <= accepted.result.ReportSeq {
		t.Fatalf("终态 report_seq (%d) 应大于受理补报 (%d)", done.result.ReportSeq, accepted.result.ReportSeq)
	}
	if done.result.ReportID == "" || done.result.ReportID == accepted.result.ReportID {
		t.Fatalf("每条补报应各有自己的 report_id: accepted=%q done=%q",
			accepted.result.ReportID, done.result.ReportID)
	}
	if !done.result.Final {
		t.Fatalf("终态补报应是 final: %+v", done.result)
	}
	// 载荷内容保持 mcp 现有的形状：is_error / content / structured_content 都在 data 里。
	var data map[string]any
	if err := protocol.DecodeRaw(done.result.Data, &data); err != nil {
		t.Fatalf("终态补报的 data 解析失败: %v", err)
	}
	if data["phase"] != "completed" || data["is_error"] != false ||
		data["structured_content"].(map[string]any)["value"] != "done" {
		t.Fatalf("结构化结果丢了: %#v", data)
	}
	content := data["content"].([]any)[0].(map[string]any)
	if content["type"] != "text" || content["text"] != "远端结果" {
		t.Fatalf("工具内容丢了: %#v", content)
	}

	// 不双发：派发来源那个调用方一条补报都不该收到。
	assertNoImportReports(t, origin, 400*time.Millisecond)
}

// TestAsyncImportWithoutReportToKeepsLegacyPath：帧头没有 report_to 的派发保持原样——
// 不发受理补报，终态补报回 frame.from，帧头与载荷都不带账本标识。
func TestAsyncImportWithoutReportToKeepsLegacyPath(t *testing.T) {
	remote := importFixture(t, lookupTool(), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: "legacy-result"}},
			StructuredContent: map[string]any{"value": "legacy"},
		}, nil
	})
	origin := startImportReportSink(t, "origin")
	s := startLedgerImportGateway(t, remote.URL, []protocol.ServiceCard{origin.card("origin")})
	cl := dialGateway(t, s, "origin")

	// 带 call_id 但没有 report_to：证明「发不发受理补报」由 report_to 决定，不看 call_id。
	receipt := dispatchImport(t, cl, importDispatchFrame(t, "w-plain", "origin", "call-plain", "", nil))

	done := takeImportReport(t, origin, "completed", receipt.ItemID)
	if done.frame.To.ID != "origin" {
		t.Fatalf("旧调用方的补报应发回原调用方 origin，实际 %+v", done.frame.To)
	}
	if done.frame.CallID != "" {
		t.Fatalf("非账本调用的补报帧不该带 call_id，实际 %q", done.frame.CallID)
	}
	if done.result.ReportID != "" || done.result.ReportSeq != 0 {
		t.Fatalf("非账本调用的补报不该带 report_id/report_seq: id=%q seq=%d",
			done.result.ReportID, done.result.ReportSeq)
	}
	if !done.result.Final || !strings.Contains(done.result.Text, "legacy-result") {
		t.Fatalf("终态补报不符: %+v", done.result)
	}
	var data map[string]any
	if err := protocol.DecodeRaw(done.result.Data, &data); err != nil {
		t.Fatalf("终态补报的 data 解析失败: %v", err)
	}
	if data["phase"] != "completed" || data["is_error"] != false ||
		data["structured_content"].(map[string]any)["value"] != "legacy" {
		t.Fatalf("结构化结果丢了: %#v", data)
	}
	// 旧调用方不期望受理补报（它先于执行发出，若发了这里必然看得到）。
	assertNoImportReports(t, origin, 400*time.Millisecond)
}

// TestDuplicateAsyncImportDispatchSubmitsOnce：同一幂等键的派发帧发两次 →
// 远端工具只执行一次、两次拿回同一份受理回执、只有一条受理补报与一条终态补报。
func TestDuplicateAsyncImportDispatchSubmitsOnce(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	var executions atomic.Int32
	remote := importFixture(t, lookupTool(), func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if executions.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &mcp.CallToolResult{StructuredContent: map[string]any{"value": "once"}}, nil
	})
	target := startImportReportSink(t, "ledger-target")
	s := startLedgerImportGateway(t, remote.URL, []protocol.ServiceCard{target.card("ledger-target")})
	cl := dialGateway(t, s, "reasoner")

	reportTo := spv2.ServiceRef("ledger-target")
	first := dispatchImport(t, cl, importDispatchFrame(t, "w-idem", "reasoner", "call-idem-1", "call-idem-1", &reportTo))
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("远端工具未开始执行")
	}
	// 重试帧：新帧、新帧 id，同样的幂等键（真实重试就是这样）。
	second := dispatchImport(t, cl, importDispatchFrame(t, "w-idem", "reasoner", "call-idem-1", "call-idem-1", &reportTo))
	if second != first {
		t.Fatalf("同一幂等键的重复派发应拿回同一份受理回执: first=%+v second=%+v", first, second)
	}

	takeImportReport(t, target, "accepted", first.ItemID)
	once.Do(func() { close(release) })
	done := takeImportReport(t, target, "completed", first.ItemID)
	if done.result.ItemID != first.ItemID || !strings.Contains(done.result.Text, "once") {
		t.Fatalf("终态补报不符: %+v", done.result)
	}
	// 多余的补报只可能来自「重复帧又提交了一次」。
	assertNoImportReports(t, target, 400*time.Millisecond)
	if executions.Load() != 1 {
		t.Fatalf("同一幂等键重复派发提交了 %d 次远端工具", executions.Load())
	}
}

// TestImportMethodsDeclareDispatchIdempotency：名片上只有受理类的异步 import 声明
// idempotent + 保留时长（与骨架的重放缓存同一份保证）；同步 import 不声明。
func TestImportMethodsDeclareDispatchIdempotency(t *testing.T) {
	async := lookupImport()
	async.Action = "async_lookup"
	async.Async = true
	i, err := NewImports([]RemoteConfig{{ID: "demo", URL: "http://127.0.0.1:1/mcp"}},
		[]ImportConfig{lookupImport(), async}, time.Second, 16384, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Close)

	byName := map[string]spv2.Method{}
	for _, m := range i.NativeMethods() {
		byName[m.Name] = m
	}
	as := byName["async_lookup"]
	if !as.Idempotent {
		t.Fatal("异步 import 应在名片上声明 idempotent: true")
	}
	if as.IdempotencyTTLMS != time.Hour.Milliseconds() {
		t.Fatalf("异步 import 的 idempotency_ttl_ms = %d, want %d", as.IdempotencyTTLMS, time.Hour.Milliseconds())
	}
	sync := byName["remote_lookup"]
	if sync.Idempotent || sync.IdempotencyTTLMS != 0 {
		t.Fatalf("同步 import 没有受理回执可重放，不应声明派发幂等: %+v", sync)
	}
}
