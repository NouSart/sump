package facade

import (
	"github.com/NouSart/sump/spv2"
)

// sessionMethods / experienceMethods 是门面必须能路由的对外 method。
// 它们来自协议归属表，不从内部实现推断；内部服务漏声明会在自检时报错。
var sessionMethods = map[string]bool{
	"store": true, "history": true,
	"conversation_list": true, "conversation_rename": true,
	"conversation_open": true, "conversation_archive": true,
	"task_current": true, "task_open": true, "task_finish": true,
	"task_resume": true, "task_rename": true, "task_list": true,
	// v2 上下文四态（R-023 P2）：context 由门面组合（session.context_base + experience），
	// work_open / trigger_complete 由 session 实现，门面只转发。
	"work_open": true, "trigger_complete": true,
	// transcript（S-001 §3.2）：同样由 session 实现，门面只转发。
	"transcript": true,
	// v2 调用账本与常驻目录（R-023 P3）：同样由 session 实现，门面只转发。
	"call_open": true, "call_control": true, "call_status": true, "resident_list": true,
}

var experienceMethods = map[string]bool{
	"remember": true, "forget": true, "consolidate": true,
	"note": true, "dig": true, "lineheads": true, "prune": true,
	"publish_session": true, "shared_sessions": true, "shared_forget": true,
}

var requiredMethods = func() map[string]bool {
	out := map[string]bool{}
	for m := range sessionMethods {
		out[m] = true
	}
	for m := range experienceMethods {
		out[m] = true
	}
	return out
}()

// proxyMethods 是门面需要透传的全部 method：对外 provides 的全部动作，
// 加上 work / A2A 这组“不进入 provides、但调用方仍按 memory 名字调用”的内部面。
var proxyMethods = func() map[string]bool {
	out := map[string]bool{}
	for m := range requiredMethods {
		out[m] = true
	}
	for _, m := range []string{
		"work_get", "lease_charge", "lease_release", "work_update", "work_sweep",
		"work_cancel", "work_renew", "message_post", "message_claim", "message_ack", "message_nack",
	} {
		out[m] = true
	}
	return out
}()

// internalMethods 是域内 method：门面不得注册、不得出现在名片。
var internalMethods = map[string]bool{
	"context_base": true, "inject": true, "settings_schema": true,
	"staged_pending": true, "staged_mark": true, "staged_retry": true,
}

// internalSettingOwner 是 9 个内部设置键的唯一归属。
var internalSettingOwner = map[string]string{
	"context.history_limit":  "session",
	"context.core_limit":     "experience",
	"context.core_max_chars": "experience",
	"context.rel_limit":      "experience",
	"context.rel_max_chars":  "experience",
	"context.embedding":      "experience",
	"share.sessions_limit":   "experience",
	"share.digest_chars":     "experience",
	"db":                     "session",
	"shared_db":              "experience",
}

// settingOrder 是设置面板的稳定顺序（与拆分前一致）。
var settingOrder = []string{
	"context.history_limit",
	"context.core_limit",
	"context.core_max_chars",
	"context.rel_limit",
	"context.rel_max_chars",
	"context.embedding",
	"share.sessions_limit",
	"share.digest_chars",
	"db",
	"shared_db",
	"name",
	"addr",
	"center",
}

// 门面的 provides 已退役：由骨架按已注册 method 自动派生
//（method 来自对端 session / experience 的 card + 门面本地 contextMethod()）。
// Config.Provides 已在 facade.go 中设为 nil。

func contextMethod() spv2.Method {
	return spv2.Method{
		Name:        "context",
		Description: "按 work + 触发源取上下文（session 基座 + experience 现注入；completed 只补 ACK）",
		Input: withDesc(objectSchema(map[string]any{
			"work": stringSchema(),
			"trigger": objectSchema(map[string]any{
				"kind": stringSchema(),
				"item": stringSchema(),
			}, "kind", "item"),
			"schema": stringSchema(),
		}, "work", "trigger"), "{work, trigger:{kind,item}, schema?}（context/2：按 work + 触发源取基座，再注入 experience；同一触发复用同一基座快照）"),
		Output: withDesc(objectSchema(map[string]any{
			"schema":        stringSchema(),
			"snapshot_id":   stringSchema(),
			"expires_at":    stringSchema(),
			"messages":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"task":          map[string]any{"type": "object"},
			"work":          map[string]any{"type": "object"},
			"degraded":      map[string]any{"type": "object"},
			"warnings":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"assembled_at":  stringSchema(),
			"trigger_state": stringSchema(),
			"completed":     booleanSchema(),
		}, "schema", "trigger_state", "snapshot_id"), "{schema, snapshot_id, expires_at, messages, task, work, degraded, warnings, assembled_at, trigger_state, completed}（不暴露给模型）"),
	}
}

func objectSchema(props map[string]any, required ...any) map[string]any {
	out := map[string]any{"type": "object"}
	if len(props) > 0 {
		out["properties"] = props
	}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

func withDesc(schema map[string]any, desc string) map[string]any {
	if desc != "" {
		schema["description"] = desc
	}
	return schema
}

func stringSchema() map[string]any  { return map[string]any{"type": "string"} }
func booleanSchema() map[string]any { return map[string]any{"type": "boolean"} }
