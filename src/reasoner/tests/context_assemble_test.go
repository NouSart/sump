package tests

// reasoner 本地拼装上下文与 experience 软降级（本任务的验收）：
//   - experience 正常：四节记忆块出现在与原来经门面注入相同的位置（基座第一条 system 之后）；
//   - 名册里没有 experience：上下文带「（长期记忆本次不可用）」，本轮照常调 LLM；
//   - experience 超时：同上（超时由 experience.timeout_ms 控制）。
//
// session 仍是硬依赖（基座拿不到本轮不启动），experience 只是软依赖——
// 降级不改变本轮能不能跑，只改变模型看到什么。

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/server"
)

// startAssembleReasoner 起一个只依赖中心 / boss / 记忆替身的 reasoner。
func startAssembleReasoner(t *testing.T, sc *stubCenter, fake *llm.Fake) *server.Server {
	t.Helper()
	logger := log.New(os.Stdout, "[assemble-test] ", log.LstdFlags)
	s := server.New(strictConfig(t, server.Config{
		Name:              "reasoner",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Session:           "session",
		LLM:               fake,
	}), logger)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel) // ctx 需活到测试结束：骨架的后台工作（心跳 / 设置拉取）挂在它上面
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	return s
}

// waitDeliver 等 boss 收到交付，返回交付文本（没收到则失败）。
func waitDeliver(t *testing.T, boss *stubBoss) string {
	t.Helper()
	select {
	case d := <-boss.delivered:
		return d.Text
	case <-time.After(10 * time.Second):
		t.Fatal("超时：boss 未收到 deliver（本轮没跑起来？）")
		return ""
	}
}

// metricsText 读 reasoner 的 /metrics 文本（断言降级指标真的对外可见）。
func metricsText(t *testing.T, s *server.Server) string {
	t.Helper()
	base := "http://" + strings.TrimSuffix(strings.TrimPrefix(s.WsURL(), "ws://"), "/spv2")
	resp, err := http.Get(base + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读 /metrics: %v", err)
	}
	return string(body)
}

// findMessage 返回第一条内容含 sub 的消息下标（没有则 -1）。
func findMessage(messages []llm.Message, sub string) int {
	for i, m := range messages {
		if strings.Contains(m.Content, sub) {
			return i
		}
	}
	return -1
}

// baseWithSystem 是基座消息链的最小形状：一条 system（真实 session 里是任务提示）+ 一条 user。
// 用 contextOverride 固定它，才能断言记忆块「紧跟第一条 system 之后」的确切位置。
func baseWithSystem(userText string) []protocol.LLMMessage {
	return []protocol.LLMMessage{
		{Role: "system", Content: "（基座任务提示）"},
		{Role: "user", Content: userText},
	}
}

// TestExperienceTimeoutSettingDeclared：experience.timeout_ms 按本服务现有设置项的方式声明
// （默认 2000 ms、数值型、单位 ms），启动值就是默认值。
func TestExperienceTimeoutSettingDeclared(t *testing.T) {
	sc := startStubCenter(t)
	s := startAssembleReasoner(t, sc, &llm.Fake{})

	if v := s.SettingValue("experience.timeout_ms"); v != "2000" {
		t.Fatalf("experience.timeout_ms 的生效值应为默认 2000，实际 %q", v)
	}
	it := settingOf(t, registerOf(t, sc, "reasoner"), "experience.timeout_ms")
	if it.Secret || it.ReadOnly || it.Default != "2000" || it.Kind != "number" || it.Unit != "ms" {
		t.Fatalf("experience.timeout_ms 声明不符: %+v", it)
	}
	// 非数值被拒绝：设置项的校验必须真的在。
	if rp := pushConfigure(t, s, protocol.ConfigurePayload{Key: "experience.timeout_ms", Value: "0", Overridden: true}); rp.OK {
		t.Fatal("experience.timeout_ms=0 应被拒绝")
	}
}

