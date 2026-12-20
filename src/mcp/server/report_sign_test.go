package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/vmihailenco/msgpack/v5"
)

type mcpLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *mcpLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *mcpLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type signedImportArrival struct {
	frame   spv2.Frame
	body    []byte
	payload protocol.AsyncResultPayload
}

type signedImportSink struct {
	peer *nativePeer
	got  chan signedImportArrival
	seen []signedImportArrival
}

func startSignedImportSink(t *testing.T, name string) *signedImportSink {
	return startSignedImportSinkWithReply(t, name, nil)
}

func startSignedImportSinkWithReply(t *testing.T, name string, reply func(*spv2.Call) (any, error)) *signedImportSink {
	t.Helper()
	sink := &signedImportSink{got: make(chan signedImportArrival, 16)}
	sink.peer = newNativePeer(t, name, []string{"report_result"}, func(call *spv2.Call) (any, error) {
		body := append([]byte(nil), call.Frame.Body...)
		var payload protocol.AsyncResultPayload
		if err := protocol.DecodeRaw(body, &payload); err != nil {
			return nil, err
		}
		sink.got <- signedImportArrival{frame: call.Frame, body: body, payload: payload}
		if reply != nil {
			return reply(call)
		}
		return map[string]any{"received": true}, nil
	})
	return sink
}

func (s *signedImportSink) card(name string) protocol.ServiceCard {
	return protocol.ServiceCard{Name: name, Addr: s.peer.URL(),
		Methods: []spv2.Method{{Name: "report_result"}}}
}

func (s *signedImportSink) take(t *testing.T, phase, itemID string) signedImportArrival {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		for i, arrival := range s.seen {
			if arrival.payload.Phase == phase && (itemID == "" || arrival.payload.ItemID == itemID) {
				s.seen = append(s.seen[:i], s.seen[i+1:]...)
				return arrival
			}
		}
		select {
		case arrival := <-s.got:
			s.seen = append(s.seen, arrival)
		case <-deadline:
			t.Fatalf("等待 MCP 补报超时: phase=%s item=%q；已收 %v", phase, itemID, s.phases())
		}
	}
}

func (s *signedImportSink) assertEmpty(t *testing.T, window time.Duration) {
	t.Helper()
	if len(s.seen) > 0 {
		t.Fatalf("不该收到 MCP 补报，却已有 %v", s.phases())
	}
	deadline := time.After(window)
	for {
		select {
		case arrival := <-s.got:
			t.Fatalf("不该收到 MCP 补报，却收到 phase=%s item=%s", arrival.payload.Phase, arrival.payload.ItemID)
		case <-deadline:
			return
		}
	}
}

func (s *signedImportSink) phases() []string {
	out := make([]string, 0, len(s.seen))
	for _, arrival := range s.seen {
		out = append(out, arrival.payload.Phase+"/"+arrival.payload.ItemID)
	}
	return out
}

func importReportingPublicKey(t *testing.T, s *Server) []byte {
	t.Helper()
	encoded := s.svc.PublicKey()
	if encoded == "" {
		t.Fatal("mcp 公钥为空")
	}
	pub, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(pub) != 32 {
		t.Fatalf("mcp 公钥格式错误: len=%d err=%v", len(pub), err)
	}
	return pub
}

func importWireRawFields(arrival signedImportArrival) reportsig.RawFields {
	return reportsig.RawFields{
		Work: arrival.frame.Work, CallID: arrival.frame.CallID, SourceService: "mcp",
		ReportID: arrival.payload.ReportID, ReportSeq: int64(arrival.payload.ReportSeq),
		RemoteItemID: arrival.payload.ItemID, RawPhase: arrival.payload.Phase, Final: arrival.payload.Final,
		Text: arrival.payload.Text, Data: arrival.payload.Data,
	}
}

