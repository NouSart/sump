package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

const (
	reportReasonInboundStampMissing    = "inbound_stamp_missing"
	reportReasonInboundStampMismatch   = "inbound_stamp_mismatch"
	reportReasonSignatureMissing       = "signature_missing"
	reportReasonSignatureMalformed     = "signature_malformed"
	reportReasonSignatureInvalid       = "signature_invalid"
	reportReasonSourceUnauthorized     = "report_source_unauthorized"
	reportReasonKeyUnavailable         = "key_unavailable"
	reportReasonKeyChangedUnverifiable = "key_changed_unverifiable"
	reportReasonUnsupportedContentType = "unsupported_content_type"
	reportReasonReportDataMalformed    = "report_data_malformed"
	reportReasonReportShapeInvalid     = "report_shape_invalid"
	reportUnknownClass                 = "unknown"

	reportInboundRejectedMetric          = "sump_report_inbound_rejected_total"
	reportInboundUnknownMetric           = "sump_report_inbound_unknown_total"
	reportInboundUnknownSuppressedMetric = "sump_report_inbound_unknown_suppressed_total"
	reportInboundAcceptedMetric          = "sump_report_inbound_accepted_total"
)

type reportCandidate struct {
	Work           string
	CallID         string
	SourceService  string
	SourceKind     string
	ReportID       string
	ReportSeq      int64
	RemoteItemID   string
	RawPhase       string
	Final          bool
	RawText        string
	Data           []byte
	BodySHA256     string
	DataWireSHA256 string
}

func (c reportCandidate) signatureFields() reportsig.RawFields {
	return reportsig.RawFields{
		Work:          c.Work,
		CallID:        c.CallID,
		SourceService: c.SourceService,
		ReportID:      c.ReportID,
		ReportSeq:     c.ReportSeq,
		RemoteItemID:  c.RemoteItemID,
		RawPhase:      c.RawPhase,
		Final:         c.Final,
		Text:          c.RawText,
		Data:          append([]byte(nil), c.Data...),
	}
}

type reportAdmissionRequest struct {
	Method    string
	Candidate reportCandidate
	Envelope  reportsig.Envelope
}

type reportAdmission struct {
	Candidate          reportCandidate
	Work               spv2.Work
	Call               store.CallRow
	LedgerOK           bool
	Phase              string
	Content            string
	Meta               string
	Provenance         string
	SigAlg             string
	SignerKeyFP        string
	Sig                []byte
	InboundWitnessJSON string
}

type reportAdmissionResult struct {
	Result      protocol.StoreResult
	Admission   *reportAdmission
	NotifyAgent bool
	Correction  bool
}

func reportCandidateFromResult(call *spv2.Call, p protocol.AsyncResultPayload) reportCandidate {
	return reportCandidate{
		Work:           call.Frame.Work,
		CallID:         call.Frame.CallID,
		ReportID:       p.ReportID,
		ReportSeq:      int64(p.ReportSeq),
		RemoteItemID:   p.ItemID,
		RawPhase:       p.Phase,
		Final:          p.Final,
		RawText:        p.Text,
		Data:           append([]byte(nil), p.Data...),
		BodySHA256:     reportsig.TextSHA256(p.Text),
		DataWireSHA256: reportsig.DataWireSHA256(p.Data),
	}
}

func reportCandidateFromStore(p *protocol.StorePayload) reportCandidate {
	r := p.Report
	return reportCandidate{
		Work:           p.Work,
		CallID:         r.CallID,
		SourceService:  r.SourceService,
		ReportID:       r.ReportID,
		ReportSeq:      r.ReportSeq,
		RemoteItemID:   r.RemoteItemID,
		RawPhase:       r.Phase,
		Final:          r.Final,
		RawText:        p.Content,
		Data:           append([]byte(nil), r.Data...),
		BodySHA256:     reportsig.TextSHA256(p.Content),
		DataWireSHA256: reportsig.DataWireSHA256(r.Data),
	}
}

