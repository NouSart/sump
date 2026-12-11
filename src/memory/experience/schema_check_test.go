package experience

// 名片 Schema ↔ 载荷结构体一致性测试（schemacheck 门禁）。
//
// 每个对外 method 的 Input Schema 必须覆盖实际解码的 payload 结构体字段，
// Output Schema 必须覆盖实际编码的 result 结构体字段。
// 测试从 method 声明函数直接取 Schema，不依赖启动服务。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
)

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
	if err := schemacheck.Check(protocol.DigPayload{}, m.Input); err != nil {
		t.Fatalf("dig.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.DigResult{}, m.Output); err != nil {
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
	if err := schemacheck.Check(protocol.LineHeadsPayload{}, m.Input); err != nil {
		t.Fatalf("lineheads.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.LineHeadsResult{}, m.Output); err != nil {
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
	if err := schemacheck.Check(protocol.PruneResult{}, m.Output); err != nil {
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
	if err := schemacheck.Check(protocol.RememberPayload{}, m.Input); err != nil {
		t.Fatalf("remember.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.RememberResult{}, m.Output); err != nil {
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
	if err := schemacheck.Check(protocol.ForgetPayload{}, m.Input); err != nil {
		t.Fatalf("forget.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.ForgetResult{}, m.Output); err != nil {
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
	if err := schemacheck.Check(protocol.ConsolidateResult{}, m.Output); err != nil {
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
	if err := schemacheck.Check(protocol.SharedSessionsPayload{}, m.Input); err != nil {
		t.Fatalf("shared_sessions.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.SharedSessionsResult{}, m.Output); err != nil {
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
	if err := schemacheck.Check(protocol.SharedForgetPayload{}, m.Input); err != nil {
		t.Fatalf("shared_forget.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.SharedForgetResult{}, m.Output); err != nil {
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
