package payloads

// 线格式回归：这些用例原在 src/protocol/payloads_test.go（TestAuxPayloadsRoundTrip 的
// remember / embed 四例）与 src/protocol/shared_test.go（共享会话目录三例）里。
// 类型迁到本包后随类型一起搬来，断言与原用例一致，不减弱。

import (
	"reflect"
	"testing"

	"github.com/NouSart/sump/protocol"
)

func TestPayloadsRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		in   any
		out  any
	}{
		{"remember", RememberPayload{Kind: "偏好", Content: "爱吃苹果", Priority: 1, ConversationID: "c1"}, &RememberPayload{}},
		{"rememberResult", RememberResult{ID: 7, Created: true}, &RememberResult{}},
		{"embed", EmbedPayload{Texts: []string{"苹果", "爱吃苹果"}, Query: true}, &EmbedPayload{}},
		{"embedResult", EmbedResult{Vectors: [][]float64{{0.5, 0.5}, {1, 0}}, Dim: 2, Model: "bge-small-zh-v1.5"}, &EmbedResult{}},
	}
	for _, tc := range cases {
		raw, err := protocol.EncodePayload(tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if err := protocol.DecodeRaw(raw, tc.out); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(tc.in, reflect.ValueOf(tc.out).Elem().Interface()) {
			t.Fatalf("%s 不符: %+v != %+v", tc.name, tc.in, tc.out)
		}
	}
}

func TestSharedSessionsPayloadDefaults(t *testing.T) {
	// 全部字段可选：模型经常只给一个 query。
	raw, err := protocol.EncodePayload(SharedSessionsPayload{Query: "embedding"})
	if err != nil {
		t.Fatal(err)
	}
	var out SharedSessionsPayload
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Query != "embedding" || out.Limit != 0 || out.Exclude != "" {
		t.Fatalf("可选字段往返不符: %+v", out)
	}
}

func TestSharedSessionsResultRoundTrip(t *testing.T) {
	in := SharedSessionsResult{Sessions: []SharedSessionView{{
		SessionID: "web:x", Entry: "门户", Title: "配色调整",
		UpdatedAt: "2026-11-01T10:00:00Z",
		Tasks: []SharedTaskView{{
			Title: "改主题", Goal: "跟随本地时间", Outcome: "没定稿",
			Capabilities: []string{"shell"}, CreatedAt: "2026-11-01T09:00:00Z",
		}},
	}}}
	raw, err := protocol.EncodePayload(in)
	if err != nil {
		t.Fatal(err)
	}
	var out SharedSessionsResult
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Sessions) != 1 || out.Sessions[0].Title != "配色调整" {
		t.Fatalf("会话往返不符: %+v", out)
	}
	if len(out.Sessions[0].Tasks) != 1 || out.Sessions[0].Tasks[0].Goal != "跟随本地时间" {
		t.Fatalf("任务往返不符: %+v", out.Sessions[0].Tasks)
	}
}

func TestSharedForgetPayloadRoundTrip(t *testing.T) {
	raw, err := protocol.EncodePayload(SharedForgetPayload{TaskID: "task-1"})
	if err != nil {
		t.Fatal(err)
	}
	var out SharedForgetPayload
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.TaskID != "task-1" || out.SessionID != "" {
		t.Fatalf("往返不符: %+v", out)
	}
	// 空载荷必须能被安全解出来（删除动作的两个 id 都是可选的）。
	if err := protocol.DecodeRaw(nil, &out); err != nil {
		t.Fatalf("空载荷不该报错: %v", err)
	}
}