func verifySignedImportArrival(t *testing.T, pub []byte, arrival signedImportArrival, fingerprint, work, callID string) {
	t.Helper()
	payload := arrival.payload
	if arrival.frame.From.ID != "mcp" || arrival.frame.Work != work || arrival.frame.CallID != callID {
		t.Fatalf("MCP 补报帧头不符: %+v", arrival.frame)
	}
	if payload.ReportID == "" {
		t.Fatal("账本补报缺 report_id")
	}
	if payload.SigAlg != reportsig.AlgEd25519 || payload.SignerKeyFP != fingerprint || len(payload.Sig) != 64 {
		t.Fatalf("MCP 签名字段形状不符: alg=%q fp=%q siglen=%d", payload.SigAlg, payload.SignerKeyFP, len(payload.Sig))
	}
	env := reportsig.Envelope{SigAlg: payload.SigAlg, SignerKeyFP: payload.SignerKeyFP, Sig: payload.Sig}
	if err := reportsig.Verify(pub, importWireRawFields(arrival), reportsig.RoleOwnerTool, env); err != nil {
		t.Fatalf("MCP 线上补报验签失败: %v", err)
	}
	var wireMap map[string]any
	if err := msgpack.Unmarshal(arrival.body, &wireMap); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sig_alg", "signer_key_fp", "sig", "report_id", "report_seq"} {
		if _, ok := wireMap[key]; !ok {
			t.Fatalf("MCP 线上载荷缺少 %q: %#v", key, wireMap)
		}
	}
	if wireMap["sig_alg"] != payload.SigAlg || wireMap["signer_key_fp"] != payload.SignerKeyFP ||
		wireMap["report_id"] != payload.ReportID {
		t.Fatalf("MCP 线上载荷与签发字段不一致: %#v", wireMap)
	}
}

func TestAsyncImportLedgerReportsSignedAndMatchWire(t *testing.T) {
	remote := importFixture(t, lookupTool(), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: "远端签名结果"}},
			StructuredContent: map[string]any{"value": "signed"},
		}, nil
	})
	origin := startSignedImportSink(t, "origin")
	target := startSignedImportSink(t, "ledger-target")
	s := startLedgerImportGateway(t, remote.URL, []protocol.ServiceCard{
		origin.card("origin"), target.card("ledger-target"),
	})
	realSign := s.asyncImports.signReport
	var signCalls atomic.Int32
	s.asyncImports.signReport = func(raw reportsig.RawFields, role string, seed []byte) (reportsig.Envelope, error) {
		signCalls.Add(1)
		return realSign(raw, role, seed)
	}
	cl := dialGateway(t, s, "origin")
	reportTo := spv2.ServiceRef("ledger-target")
	receipt := dispatchImport(t, cl, importDispatchFrame(t, "work-B10", "origin", "call-B10", "", &reportTo))
	accepted := target.take(t, "accepted", receipt.ItemID)
	completed := target.take(t, "completed", receipt.ItemID)

	pub := importReportingPublicKey(t, s)
	fingerprint, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	verifySignedImportArrival(t, pub, accepted, fingerprint, "work-B10", "call-B10")
	verifySignedImportArrival(t, pub, completed, fingerprint, "work-B10", "call-B10")
	if accepted.frame.To.ID != "ledger-target" || completed.frame.To.ID != "ledger-target" {
		t.Fatalf("账本补报目标错误: %s / %s", accepted.frame.To.ID, completed.frame.To.ID)
	}
	if accepted.payload.ReportSeq != 1 || completed.payload.ReportSeq != 2 ||
		accepted.payload.ReportID == completed.payload.ReportID {
		t.Fatalf("账本序号/标识不符: accepted=%+v completed=%+v", accepted.payload, completed.payload)
	}
	if accepted.payload.Final || !completed.payload.Final {
		t.Fatalf("final 标志不符: accepted=%v completed=%v", accepted.payload.Final, completed.payload.Final)
	}
	if accepted.payload.Phase != "accepted" || completed.payload.Phase != "completed" {
		t.Fatalf("补报相位不符: %s / %s", accepted.payload.Phase, completed.payload.Phase)
	}
	if len(accepted.payload.Data) != 0 {
		t.Fatal("accepted 不应携带 Data")
	}
	if len(completed.payload.Data) == 0 {
		t.Fatal("completed 应携带原始结构化 Data")
	}
	var data map[string]any
	if err := protocol.DecodeRaw(completed.payload.Data, &data); err != nil {
		t.Fatalf("completed Data 解码失败: %v", err)
	}
	if data["phase"] != "completed" || data["structured_content"].(map[string]any)["value"] != "signed" {
		t.Fatalf("completed Data 内容不符: %#v", data)
	}
	if !strings.Contains(completed.payload.Text, "远端签名结果") || !strings.Contains(accepted.payload.Text, "已受理") {
		t.Fatalf("补报正文不符: accepted=%q completed=%q", accepted.payload.Text, completed.payload.Text)
	}
	if signCalls.Load() != 2 {
		t.Fatalf("accepted 与 completed 应各签一次，实际 %d 次", signCalls.Load())
	}
	origin.assertEmpty(t, 350*time.Millisecond)
}

