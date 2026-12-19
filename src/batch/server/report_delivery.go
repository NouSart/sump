package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/batch/payloads"
	"github.com/NouSart/sump/batch/store"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

const (
	defaultReportMaxAttempts = 3
	defaultReportProbeLimit  = 8
	defaultReportSendTimeout = 3 * time.Second

	reportOutcomeDropped = "dropped"
	reportOutcomeFired   = "fired"

	reportLockStripes = 256
)

type reportDecision struct {
	State    string
	Reason   string
	Conflict bool
}

type reportAttemptResult struct {
	Report   store.Report
	Decision reportDecision
	Err      error
}

type reportOutcome struct {
	ReportID  string
	ReportSeq int64
	State     string
	Err       error
}

type reportMeta struct {
	jobID, work, callID, target, phase, text string
	final                                    bool
	data                                     msgpack.RawMessage
}

func outcomeFromReport(r store.Report, err error) reportOutcome {
	return reportOutcome{ReportID: r.ReportID, ReportSeq: r.ReportSeq, State: r.State, Err: err}
}

func outcomeFromAttempt(res reportAttemptResult) reportOutcome {
	return outcomeFromReport(res.Report, res.Err)
}

func (s *Server) reportMutex(jobID string) *sync.Mutex {
	var hash uint32 = 2166136261
	for i := 0; i < len(jobID); i++ {
		hash ^= uint32(jobID[i])
		hash *= 16777619
	}
	return &s.reportLocks[hash%reportLockStripes]
}

func (s *Server) jobReportMutex(j *runningJob) *sync.Mutex {
	if j.reportMu != nil {
		return j.reportMu
	}
	return s.reportMutex(j.id)
}

func (s *Server) reportPolicyValue() (attempts, probes int, timeout time.Duration) {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.reportAttempts, s.reportProbes, s.reportTimeout
}

func reportSeqInt(seq int64) (int, error) {
	if seq < 0 || seq > reportsig.MaxReportSeq || int64(int(seq)) != seq {
		return 0, fmt.Errorf("补报序号 %d 超出本实例可表示范围", seq)
	}
	return int(seq), nil
}

func canonicalReportWork(trace, jobID string) string {
	if strings.TrimSpace(trace) != "" {
		return trace
	}
	return jobID
}

func (s *Server) reportMetaFor(j *runningJob, phase, text string, final bool) reportMeta {
	return reportMeta{
		jobID: j.id, work: canonicalReportWork(j.trace, j.id), callID: j.callID,
		target: j.reportTo.ID, phase: phase, text: text, final: final,
	}
}

func boundedReportReason(reason string) string {
	const maxRunes = 1024
	rs := []rune(reason)
	if len(rs) <= maxRunes {
		return reason
	}
	return string(rs[:maxRunes]) + "…"
}

// classifyReportReply 是补报回执分类的唯一表：只有明确 recorded/duplicate 才算成功，
// 只有标准且确定为业务硬拒的非 retryable 错误才算 failed；其余一律保持未确认。
func classifyReportReply(raw []byte, err error) reportDecision {
	if err == nil {
		if len(raw) == 0 {
			return reportDecision{State: store.ReportStateUnconfirmed, Reason: "补报回执为空"}
		}
		decoder := msgpack.NewDecoder(bytes.NewReader(raw))
		var receipt struct {
			Status string `msgpack:"status"`
		}
		if decodeErr := decoder.Decode(&receipt); decodeErr != nil {
			return reportDecision{State: store.ReportStateUnconfirmed, Reason: boundedReportReason("补报回执畸形: " + decodeErr.Error())}
		}
		var trailing any
		if tailErr := decoder.Decode(&trailing); tailErr != io.EOF {
			if tailErr == nil {
				return reportDecision{State: store.ReportStateUnconfirmed, Reason: "补报回执畸形: 主值后存在第二个 MessagePack 值"}
			}
			return reportDecision{State: store.ReportStateUnconfirmed, Reason: boundedReportReason("补报回执畸形: " + tailErr.Error())}
		}
		switch receipt.Status {
		case "recorded", "duplicate":
			return reportDecision{State: store.ReportStateConfirmed}
		default:
			return reportDecision{State: store.ReportStateUnconfirmed,
				Reason: boundedReportReason(fmt.Sprintf("补报外层回执状态未明确: %q", receipt.Status))}
		}
	}
	var coded *spv2.Error
	if errors.As(err, &coded) && coded != nil {
		reason := coded.Code
		if coded.Message != "" {
			reason += ": " + coded.Message
		}
		reason = boundedReportReason(reason)
		if deterministicReportRejection(coded) {
			return reportDecision{State: store.ReportStateFailed, Reason: reason, Conflict: coded.Code == spv2.CodeConflict}
		}
		return reportDecision{State: store.ReportStateUnconfirmed, Reason: reason}
	}
	return reportDecision{State: store.ReportStateUnconfirmed, Reason: boundedReportReason(err.Error())}
}

