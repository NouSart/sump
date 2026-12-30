package session

// report_result（工具直报补报入账，第三步 M1）的行为测试：
// 真 WS + 真 SQLite + 设置中心替身；通知用真实假 agent 服务接收（注册进同一个中心）。
//
// 覆盖：受理补报推进 created→accepted 并回填 remote_item_id；终态补报关闭调用并写消息；
// 同键同载荷重放 duplicate（库中只有一条消息、不再通知）；同键不同载荷 conflict；
// 非受理方服务 permission_denied 且零副作用；未知 call_id not_found；
// 通知发往 works.agent 且载荷符合契约；终态 work 只入账不通知；通知失败不影响 recorded；
// 账本词汇外的补报（progress / phase-final 不自洽）只入消息与回执、calls 行不动。

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// reportEnv 是一次直报测试的环境：session 服务 + 会话库 + 可选的假 agent
// + 假入口 frontend（捕获 tool_result 实况；M2 边界 3 由 session 在异步终态入账后推）。
type reportEnv struct {
	srv           *Server
	st            *store.Store
	resumes       chan protocol.ResumePayload // 假 agent 收到的 resume 载荷（无 agent 时为 nil）
	resumeCaps    chan string                 // 假 agent 收到的 resume 帧头 cap（第四步 D3-2 的负向断言）
	entry         *service.Service            // 假入口（名册声明 progress 与否由 startReportEnvEntry 决定）
	entryProgress chan progressPayload        // 假入口收到的实况载荷
}

// startReportEnv 起 session（接设置中心替身）；agentName 非空时再起一个同名假 agent
// 服务注册进同一个中心，用 resume method 捕获通知载荷。入口 frontend 声明 progress。
func startReportEnv(t *testing.T, agentName string) *reportEnv {
	t.Helper()
	return startReportEnvEntry(t, agentName, true)
}

