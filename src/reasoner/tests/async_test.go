package tests

// 异步工具模型测试：受理回执 / 结果注入 / 收尾门禁（拒绝提前收尾）/ 攒批唤醒（batch）。
// 用 stubSlow（每次 work 睡 80ms）制造“结果晚于推理轮到达”的确定性时序。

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
)

// startAsyncEnv 起一套最小环境：中心 / boss / 记忆 / 慢工具 / reasoner。
// opts 在 server.New 之前作用到 Config 上（复盘那类默认关闭的开关靠它打开）。
func startAsyncEnv(t *testing.T, sc *stubCenter, client llm.Client, notify string, opts ...func(*server.Config)) (*server.Server, *stubBoss) {
	t.Helper()
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)
	startStubSlow(t, sc)

	cfg := server.Config{
		Name:              "reasoner",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Session:           "session",
		NotifyMode:        notify,
		LLM:               client,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	logger := log.New(os.Stdout, "[async-test] ", log.LstdFlags)
	s := server.New(strictConfig(t, cfg), logger)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel) // ctx 需活到测试结束：骨架的后台工作（心跳 / 设置拉取）挂在它上面
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	mem.setReasonerURL(s.WsURL())
	return s, boss
}

// sendUser 向 reasoner 发一条 message（from=stub-boss：SPv2 里 from 即结果归属方）并断言被受理。
func sendUser(t *testing.T, s *server.Server, text string) {
	t.Helper()
	sendFrom(t, s, "stub-boss", map[string]any{"text": text})
}

// hasToolResult 判断一轮请求里是否带某个调用的工具结果（M2 S2-2 无状态单步：
// 工具结果以配对的 tool 消息回灌，调用轨迹在 assistant.tool_calls；不再是黑板的
// 「[工具结果] …」user 消息）。判据：该调用 id 出现在 tool_calls 且上下文有 tool 结果消息。
func hasToolResult(req llm.ChatRequest, jobID string) bool {
	hasCall, hasTool := false, false
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				if tc.ID == jobID {
					hasCall = true
				}
			}
		}
		if m.Role == "tool" {
			hasTool = true
		}
	}
	return hasCall && hasTool
}

// judgeDone 是交付前判定（无状态单步要求判定与最终答复同条给出）。
func judgeDone() llm.ToolCall {
	return llm.ToolCall{ID: "call_judge", Type: "function", Function: llm.FunctionCall{Name: "task_status", Arguments: `{"status":"done"}`}}
}

