package tests

// 入口硬门：任务还没开起来的时候（session 不在名册 / 记账失败 / 拿不到上下文基座），
// reasoner 必须同时做两件事——
//   - ① 立刻向入口方回明确错误：不静默停住，也不自动重试；
//   - ② 用 deliver 把「本轮没能开始」直达结果归属方（boss）：否则门户只拿到一条错误回执，
//     结果归属方永远等不到任何消息，用户看到的是"没有交付"却不知道为什么。
//
// 评测 `nodep`（testing/evals/dataset/nodep.jsonl：delivered=false + failure_notified=true）
// 钉的正是 ②。这里覆盖三处失败点，且都以「任务未开启、没有黑板状态」为前提：
// 全程没有 LLM 调用，boss 收到的唯一一条是失败说明（不是答复）。

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/server"
)

// failNoticeMarker 是评测器认「这是失败通知，不是交付」的口径
// （testing/evals/runner 的 isFailureNotice：本轮推理失败 / [交付失败]）。
// 通知文案必须带上它，否则一次失败会被记成"成功交付"——那正是掩耳盗铃。
const failNoticeMarker = "本轮推理失败"

// countingLLM 只数调用次数：入口失败时一次都不该被调（没有上下文就不开轮）。
type countingLLM struct{ calls atomic.Int64 }

func (c *countingLLM) Chat(context.Context, llm.ChatRequest) (llm.ChatResult, error) {
	c.calls.Add(1)
	return llm.ChatResult{}, errors.New("入口失败时不该调用 LLM")
}

// TestEntryFailureNotifiesBoss 逐条覆盖入口的三处失败点。
func TestEntryFailureNotifiesBoss(t *testing.T) {
	cases := []struct {
		name        string
		withSession bool              // false = session 不在名册（与评测 nodep 同一种缺席）
		inject      func(*stubMemory) // session 在名册但调用报错
		wantReply   string            // 入口拿到的错误里必须出现什么
		wantCause   string            // 给 boss 的通知里必须带上的原因片段
	}{
		{
			name:        "session 不在名册",
			withSession: false,
			wantReply:   "session work_open 失败",
			wantCause:   "未知目标服务: session",
		},
		{
			name:        "记录用户消息失败",
			withSession: true,
			inject:      func(m *stubMemory) { m.setStoreError("disk full") },
			wantReply:   "记录用户消息失败",
			wantCause:   "disk full",
		},
		{
			name:        "store 没回 item_id",
			withSession: true,
			inject:      func(m *stubMemory) { m.setStoreNoItem(true) },
			wantReply:   "store 未返回 item_id",
			wantCause:   "store 未返回 item_id",
		},
		{
			name:        "拿不到上下文基座",
			withSession: true,
			inject:      func(m *stubMemory) { m.setContextError("db locked") },
			wantReply:   "session context_base 失败",
			wantCause:   "db locked",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := startStubCenter(t)
			boss := startStubBoss(t, sc)
			if c.withSession {
				mem := startStubMemorySessionOnly(t, sc)
				if c.inject != nil {
					c.inject(mem)
				}
			}
			fake := &countingLLM{}
			s := server.New(server.Config{
				Name:              "reasoner",
				Listen:            "127.0.0.1:0",
				Center:            sc.URL(),
				HeartbeatInterval: 100 * time.Millisecond,
				Session:           "session",
				LLM:               fake,
			}, log.New(io.Discard, "", 0))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			t.Cleanup(cancel)
			if err := s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Shutdown)

			// 入口方是 stub-boss（SPv2 没有 boss 字段：from 就是结果归属方）。
			callCtx, callCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer callCancel()
			rp := callFrom(t, dialReasoner(t, s), "stub-boss", "w-entry-fail", "message",
				protocol.MessagePayload{
					Text:         "记住：我喜欢乌龙茶。",
					Conversation: "conv-entry-fail",
					Sender:       &protocol.Sender{Channel: "private", Owner: true},
				}, callCtx)

			// ① 入口立刻明确失败（不是受理，也不是静默停住）。
			if rp.OK {
				t.Fatalf("session 不可用时入口应明确失败，实际受理: %+v", rp)
			}
			if !strings.Contains(rp.Error, c.wantReply) {
				t.Fatalf("入口错误应说明失败点（含 %q），实际: %s", c.wantReply, rp.Error)
			}

			// ② 结果归属方收到一条失败说明。
			var notice protocol.DeliverPayload
			select {
			case notice = <-boss.delivered:
			case <-time.After(10 * time.Second):
				t.Fatal("超时：入口失败后 boss 没收到任何说明（用户只看到没有交付，不知道为什么）")
			}
			if !strings.Contains(notice.Text, "未能开始") {
				t.Fatalf("失败说明应写清「本轮未能开始」，实际: %q", notice.Text)
			}
			if !strings.Contains(notice.Text, c.wantCause) {
				t.Fatalf("失败说明应带上原因（含 %q），实际: %q", c.wantCause, notice.Text)
			}
			if !strings.Contains(notice.Text, failNoticeMarker) {
				t.Fatalf("失败说明必须能被评测器认成失败通知（含 %q），实际: %q", failNoticeMarker, notice.Text)
			}
			if notice.ConversationID != "conv-entry-fail" {
				t.Fatalf("失败说明应带会话号，实际: %+v", notice)
			}

			// 「没有交付」：这条失败说明之外，boss 不该再收到任何东西。
			select {
			case extra := <-boss.delivered:
				t.Fatalf("入口失败时不该有别的交付，实际又收到: %q", extra.Text)
			case <-time.After(200 * time.Millisecond):
			}

			// 没有上下文就不开轮：一次 LLM 调用都不该发生。
			if got := fake.calls.Load(); got != 0 {
				t.Fatalf("入口失败时不该调用 LLM，实际调用 %d 次", got)
			}
		})
	}
}
