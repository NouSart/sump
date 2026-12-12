package server

// 停手相关测试（M2 S2-2）：
//   - user_hold 新语义「停手落到账本」：call_control{cancel} + work 状态更新（用 stepEnv 真 WS 替身）；
//   - 旧内存停手辅助函数（heldFor / releaseHold / mergedNotes / renderNotes / clearHold 等）随旧代码
//     保留，其覆盖用直接置状态的方式维持（不再经 user_hold 驱动）。

import (
	"context"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
)

// newHoldServer 造一个只带停手表相关字段的实例：这些语义不依赖服务骨架。
func newHoldServer() *Server {
	return &Server{
		logger:    log.New(io.Discard, "", 0),
		holds:     map[string]*holdState{},
		asyncJobs: map[asyncKey]*asyncJob{},
		board:     map[string]*taskState{},
	}
}

func (s *Server) testRegisterAsync(item, cid, kind string) {
	s.asyncMu.Lock()
	defer s.asyncMu.Unlock()
	s.asyncJobs[asyncKey{item: item}] = &asyncJob{cid: cid, kind: kind, at: time.Now()}
}

func (s *Server) testDropAsync(item string) {
	s.asyncMu.Lock()
	defer s.asyncMu.Unlock()
	delete(s.asyncJobs, asyncKey{item: item})
}

// setHold 直接置内存停手状态（旧辅助函数测试用；user_hold 新语义不再维护内存表）。
func setHold(s *Server, cid, level string, notes []string) {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	h := s.holds[cid]
	if h == nil {
		h = &holdState{paused: map[string]bool{}}
		s.holds[cid] = h
	}
	h.level = level
	h.notes = append(h.notes, notes...)
}

func level(s *Server, cid string) string {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	if h := s.holds[cid]; h != nil {
		return h.level
	}
	return ""
}

// ---------- user_hold 新语义：停手落到账本 ----------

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

// ---------- 旧内存停手辅助函数（随旧代码保留） ----------

// TestHeldForReflectsLevel：heldFor 按内存档位判断（旧黑板派发门禁仍读它）。
func TestHeldForReflectsLevel(t *testing.T) {
	s := newHoldServer()
	setHold(s, "c1", protocol.UserHoldPrimary, nil)
	if !s.heldFor("c1") {
		t.Fatal("primary 时 heldFor 应为真")
	}
	setHold(s, "c1", protocol.UserHoldNone, nil)
	if s.heldFor("c1") {
		t.Fatal("none 时 heldFor 应为假")
	}
}

// TestWakeWithNotesInjectsForRunningTask：已有进行中的任务时，附注注入那一轮而不是另开。
func TestWakeWithNotesInjectsForRunningTask(t *testing.T) {
	s := newHoldServer()
	setHold(s, "c1", protocol.UserHoldSecondary, []string{"用户暂停了任务 a"})
	st := &taskState{cid: "c1", running: true, gen: 1, seen: 1}
	s.board["c1"] = st

	s.releaseHold("c1", "其他非常驻任务已全部结束")

	if got := level(s, "c1"); got != protocol.UserHoldNone {
		t.Fatalf("兜底唤醒后应解除停手，实际 %s", got)
	}
	st.mu.Lock()
	msgs := append([]llm.Message(nil), st.messages...)
	gen := st.gen
	st.mu.Unlock()
	if gen != 2 {
		t.Fatalf("注入后应推进一版（gen=2），实际 %d", gen)
	}
	if len(msgs) != 1 || msgs[0].Role != "user" ||
		!strings.Contains(msgs[0].Content, "用户暂停了任务 a") ||
		!strings.Contains(msgs[0].Content, "其他非常驻任务已全部结束") {
		t.Fatalf("注入内容不符: %+v", msgs)
	}
}

// TestNotesCappedKeepsNewest：附注上限按最新保留，不无界增长。
func TestNotesCappedKeepsNewest(t *testing.T) {
	s := newHoldServer()
	for i := 0; i < maxPendingNotes+5; i++ {
		s.holdMu.Lock()
		h := s.holds["c1"]
		if h == nil {
			h = &holdState{paused: map[string]bool{}}
			s.holds["c1"] = h
		}
		h.notes = append(h.notes, string(rune('a'+i)))
		if len(h.notes) > maxPendingNotes {
			h.notes = h.notes[len(h.notes)-maxPendingNotes:]
		}
		s.holdMu.Unlock()
	}
	notes := pendingNotes(s, "c1")
	if len(notes) != maxPendingNotes {
		t.Fatalf("应只留 %d 条，实际 %d", maxPendingNotes, len(notes))
	}
	if notes[len(notes)-1] != string(rune('a'+maxPendingNotes+4)) {
		t.Fatalf("应保留最新的，实际最后一条 %q", notes[len(notes)-1])
	}
}

// TestMergedNotesMessageFirst：消息自带的附注在前，攒着的在后。
func TestMergedNotesMessageFirst(t *testing.T) {
	s := newHoldServer()
	setHold(s, "c1", protocol.UserHoldNone, []string{"攒着的"})
	got := s.mergedNotes("c1", []string{"消息里的"})
	if len(got) != 2 || got[0] != "消息里的" || got[1] != "攒着的" {
		t.Fatalf("合并顺序不符: %v", got)
	}
	if again := s.mergedNotes("c1", nil); len(again) != 0 {
		t.Fatalf("取走即清空，实际 %v", again)
	}
}

// TestRenderNotesSaysNotUserWords：前缀块必须写明"这不是用户现在说的话"。
func TestRenderNotesSaysNotUserWords(t *testing.T) {
	s := newHoldServer()
	setHold(s, "c1", protocol.UserHoldNone, []string{"用户在界面上暂停了任务 x"})
	text := renderNotes(s.mergedNotes("c1", nil))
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

// TestClearHoldResetsPaused：clearHold 解除停手并清掉暂停句柄记录。
func TestClearHoldResetsPaused(t *testing.T) {
	s := newHoldServer()
	setHold(s, "c1", protocol.UserHoldSecondary, nil)
	s.holdMu.Lock()
	s.holds["c1"].paused["a"] = true
	s.holdMu.Unlock()
	s.clearHold("c1")
	if got := level(s, "c1"); got != protocol.UserHoldNone {
		t.Fatalf("clearHold 后应为 none，实际 %s", got)
	}
	s.holdMu.Lock()
	left := len(s.holds["c1"].paused)
	s.holdMu.Unlock()
	if left != 0 {
		t.Fatalf("暂停句柄记录应清空，实际还剩 %d 个", left)
	}
}

// pendingNotes 读某会话攒着的附注（不清空）。
func pendingNotes(s *Server, cid string) []string {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	if h := s.holds[cid]; h != nil {
		return append([]string(nil), h.notes...)
	}
	return nil
}
