package tests

// 交付失败的处理（真进程）：第一次 deliver 注入错误，reasoner 必须停住而不是假装成功；
// 同一会话的后续消息仍能重新走到交付——失败不能把任务卡死。

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// 严格模式（第四步 B）：中心 / session / experience / reasoner 全部用登记身份启动，
// 假门户以 e2e-boss 的身份注册进名册（它能被投递），测试客户端也用同一身份的签名连接发帧
// ——from.id 必须等于连接身份，交付失败与重试的剧本不变。
func TestDeliverFailureKeepsTaskRetryableE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "e2e-boss")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	alBin := buildService(t, "github.com/NouSart/sump/reasoner")
	fakeLLM := startFakeDeepSeek(t, false)
	boss := startE2EBoss(t)
	boss.failNext(1)

	scPort := freePort(t)
	alPort := freePort(t)
	centerURL := spv2URL(scPort)
	reasonerURL := spv2URL(alPort)

	startProc(t, scBin, append(h.CenterArgs(t), "-addr", fmt.Sprintf("127.0.0.1:%d", scPort))...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)
	_, _ = startStrictSessionStack(t, h, centerURL)
	// 假门户先进名册（严格模式：签名 hello + 注册令牌 + 公钥），reasoner 启动时的名册快照里就有它。
	boss.registerStrict(t, h)
	startProc(t, alBin, append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", alPort),
		"-center", centerURL,
		"-llm-base", fakeLLM.URL(),
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-reflect=false",
	)...)
	waitWSReady(t, reasonerURL, 60*time.Second)

	h.WaitRosterHas(t, "reasoner", 60*time.Second)
	h.WaitRosterHas(t, "session", 10*time.Second)
	h.WaitRosterHas(t, "experience", 10*time.Second)
	h.WaitRosterHas(t, "e2e-boss", 10*time.Second)

	rc := h.DialAs(t, "e2e-boss", reasonerURL)
	ownerTok := h.OwnerCap(t, "e2e-boss") // 假门户随帧带自己签发的主人令牌（第四步 D）
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const conv = "e2e-deliver-fail"

	ack := callJumpFromCap(t, rc, "e2e-boss", "reasoner", "message", map[string]any{"text": "第一次", "conversation": conv, "sender": map[string]any{"channel": "private", "owner": true}}, ctx, ownerTok)
	if !ack.OK {
		t.Fatalf("message 未被受理: %s", ack.Error)
	}

	// 第一次交付确实发生了（并被注入失败），不能计入成功。
	select {
	case got := <-boss.attempts:
		if got == "" {
			t.Fatal("交付尝试的文本为空")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("超时：reasoner 没有尝试交付")
	}
	select {
	case text := <-boss.delivered:
		t.Fatalf("注入了交付失败，却记录了成功交付: %q", text)
	case <-time.After(time.Second):
	}

	// 失败之后同一会话继续说话：仍应被受理并最终交付。
	ack2 := callJumpFromCap(t, rc, "e2e-boss", "reasoner", "message", map[string]any{"text": "第二次", "conversation": conv, "sender": map[string]any{"channel": "private", "owner": true}}, ctx, ownerTok)
	if !ack2.OK {
		t.Fatalf("失败后的第二条 message 未被受理: %s", ack2.Error)
	}
	select {
	case text := <-boss.delivered:
		if text != "E2E 最终答复" {
			t.Fatalf("交付文本不符: %q", text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("超时：交付失败后同一会话的后续消息没有交付")
	}
}