func reportReplyLooksUnknown(e *spv2.Error) bool {
	code := strings.ToLower(strings.TrimSpace(e.Code))
	if strings.HasPrefix(code, "key_") || strings.Contains(code, "unknown") {
		return true
	}
	for _, key := range []string{"reason", "class"} {
		value, ok := e.Details[key]
		if !ok {
			continue
		}
		text, ok := value.(string)
		if !ok {
			continue
		}
		text = strings.ToLower(strings.TrimSpace(text))
		if strings.Contains(text, "unknown") || strings.HasPrefix(text, "key_") {
			return true
		}
	}
	return false
}

func deterministicReportRejection(e *spv2.Error) bool {
	if e.Retryable || reportReplyLooksUnknown(e) {
		return false
	}
	switch e.Code {
	case spv2.CodeInvalidArgument, spv2.CodeNotFound, spv2.CodeConflict,
		spv2.CodePermissionDenied, spv2.CodeNotSupported, spv2.CodeStalled:
		return true
	default:
		return false
	}
}

func (s *Server) encodeSignedReport(meta reportMeta, seq int64) (string, []byte, error) {
	if _, err := reportSeqInt(seq); err != nil {
		return "", nil, err
	}
	if seq < 1 || seq > reportsig.MaxReportSeq {
		return "", nil, fmt.Errorf("补报序号必须是 1..%d，收到 %d", reportsig.MaxReportSeq, seq)
	}
	reportID := protocol.NewID()
	payload := protocol.AsyncResultPayload{
		ItemID: meta.jobID, Phase: meta.phase, Text: meta.text, Data: meta.data, Final: meta.final,
		ReportID: reportID, ReportSeq: int(seq),
	}
	seed, err := s.PrivateKeySeed()
	if err != nil {
		return "", nil, fmt.Errorf("加载批服务报告签名私钥: %w", err)
	}
	envelope, signErr := reportsig.Sign(reportsig.RawFields{
		Work: meta.work, CallID: meta.callID, SourceService: s.cfg.Name,
		ReportID: reportID, ReportSeq: seq, RemoteItemID: meta.jobID,
		RawPhase: meta.phase, Final: meta.final, Text: meta.text, Data: []byte(payload.Data),
	}, reportsig.RoleOwnerTool, seed)
	clear(seed)
	if signErr != nil {
		return "", nil, fmt.Errorf("签署批任务补报: %w", signErr)
	}
	payload.SigAlg = envelope.SigAlg
	payload.SignerKeyFP = envelope.SignerKeyFP
	payload.Sig = envelope.Sig
	raw, err := protocol.EncodePayload(payload)
	if err != nil {
		return "", nil, fmt.Errorf("编码已签批任务补报: %w", err)
	}
	return reportID, append([]byte(nil), raw...), nil
}

func (s *Server) allocateFreshReportLocked(meta reportMeta, seq int64, finish *store.ReportFinish) (store.Report, error) {
	reportID, body, err := s.encodeSignedReport(meta, seq)
	if err != nil {
		return store.Report{}, err
	}
	now := time.Now()
	out, err := s.store.AllocateReport(store.ReportCandidate{
		ReportID: reportID, JobItemID: meta.jobID, Work: meta.work, SourceService: s.cfg.Name,
		CallID: meta.callID, ReportSeq: seq, Body: body, At: now,
	}, finish)
	if err != nil {
		return store.Report{}, fmt.Errorf("持久化补报 seq=%d: %w", seq, err)
	}
	return out, nil
}

func (s *Server) sendStoredReport(r store.Report, target string) reportDecision {
	_, _, timeout := s.reportPolicyValue()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	s.logger.Printf("发送补报 %s（task=%s, seq=%d, attempt=%d）→ %s（call_id=%q）",
		r.ReportID, r.JobItemID, r.ReportSeq, r.Attempts, target, r.CallID)
	resp, err := s.CallWithHeader(ctx, target, "report_result", msgpack.RawMessage(r.Body), r.Work,
		service.CallHeader{CallID: r.CallID})
	return classifyReportReply(resp, err)
}

func (s *Server) reloadReport(reportID string) (store.Report, error) {
	fresh, ok, err := s.store.Report(reportID)
	if err != nil {
		return store.Report{}, err
	}
	if !ok {
		return store.Report{}, fmt.Errorf("补报 %s 不存在", reportID)
	}
	return fresh, nil
}