func reportEnvelopeFromResult(p protocol.AsyncResultPayload) reportsig.Envelope {
	return reportsig.Envelope{SigAlg: p.SigAlg, SignerKeyFP: p.SignerKeyFP, Sig: append([]byte(nil), p.Sig...)}
}

func reportEnvelopeFromStore(sig *protocol.ReportSignature) reportsig.Envelope {
	if sig == nil {
		return reportsig.Envelope{}
	}
	return reportsig.Envelope{SigAlg: sig.SigAlg, SignerKeyFP: sig.SignerKeyFP, Sig: append([]byte(nil), sig.Sig...)}
}

func requireMsgPackCall(call *spv2.Call) error {
	if call == nil {
		return spv2.ErrCode(spv2.CodeInvalidArgument, "补报调用为空", false, map[string]any{"reason": reportReasonInboundStampMismatch})
	}
	if call.Frame.ContentType == "" || call.Frame.ContentType == spv2.ContentTypeMsgPack {
		return nil
	}
	return spv2.ErrCode(spv2.CodeInvalidArgument, "补报入口只接受 MsgPack 帧，收到 content_type="+call.Frame.ContentType, false,
		map[string]any{"reason": reportReasonUnsupportedContentType})
}

func (s *Server) reportRejected(err error) (reportAdmissionResult, error) {
	if reg := s.Metrics(); reg != nil {
		reg.Counter(reportInboundRejectedMetric, "补报入站硬拒次数", nil, 1)
	}
	return reportAdmissionResult{}, err
}

func (s *Server) reportAccepted() {
	if reg := s.Metrics(); reg != nil {
		reg.Counter(reportInboundAcceptedMetric, "补报入站接受次数", nil, 1)
	}
}

func reportRejectError(code, reason, message string) error {
	return spv2.ErrCode(code, message, false, map[string]any{"reason": reason})
}

func validateReportStamp(ctx context.Context, call *spv2.Call, req reportAdmissionRequest) (service.InboundStamp, error) {
	stamp, ok := service.InboundStampFrom(ctx)
	if !ok || stamp.AuthMode() == "" {
		return service.InboundStamp{}, reportRejectError(spv2.CodePermissionDenied, reportReasonInboundStampMissing, "补报准入缺少入站章")
	}
	mode := stamp.AuthMode()
	switch mode {
	case store.InboundAuthModeStrict:
		if !stamp.Authenticated() || stamp.PeerID() == "" {
			return service.InboundStamp{}, reportRejectError(spv2.CodePermissionDenied, reportReasonInboundStampMissing, "strict 补报缺少已认证的连接身份")
		}
	case store.InboundAuthModeOff:
		if stamp.Authenticated() || stamp.PeerID() != "" {
			return service.InboundStamp{}, reportRejectError(spv2.CodePermissionDenied, reportReasonInboundStampMismatch, "off 入站章不得取得 strict 认证身份")
		}
	default:
		return service.InboundStamp{}, reportRejectError(spv2.CodePermissionDenied, reportReasonInboundStampMismatch, "未知的入站认证模式")
	}
	if stamp.Method() != req.Method || call.Frame.Method != req.Method ||
		(req.Method != store.InboundMethodReportResult && req.Method != store.InboundMethodStore) {
		return service.InboundStamp{}, reportRejectError(spv2.CodePermissionDenied, reportReasonInboundStampMismatch, "入站章方法不属于当前补报入口")
	}
	if call.Frame.ID == "" || strings.TrimSpace(call.Frame.ID) != call.Frame.ID ||
		call.Frame.Work == "" || strings.TrimSpace(call.Frame.Work) != call.Frame.Work ||
		call.Frame.CallID == "" || strings.TrimSpace(call.Frame.CallID) != call.Frame.CallID {
		return service.InboundStamp{}, reportRejectError(spv2.CodeInvalidArgument, reportReasonInboundStampMismatch, "补报帧缺少规范的 frame/work/call_id")
	}
	if stamp.FrameID() != call.Frame.ID || stamp.WorkID() != call.Frame.Work || stamp.CallID() != call.Frame.CallID {
		return service.InboundStamp{}, reportRejectError(spv2.CodePermissionDenied, reportReasonInboundStampMismatch, "入站章与当次帧上下文不一致")
	}
	if req.Candidate.Work != stamp.WorkID() || req.Candidate.CallID != stamp.CallID() {
		return service.InboundStamp{}, reportRejectError(spv2.CodePermissionDenied, reportReasonInboundStampMismatch, "报告候选 work/call_id 与入站章不一致")
	}
	return stamp, nil
}

