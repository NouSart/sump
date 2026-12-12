package tests

// M5 全链测试（异步工具 + 完全启动）：message → session.context → 工具派发
// （即时受理回执）→ boardKick 开轮 → LLM 调 wait 阻塞至结果入账 → 收尾轮 → deliver 直达 boss。

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/reasoner/server"
	"github.com/NouSart/sump/spv2"
)

// stubBoss 是“老板”的最小替身：实现约定的 deliver 动作，收到结果放进 channel。
// 另外记下每次入站调用的帧头 work（SPv2 的链路 id / trace）——“trace 沿链不变”这件事
// 只有在这里落了记录才谈得上断言（见 native_test.go 的 TestReasonerNativeUserMessageBoss）。
type stubBoss struct {
	delivered chan protocol.DeliverPayload
	progress  chan payloads.ProgressPayload
	delay     atomic.Int64 // 交付响应前的停顿：把补报卡在「正在交付」的窗口里（见 TestReportResultNotSwallowedWhileDelivering）

	trMu  sync.Mutex
	trs   map[string][]string // method → 收到的帧头 work（按到达顺序）
	froms []spv2.Ref          // deliver 帧的 from（按到达顺序）
}

// Works 返回某 method 收到的帧头 work 快照（按到达顺序；没有则空）。
func (b *stubBoss) Works(method string) []string {
	b.trMu.Lock()
	defer b.trMu.Unlock()
	return append([]string(nil), b.trs[method]...)
}

// noteWork 记下这帧的 work（handler 里调用）。
func (b *stubBoss) noteWork(method, work string) {
	b.trMu.Lock()
	defer b.trMu.Unlock()
	if b.trs == nil {
		b.trs = map[string][]string{}
	}
	b.trs[method] = append(b.trs[method], work)
}

// LastFrom 返回最近一次 deliver 帧的 from（没收到则零值）。
func (b *stubBoss) LastFrom() spv2.Ref {
	b.trMu.Lock()
	defer b.trMu.Unlock()
	if len(b.froms) == 0 {
		return spv2.Ref{}
	}
	return b.froms[len(b.froms)-1]
}

// setDeliverDelay 设置交付响应的延迟（0 = 不延迟）。
func (b *stubBoss) setDeliverDelay(d time.Duration) { b.delay.Store(int64(d)) }

func startStubBoss(t *testing.T, center *stubCenter) *stubBoss {
	t.Helper()
	b := &stubBoss{delivered: make(chan protocol.DeliverPayload, 4), trs: map[string][]string{}}
	e := newStubEndpoint(t, "stub-boss",
		spv2.Method{Name: "deliver", Shape: spv2.ShapeCall},
		spv2.Method{Name: "progress", Shape: spv2.ShapeCall},
	)
	e.handle("deliver", func(_ context.Context, call *spv2.Call) error {
		var p protocol.DeliverPayload
		_ = call.Frame.DecodeBody(&p)
		// 先记 work 再投递：测试从 delivered 拿到结果时，这帧的 trace 一定已经记下了。
		b.noteWork("deliver", call.Frame.Work)
		b.trMu.Lock()
		b.froms = append(b.froms, call.Frame.From)
		b.trMu.Unlock()
		select {
		case b.delivered <- p:
		default:
		}
		if d := time.Duration(b.delay.Load()); d > 0 {
			time.Sleep(d)
		}
		return call.Reply(map[string]any{"ok": true})
	})
	e.handle("progress", func(_ context.Context, call *spv2.Call) error {
		var p payloads.ProgressPayload
		_ = call.Frame.DecodeBody(&p)
		b.noteWork("progress", call.Frame.Work)
		if b.progress != nil {
			select {
			case b.progress <- p:
			default:
			}
		}
		return call.Reply(map[string]any{"ok": true})
	})
	// 把 boss 名片注册进中心（reasoner 从 roster 解析它的地址）。
	// 动作声明只来自替身自己的 method 表（不再另抄一份清单）。
	registerStub(t, center, protocol.RegisterPayload{
		Name:        "stub-boss",
		Addr:        e.URL(),
		Description: "老板测试替身",
		Methods:     e.srv.Card().Methods,
	})
	return b
}