// TestMemoryAssembledAfterFirstSystem：experience 正常时，四节记忆块紧跟基座第一条 system，
// 且与系统提示、基座消息的相对顺序不变；inject 请求带 viewer / origin / query。
func TestMemoryAssembledAfterFirstSystem(t *testing.T) {
	sc := startStubCenter(t)
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)
	mem.setContextOverride(baseWithSystem("你好"))
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "好了", ToolCalls: []llm.ToolCall{judgeDone()}}}}

	s := startAssembleReasoner(t, sc, fake)
	mem.setReasonerURL(s.WsURL())

	sendFrom(t, s, "stub-boss", map[string]any{"text": "你好"})
	if got := waitDeliver(t, boss); got != "好了" {
		t.Fatalf("交付文本不符: %q", got)
	}

	if len(fake.RequestsSnapshot()) != 1 {
		t.Fatalf("LLM 调用次数 = %d, want 1", len(fake.RequestsSnapshot()))
	}
	msgs := fake.RequestsSnapshot()[0].Messages
	if len(msgs) != 4 {
		t.Fatalf("消息链应为 [系统提示, 基座 system, 记忆块, 用户消息]，实际 %d 条: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "system" || !strings.Contains(msgs[0].Content, "单步推理器") {
		t.Fatalf("第一条应是 reasoner 的系统提示: %+v", msgs[0])
	}
	if msgs[1].Role != "system" || msgs[1].Content != "（基座任务提示）" {
		t.Fatalf("第二条应是基座第一条 system: %+v", msgs[1])
	}
	if msgs[2].Role != "system" || !strings.HasPrefix(msgs[2].Content, "【记忆】") {
		t.Fatalf("记忆块应紧跟基座第一条 system: %+v", msgs[2])
	}
	if msgs[3].Role != "user" || msgs[3].Content != "你好" {
		t.Fatalf("基座 user 消息应原样保留在记忆块之后: %+v", msgs[3])
	}
	block := msgs[2].Content
	for _, want := range []string{"（核心记忆）", "（相关记忆）", "（经验线头）", "（其他会话）",
		"固定核心记忆", "固定相关记忆", "exp-1 固定经验线头", "别的会话在拼上下文",
		"experience__dig"} {
		if !strings.Contains(block, want) {
			t.Fatalf("记忆块缺少 %q: %q", want, block)
		}
	}
	// 深挖工具在 reasoner 侧叫 experience__dig（不许留门面时代的 memory__dig）。
	if strings.Contains(block, "memory__dig") {
		t.Fatalf("记忆块仍提示旧工具名 memory__dig: %q", block)
	}
	// 记忆块只有一块（替换旧注入，不叠加）。
	blocks := 0
	for _, m := range msgs {
		if strings.HasPrefix(m.Content, "【记忆】") {
			blocks++
		}
	}
	if blocks != 1 {
		t.Fatalf("记忆块数量 = %d, want 1: %+v", blocks, msgs)
	}

	// inject 请求：viewer = 结果归属方（from），origin = 会话（基座没有任务时为 default），
	// query = 基座最后一条非空 user 消息。
	injects := mem.Injects()
	if len(injects) != 1 {
		t.Fatalf("experience.inject 调用次数 = %d, want 1", len(injects))
	}
	if injects[0].Viewer != "stub-boss" || injects[0].Origin != "default" || injects[0].Query != "你好" {
		t.Fatalf("inject 载荷不符: %+v", injects[0])
	}
}

