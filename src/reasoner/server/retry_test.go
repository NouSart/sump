package server

// retry（M2 S2-2 账本事实版）的直接测试：来源校验按 work_get 的 entry/owner，
// 通过后经 wake{kind:retry} 唤醒；不再硬编码门户名、不再读内存 lastError。
// 三种来源（入口 / 归属方 / 无关方）与显式 work / 会话解析两条路径都覆盖。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/payloads"
)

func retryBody(t *testing.T, p payloads.RetryPayload) []byte {
	t.Helper()
	raw, err := protocol.EncodePayload(p)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestRetryByEntryAccepted：入口（work_get 的 entry）可触发，经 wake{kind:retry} 唤醒。
func TestRetryByEntryAccepted(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	out, err := env.s.retry(context.Background(), "portal", retryBody(t, payloads.RetryPayload{ConversationID: "c1"}))
	if err != nil {
		t.Fatalf("入口重试被拒: %v", err)
	}
	res, ok := out.(payloads.RetryResult)
	if !ok || !res.Retried || res.ConversationID != "c1" {
		t.Fatalf("回执不符: %#v", out)
	}
	snap := env.sess.snapshot()
	if len(snap.wakes) != 1 || snap.wakes[0].Work != "w-step" || snap.wakes[0].Trigger.Kind != "retry" || snap.wakes[0].Trigger.Item != "msg-1" {
		t.Fatalf("应经 wake{kind:retry} 唤醒（item 来自账本）: %+v", snap.wakes)
	}
	if snap.workGets == 0 {
		t.Fatal("应经 work_get 取 entry/owner 鉴权")
	}
	assertNoStepState(t, env.s)
}

// TestRetryByOwnerAccepted：归属方（work_get 的 owner，区别于 entry）也可触发。
func TestRetryByOwnerAccepted(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.owner = "the-owner"
	env.sess.mu.Unlock()
	out, err := env.s.retry(context.Background(), "the-owner", retryBody(t, payloads.RetryPayload{ConversationID: "c1"}))
	if err != nil {
		t.Fatalf("归属方重试被拒: %v", err)
	}
	if res, ok := out.(payloads.RetryResult); !ok || !res.Retried {
		t.Fatalf("回执不符: %#v", out)
	}
	if len(env.sess.snapshot().wakes) != 1 {
		t.Fatal("归属方重试应唤醒")
	}
}

// TestRetryRejectsUnrelated：既非入口也非归属方 → permission_denied，零唤醒。
func TestRetryRejectsUnrelated(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	_, err := env.s.retry(context.Background(), "intruder", retryBody(t, payloads.RetryPayload{ConversationID: "c1"}))
	var pe *permissionError
	if err == nil || !strings.Contains(err.Error(), "入口") {
		t.Fatalf("无关方应被拒并说明入口/归属方限制: %v", err)
	}
	if !errors.As(err, &pe) {
		t.Fatalf("应为 permissionError: %T", err)
	}
	if len(env.sess.snapshot().wakes) != 0 {
		t.Fatal("被拒的重试不应唤醒")
	}
	assertNoStepState(t, env.s)
}

// TestRetryExplicitWork：载荷显式带 work 时直接用（不经 work_latest 解析）。
func TestRetryExplicitWork(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	out, err := env.s.retry(context.Background(), "portal", retryBody(t, payloads.RetryPayload{ConversationID: "c1", Work: "w-step"}))
	if err != nil {
		t.Fatalf("显式 work 重试被拒: %v", err)
	}
	if res, ok := out.(payloads.RetryResult); !ok || !res.Retried {
		t.Fatalf("回执不符: %#v", out)
	}
	snap := env.sess.snapshot()
	if len(snap.wakes) != 1 || snap.wakes[0].Work != "w-step" || snap.wakes[0].Trigger.Kind != "retry" {
		t.Fatalf("应唤醒显式 work: %+v", snap.wakes)
	}
}

// TestRetryRequiresConversation：空会话号且无显式 work → 明确报错。
func TestRetryRequiresConversation(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	_, err := env.s.retry(context.Background(), "portal", retryBody(t, payloads.RetryPayload{ConversationID: "  "}))
	if err == nil || !strings.Contains(err.Error(), "conversation_id 必填") {
		t.Fatalf("空会话号应被拒: %v", err)
	}
}