func (s *Server) authorizeReportSource(stamp service.InboundStamp, call *spv2.Call, w spv2.Work, row store.CallRow, req reportAdmissionRequest) (string, string, error) {
	cand := req.Candidate
	if stamp.AuthMode() == store.InboundAuthModeStrict {
		peer := stamp.PeerID()
		if peer == "" || strings.TrimSpace(peer) != peer {
			return "", "", reportRejectError(spv2.CodePermissionDenied, reportReasonSourceUnauthorized, "strict 补报来源身份不合法")
		}
		role := ""
		switch {
		case (call.Frame.From.Kind == "service" || call.Frame.From.Kind == "agent") && row.Sync && w.Agent.ID == peer:
			role = reportsig.RoleWorkAgent
		case call.Frame.From.Kind == "service" && row.Service == peer:
			role = reportsig.RoleOwnerTool
		default:
			return "", "", reportRejectError(spv2.CodePermissionDenied, reportReasonSourceUnauthorized, "strict 补报来源既不是受理服务也不是该 work 的同步 agent")
		}
		if req.Method == store.InboundMethodStore && cand.SourceService != peer {
			return "", "", reportRejectError(spv2.CodePermissionDenied, reportReasonSourceUnauthorized, "store+Report 的 source_service 与可信连接身份不一致")
		}
		return role, peer, nil
	}
	kind := call.Frame.From.Kind
	if kind != "service" && kind != "agent" {
		return "", "", reportRejectError(spv2.CodePermissionDenied, reportReasonSourceUnauthorized, "补报调用方必须是服务或 agent")
	}
	claimed := stamp.ClaimedID()
	if strings.TrimSpace(claimed) == "" {
		return "", "", reportRejectError(spv2.CodePermissionDenied, reportReasonSourceUnauthorized, "off 补报缺少自称身份")
	}
	role := ""
	switch {
	case row.Sync && strings.TrimSpace(w.Agent.ID) == strings.TrimSpace(claimed):
		role = reportsig.RoleWorkAgent
	case kind == "service" && strings.TrimSpace(row.Service) == strings.TrimSpace(claimed):
		role = reportsig.RoleOwnerTool
	default:
		return "", "", reportRejectError(spv2.CodePermissionDenied, reportReasonSourceUnauthorized, "off 自称身份不是受理服务或同步 agent")
	}
	if req.Method == store.InboundMethodStore && cand.SourceService != claimed {
		return "", "", reportRejectError(spv2.CodePermissionDenied, reportReasonSourceUnauthorized, "off store+Report 的 source_service 与自称身份不一致")
	}
	return role, claimed, nil
}

func (s *Server) rosterReportPublicKey(peer string) ([]byte, string, error) {
	var cardPub string
	found := false
	for _, card := range s.Roster() {
		if card.Name == peer {
			found = true
			cardPub = card.Pubkey
			break
		}
	}
	if !found || cardPub == "" {
		return nil, "", fmt.Errorf("名册中无 %q 的公钥", peer)
	}
	pub, err := base64.RawURLEncoding.DecodeString(cardPub)
	if err != nil {
		return nil, "", fmt.Errorf("名册公钥不是无填充 base64url: %w", err)
	}
	if len(pub) != 32 {
		return nil, "", fmt.Errorf("名册公钥不是 32 字节原始 Ed25519 公钥")
	}
	fp, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		return nil, "", err
	}
	return pub, fp, nil
}