// TestAsyncSyncToolExecutesThenDeliver（M2 S2-2 无状态单步）：同步工具在本步内执行、
// report_result 入账后唤醒下一步；模型看到工具结果后判定+交付，只交付一次。
func TestAsyncSyncToolExecutesThenDeliver(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"},
		}}},
		{Role: "assistant", Content: "结果已就绪", ToolCalls: []llm.ToolCall{judgeDone()}},
	}}
	s, boss := startAsyncEnv(t, startStubCenter(t), fake, "")
	sendUser(t, s, "跑一个慢任务")

	select {
	case d := <-boss.delivered:
		if d.Text != "结果已就绪" {
			t.Fatalf("交付文本不符: %q", d.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}
	// 只交付一次。
	select {
	case d := <-boss.delivered:
		t.Fatalf("重复交付: %+v", d)
	case <-time.After(300 * time.Millisecond):
	}

	// 派工具步 → 结果入账后的判定+交付步。
	if fake.CallCount() != 2 {
		t.Fatalf("Fake LLM 调用次数 = %d, want 2", fake.CallCount())
	}
	last := *fake.LastRequest()
	if !hasToolResult(last, "call_1") {
		t.Fatalf("最后一轮请求应含 slow__work 的工具结果: %+v", last.Messages)
	}
}

// TestNotifyModeBatch：batch 模式下多个结果只唤醒一次——任何一轮请求里，
// 两条结果要么都在、要么都不在（不会单独出现某一条）。
func TestNotifyModeBatch(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "call_0", Type: "function", Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"}},
			{ID: "call_1", Type: "function", Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"}},
		}},
		{Role: "assistant", Content: "两个都完成了", ToolCalls: []llm.ToolCall{judgeDone()}},
	}}
	s, boss := startAsyncEnv(t, startStubCenter(t), fake, "batch")
	sendUser(t, s, "跑两个慢任务")

	select {
	case d := <-boss.delivered:
		if d.Text != "两个都完成了" {
			t.Fatalf("交付文本不符: %q", d.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}

	if fake.CallCount() < 2 {
		t.Fatalf("Fake LLM 调用次数 = %d, want ≥2", fake.CallCount())
	}
	for i, req := range fake.RequestsSnapshot() {
		if hasToolResult(req, "call_0") != hasToolResult(req, "call_1") {
			t.Fatalf("batch 模式下不应只出现一个结果（第 %d 轮请求）: %+v", i+1, req.Messages)
		}
	}
	// 最终一轮两条结果都在。
	if !hasToolResult(*fake.LastRequest(), "call_0") || !hasToolResult(*fake.LastRequest(), "call_1") {
		t.Fatalf("最后一轮请求应含两条 [工具结果]: %+v", fake.LastRequest().Messages)
	}
}

// TestConfigureLive：设置中心下发 configure（tool.notify_mode=batch）立即生效——
// 不需要重启，后续工具结果按攒批唤醒（结果成对出现，不会单独唤醒某一条）。
func TestConfigureLive(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "call_0", Type: "function", Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"}},
			{ID: "call_1", Type: "function", Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"}},
		}},
		{Role: "assistant", Content: "configure 生效", ToolCalls: []llm.ToolCall{judgeDone()}},
	}}
	s, boss := startAsyncEnv(t, startStubCenter(t), fake, "each")

	// 模拟设置中心推送：tool.notify_mode = batch。
	c := dialReasoner(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rp := jumpConfigure(t, c, protocol.ConfigurePayload{Key: "tool.notify_mode", Value: "batch", Default: "each", Overridden: true}, ctx)
	if !rp.OK {
		t.Fatalf("configure 未被受理: %s", rp.Error)
	}
	// 未声明的设置键：明确拒绝（回执不“假装已应用”）。
	bad := jumpConfigure(t, c, protocol.ConfigurePayload{Key: "no.such.key", Value: "x"}, ctx)
	if bad.OK {
		t.Fatal("未声明的设置键应被拒绝")
	}
	if !strings.Contains(bad.Error, "未声明的设置项") {
		t.Fatalf("拒绝理由不符: %q", bad.Error)
	}

	// 并发与超时：下发即生效（读回生效值），非法值被拒且保持旧值。
	okConc := jumpConfigure(t, c, protocol.ConfigurePayload{Key: "tool.concurrency", Value: "2"}, ctx)
	if !okConc.OK {
		t.Fatalf("tool.concurrency 下发应成功: %s", okConc.Error)
	}
	if v := s.SettingValue("tool.concurrency"); v != "2" {
		t.Fatalf("tool.concurrency 生效值应为 2，实际 %q", v)
	}
	badConc := jumpConfigure(t, c, protocol.ConfigurePayload{Key: "tool.concurrency", Value: "0"}, ctx)
	if badConc.OK {
		t.Fatal("tool.concurrency=0 应被拒绝")
	}
	if v := s.SettingValue("tool.concurrency"); v != "2" {
		t.Fatalf("拒绝后应保持 2，实际 %q", v)
	}
	badTimeout := jumpConfigure(t, c, protocol.ConfigurePayload{Key: "tool.timeout_ms", Value: "99"}, ctx)
	if badTimeout.OK {
		t.Fatal("tool.timeout_ms=99 应被拒绝（最小 1000ms）")
	}

	sendUser(t, s, "跑两个慢任务")

	select {
	case d := <-boss.delivered:
		if d.Text != "configure 生效" {
			t.Fatalf("交付文本不符: %q", d.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}

	for i, req := range fake.RequestsSnapshot() {
		if hasToolResult(req, "call_0") != hasToolResult(req, "call_1") {
			t.Fatalf("configure 下发的 batch 未生效（第 %d 轮请求）: %+v", i+1, req.Messages)
		}
	}
	if !hasToolResult(*fake.LastRequest(), "call_0") || !hasToolResult(*fake.LastRequest(), "call_1") {
		t.Fatalf("最后一轮请求应含两条 [工具结果]: %+v", fake.LastRequest().Messages)
	}
}

// TestNotifyModeFromSettings：设置中心的覆盖值（tool.notify_mode=batch）在启动时拉取生效，
// 覆盖本地默认（each）——效果与 batch 模式一致：结果只成对出现。
func TestNotifyModeFromSettings(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "call_0", Type: "function", Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"}},
			{ID: "call_1", Type: "function", Function: llm.FunctionCall{Name: "slow__work", Arguments: "{}"}},
		}},
		{Role: "assistant", Content: "设置来了", ToolCalls: []llm.ToolCall{judgeDone()}},
	}}
	sc := startStubCenter(t)
	sc.withSettings(t, protocol.SettingsResult{Services: []protocol.ServiceSettings{{
		Service: "reasoner",
		Settings: []protocol.SettingView{{
			Key: "tool.notify_mode", Value: "batch", Default: "each", Overridden: true,
		}},
	}}})
	s, boss := startAsyncEnv(t, sc, fake, "each") // 本地是 each，中心覆盖为 batch
	// 设置拉取由骨架在注册后异步进行——等覆盖值落地再发消息，保证整任务按 batch 运行。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && s.SettingValue("tool.notify_mode") != "batch" {
		time.Sleep(20 * time.Millisecond)
	}
	if v := s.SettingValue("tool.notify_mode"); v != "batch" {
		t.Fatalf("启动拉取未生效: %q", v)
	}
	sendUser(t, s, "跑两个慢任务")

	select {
	case d := <-boss.delivered:
		if d.Text != "设置来了" {
			t.Fatalf("交付文本不符: %q", d.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}

	for i, req := range fake.RequestsSnapshot() {
		if hasToolResult(req, "call_0") != hasToolResult(req, "call_1") {
			t.Fatalf("中心的 batch 覆盖未生效：第 %d 轮请求只出现一个结果: %+v", i+1, req.Messages)
		}
	}
}