// TestExperienceAbsentDegrades：名册里没有 experience → 不调它、上下文带降级提示，
// 本轮照常调 LLM 并交付；降级在 /metrics 上可见。
func TestExperienceAbsentDegrades(t *testing.T) {
	sc := startStubCenter(t)
	boss := startStubBoss(t, sc)
	mem := startStubMemorySessionOnly(t, sc)
	mem.setContextOverride(baseWithSystem("你好"))
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "没有记忆也照常", ToolCalls: []llm.ToolCall{judgeDone()}}}}

	s := startAssembleReasoner(t, sc, fake)
	mem.setReasonerURL(s.WsURL())

	sendFrom(t, s, "stub-boss", map[string]any{"text": "你好"})
	if got := waitDeliver(t, boss); got != "没有记忆也照常" {
		t.Fatalf("交付文本不符: %q", got)
	}

	if len(fake.RequestsSnapshot()) != 1 {
		t.Fatalf("LLM 调用次数 = %d, want 1（experience 缺席不该拦住本轮）", len(fake.RequestsSnapshot()))
	}
	msgs := fake.RequestsSnapshot()[0].Messages
	if len(msgs) != 4 {
		t.Fatalf("消息链应为 [系统提示, 基座 system, 降级提示, 用户消息]，实际 %d 条: %+v", len(msgs), msgs)
	}
	if msgs[2].Role != "system" || msgs[2].Content != "（长期记忆本次不可用）" {
		t.Fatalf("降级提示应紧跟基座第一条 system: %+v", msgs[2])
	}
	if i := findMessage(msgs, "【记忆】"); i >= 0 {
		t.Fatalf("experience 缺席时不该伪造记忆块: %+v", msgs[i])
	}
	if n := len(mem.Injects()); n != 0 {
		t.Fatalf("名册里没有 experience 时不该发起 inject，实际 %d 次", n)
	}
	text := metricsText(t, s)
	if !strings.Contains(text, `sump_experience_degraded_total{reason="absent"}`) {
		t.Fatalf("/metrics 应看到缺席降级计数:\n%s", text)
	}
}

// TestExperienceTimeoutDegrades：experience 回执超过 experience.timeout_ms → 跳过记忆，
// 本轮照常调 LLM；超时与普通出错分开计数（reason=timeout）。
func TestExperienceTimeoutDegrades(t *testing.T) {
	sc := startStubCenter(t)
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)
	mem.setContextOverride(baseWithSystem("你好"))
	mem.setInjectDelay(600 * time.Millisecond)
	fake := &llm.Fake{Replies: []llm.Message{{Role: "assistant", Content: "超时也照常", ToolCalls: []llm.ToolCall{judgeDone()}}}}

	s := startAssembleReasoner(t, sc, fake)
	mem.setReasonerURL(s.WsURL())
	configure(t, s, protocol.ConfigurePayload{Key: "experience.timeout_ms", Value: "100", Overridden: true})

	sendFrom(t, s, "stub-boss", map[string]any{"text": "你好"})
	if got := waitDeliver(t, boss); got != "超时也照常" {
		t.Fatalf("交付文本不符: %q", got)
	}

	if len(fake.RequestsSnapshot()) != 1 {
		t.Fatalf("LLM 调用次数 = %d, want 1（记忆超时不该拦住本轮）", len(fake.RequestsSnapshot()))
	}
	msgs := fake.RequestsSnapshot()[0].Messages
	if len(msgs) != 4 {
		t.Fatalf("消息链应为 [系统提示, 基座 system, 降级提示, 用户消息]，实际 %d 条: %+v", len(msgs), msgs)
	}
	if msgs[2].Role != "system" || msgs[2].Content != "（长期记忆本次不可用）" {
		t.Fatalf("降级提示应紧跟基座第一条 system: %+v", msgs[2])
	}
	if i := findMessage(msgs, "【记忆】"); i >= 0 {
		t.Fatalf("超时时不该伪造记忆块: %+v", msgs[i])
	}
	// 请求确实发出去了（是「等不到回执」，不是「没调」）。
	if n := len(mem.Injects()); n != 1 {
		t.Fatalf("experience.inject 调用次数 = %d, want 1", n)
	}
	text := metricsText(t, s)
	if !strings.Contains(text, `sump_experience_degraded_total{reason="timeout"}`) {
		t.Fatalf("/metrics 应看到超时降级计数:\n%s", text)
	}
}