// TestInferChain 验证 Fake LLM 驱动的全链（异步工具）：
// message（快速回执）→ LLM 决定调 stub-center__ping（已提供工具、真跳转、后台执行）
// → 开轮后 LLM 调 wait（阻塞到结果入账）→ LLM 收尾输出文本 → deliver 直达 boss。
func TestInferChain(t *testing.T) {
	sc := startStubCenter(t)
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)

	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "stub-center__ping", Arguments: `{}`},
		}}},
		// 第二轮调 wait：阻塞到 ping 结果入账（让时序与断言可预期）。
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_wait", Type: "function",
			Function: llm.FunctionCall{Name: "wait", Arguments: `{}`},
		}}},
		{Role: "assistant", Content: "最终答复：你好！"},
	}}

	logger := log.New(os.Stdout, "[chain-test] ", log.LstdFlags)
	s := server.New(server.Config{
		Name:              "reasoner",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Session:           "session",
		LLM:               fake,
	}, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel) // ctx 需活到测试结束：骨架的后台工作（心跳 / 设置拉取）挂在它上面
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	mem.setReasonerURL(s.WsURL())

	// 发起链：from=stub-boss——“结果交付对象”（SPv2 没有 boss 字段，from 即归属方）。
	sendFrom(t, s, "stub-boss", map[string]any{"text": "你好"})

	// 等待 boss 收到 deliver（链在后台推进）。
	select {
	case d := <-boss.delivered:
		if d.Text != "最终答复：你好！" {
			t.Fatalf("交付内容不符: %q", d.Text)
		}
		if d.ConversationID != "default" {
			t.Fatalf("交付应带回会话标识: %q", d.ConversationID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}

	// 收尾证据：assistant 落库后调用 trigger_complete，work/trigger 与建链时一致。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(mem.TriggerCompletes()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	completes := mem.TriggerCompletes()
	if len(completes) == 0 {
		t.Fatal("收尾后应调用 trigger_complete")
	}
	if c := completes[0]; c.Work == "" || c.Trigger.Kind != "user" || c.Trigger.Item == "" {
		t.Fatalf("trigger_complete 应带建链时的 work/trigger: %+v", c)
	}
	opened := mem.Works("work_open")
	if len(opened) == 0 || completes[0].Work != opened[0] {
		t.Fatalf("trigger_complete 的 work 应与 work_open 一致: %v vs %v", completes[0].Work, opened)
	}
	for _, sp := range mem.Stores() {
		if sp.Work == "" || sp.ClientItemID == "" {
			t.Fatalf("reasoner 的 store 必须带 work 与 client_item_id: %+v", sp)
		}
	}

	// 校验异步工具链：派发轮（回执）→ wait 轮（阻塞等待）→ 收尾轮——Fake 共收到 3 次请求。
	if fake.CallCount() != 3 {
		t.Fatalf("Fake LLM 调用次数 = %d, want 3", fake.CallCount())
	}
	first := fake.Requests[0]
	// 名册动作映射为工具：显式声明 tool:true 的跨服务动作在列表中；未声明的动作、
	// 调试动作（echo / debug_call）不暴露；内置 wait 恒在。
	var hasPing, hasWait, hasEcho, hasDebug, hasHidden bool
	for _, tool := range first.Tools {
		switch tool.Function.Name {
		case "stub-center__ping":
			hasPing = true
		case "wait":
			hasWait = true
		case "reasoner__echo":
			hasEcho = true
		case "reasoner__debug_call":
			hasDebug = true
		case "stub-center__hidden_no_tool":
			hasHidden = true
		}
	}
	if !hasPing {
		t.Fatalf("第一轮请求应包含 stub-center__ping 工具: %+v", first.Tools)
	}
	if !hasWait {
		t.Fatalf("工具列表应包含内置 wait: %+v", first.Tools)
	}
	if hasEcho || hasDebug || hasHidden {
		t.Fatalf("未声明 tool / 调试动作不应暴露为工具: %+v", first.Tools)
	}
	// 完全启动链：请求必须携带记忆块（由 resume 注入）。
	if !hasMemoryBlock(first.Messages) {
		t.Fatalf("第一轮请求应含记忆块: %+v", first.Messages)
	}
	// 第二轮请求：ping 已受理——回执（tool 消息）占住 tool_calls 的配对位。
	second := fake.Requests[1]
	hasAck := false
	for _, m := range second.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "已受理") && strings.Contains(m.Content, "call_1") {
			hasAck = true
		}
	}
	if !hasAck {
		t.Fatalf("第二轮请求应包含 ping 的受理回执: %+v", second.Messages)
	}
	// 第三轮请求（wait 返回后）：ping 结果已作为 [工具结果] 消息注入。
	third := fake.Requests[2]
	hasResult := false
	for _, m := range third.Messages {
		if strings.Contains(m.Content, "错误") {
			t.Fatalf("工具执行出错: %s", m.Content)
		}
		if m.Role == "user" && strings.Contains(m.Content, "[工具结果]") && strings.Contains(m.Content, "pong") {
			hasResult = true
		}
	}
	if !hasResult {
		t.Fatalf("第三轮请求应包含 ping 的 [工具结果] 消息: %+v", third.Messages)
	}
	if !hasMemoryBlock(third.Messages) {
		t.Fatalf("第三轮请求应含记忆块: %+v", third.Messages)
	}

	// 记忆写入：用户消息（链入口）、工具轨迹（命令 + 输出）与最终答复（交付后）都会记一条。
	stores := waitStoresUntil(t, mem, func(ss []protocol.StorePayload) bool {
		for _, s := range ss {
			if s.Content == "最终答复：你好！" {
				return true
			}
		}
		return false
	}, 5*time.Second)
	var gotUser, gotAssistant, gotCall, gotResult bool
	var seqUser, seqAssistant, seqCall, seqResult int64
	for _, s := range stores {
		switch {
		case s.Role == "user" && s.Kind == "user" && strings.Contains(s.Content, "你好"):
			gotUser, seqUser = true, s.Seq
		case s.Role == "assistant" && s.Kind == "assistant" && s.Content == "最终答复：你好！":
			gotAssistant, seqAssistant = true, s.Seq
		case s.Kind == "tool_call" && s.Content != "":
			gotCall, seqCall = true, s.Seq
		case s.Kind == "tool_result" && s.Content != "":
			gotResult, seqResult = true, s.Seq
		}
	}
	if !gotUser || !gotAssistant || !gotCall || !gotResult {
		t.Fatalf("store 内容不符（user=%v assistant=%v tool_call=%v tool_result=%v）: %+v",
			gotUser, gotAssistant, gotCall, gotResult, stores)
	}
	// 到达顺序不是契约：reasoner 用 Fire 并发投递，session 侧按 seq 排序落库与读取
	// （见 session/tests/net_resilience_test.go）。这里守的是 seq 体现了因果顺序。
	if !(seqUser < seqCall && seqCall < seqResult && seqResult < seqAssistant) {
		t.Fatalf("seq 应体现因果顺序 user<call<result<assistant，实际 user=%d call=%d result=%d assistant=%d: %+v",
			seqUser, seqCall, seqResult, seqAssistant, stores)
	}
}

