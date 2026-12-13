package server

// 停手相关测试（M2 S2-3）：
//   - user_hold 语义「停手落到账本」：call_control{cancel} + work 状态更新（用 stepEnv 真 WS 替身）；
//   - renderNotes：入口消息附注的前缀块必须写明"这不是用户现在说的话"。
//
// 旧内存停手辅助函数（holdState / heldFor / releaseHold / mergedNotes / clearHold /
// wakeWithNotes / 附注攒批上限等）已随内存停手表删除，其单测随被测代码一并删除：
// 停手不再有进程内状态，等价行为（取消调用、work cancelled、none 只受理）由下列
// 账本用例与 tests/async_hold_test.go 的真链路用例覆盖。

import (
	"context"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
)

// ---------- user_hold：停手落到账本 ----------

// TestUserHoldCancelsCallsAndWork：primary 停手 → 逐个 call_control{cancel} + work cancelled。
func TestUserHoldCancelsCallsAndWork(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	raw, err := protocol.EncodePayload(protocol.UserHoldPayload{
		ConversationID: "c1", Hold: protocol.UserHoldPrimary, PausedItems: []string{"call-1", "call-2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := env.s.userHold(context.Background(), raw)
	if err != nil {
		t.Fatalf("user_hold 失败: %v", err)
	}
	m, _ := out.(map[string]any)
	if m["status"] != "accepted" || m["level"] != protocol.UserHoldPrimary {
		t.Fatalf("回执不符: %+v", out)
	}
	snap := env.sess.snapshot()
	if len(snap.controls) != 2 {
		t.Fatalf("应逐个取消 2 个调用: %+v", snap.controls)
	}
	for _, c := range snap.controls {
		if c.Op != protocol.OwnerOpCancel {
			t.Fatalf("控制操作应为 cancel: %+v", c)
		}
	}
	if !hasStatus(snap.statuses, "cancelled") {
		t.Fatalf("work 应推进到 cancelled: %v", snap.statuses)
	}
	assertNoStepState(t, env.s)
}

// TestUserHoldNoneIsNoop：hold=none 只回受理，不取消、不改 work 状态。
func TestUserHoldNoneIsNoop(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	raw, _ := protocol.EncodePayload(protocol.UserHoldPayload{ConversationID: "c1", Hold: protocol.UserHoldNone})
	out, err := env.s.userHold(context.Background(), raw)
	if err != nil {
		t.Fatalf("user_hold(none) 失败: %v", err)
	}
	if m, _ := out.(map[string]any); m["level"] != protocol.UserHoldNone {
		t.Fatalf("回执不符: %+v", out)
	}
	snap := env.sess.snapshot()
	if len(snap.controls) != 0 || len(snap.statuses) != 0 {
		t.Fatalf("none 不应取消或改状态: %+v", snap)
	}
}

// TestUserHoldRejectsBadInput：缺会话 id、非法档位都要报错。
func TestUserHoldRejectsBadInput(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	raw, _ := protocol.EncodePayload(protocol.UserHoldPayload{Hold: protocol.UserHoldPrimary})
	if _, err := env.s.userHold(context.Background(), raw); err == nil {
		t.Fatal("缺 conversation_id 应报错")
	}
	raw, _ = protocol.EncodePayload(protocol.UserHoldPayload{ConversationID: "c1", Hold: "maybe"})
	if _, err := env.s.userHold(context.Background(), raw); err == nil {
		t.Fatal("非法档位应报错")
	}
	if len(env.sess.snapshot().controls) != 0 {
		t.Fatal("输入被拒时不该取消调用")
	}
}

// ---------- 附注渲染 ----------

// TestRenderNotesSaysNotUserWords：前缀块必须写明"这不是用户现在说的话"。
func TestRenderNotesSaysNotUserWords(t *testing.T) {
	text := renderNotes([]string{"用户在界面上暂停了任务 x"})
	if !strings.Contains(text, "不是用户现在说的话") {
		t.Fatalf("附注块要说清来源，实际 %q", text)
	}
	if !strings.Contains(text, "- 用户在界面上暂停了任务 x") {
		t.Fatalf("每条附注要成一行，实际 %q", text)
	}
	if renderNotes(nil) != "" {
		t.Fatal("没有附注时不该产生空块")
	}
}
