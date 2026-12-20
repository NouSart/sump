package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/vmihailenco/msgpack/v5"
)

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

func (s *Server) prepareLedgerReport(t *timing, p protocol.AsyncResultPayload) (*fixedLedgerReport, error) {
	if t == nil || !t.ledger {
		return nil, errors.New("非账本计时补报不得签发账本信封")
	}
	p.ReportID = protocol.NewID()
	p.ReportSeq = t.nextReportSeq()
	raw := reportsig.RawFields{
		Work:          t.trace,
		CallID:        t.callID,
		SourceService: s.cfg.Name,
		ReportID:      p.ReportID,
		ReportSeq:     int64(p.ReportSeq),
		RemoteItemID:  p.ItemID,
		RawPhase:      p.Phase,
		Final:         p.Final,
		Text:          p.Text,
		Data:          append([]byte(nil), p.Data...),
	}
	p.Data = raw.Data
	env, err := s.signLedgerReport(raw)
	if err != nil {
		return nil, fmt.Errorf("计时 %s 的账本补报 %s（report_id=%s, report_seq=%d）签发失败: %w",
			p.ItemID, p.Phase, p.ReportID, p.ReportSeq, err)
	}
	p.SigAlg, p.SignerKeyFP, p.Sig = env.SigAlg, env.SignerKeyFP, env.Sig
	wire, err := protocol.EncodePayload(p)
	if err != nil {
		return nil, fmt.Errorf("计时 %s 的账本补报 %s（report_id=%s, report_seq=%d）编码失败: %w",
			p.ItemID, p.Phase, p.ReportID, p.ReportSeq, err)
	}
	return &fixedLedgerReport{
		target:    t.reportTo.ID,
		trace:     t.trace,
		callID:    t.callID,
		reportID:  p.ReportID,
		reportSeq: p.ReportSeq,
		wire:      append(msgpack.RawMessage(nil), wire...),
	}, nil
}

func (s *Server) signLedgerReport(raw reportsig.RawFields) (reportsig.Envelope, error) {
	seed, err := s.PrivateKeySeed()
	if err != nil {
		return reportsig.Envelope{}, fmt.Errorf("读取服务签名密钥失败: %w", err)
	}
	defer clear(seed)
	sign := s.signReport
	if sign == nil {
		sign = defaultReportSigner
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

func (s *Server) deliverLedgerReport(ctx context.Context, r *fixedLedgerReport) error {
	_, err := s.CallWithHeader(ctx, r.target, "report_result", r.wire, r.trace,
		service.CallHeader{CallID: r.callID})
	return err
}
