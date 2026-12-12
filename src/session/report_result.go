package session

// report_result：工具直报补报的入账入口（第三步 M1，S-001 §3.0 / §4.3 / §5.1）。
//
// 工具（受理方）按帧头把受理 / 进展 / 终态直接报给 session：帧头带 work 与 call_id，
// 载荷是 protocol.AsyncResultPayload（report_id 重试间稳定、report_seq 同一 call 内单调）。
// 本方法把补报翻译成与 reasoner 代写（relayAcceptance / relayReport）相同的 store 载荷，
// 走同一条入账路径（recordStoreV2 → store.RecordV2Atomic）：写一条带 report 的 tool 消息、
// 写 report_receipts、按 phase 推进 calls 行，全部在一个事务里。
//
// 账本内 / 账本外两种补报：
//   - phase 能映射到账本词汇（ledgerPhaseOf 为真）：全量入账——写消息、写 report_receipts、
//     推进 calls 行、通知 agent，回执带 ledgered=true；
//   - phase 在词汇外（如 batch 的进展类 progress）或 phase/final 不自洽：内容照旧交付
//     ——写消息（meta 里 phase 原样保留）、写 report_receipts（phase 原样落库）、通知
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
// 通知（M1 与 M2 共用契约，见 protocol.ResumePayload）：每条非重复补报入账后，向
// works.agent 的服务（经名册解析）发一帧 resume，trigger.item = 刚写入的账本消息 id。
// work 已终态时只入账不通知（记日志）；通知失败只记日志与低基数指标，不影响回 recorded。
//
// 实况（M2 边界 3）：异步调用的非重复终态补报入账后，向 work 的入口推一条
// tool_result 实况（pushToolResultProgress，入口声明了 progress 才推）；
// 同步调用的 tool_result 由 reasoner 推，本服务不推——职责划分见 progress_push.go。

import (
	"context"
	"encoding/json"
	"fmt"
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
			"data":       map[string]any{},
			"final":      booleanSchema(),
			"report_id":  stringSchema(),
			"report_seq": integerSchema(),
		}, "phase", "report_id", "report_seq"), "{item_id, phase, text?, data?, final?, report_id, report_seq}（work 与 call_id 走帧头；report_id 重试间稳定，report_seq 同一 call 内从 1 单调）"),
		Output: withDesc(objectSchema(map[string]any{
			"status":   stringSchema(),
			"item_id":  stringSchema(),
			"seq":      integerSchema(),
			"ledgered": booleanSchema(),
		}, "status"), "{status: recorded|duplicate, item_id, seq, ledgered}（ledgered=false = 账本词汇外的补报只入消息；同键同载荷重放回 duplicate，不重复入账、不再通知）"),
	}
}

// nativeReportResult 是 /spv2 入口：解码 / 鉴权 / 入账都在 reportResult 里。
func (s *Server) nativeReportResult(ctx context.Context, call *spv2.Call) error {
	out, err := s.reportResult(ctx, call)
	if err != nil {
		return replyCallsError(call, err)
	}
	return call.Reply(out)
}

