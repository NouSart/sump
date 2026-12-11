package protocol

// Category D — timer 服务单归属类型（下一步迁出）。
var exportsSingleTimer = map[string]bool{
	"TimerSleepPayload":  true,
	"TimerSleepResult":   true,
	"TimerCancelPayload": true,
	"TimerCancelResult":  true,
	"TimerItem":          true,
	"TimerListResult":    true,
	"TimerStatePayload":  true,
}

func init() {
	registerCategory("single-timer", exportsSingleTimer)
}