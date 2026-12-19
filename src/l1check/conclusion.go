package l1check

type Conclusion string

const (
	ConclusionNotPresentNow          Conclusion = "not_present_now"
	ConclusionUnknown                Conclusion = "unknown"
	ConclusionUnknownNoBaseline      Conclusion = "unknown_no_baseline"
	ConclusionNotOriginalProcessNow  Conclusion = "not_original_process_now"
	ConclusionOriginalAliveAtQuery   Conclusion = "original_alive_at_query"
	ConclusionOriginalExitedAtQuery  Conclusion = "original_exited_at_query"
	ConclusionUnsupportedNoGuarantee Conclusion = "unsupported_no_guarantee"
)