func (s *Server) settleReportAttempt(r store.Report, decision reportDecision) reportAttemptResult {
	now := time.Now()
	maxAttempts, _, _ := s.reportPolicyValue()
	res := reportAttemptResult{Report: r, Decision: decision}
	switch decision.State {
	case store.ReportStateConfirmed:
		ok, err := s.store.ConfirmReport(r.ReportID, now)
		if err != nil {
			res.Err = fmt.Errorf("持久化补报 %s 的确认状态失败: %w", r.ReportID, err)
			s.logger.Printf("补报 %s 已收到明确成功回执，但持久化 confirmed 失败（保持未确认可重发）: %v", r.ReportID, err)
			return res
		}
		if ok {
			r.State = store.ReportStateConfirmed
			r.LastError = ""
			r.UpdatedAt = time.UnixMilli(now.UnixMilli())
		} else if fresh, err := s.reloadReport(r.ReportID); err == nil {
			r = fresh
		} else {
			res.Err = err
		}
		res.Report = r
		s.logger.Printf("补报 %s 已确认送达（task=%s, seq=%d, attempt=%d）", r.ReportID, r.JobItemID, r.ReportSeq, r.Attempts)
	case store.ReportStateFailed:
		ok, err := s.store.FailReport(r.ReportID, decision.Reason, now)
		if err != nil {
			res.Err = fmt.Errorf("持久化补报 %s 的失败状态失败: %w", r.ReportID, err)
			s.logger.Printf("补报 %s 被明确拒绝，但持久化 failed 失败（保持未确认待恢复）: %v", r.ReportID, err)
			return res
		}
		if ok {
			r.State = store.ReportStateFailed
			r.LastError = decision.Reason
			r.UpdatedAt = time.UnixMilli(now.UnixMilli())
		} else if fresh, err := s.reloadReport(r.ReportID); err == nil {
			r = fresh
		} else {
			res.Err = err
		}
		res.Report = r
		s.logger.Printf("补报 %s 被明确拒绝（task=%s, seq=%d, state=%s）: %s", r.ReportID, r.JobItemID, r.ReportSeq, r.State, decision.Reason)
	default:
		if r.Attempts >= maxAttempts {
			reason := boundedReportReason(fmt.Sprintf("L2 缺口：累计尝试达到上限 %d，停止自动重发；%s", maxAttempts, decision.Reason))
			ok, err := s.store.MarkReportDeliveryUnknown(r.ReportID, reason, now)
			if err != nil {
				res.Err = fmt.Errorf("持久化补报 %s 的投递未知状态失败: %w", r.ReportID, err)
				s.logger.Printf("补报 L2 缺口：%s 尝试已耗尽但未能持久化 delivery_unknown: %v", r.ReportID, err)
				return res
			}
			if ok {
				r.State = store.ReportStateDeliveryUnknown
				r.LastError = reason
				r.UpdatedAt = time.UnixMilli(now.UnixMilli())
			} else if fresh, err := s.reloadReport(r.ReportID); err == nil {
				r = fresh
			} else {
				res.Err = err
			}
			res.Report = r
			res.Decision = reportDecision{State: store.ReportStateDeliveryUnknown, Reason: reason}
			s.logger.Printf("补报 L2 缺口：任务 %s 的 report_id=%s seq=%d 累计尝试 %d 次仍无明确回执，置 %s 并停止自动重发（保留固定字节与水线）: %s",
				r.JobItemID, r.ReportID, r.ReportSeq, r.Attempts, r.State, decision.Reason)
			return res
		}
		ok, err := s.store.MarkReportUnconfirmed(r.ReportID, decision.Reason, now)
		if err != nil {
			res.Err = fmt.Errorf("持久化补报 %s 的未确认原因失败: %w", r.ReportID, err)
			s.logger.Printf("补报 %s 未确认送达，且持久化原因失败（仍保持未确认）: %v", r.ReportID, err)
			return res
		}
		if ok {
			r.LastError = decision.Reason
			r.UpdatedAt = time.UnixMilli(now.UnixMilli())
		}
		res.Report = r
		s.logger.Printf("补报 %s 未确认送达（task=%s, seq=%d, attempt=%d/%d），保留固定字节待恢复重发: %s",
			r.ReportID, r.JobItemID, r.ReportSeq, r.Attempts, maxAttempts, decision.Reason)
	}
	return res
}