func TestAsyncImportNonLedgerNeverSigns(t *testing.T) {
	remote := importFixture(t, lookupTool(), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: "legacy-unsigned"}},
			StructuredContent: map[string]any{"value": "legacy"},
		}, nil
	})
	origin := startSignedImportSink(t, "session")
	s := startLedgerImportGateway(t, remote.URL, []protocol.ServiceCard{origin.card("session")})
	var signCalls atomic.Int32
	s.asyncImports.signReport = func(reportsig.RawFields, string, []byte) (reportsig.Envelope, error) {
		signCalls.Add(1)
		return reportsig.Envelope{}, errors.New("非账本异步导入不得调用签名助手")
	}
	cl := dialGateway(t, s, "session")
	receipt := dispatchImport(t, cl, importDispatchFrame(t, "work-B15", "session", "call-B15", "", nil))
	completed := origin.take(t, "completed", receipt.ItemID)
	if completed.frame.To.ID != "session" || completed.frame.CallID != "" || completed.frame.Work != "work-B15" {
		t.Fatalf("非账本终态帧头不符: %+v", completed.frame)
	}
	p := completed.payload
	if p.ReportID != "" || p.ReportSeq != 0 || p.SigAlg != "" || p.SignerKeyFP != "" || len(p.Sig) != 0 {
		t.Fatalf("非账本补报不得带账本标识或签名字段: %+v", p)
	}
	if !p.Final || p.Phase != "completed" || !strings.Contains(p.Text, "legacy-unsigned") || len(p.Data) == 0 {
		t.Fatalf("非账本终态内容不符: %+v", p)
	}
	if signCalls.Load() != 0 {
		t.Fatalf("非账本异步导入调用了签名助手 %d 次", signCalls.Load())
	}
	origin.assertEmpty(t, 350*time.Millisecond)

	route := &importRoute{caller: "session", reportTo: spv2.ServiceRef("session"), trace: "work-B15"}
	if _, err := s.prepareLedgerReport(route, p); err == nil {
		t.Fatal("非账本路由不得进入账本签发")
	}
	if signCalls.Load() != 0 || route.seq != 0 {
		t.Fatalf("非账本拒签后仍有副作用: sign=%d seq=%d", signCalls.Load(), route.seq)
	}
}

func TestLedgerImportFixedBytesRedeliverWithoutResigning(t *testing.T) {
	target := startSignedImportSink(t, "ledger-target")
	s := startGateway(t, Config{}, []protocol.ServiceCard{target.card("ledger-target")}, `{}`)
	realSign := s.asyncImports.signReport
	var signCalls atomic.Int32
	s.asyncImports.signReport = func(raw reportsig.RawFields, role string, seed []byte) (reportsig.Envelope, error) {
		signCalls.Add(1)
		return realSign(raw, role, seed)
	}
	sourceMap := map[string]any{
		"z": []any{1, "末"}, "a": "原值", "nested": map[string]any{"k": "v", "n": 42},
		"binary": []byte{0, 1, 2, 0xff},
	}
	rawData, err := protocol.EncodePayload(sourceMap)
	if err != nil {
		t.Fatal(err)
	}
	originalData := append([]byte(nil), rawData...)
	route := &importRoute{
		caller: "origin", reportTo: spv2.ServiceRef("ledger-target"),
		callID: "call-fixed", ledger: true, trace: "work-fixed",
	}
	p := protocol.AsyncResultPayload{ItemID: "item-fixed", Phase: "completed", Text: "固定正文", Data: rawData, Final: true}
	fixed, err := s.prepareLedgerReport(route, p)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte(nil), fixed.wire...)
	sourceMap["mutated"] = "after-freeze"
	delete(sourceMap, "a")
	p.Data[0] ^= 0xff
	for attempt := 1; attempt <= 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		ack, err := s.deliverLedgerReport(ctx, fixed)
		cancel()
		if err != nil {
			t.Fatalf("第 %d 次投递失败: %v", attempt, err)
		}
		if importDeliveryUnconfirmed(ack) {
			t.Fatalf("第 %d 次投递未获确认: %x", attempt, ack)
		}
	}
	first := target.take(t, "completed", "item-fixed")
	second := target.take(t, "completed", "item-fixed")
	for n, arrival := range []signedImportArrival{first, second} {
		if !bytes.Equal(arrival.body, want) {
			t.Fatalf("第 %d 次投递的 Body 与固定字节不同", n+1)
		}
		if !bytes.Equal(fixed.wire, want) {
			t.Fatalf("第 %d 次投递改写了缓存固定字节", n+1)
		}
		if arrival.frame.To.ID != "ledger-target" || arrival.frame.CallID != "call-fixed" ||
			arrival.frame.Work != "work-fixed" {
			t.Fatalf("第 %d 次投递帧头不一致: %+v", n+1, arrival.frame)
		}
		if !bytes.Equal(arrival.payload.Data, originalData) {
			t.Fatalf("第 %d 次投递的 Data 原值被改写: %x", n+1, arrival.payload.Data)
		}
	}
	if !bytes.Equal(first.body, second.body) {
		t.Fatal("同一固定报告两次投递的 Body 不一致")
	}
	if signCalls.Load() != 1 {
		t.Fatalf("同一固定报告应只签一次，实际 %d 次", signCalls.Load())
	}
	pub := importReportingPublicKey(t, s)
	fingerprint, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	verifySignedImportArrival(t, pub, first, fingerprint, "work-fixed", "call-fixed")
	if first.payload.ReportID != fixed.reportID || first.payload.ReportSeq != fixed.reportSeq {
		t.Fatalf("固定报告标识不符: wire=%+v fixed=%+v", first.payload, fixed)
	}
}

