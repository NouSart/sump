package protocol

// Category C：受理 / 补报 / 调用账本一族（payloads_v2.go 全部类型）。
// WP-3.1 契约定稿后一次搬迁；当前不动。
var exportsLedger = map[string]bool{
	"StoreReport":           true,
	"StoreResult":           true,
	"WorkOpenPayload":       true,
	"WorkOpenResult":        true,
	"Trigger":               true,
	"Degraded":              true,
	"LLMToolCall":           true,
	"LLMMessage":            true,
	"WorkView":              true,
	"ContextRequest":        true,
	"ContextResponse":       true,
	"TriggerCompletePayload": true,
	"TriggerCompleteResult":  true,
	"TranscriptPayload":     true,
	"TranscriptBudget":      true,
	"TranscriptResult":      true,
	"CallOpenPayload":       true,
	"CallOpenResult":        true,
	"CallControlPayload":    true,
	"CallControlResult":     true,
	"CallStatusPayload":     true,
	"CallStatusItem":        true,
	"CallStatusResult":      true,
	"ResidentItem":          true,
	"ResidentListPayload":   true,
	"ResidentListResult":    true,
	// Owner 常量
	"OwnerOpPause":        true,
	"OwnerOpResume":       true,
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