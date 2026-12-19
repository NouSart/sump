package session

// 名片 Schema ↔ 载荷结构体一致性测试（schemacheck 门禁）。
//
// 每个对外 method 的 Input Schema 必须覆盖实际解码的 payload 结构体字段，
// Output Schema 必须覆盖实际编码的 result 结构体字段。
//
// R5（取自生产声明）：TestSessionProdSchemasMatchPayloads 启动真进程、从 hello
// 卡取出生产注册的 method Schema 做比对——而不是测试里另抄一份 Schema。
// 其余测试保留为辅助快检（不启动服务、从 method 声明函数取 Schema）。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/spv2"
)

// ---------- R5 生产声明一致性 ----------

// TestSessionProdSchemasMatchPayloads 验证：生产注册的 method Schema 与 handler
// 实际解码/编码的结构体一致。启动真进程、从 hello 卡取 Schema，不复刻第二份。
func TestSessionProdSchemasMatchPayloads(t *testing.T) {
	srv, _ := startService(t)
	c := dial(t, srv.WsURL())

	// strict 下 hello 是握手帧：客户端用 c.Hello 完成（带签名）并拿回服务卡；
	// 不能再手搓一条 method=hello、body 为 nil 的 call（那在严格模式里会被当成缺 auth 的握手）。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	card, err := c.Hello(ctx, spv2.ServiceRef("test"), spv2.ServiceRef("session"))
	if err != nil {
		t.Fatalf("hello 失败: %v", err)
	}

	methods := make(map[string]spv2.Method, len(card.Methods))
	for _, m := range card.Methods {
		methods[m.Name] = m
	}

	// 每个对外 method: Input 对 payload 结构体, Output 对 result 结构体。
	tests := []struct {
		name               string
		payload            any
		result             any
		inputExemptReason  string
		outputExemptReason string
	}{
		{name: "store", payload: protocol.StorePayload{}, outputExemptReason: "map[string]any"},
		{name: "history", payload: payloads.HistoryPayload{}, result: payloads.HistoryResult{}},
		{name: "conversation_list", payload: payloads.ConversationListPayload{}, result: payloads.ConversationListResult{}},
		{name: "conversation_rename", payload: payloads.ConversationRenamePayload{}, result: payloads.ConversationResult{}},
		{name: "conversation_open", payload: protocol.ConversationOpenPayload{}, result: payloads.ConversationResult{}},
		{name: "conversation_archive", payload: payloads.ConversationArchivePayload{}, result: payloads.ConversationResult{}},
		{name: "task_current", payload: payloads.TaskCurrentPayload{}, result: payloads.TaskResult{}},
		{name: "task_open", payload: payloads.TaskOpenPayload{}, result: payloads.TaskResult{}},
		{name: "task_finish", payload: protocol.TaskFinishPayload{}, result: payloads.TaskResult{}},
		{name: "task_rename", payload: protocol.TaskRenamePayload{}, result: payloads.TaskResult{}},
		{name: "task_resume", payload: payloads.TaskResumePayload{}, result: payloads.TaskResumeResult{}},
		{name: "task_list", payload: payloads.TaskListPayload{}, result: payloads.TaskListResult{}},
		{name: "work_open", payload: protocol.WorkOpenPayload{}, result: protocol.WorkOpenResult{}},
		{name: "trigger_complete", payload: protocol.TriggerCompletePayload{}, result: protocol.TriggerCompleteResult{}},
		{name: "transcript", payload: protocol.TranscriptPayload{}, result: protocol.TranscriptResult{}},
		{name: "call_open", payload: protocol.CallOpenPayload{}, result: protocol.CallOpenResult{}},
		{name: "call_control", payload: protocol.CallControlPayload{}, result: protocol.CallControlResult{}},
		{name: "call_status", payload: protocol.CallStatusPayload{}, result: protocol.CallStatusResult{}},
		{name: "resident_list", payload: residentListRequest{}, result: protocol.ResidentListResult{}},
		{name: "report_result", payload: protocol.AsyncResultPayload{}, result: reportResultReceipt{}},
		// 第三步 M2 S1a 经确认的新增：单步认领与提交。
		{name: "step_open", payload: protocol.StepOpenRequest{}, result: protocol.StepOpenResponse{}},
		{name: "step_commit", payload: protocol.StepCommitRequest{}, result: protocol.StepCommitResponse{}},
		// 第三步 M2 S1b 经确认的新增：唤醒（触发持久化 + 尽力通知）。
		{name: "wake", payload: protocol.WakePayload{}, result: protocol.WakeResult{}},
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
			if tc.result != nil && tc.outputExemptReason == "" {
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

// ---------- store ----------

func TestStoreSchemaMatchesPayload(t *testing.T) {
	m := storeMethod()
	if err := schemacheck.Check(protocol.StorePayload{}, m.Input); err != nil {
		t.Fatalf("store.input 与实际载荷不符: %v", err)
	}
	// store 的 Output 是 map[string]any（通过 call.Reply 直接回），不是固定结构体。
	// 但 Schema 中声明了 item_id/seq/deduped，豁免结构体检查。
}

// storeMethod 返回 native.go 中 store 的 method 声明（供测试与一致性检查）。
func storeMethod() spv2Method {
	return spv2Method{
		Name: "store",
		Input: objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"work":            stringSchema(),
			"boss":            stringSchema(),
			"role":            stringSchema(),
			"content":         stringSchema(),
			"kind":            stringSchema(),
			"meta":            stringSchema(),
			"seq":             integerSchema(),
			"task_id":         stringSchema(),
			"task_name":       stringSchema(),
			"client_item_id":  stringSchema(),
			"visibility":      stringSchema(),
			"wake":            booleanSchema(),
			"report": objectSchema(map[string]any{
				"source_service": stringSchema(),
				"report_id":      stringSchema(),
				"report_seq":     integerSchema(),
				"call_id":        stringSchema(),
				"phase":          stringSchema(),
				"final":          booleanSchema(),
				"data":           map[string]any{"type": "object"},
				"remote_item_id": stringSchema(),
			}, "source_service", "report_id", "report_seq", "call_id"),
			"report_sig": objectSchema(map[string]any{
				"sig_alg":       stringSchema(),
				"signer_key_fp": stringSchema(),
				"sig":           map[string]any{},
			}),
		}, "work"),
		Output: objectSchema(map[string]any{
			"item_id": stringSchema(),
			"seq":     integerSchema(),
			"deduped": booleanSchema(),
		}, "item_id", "seq", "deduped"),
	}
}

// ---------- history ----------

func TestHistorySchemaMatchesPayload(t *testing.T) {
	m := historyMethod()
	if err := schemacheck.Check(payloads.HistoryPayload{}, m.Input); err != nil {
		t.Fatalf("history.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.HistoryResult{}, m.Output); err != nil {
		t.Fatalf("history.output 与实际回执不符: %v", err)
	}
}

func historyMethod() spv2Method {
	return spv2Method{
		Name: "history",
		Input: objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"limit":           integerSchema(),
			"after_seq":       integerSchema(),
			"task_id":         stringSchema(),
			"all_tasks":       booleanSchema(),
		}),
		Output: objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"messages":        map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "conversation_id", "messages"),
	}
}

