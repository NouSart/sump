package tests

// 第二步出口标准第 3 条的两类缺席契约（真进程 + 真 WS + 假 LLM + 假门户，零外网）：
//
//  1. experience 缺席 → 软降级：只起 settings-center / session / reasoner 与一个假门户，
//     **不起** experience 与 memory 门面。对话照常完成——假门户收到最终的 deliver，
//     同时代价如实写进模型上下文：一条「（长期记忆本次不可用）」system 标注，
//     而不是一份空记忆块。线上来源：src/reasoner/server/context_assemble.go 的
//     assembleMemory / MemoryDegradedNotice。
//
//  2. session 缺席 → 硬失败：只起 settings-center / reasoner 与假门户，**不起** session。
//     message 当场回错误；结果归属方（帧头 from）收到一条「本轮未能开始」的失败告知；
//     没有上下文就不开轮——假 LLM 一次都不被调用。线上来源：
//     src/reasoner/server/infer.go 的 humanMessage / notifyEntryFailure。
//
// 两条用例各自起栈、各自清理，互不依赖；不 import 任何业务服务模块，只走 SPv2。
// 断言一律按对外可见的文本（交付正文、失败告知、模型收到的上下文），服务内部状态一概不读。

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// TestExperienceAbsentSoftDegradeE2E：名册里没有 experience（也没起 memory 门面）时，
// 一轮对话仍然走完整条链并交付，降级只体现为上下文里的一条标注。
func TestExperienceAbsentSoftDegradeE2E(t *testing.T) {
	scBin := buildService(t, "github.com/NouSart/sump/settings-center")
	sessBin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	alBin := buildService(t, "github.com/NouSart/sump/reasoner")

	// 纯文本剧本（M2 S2-2 无状态单步）：一步内判定+最终答复合一即交付。
	fakeLLM := startFakeDeepSeek(t, false)
	portal := startE2EBoss(t)

	scPort := freePort(t)
	sessPort := freePort(t)
	alPort := freePort(t)
	centerURL := spv2URL(scPort)
	sessionURL := spv2URL(sessPort)
	reasonerURL := spv2URL(alPort)

	startProc(t, scBin, "-addr", fmt.Sprintf("127.0.0.1:%d", scPort))
	waitWSReady(t, centerURL, 60*time.Second)

	// 只起 session：experience 与 memory 门面在本用例里**有意缺席**。
	startProc(t, sessBin,
		"-name", "session",
		"-addr", fmt.Sprintf("127.0.0.1:%d", sessPort),
		"-center", centerURL,
		"-db", filepath.Join(t.TempDir(), "memory.db"),
		"-history", "12",
	)
	waitWSReady(t, sessionURL, 60*time.Second)

	// 假门户先进名册：交付目标必须能解析到地址，否则失败只能落在日志里。
	portalClient := portal.register(t, centerURL)
	t.Cleanup(func() { _ = portalClient.Close() })

	startProc(t, alBin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", alPort),
		"-center", centerURL,
		"-llm-base", fakeLLM.URL(),
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-reflect=false", // 复盘会多花一次模型调用，且会去找 experience；这里只验软降级
		"-secret-file", filepath.Join(t.TempDir(), "reasoner-secret.json"),
	)
	waitWSReady(t, reasonerURL, 60*time.Second)

	obs := dialSPV2(t, centerURL)
	waitRosterHas(t, obs, "session", 30*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 10*time.Second)
	waitRosterHas(t, obs, "reasoner", 60*time.Second)

	// 先确认缺席是事实：名册里有 experience / memory 的话，下面验的就不是降级了。
	names := rosterNames(t, obs)
	for _, absent := range []string{"experience", "memory"} {
		if names[absent] {
			t.Fatalf("本用例要验 experience 缺席，名册里却出现了 %q: %v", absent, names)
		}
	}

	// 假门户发起一轮对话（from 就是结果归属方）。
	rc := dialSPV2(t, reasonerURL)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ack := callJumpFrom(t, rc, "e2e-boss", "reasoner", "message", protocol.MessagePayload{
		Text:         "你好",
		Conversation: "e2e-degrade-experience",
		Sender:       &protocol.Sender{Channel: "private", Owner: true},
	}, ctx)
	if !ack.OK {
		t.Fatalf("experience 缺席时 message 应照常受理，实际失败: %s", ack.Error)
	}

	// 对话照常完成：假门户收到假 LLM 的答复本身，不是失败告知、不是空交付。
	select {
	case text := <-portal.delivered:
		if strings.TrimSpace(text) == "" {
			t.Fatal("经验服务缺席时交付文本为空")
		}
		if text != "E2E 最终答复" {
			t.Fatalf("交付文本应等于假 LLM 的回复 %q，实际 %q", "E2E 最终答复", text)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("超时：experience 缺席时这一轮没有走完交付（假门户等不到 deliver）")
	}

	// 模型必须知道「这次没有长期记忆」：第一轮请求的 system 消息里带着降级标注。
	// 文案的权威定义在 src/reasoner/server/context_assemble.go 的 MemoryDegradedNotice；
	// 这里按线上文本断言（测试不 import 服务包）。
	reqs := fakeLLM.Requests()
	if len(reqs) == 0 {
		t.Fatal("假 LLM 一次都没被调用：这一轮没有真正开起来")
	}
	const notice = "长期记忆本次不可用"
	msgs, _ := reqs[0]["messages"].([]any)
	found := false
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		content, _ := m["content"].(string)
		if m["role"] == "system" && strings.Contains(content, notice) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("第一轮 LLM 上下文的 system 消息应含降级标注 %q，实际 messages: %v", notice, msgs)
	}
	t.Logf("experience 缺席：交付完成，共 %d 次模型调用，上下文含降级标注", len(reqs))
}