func startMCPReportGapGateway(t *testing.T, endpoint string, cards []protocol.ServiceCard,
	logger *log.Logger, reports chan<- protocol.ReportPayload, deliveryTimeout time.Duration) *Server {
	t.Helper()
	center := newNativePeer(t, "settings-center", []string{"register", "report"}, func(call *spv2.Call) (any, error) {
		if call.Frame.Method == "register" {
			return testRoster(cards), nil
		}
		var report protocol.ReportPayload
		if err := call.Frame.DecodeBody(&report); err != nil {
			return nil, err
		}
		if reports != nil {
			select {
			case reports <- report:
			default:
			}
		}
		return map[string]any{"ok": true}, nil
	})
	dir := t.TempDir()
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
	cfg := Config{
		Listen: "127.0.0.1:0", Center: center.URL(), HTTP: HTTPOptions{Listen: "127.0.0.1:0"},
		ConfigPath: filepath.Join(dir, "mcp.json"), SecretFile: filepath.Join(dir, "secret.json"),
		Logger: logger, KeyFile: "-", AuthMode: "strict",
		AsyncTimeout: 5 * time.Second, DeliveryTimeout: deliveryTimeout,
	}
	if err := os.WriteFile(cfg.ConfigPath, policy, 0600); err != nil {
		t.Fatal(err)
	}
	secret, _ := json.Marshal(map[string]any{"version": 1, "secrets": map[string]string{"http.token": gatewayToken}})
	if err := os.WriteFile(cfg.SecretFile, secret, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func waitForMCPLog(t *testing.T, logs *mcpLogBuffer, parts ...string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := logs.String()
		all := true
		for _, part := range parts {
			if !strings.Contains(got, part) {
				all = false
				break
			}
		}
		if all {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待日志超时，缺少 %v；当前日志: %s", parts, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAsyncImportLedgerSigningFailureRecordsGapWithoutSending(t *testing.T) {
	executed := make(chan struct{})
	var executions atomic.Int32
	remote := importFixture(t, lookupTool(), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		executions.Add(1)
		close(executed)
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: "已执行"}},
			StructuredContent: map[string]any{"value": "done"},
		}, nil
	})
	target := startSignedImportSink(t, "ledger-target")
	logs := &mcpLogBuffer{}
	reports := make(chan protocol.ReportPayload, 4)
	s := startMCPReportGapGateway(t, remote.URL, []protocol.ServiceCard{target.card("ledger-target")},
		log.New(logs, "", 0), reports, time.Second)
	var signCalls atomic.Int32
	s.asyncImports.signReport = func(reportsig.RawFields, string, []byte) (reportsig.Envelope, error) {
		signCalls.Add(1)
		return reportsig.Envelope{}, errors.New("测试：签名密钥不可用")
	}
	cl := dialGateway(t, s, "origin")
	reportTo := spv2.ServiceRef("ledger-target")
	receipt := dispatchImport(t, cl, importDispatchFrame(t, "work-gap", "origin", "call-gap", "", &reportTo))
	select {
	case <-executed:
	case <-time.After(5 * time.Second):
		t.Fatal("远端工具未执行")
	}
	gotLogs := waitForMCPLog(t, logs, "L2 缺口", "phase=accepted", "phase=completed")
	if !strings.Contains(gotLogs, "MCP 账本补报未发送") {
		t.Fatalf("签发失败日志缺少未发送说明: %s", gotLogs)
	}
	if strings.Contains(gotLogs, "未确认送达") {
		t.Fatalf("签发失败不应进入发送路径: %s", gotLogs)
	}
	select {
	case report := <-reports:
		if report.Kind != "fire" || !strings.Contains(report.Message, receipt.ItemID) ||
			!strings.Contains(report.Message, "L2 gap") {
			t.Fatalf("签发失败未上报 L2 缺口: %+v", report)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("签发失败未向设置中心上报 L2 缺口")
	}
	target.assertEmpty(t, 250*time.Millisecond)
	if signCalls.Load() != 2 {
		t.Fatalf("accepted 与终态各应尝试签发一次，实际 %d 次", signCalls.Load())
	}
	if executions.Load() != 1 {
		t.Fatalf("签发失败后远端业务被重放: executions=%d", executions.Load())
	}
}

