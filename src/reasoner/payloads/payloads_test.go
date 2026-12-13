package payloads

// 线载荷的编解码保真：这些类型已从 protocol 迁回 reasoner，丢失字段 / 改坏标签在本包内先抓。
// 断言口径与原协议包保持一致：编码后再解码，结构体必须与原文完全相等。

import (
	"reflect"
	"testing"

	"github.com/NouSart/sump/protocol"
)

func TestReasonerPayloadsRoundTrip(t *testing.T) {
	cases := []struct {
		name  string
		value any
	}{
		{
			name: "A2AClaimResult",
			value: A2AClaimResult{Message: protocol.A2AMessage{
				ID: "m1", WorkID: "w1", Body: "hi",
				From: protocol.ActorRef{Kind: "agent", ID: "A"},
			}},
		},
		{
			name: "ProgressPayload",
			value: ProgressPayload{
				ConversationID: "c1", TaskID: "t1", Seq: 7, Kind: "tool_result",
				Content: "输出", Meta: `{"tool":"shell"}`, At: "2026-12-11T00:00:00Z",
			},
		},
		{
			name:  "RetryPayload",
			value: RetryPayload{ConversationID: "c1"},
		},
		{
			name:  "RetryResult",
			value: RetryResult{Retried: true, ConversationID: "c1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := protocol.EncodePayload(tc.value)
			if err != nil {
				t.Fatalf("编码失败: %v", err)
			}
			got := reflect.New(reflect.TypeOf(tc.value))
			if err := protocol.DecodeRaw(raw, got.Interface()); err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if !reflect.DeepEqual(tc.value, got.Elem().Interface()) {
				t.Fatalf("编解码后不一致:\n原值: %+v\n结果: %+v", tc.value, got.Elem().Interface())
			}
		})
	}
}