// TestSessionAbsentHardFailE2E：名册里没有 session 时，入口当场失败并直达告知结果归属方，
// 且没有上下文就绝不开轮（假 LLM 零调用）。
func TestSessionAbsentHardFailE2E(t *testing.T) {
	scBin := buildService(t, "github.com/NouSart/sump/settings-center")
	alBin := buildService(t, "github.com/NouSart/sump/reasoner")

	fakeLLM := startFakeDeepSeek(t, false)
	portal := startE2EBoss(t)

	scPort := freePort(t)
	alPort := freePort(t)
	centerURL := spv2URL(scPort)
	reasonerURL := spv2URL(alPort)

	startProc(t, scBin, "-addr", fmt.Sprintf("127.0.0.1:%d", scPort))
	waitWSReady(t, centerURL, 60*time.Second)

	// 假门户先进名册：失败告知要送达它，地址必须能解析到。
	portalClient := portal.register(t, centerURL)
	t.Cleanup(func() { _ = portalClient.Close() })

	// 本用例**不起** session。
	startProc(t, alBin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", alPort),
		"-center", centerURL,
		"-llm-base", fakeLLM.URL(),
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-reflect=false",
		"-secret-file", filepath.Join(t.TempDir(), "reasoner-secret.json"),
	)
	waitWSReady(t, reasonerURL, 60*time.Second)

	obs := dialSPV2(t, centerURL)
	waitRosterHas(t, obs, "e2e-boss", 10*time.Second)
	waitRosterHas(t, obs, "reasoner", 60*time.Second)

	// 先确认缺席是事实：名册里有 session 的话，验的就不是「session 缺席」了。
	names := rosterNames(t, obs)
	for _, absent := range []string{"session", "experience", "memory"} {
		if names[absent] {
			t.Fatalf("本用例要验 session 缺席，名册里却出现了 %q: %v", absent, names)
		}
	}

	rc := dialSPV2(t, reasonerURL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ack := callJumpFrom(t, rc, "e2e-boss", "reasoner", "message", protocol.MessagePayload{
		Text:         "你好",
		Conversation: "e2e-degrade-session",
		Sender:       &protocol.Sender{Channel: "private", Owner: true},
	}, ctx)

	// ① 入口当场明确失败（不是受理，也不是静默停住）。
	if ack.OK {
		t.Fatal("session 缺席时 message 必须当场失败，实际被受理")
	}
	if strings.TrimSpace(ack.Error) == "" {
		t.Fatal("失败回执没有错误信息")
	}
	if !strings.Contains(ack.Error, "session") {
		t.Fatalf("错误应说清失败点是 session，实际: %s", ack.Error)
	}

	// ② 结果归属方收到一条失败告知：说清「本轮未能开始」，而不是没有交付也没有原因。
	select {
	case text := <-portal.delivered:
		if !strings.Contains(text, "未能开始") {
			t.Fatalf("失败告知应写清「本轮未能开始」，实际: %q", text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("超时：入口失败后结果归属方没有收到任何告知")
	}

	// 「硬失败」= 只有这条告知，没有交付。
	select {
	case extra := <-portal.delivered:
		t.Fatalf("入口失败时不该有第二个交付，实际又收到: %q", extra)
	case <-time.After(300 * time.Millisecond):
	}

	// ③ 没有上下文就不开轮：一次 LLM 调用都不该发生（留一点时间让潜在的后台轮次暴露出来）。
	time.Sleep(300 * time.Millisecond)
	if n := fakeLLM.Calls(); n != 0 {
		t.Fatalf("入口失败时不该调用假 LLM，实际调用 %d 次", n)
	}
	t.Logf("session 缺席：入口错误=%q，已收到「未能开始」告知，模型零调用", ack.Error)
}

// rosterNames 拉一次名册并摊平成名字集合（缺席断言只能用「不包含」，waitRosterHas 不适用）。
func rosterNames(t *testing.T, obs *spv2.Client) map[string]bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rp := callJump(t, obs, "settings-center", "roster", nil, ctx)
	if !rp.OK {
		t.Fatalf("取名册失败: %s", rp.Error)
	}
	var roster protocol.RosterPayload
	if err := protocol.DecodeRaw(rp.Data, &roster); err != nil {
		t.Fatalf("名册回执无法解码: %v", err)
	}
	names := make(map[string]bool, len(roster.Services))
	for _, s := range roster.Services {
		names[s.Name] = true
	}
	return names
}
