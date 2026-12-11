package experience

// 名片 Schema ↔ 载荷结构体一致性测试（schemacheck 门禁）。
//
// 每个对外 method 的 Input Schema 必须覆盖实际解码的 payload 结构体字段，
// Output Schema 必须覆盖实际编码的 result 结构体字段。
//
// R5（取自生产声明）：TestExperienceProdSchemasMatchPayloads 启动真进程、从 hello
// 卡取出生产注册的 method Schema 做比对——而不是测试里另抄一份 Schema。
// 其余测试保留为辅助快检（不启动服务、从 method 声明函数取 Schema）。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/memory/experience/payloads"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
)

// ---------- R5 生产声明一致性 ----------

// TestExperienceProdSchemasMatchPayloads 验证：生产注册的 method Schema 与 handler
// 实际解码/编码的结构体一致。启动真进程、从 hello 卡取 Schema，不复刻第二份。
func TestExperienceProdSchemasMatchPayloads(t *testing.T) {
	srv, _ := startExperience(t, Config{})
	c := dial(t, srv.WsURL())

	f, err := spv2.NewCall("trace", spv2.ServiceRef("test"), spv2.ServiceRef("experience"), "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		t.Fatalf("hello 失败: %v", err)
	}
	var hello spv2.HelloResponse
	if err := protocol.DecodeRaw(resp.Body, &hello); err != nil {
		t.Fatal(err)
	}

	methods := make(map[string]spv2.Method, len(hello.Card.Methods))
	for _, m := range hello.Card.Methods {
		methods[m.Name] = m
	}

	// 每个对外 method: Input 对 payload 结构体, Output 对 result 结构体。
	tests := []struct {
		name               string
		payload            any // handler 解码的目标结构体（nil = 豁免 Input 检查）
		result             any // handler 回执的结构体（nil = 豁免 Output 检查）
		inputExemptReason  string
		outputExemptReason string
	}{
		{name: "note", payload: protocol.NotePayload{}, result: protocol.NoteResult{}},
		{name: "dig", payload: payloads.DigPayload{}, result: payloads.DigResult{}},
		{name: "lineheads", payload: payloads.LineHeadsPayload{}, result: payloads.LineHeadsResult{}},
		{name: "remember", payload: payloads.RememberPayload{}, result: payloads.RememberResult{}},
		{name: "forget", payload: payloads.ForgetPayload{}, result: payloads.ForgetResult{}},
		{name: "shared_sessions", payload: payloads.SharedSessionsPayload{}, result: payloads.SharedSessionsResult{}},
		{name: "shared_forget", payload: payloads.SharedForgetPayload{}, result: payloads.SharedForgetResult{}},
		{name: "prune", payload: nil, inputExemptReason: "handler 忽略 body", result: payloads.PruneResult{}},
		{name: "consolidate", payload: nil, inputExemptReason: "handler 忽略 body", result: payloads.ConsolidateResult{}},
		{name: "publish_session", payload: protocol.PublishSessionPayload{}, outputExemptReason: "map[string]any"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, ok := methods[tc.name]
			if !ok {
				t.Fatalf("生产名片缺少 method %q", tc.name)
			}
			if tc.payload != nil {
				if m.Input == nil {
					t.Fatalf("%s 的 Input Schema 为 nil", tc.name)
				}
				if err := schemacheck.Check(tc.payload, m.Input); err != nil {
					t.Fatalf("%s.input 与 handler 解码的载荷不符: %v", tc.name, err)
				}
			} else if tc.inputExemptReason != "" {
				t.Logf("%s: Input 豁免（%s）", tc.name, tc.inputExemptReason)
			}
			if tc.result != nil {
				if m.Output == nil {
					t.Fatalf("%s 的 Output Schema 为 nil", tc.name)
				}
				if err := schemacheck.Check(tc.result, m.Output); err != nil {
					t.Fatalf("%s.output 与 handler 回执不符: %v", tc.name, err)
				}
			} else if tc.outputExemptReason != "" {
				t.Logf("%s: Output 豁免（%s）", tc.name, tc.outputExemptReason)
			}
		})
	}
}

// ---------- note ----------

