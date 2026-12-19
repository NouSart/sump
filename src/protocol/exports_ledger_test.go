package protocol

// Category C：受理 / 补报 / 调用账本一族（payloads_v2.go 全部类型）。
// WP-3.1 契约定稿后一次搬迁；当前不动。
var exportsLedger = map[string]bool{
	"StoreReport":            true,
	"StoreResult":            true,
	"WorkOpenPayload":        true,
	"WorkOpenResult":         true,
	"Trigger":                true,
	"Degraded":               true,
	"LLMToolCall":            true,
	"LLMMessage":             true,
	"WorkView":               true,
	"ContextRequest":         true,
	"ContextResponse":        true,
	"TriggerCompletePayload": true,
	"TriggerCompleteResult":  true,
	"TranscriptPayload":      true,
	"TranscriptBudget":       true,
	"TranscriptResult":       true,
	"CallOpenPayload":        true,
	"CallOpenResult":         true,
	"CallControlPayload":     true,
	"CallControlResult":      true,
	"CallStatusPayload":      true,
	"CallStatusItem":         true,
	"CallStatusResult":       true,
	"ResidentItem":           true,
	"ResidentListPayload":    true,
	"ResidentListResult":     true,
	// session → agent 的补报唤醒（第三步 M1，M1/M2 共用）
	"ResumePayload": true,
	"ResumeReport":  true,
	// 唤醒入口（第三步 M2 S1b，经确认的新增）
	"WakePayload": true,
	"WakeResult":  true,
	// 单步认领与提交（第三步 M2 S1a，经确认的新增）
	"StepOpenRequest":    true,
	"StepOpenResponse":   true,
	"RedispatchItem":     true,
	"StepCommitRequest":  true,
	"StepOutcome":        true,
	"StepCalls":          true,
	"StepFinal":          true,
	"StepParked":         true,
	"StepFailed":         true,
	"StepJudgement":      true,
	"LocalJudgmentView":  true,
	"LocalJudgmentBasis": true,
	// PB-01：触发词表与本地判断类别是两套词表
	"TriggerKindJudgment":               true,
	"LocalJudgmentKindWaitExpired":      true,
	"LocalJudgmentKindExecutionUnknown": true,
	"StepCommitResponse":                true,
	"CallCommitItem":                    true,
	"DeliveryIntent":                    true,
	// A2A 消息与 actor 引用（无引用类型，归入账本一族，等 WP-3.1 搬迁；原在 payloads_unused.go）
	"A2AMessage": true,
	"ActorRef":   true,
	// Owner 常量
	"OwnerOpPause":       true,
	"OwnerOpResume":      true,
	"OwnerOpCancel":      true,
	"OwnerExecCreated":   true,
	"OwnerExecRunning":   true,
	"OwnerExecPaused":    true,
	"OwnerExecDone":      true,
	"OwnerExecFailed":    true,
	"OwnerExecCancelled": true,
	"OwnerExecUnknown":   true,
}

func init() {
	registerCategory("ledger", exportsLedger)
}
