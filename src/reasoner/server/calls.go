package server

// 调用账本接线的公共指标（spec §12.3）。
//
// M2 S2-3：旧的派发接线（openToolCall / dispatchToolCall）与回退路径的代写
// （relayAcceptance / relayReport / reportPhaseOf / reportFingerprint / nextReport）
// 已整体删除——新流程里每个工具调用都在 step_commit(calls) 时开账（一定带 call_id），
// 派发帧头由 stepDispatchHeader 构造（call_id / report_to / idempotency_key / cap），
// 受理与补报由工具直报会话服务；同步调用由 stepRunSync 用同一个 report_result 入账。
// 不存在「没有 call_id」的派发，也就不需要回退代写。

// callReportFailureMetric 统计补报入账失败（同步调用补报未达账本，调用仍在途，
// 由 session 对账的执行超时兜底）。
const callReportFailureMetric = "sump_call_report_failures_total"

// recordCallFailure 是 nil 安全的指标累加（未 Start 的骨架没有 Registry）。
func (s *Server) recordCallFailure(metric, service, phase string) {
	reg := s.metricsRegistry()
	if reg == nil {
		return
	}
	labels := map[string]string{"service": service}
	if phase != "" {
		labels["phase"] = phase
	}
	reg.Counter(metric, "调用账本接线失败", labels, 1)
}
