package server

// 同包证据：A2A 的 post 接线（用测试注入点，不依赖网络）。
// M2 S2-3：claim/ack 已移交 session 的 step_open（ClaimA2AForStep），
// claimA2AMessages 与 startTask 的「开任务时注入队列」已删除——等价行为由
// session 的 step_a2a_test.go 与 tests/a2a_loop_test.go 的真链路用例覆盖。

import (
	"context"
	"io"
	"log"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func TestA2APostHook(t *testing.T) {
	s := New(Config{Name: "reasoner"}, log.New(io.Discard, "", 0))
	postedWork, postedText := "", ""
	s.a2a = &a2aHooks{
		post: func(_ context.Context, work, text, trace string) (int64, error) {
			postedWork, postedText = work, text
			return 0, nil
		},
	}
	if _, err := s.postA2AMessage(context.Background(), "w1", "hi", "t1", ""); err != nil {
		t.Fatal(err)
	}
	if postedWork != "w1" || postedText != "hi" {
		t.Fatalf("post 参数不符: %q %q", postedWork, postedText)
	}
}

// message 的 agent 路径：带目标 work 时必须入队并回 queued，不能假装已注入。
func TestMessageAgentWithTargetWorkQueues(t *testing.T) {
	s := New(Config{Name: "reasoner"}, log.New(io.Discard, "", 0))
	posted := ""
	s.a2a = &a2aHooks{post: func(_ context.Context, work, text, trace string) (int64, error) {
		posted = work + "|" + text
		return 0, nil
	}}
	raw, err := protocol.EncodePayload(protocol.MessagePayload{Text: "进展？", Work: "w-target"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.message(context.Background(), spv2.AgentRef("A"), "A", "", "w-src", raw)
	if err != nil {
		t.Fatalf("agent message 入队失败: %v", err)
	}
	got, _ := out.(map[string]any)
	if got["queued"] != true {
		t.Fatalf("回执应标 queued: %+v", out)
	}
	if posted != "w-target|进展？" {
		t.Fatalf("post 参数不符: %q", posted)
	}
}