// ---------- conversation_list ----------

func TestConversationListSchemaMatchesPayload(t *testing.T) {
	m := conversationListMethod()
	if err := schemacheck.Check(payloads.ConversationListPayload{}, m.Input); err != nil {
		t.Fatalf("conversation_list.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.ConversationListResult{}, m.Output); err != nil {
		t.Fatalf("conversation_list.output 与实际回执不符: %v", err)
	}
}

func conversationListMethod() spv2Method {
	return spv2Method{
		Name: "conversation_list",
		Input: objectSchema(map[string]any{
			"limit":            integerSchema(),
			"include_archived": booleanSchema(),
		}),
		Output: objectSchema(map[string]any{
			"conversations": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "conversations"),
	}
}

// ---------- conversation_rename ----------

func TestConversationRenameSchemaMatchesPayload(t *testing.T) {
	m := conversationRenameMethod()
	if err := schemacheck.Check(payloads.ConversationRenamePayload{}, m.Input); err != nil {
		t.Fatalf("conversation_rename.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.ConversationResult{}, m.Output); err != nil {
		t.Fatalf("conversation_rename.output 与实际回执不符: %v", err)
	}
}

func conversationRenameMethod() spv2Method {
	return spv2Method{
		Name: "conversation_rename",
		Input: objectSchema(map[string]any{
			"id":    stringSchema(),
			"title": stringSchema(),
		}, "id"),
		Output: objectSchema(map[string]any{
			"conversation": map[string]any{"type": "object"},
		}, "conversation"),
	}
}

// ---------- conversation_open ----------

func TestConversationOpenSchemaMatchesPayload(t *testing.T) {
	m := conversationOpenMethod()
	if err := schemacheck.Check(protocol.ConversationOpenPayload{}, m.Input); err != nil {
		t.Fatalf("conversation_open.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.ConversationResult{}, m.Output); err != nil {
		t.Fatalf("conversation_open.output 与实际回执不符: %v", err)
	}
}

func conversationOpenMethod() spv2Method {
	return spv2Method{
		Name: "conversation_open",
		Input: objectSchema(map[string]any{
			"id":    stringSchema(),
			"title": stringSchema(),
			"entry": stringSchema(),
		}, "id"),
		Output: objectSchema(map[string]any{
			"conversation": map[string]any{"type": "object"},
		}, "conversation"),
	}
}

// ---------- conversation_archive ----------

func TestConversationArchiveSchemaMatchesPayload(t *testing.T) {
	m := conversationArchiveMethod()
	if err := schemacheck.Check(payloads.ConversationArchivePayload{}, m.Input); err != nil {
		t.Fatalf("conversation_archive.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.ConversationResult{}, m.Output); err != nil {
		t.Fatalf("conversation_archive.output 与实际回执不符: %v", err)
	}
}

func conversationArchiveMethod() spv2Method {
	return spv2Method{
		Name: "conversation_archive",
		Input: objectSchema(map[string]any{
			"id":       stringSchema(),
			"archived": booleanSchema(),
		}, "id"),
		Output: objectSchema(map[string]any{
			"conversation": map[string]any{"type": "object"},
		}, "conversation"),
	}
}

// ---------- task_current ----------

func TestTaskCurrentSchemaMatchesPayload(t *testing.T) {
	m := taskCurrentMethod()
	if err := schemacheck.Check(payloads.TaskCurrentPayload{}, m.Input); err != nil {
		t.Fatalf("task_current.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.TaskResult{}, m.Output); err != nil {
		t.Fatalf("task_current.output 与实际回执不符: %v", err)
	}
}

func taskCurrentMethod() spv2Method {
	return spv2Method{
		Name: "task_current",
		Input: objectSchema(map[string]any{
			"conversation_id": stringSchema(),
		}),
		Output: objectSchema(map[string]any{
			"task": map[string]any{"type": "object"},
		}),
	}
}

// ---------- task_open ----------

func TestTaskOpenSchemaMatchesPayload(t *testing.T) {
	m := taskOpenMethod()
	if err := schemacheck.Check(payloads.TaskOpenPayload{}, m.Input); err != nil {
		t.Fatalf("task_open.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.TaskResult{}, m.Output); err != nil {
		t.Fatalf("task_open.output 与实际回执不符: %v", err)
	}
}

func taskOpenMethod() spv2Method {
	return spv2Method{
		Name: "task_open",
		Input: objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"name":            stringSchema(),
		}),
		Output: objectSchema(map[string]any{
			"task": map[string]any{"type": "object"},
		}, "task"),
	}
}

// ---------- task_finish ----------

func TestTaskFinishSchemaMatchesPayload(t *testing.T) {
	m := taskFinishMethod()
	if err := schemacheck.Check(protocol.TaskFinishPayload{}, m.Input); err != nil {
		t.Fatalf("task_finish.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.TaskResult{}, m.Output); err != nil {
		t.Fatalf("task_finish.output 与实际回执不符: %v", err)
	}
}

func taskFinishMethod() spv2Method {
	return spv2Method{
		Name: "task_finish",
		Input: objectSchema(map[string]any{
			"task_id": stringSchema(),
			"name":    stringSchema(),
		}, "task_id"),
		Output: objectSchema(map[string]any{
			"task": map[string]any{"type": "object"},
		}, "task"),
	}
}

// ---------- task_resume ----------

func TestTaskResumeSchemaMatchesPayload(t *testing.T) {
	m := taskResumeMethod()
	if err := schemacheck.Check(payloads.TaskResumePayload{}, m.Input); err != nil {
		t.Fatalf("task_resume.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.TaskResumeResult{}, m.Output); err != nil {
		t.Fatalf("task_resume.output 与实际回执不符: %v", err)
	}
}

func taskResumeMethod() spv2Method {
	return spv2Method{
		Name: "task_resume",
		Input: objectSchema(map[string]any{
			"task_id": stringSchema(),
		}, "task_id"),
		Output: objectSchema(map[string]any{
			"task":     map[string]any{"type": "object"},
			"messages": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "task", "messages"),
	}
}

// ---------- task_rename ----------

func TestTaskRenameSchemaMatchesPayload(t *testing.T) {
	m := taskRenameMethod()
	if err := schemacheck.Check(protocol.TaskRenamePayload{}, m.Input); err != nil {
		t.Fatalf("task_rename.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.TaskResult{}, m.Output); err != nil {
		t.Fatalf("task_rename.output 与实际回执不符: %v", err)
	}
}

func taskRenameMethod() spv2Method {
	return spv2Method{
		Name: "task_rename",
		Input: objectSchema(map[string]any{
			"task_id": stringSchema(),
			"name":    stringSchema(),
		}, "task_id"),
		Output: objectSchema(map[string]any{
			"task": map[string]any{"type": "object"},
		}, "task"),
	}
}

// ---------- task_list ----------

func TestTaskListSchemaMatchesPayload(t *testing.T) {
	m := taskListMethod()
	if err := schemacheck.Check(payloads.TaskListPayload{}, m.Input); err != nil {
		t.Fatalf("task_list.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(payloads.TaskListResult{}, m.Output); err != nil {
		t.Fatalf("task_list.output 与实际回执不符: %v", err)
	}
}

func taskListMethod() spv2Method {
	return spv2Method{
		Name: "task_list",
		Input: objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"limit":           integerSchema(),
		}),
		Output: objectSchema(map[string]any{
			"tasks": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "tasks"),
	}
}

// ---------- context ----------

func TestContextBaseSchemaMatchesPayload(t *testing.T) {
	m := contextBaseMethodDecl()
	if err := schemacheck.Check(protocol.ContextRequest{}, m.Input); err != nil {
		t.Fatalf("context.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.ContextResponse{}, m.Output); err != nil {
		t.Fatalf("context.output 与实际回执不符: %v", err)
	}
}

// contextBaseMethodDecl 是 context 的 Schema 声明（独立成函数，避免与 contextBaseMethod 导出函数重名）。
func contextBaseMethodDecl() spv2Method {
	return spv2Method{
		Name: "context",
		Input: objectSchema(map[string]any{
			"work": stringSchema(),
			"trigger": objectSchema(map[string]any{
				"kind": stringSchema(),
				"item": stringSchema(),
			}, "kind", "item"),
			"schema": stringSchema(),
		}, "work", "trigger"),
		Output: objectSchema(map[string]any{
			"schema":        stringSchema(),
			"snapshot_id":   stringSchema(),
			"expires_at":    stringSchema(),
			"messages":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"task":          map[string]any{"type": "object"},
			"work":          map[string]any{"type": "object"},
			"degraded":      map[string]any{"type": "object"},
			"judgment":      map[string]any{"type": "object"},
			"warnings":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"assembled_at":  stringSchema(),
			"trigger_state": stringSchema(),
			"completed":     booleanSchema(),
		}, "schema", "trigger_state", "snapshot_id"),
	}
}

// ---------- trigger_complete ----------

func TestTriggerCompleteSchemaMatchesPayload(t *testing.T) {
	m := triggerCompleteMethodDecl()
	if err := schemacheck.Check(protocol.TriggerCompletePayload{}, m.Input); err != nil {
		t.Fatalf("trigger_complete.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.TriggerCompleteResult{}, m.Output); err != nil {
		t.Fatalf("trigger_complete.output 与实际回执不符: %v", err)
	}
}

func triggerCompleteMethodDecl() spv2Method {
	return spv2Method{
		Name: "trigger_complete",
		Input: objectSchema(map[string]any{
			"work": stringSchema(),
			"trigger": objectSchema(map[string]any{
				"kind": stringSchema(),
				"item": stringSchema(),
			}, "kind", "item"),
		}, "work", "trigger"),
		Output: objectSchema(map[string]any{
			"completed": booleanSchema(),
		}, "completed"),
	}
}

// ---------- transcript ----------

func TestTranscriptSchemaMatchesPayload(t *testing.T) {
	m := transcriptMethodDecl()
	if err := schemacheck.Check(protocol.TranscriptPayload{}, m.Input); err != nil {
		t.Fatalf("transcript.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.TranscriptResult{}, m.Output); err != nil {
		t.Fatalf("transcript.output 与实际回执不符: %v", err)
	}
}

func transcriptMethodDecl() spv2Method {
	return spv2Method{
		Name: "transcript",
		Input: objectSchema(map[string]any{
			"work":        stringSchema(),
			"snapshot_id": stringSchema(),
			"budget": objectSchema(map[string]any{
				"max_chars": integerSchema(),
			}),
		}, "work", "snapshot_id"),
		Output: objectSchema(map[string]any{
			"text":      stringSchema(),
			"truncated": booleanSchema(),
			"omitted":   integerSchema(),
		}, "text", "truncated", "omitted"),
	}
}

// ---------- call_open ----------

func TestCallOpenSchemaMatchesPayload(t *testing.T) {
	m := callOpenMethodDecl()
	if err := schemacheck.Check(protocol.CallOpenPayload{}, m.Input); err != nil {
		t.Fatalf("call_open.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.CallOpenResult{}, m.Output); err != nil {
		t.Fatalf("call_open.output 与实际回执不符: %v", err)
	}
}

func callOpenMethodDecl() spv2Method {
	return spv2Method{
		Name: "call_open",
		Input: objectSchema(map[string]any{
			"work":             stringSchema(),
			"service":          stringSchema(),
			"action":           stringSchema(),
			"mode":             stringSchema(),
			"pausable":         booleanSchema(),
			"ttl_ms":           integerSchema(),
			"exec_deadline_ms": integerSchema(),
			"wake":             stringSchema(),
			"sync":             booleanSchema(),
			"input":            map[string]any{},
		}, "work", "service"),
		Output: objectSchema(map[string]any{"call_id": stringSchema()}, "call_id"),
	}
}

// ---------- call_control ----------

func TestCallControlSchemaMatchesPayload(t *testing.T) {
	m := callControlMethodDecl()
	if err := schemacheck.Check(protocol.CallControlPayload{}, m.Input); err != nil {
		t.Fatalf("call_control.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.CallControlResult{}, m.Output); err != nil {
		t.Fatalf("call_control.output 与实际回执不符: %v", err)
	}
}

func callControlMethodDecl() spv2Method {
	return spv2Method{
		Name: "call_control",
		Input: objectSchema(map[string]any{
			"id":         stringSchema(),
			"control_id": stringSchema(),
			"op":         stringSchema(),
			"ttl_ms":     integerSchema(),
		}, "id", "control_id", "op"),
		Output: objectSchema(map[string]any{
			"id":         stringSchema(),
			"control_id": stringSchema(),
			"observe":    stringSchema(),
			"exec":       stringSchema(),
			"reason":     stringSchema(),
		}, "id", "control_id", "observe", "exec"),
	}
}

// ---------- call_status ----------

func TestCallStatusSchemaMatchesPayload(t *testing.T) {
	m := callStatusMethodDecl()
	if err := schemacheck.Check(protocol.CallStatusPayload{}, m.Input, schemacheck.Options{
		ExemptProperties: []string{"ids"},
	}); err != nil {
		// ids 在 Schema 里是 array of string，但 CallStatusPayload.IDs 是 []string 带 msgpack:"ids"。
		// schemacheck 视 slice 为 array 类型，类型兼容；但属性名 "ids" 对结构体字段 "IDs"（msgpack:"ids"）应能对上。
		t.Fatalf("call_status.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.CallStatusResult{}, m.Output); err != nil {
		t.Fatalf("call_status.output 与实际回执不符: %v", err)
	}
}

func callStatusMethodDecl() spv2Method {
	return spv2Method{
		Name: "call_status",
		Input: objectSchema(map[string]any{
			"ids": map[string]any{"type": "array", "items": stringSchema()},
		}, "ids"),
		Output: objectSchema(map[string]any{
			"owner_recovery_complete": booleanSchema(),
			"items":                   map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "owner_recovery_complete", "items"),
	}
}

// ---------- resident_list ----------

func TestResidentListSchemaMatchesPayload(t *testing.T) {
	m := residentListMethodDecl()
	if err := schemacheck.Check(residentListRequest{}, m.Input); err != nil {
		t.Fatalf("resident_list.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.ResidentListResult{}, m.Output); err != nil {
		t.Fatalf("resident_list.output 与实际回执不符: %v", err)
	}
}

func residentListMethodDecl() spv2Method {
	return spv2Method{
		Name: "resident_list",
		Input: objectSchema(map[string]any{
			"work":   stringSchema(),
			"limit":  integerSchema(),
			"cursor": stringSchema(),
		}),
		Output: objectSchema(map[string]any{
			"items": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"next":  stringSchema(),
		}, "items"),
	}
}

// ---------- work_open ----------

func TestWorkOpenSchemaMatchesPayload(t *testing.T) {
	m := workOpenMethodDecl()
	if err := schemacheck.Check(protocol.WorkOpenPayload{}, m.Input); err != nil {
		t.Fatalf("work_open.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.WorkOpenResult{}, m.Output); err != nil {
		t.Fatalf("work_open.output 与实际回执不符: %v", err)
	}
}

func workOpenMethodDecl() spv2Method {
	return spv2Method{
		Name: "work_open",
		Input: objectSchema(map[string]any{
			"work":            stringSchema(),
			"conversation_id": stringSchema(),
			"task_name":       stringSchema(),
			"boss":            stringSchema(),
		}, "work"),
		Output: objectSchema(map[string]any{
			"task_id": stringSchema(),
		}, "task_id"),
	}
}

// ---------- report_result ----------

func TestReportResultSchemaMatchesPayload(t *testing.T) {
	m := reportResultMethod()
	if err := schemacheck.Check(protocol.AsyncResultPayload{}, m.Input); err != nil {
		t.Fatalf("report_result.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(reportResultReceipt{}, m.Output); err != nil {
		t.Fatalf("report_result.output 与实际回执不符: %v", err)
	}
}

// ---------- spv2Method 小帮手 ----------

// spv2Method 是测试用的简化 method 声明（只带 Input/Output Schema）。
type spv2Method struct {
	Name   string
	Input  map[string]any
	Output map[string]any
}
