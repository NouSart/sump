package l1check

const (
	MechanismInferenceLabel     = "mechanism_inference"
	KillOnJobCloseMechanismName = "kill_on_job_close"
)

// MechanismInference 是给 L4 引用的机制推论，不是 L1 内核观测结果；不进入 Result。
type MechanismInference struct {
	Label     string `json:"label"`
	Mechanism string `json:"mechanism"`
	Statement string `json:"statement"`
}

// InferKillOnJobClose 仅在基线有效、基线记录已确认入 Job 且调用方证实作业持有者已不在时输出带标签的机制推论；
// holderAbsent 由调用方独立证实，本函数不做内核查询，也不得出任何具体后代的存亡结论。
func InferKillOnJobClose(baseline Baseline, holderAbsent bool) (MechanismInference, bool) {
	if !baseline.valid() || !baseline.JobMemberRecorded || !holderAbsent {
		return MechanismInference{}, false
	}
	return MechanismInference{
		Label:     MechanismInferenceLabel,
		Mechanism: KillOnJobCloseMechanismName,
		Statement: "机制推论（非事后内核观测）：基线记录显示该命令/后代在恢复前已入 KILL_ON_JOB_CLOSE 作业，且持有者已不在，按内核机制推定它们被终止；后代清单与终止原因不是事后从内核查到的。",
	}, true
}