// reportResult 是共享实现（单测直接构造 *spv2.Call 打这里）。
func (s *Server) reportResult(ctx context.Context, call *spv2.Call) (reportResultReceipt, error) {
	var p protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(call.Frame.Body, &p); err != nil {
		return reportResultReceipt{}, callsError(spv2.CodeInvalidArgument, "report_result body 无效: "+err.Error())
	}
	work := strings.TrimSpace(call.WorkID())
	callID := strings.TrimSpace(call.Frame.CallID)
	from := call.Frame.From
	if work == "" || callID == "" {
		return reportResultReceipt{}, callsError(spv2.CodeInvalidArgument, "report_result: 帧头 work 与 call_id 必填")
	}
	// 鉴权 1：服务或 agent 身份才能补报（工具是服务；同步调用由该 work 的 agent 补报，
	// 见鉴权 3；匿名 / 人类身份一律拒绝）。
	if (from.Kind != "service" && from.Kind != "agent") || strings.TrimSpace(from.ID) == "" {
		return reportResultReceipt{}, authDenied("report_result", "调用方必须是服务或 agent（from.kind=service|agent 且 ID 非空）")
	}
	reportID := strings.TrimSpace(p.ReportID)
	if reportID == "" || p.ReportSeq <= 0 {
		return reportResultReceipt{}, callsError(spv2.CodeInvalidArgument,
			fmt.Sprintf("report_result: report_id 必填且 report_seq 从 1 开始（收到 %q / %d）", p.ReportID, p.ReportSeq))
	}
	// 载荷形状：item_id（owner 的受理句柄）与 phase（补报阶段）都是必填。
	if strings.TrimSpace(p.ItemID) == "" || strings.TrimSpace(p.Phase) == "" {
		return reportResultReceipt{}, callsError(spv2.CodeInvalidArgument,
			fmt.Sprintf("report_result: item_id 与 phase 必填（收到 item_id=%q phase=%q）", p.ItemID, p.Phase))
	}
	// phase 能映射到账本词汇才推进 calls；映射不了（进展类 progress / phase-final 不自洽）
	// 只入消息与回执——内容照旧交付，账本保持原值。
	phase, ledgerOK := ledgerPhaseOf(p.Phase, p.Final)
	ownerPhase := strings.TrimSpace(p.Phase)
	if !ledgerOK {
		phase = ownerPhase // 词汇外的 phase 原样记入 report_receipts 与通知，翻译只在账本路径发生
	}

	// 鉴权 2：work 必须存在（not_found 不含归属信息）。
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		return reportResultReceipt{}, mapCallError(err)
	}
	// 鉴权 3：call 必须属于该 work，且调用方是受理方工具或（同步调用时）该 work 的
	// agent（身份取自帧头与账本，不信载荷自报）。
	row, err := s.cfg.Store.GetCall(ctx, callID)
	if err != nil {
		return reportResultReceipt{}, mapCallError(err)
	}
	if strings.TrimSpace(row.Work) != work {
		return reportResultReceipt{}, authDenied("report_result", "调用与帧头 work 不一致，拒绝跨 work 补报")
	}
	// 受理方工具（service 身份且 ID 与 calls.service 一致），或该 work 的 agent
	// 为同步调用（sync=true）补报（M2 S1c-1）；异步调用仍只认受理方工具。
	byOwnerTool := from.Kind == "service" && strings.TrimSpace(row.Service) == strings.TrimSpace(from.ID)
	byAgentSync := row.Sync && strings.TrimSpace(from.ID) == strings.TrimSpace(w.Agent.ID)
	if !byOwnerTool && !byAgentSync {
		return reportResultReceipt{}, authDenied("report_result", "调用方不是受理该调用的服务（同步调用可由该 work 的 agent 补报）")
	}

	// 构造与 reasoner 代写一致的 store 载荷：归属（会话 / 任务 / 入口）从账本联表取，
	// 不猜也不收载荷自报；幂等键 = report:<source_service>:<report_id>（S-001 §3.0 规则 5）。
	content, truncated := clampReportText(p.Text)
	metaFields := map[string]any{
		"tool": row.Service, "call_id": callID, "item_id": p.ItemID, "phase": p.Phase,
	}
	if truncated {
		metaFields["truncated"] = true
		metaFields["full_chars"] = len([]rune(p.Text))
	}
	meta, err := json.Marshal(metaFields)
	if err != nil {
		return reportResultReceipt{}, callsError(spv2.CodeInternal, "report_result: 编码补报 meta: "+err.Error())
	}
	sp := &protocol.StorePayload{
		ConversationID: row.ConversationID, Work: work, TaskID: row.Task, Boss: w.Entry.ID,
		Role: "tool", Kind: "tool_result", Content: content, Meta: string(meta),
		ClientItemID: "report:" + from.ID + ":" + reportID,
		Report: &protocol.StoreReport{
			SourceService: from.ID, ReportID: reportID, ReportSeq: int64(p.ReportSeq),
			CallID: callID, Phase: phase, Final: p.Final, Data: p.Data,
			RemoteItemID: p.ItemID,
		},
	}
	res, err := s.recordStoreV2With(sp, storeV2Options{unledgeredReport: !ledgerOK})
	if err != nil {
		return reportResultReceipt{}, err
	}
	if res.Deduped {
		// 重放：不写第二条消息，也不再通知（首次入账时已通知过）。
		return reportResultReceipt{Status: "duplicate", ItemID: res.ItemID, Seq: res.Seq, Ledgered: ledgerOK}, nil
	}
	if !ledgerOK {
		s.logger.Printf("report_result: phase=%q final=%v 不在账本词汇（或与 final 不自洽），只入消息不推进账本（work=%s call=%s）",
			p.Phase, p.Final, work, callID)
	}

	// 实况单一职责（M2 边界 3，见 progress_push.go）：异步调用的终态补报由本服务
	// 推一条 tool_result 实况（reasoner 只为同步调用推；中间态 accepted/approved
	// 只入账不推——门户对一次调用恰好一条 tool_call + 一条终态 tool_result）。
	if ledgerOK && p.Final && !row.Sync {
		s.pushToolResultProgress(w, row.ConversationID, row.Task, res.Seq, content, string(meta))
	}

	// 唤醒 work 的 agent：work 已终态只入账不唤醒；唤醒策略按该调用行的 wake
	// （each / batch）评估，触发持久化先于通知，通知失败不影响 recorded。
	if spv2.IsTerminal(w.Status) {
		s.logger.Printf("report_result: work %s 已终态（%s），补报只入账不唤醒 agent（call=%s phase=%s）",
			work, w.Status, callID, phase)
	} else {
		s.wakeAfterReport(w, work, row.Wake, from.ID, callID, phase, content, res.ItemID, p)
	}
	return reportResultReceipt{Status: "recorded", ItemID: res.ItemID, Seq: res.Seq, Ledgered: ledgerOK}, nil
}

