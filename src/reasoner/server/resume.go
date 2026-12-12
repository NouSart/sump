package server

// resume：session 的账本唤醒（第三步 M2 S2-2 起切换为无状态单步）。
//
// session 在「新输入入账」或「在途调用到达终态 / 到期超时」时向 work.agent 发一帧
// resume（载荷 {work, trigger:{kind,item}, phase?, report?}）。本处理器据此走无状态
// 单步 stepRun：step_open 认领 → 按回执 phase 分派 →（reason 时）调一次模型 →
// step_commit 落账 → 派发 / 交付 → 返回。处理完一步即释放全部上下文，不读写黑板。
//
// M1 的 report 摘要不再注入内存黑板：上下文一律由 step_open 从账本活组装，通知本身
// 不是第二份真相。trigger.kind 不限于 report——user / retry / reflect / reminder /
// continue 等账本触发词汇都经同一条无状态路径推进。
//
// 鉴权口径保持 M1：来源必须是会话服务（from.ID == s.sessionName()），其它来源一律
// permission_denied；帧头 work 必须等于载荷 Work。授权先于任何动作。
//
// 旧的 M1 黑板衔接实现保留为 resumeReportLegacy（暂不删除，已无生产调用方，
// 供下一小块删除清单核对）。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
)

// resumeStep 是无状态单步的 resume 共享实现（原生入口与单测都打这里）。
// from / frameWork 取自帧头：from.ID 与 work。
func (s *Server) resumeStep(ctx context.Context, from, frameWork string, body []byte) (any, error) {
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
	if strings.TrimSpace(p.Trigger.Kind) == "" || strings.TrimSpace(p.Trigger.Item) == "" {
		return nil, errors.New("resume: trigger.kind / trigger.item 必填")
	}
	// report 摘要 / phase 提示都不在这里消费：step_open 回执才是权威（上下文与 phase）。
	return s.stepRun(ctx, p.Work, p.Trigger)
}

// ---------- 旧 M1 黑板衔接实现（暂不删除，已无生产调用方） ----------

// resumeUnmatchedMetric 统计「resume 通知对不上任何在途任务」的次数（低基数：不带标签）。
const resumeUnmatchedMetric = "sump_resume_unmatched_total"

// resumeReportLegacy 是 M1 的 resume 实现：把 session 直报的结果衔接进内存黑板。
// S2-2 起原生入口已切换到 resumeStep（无状态单步），本函数不再被任何生产路径调用，
// 保留供下一小块删除清单核对（见 s3-m2.md「S2-2」）。
func (s *Server) resumeReportLegacy(from, frameWork string, body []byte) (any, error) {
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