func (s *Server) recordUnknownReport(ctx context.Context, stamp service.InboundStamp, cand reportCandidate, env reportsig.Envelope, role, reason, rosterFP string) (reportAdmissionResult, error) {
	now := s.now()
	audit, err := s.cfg.Store.RecordReportAdmissionUnknown(ctx, store.UnknownAdmissionInput{
		Now:            now,
		AuthMode:       stamp.AuthMode(),
		Authenticated:  stamp.Authenticated(),
		PeerID:         stamp.PeerID(),
		ClaimedID:      stamp.ClaimedID(),
		Method:         stamp.Method(),
		FrameID:        stamp.FrameID(),
		StampWorkID:    stamp.WorkID(),
		StampCallID:    stamp.CallID(),
		Work:           cand.Work,
		CallID:         cand.CallID,
		SourceKind:     role,
		SourceService:  cand.SourceService,
		ReportID:       cand.ReportID,
		ReportSeq:      cand.ReportSeq,
		RemoteItemID:   cand.RemoteItemID,
		RawPhase:       cand.RawPhase,
		Final:          cand.Final,
		RawTextSHA256:  cand.BodySHA256,
		DataWireSHA256: cand.DataWireSHA256,
		Data:           append([]byte(nil), cand.Data...),
		Sig:            append([]byte(nil), env.Sig...),
		ClaimedFP:      env.SignerKeyFP,
		RosterFP:       rosterFP,
		Reason:         reason,
		Class:          reportUnknownClass,
	})
	if err != nil {
		return reportAdmissionResult{}, spv2.ErrCode(spv2.CodeInternal, "记录补报不可核验审计失败: "+err.Error(), true, nil)
	}
	if reg := s.Metrics(); reg != nil {
		reg.Counter(reportInboundUnknownMetric, "补报入站不可核验次数", nil, 1)
		if audit.Outcome == store.UnknownAdmissionThrottled {
			reg.Counter(reportInboundUnknownSuppressedMetric, "补报未知审计因限额抑制落盘次数", nil, 1)
		}
	}
	return reportAdmissionResult{}, spv2.ErrCode(spv2.CodeUnavailable, "补报来源当前无法核验: "+reason, true,
		map[string]any{"reason": reason, "class": reportUnknownClass})
}

func validateAdmittedReportShape(cand reportCandidate, method string) error {
	if cand.ReportID == "" || strings.TrimSpace(cand.ReportID) != cand.ReportID {
		return reportRejectError(spv2.CodeInvalidArgument, reportReasonReportShapeInvalid, "report_result: report_id 必填且不得带首尾空白")
	}
	if cand.SourceService == "" || strings.TrimSpace(cand.SourceService) != cand.SourceService {
		return reportRejectError(spv2.CodeInvalidArgument, reportReasonSourceUnauthorized, "补报 source_service 不得为空或带首尾空白")
	}
	if cand.ReportSeq < 1 || cand.ReportSeq > reportsig.MaxReportSeq {
		return reportRejectError(spv2.CodeInvalidArgument, reportReasonReportShapeInvalid, "report_seq 必须从 1 开始且不超过 2^53-1")
	}
	if len(cand.RemoteItemID) > 512 {
		return spv2.ErrCode(spv2.CodeInvalidArgument, "store: 补报 report.remote_item_id 超长", false, nil)
	}
	if method == store.InboundMethodReportResult {
		if strings.TrimSpace(cand.RemoteItemID) == "" || strings.TrimSpace(cand.RawPhase) == "" {
			return spv2.ErrCode(spv2.CodeInvalidArgument, "report_result: item_id 与 phase 必填", false, nil)
		}
	}
	return nil
}

func reportPresentation(row store.CallRow, cand reportCandidate) (string, string, error) {
	content, truncated := clampReportText(cand.RawText)
	fields := map[string]any{
		"tool": row.Service, "call_id": cand.CallID, "item_id": cand.RemoteItemID, "phase": cand.RawPhase,
	}
	if truncated {
		fields["truncated"] = true
		fields["full_chars"] = len([]rune(cand.RawText))
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return "", "", err
	}
	return content, string(raw), nil
}