func (s *Server) retryStoredReportLocked(target string, r store.Report) reportAttemptResult {
	if r.State != store.ReportStateUnconfirmed {
		return reportAttemptResult{Report: r, Decision: reportDecision{State: r.State, Reason: r.LastError}}
	}
	if strings.TrimSpace(target) == "" {
		reason := "L2 缺口：补报目标为空，停止发送"
		now := time.Now()
		if ok, err := s.store.MarkReportDeliveryUnknown(r.ReportID, reason, now); err == nil && ok {
			r.State = store.ReportStateDeliveryUnknown
			r.LastError = reason
			r.UpdatedAt = time.UnixMilli(now.UnixMilli())
		}
		return reportAttemptResult{Report: r, Decision: reportDecision{State: r.State, Reason: reason}}
	}
	if r.SourceService != s.cfg.Name {
		reason := boundedReportReason(fmt.Sprintf("L2 缺口：补报来源 %q 与本服务 %q 不一致，停止发送", r.SourceService, s.cfg.Name))
		now := time.Now()
		if ok, err := s.store.MarkReportDeliveryUnknown(r.ReportID, reason, now); err == nil && ok {
			r.State = store.ReportStateDeliveryUnknown
			r.LastError = reason
			r.UpdatedAt = time.UnixMilli(now.UnixMilli())
		}
		s.logger.Printf("%s（task=%s, seq=%d）", reason, r.JobItemID, r.ReportSeq)
		return reportAttemptResult{Report: r, Decision: reportDecision{State: r.State, Reason: reason}}
	}
	maxAttempts, _, _ := s.reportPolicyValue()
	limitReason := fmt.Sprintf("L2 缺口：累计尝试达到上限 %d，停止自动重发", maxAttempts)
	prepared, err := s.store.PrepareReportAttempt(r.ReportID, maxAttempts, limitReason, time.Now())
	if err != nil {
		s.logger.Printf("补报 %s 发送前持久递增尝试次数失败，不发送: %v", r.ReportID, err)
		return reportAttemptResult{Report: r, Err: err}
	}
	if prepared.State == store.ReportStateDeliveryUnknown {
		s.logger.Printf("补报 L2 缺口：任务 %s 的 report_id=%s seq=%d 已达到尝试上限 %d，保持投递未知并停止重发（固定字节与水线保留）",
			prepared.JobItemID, prepared.ReportID, prepared.ReportSeq, maxAttempts)
		return reportAttemptResult{Report: prepared, Decision: reportDecision{State: prepared.State, Reason: prepared.LastError}}
	}
	if prepared.State != store.ReportStateUnconfirmed {
		return reportAttemptResult{Report: prepared, Decision: reportDecision{State: prepared.State, Reason: prepared.LastError}}
	}
	decision := s.sendStoredReport(prepared, target)
	return s.settleReportAttempt(prepared, decision)
}

func (s *Server) deliverWithProbesLocked(meta reportMeta, first store.Report, probe bool) reportOutcome {
	_, probeLimit, _ := s.reportPolicyValue()
	current := first
	for {
		decision := s.sendStoredReport(current, meta.target)
		result := s.settleReportAttempt(current, decision)
		if result.Err != nil {
			return outcomeFromAttempt(result)
		}
		if probe && result.Report.State == store.ReportStateFailed && decision.State == store.ReportStateFailed && decision.Conflict {
			if result.Report.ReportSeq >= int64(probeLimit) {
				gap := fmt.Errorf("L2 缺口：旧任务 %s 有界前探达到上限 M=%d 仍冲突，停止前探（保留水线 max_seq=%d）",
					meta.jobID, probeLimit, result.Report.ReportSeq)
				s.logger.Printf("%v", gap)
				out := outcomeFromAttempt(result)
				out.Err = gap
				return out
			}
			nextSeq := result.Report.ReportSeq + 1
			next, err := s.allocateFreshReportLocked(meta, nextSeq, nil)
			if err != nil {
				gap := fmt.Errorf("L2 缺口：旧任务 %s 前探冲突后保存下一候选失败: %w", meta.jobID, err)
				s.logger.Printf("%v", gap)
				out := outcomeFromAttempt(result)
				out.Err = gap
				return out
			}
			current = next
			continue
		}
		return outcomeFromAttempt(result)
	}
}

func isConflictReportFailure(lastError string) bool {
	return lastError == spv2.CodeConflict || strings.HasPrefix(lastError, spv2.CodeConflict+": ")
}

