// 异步受理的补报（report_result）测试（M2 S2-2 无状态单步）：
//   - 受理即回执的动作（Method.LongRunning）→ reasoner 派发后 work 记 waiting；
//   - 工具直报 session（report_to）入账 → session 唤醒 → 下一步 step_open 组装结果 → 交付；
//   - work 已终态后迟到的补报唤醒 → step_open conflict，不重复交付；
//   - 回退路径：无 call_id 的入站补报对不上在途受理 → ignored（不打扰任何任务）。
package tests

import (
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/server"
	"github.com/NouSart/sump/spv2"
)

// ---------- “受理即回执”的工具替身 ----------

// stubAsync 是异步工具替身：run 立刻回执 {item_id}；补报由测试自己按需发出（时序可控，不靠 sleep 猜）。
type stubAsync struct {
	srv    *spv2.Server
	url    string
	itemID string
	kind   string

	got       chan protocol.ShellRunPayload // 收到的 run 输入
	calls     chan spv2.Frame               // 收到的 run 帧（trace 取自 Frame.Work）
	beforeAck func(spv2.Frame)
	caller    chan string
}

func startStubAsync(t *testing.T, center *stubCenter, itemID string, kinds ...string) *stubAsync {
	t.Helper()
	a := &stubAsync{itemID: itemID, got: make(chan protocol.ShellRunPayload, 8), caller: make(chan string, 8), calls: make(chan spv2.Frame, 8)}
	if len(kinds) > 0 {
		a.kind = kinds[0]
	}
	e := newStubEndpoint(t, "stub-async", spv2.Method{
		Name: "run", Shape: spv2.ShapeCall, Tool: true, LongRunning: true,
		Input: map[string]any{"type": "object", "description": "{command}"},
	})
	a.srv, a.url = e.srv, e.URL()
	e.handle("run", func(_ context.Context, call *spv2.Call) error {
		var p protocol.ShellRunPayload
		_ = call.Frame.DecodeBody(&p)
		select {
		case a.got <- p:
		default:
		}
		select {
		case a.caller <- call.Frame.From.ID:
		default:
		}
		a.calls <- call.Frame
		if a.beforeAck != nil {
			a.beforeAck(call.Frame)
		}
		return call.Reply(map[string]any{"item_id": a.itemID, "phase": "queued", "kind": a.kind})
	})

	registerStub(t, center, protocol.RegisterPayload{
		Name: "stub-async", Addr: e.URL(), Description: "异步工具测试替身",
		Methods: e.srv.Card().Methods,
	})
	return a
}

func (a *stubAsync) URL() string { return a.url }

// ---------- 环境与辅助 ----------

// startReportEnv 起一套最小环境：中心 / boss / 记忆 / reasoner（真实例）。
func startReportEnv(t *testing.T, sc *stubCenter, fake *llm.Fake, setup ...func(*stubBoss, *stubMemory)) (*server.Server, *stubBoss, *stubMemory) {
	t.Helper()
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)
	for _, configure := range setup {
		configure(boss, mem)
	}
	logger := log.New(os.Stdout, "[report-test] ", log.LstdFlags)
	s := server.New(server.Config{
		Name:              "reasoner",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Session:           "session",
		LLM:               fake,
	}, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	mem.setReasonerURL(s.WsURL())
	return s, boss, mem
}

// asyncOutcome 是补报响应的可观察结果。
type asyncOutcome struct {
	Status   string `msgpack:"status"`
	Delivery string `msgpack:"delivery"`
}

