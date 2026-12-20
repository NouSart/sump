package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/vmihailenco/msgpack/v5"
)

const reportSourceService = "mcp"

type reportSigner func(reportsig.RawFields, string, []byte) (reportsig.Envelope, error)

func defaultReportSigner(raw reportsig.RawFields, role string, seed []byte) (reportsig.Envelope, error) {
	return reportsig.Sign(raw, role, seed)
}

type fixedLedgerReport struct {
	target    string
	trace     string
	callID    string
	reportID  string
	reportSeq int
	wire      msgpack.RawMessage
}

func (s *Server) prepareLedgerReport(route *importRoute, report protocol.AsyncResultPayload) (*fixedLedgerReport, error) {
	if route == nil || !route.ledger || strings.TrimSpace(route.reportTo.ID) == "" {
		return nil, errors.New("非账本异步导入补报不得签发账本信封")
	}
	report.ReportID = protocol.NewID()
	report.ReportSeq = route.nextReportSeq()
	raw := reportsig.RawFields{
		Work:          route.trace,
		CallID:        route.callID,
		SourceService: reportSourceService,
		ReportID:      report.ReportID,
		ReportSeq:     int64(report.ReportSeq),
		RemoteItemID:  report.ItemID,
		RawPhase:      report.Phase,
		Final:         report.Final,
		Text:          report.Text,
		Data:          append([]byte(nil), report.Data...),
	}
	report.Data = raw.Data
	env, err := s.signLedgerReport(raw)
	if err != nil {
		return nil, fmt.Errorf("MCP 账本补报 %s（report_id=%s, report_seq=%d）签发失败: %w",
			report.ItemID, report.ReportID, report.ReportSeq, err)
	}
	report.SigAlg, report.SignerKeyFP, report.Sig = env.SigAlg, env.SignerKeyFP, env.Sig
	wire, err := protocol.EncodePayload(report)
	if err != nil {
		return nil, fmt.Errorf("MCP 账本补报 %s（report_id=%s, report_seq=%d）编码失败: %w",
			report.ItemID, report.ReportID, report.ReportSeq, err)
	}
	return &fixedLedgerReport{
		target:    route.reportTo.ID,
		trace:     route.trace,
		callID:    route.callID,
		reportID:  report.ReportID,
		reportSeq: report.ReportSeq,
		wire:      append(msgpack.RawMessage(nil), wire...),
	}, nil
}

func (s *Server) signLedgerReport(raw reportsig.RawFields) (reportsig.Envelope, error) {
	seed, err := s.svc.PrivateKeySeed()
	if err != nil {
		return reportsig.Envelope{}, fmt.Errorf("读取服务签名密钥失败: %w", err)
	}
	defer clear(seed)
	sign := defaultReportSigner
	if s.asyncImports != nil && s.asyncImports.signReport != nil {
		sign = s.asyncImports.signReport
	}
	env, err := sign(raw, reportsig.RoleOwnerTool, seed)
	if err != nil {
		return reportsig.Envelope{}, err
	}
	if err := env.ValidateShape(); err != nil {
		return reportsig.Envelope{}, err
	}
	return env, nil
}

func (s *Server) deliverLedgerReport(ctx context.Context, r *fixedLedgerReport) (msgpack.RawMessage, error) {
	return s.svc.CallWithHeader(ctx, r.target, "report_result", r.wire, r.trace,
		service.CallHeader{CallID: r.callID})
}