func (s *Server) continueLegacyConflictLocked(previous store.Report, target string) reportOutcome {
	if previous.SourceService != s.cfg.Name {
		gap := fmt.Errorf("L2 缺口：旧任务 %s 前探续发来源 %q 与本服务 %q 不一致", previous.JobItemID, previous.SourceService, s.cfg.Name)
		s.logger.Printf("%v", gap)
		return reportOutcome{ReportID: previous.ReportID, ReportSeq: previous.ReportSeq, State: previous.State, Err: gap}
	}
	var oldPayload protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(previous.Body, &oldPayload); err != nil {
		gap := fmt.Errorf("L2 缺口：旧任务 %s 已冲突候选 %s 的固定字节无法解码，停止续探: %w", previous.JobItemID, previous.ReportID, err)
		s.logger.Printf("%v", gap)
		return reportOutcome{ReportID: previous.ReportID, ReportSeq: previous.ReportSeq, State: previous.State, Err: gap}
	}
	if oldPayload.ReportID != previous.ReportID || int64(oldPayload.ReportSeq) != previous.ReportSeq {
		gap := fmt.Errorf("L2 缺口：旧任务 %s 已冲突候选 %s 的载荷标识与出站行不一致，停止续探", previous.JobItemID, previous.ReportID)
		s.logger.Printf("%v", gap)
		return reportOutcome{ReportID: previous.ReportID, ReportSeq: previous.ReportSeq, State: previous.State, Err: gap}
	}
	meta := reportMeta{
		jobID: previous.JobItemID, work: previous.Work, callID: previous.CallID, target: target,
		phase: oldPayload.Phase, text: oldPayload.Text, final: oldPayload.Final,
		data: append(msgpack.RawMessage(nil), oldPayload.Data...),
	}
	if strings.TrimSpace(meta.phase) == "" || strings.TrimSpace(target) == "" {
		gap := fmt.Errorf("L2 缺口：旧任务 %s 已冲突候选 %s 缺少可续发的补报语义或目标", previous.JobItemID, previous.ReportID)
		s.logger.Printf("%v", gap)
		return reportOutcome{ReportID: previous.ReportID, ReportSeq: previous.ReportSeq, State: previous.State, Err: gap}
	}
	nextSeq := previous.ReportSeq + 1
	next, err := s.allocateFreshReportLocked(meta, nextSeq, nil)
	if err != nil {
		gap := fmt.Errorf("L2 缺口：旧任务 %s 冲突后保存下一前探候选失败: %w", previous.JobItemID, err)
		s.logger.Printf("%v", gap)
		return reportOutcome{ReportID: previous.ReportID, ReportSeq: previous.ReportSeq, State: previous.State, Err: gap}
	}
	return s.deliverWithProbesLocked(meta, next, true)
}

func (s *Server) continueLegacyProbeIfNeededLocked(jobID, target string) reportOutcome {
	if strings.TrimSpace(target) == "" {
		return reportOutcome{}
	}
	wm, ok, err := s.store.ReportWatermark(jobID)
	if err != nil {
		gap := fmt.Errorf("L2 缺口：读取旧任务 %s 的水线失败，无法检查前探续发: %w", jobID, err)
		s.logger.Printf("%v", gap)
		return reportOutcome{State: store.ReportStateUnconfirmed, Err: gap}
	}
	if !ok || wm.Established || wm.MaxSeq <= 0 {
		return reportOutcome{}
	}
	reports, err := s.store.ReportsForJob(jobID)
	if err != nil {
		gap := fmt.Errorf("L2 缺口：读取旧任务 %s 的前探记录失败: %w", jobID, err)
		s.logger.Printf("%v", gap)
		return reportOutcome{State: store.ReportStateUnconfirmed, Err: gap}
	}
	if len(reports) == 0 {
		return reportOutcome{}
	}
	latest := reports[len(reports)-1]
	if latest.State != store.ReportStateFailed || !isConflictReportFailure(latest.LastError) {
		return reportOutcome{}
	}
	_, probeLimit, _ := s.reportPolicyValue()
	if wm.MaxSeq >= int64(probeLimit) {
		gap := fmt.Errorf("L2 缺口：旧任务 %s 有界前探已达上限 M=%d 仍冲突，停止前探（保留水线 max_seq=%d）", jobID, probeLimit, wm.MaxSeq)
		s.logger.Printf("%v", gap)
		return reportOutcome{ReportID: latest.ReportID, ReportSeq: latest.ReportSeq, State: latest.State, Err: gap}
	}
	if latest.ReportSeq != wm.MaxSeq {
		gap := fmt.Errorf("L2 缺口：旧任务 %s 最新冲突候选 seq=%d 与水线 max_seq=%d 不一致，停止续探", jobID, latest.ReportSeq, wm.MaxSeq)
		s.logger.Printf("%v", gap)
		return reportOutcome{ReportID: latest.ReportID, ReportSeq: latest.ReportSeq, State: latest.State, Err: gap}
	}
	return s.continueLegacyConflictLocked(latest, target)
}

