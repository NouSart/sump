package server

// resume：session 直报入账后的账本唤醒（第三步 M1，protocol.ResumePayload）。
//
// session 在每一条非重复补报入账后，向该 work 的 agent 发一帧 resume：
// 载荷 {work, trigger:{kind:"report", item}, report:{source_service, remote_item_id,
// call_id, phase, text, data, final}}。本处理器据此把结果衔接进现有黑板——
// 与入站 report_result 完全相同的衔接动作（共用 ingestReport / deliverAsyncLocked）：
// 非终态进展注入黑板并唤醒、按现有规则推实况；终态注入并唤醒，任务已收尾时
// 按现有规则开补报轮或直接交付给结果归属方。
//
// 与入站处理器的差别只有两条：
//   - 不写账本：session 已经写过（deliverAsyncLocked 按 job 有 call_id 走新路径，
//     不 relay、不向 session 发任何 store）；
//   - phase=accepted 的通知无事可做：受理回执已经通过同步回执登记，直接返回不注入。
//
// 鉴权：来源必须是会话服务（from.ID == s.sessionName()），其它来源一律
// permission_denied；帧头 work 必须等于载荷 Work。
//
// 找不到对应任务（例如 reasoner 刚重启过）：记日志与低基数指标，回 {status:"ignored"}。
// M1 不解决重启续跑（那是 M2 的出口标准）；这里只保证不崩溃、不写错数据。

import (
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
)

// resumeUnmatchedMetric 统计「resume 通知对不上任何在途任务」的次数（低基数：不带标签）。
const resumeUnmatchedMetric = "sump_resume_unmatched_total"

// resumeReport 是 resume 的共享实现（原生入口与单测都打这里）。
// from / frameWork 取自帧头：from.ID 与 work。
func (s *Server) resumeReport(from, frameWork string, body []byte) (any, error) {
	// 鉴权先于解码与任何动作：只有会话服务能发账本唤醒（身份取自帧头，不信载荷自报）。
	if from != s.sessionName() {
		return nil, &permissionError{msg: fmt.Sprintf("resume: 只有会话服务（%s）可以发送账本唤醒，收到来自 %q 的请求", s.sessionName(), from)}
	}
	var p protocol.ResumePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, fmt.Errorf("resume: 载荷无效: %w", err)
	}
	if p.Work == "" || p.Work != frameWork {
		return nil, errors.New("resume: 帧头 work 必须与载荷 work 一致")
	}
	if p.Trigger.Kind != "report" || p.Report == nil {
		return nil, errors.New("resume: M1 只接受 kind=report 且带 report 摘要的唤醒")
	}
	r := p.Report
	// accepted：受理回执已经通过同步回执登记（beginAsync/finishAsync），通知无事可做。
	if strings.EqualFold(strings.TrimSpace(r.Phase), "accepted") && !r.Final {
		return map[string]any{"status": "accepted"}, nil
	}
	if r.SourceService == "" || r.RemoteItemID == "" || r.CallID == "" {
		return s.resumeUnmatched(p.Work, r, "缺 source_service / remote_item_id / call_id"), nil
	}
	k := asyncKey{r.SourceService, p.Work, r.RemoteItemID}
	// call_id 交叉核对：通知指向的调用必须就是该句柄登记的那笔账，
	// 对不上说明通知过期或串了账——忽略，不拿别人的结果推进这个任务。
	s.asyncMu.Lock()
	j := s.asyncJobs[k]
	mismatch := j != nil && r.CallID != j.memCallID
	s.asyncMu.Unlock()
	if mismatch {
		return s.resumeUnmatched(p.Work, r, fmt.Sprintf("call_id 不符（通知 %q，登记 %q）", r.CallID, j.memCallID)), nil
	}
	out, err := s.ingestReport(k, protocol.AsyncResultPayload{
		ItemID: r.RemoteItemID, Phase: r.Phase, Text: r.Text, Final: r.Final,
	})
	if err != nil {
		return nil, err
	}
	if m, ok := out.(map[string]any); ok && m["status"] == "ignored" {
		return s.resumeUnmatched(p.Work, r, "没有对应的在途任务（可能刚重启过）"), nil
	}
	return out, nil
}

// resumeUnmatched 是「对不上任务」的统一出口：日志 + 低基数指标 + ignored。
// 不注入、不落库、不开轮——M1 阶段宁可丢一条唤醒（账本仍是权威，M2 再做续跑）。
func (s *Server) resumeUnmatched(work string, r *protocol.ResumeReport, why string) map[string]any {
	s.logger.Printf("resume: 忽略通知（work=%s source=%s item=%s call=%s phase=%s）：%s",
		work, r.SourceService, r.RemoteItemID, r.CallID, r.Phase, why)
	if reg := s.metricsRegistry(); reg != nil {
		reg.Counter(resumeUnmatchedMetric, "resume 通知对不上在途任务的次数", nil, 1)
	}
	return map[string]any{"status": "ignored"}
}
