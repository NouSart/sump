package protocol

// Category D — batch 服务单归属类型（下一步迁出）。
var exportsSingleBatch = map[string]bool{
	"BatchItem":            true,
	"BatchWakePolicy":      true,
	"BatchRunPayload":      true,
	"BatchRunResult":       true,
	"BatchStatusPayload":   true,
	"BatchStatusResult":    true,
	"BatchResultPayload":   true,
	"BatchItemResult":      true,
	"BatchResultResult":    true,
	"BatchListPayload":     true,
	"BatchJobView":         true,
	"BatchCounts":          true,
	"BatchListResult":      true,
	"BatchControlPayload":  true,
	"BatchControlResult":   true,
	// 常量
	"BatchWakeAll":        true,
	"BatchWakeKey":        true,
	"BatchKindOnce":       true,
	"BatchKindResident":   true,
	"BatchOnErrorContinue": true,
	"BatchOnErrorStop":    true,
	"BatchPhaseAccepted":  true,
	"BatchPhaseRunning":   true,
	"BatchPhasePaused":    true,
	"BatchPhaseProgress":  true,
	"BatchPhaseDone":      true,
	"BatchPhaseFailed":    true,
	"BatchPhaseCancelled": true,
	"BatchItemPending":    true,
	"BatchItemRunning":    true,
	"BatchItemOK":         true,
	"BatchItemFailed":     true,
	"BatchItemSkipped":    true,
	"BatchOpPause":        true,
	"BatchOpResume":       true,
	"BatchOpCancel":       true,
	"BatchScopeOne":       true,
	"BatchScopeAll":       true,
}

func init() {
	registerCategory("single-batch", exportsSingleBatch)
}