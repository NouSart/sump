package protocol

// Category B：跨服务契约（在生产代码里被两个及以上模块引用的类型）。
var exportsContracts = map[string]bool{
	// message.go — 对话消息与工具调用（memory + reasoner 共用）
	"Message":      true,
	"ToolCall":     true,
	"FunctionCall": true,

	// approval.go — 审批契约（approval + shell 共用）
	"ExecutionPlan":           true,
	"CommandApprovalRequest":  true,
	"CommandApprovalResult":   true,

	// approval.go — 门户裁决类型（approval 入口 + 门户）
	"PendingApproval":     true,
	"ApprovalDecision":    true,
	"PendingApprovalList": true,
	// 常量
	"ApprovalVersion":        true,
	"ApprovalAction":         true,
	"PowerShellProfile":      true,
	"DecisionAllow":          true,
	"DecisionDeny":           true,
	"DecisionReview":         true,
	"ApprovalPendingAction":  true,
	"ApprovalDecideAction":   true,
	"ApprovalListAction":     true,
	"ReasonUserApproved":     true,
	"ReasonUserDenied":       true,

	// batch.go — 跨服务（batch + reasoner 共用 UserHoldPayload）
	"UserHoldPayload": true,
	// 常量
	"UserHoldNone":      true,
	"UserHoldSecondary": true,
	"UserHoldPrimary":   true,

	// payloads_contracts.go — 跨服务共享的载荷
	"MessagePayload":         true,
	"StorePayload":           true,
	"Sender":                 true,
	"DeliverPayload":         true,
	"TaskContext":            true,
	"TaskFinishPayload":      true,
	"TaskRenamePayload":      true,
	"PublishSessionPayload":  true,
	"ThinkPayload":           true,
	"ThinkResult":            true,
	"NotePayload":            true,
	"NoteResult":             true,
	"AsyncResultPayload":     true,

	// service 骨架用
	"OwnerStatusPayload":  true,
	"OwnerStatusResult":   true,
	"OwnerControlPayload": true,
	"OwnerControlResult":  true,
}

func init() {
	registerCategory("contracts", exportsContracts)
}