// report 向补报目标发一条补报（受理回执已带走句柄，这里只送进展与终态）。
// 账本路径先签一次、编码一次并持久化固定字节，提交成功后才发；非账本旧回调保持原路。
func (s *Server) report(j *runningJob, phase, text string, final bool) reportOutcome {
	if strings.TrimSpace(j.reportTo.ID) == "" {
		s.logger.Printf("任务 %s 无补报目标，补报丢弃（phase=%s）", j.id, phase)
		return reportOutcome{State: reportOutcomeDropped}
	}
	if !j.ledger {
		p := protocol.AsyncResultPayload{ItemID: j.id, Phase: phase, Text: text, Final: final}
		s.Fire(j.reportTo.ID, "report_result", p, j.trace)
		return reportOutcome{State: reportOutcomeFired}
	}
	lock := s.jobReportMutex(j)
	lock.Lock()
	defer lock.Unlock()

	target := j.reportTo.ID
	meta := s.reportMetaFor(j, phase, text, final)
	_, probeLimit, _ := s.reportPolicyValue()
	wm, ok, err := s.store.ReportWatermark(j.id)
	if err != nil {
		gap := fmt.Errorf("L2 缺口：读取任务 %s 的补报水线失败: %w", j.id, err)
		s.logger.Printf("%v", gap)
		return reportOutcome{State: store.ReportStateUnconfirmed, Err: gap}
	}
	if ok {
		seq, err := reportSeqInt(wm.MaxSeq)
		if err != nil {
			s.logger.Printf("补报 L2 缺口：%v", err)
			return reportOutcome{State: store.ReportStateUnconfirmed, Err: err}
		}
		j.reportSeq = seq
	} else {
		j.reportSeq = 0
	}
	probe := !ok || !wm.Established
	if ok && !wm.Established {
		reports, err := s.store.ReportsForJob(j.id)
		if err != nil {
			gap := fmt.Errorf("L2 缺口：读取旧任务 %s 的前探候选失败: %w", j.id, err)
			s.logger.Printf("%v", gap)
			return reportOutcome{State: store.ReportStateUnconfirmed, Err: gap}
		}
		if len(reports) > 0 {
			latest := reports[len(reports)-1]
			switch latest.State {
			case store.ReportStateUnconfirmed:
				res := s.retryStoredReportLocked(target, latest)
				if res.Err != nil {
					gap := fmt.Errorf("L2 缺口：旧任务 %s 的前探候选重发失败: %w", j.id, res.Err)
					s.logger.Printf("%v", gap)
					out := outcomeFromAttempt(res)
					out.Err = gap
					return out
				}
				if res.Report.State != store.ReportStateConfirmed && res.Report.State != store.ReportStateFailed {
					gap := fmt.Errorf("L2 缺口：旧任务 %s 的前探候选仍为 %s，当前 %s 补报保持同候选、不换新 ID/seq，未发送",
						j.id, res.Report.State, phase)
					s.logger.Printf("%v", gap)
					out := outcomeFromAttempt(res)
					out.Err = gap
					return out
				}
				wm, ok, err = s.store.ReportWatermark(j.id)
				if err != nil {
					gap := fmt.Errorf("L2 缺口：读取旧任务 %s 的水线失败: %w", j.id, err)
					s.logger.Printf("%v", gap)
					out := outcomeFromAttempt(res)
					out.Err = gap
					return out
				}
				if ok {
					seq, err := reportSeqInt(wm.MaxSeq)
					if err != nil {
						return reportOutcome{State: res.Report.State, Err: err}
					}
					j.reportSeq = seq
				}
			case store.ReportStateDeliveryUnknown:
				gap := fmt.Errorf("L2 缺口：旧任务 %s 的前探候选处于投递未知，停止换用新 ID/seq，当前 %s 补报未发送", j.id, phase)
				s.logger.Printf("%v", gap)
				return reportOutcome{ReportID: latest.ReportID, ReportSeq: latest.ReportSeq, State: latest.State, Err: gap}
			}
		}
	}
	probe = !ok || !wm.Established
	if probe && ok && wm.MaxSeq >= int64(probeLimit) {
		gap := fmt.Errorf("L2 缺口：旧任务 %s 有界前探已达上限 M=%d，停止前探（保留水线 max_seq=%d）", j.id, probeLimit, wm.MaxSeq)
		s.logger.Printf("%v", gap)
		return reportOutcome{State: store.ReportStateFailed, Err: gap}
	}
	nextSeq := int64(1)
	if ok {
		if wm.MaxSeq >= reportsig.MaxReportSeq {
			gap := fmt.Errorf("L2 缺口：任务 %s 的补报水线已达上限 %d", j.id, reportsig.MaxReportSeq)
			s.logger.Printf("%v", gap)
			return reportOutcome{State: store.ReportStateUnconfirmed, Err: gap}
		}
		nextSeq = wm.MaxSeq + 1
	}
	first, err := s.allocateFreshReportLocked(meta, nextSeq, nil)
	if err != nil {
		gap := fmt.Errorf("L2 缺口：任务 %s 的 %s 补报未发送: %w", j.id, phase, err)
		s.logger.Printf("%v", gap)
		return reportOutcome{State: store.ReportStateUnconfirmed, Err: gap}
	}
	j.reportSeq = int(first.ReportSeq)
	out := s.deliverWithProbesLocked(meta, first, probe)
	if out.ReportSeq > 0 {
		j.reportSeq = int(out.ReportSeq)
	}
	return out
}