func TestAsyncImportLedgerDeliveryFailureRecordsGapWithoutRetry(t *testing.T) {
	var executions atomic.Int32
	remote := importFixture(t, lookupTool(), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		executions.Add(1)
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: "已执行但未确认送达"}},
			StructuredContent: map[string]any{"value": "done"},
		}, nil
	})
	target := startSignedImportSinkWithReply(t, "ledger-target", func(*spv2.Call) (any, error) {
		return nil, errors.New("接收方暂时不可用")
	})
	logs := &mcpLogBuffer{}
	reports := make(chan protocol.ReportPayload, 4)
	s := startMCPReportGapGateway(t, remote.URL, []protocol.ServiceCard{target.card("ledger-target")},
		log.New(logs, "", 0), reports, 150*time.Millisecond)
	cl := dialGateway(t, s, "origin")
	reportTo := spv2.ServiceRef("ledger-target")
	receipt := dispatchImport(t, cl, importDispatchFrame(t, "work-unconfirmed", "origin", "call-unconfirmed", "", &reportTo))
	accepted := target.take(t, "accepted", receipt.ItemID)
	completed := target.take(t, "completed", receipt.ItemID)
	if accepted.payload.ReportSeq != 1 || completed.payload.ReportSeq != 2 {
		t.Fatalf("失败投递后的账本序号不符: %d / %d", accepted.payload.ReportSeq, completed.payload.ReportSeq)
	}
	gotLogs := waitForMCPLog(t, logs, "L2 缺口", "MCP 账本补报未确认送达", "phase=accepted", "phase=completed")
	if strings.Count(gotLogs, "MCP 账本补报未确认送达") != 2 {
		t.Fatalf("两条失败补报应各记一次缺口且不重试: %s", gotLogs)
	}
	select {
	case report := <-reports:
		if report.Kind != "fire" || !strings.Contains(report.Message, "delivery unconfirmed") ||
			!strings.Contains(report.Message, receipt.ItemID) {
			t.Fatalf("投递失败未上报 L2 缺口: %+v", report)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("投递失败未向设置中心上报")
	}
	target.assertEmpty(t, 350*time.Millisecond)
	if executions.Load() != 1 {
		t.Fatalf("投递失败导致远端业务重放: executions=%d", executions.Load())
	}
}

func TestMCPReportResultSchemaDeclaresSignatureFields(t *testing.T) {
	s := startGateway(t, Config{}, nil, `{}`)
	c := dialNativeMCP(t, s, "probe-schema")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	card, err := c.Hello(ctx, spv2.ServiceRef("probe-schema"), spv2.ServiceRef("mcp"))
	if err != nil {
		t.Fatal(err)
	}
	method, ok := card.Method("report_result")
	if !ok {
		t.Fatalf("名片缺少 report_result: %+v", card.Methods)
	}
	props, ok := method.Input["properties"].(map[string]any)
	if !ok {
		t.Fatalf("report_result.input 缺少 properties: %#v", method.Input)
	}
	for _, field := range []string{"sig_alg", "signer_key_fp", "sig"} {
		prop, ok := props[field].(map[string]any)
		if !ok || prop["description"] == "" {
			t.Fatalf("report_result.input 签名属性 %q 缺失或没有说明: %#v", field, props)
		}
	}
	if props["sig_alg"].(map[string]any)["type"] != "string" || props["signer_key_fp"].(map[string]any)["type"] != "string" {
		t.Fatalf("sig_alg/signer_key_fp 应为 string: %#v", props)
	}
	required, _ := method.Input["required"].([]any)
	for _, item := range required {
		switch item {
		case "sig_alg", "signer_key_fp", "sig":
			t.Fatalf("签名字段是可选加法字段，不应 required: %v", required)
		}
	}
}