func (s *Server) admitReport(ctx context.Context, call *spv2.Call, req reportAdmissionRequest) (reportAdmissionResult, error) {
	if err := requireMsgPackCall(call); err != nil {
		return s.reportRejected(err)
	}
	if s == nil || s.cfg.Store == nil {
		return s.reportRejected(spv2.ErrCode(spv2.CodeInternal, "补报准入缺少会话存储", false, nil))
	}
	stamp, err := validateReportStamp(ctx, call, req)
	if err != nil {
		return s.reportRejected(err)
	}
	if req.Method == store.InboundMethodStore {
		if _, err := s.authorizeTargetWork(ctx, req.Candidate.Work, s.callerOf(call), "store", protocol.CapSessionWrite); err != nil {
			return s.reportRejected(err)
		}
	}
	w, err := s.cfg.Store.GetWork(ctx, req.Candidate.Work)
	if err != nil {
		return s.reportRejected(mapCallError(err))
	}
	row, err := s.cfg.Store.GetCallMeta(ctx, req.Candidate.CallID)
	if err != nil {
		return s.reportRejected(mapCallError(err))
	}
	if strings.TrimSpace(row.Work) != req.Candidate.Work {
		return s.reportRejected(reportRejectError(spv2.CodePermissionDenied, reportReasonSourceUnauthorized, "补报 call 与帧头 work 不一致"))
	}
	role, source, err := s.authorizeReportSource(stamp, call, w, row, req)
	if err != nil {
		return s.reportRejected(err)
	}
	cand := req.Candidate
	cand.SourceKind = role
	cand.SourceService = source
	req.Candidate = cand
	if err := validateAdmittedReportShape(cand, req.Method); err != nil {
		return s.reportRejected(err)
	}
	if _, err := reportsig.DecodeDataTag(cand.Data); err != nil {
		return s.reportRejected(reportRejectError(spv2.CodeInvalidArgument, reportReasonReportDataMalformed, err.Error()))
	}
	witnessJSONRaw, err := json.Marshal(store.InboundWitness{
		AuthMode: stamp.AuthMode(), Authenticated: stamp.Authenticated(), PeerID: stamp.PeerID(), ClaimedID: stamp.ClaimedID(),
		Method: stamp.Method(), FrameID: stamp.FrameID(), WorkID: stamp.WorkID(), CallID: stamp.CallID(),
	})
	if err != nil {
		return s.reportRejected(spv2.ErrCode(spv2.CodeInternal, "编码补报入站见证失败: "+err.Error(), false, nil))
	}

	admission := &reportAdmission{Candidate: cand, Work: w, Call: row, InboundWitnessJSON: string(witnessJSONRaw)}
	env := req.Envelope
	if stamp.AuthMode() == store.InboundAuthModeOff {
		if !env.IsMissing() {
			if err := env.ValidateShape(); err != nil {
				return s.reportRejected(reportRejectError(spv2.CodeInvalidArgument, reportReasonSignatureMalformed, err.Error()))
			}
		}
		admission.Provenance = store.ProvenanceUnsignedSelfReport
	} else {
		if env.IsMissing() {
			return s.reportRejected(reportRejectError(spv2.CodePermissionDenied, reportReasonSignatureMissing, "strict 补报缺少签名信封"))
		}
		if err := env.ValidateShape(); err != nil {
			return s.reportRejected(reportRejectError(spv2.CodeInvalidArgument, reportReasonSignatureMalformed, err.Error()))
		}
		pub, rosterFP, keyErr := s.rosterReportPublicKey(stamp.PeerID())
		if keyErr != nil {
			return s.recordUnknownReport(ctx, stamp, cand, env, role, reportReasonKeyUnavailable, rosterFP)
		}
		if env.SignerKeyFP != rosterFP {
			return s.recordUnknownReport(ctx, stamp, cand, env, role, reportReasonKeyChangedUnverifiable, rosterFP)
		}
		if err := reportsig.Verify(pub, cand.signatureFields(), role, env); err != nil {
			return s.reportRejected(reportRejectError(spv2.CodePermissionDenied, reportReasonSignatureInvalid, err.Error()))
		}
		admission.Provenance = store.ProvenanceSignedVerified
		admission.SigAlg = env.SigAlg
		admission.SignerKeyFP = env.SignerKeyFP
		admission.Sig = append([]byte(nil), env.Sig...)
	}
	opt := storeV2Options{report: admission}
	ledgerOK := true
	phase := cand.RawPhase
	if req.Method == store.InboundMethodReportResult {
		var mapped string
		mapped, ledgerOK = ledgerPhaseOf(cand.RawPhase, cand.Final)
		// 先验签、核对来源，再翻译。调用类型与受理方均以账本为准。
		opt.wakePolicy = row.Wake
		if role == reportsig.RoleOwnerTool && !row.Sync && row.Mode == store.CallModeOnce && cand.Final &&
			strings.EqualFold(strings.TrimSpace(cand.RawPhase), store.CallReasonOutcomeUnknown) {
			mapped, ledgerOK = store.CallReasonOutcomeUnknown, true
		}
		if ledgerOK {
			phase = mapped
		} else {
			phase = strings.TrimSpace(cand.RawPhase)
		}
	}
	admission.LedgerOK = ledgerOK
	admission.Phase = phase
	opt.unledgeredReport = !ledgerOK
	if req.Method == store.InboundMethodReportResult && ledgerOK &&
		(strings.EqualFold(strings.TrimSpace(cand.RawPhase), "completed") || phase == store.CallReasonOutcomeUnknown) {
		opt.translatedPhase = phase
	}
	res, err := s.recordStoreV2With(nil, opt)
	if err != nil {
		return s.reportRejected(err)
	}
	if !res.Deduped {
		s.reportAccepted()
	} else if opt.translatedPhase != "" {
		// 旧回执可能只存过消息。重放不回填结果，不据新词表推断旧账。
		admission.LedgerOK = res.Ledgered
	}
	return reportAdmissionResult{
		Result:    protocol.StoreResult{ItemID: res.ItemID, Seq: res.Seq, Deduped: res.Deduped},
		Admission: admission, NotifyAgent: res.NotifyAgent, Correction: res.Correction,
	}, nil
}