// wakeAfterReport 是「入账成功（非重复）后评估唤醒」的唯一路径（M2 S1b）：
//   - each：每条非重复补报都创建 report 触发并通知 agent（与 M1 的通知等价，
//     但改为经 wake 的持久化路径）；
//   - batch：仅当该 work 的在途调用（已开账、未终态）全部到达终态时才创建触发并通知；
//   - 账本词表外的进展补报（只入消息的那些）遵循同一策略。
//
// 触发持久化先于通知；通知失败只记日志与指标，不影响触发已持久化的事实。
// 下一小块生成到期超时报告时走同一条「入账 + 评估唤醒」路径（recordStoreV2With + 本函数）。
func (s *Server) wakeAfterReport(w spv2.Work, work, wakePolicy, source, callID, phase, text, itemID string, p protocol.AsyncResultPayload) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if wakePolicy == store.CallWakeBatch {
		n, err := s.cfg.Store.CountInFlightCalls(ctx, work)
		if err != nil {
			s.logger.Printf("report_result: batch 唤醒统计在途调用失败（本次不唤醒，对账兜底）: work=%s: %v", work, err)
			return
		}
		if n > 0 {
			// 还有在途调用：不建触发、不通知（全部终态的那条补报才会唤醒）。
			return
		}
	}
	if _, err := s.cfg.Store.EnsureTriggerPending(ctx, work, "report", itemID, time.Now()); err != nil {
		s.logger.Printf("report_result: 持久化 report 触发失败（入账不受影响，对账兜底）: work=%s item=%s: %v", work, itemID, err)
	}
	s.notifyAgentResume(w, work, source, callID, phase, text, itemID, p)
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

// ledgerPhaseOf 把工具补报的 phase 翻成账本词汇（与 reasoner reportPhaseOf 同一张表）。
// ok=false 表示词汇不认识或 phase/final 不自洽：这条补报只入消息、不推进账本
// （不写半真半假的状态，也不丢掉 owner 已经发来的内容）。
// 与 reasoner 版的唯一差异：不收 "queued"——那是受理回执的词汇，四个工具的补报都不用它
// （本域词汇闸门也禁止该字面量）；工具受理后按约定发 accepted。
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
	case "done":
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