// startReportEnvEntry 同 startReportEnv，但可指定入口是否在名册上声明 progress
// （不声明时 session 不该推实况——负向对照用入口指标取证）。
func startReportEnvEntry(t *testing.T, agentName string, entryDeclaresProgress bool) *reportEnv {
	t.Helper()
	sc := startStubCenter(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(Config{
		Listen: "127.0.0.1:0", Center: sc.URL(), Store: st, DBPath: "test-report.db",
		HeartbeatInterval: 200 * time.Millisecond,
		// 显式严格模式：入站 hello 必须验签，帧的 from.id 必须等于连接身份。
		AuthMode: "strict", KeyFile: "-", EnrollFile: testEnrollFile(t),
	}, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	env := &reportEnv{srv: srv, st: st}
	if agentName != "" {
		env.resumes = make(chan protocol.ResumePayload, 16)
		env.resumeCaps = make(chan string, 16)
		peer := service.New(service.Config{
			Name: agentName, Listen: "127.0.0.1:0", Center: sc.URL(), SecretFile: "-",
			KeyFile: "-", // 只放内存：测试不落 data/keys
			Logger:  log.New(io.Discard, "", 0),
		})
		peer.HandleNative(spv2.Method{
			Name:  "resume",
			Input: map[string]any{"type": "object"},
		}, func(_ context.Context, call *spv2.Call) error {
			var p protocol.ResumePayload
			if err := call.Frame.DecodeBody(&p); err != nil {
				return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
			}
			env.resumes <- p
			env.resumeCaps <- call.Frame.Cap
			return call.Reply(map[string]any{"ok": true})
		})
		if err := peer.Start(ctx); err != nil {
			t.Fatalf("启动假 agent %s: %v", agentName, err)
		}
		t.Cleanup(peer.Shutdown)
		waitRosterName(t, srv, agentName)
	}
	// 假入口 frontend：声明 progress 时捕获实况载荷；不声明时不注册 progress
	// （session 若误推，入口回 not_found，负向用例用入口指标取证）。
	env.entryProgress = make(chan progressPayload, 32)
	env.entry = service.New(service.Config{
		Name: "frontend", Listen: "127.0.0.1:0", Center: sc.URL(), SecretFile: "-",
		KeyFile: "-", // 只放内存：测试不落 data/keys
		Logger:  log.New(io.Discard, "", 0),
	})
	if entryDeclaresProgress {
		env.entry.HandleNative(spv2.Method{
			Name: "progress", Input: map[string]any{"type": "object"},
		}, func(_ context.Context, call *spv2.Call) error {
			var p progressPayload
			if err := call.Frame.DecodeBody(&p); err != nil {
				return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
			}
			env.entryProgress <- p
			return call.Reply(map[string]any{"accepted": true})
		})
	}
	if err := env.entry.Start(ctx); err != nil {
		t.Fatalf("启动假入口 frontend: %v", err)
	}
	t.Cleanup(env.entry.Shutdown)
	waitRosterName(t, srv, "frontend")
	return env
}

// seedReportWork 登记测试 work（agent 指向 agentName，entry=frontend）。
func seedReportWork(t *testing.T, st *store.Store, work, agentName string) {
	t.Helper()
	if _, err := st.EnsureWork(context.Background(), spv2.Work{
		ID: work, Root: work, Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("owner"), Agent: spv2.AgentRef(agentName),
		Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
	}); err != nil {
		t.Fatalf("登记 work %s: %v", work, err)
	}
}

// reportFrame 构造一次直报调用（帧头 work + call_id + from，载荷 AsyncResultPayload）。
func reportFrame(t *testing.T, work, callID string, from spv2.Ref, p protocol.AsyncResultPayload) *spv2.Call {
	t.Helper()
	body, err := protocol.EncodePayload(p)
	if err != nil {
		t.Fatal(err)
	}
	return &spv2.Call{Frame: spv2.Frame{Work: work, From: from, CallID: callID, Body: body}}
}

// doReport 经真 strict 回环发送一条已签 report_result；空身份仍直调以验证无章拒绝。
func doReport(t *testing.T, env *reportEnv, work, callID string, from spv2.Ref, p protocol.AsyncResultPayload) (reportResultReceipt, error) {
	t.Helper()
	if from.ID == "" {
		return env.srv.reportResult(context.Background(), reportFrame(t, work, callID, from, p))
	}
	role := reportsig.RoleOwnerTool
	if w, werr := env.st.GetWork(context.Background(), work); werr == nil && w.Agent.ID == from.ID {
		var sync bool
		if qerr := env.st.DB().QueryRow(`SELECT sync FROM calls WHERE id = ?`, callID).Scan(&sync); qerr == nil && sync {
			role = reportsig.RoleWorkAgent
		}
	}
	p = admSignResult(t, work, callID, from.ID, role, p)
	conn := dialAs(t, context.Background(), env.srv.WsURL(), "session", from.ID)
	raw, err := t9Send(t, conn, t9ReportResultFrame(t, work, callID, from, p))
	if err != nil {
		return reportResultReceipt{}, err
	}
	var out reportResultReceipt
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatalf("解码 report_result 回执: %v", err)
	}
	return out, nil
}

// acceptedReport / doneReport 是两条合法补报载荷。
func acceptedReport(reportID string, seq int) protocol.AsyncResultPayload {
	return protocol.AsyncResultPayload{
		ItemID: "owner-item-1", Phase: "accepted", Text: "已受理", ReportID: reportID, ReportSeq: seq,
	}
}

func doneReport(reportID string, seq int) protocol.AsyncResultPayload {
	return protocol.AsyncResultPayload{
		ItemID: "owner-item-1", Phase: "done", Text: "命令完成", Final: true, ReportID: reportID, ReportSeq: seq,
	}
}

// waitResume 等假 agent 收到一帧 resume。线上回执可以先于通知到达。
func waitResume(t *testing.T, env *reportEnv) protocol.ResumePayload {
	t.Helper()
	select {
	case p := <-env.resumes:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("假 agent 未收到 resume 通知")
		return protocol.ResumePayload{}
	}
}

// assertNoResume 断言短时间内没有通知到达（用于 duplicate / 终态 work 的「不通知」承诺）。
func assertNoResume(t *testing.T, env *reportEnv) {
	t.Helper()
	select {
	case p := <-env.resumes:
		t.Fatalf("不应再通知 agent，却收到: %+v", p)
	case <-time.After(300 * time.Millisecond):
	}
}

// 受理补报：created → running（accepted），回填 remote_item_id，写消息与 report receipt。
func TestReportResultAcceptedAdvancesCall(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r1", "agent-r")
	callID := seedV2Call(t, env.st, "w-r1", "shell")

	res, err := doReport(t, env, "w-r1", callID, spv2.ServiceRef("shell"), acceptedReport("r1", 1))
	if err != nil {
		t.Fatalf("受理补报失败: %v", err)
	}
	if res.Status != "recorded" || res.ItemID == "" {
		t.Fatalf("首次入账应 recorded 且回 item_id，实际 %+v", res)
	}
	if !res.Ledgered {
		t.Fatalf("可映射 phase 的补报应推进账本（ledgered=true），实际 %+v", res)
	}
	observe, exec, phase, _ := callState(t, env.st, callID)
	if observe != store.CallObserveWaiting || exec != store.CallExecRunning || phase != "" {
		t.Fatalf("accepted 应推进 created→running、不写终态 phase，实际 (%s,%s,%s)", observe, exec, phase)
	}
	if got := callRemote(t, env.st, callID); got != "owner-item-1" {
		t.Fatalf("受理补报应回填 remote_item_id，实际 %q", got)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE kind='tool_result'`); n != 1 {
		t.Fatalf("应写一条 tool 消息，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 1 {
		t.Fatalf("应写一条 report receipt，实际 %d", n)
	}
	waitResume(t, env) // 非重复入账应通知（载荷契约另有专项用例）
}

// 终态补报：推进为 done 并关闭，result_ref 指向本次消息。
func TestReportResultFinalClosesCall(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r2", "agent-r")
	callID := seedV2Call(t, env.st, "w-r2", "shell")

	res, err := doReport(t, env, "w-r2", callID, spv2.ServiceRef("shell"), doneReport("r1", 1))
	if err != nil {
		t.Fatalf("终态补报失败: %v", err)
	}
	observe, exec, phase, resultRef := callState(t, env.st, callID)
	if observe != store.CallObserveClosed || exec != store.CallExecDone ||
		phase != store.CallPhaseDone || resultRef != res.ItemID {
		t.Fatalf("done 应关闭调用并指向本次消息，实际 (%s,%s,%s,%s)", observe, exec, phase, resultRef)
	}
	var content, meta string
	if err := env.st.DB().QueryRow(`SELECT content, meta FROM messages WHERE id = ?`, res.ItemID).Scan(&content, &meta); err != nil {
		t.Fatal(err)
	}
	if content != "命令完成" {
		t.Fatalf("消息正文应为补报文本，实际 %q", content)
	}
	waitResume(t, env)
}

// 同 (work, source_service, call_id, report_seq) 同载荷重放：duplicate，库中只有一条消息，不再通知。
func TestReportResultDuplicateReplay(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r3", "agent-r")
	callID := seedV2Call(t, env.st, "w-r3", "shell")
	p := doneReport("r1", 1)

	first, err := doReport(t, env, "w-r3", callID, spv2.ServiceRef("shell"), p)
	if err != nil {
		t.Fatalf("首次补报失败: %v", err)
	}
	waitResume(t, env)

	again, err := doReport(t, env, "w-r3", callID, spv2.ServiceRef("shell"), p)
	if err != nil {
		t.Fatalf("重放应回 duplicate 而不是报错: %v", err)
	}
	if again.Status != "duplicate" || again.ItemID != first.ItemID || again.Seq != first.Seq {
		t.Fatalf("重放应回 duplicate 且指向同一行，实际 %+v（首次 %+v）", again, first)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 1 {
		t.Fatalf("重放不得写第二条消息，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 1 {
		t.Fatalf("重放不得新增 receipt，实际 %d", n)
	}
	assertNoResume(t, env)
}

// 同 report_id 不同载荷：conflict，零新增写入。
func TestReportResultConflictOnChangedPayload(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r4", "agent-r")
	callID := seedV2Call(t, env.st, "w-r4", "shell")
	p := doneReport("r1", 1)
	if _, err := doReport(t, env, "w-r4", callID, spv2.ServiceRef("shell"), p); err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)

	p.Text = "换了个结果"
	_, err := doReport(t, env, "w-r4", callID, spv2.ServiceRef("shell"), p)
	if !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("同键不同载荷应回 conflict，实际 %v", err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 1 {
		t.Fatalf("冲突不得新增消息，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 1 {
		t.Fatalf("冲突不得新增 receipt，实际 %d", n)
	}
	assertNoResume(t, env)
}

// 换 report_id 占同一 (call_id, report_seq)：conflict（沿用 report_receipts 语义）。
func TestReportResultSeqReuseConflicts(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r5", "agent-r")
	callID := seedV2Call(t, env.st, "w-r5", "shell")
	if _, err := doReport(t, env, "w-r5", callID, spv2.ServiceRef("shell"), doneReport("r1", 1)); err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)
	_, err := doReport(t, env, "w-r5", callID, spv2.ServiceRef("shell"), doneReport("r2", 1))
	if !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("换 report_id 占同一 seq 应回 conflict，实际 %v", err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 1 {
		t.Fatalf("冲突不得新增 receipt，实际 %d", n)
	}
}

// 不是受理方服务的调用方：permission_denied，零副作用（消息 / 回执 / call 状态都不动）。
func TestReportResultRejectsNonOwnerService(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r6", "agent-r")
	callID := seedV2Call(t, env.st, "w-r6", "shell")

	_, err := doReport(t, env, "w-r6", callID, spv2.ServiceRef("timer"), doneReport("r1", 1))
	if !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("非受理方服务应回 permission_denied，实际 %v", err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 0 {
		t.Fatalf("被拒绝的补报不得写消息，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
		t.Fatalf("被拒绝的补报不得写 receipt，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM store_receipts`); n != 0 {
		t.Fatalf("被拒绝的补报不得写 store 回执，实际 %d", n)
	}
	observe, exec, _, _ := callState(t, env.st, callID)
	if observe != store.CallObserveWaiting || exec != store.CallExecCreated {
		t.Fatalf("被拒绝的补报不得推进 call，实际 (%s,%s)", observe, exec)
	}
	if got := callRemote(t, env.st, callID); got != "" {
		t.Fatalf("被拒绝的补报不得回填句柄，实际 %q", got)
	}
	assertNoResume(t, env)
}

// 非服务身份（agent / 匿名）：permission_denied，零副作用。
func TestReportResultRejectsNonServiceCaller(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r7", "agent-r")
	callID := seedV2Call(t, env.st, "w-r7", "shell")
	for _, from := range []spv2.Ref{spv2.AgentRef("shell"), {Kind: "service", ID: ""}} {
		_, err := doReport(t, env, "w-r7", callID, from, doneReport("r1", 1))
		if !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("from=%+v 应回 permission_denied，实际 %v", from, err)
		}
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 0 {
		t.Fatalf("被拒绝的补报不得写消息，实际 %d", n)
	}
}

// 未知 call_id：not_found，零写入。
func TestReportResultUnknownCall(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r8", "agent-r")
	_, err := doReport(t, env, "w-r8", "call-not-exists", spv2.ServiceRef("shell"), doneReport("r1", 1))
	if !spv2.IsCode(err, spv2.CodeNotFound) {
		t.Fatalf("未知 call_id 应回 not_found，实际 %v", err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 0 {
		t.Fatalf("被拒绝的补报不得写消息，实际 %d", n)
	}
}

// 未知 work：not_found；call 属于别的 work：permission_denied（都零副作用）。
func TestReportResultWorkMismatch(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r9", "agent-r")
	seedReportWork(t, env.st, "w-r9-other", "agent-r")
	callID := seedV2Call(t, env.st, "w-r9", "shell")

	if _, err := doReport(t, env, "w-unknown", callID, spv2.ServiceRef("shell"), doneReport("r1", 1)); !spv2.IsCode(err, spv2.CodeNotFound) {
		t.Fatalf("未知 work 应回 not_found，实际 %v", err)
	}
	if _, err := doReport(t, env, "w-r9-other", callID, spv2.ServiceRef("shell"), doneReport("r1", 1)); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("call 属于别的 work 应回 permission_denied，实际 %v", err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 0 {
		t.Fatalf("被拒绝的补报不得写消息，实际 %d", n)
	}
}

// 帧头缺 call_id / 载荷缺补报标识或形状字段：invalid_argument，零写入。
// phase 与 final 不自洽、phase 在账本词汇外都**不再**是拒绝理由：它们走
// 「只入消息、不推进账本」，用例见 TestReportResultUnledgered*。
func TestReportResultRejectsInvalidRequests(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r10", "agent-r")
	callID := seedV2Call(t, env.st, "w-r10", "shell")

	cases := []struct {
		name   string
		callID string
		p      protocol.AsyncResultPayload
	}{
		{"缺 call_id", "", doneReport("r1", 1)},
		{"缺 item_id", callID, protocol.AsyncResultPayload{Phase: "done", Final: true, ReportID: "r1", ReportSeq: 1}},
		{"缺 phase", callID, protocol.AsyncResultPayload{ItemID: "i", Final: true, ReportID: "r1", ReportSeq: 1}},
		{"缺 report_id", callID, protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Final: true, ReportSeq: 1}},
		{"seq 从 0", callID, protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Final: true, ReportID: "r1"}},
	}
	for _, tc := range cases {
		_, err := doReport(t, env, "w-r10", tc.callID, spv2.ServiceRef("shell"), tc.p)
		if !spv2.IsCode(err, spv2.CodeInvalidArgument) {
			t.Fatalf("%s 应回 invalid_argument，实际 %v", tc.name, err)
		}
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 0 {
		t.Fatalf("被拒绝的补报不得写消息，实际 %d", n)
	}
}

// 通知契约：发往 works.agent 的服务，载荷 = {work, trigger:{kind:"report", item:消息id}, report:{...}}。
func TestReportResultNotifiesWorkAgent(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r11", "agent-r")
	callID := seedV2Call(t, env.st, "w-r11", "shell")
	p := doneReport("r1", 1)
	p.Data, _ = protocol.EncodePayload(map[string]any{"exit_code": int64(0)})

	res, err := doReport(t, env, "w-r11", callID, spv2.ServiceRef("shell"), p)
	if err != nil {
		t.Fatal(err)
	}
	got := waitResume(t, env)
	if got.Work != "w-r11" {
		t.Fatalf("通知 work 不对: %+v", got)
	}
	if got.Trigger.Kind != "report" || got.Trigger.Item != res.ItemID {
		t.Fatalf("trigger 应为 report/刚写入的消息 id，实际 %+v（item_id=%s）", got.Trigger, res.ItemID)
	}
	if got.Report == nil {
		t.Fatal("通知应带 report 摘要")
	}
	if got.Report.SourceService != "shell" || got.Report.RemoteItemID != "owner-item-1" ||
		got.Report.CallID != callID || got.Report.Phase != "done" || got.Report.Text != "命令完成" || !got.Report.Final {
		t.Fatalf("report 摘要与契约不符: %+v", got.Report)
	}
	if got.Report.Data["exit_code"] != int64(0) {
		t.Fatalf("report.data 应解出对象摘要: %+v", got.Report.Data)
	}
}

// rejected / canceled 的翻译：rejected→failed、canceled→cancelled（与 reasoner 代写同表）。
func TestReportResultPhaseTranslation(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r12", "agent-r")
	c1 := seedV2Call(t, env.st, "w-r12", "shell")
	c2 := seedV2Call(t, env.st, "w-r12", "timer")

	p1 := doneReport("r1", 1)
	p1.Phase = "rejected"
	if _, err := doReport(t, env, "w-r12", c1, spv2.ServiceRef("shell"), p1); err != nil {
		t.Fatal(err)
	}
	if _, exec, phase, _ := callState(t, env.st, c1); exec != store.CallExecFailed || phase != store.CallPhaseFailed {
		t.Fatalf("rejected 应翻成 failed，实际 (%s,%s)", exec, phase)
	}
	p2 := doneReport("r1", 1)
	p2.Phase = "canceled"
	if _, err := doReport(t, env, "w-r12", c2, spv2.ServiceRef("timer"), p2); err != nil {
		t.Fatal(err)
	}
	if _, exec, phase, _ := callState(t, env.st, c2); exec != store.CallExecCancelled || phase != store.CallPhaseCancelled {
		t.Fatalf("canceled 应翻成 cancelled，实际 (%s,%s)", exec, phase)
	}
}

// 终态 work：只入账不通知（记日志），回执仍 recorded。
func TestReportResultTerminalWorkSkipsNotify(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-r13", "agent-r")
	callID := seedV2Call(t, env.st, "w-r13", "shell")
	if err := env.st.UpdateStatus(context.Background(), "w-r13", spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	res, err := doReport(t, env, "w-r13", callID, spv2.ServiceRef("shell"), doneReport("r1", 1))
	if err != nil {
		t.Fatalf("终态 work 的补报仍应入账: %v", err)
	}
	if res.Status != "recorded" {
		t.Fatalf("应回 recorded，实际 %+v", res)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 1 {
		t.Fatalf("终态 work 也应写消息，实际 %d", n)
	}
	assertNoResume(t, env)
}

// 回执先发，处理器完成通知后才累计请求数。等处理器退出再核对通知次数。
func waitReportHandled(t *testing.T, env *reportEnv) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, m := range env.srv.Metrics().Snapshot() {
			if m.Name == "sump_requests_total" && m.Labels["method"] == "report_result" && m.Value > 0 {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("已收到补报回执，但等待 report_result 处理结束超时")
}

// 通知失败（agent 不在名册）：只记日志与低基数指标，本方法仍回 recorded。
func TestReportResultNotifyFailureStillRecorded(t *testing.T) {
	env := startReportEnv(t, "") // 不起假 agent：名册里没有 works.agent
	seedReportWork(t, env.st, "w-r14", "ghost-agent")
	callID := seedV2Call(t, env.st, "w-r14", "shell")

	res, err := doReport(t, env, "w-r14", callID, spv2.ServiceRef("shell"), doneReport("r1", 1))
	if err != nil {
		t.Fatalf("通知失败不得影响入账回执: %v", err)
	}
	if res.Status != "recorded" {
		t.Fatalf("应回 recorded，实际 %+v", res)
	}
	waitReportHandled(t, env)
	var failures float64
	for _, m := range env.srv.Metrics().Snapshot() {
		if m.Name == reportNotifyFailureMetric {
			failures = m.Value
			if len(m.Labels) != 0 {
				t.Fatalf("通知失败指标不应带业务 label: %+v", m.Labels)
			}
		}
	}
	if failures != 1 {
		t.Fatalf("通知失败应计 1 次 %s，实际 %v", reportNotifyFailureMetric, failures)
	}
}

// progressReport 造一条账本词汇外的进展补报（batch 的 phase=progress）。
func progressReport(reportID string, seq int) protocol.AsyncResultPayload {
	return protocol.AsyncResultPayload{
		ItemID: "batch-item-1", Phase: "progress", Text: "第 2/5 步", ReportID: reportID, ReportSeq: seq,
	}
}

// 账本词汇外的进展补报（phase=progress）：内容照旧入消息并通知 agent，calls 行不动。
// 这是「补报直发 session」后最容易丢的一条：以前由 reasoner 代写，内容照样交付模型。
func TestReportResultUnledgeredProgressWritesMessage(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-p1", "agent-r")
	callID := seedV2Call(t, env.st, "w-p1", "batch")
	p := progressReport("r1", 1)

	res, err := doReport(t, env, "w-p1", callID, spv2.ServiceRef("batch"), p)
	if err != nil {
		t.Fatalf("进展补报不应被拒绝: %v", err)
	}
	if res.Status != "recorded" || res.Ledgered || res.ItemID == "" {
		t.Fatalf("进展补报应 recorded + ledgered=false + item_id，实际 %+v", res)
	}
	// 消息：正文与 meta（phase / item_id / call_id 原样保留）。
	var content, meta string
	if err := env.st.DB().QueryRow(`SELECT content, meta FROM messages WHERE id = ?`, res.ItemID).Scan(&content, &meta); err != nil {
		t.Fatal(err)
	}
	if content != "第 2/5 步" {
		t.Fatalf("正文应为补报文本，实际 %q", content)
	}
	var metaFields map[string]any
	if err := json.Unmarshal([]byte(meta), &metaFields); err != nil {
		t.Fatalf("meta 不是合法 JSON: %v", err)
	}
	if metaFields["phase"] != "progress" || metaFields["item_id"] != "batch-item-1" || metaFields["call_id"] != callID {
		t.Fatalf("meta 应原样保留 phase / item_id / call_id，实际 %+v", metaFields)
	}
	// 账本：observe / exec / phase / result_ref / remote_item_id 全部保持原值。
	observe, exec, callPhase, resultRef := callState(t, env.st, callID)
	if observe != store.CallObserveWaiting || exec != store.CallExecCreated || callPhase != "" || resultRef != "" {
		t.Fatalf("进展补报不得推进账本，实际 (%s,%s,%s,%s)", observe, exec, callPhase, resultRef)
	}
	if got := callRemote(t, env.st, callID); got != "" {
		t.Fatalf("进展补报不得回填受理句柄，实际 %q", got)
	}
	// 回执：phase 原样落库（不翻译），幂等键与账本路径同一套。
	var receiptPhase string
	if err := env.st.DB().QueryRow(
		`SELECT phase FROM report_receipts WHERE work = 'w-p1' AND source_service = 'batch'`).Scan(&receiptPhase); err != nil {
		t.Fatal(err)
	}
	if receiptPhase != "progress" {
		t.Fatalf("report_receipts 应原样记 phase=progress，实际 %q", receiptPhase)
	}
	// 通知：agent 收到，phase 原样（不是账本翻译值）。
	got := waitResume(t, env)
	if got.Trigger.Kind != "report" || got.Trigger.Item != res.ItemID {
		t.Fatalf("trigger 应指向刚写入的消息，实际 %+v", got.Trigger)
	}
	if got.Report == nil || got.Report.Phase != "progress" || got.Report.Final || got.Report.Text != "第 2/5 步" {
		t.Fatalf("通知应带原样 phase 的 report 摘要，实际 %+v", got.Report)
	}
}

// 同一条进展补报重放：duplicate、库中仍只有一条消息、agent 只被通知一次。
func TestReportResultUnledgeredProgressReplay(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-p2", "agent-r")
	callID := seedV2Call(t, env.st, "w-p2", "batch")
	p := progressReport("r1", 1)

	first, err := doReport(t, env, "w-p2", callID, spv2.ServiceRef("batch"), p)
	if err != nil {
		t.Fatalf("首次进展补报失败: %v", err)
	}
	waitResume(t, env)

	again, err := doReport(t, env, "w-p2", callID, spv2.ServiceRef("batch"), p)
	if err != nil {
		t.Fatalf("重放应回 duplicate 而不是报错: %v", err)
	}
	if again.Status != "duplicate" || again.ItemID != first.ItemID || again.Seq != first.Seq || again.Ledgered {
		t.Fatalf("重放应回 duplicate 且指向同一行、ledgered=false，实际 %+v（首次 %+v）", again, first)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 1 {
		t.Fatalf("进展补报重放不得写第二条消息，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 1 {
		t.Fatalf("进展补报重放不得新增 receipt，实际 %d", n)
	}
	observe, exec, callPhase, _ := callState(t, env.st, callID)
	if observe != store.CallObserveWaiting || exec != store.CallExecCreated || callPhase != "" {
		t.Fatalf("进展补报重放不得改账本，实际 (%s,%s,%s)", observe, exec, callPhase)
	}
	assertNoResume(t, env)
}

// phase 与 final 不自洽（final=true 却报 accepted）：内容照旧入消息、通知，账本保持原值——
// 不写半真半假的状态，也不因为一个自相矛盾的 final 就把 owner 的内容丢掉。
func TestReportResultInconsistentFinalStaysMessageOnly(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-p3", "agent-r")
	callID := seedV2Call(t, env.st, "w-p3", "shell")
	p := protocol.AsyncResultPayload{
		ItemID: "owner-item-9", Phase: "accepted", Text: "受理后误标终态", Final: true, ReportID: "r1", ReportSeq: 1,
	}

	res, err := doReport(t, env, "w-p3", callID, spv2.ServiceRef("shell"), p)
	if err != nil {
		t.Fatalf("phase/final 不自洽不得让内容丢失: %v", err)
	}
	if res.Status != "recorded" || res.Ledgered {
		t.Fatalf("不自洽的补报应 recorded + ledgered=false，实际 %+v", res)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE kind='tool_result'`); n != 1 {
		t.Fatalf("应写一条 tool 消息，实际 %d", n)
	}
	observe, exec, callPhase, resultRef := callState(t, env.st, callID)
	if observe != store.CallObserveWaiting || exec != store.CallExecCreated || callPhase != "" || resultRef != "" {
		t.Fatalf("不自洽的补报不得改账本，实际 (%s,%s,%s,%s)", observe, exec, callPhase, resultRef)
	}
	if got := callRemote(t, env.st, callID); got != "" {
		t.Fatalf("不自洽的补报不得回填受理句柄，实际 %q", got)
	}
	got := waitResume(t, env)
	if got.Report == nil || got.Report.Phase != "accepted" || !got.Report.Final {
		t.Fatalf("通知应带 owner 原样的 phase/final，实际 %+v", got.Report)
	}
}
