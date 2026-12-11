package protocol

// Category D — reasoner 服务单归属类型（下一步迁出）。
var exportsSingleReasoner = map[string]bool{
	"ProgressPayload": true,
	"A2AClaimResult":  true,
	"RetryPayload":    true,
	"RetryResult":     true,
}

func init() {
	registerCategory("single-reasoner", exportsSingleReasoner)
}