func (s *Server) recoverReports(j *runningJob) {
	if j == nil || !j.ledger || strings.TrimSpace(j.reportTo.ID) == "" {
		return
	}
	lock := s.reportMutex(j.id)
	lock.Lock()
	defer lock.Unlock()
	wm, ok, err := s.store.ReportWatermark(j.id)
	if err != nil {
		s.logger.Printf("恢复任务 %s 的补报失败：读取水线出错: %v", j.id, err)
		return
	}
	if ok {
		seq, err := reportSeqInt(wm.MaxSeq)
		if err != nil {
			s.logger.Printf("恢复任务 %s 的补报失败：%v", j.id, err)
			return
		}
		j.reportSeq = seq
	} else {
		j.reportSeq = 0
	}
	pending, err := s.store.UnconfirmedReports(j.id)
	if err != nil {
		s.logger.Printf("恢复任务 %s 的补报失败：读取未确认记录出错: %v", j.id, err)
		return
	}
	for _, r := range pending {
		res := s.retryStoredReportLocked(j.reportTo.ID, r)
		if res.Err != nil {
			s.logger.Printf("恢复任务 %s 的补报 %s 重发未完成: %v", j.id, r.ReportID, res.Err)
		}
	}
	s.continueLegacyProbeIfNeededLocked(j.id, j.reportTo.ID)
	if wm, ok, err := s.store.ReportWatermark(j.id); err == nil && ok {
		if seq, err := reportSeqInt(wm.MaxSeq); err == nil {
			j.reportSeq = seq
		}
	}
}

func (s *Server) recoverOrphanedReports(exclude map[string]bool) {
	pending, err := s.store.UnconfirmedReportsAll()
	if err != nil {
		s.logger.Printf("启动扫描未确认补报失败: %v", err)
		return
	}
	for _, r := range pending {
		if exclude[r.JobItemID] {
			continue
		}
		s.mu.Lock()
		_, active := s.jobs[r.JobItemID]
		s.mu.Unlock()
		if active {
			continue
		}
		job, ok, err := s.store.Job(r.JobItemID)
		if err != nil {
			s.logger.Printf("启动扫描补报 %s 读取任务 %s 失败: %v", r.ReportID, r.JobItemID, err)
			continue
		}
		if !ok || strings.TrimSpace(job.ReportToID) == "" {
			s.logger.Printf("补报 L2 缺口：启动扫描发现任务 %s 的未确认补报 %s（seq=%d）但没有补报目标，无法重发",
				r.JobItemID, r.ReportID, r.ReportSeq)
			continue
		}
		lock := s.reportMutex(job.ItemID)
		lock.Lock()
		fresh, found, err := s.store.Report(r.ReportID)
		if err == nil && found && fresh.State == store.ReportStateUnconfirmed {
			res := s.retryStoredReportLocked(job.ReportToID, fresh)
			if res.Err != nil {
				s.logger.Printf("启动恢复终报/遗留补报 %s（任务 %s）未完成: %v", r.ReportID, r.JobItemID, res.Err)
			}
		}
		lock.Unlock()
	}
	watermarks, err := s.store.UnestablishedReportWatermarks()
	if err != nil {
		s.logger.Printf("启动扫描旧任务前探水线失败: %v", err)
		return
	}
	for _, wm := range watermarks {
		if exclude[wm.JobItemID] {
			continue
		}
		s.mu.Lock()
		_, active := s.jobs[wm.JobItemID]
		s.mu.Unlock()
		if active {
			continue
		}
		job, ok, err := s.store.Job(wm.JobItemID)
		if err != nil {
			s.logger.Printf("启动续探读取任务 %s 失败: %v", wm.JobItemID, err)
			continue
		}
		if !ok || strings.TrimSpace(job.ReportToID) == "" {
			s.logger.Printf("补报 L2 缺口：启动续探发现旧任务 %s 的未建立水线（max_seq=%d）但没有补报目标，无法继续前探",
				wm.JobItemID, wm.MaxSeq)
			continue
		}
		lock := s.reportMutex(job.ItemID)
		lock.Lock()
		s.continueLegacyProbeIfNeededLocked(job.ItemID, job.ReportToID)
		lock.Unlock()
	}
}

