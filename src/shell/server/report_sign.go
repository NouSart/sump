package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/shell/payloads"
	"github.com/NouSart/sump/spv2"
)

type reportCacheKey struct {
	work          string
	sourceService string
	callID        string
	reportID      string
}

type pendingReport struct {
	key     reportCacheKey
	header  service.CallHeader
	payload protocol.AsyncResultPayload
	raw     msgpack.RawMessage
}

func (j *job) cacheReport(report pendingReport) {
	j.reportCacheMu.Lock()
	defer j.reportCacheMu.Unlock()
	if j.reportCache == nil {
		j.reportCache = make(map[reportCacheKey]pendingReport)
	}
	j.reportCache[report.key] = report
}

func (j *job) cachedReport(key reportCacheKey) (pendingReport, bool) {
	j.reportCacheMu.Lock()
	defer j.reportCacheMu.Unlock()
	report, ok := j.reportCache[key]
	return report, ok
}

func (j *job) forgetReport(key reportCacheKey) {
	j.reportCacheMu.Lock()
	defer j.reportCacheMu.Unlock()
	delete(j.reportCache, key)
}

func (s *Server) buildReport(j *job, phase, text string, data payloads.ShellEventData) (pendingReport, error) {
	data.Approval = j.approval
	if j.approval != nil && (phase == "approved" || phase == "rejected") {
		text = fmt.Sprintf("[审批 %s / %s / 规则 %s] %s\n%s", j.approval.Decision, j.approval.ReasonCode, j.approval.PolicyVersion, j.approval.Feedback.Summary, text)
		if len(j.approval.Feedback.RuleIDs) > 0 {
			text += "\n命中规则：" + strings.Join(j.approval.Feedback.RuleIDs, ", ")
		}
		if len(j.approval.Feedback.Unknowns) > 0 {
			text += "\n未覆盖结构：" + strings.Join(j.approval.Feedback.Unknowns, ", ")
		}
	}
	p := protocol.AsyncResultPayload{ItemID: j.item, Phase: phase, Text: text, Final: isFinalPhase(phase)}
	if raw, err := protocol.EncodePayload(data); err == nil {
		p.Data = raw
	} else {
		s.logger.Printf("补报载荷编码失败（结构化补充丢弃）: %v", err)
	}
	key := reportCacheKey{work: j.trace, sourceService: s.cfg.Name, callID: j.callID}
	if j.ledgerCall {
		if j.trace == "" {
			return pendingReport{key: key}, errors.New("补报缺少 work，无法签名")
		}
		p.ReportID = protocol.NewID()
		p.ReportSeq = j.nextReportSeq()
		key.reportID = p.ReportID
		env, err := s.signReport(j, p)
		if err != nil {
			return pendingReport{key: key}, err
		}
		p.SigAlg, p.SignerKeyFP, p.Sig = env.SigAlg, env.SignerKeyFP, env.Sig
	}
	raw, err := protocol.EncodePayload(p)
	if err != nil {
		return pendingReport{key: key}, fmt.Errorf("补报载荷编码失败: %w", err)
	}
	return pendingReport{key: key, header: service.CallHeader{CallID: j.callID}, payload: p, raw: raw}, nil
}

func (s *Server) signReport(j *job, p protocol.AsyncResultPayload) (reportsig.Envelope, error) {
	if j.trace == "" {
		return reportsig.Envelope{}, errors.New("补报缺少 work，无法签名")
	}
	seed, err := s.PrivateKeySeed()
	if err != nil {
		return reportsig.Envelope{}, fmt.Errorf("加载报告签名密钥失败: %w", err)
	}
	env, signErr := reportsig.Sign(reportsig.RawFields{
		Work:          j.trace,
		CallID:        j.callID,
		SourceService: s.cfg.Name,
		ReportID:      p.ReportID,
		ReportSeq:     int64(p.ReportSeq),
		RemoteItemID:  p.ItemID,
		RawPhase:      p.Phase,
		Final:         p.Final,
		Text:          p.Text,
		Data:          p.Data,
	}, reportsig.RoleOwnerTool, seed)
	clear(seed)
	if signErr != nil {
		return reportsig.Envelope{}, fmt.Errorf("报告签名失败: %w", signErr)
	}
	return env, nil
}

func deliverFixedReport(ctx context.Context, raw msgpack.RawMessage, send func(msgpack.RawMessage) (msgpack.RawMessage, error)) error {
	delay := 50 * time.Millisecond
	for {
		reply, err := send(raw)
		if err != nil {
			return err
		}
		var receipt struct {
			Status string `msgpack:"status"`
		}
		if err := protocol.DecodeRaw(reply, &receipt); err != nil {
			return fmt.Errorf("反馈回执无效: %w", err)
		}
		if receipt.Status != "ignored" {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if delay < 400*time.Millisecond {
			delay *= 2
		}
	}
}

func isDefinitiveRejection(err error) bool {
	var spvErr *spv2.Error
	return errors.As(err, &spvErr) && !spvErr.Retryable
}

func (s *Server) recordReportGap(j *job, phase, reportID string, err error) {
	if reportID != "" {
		s.logger.Printf("L2 缺口: 补报 %s（phase=%s, report_id=%s）未确认送达，不补造成功: %v", j.item, phase, reportID, err)
	} else {
		s.logger.Printf("L2 缺口: 补报 %s（phase=%s）未能签名送达，不补造成功: %v", j.item, phase, err)
	}
	s.Report("shell_feedback", "L2 缺口：异步结果未确认送达；item="+j.item)
}
