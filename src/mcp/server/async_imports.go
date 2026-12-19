package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// asyncImports owns only local in-flight translations, not Reasoner tasks or a
// durable job queue. Admission limits remain held through bounded delivery.
type asyncImports struct {
	mu         sync.Mutex
	active     map[string]*asyncImport
	closed     bool
	wg         sync.WaitGroup
	signReport reportSigner
}

// asyncImport 是一次在途异步导入的本地记录：归属、本地等待的撤销钩子，以及受理帧头
// 决定的补报路由（第三步 M1：call_id / report_to）。导入的记录不落库，因此这里的路由
// 只需要活到本次观察结束（关闭时由 Close 排空并送达，见 asyncImports.Close）。
type asyncImport struct {
	owner  string
	cancel context.CancelFunc // nil once local execution/observation has ended
	route  *importRoute
}

// importRoute 是一条异步导入的补报路由，整份信息都来自受理帧的账本帧头：
//   - caller：受理时的调用方（帧头 from；归属与旧调用方的补报目标）；
//   - reportTo：补报目标，帧头带 report_to 时是它，否则回退原调用方（service.ReportTarget）；
//   - ledger：帧头是否带 report_to。false 是旧调用方路径——不发受理补报、载荷不带账本
//     标识、帧头不带 call_id，与改动前完全一致；
//   - seq：同一 call_id 内的补报序号（受理补报占 1，之后单调递增）。
//
// 补报目标由帧头决定：这里不认识任何账本服务的名字，也不做双发。
type importRoute struct {
	caller   string
	reportTo spv2.Ref
	callID   string
	ledger   bool
	trace    string

	seqMu sync.Mutex
	seq   int
}

// importRouteOf 从入站帧头取补报路由：call_id / report_to 只读帧头，来源是帧头 from。
func importRouteOf(call *spv2.Call) *importRoute {
	return &importRoute{
		caller:   call.Frame.From.ID,
		reportTo: service.ReportTarget(call),
		callID:   call.Frame.CallID,
		ledger:   hasReportTo(call.Frame),
		trace:    call.Frame.Work,
	}
}

// hasReportTo 判断这次入站调用是否走账本：帧头带 report_to（补报目标非空）。
// 补报目标为空 = 旧调用方（如外部 MCP 客户端经 HTTP 网关发起的调用），
// 既不回受理补报也不带账本标识。
func hasReportTo(f spv2.Frame) bool {
	return f.ReportTo != nil && strings.TrimSpace(f.ReportTo.ID) != ""
}

// nextReportSeq 取本调用的下一个补报序号（从 1 起单调递增）。
func (r *importRoute) nextReportSeq() int {
	r.seqMu.Lock()
	defer r.seqMu.Unlock()
	r.seq++
	return r.seq
}

type importReceipt struct {
	ItemID string `msgpack:"item_id"`
	Phase  string `msgpack:"phase"`
}

func newAsyncImports() *asyncImports {
	return &asyncImports{active: make(map[string]*asyncImport), signReport: defaultReportSigner}
}

func (a *asyncImports) add(id string, entry *asyncImport) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	a.active[id] = entry
	a.wg.Add(1)
	return true
}

func (a *asyncImports) observed(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if call := a.active[id]; call != nil {
		call.cancel = nil
	}
}

func (a *asyncImports) finish(id string) {
	a.mu.Lock()
	delete(a.active, id)
	a.mu.Unlock()
	a.wg.Done()
}

// Cancel affects this invocation's local wait only. A non-cooperating remote
// may continue executing after the HTTP connection has been canceled.
func (a *asyncImports) cancelOwned(id, owner string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	call := a.active[id]
	if call == nil || call.owner != owner || call.cancel == nil {
		return false
	}
	call.cancel()
	return true
}

// cancelByHandle 撤销一条受理句柄的本地等待，不校验原始 from：owner_control 的
// hook 只拿得到句柄、拿不到发起者（见 owner_control.go 的「调用者身份」）。
// 原生 cancel_import 仍走 cancelOwned，保留「只有原 from 能取消」的检查。
func (a *asyncImports) cancelByHandle(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	call := a.active[id]
	if call == nil || call.cancel == nil {
		return false
	}
	call.cancel()
	return true
}