// fireReport 以“异步服务”的身份向 reasoner 送一条入站补报（回退路径）。
func fireReport(t *testing.T, s *server.Server, trace, item, phase, text string, final bool) asyncOutcome {
	t.Helper()
	c := dialReasoner(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, err := spv2.NewCall(trace, spv2.ServiceRef("stub-async"), spv2.ServiceRef("reasoner"), "report_result",
		protocol.AsyncResultPayload{ItemID: item, Phase: phase, Text: text, Final: final})
	if err != nil {
		t.Fatal(err)
	}
	response, err := c.Call(ctx, call)
	if err != nil {
		return asyncOutcome{Status: "error:" + err.Error()}
	}
	var out asyncOutcome
	if err := protocol.DecodeRaw(response.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// reportUntilAccepted 重试送补报，直到 reasoner 认领。
func reportUntilAccepted(t *testing.T, s *server.Server, trace, item, phase, text string, final bool) asyncOutcome {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		out := fireReport(t, s, trace, item, phase, text, final)
		if out.Status == "accepted" {
			return out
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("补报 %s 始终未被认领", item)
	return asyncOutcome{}
}

// fireSessionReport 以工具身份向会话服务直报补报（新路径：帧头带 call_id / work）。
// 会话替身入账后唤醒 agent，驱动下一步。
func fireSessionReport(t *testing.T, mem *stubMemory, work, callID, item, phase, text string, final bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, mem.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call, err := spv2.NewCall(work, spv2.ServiceRef("stub-async"), spv2.ServiceRef("session"), "report_result",
		protocol.AsyncResultPayload{ItemID: item, Phase: phase, Text: text, Final: final, ReportID: "r-" + item, ReportSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	call.CallID = callID
	if _, err := c.Call(ctx, call); err != nil {
		t.Fatalf("直报补报未被受理: %v", err)
	}
}

// waitDelivery 等待 boss 收到一次交付并校验文本。
func waitDelivery(t *testing.T, boss *stubBoss, want string) {
	t.Helper()
	select {
	case d := <-boss.delivered:
		if d.Text != want {
			t.Fatalf("交付文本不符: %q, want %q", d.Text, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("等待交付 %q 超时", want)
	}
}

// requestHas 判断一次 LLM 请求的消息链里是否包含全部片段。
func requestHas(req llm.ChatRequest, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for _, m := range req.Messages {
			if strings.Contains(m.Content, sub) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ---------- 用例 ----------

// TestAsyncReportWakesStepWithResult：异步工具派发后 work 记 waiting；工具直报 session
// 入账唤醒下一步，模型看到结果后判定+交付。reasoner 不代写补报。
func TestAsyncReportWakesStepWithResult(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-1")
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"echo hi"}`},
		}}},
		{Role: "assistant", Content: "补充：完成", ToolCalls: []llm.ToolCall{judgeDone()}},
	}}
	s, boss, mem := startReportEnv(t, sc, fake)
	sendUser(t, s, "跑个命令")

	select {
	case <-async.got:
	case <-time.After(15 * time.Second):
		t.Fatal("异步工具未被派发")
	}
	frame := <-async.calls
	trace := frame.Work
	if frame.CallID != "call-1" || frame.ReportTo == nil || frame.ReportTo.ID != "session" {
		t.Fatalf("派发帧头不符: call_id=%q report_to=%+v", frame.CallID, frame.ReportTo)
	}
	// 派发后 work 记 waiting（异步在途）。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !containsStr(mem.WorkStatuses(), "waiting") {
		time.Sleep(20 * time.Millisecond)
	}
	if !containsStr(mem.WorkStatuses(), "waiting") {
		t.Fatalf("异步派发后 work 应记 waiting: %v", mem.WorkStatuses())
	}

	// 工具直报 session 终态 → 唤醒下一步 → 交付。
	fireSessionReport(t, mem, trace, "call-1", "cmd-1", "done", "命令执行完成", true)
	waitDelivery(t, boss, "补充：完成")
	last := *fake.LastRequest()
	if !requestHas(last, "命令执行完成") {
		t.Fatalf("收尾步应看到直报结果: %+v", last.Messages)
	}
	// reasoner 零代写补报。
	if got := reportStores(mem, ""); len(got) != 0 {
		t.Fatalf("新路径不得代写补报: %+v", got[0].Report)
	}
}

// TestAsyncReportAfterDoneNoRedeliver：work 已终态后迟到的补报唤醒 → step_open conflict，
// 不重复交付（幂等唤醒）。
func TestAsyncReportAfterDoneNoRedeliver(t *testing.T) {
	sc := startStubCenter(t)
	async := startStubAsync(t, sc, "cmd-2")
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-async__run", Arguments: `{"command":"echo hi"}`},
		}}},
		{Role: "assistant", Content: "完成", ToolCalls: []llm.ToolCall{judgeDone()}},
	}}
	s, boss, mem := startReportEnv(t, sc, fake)
	sendUser(t, s, "跑个命令")
	<-async.got
	frame := <-async.calls
	fireSessionReport(t, mem, frame.Work, "call-1", "cmd-2", "done", "命令执行完成", true)
	waitDelivery(t, boss, "完成")
	callsBefore := fake.CallCount()
	// work_update(done) 是异步 Fire：等它落账再发迟到补报。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !containsStr(mem.WorkStatuses(), "done") {
		time.Sleep(20 * time.Millisecond)
	}

	// 迟到补报再唤醒：work 已 done，step_open conflict，不再调模型、不再交付。
	fireSessionReport(t, mem, frame.Work, "call-1", "cmd-2", "done", "迟到结果", true)
	select {
	case d := <-boss.delivered:
		t.Fatalf("终态后不应重复交付: %+v", d)
	case <-time.After(500 * time.Millisecond):
	}
	if fake.CallCount() != callsBefore {
		t.Fatalf("终态后不应再调模型: %d → %d", callsBefore, fake.CallCount())
	}
}

// TestInboundReportWithoutMatchingIgnored：回退路径——无对应受理的入站补报被忽略。
func TestInboundReportWithoutMatchingIgnored(t *testing.T) {
	sc := startStubCenter(t)
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "hi", ToolCalls: []llm.ToolCall{judgeDone()}}}}
	s, boss, _ := startReportEnv(t, sc, fake)
	out := fireReport(t, s, "unknown-trace", "no-such-item", "done", "x", true)
	if out.Status != "ignored" {
		t.Fatalf("无对应受理的入站补报应被忽略: %+v", out)
	}
	select {
	case d := <-boss.delivered:
		t.Fatalf("忽略的补报不应有交付: %+v", d)
	case <-time.After(300 * time.Millisecond):
	}
}
