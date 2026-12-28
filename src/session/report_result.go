package session

// report_result：工具直报补报的入账入口（第三步 M1，S-001 §3.0 / §4.3 / §5.1）。
//
// 工具（受理方）按帧头把受理 / 进展 / 终态直接报给 session：帧头带 work 与 call_id，
// 载荷是 protocol.AsyncResultPayload（report_id 重试间稳定、report_seq 同一 call 内单调）。
// 本方法把补报翻译成与 reasoner 代写（relayAcceptance / relayReport）相同的 store 载荷，
// 走同一条入账路径（recordStoreV2 → store.RecordV2Atomic）：写一条带 report 的 tool 消息、
// 写 report_receipts、按 phase 推进 calls 行，全部在一个事务里。
//
// 按补报语义处理：
//   - phase 能映射到账本词汇（ledgerPhaseOf 为真）：全量入账——写消息、写 report_receipts、
//     推进 calls 行、按策略通知 agent，回执带 ledgered=true；
//   - 一次性异步调用的受理方明确报告最终观察 outcome_unknown 时，关联这条消息，
//     停止本地等待，远端执行维仍为 unknown；
//   - phase 在词汇外（如 batch 的进展类 progress）或 phase/final 不自洽：内容照旧交付
//     ——写消息（meta 里 phase 原样保留）、写 report_receipts（phase 原样落库）、按策略通知
//     agent，但 calls 行一个字段都不动（observe / exec / phase 保持原值），回执带
//     ledgered=false。这与 reasoner 代写路径遇到 errReportNotMappable 的取舍一致：
//     进展不能被丢掉，但也不写半真半假的状态。
//
// 鉴权（先于任何写入，拒绝零副作用）：
//   - 调用方必须是服务或 agent 身份（from.kind == service|agent 且 ID 非空）；
//   - 帧头 work 必须已登记；
//   - call_id 对应的 calls 行必须属于该 work，且满足其一：
//     a) calls.service == from.ID 且 from.kind == service——受理了这个调用的工具；
//     b) calls.sync == true 且 from.ID == works.agent_id——该 work 的 agent 为
//     同步调用补报（M2 S1c-1：同步工具由 agent 在本步内执行后走同一入账路径）。
//     异步调用仍只认受理方工具；其它来源一律 permission_denied。
//     身份取自帧头与账本（works.agent_id），不信载荷自报。
//
// 除此之外仍然拒绝的只有载荷形状：缺 work / call_id / item_id / phase / report_id，
// 或 report_seq 不从 1 开始（invalid_argument，零副作用）。
//
// 幂等：同 (work, source_service, report_id) 同载荷重放 → status=duplicate（不写第二条
// 消息、不再通知）；同键不同载荷 / 换 report_id 占同一 (call_id, report_seq) → conflict
// （沿用 report_receipts 的既有语义）。账本外的补报走同一套键，重放同样不重复入消息。
//
// each 按每条新补报登记触发。batch 须等本工作没有在途调用，已结束的工作不再唤醒。
// 触发与消息在同一事务提交，随后向 works.agent 发送 resume。通知失败不影响 recorded。
//
// 实况（M2 边界 3）：异步调用的非重复终态补报入账后，向 work 的入口推一条
// tool_result 实况（pushToolResultProgress，入口声明了 progress 才推）；
// 同步调用的 tool_result 由 reasoner 推，本服务不推——职责划分见 progress_push.go。

