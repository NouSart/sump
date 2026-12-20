package protocol

// 协议机制契约：控制面（注册/名册/心跳/设置/错误上报）与链机制载荷。
// 这些是协议不可分割的一部分——任何语言实现都必须理解的载荷形状。
var exportsProtocolContracts = map[string]bool{
	// message.go — 对话消息与工具调用（memory + reasoner 共用）
	"Message":      true,
	"ToolCall":     true,
	"FunctionCall": true,

	// payloads_contracts.go — 链机制载荷
	"MessagePayload":        true,
	"StorePayload":          true,
	"ReportSignature":       true,
	"Sender":                true,
	"DeliverPayload":        true,
	"TaskContext":           true,
	"AsyncResultPayload":    true,
	"ThinkPayload":          true,
	"ThinkResult":           true,
	"NotePayload":           true,
	"NoteResult":            true,
	"TaskFinishPayload":     true,
	"TaskRenamePayload":     true,
	"PublishSessionPayload": true,
}

// 遗留业务 DTO（待按服务解耦）：仅仅因为调用方与被调方共用 Go 结构体而留在协议包里。
// 这些 DTO 待各服务的调用方改用本地最小结构体或按 Schema 编解码后，再迁回所属服务。
// TODO：每个 DTO 的归属见下一节注释。
var exportsLegacyDTOs = map[string]bool{
	// approval.go — 审批契约（approval + shell 共用）
	"ExecutionPlan":          true,
	"CommandApprovalRequest": true,
	"CommandApprovalResult":  true,
	"ModelFeedback":          true,
	"PendingApproval":        true,
	"ApprovalDecision":       true,
	"PendingApprovalList":    true,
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

	// batch → 遗留 DTO
	"UserHoldPayload":   true,
	"UserHoldNone":      true,
	"UserHoldSecondary": true,
	"UserHoldPrimary":   true,
	"BatchKindOnce":     true,
	"BatchKindResident": true,

	// files → 遗留 DTO
	"FileSavePayload": true,
	"FileSaveResult":  true,
	"FileReadPayload": true,
	"FileReadResult":  true,

	// images → 遗留 DTO
	"ImageSavePayload":  true,
	"ImageSaveResult":   true,
	"ImageFetchPayload": true,
	"ImageFetchResult":  true,

	// shell → 遗留 DTO
	"ShellRunPayload": true,
	"ShellRunResult":  true,

	// timer → 遗留 DTO
	"TimerSleepPayload":  true,
	"TimerSleepResult":   true,
	"TimerCancelPayload": true,
	"TimerCancelResult":  true,

	// memory → 遗留 DTO
	"Task":                    true,
	"ConversationOpenPayload": true,

	// service 骨架用
	"OwnerStatusPayload":  true,
	"OwnerStatusResult":   true,
	"OwnerControlPayload": true,
	"OwnerControlResult":  true,
}

func init() {
	registerCategory("contracts-protocol", exportsProtocolContracts)
	registerCategory("contracts-legacy-dto", exportsLegacyDTOs)
}