func TestNoteSchemaMatchesPayload(t *testing.T) {
	m := noteMethod()
	if err := schemacheck.Check(protocol.NotePayload{}, m.Input); err != nil {
		t.Fatalf("note.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.NoteResult{}, m.Output); err != nil {
		t.Fatalf("note.output 与实际回执不符: %v", err)
	}
}

func noteMethod() expMethod {
	return expMethod{
		Name: "note",
		Input: objectSchema(map[string]any{
			"content":         stringSchema(),
			"conversation_id": stringSchema(),
			"task_id":         stringSchema(),
			"durability":      stringSchema(),
		}, "content"),
		Output: objectSchema(map[string]any{
			"id":        stringSchema(),
			"node_ids":  map[string]any{"type": "array", "items": stringSchema()},
			"duplicate": booleanSchema(),
			"skipped":   booleanSchema(),
		}, "id"),
	}
}

// ---------- dig ----------

func TestDigSchemaMatchesPayload(t *testing.T) {
	m := digMethod()
	if err := schemacheck.Check(payloads.DigPayload{}, m.Input); err != nil {
		t.Fatalf("dig.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.DigResult{}, m.Output); err != nil {
		t.Fatalf("dig.output 与实际回执不符: %v", err)
	}
}

func digMethod() expMethod {
	return expMethod{
		Name: "dig",
		Input: objectSchema(map[string]any{
			"entry_id": stringSchema(),
			"node_id":  stringSchema(),
			"limit":    integerSchema(),
		}),
		Output: objectSchema(map[string]any{
			"entry_id": stringSchema(),
			"node_id":  stringSchema(),
			"content":  stringSchema(),
			"task_id":  stringSchema(),
			"notes":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"total":    integerSchema(),
		}, "content", "notes", "total"),
	}
}

// ---------- lineheads ----------

func TestLineHeadsSchemaMatchesPayload(t *testing.T) {
	m := lineheadsMethod()
	if err := schemacheck.Check(payloads.LineHeadsPayload{}, m.Input); err != nil {
		t.Fatalf("lineheads.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.LineHeadsResult{}, m.Output); err != nil {
		t.Fatalf("lineheads.output 与实际回执不符: %v", err)
	}
}

func lineheadsMethod() expMethod {
	return expMethod{
		Name: "lineheads",
		Input: objectSchema(map[string]any{
			"query": stringSchema(),
			"limit": integerSchema(),
		}),
		Output: objectSchema(map[string]any{
			"heads": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "heads"),
	}
}

// ---------- prune ----------

func TestPruneSchemaMatchesPayload(t *testing.T) {
	m := pruneMethod()
	// prune 没有 payload 结构体：handler 读 `_ []byte`（忽略 body）。
	// Input Schema 为 {}（空对象），豁免 Input 检查。
	if err := schemacheck.Check(payloads.PruneResult{}, m.Output); err != nil {
		t.Fatalf("prune.output 与实际回执不符: %v", err)
	}
}

func pruneMethod() expMethod {
	return expMethod{
		Name:  "prune",
		Input: objectSchema(nil),
		Output: objectSchema(map[string]any{
			"entries": integerSchema(),
			"links":   integerSchema(),
		}, "entries", "links"),
	}
}

// ---------- remember ----------

func TestRememberSchemaMatchesPayload(t *testing.T) {
	m := rememberMethod()
	if err := schemacheck.Check(payloads.RememberPayload{}, m.Input); err != nil {
		t.Fatalf("remember.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.RememberResult{}, m.Output); err != nil {
		t.Fatalf("remember.output 与实际回执不符: %v", err)
	}
}

func rememberMethod() expMethod {
	return expMethod{
		Name: "remember",
		Input: objectSchema(map[string]any{
			"kind":            stringSchema(),
			"content":         stringSchema(),
			"priority":        integerSchema(),
			"salience":        map[string]any{"type": "number"},
			"conversation_id": stringSchema(),
		}, "kind", "content"),
		Output: objectSchema(map[string]any{
			"id":      integerSchema(),
			"created": booleanSchema(),
		}, "id", "created"),
	}
}

// ---------- forget ----------

func TestForgetSchemaMatchesPayload(t *testing.T) {
	m := forgetMethod()
	if err := schemacheck.Check(payloads.ForgetPayload{}, m.Input); err != nil {
		t.Fatalf("forget.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.ForgetResult{}, m.Output); err != nil {
		t.Fatalf("forget.output 与实际回执不符: %v", err)
	}
}

func forgetMethod() expMethod {
	return expMethod{
		Name: "forget",
		Input: objectSchema(map[string]any{
			"id": integerSchema(),
		}, "id"),
		Output: objectSchema(map[string]any{
			"id": integerSchema(),
		}, "id"),
	}
}

// ---------- consolidate ----------

func TestConsolidateSchemaMatchesPayload(t *testing.T) {
	m := consolidateMethod()
	// consolidate 没有 payload 结构体：handler 忽略 body（decode 由 shared 实现内部完成）。
	// Input Schema 为 {}（空对象），豁免 Input 检查。
	if err := schemacheck.Check(payloads.ConsolidateResult{}, m.Output); err != nil {
		t.Fatalf("consolidate.output 与实际回执不符: %v", err)
	}
}

func consolidateMethod() expMethod {
	return expMethod{
		Name:  "consolidate",
		Input: objectSchema(nil),
		Output: objectSchema(map[string]any{
			"processed":     integerSchema(),
			"archived":      integerSchema(),
			"skipped":       integerSchema(),
			"failed":        integerSchema(),
			"memnet_failed": integerSchema(),
			"conflicts":     integerSchema(),
			"superseded":    integerSchema(),
			"unresolved":    integerSchema(),
		}, "processed", "archived", "skipped", "failed"),
	}
}

// ---------- publish_session ----------

func TestPublishSessionSchemaMatchesPayload(t *testing.T) {
	m := publishSessionMethod()
	if err := schemacheck.Check(protocol.PublishSessionPayload{}, m.Input); err != nil {
		t.Fatalf("publish_session.input 与实际载荷不符: %v", err)
	}
	// publishSession 返回 map[string]any（非固定结构体），豁免 Output 检查。
}

func publishSessionMethod() expMethod {
	return expMethod{
		Name: "publish_session",
		Input: objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"task_id":         stringSchema(),
			"title":           stringSchema(),
			"goal":            stringSchema(),
			"outcome":         stringSchema(),
			"capabilities":    stringArraySchema(),
			"private":         booleanSchema(),
		}),
		Output: objectSchema(nil),
	}
}

// ---------- shared_sessions ----------

func TestSharedSessionsSchemaMatchesPayload(t *testing.T) {
	m := sharedSessionsMethod()
	if err := schemacheck.Check(payloads.SharedSessionsPayload{}, m.Input); err != nil {
		t.Fatalf("shared_sessions.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.SharedSessionsResult{}, m.Output); err != nil {
		t.Fatalf("shared_sessions.output 与实际回执不符: %v", err)
	}
}

func sharedSessionsMethod() expMethod {
	return expMethod{
		Name: "shared_sessions",
		Input: objectSchema(map[string]any{
			"limit":   integerSchema(),
			"exclude": stringSchema(),
			"query":   stringSchema(),
		}),
		Output: objectSchema(map[string]any{
			"sessions": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "sessions"),
	}
}

// ---------- shared_forget ----------

func TestSharedForgetSchemaMatchesPayload(t *testing.T) {
	m := sharedForgetMethod()
	if err := schemacheck.Check(payloads.SharedForgetPayload{}, m.Input); err != nil {
		t.Fatalf("shared_forget.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.SharedForgetResult{}, m.Output); err != nil {
		t.Fatalf("shared_forget.output 与实际回执不符: %v", err)
	}
}

func sharedForgetMethod() expMethod {
	return expMethod{
		Name: "shared_forget",
		Input: objectSchema(map[string]any{
			"session_id": stringSchema(),
			"task_id":    stringSchema(),
		}),
		Output: objectSchema(map[string]any{
			"sessions": integerSchema(),
			"tasks":    integerSchema(),
		}, "sessions", "tasks"),
	}
}

// ---------- expMethod 小帮手 ----------

// expMethod 是测试用的简化 method 声明（只带 Input/Output Schema）。
type expMethod struct {
	Name   string
	Input  map[string]any
	Output map[string]any
}
