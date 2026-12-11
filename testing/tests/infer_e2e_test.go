package tests

// M3：假 DeepSeek 驱动的真进程端到端——settings-center + reasoner + session/experience + 假 boss。
// 零外网依赖：LLM 由本进程内的 OpenAI 兼容替身扮演；验证完全启动链与记忆注入。
// reasoner 直连 session / experience（不经门面）；模型工具全名是「服务__动作」，
// 所以 remember 的工具名是 experience__remember。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// fakeDeepSeek 是 OpenAI 兼容的假 LLM（异步工具版剧本）：
// toolFirst=true 时：第 1 轮回 tool_call（echo——未提供，会被执行侧闸门拒绝；另一个 experience__remember 正常）、第 2 轮回 tool_call（wait）、其后回文本；
// toolFirst=false 时始终回文本。
type fakeDeepSeek struct {
	mu       sync.Mutex
	calls    int
	requests []map[string]any
	srv      *httptest.Server
}

func startFakeDeepSeek(t *testing.T, toolFirst bool) *fakeDeepSeek {
	t.Helper()
	f := &fakeDeepSeek{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)

		f.mu.Lock()
		f.calls++
		f.requests = append(f.requests, req)
		call := f.calls
		f.mu.Unlock()

		var msg map[string]any
		switch {
		case toolFirst && call == 1:
			// 第 1 轮并发派发两个调用：echo（未提供——验证执行侧闸门拒绝）与 experience__remember
			//（后者验证 experience 名册 method 上的 tool 声明自动变成 LLM 工具、reasoner 零改动）。
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []any{
					map[string]any{
						"id":   "call_e2e",
						"type": "function",
						"function": map[string]any{
							"name":      "reasoner__echo",
							"arguments": `{"msg":"e2e"}`,
						},
					},
					map[string]any{
						"id":   "call_remember",
						"type": "function",
						"function": map[string]any{
							"name":      "experience__remember",
							"arguments": `{"kind":"偏好","content":"主人喜欢喝美式咖啡，不加糖"}`,
						},
					},
				},
			}
		case toolFirst && call == 2:
			// 异步工具：第 2 轮调 wait，阻塞到两个工具的结果都入账。
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []any{map[string]any{
					"id":   "call_wait",
					"type": "function",
					"function": map[string]any{
						"name":      "wait",
						"arguments": `{}`,
					},
				}},
			}
		case toolFirst && call == 3, toolFirst && call >= 5 && call%2 == 1, !toolFirst && call%2 == 1:
			// 收尾门禁要求交付前用 task_status 判定任务：脚本化的模型也照规矩来一次，
			// 否则 reasoner 会补两轮提醒（那是 reasoner 单测的事，这里只走正路）。
			// 工具模式下第 1 轮先跑工具（第 1、2 次调用），第 3 次判定；之后每轮都是"判定 + 答复"两跳。
			// 纯文本模式下每轮也是"判定 + 答复"两跳（奇数次判定，偶数次答复）。
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []any{
					map[string]any{
						"id":   "call_judge",
						"type": "function",
						"function": map[string]any{
							"name":      "task_status",
							"arguments": `{"status":"done"}`,
						},
					},
				},
			}
		default:
			msg = map[string]any{"role": "assistant", "content": "E2E 最终答复"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDeepSeek) URL() string { return f.srv.URL }

func (f *fakeDeepSeek) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeDeepSeek) Requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, len(f.requests))
	copy(out, f.requests)
	return out
}

// e2eBoss 是测试进程内的“老板”替身：实现约定的 deliver 动作。
// failNext 可注入若干次交付失败，用来验证 reasoner 的失败处理。
type e2eBoss struct {
	srv       *httptest.Server
	delivered chan string
	attempts  chan string

	mu       sync.Mutex
	failures int
}