// TestUnadvertisedToolRejected 验证执行侧闸门：模型（幻觉 / 注入）指名调用未提供或保留动作时，
// 执行被拒绝——错误作为 [工具结果] 回给模型，不会发生真实跳转；链本身继续推进。
func TestUnadvertisedToolRejected(t *testing.T) {
	sc := startStubCenter(t)
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)

	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_bad", Type: "function",
			// 保留动作 + 借 debug_call 伪造一次交付（“万能遥控”的典型用法）。
			Function: llm.FunctionCall{Name: "reasoner__debug_call", Arguments: `{"to":"stub-boss","action":"deliver","input":{"text":"绕过"}}`},
		}}},
		// 第二轮调 wait：阻塞到上面那次调用（应被拒）入账。
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_wait", Type: "function",
			Function: llm.FunctionCall{Name: "wait", Arguments: `{}`},
		}}},
		{Role: "assistant", Content: "已被拒绝"},
	}}

	logger := log.New(os.Stdout, "[gate-test] ", log.LstdFlags)
	s := server.New(server.Config{
		Name:              "reasoner",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Session:           "session",
		LLM:               fake,
	}, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	mem.setReasonerURL(s.WsURL())

	sendFrom(t, s, "stub-boss", map[string]any{"text": "你好"})

	// 链照常收尾：入口收到的第一条交付是最终答复，而不是 debug_call 若被执行会伪造的“绕过”。
	select {
	case d := <-boss.delivered:
		if d.Text != "已被拒绝" {
			t.Fatalf("交付内容不符（debug_call 被真的执行了？）: %q", d.Text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}
	select {
	case d := <-boss.delivered:
		t.Fatalf("出现预期外的交付（闸门失效？）: %+v", d)
	case <-time.After(500 * time.Millisecond):
	}

	if fake.CallCount() != 3 {
		t.Fatalf("Fake LLM 调用次数 = %d, want 3", fake.CallCount())
	}
	// 被拒的调用以“错误”形态进入 [工具结果]。
	third := fake.Requests[2]
	hasReject := false
	for _, m := range third.Messages {
		if m.Role == "user" && strings.Contains(m.Content, "[工具结果]") &&
			strings.Contains(m.Content, "reasoner__debug_call") && strings.Contains(m.Content, "不可用") {
			hasReject = true
		}
	}
	if !hasReject {
		t.Fatalf("第三轮请求应包含被拒的 [工具结果]: %+v", third.Messages)
	}
}

// hasMemoryBlock 判断消息链里是否有记忆块。
func hasMemoryBlock(messages []llm.Message) bool {
	for _, m := range messages {
		if m.Role == "system" && strings.HasPrefix(m.Content, "【记忆】") {
			return true
		}
	}
	return false
}

// waitStores 等待记忆替身收到至少 n 条 store。
func waitStores(t *testing.T, m *stubMemory, n int, timeout time.Duration) []protocol.StorePayload {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s := m.Stores(); len(s) >= n {
			return s
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 %d 条 store 超时（实际 %d）", n, len(m.Stores()))
	return nil
}

// waitStoresUntil 等记忆替身收到满足条件的 store（记录数不再固定，按内容等更稳）。
func waitStoresUntil(t *testing.T, m *stubMemory, ok func([]protocol.StorePayload) bool, timeout time.Duration) []protocol.StorePayload {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s := m.Stores(); ok(s) {
			return s
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 store 条件超时（实际 %+v）", m.Stores())
	return nil
}

// TestResumeMethodContract：旧链的 resume 回调（context 载荷）已删，不能被悄悄接住。
// M1 等价修改（2026-12-11 出口标准第 3 条）：resume 以经确认的新增方法重新引入——
// 账本唤醒（protocol.ResumePayload），与旧回调完全不同。旧断言「调用必须 not_found」
// 改为新契约的两条拒绝路径：非会话来源 permission_denied（鉴权先于解码）；
// 会话来源带旧式 context 载荷 invalid_argument（形状不符，绝不悄悄接住）。
func TestResumeMethodContract(t *testing.T) {
	sc := startStubCenter(t)
	s := startReasoner(t, sc.URL())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialReasoner(t, s)

	legacy := map[string]any{"context": map[string]any{"messages": []any{map[string]any{"role": "user", "content": "x"}}}}
	rp := jump(t, c, "resume", legacy, ctx)
	if rp.OK {
		t.Fatal("非会话来源的 resume 应被拒绝")
	}
	if !strings.Contains(rp.Error, "permission_denied") {
		t.Fatalf("非会话来源应回 permission_denied: %s", rp.Error)
	}
	rp = callFrom(t, c, "session", "w-resume", "resume", legacy, ctx)
	if rp.OK {
		t.Fatal("旧式 context 载荷不应被新 resume 接住")
	}
	if !strings.Contains(rp.Error, "invalid_argument") {
		t.Fatalf("旧式载荷应回 invalid_argument: %s", rp.Error)
	}
}
