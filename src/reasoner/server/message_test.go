package server

// message 的来源判定（第四步 B4）：只看连接身份与账本事实——human / service 必须是
// 这条链路的入口（work.entry），agent 走 A2A 入队；帧里自带的 authority 不参与判定。
// M2 S2-2 起 agent 消息走 A2A 入队+唤醒；「终态 work 拒绝入队」由 session 侧账本闸门承担。

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func msgServerForTest() *Server {
	return New(Config{Name: "reasoner"}, log.New(io.Discard, "", 0))
}

// TestEntrySenderAuthorized 钉住「发送方是这条链路的入口」这一账本事实的判定：
// 未登记 work（首次消息）不否决；已登记则必须与 work.entry 精确相等；匿名一律拒绝。
func TestEntrySenderAuthorized(t *testing.T) {
	if err := entrySenderAuthorized(false, "", "frontend"); err != nil {
		t.Fatalf("未登记 work 的首次消息应放行（work_open 会把调用方登记成入口）: %v", err)
	}
	if err := entrySenderAuthorized(true, "frontend", "frontend"); err != nil {
		t.Fatalf("入口身份应放行: %v", err)
	}
	if err := entrySenderAuthorized(true, "frontend", "qq"); err == nil {
		t.Fatal("别的入口（entry 不符）必须拒绝")
	}
	// 红队：自称 owner / runtime 不带来权限——判定只看身份，身份不符就是拒绝。
	if err := entrySenderAuthorized(true, "frontend", "intruder"); err == nil {
		t.Fatal("非入口身份一律拒绝（自称 owner/runtime 也不认）")
	}
	if err := entrySenderAuthorized(true, "frontend", "  "); err == nil {
		t.Fatal("匿名必须拒绝")
	}
	if err := entrySenderAuthorized(false, "", ""); err == nil {
		t.Fatal("匿名即使 work 未登记也必须拒绝")
	}
}

func TestMessageAuthorityMatrix(t *testing.T) {
	s := msgServerForTest()
	raw, err := protocol.EncodePayload(protocol.MessagePayload{Text: "hi", Conversation: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		from  spv2.Ref
		ident string
		want  string
	}{
		{"匿名身份", spv2.Ref{Kind: "human", ID: "owner"}, "", "身份为空"},
		{"service 不能发 message", spv2.ServiceRef("x"), "x", "sender"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.message(context.Background(), tc.from, tc.ident, "", "w1", raw)
			if err == nil {
				t.Fatal("应被拒绝")
			}
			var pe *permissionError
			if !errors.As(err, &pe) {
				t.Fatalf("应 permissionError，得到 %T %v", err, err)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息应含 %q: %v", tc.want, err)
			}
		})
	}
	// agent 分支不因 authority 变成人类消息：带 runtime 的 agent 仍走 A2A 入队
	// （这里没有 session，入队如实失败——不会退化成「代人类发言」）。
	_, err = s.message(context.Background(), spv2.AgentRef("a").WithAuthority(spv2.AuthorityRuntime), "a", "", "w1", raw)
	if err == nil || !strings.Contains(err.Error(), "A2A") {
		t.Fatalf("agent 消息应走 A2A 入队路径，实际: %v", err)
	}
}

// human / service 身份在会话服务不可用时也必须是显式失败（不静默、不假受理）：
// 账本读不到时交给 work_open 路径，由它当场失败并按入口失败口径通知结果归属方。
func TestHumanMessageFailsLoudlyWithoutSession(t *testing.T) {
	s := msgServerForTest()
	raw, err := protocol.EncodePayload(protocol.MessagePayload{Text: "hi", Conversation: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.message(context.Background(), spv2.Ref{Kind: "human", ID: "owner"}, "owner", "", "w1", raw)
	if err == nil {
		t.Fatal("读不到账本 / 登记不了 work 时必须显式失败（不能返回假 accepted）")
	}
	if !strings.Contains(err.Error(), "work_open") && !strings.Contains(err.Error(), "会话服务不可用") {
		t.Fatalf("错误应指明失败点（work_open / 会话服务），实际: %v", err)
	}
}

// 入口 service + sender 必须真的进人类主链（没有 session 时失败，不能假受理）。
func TestServiceMessageWithSenderEntersHumanChain(t *testing.T) {
	s := msgServerForTest()
	raw, err := protocol.EncodePayload(protocol.MessagePayload{
		Text: "hi", Conversation: "c1",
		Sender: &protocol.Sender{Channel: "private", Owner: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.message(context.Background(), spv2.ServiceRef("entry"), "entry", "", "w1", raw); err == nil {
		t.Fatal("没有 session 时人类主链应失败（不能返回假 accepted）")
	}
}