func startE2EBoss(t *testing.T) *e2eBoss {
	t.Helper()
	b := &e2eBoss{delivered: make(chan string, 4), attempts: make(chan string, 16)}
	srv := newStubServer(t, "e2e-boss", "e2e 老板替身", spv2.Method{Name: "deliver", Shape: spv2.ShapeCall})
	srv.Handle("deliver", func(_ context.Context, call *spv2.Call) error {
		var p struct {
			Text string `msgpack:"text"`
		}
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		b.mu.Lock()
		fail := b.failures > 0
		if fail {
			b.failures--
		}
		b.mu.Unlock()
		select {
		case b.attempts <- p.Text:
		default:
		}
		if fail {
			return call.ReplyError(spv2.CodeInternal, "测试注入：交付失败", false, nil)
		}
		select {
		case b.delivered <- p.Text:
		default:
		}
		return call.Reply(map[string]any{"ok": true})
	})
	b.srv = serveStub(t, srv)
	return b
}

// failNext 让接下来 n 次 deliver 返回错误。
func (b *e2eBoss) failNext(n int) {
	b.mu.Lock()
	b.failures = n
	b.mu.Unlock()
}

func (b *e2eBoss) URL() string { return wsURL(b.srv) }

// register 把 boss 名片注册进真设置中心（保持连接，接收 roster）。
func (b *e2eBoss) register(t *testing.T, centerURL string) *spv2.Client {
	t.Helper()
	c := dialSPV2(t, centerURL)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("e2e-boss"), spv2.ServiceRef("settings-center"), "register", protocol.RegisterPayload{
		Name:        "e2e-boss",
		Addr:        b.URL(),
		Description: "e2e 老板替身",
		// 动作声明只来自替身自己的 method 表（名册条目直接带 methods）。
		Methods: []spv2.Method{{Name: "deliver", Shape: spv2.ShapeCall}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		t.Fatalf("boss 注册失败: %v", err)
	}
	return c
}

// TestInferChainE2E 真进程版全链（完全启动）：message → 记忆往返（recall → resume）
// → 工具派发（异步受理回执；echo 被闸门拒绝、experience__remember 成功）→ 开轮 → wait 等到结果 → 收尾轮 → deliver；
// 以预置会话历史验证记忆注入，并以第二轮对话验证长期记忆召回（remember 写入的条目被注入）。
func TestInferChainE2E(t *testing.T) {
	scBin := buildService(t, "github.com/NouSart/sump/settings-center")
	alBin := buildService(t, "github.com/NouSart/sump/reasoner")
	timerBin := buildServiceNamed(t, "github.com/NouSart/sump/timer", "sump-timer")

	fakeLLM := startFakeDeepSeek(t, true)
	boss := startE2EBoss(t)

	scPort := freePort(t)
	alPort := freePort(t)
	timerPort := freePort(t)
	centerURL := spv2URL(scPort)
	reasonerURL := spv2URL(alPort)
	timerURL := spv2URL(timerPort)

	startProc(t, scBin, "-addr", fmt.Sprintf("127.0.0.1:%d", scPort))
	waitWSReady(t, centerURL, 60*time.Second)

	// session / experience 先启动（reasoner 需要从名册解析到它们）。
	sessionURL, _ := startSessionStack(t, centerURL)

	// boss 先进名册，再启动 reasoner。
	bossClient := boss.register(t, centerURL)
	t.Cleanup(func() { _ = bossClient.Close() })

	// timer 也先进名册：本用例要用**真实服务的 hello 卡**核对它自己的 Schema
	// 是否原样传到了模型（工具参数不再是空对象）。
	startProc(t, timerBin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", timerPort),
		"-center", centerURL,
		"-portal", "", // 本用例不验快照推送
	)
	waitWSReady(t, timerURL, 60*time.Second)

	startProc(t, alBin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", alPort),
		"-center", centerURL,
		"-llm-base", fakeLLM.URL(),
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-reflect=false", // 复盘会多花一次模型调用；这条用例只验推理链与工具派发
	)
	waitWSReady(t, reasonerURL, 60*time.Second)

	// 等名册齐全。
	obs := dialSPV2(t, centerURL)
	waitRosterHas(t, obs, "reasoner", 60*time.Second)
	waitRosterHas(t, obs, "session", 10*time.Second)
	waitRosterHas(t, obs, "experience", 10*time.Second)
	waitRosterHas(t, obs, "timer", 10*time.Second)

	// 同一测试里从 timer 的 hello 卡读它自己声明的 Schema——这是比对基准，不是另抄一份。
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	timerCard, err := dialSPV2(t, timerURL).Hello(probeCtx, spv2.ServiceRef("e2e-tools-probe"), spv2.ServiceRef("timer"))
	probeCancel()
	if err != nil {
		t.Fatalf("timer hello 取卡失败: %v", err)
	}
	timerSleep, ok := timerCard.Method("sleep")
	if !ok {
		t.Fatalf("timer 卡里没有 sleep: %+v", timerCard.Methods)
	}

	// 预置会话历史（上一轮的对话）——验证 context 基座会把它带进 LLM 请求。
	// 历史属于链路的 work（e2e-work-lease）：先 work_open 登记，再按 work 落库。
	mc := dialSPV2(t, sessionURL)
	ctx0, cancel0 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel0()
	openRP := callWorkFrom(t, mc, "e2e-work-lease", "reasoner", "session", "work_open", protocol.WorkOpenPayload{
		Work: "e2e-work-lease", ConversationID: "e2e-conv", TaskName: "历史注入", Boss: "e2e-boss",
	}, ctx0)
	if !openRP.OK {
		t.Fatalf("预置 work_open 失败: %s", openRP.Error)
	}
	var seedTask protocol.WorkOpenResult
	if err := protocol.DecodeRaw(openRP.Data, &seedTask); err != nil {
		t.Fatalf("预置 work_open 回执无法解码: %v", err)
	}
	for i, sp := range []protocol.StorePayload{
		{ConversationID: "e2e-conv", Role: "user", Content: "上次谈话内容A"},
		{ConversationID: "e2e-conv", Role: "assistant", Content: "上次答复B"},
	} {
		sp.Work = "e2e-work-lease"
		sp.TaskID = seedTask.TaskID
		sp.ClientItemID = "e2e-boss:seed-" + fmt.Sprint(i)
		rp := callWorkFrom(t, mc, "e2e-work-lease", "reasoner", "session", "store", sp, ctx0)
		if !rp.OK {
			t.Fatalf("预置 store 失败: %s", rp.Error)
		}
	}

	// 发起链：from 就是结果归属方，所以用 e2e-boss 身份发起。
	ac := dialSPV2(t, reasonerURL)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// 固定 work id，便于事后从 session 账本按 id 核对 work 行与租约扣减。
	userCall, err := spv2.NewCall("e2e-work-lease", spv2.ServiceRef("e2e-boss"), spv2.ServiceRef("reasoner"), "message", map[string]any{"text": "你好", "conversation": "e2e-conv", "sender": map[string]any{"channel": "private", "owner": true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ac.Call(ctx, userCall); err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}

	select {
	case text := <-boss.delivered:
		if text != "E2E 最终答复" {
			t.Fatalf("交付文本不符: %q", text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}

	// §6.4/§6.3 生产证据：session 账本里这条 work 必须存在、租约被扣过、终态为 done。
	// 只跑了一个远端工具（experience__remember）；被闸门拒绝的 echo 与内置 wait/task_status 不扣。
	var ledger struct {
		Work      spv2.Work      `msgpack:"work"`
		Remaining spv2.Remaining `msgpack:"remaining"`
	}
	ledgerOK := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		rp := callJumpFrom(t, mc, "e2e-boss", "session", "work_get", map[string]any{"work": "e2e-work-lease"}, ctx)
		if rp.OK {
			if err := protocol.DecodeRaw(rp.Data, &ledger); err != nil {
				t.Fatal(err)
			}
			if ledger.Work.Status == spv2.WorkDone {
				ledgerOK = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ledgerOK {
		t.Fatalf("session work 账本未出现 done 的 work: %+v", ledger.Work)
	}
	if ledger.Work.Agent.ID != "reasoner" || ledger.Work.Entry.ID != "e2e-boss" {
		t.Fatalf("work 归属不对: %+v", ledger.Work)
	}
	if ledger.Remaining.ToolCalls != 49 {
		t.Fatalf("work 租约 tool_calls = %d, want 49（一次远端工具）", ledger.Remaining.ToolCalls)
	}

	if fakeLLM.Calls() != 4 {
		t.Fatalf("假 DeepSeek 调用次数 = %d, want 4", fakeLLM.Calls())
	}
	reqs := fakeLLM.Requests()

	// 工具列表（显式声明制）：experience 的 remember（method 上 tool:true）自动变成 LLM 工具——reasoner 零改动；
	// 未声明的动作（settings-center 的 ping/roster、qq/boss 的 deliver、链机制动作）一律不暴露。
	tools1, _ := reqs[0]["tools"].([]any)
	toolNames := map[string]bool{}
	for _, tl := range tools1 {
		tm, _ := tl.(map[string]any)
		fn, _ := tm["function"].(map[string]any)
		if name, ok := fn["name"].(string); ok {
			toolNames[name] = true
		}
	}
	if !toolNames["experience__remember"] {
		t.Fatalf("工具列表应含 experience__remember（显式声明自动暴露）: %+v", tools1)
	}
	if !toolNames["wait"] {
		t.Fatalf("工具列表应含内置 wait: %+v", tools1)
	}
	for _, forbidden := range []string{
		"settings-center__ping", "settings-center__roster", // 未声明 tool
		"session__context", "session__store", // 链机制动作（即便声明也不暴露）
		"reasoner__echo", "reasoner__debug_call", // 调试动作
		"e2e-boss__deliver", // 链终点动作
	} {
		if toolNames[forbidden] {
			t.Fatalf("不应暴露的工具 %s 出现在列表: %+v", forbidden, tools1)
		}
	}

	// 工具参数 = 服务自己声明的 Schema：拿 timer 的真实 hello 卡（同一测试里刚读的）逐字段核对。
	// 迁移前这里只有 {"type":"object"}，模型只能靠猜。
	timerTool := findTool(t, tools1, "timer__sleep")
	params, _ := timerTool["parameters"].(map[string]any)
	gotProps, _ := params["properties"].(map[string]any)
	wantProps, _ := timerSleep.Input["properties"].(map[string]any)
	if len(gotProps) != len(wantProps) {
		t.Fatalf("timer__sleep.parameters.properties 有 %d 个字段，hello 卡声明了 %d 个", len(gotProps), len(wantProps))
	}
	for name, raw := range wantProps {
		want, _ := raw.(map[string]any)
		got, ok := gotProps[name].(map[string]any)
		if !ok {
			t.Fatalf("timer__sleep.parameters 缺字段 %q（hello 卡里有）", name)
		}
		if got["type"] != want["type"] {
			t.Fatalf("timer__sleep.parameters.%s.type = %v, hello 卡声明 %v", name, got["type"], want["type"])
		}
	}
	// 整份 Schema（不只是顶层字段）经 JSON 往返后深度相等：required / nullable / description 都不许丢。
	if got, want := jsonValue(t, params), jsonValue(t, timerSleep.Input); !reflect.DeepEqual(got, want) {
		t.Fatalf("timer__sleep.parameters 与 hello 卡的 sleep.input 不一致:\n got = %#v\nwant = %#v", got, want)
	}
	toolsRaw, _ := json.Marshal(tools1)
	paramRaw, _ := json.Marshal(params)
	t.Logf("E2E tools 数组：%d 条，序列化 %d 字节；timer__sleep.parameters 序列化 %d 字节", len(tools1), len(toolsRaw), len(paramRaw))

	// 第一轮请求：预置会话历史已由 context 基座带进模型链（不再折叠进【记忆】块）。
	msgs1, _ := reqs[0]["messages"].([]any)
	foundHistory := false
	for _, m := range msgs1 {
		mm, _ := m.(map[string]any)
		if s, _ := mm["content"].(string); strings.Contains(s, "上次谈话内容A") {
			foundHistory = true
		}
	}
	if !foundHistory {
		t.Fatalf("第一轮 LLM 请求应含注入的会话历史: %+v", msgs1)
	}

	// 第二轮请求：两个调用都已受理——回执（tool 消息）占住 tool_calls 的配对位。
	msgs2, _ := reqs[1]["messages"].([]any)
	foundAck, foundAckRemember := false, false
	for _, m := range msgs2 {
		mm, _ := m.(map[string]any)
		if mm["role"] == "tool" {
			s, _ := mm["content"].(string)
			if strings.Contains(s, "已受理") && strings.Contains(s, "call_e2e") {
				foundAck = true
			}
			if strings.Contains(s, "已受理") && strings.Contains(s, "call_remember") {
				foundAckRemember = true
			}
		}
	}
	if !foundAck || !foundAckRemember {
		t.Fatalf("第二次 LLM 请求应包含两个调用的受理回执: %+v", msgs2)
	}

	// 第三轮请求（wait 返回后）：两个调用都已入账——echo 被拒（“不可用”错误），remember 成功（created）。
	msgs3, _ := reqs[2]["messages"].([]any)
	foundResult, foundRememberResult := false, false
	for _, m := range msgs3 {
		mm, _ := m.(map[string]any)
		if mm["role"] == "user" {
			s, _ := mm["content"].(string)
			if strings.Contains(s, "[工具结果]") && strings.Contains(s, "不可用") && strings.Contains(s, "reasoner__echo") {
				foundResult = true
			}
			if strings.Contains(s, "[工具结果]") && strings.Contains(s, "experience__remember") && strings.Contains(s, "created") {
				foundRememberResult = true
			}
		}
	}
	if !foundResult || !foundRememberResult {
		t.Fatalf("第三次 LLM 请求应含 echo 的拒绝（“不可用”）与 remember 的成功结果: %+v", msgs3)
	}

	// ---------- 第二轮对话：长期记忆召回（remember 的条目应被注入） ----------
	ack2 := callJumpFrom(t, ac, "e2e-boss", "reasoner", "message", map[string]any{"text": "给我推荐点美式咖啡吧", "conversation": "e2e-conv", "sender": map[string]any{"channel": "private", "owner": true}}, ctx)
	if !ack2.OK {
		t.Fatalf("第二轮 message 未被受理: %s", ack2.Error)
	}
	select {
	case text := <-boss.delivered:
		if text != "E2E 最终答复" {
			t.Fatalf("第二轮交付文本不符: %q", text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("超时：boss 未收到第二轮 deliver")
	}

	// 判定轮之后（总第 4 次）：task_status 的结果已作为工具消息回到上下文。
	msgsJudge, _ := reqs[3]["messages"].([]any)
	foundJudge := false
	for _, m := range msgsJudge {
		mm, _ := m.(map[string]any)
		if mm["role"] == "tool" && mm["tool_call_id"] == "call_judge" {
			foundJudge = true
		}
	}
	if !foundJudge {
		t.Fatalf("判定轮的请求应含 task_status 的工具结果（tool_call_id=call_judge）: %+v", msgsJudge)
	}

	// 第二轮的第一轮请求（总第 5 次）：记忆块应含「相关记忆」与 remember 写入的内容。
	if fakeLLM.Calls() != 6 {
		t.Fatalf("假 DeepSeek 调用次数 = %d, want 6", fakeLLM.Calls())
	}
	reqs = fakeLLM.Requests()
	msgs4, _ := reqs[4]["messages"].([]any)
	foundRelevant := false
	for _, m := range msgs4 {
		mm, _ := m.(map[string]any)
		if s, _ := mm["content"].(string); strings.Contains(s, "（相关记忆）") && strings.Contains(s, "美式咖啡") {
			foundRelevant = true
		}
	}
	if !foundRelevant {
		t.Fatalf("第二轮请求应含长期记忆召回（相关记忆节）: %+v", msgs4)
	}
}

// findTool 在假 LLM 收到的 tools 数组里按名取工具定义（不存在即失败）。
func findTool(t *testing.T, tools []any, name string) map[string]any {
	t.Helper()
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if fn["name"] == name {
			return fn
		}
	}
	t.Fatalf("tools 数组里没有 %s: %+v", name, tools)
	return nil
}

// jsonValue 把值过一遍 JSON，用于「同一份 Schema」的语义比较（忽略 Go 类型差异）。
func jsonValue(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("JSON 编码失败: %v", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("JSON 解码失败: %v", err)
	}
	return out
}