func canonicalReportStorePayload(adm *reportAdmission) (*protocol.StorePayload, error) {
	if adm == nil {
		return nil, spv2.ErrCode(spv2.CodeInternal, "补报规范载荷缺少准入结果", false, nil)
	}
	if strings.TrimSpace(adm.Call.ConversationID) == "" {
		return nil, reportRejectError(spv2.CodeInvalidArgument, reportReasonReportShapeInvalid,
			"补报 call "+adm.Call.ID+" 无会话归属（账本 conversation_id 为空），拒绝入账")
	}
	c := adm.Candidate
	content, meta, err := reportPresentation(adm.Call, c)
	if err != nil {
		return nil, spv2.ErrCode(spv2.CodeInternal, "编码补报 meta 失败: "+err.Error(), false, nil)
	}
	return &protocol.StorePayload{
		ConversationID: adm.Call.ConversationID,
		Work:           strings.TrimSpace(c.Work),
		TaskID:         adm.Call.Task,
		Boss:           adm.Work.Entry.ID,
		Role:           "tool",
		Kind:           "tool_result",
		Content:        content,
		Meta:           meta,
		ClientItemID:   "report:" + c.SourceService + ":" + c.ReportID,
		Visibility:     "work",
		Report: &protocol.StoreReport{
			SourceService: c.SourceService,
			ReportID:      c.ReportID,
			ReportSeq:     c.ReportSeq,
			CallID:        c.CallID,
			Phase:         adm.Phase,
			Final:         c.Final,
			Data:          append([]byte(nil), c.Data...),
			RemoteItemID:  c.RemoteItemID,
		},
		Wake: false,
	}, nil
}