// Close rejects new work, cancels existing local waits and drains workers while
// the native service is still alive to deliver their final observations.
func (a *asyncImports) Close(ctx context.Context) error {
	a.mu.Lock()
	a.closed = true
	for _, call := range a.active {
		if call.cancel != nil {
			call.cancel()
		}
	}
	a.mu.Unlock()
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// asyncImport 是 /spv2 原生 import method 的异步受理实现。
// route 是补报路由（受理帧头决定）与链路 / 归属字段（结果归属就是 caller，SPv2 帧里
// 没有 boss 可传），body 是原始 MessagePack，不合成信封。
func (s *Server) asyncImport(ctx context.Context, action string, body []byte, route *importRoute) (any, error) {
	if route.caller == "" || route.trace == "" || ctx.Err() != nil {
		return nil, errors.New("MCP_IMPORT_REJECTED: live caller and trace required; remote tool not submitted")
	}
	principal := "sump:" + route.caller
	if err := s.acquire(principal, nil); err != nil {
		return nil, err
	}
	prepared, err := s.imports.PrepareBody(action, body)
	if err != nil {
		s.release(principal)
		return nil, err
	}
	// The inbound handler context ends when its receipt returns. The worker must
	// instead follow service lifetime and the configured async observation limit.
	workCtx, cancel := context.WithTimeout(s.lifetime, s.cfg.AsyncTimeout)
	id := protocol.NewID()
	// 受理时把帧头记进这条导入的记录：之后的每一条补报都按它路由（call_id 原样回传）。
	entry := &asyncImport{owner: route.caller, cancel: cancel, route: route}
	if ctx.Err() != nil || !s.asyncImports.add(id, entry) {
		cancel()
		prepared.Close()
		s.release(principal)
		return nil, errors.New("MCP_IMPORT_REJECTED: service closing or request cancelled; remote tool not submitted")
	}
	// 受理即记 running：owner_status 在这个句柄回执发出后就能看到它。
	s.importExecs.accepted(id)
	go func() {
		defer s.asyncImports.finish(id)
		defer s.release(principal)
		defer prepared.Close()
		defer cancel()
		// 走账本的调用：受理后先补一条 accepted（回填句柄），再上报执行——它一定排在
		// 这一轮的所有终态补报之前。没有 report_to 的旧调用方不期望这条，也不发。
		if entry.route.ledger {
			s.reportImport(id, entry.route, acceptedImportReport(id))
		}
		value, runErr := prepared.Run(workCtx)
		s.asyncImports.observed(id)
		report := importReport(id, value, runErr, prepared.submitted.Load())
		// 本地执行结束：补报阶段翻成执行维（已经确认取消的句柄不被这里的终态覆盖）。
		s.importExecs.finished(id, importExecOfPhase(report.Phase))
		s.reportImport(id, entry.route, report)
	}()
	return importReceipt{ItemID: id, Phase: "accepted"}, nil
}

// acceptedImportReport 是受理后立刻补报的那条消息：账本据此把这次调用推进为「已受理」
// 并回填句柄。载荷形状与终态补报一致，只是没有执行结果（data 为空、final=false）。
func acceptedImportReport(id string) protocol.AsyncResultPayload {
	return protocol.AsyncResultPayload{
		ItemID: id,
		Phase:  "accepted",
		Text:   "[MCP 工具结果 · accepted]\n已受理：远端工具开始执行，结果随后以 report_result 补报（受理不代表完成）。",
	}
}

// reportImport 把一条补报发给这条导入的补报目标。每次只发一个目标，不双发：
//   - 走账本（帧头带 report_to）：发往 report_to，帧头回传 call_id，载荷已带
//     report_id（生成一次、重发复用）与同一 call_id 内单调的 report_seq；
//   - 旧调用方（没有 report_to）：仍发回原调用方，载荷不带账本标识——线上形状与改动前一致。
//
// 送达失败只记账，不重发、也不重放远端业务操作；因此同一条补报的标识只生成一次。
func (s *Server) reportImport(id string, route *importRoute, report protocol.AsyncResultPayload) {
	if strings.TrimSpace(route.reportTo.ID) == "" {
		s.svc.Report("fire", fmt.Sprintf("MCP result delivery has no target: item_id=%s phase=%s", id, report.Phase))
		return
	}
	// Delivery gets its own bounded context, including during shutdown. A lost
	// acknowledgment never triggers replay of the remote business operation.
	deliveryCtx, stop := context.WithTimeout(context.Background(), s.cfg.DeliveryTimeout)
	defer stop()
	if route.ledger {
		signed, err := s.prepareLedgerReport(route, report)
		if err != nil {
			s.cfg.Logger.Printf("L2 缺口：MCP 账本补报未发送: item_id=%s phase=%s: %v", id, report.Phase, err)
			s.svc.Report("fire", fmt.Sprintf("MCP ledger report L2 gap: item_id=%s phase=%s; signed report not sent", id, report.Phase))
			return
		}
		ack, err := s.deliverLedgerReport(deliveryCtx, signed)
		if err != nil || importDeliveryUnconfirmed(ack) {
			s.cfg.Logger.Printf("L2 缺口：MCP 账本补报未确认送达: item_id=%s phase=%s report_id=%s report_seq=%d: %v",
				id, report.Phase, signed.reportID, signed.reportSeq, err)
			s.svc.Report("fire", fmt.Sprintf("MCP result delivery unconfirmed: item_id=%s phase=%s report_id=%s report_seq=%d; remote operation not replayed",
				id, report.Phase, signed.reportID, signed.reportSeq))
		}
		return
	}
	ack, err := s.svc.Call(deliveryCtx, route.reportTo.ID, "report_result", report, route.trace)
	if err != nil || importDeliveryUnconfirmed(ack) {
		s.svc.Report("fire", fmt.Sprintf("MCP result delivery unconfirmed: item_id=%s phase=%s; remote operation not replayed", id, report.Phase))
	}
}

// 兼容现有接收方的成功回执，不另造强制 ACK 协议；但明确的忽略或拒收
// 不能被 response.ok=true 掩盖。此处只判断交付，不改变已观察到的执行结果。
func importDeliveryUnconfirmed(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	if len(raw) > 4096 {
		return true
	}
	value, err := decodeJobData(raw)
	if err != nil {
		return true
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return false
	}
	return fields["status"] == "ignored" || fields["accepted"] == false || fields["received"] == false
}

// cancelImport 处理 /spv2 原生 method：body 是原始 MessagePack。
func (s *Server) cancelImport(body []byte, caller string) (any, error) {
	if len(body) > 256 {
		return nil, errors.New("cancel_import input exceeds byte limit")
	}
	value, err := decodeJobData(body)
	fields, valid := value.(map[string]any)
	if err != nil || !valid || len(fields) != 1 {
		return nil, errors.New("cancel_import requires only item_id")
	}
	id, ok := fields["item_id"].(string)
	if !ok || boundedText("item_id", id, 128, true) != nil || caller == "" {
		return nil, errors.New("cancel_import requires a valid item_id and caller")
	}
	status := "unknown"
	if s.asyncImports.cancelOwned(id, caller) {
		status = "observation_cancelled"
		// 同一条本地取消路径：owner_status 也要能看见「本地等待已撤销」。
		s.importExecs.cancelUnknown(id)
	}
	return map[string]any{"item_id": id, "status": status, "remote_outcome": "unknown"}, nil
}

func importReport(id string, value any, err error, submitted bool) protocol.AsyncResultPayload {
	phase := "completed"
	if err != nil {
		phase = "failed"
		outcome := "not_submitted"
		if submitted {
			phase, outcome = "outcome_unknown", "unknown"
		}
		value = map[string]any{"phase": phase, "reason": err.Error(), "execution_outcome": outcome}
	} else if data, ok := value.(map[string]any); ok && data["is_error"] == true {
		phase = "failed"
	}
	raw, encodeErr := protocol.EncodePayload(value)
	if encodeErr != nil {
		phase = "outcome_unknown"
		value = map[string]any{"phase": phase, "reason": "MCP result encoding failed; completion cannot be delivered"}
		raw, _ = protocol.EncodePayload(value)
	}
	text := importResultText(value)
	return protocol.AsyncResultPayload{ItemID: id, Phase: phase, Text: "[MCP 工具结果 · " + phase + "]\n" + text, Data: raw, Final: true}
}

// Reasoner consumes Text while Data preserves the structured result. Truncation
// here affects only the human-readable projection and is explicitly marked.
func importResultText(value any) string {
	var text strings.Builder
	if data, ok := value.(map[string]any); ok {
		if content, ok := data["content"].([]any); ok {
			for _, entry := range content {
				if part, ok := entry.(map[string]any); ok && part["type"] == "text" {
					if v, ok := part["text"].(string); ok {
						text.WriteString(v)
						text.WriteByte('\n')
					}
				}
			}
		}
	}
	if text.Len() == 0 {
		encoded, _ := json.Marshal(value)
		text.Write(encoded)
	}
	const maxTextBytes = 8192
	if text.Len() > maxTextBytes {
		return utf8Prefix(text.String(), maxTextBytes) + "\n[文本摘要已截断；结构化结果保留在 data]"
	}
	return text.String()
}