import (
	"context"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// reportNotifyFailureMetric 统计「入账成功但通知 agent 失败」的次数（低基数：不带标签）。
const reportNotifyFailureMetric = "sump_report_notify_failures_total"

// reportRecordMaxChars 与 reasoner 代写路径的 clampRecord 同口径（8000 字符）：
// 同一条工具输出经哪条路入账，落库的正文长度一致。
const reportRecordMaxChars = 8000

// reportResultReceipt 是 report_result 的回执：status=recorded（新入账）/ duplicate（重放）。
// item_id / seq 指向落库（或既有）的账本消息；ledgered 说明这条补报是否推进了 calls 行
// （false = 账本词汇外的进展类补报，只入消息）。
type reportResultReceipt struct {
	Status string `msgpack:"status" json:"status"`
	ItemID string `msgpack:"item_id,omitempty" json:"item_id,omitempty"`
	Seq    int64  `msgpack:"seq,omitempty" json:"seq,omitempty"`
	// Ledgered 对 duplicate 同样有效：同载荷重放映射结果不变（phase/final 参与 hash）。
	Ledgered bool `msgpack:"ledgered" json:"ledgered"`
}

// reportResultMethod 是 report_result 的服务卡声明（原生方法，不暴露给模型）。
func reportResultMethod() spv2.Method {
	return spv2.Method{
		Name:        "report_result",
		Description: "工具直报补报入账（受理/进展/终态；帧头带 work 与 call_id；受理该调用的服务可补报，同步调用（sync=true）也可由该 work 的 agent 补报；不暴露给模型）",
		Input: withDesc(objectSchema(map[string]any{
			"item_id": stringSchema(),
			"phase":   stringSchema(),
			"text":    stringSchema(),
			// data 是 owner 自定的 msgpack 透传字节（RawMessage），不限定形状——
			// 与 mcp 的 report_result 声明同口径（空 Schema = 任意类型）。
			"data":          map[string]any{},
			"final":         booleanSchema(),
			"report_id":     stringSchema(),
			"report_seq":    integerSchema(),
			"sig_alg":       stringSchema(),
			"signer_key_fp": stringSchema(),
			"sig":           map[string]any{},
		}, "phase", "report_id", "report_seq"), "{item_id, phase, text?, data?, final?, report_id, report_seq, sig_alg?, signer_key_fp?, sig?}（work 与 call_id 走帧头；report_id 重试间稳定，report_seq 同一 call 内从 1 单调；签名字段仅在 strict 入站启用）"),
		Output: withDesc(objectSchema(map[string]any{
			"status":   stringSchema(),
			"item_id":  stringSchema(),
			"seq":      integerSchema(),
			"ledgered": booleanSchema(),
		}, "status"), "{status: recorded|duplicate, item_id, seq, ledgered}（ledgered=false = 账本词汇外的补报只入消息；同键同载荷重放回 duplicate，不重复入账、不再通知）"),
	}
}

// 先回已提交的补报回执，后续单步推理由独立的 resume 驱动。
func (s *Server) nativeReportResult(ctx context.Context, call *spv2.Call) error {
	out, notify, err := s.prepareReport(ctx, call)
	if err != nil {
		return replyCallsError(call, err)
	}
	return replyBeforeNotify(call, out, notify)
}

func (s *Server) prepareReport(ctx context.Context, call *spv2.Call) (reportResultReceipt, func(), error) {
	if err := requireMsgPackCall(call); err != nil {
		return reportResultReceipt{}, nil, err
	}
	var p protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(call.Frame.Body, &p); err != nil {
		return reportResultReceipt{}, nil, callsError(spv2.CodeInvalidArgument, "report_result body 无效: "+err.Error())
	}
	adm, err := s.admitReport(ctx, call, reportAdmissionRequest{
		Method:    store.InboundMethodReportResult,
		Candidate: reportCandidateFromResult(call, p),
		Envelope:  reportEnvelopeFromResult(p),
	})
	if err != nil {
		return reportResultReceipt{}, nil, err
	}
	a, res := adm.Admission, adm.Result
	out := reportResultReceipt{Status: "recorded", ItemID: res.ItemID, Seq: res.Seq, Ledgered: a.LedgerOK}
	if res.Deduped {
		out.Status = "duplicate"
		return out, nil, nil
	}
	if !a.LedgerOK {
		s.logger.Printf("report_result: phase=%q final=%v 只入消息不推进账本（work=%s call=%s）",
			a.Candidate.RawPhase, p.Final, a.Candidate.Work, a.Candidate.CallID)
	}
	if a.LedgerOK && p.Final && !a.Call.Sync && !adm.Correction {
		s.pushToolResultProgress(a.Work, a.Call.ConversationID, a.Call.Task, res.Seq, a.Content, a.Meta)
	}
	if !adm.NotifyAgent {
		return out, nil, nil
	}
	return out, func() {
		s.notifyAgentResume(a.Work, a.Candidate.Work, a.Candidate.SourceService, a.Candidate.CallID, a.Phase, a.Content, res.ItemID, p)
	}, nil
}

// notifyAgentResume 向 works.agent 的服务发一帧 resume（经名册解析，不硬编码服务名）。
// source 是帧头身份（与入账的 report_receipts.source_service 一致）；phase 与
// report_receipts 落库的那个值一致（账本内=翻译后的词汇，账本外=owner 原样 phase）。
// 同步发送、独立超时：入账已提交，通知是入账后的 best-effort 唤醒——失败只记日志与指标。
func (s *Server) notifyAgentResume(w spv2.Work, work, source, callID, phase, text, itemID string, p protocol.AsyncResultPayload) {
	payload := protocol.ResumePayload{
		Work:    work,
		Trigger: protocol.Trigger{Kind: "report", Item: itemID},
		Report: &protocol.ResumeReport{
			SourceService: source,
			RemoteItemID:  p.ItemID,
			CallID:        callID,
			Phase:         phase,
			Text:          text,
			Data:          resumeReportData(p.Data),
			Final:         p.Final,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.Call(ctx, w.Agent.ID, "resume", payload, work); err != nil {
		s.logger.Printf("report_result: 通知 agent %s 失败（入账不受影响）: work=%s call=%s: %v",
			w.Agent.ID, work, callID, err)
		if reg := s.Metrics(); reg != nil {
			reg.Counter(reportNotifyFailureMetric, "补报入账后通知 agent 失败的次数", nil, 1)
		}
	}
}

// ledgerPhaseOf 将工具补报转换为执行状态。completed 只有在 final 为真时才表示成功。
// 最终观察 outcome_unknown 依赖调用类型和发送方，由 admitReport 分开处理。
func ledgerPhaseOf(ownerPhase string, final bool) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(ownerPhase)) {
	case "accepted":
		if final {
			return "", false
		}
		return "accepted", true
	case "approved":
		if final {
			return "", false
		}
		return "approved", true
	case "rejected":
		if !final {
			return "", false
		}
		return "failed", true
	case "done", "completed":
		if !final {
			return "", false
		}
		return "done", true
	case "failed":
		if !final {
			return "", false
		}
		return "failed", true
	case "timeout":
		if !final {
			return "", false
		}
		return "timeout", true
	// timer 用 "canceled"（一个 l），账本词汇是 "cancelled"（两个 l）；同一件事一个落点。
	case "canceled", "cancelled":
		if !final {
			return "", false
		}
		return "cancelled", true
	}
	return "", false
}

// clampReportText 截断过长正文（按字符切，不切坏 UTF-8），与 reasoner clampRecord 同口径。
func clampReportText(text string) (string, bool) {
	runes := []rune(text)
	if len(runes) <= reportRecordMaxChars {
		return text, false
	}
	return string(runes[:reportRecordMaxChars]), true
}

// resumeReportData 把补报 data（msgpack 透传字节）解成通知里的对象摘要；
// 空 / 非对象 / 解不出时返回 nil——权威字节仍在 report_receipts.data，通知不造第二份真相。
func resumeReportData(raw []byte) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := protocol.DecodeRaw(raw, &m); err != nil {
		return nil
	}
	return m
}