func (s *Server) prepareTerminalReportLocked(j *runningJob, target, phase, text string, finish *store.ReportFinish) (store.Report, bool, error) {
	meta := s.reportMetaFor(j, phase, text, true)
	_, probeLimit, _ := s.reportPolicyValue()
	wm, ok, err := s.store.ReportWatermark(j.id)
	if err != nil {
		return store.Report{}, false, fmt.Errorf("读取任务 %s 的补报水线失败: %w", j.id, err)
	}
	if ok {
		seq, err := reportSeqInt(wm.MaxSeq)
		if err != nil {
			return store.Report{}, false, err
		}
		j.reportSeq = seq
	}
	if ok && !wm.Established {
		reports, err := s.store.ReportsForJob(j.id)
		if err != nil {
			return store.Report{}, true, fmt.Errorf("读取旧任务 %s 的前探候选失败: %w", j.id, err)
		}
		if len(reports) > 0 {
			latest := reports[len(reports)-1]
			switch latest.State {
			case store.ReportStateUnconfirmed:
				res := s.retryStoredReportLocked(target, latest)
				if res.Err != nil {
					return store.Report{}, true, fmt.Errorf("重发旧任务 %s 的前探候选失败: %w", j.id, res.Err)
				}
				if res.Report.State != store.ReportStateConfirmed && res.Report.State != store.ReportStateFailed {
					return store.Report{}, true, fmt.Errorf("旧任务 %s 的前探候选仍为 %s，终报不换新序号", j.id, res.Report.State)
				}
				wm, ok, err = s.store.ReportWatermark(j.id)
				if err != nil {
					return store.Report{}, true, fmt.Errorf("读取旧任务 %s 的水线失败: %w", j.id, err)
				}
				if ok {
					seq, err := reportSeqInt(wm.MaxSeq)
					if err != nil {
						return store.Report{}, false, err
					}
					j.reportSeq = seq
				}
			case store.ReportStateDeliveryUnknown:
				return store.Report{}, true, fmt.Errorf("旧任务 %s 的前探候选投递未知，终报停止前探", j.id)
			}
		}
	}
	probe := !ok || !wm.Established
	if probe && ok && wm.MaxSeq >= int64(probeLimit) {
		return store.Report{}, true, fmt.Errorf("旧任务 %s 有界前探已达上限 M=%d", j.id, probeLimit)
	}
	nextSeq := int64(1)
	if ok {
		if wm.MaxSeq >= reportsig.MaxReportSeq {
			return store.Report{}, probe, fmt.Errorf("任务 %s 的补报水线已达上限 %d", j.id, reportsig.MaxReportSeq)
		}
		nextSeq = wm.MaxSeq + 1
	}
	out, err := s.allocateFreshReportLocked(meta, nextSeq, finish)
	if err != nil {
		return store.Report{}, probe, err
	}
	j.reportSeq = int(out.ReportSeq)
	return out, probe, nil
}

func (s *Server) finishStoredPausedCancel(job store.Job, counts map[string]int) {
	rj := &runningJob{
		id: job.ItemID, service: job.Service, action: job.Action, caller: job.Caller, trace: job.Trace,
		kind: kindOf(job.Kind), callID: job.CallID, cancelled: true,
		ok: counts[payloads.BatchItemOK], failed: counts[payloads.BatchItemFailed], skipped: counts[payloads.BatchItemSkipped],
		keyTotal: job.KeyTotal, keyDone: job.KeyDone, failures: map[string][]string{},
		reportMu: s.reportMutex(job.ItemID),
	}
	if strings.TrimSpace(job.ReportToID) != "" {
		rj.ledger = true
		rj.reportTo = spv2.Ref{Kind: job.ReportToKind, ID: job.ReportToID}
	} else {
		rj.reportTo = spv2.ServiceRef(job.Caller)
	}
	s.finishJob(rj)
}
