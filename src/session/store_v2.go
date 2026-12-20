package session

// store 的 v2 路径：client_item_id 幂等与补报 receipt 接收（S-001 §3.0 / §4.3 / §5.4）。
//
// 唯一路径（R-026 P2c 删除了旧分叉）：actions.go 的 store 解码后直接进这里；
// client_item_id 可空（纯追加语义），但 work 必填——
//
//  1. work 必填——消息归属执行单元，task_id 不能冒充 work；
//  2. payload_hash = sha256(JCS(规范化载荷))，覆盖 kind / role / content / meta /
//     visibility 与 report 全字段（§3.0 规则 4）；
//  3. store receipt、消息、report receipt 与 call 状态在同一个 SQLite 事务里落库；
//     响应 ACK 只在事务提交后返回（INV-13）；
//  4. 同键同 hash / 同 report_id 同 hash = 重放；同键不同 hash / 换 ID 占同一
//     (call_id, report_seq) = conflict；任何冲突都不得留下部分写入。
//
// 授权（R-023 P4）：每个请求都先在 authorizeTargetWork 里校验
// 「帧头 work == 载荷 work + 身份属于该 work」（owner / runtime 另有跨 work 通道），
// 匿名 from.id 一律拒绝。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/jcs"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// storeV2 是 store 的新路径：按 client_item_id 幂等入账，并把补报元数据落 report_receipts。
// 返回值是 protocol.StoreResult（item_id / seq / deduped），错误一律是 spv2.ErrCode 的错误。
func (s *Server) storeV2(p *protocol.StorePayload, c caller) (protocol.StoreResult, error) {
	// work 是消息的归属（S-001 §2.1）：task 与 work 是两个标识空间，不能用 task_id 冒充 work。
	work := strings.TrimSpace(p.Work)
	if work == "" {
		return protocol.StoreResult{}, spv2.ErrCode(spv2.CodeInvalidArgument, "store: work 必填", false, nil)
	}
	// 先授权再算 hash / 落库：越权请求不产生任何写入或幂等回执。
	// 跨会话写入要求 session.write（第四步 D3-1b）；自身 work 的写入仍按归属放行。
	if _, err := s.authorizeTargetWork(context.Background(), work, c, "store", protocol.CapSessionWrite); err != nil {
		return protocol.StoreResult{}, err
	}
	res, err := s.recordStoreV2(p)
	if err != nil {
		return protocol.StoreResult{}, err
	}
	// 用户消息刷新 work 的帧头令牌（第四步 D3-2）：入口每次投递用户消息都带着当时
	// 有效的那枚令牌，账本随之更新，后续步骤（step_open 的回执）转发的是最新授权。
	// 口径与 work_open 一致：原样保存，没有令牌的调用不覆盖已有值；只在新入账时刷新
	// （重放是同一条消息，不产生新事实）。
	if !res.Deduped && storeKindIsUser(p) {
		if err := s.cfg.Store.SetWorkCapToken(context.Background(), work, c.token); err != nil {
			// 消息已提交，回执不能因此报失败（调用方会重试同一条消息）；写不进去只留日志。
			s.logger.Printf("store: 刷新 work %s 的能力令牌失败（消息已入账，后续步骤不带 cap）: %v", work, err)
		}
	}
	// 用户消息触发（M2 S1b）：kind=user 且载荷带 wake:true 时，在入账事务提交后
	// 创建 user 触发并尽力唤醒 work.agent（入口投递用户消息用）。重放（deduped）
	// 不再唤醒（首次入账已唤醒过）；其它 kind 带 true 不生效；wake 不参与 payload_hash。
	if p.Wake && !res.Deduped && storeKindIsUser(p) {
		s.wakeAfterUserStore(work, res.ItemID)
	}
	return res, nil
}

// storeKindIsUser 判断入账消息的有效 kind 是否 user（kind 空时按 role 推断，
// 与整理池入池同口径）。
func storeKindIsUser(p *protocol.StorePayload) bool {
	return p.Kind == "user" || (p.Kind == "" && p.Role == "user")
}

// storeV2Options 是入账时的可选开关（目前只有 report_result 直报路径会改它）。
type storeV2Options struct {
	// unledgeredReport：补报 phase 不在账本词汇内（如进展类 progress），或 phase/final
	// 不自洽。入账仍写消息与 report_receipts，但不校验账本词汇、不推进 calls 行。
	// store 入口一律为 false：reasoner 代写只带已翻译的账本词汇，别处必须在那里就拦下。
	unledgeredReport bool
	report           *reportAdmission
}

// recordStoreV2 是 store 的入账部分（task 派生 / hash / 幂等 / 原子事务 / 派生记账）。
// 调用方必须已完成自己的授权：store 入口按 work 归属（authorizeTargetWork），
// report_result 入口按 call 归属（只有受理该调用的工具能补报，见 report_result.go）。
// 两个入口共享这一份入账逻辑，不复制第二份。
func (s *Server) recordStoreV2(p *protocol.StorePayload) (protocol.StoreResult, error) {
	return s.recordStoreV2With(p, storeV2Options{})
}

// recordStoreV2With 同 recordStoreV2，带上「这条补报是否驱动账本」的选择。
func (s *Server) recordStoreV2With(p *protocol.StorePayload, opt storeV2Options) (protocol.StoreResult, error) {
	if p.Report != nil && opt.report != nil {
		canonical, err := canonicalReportStorePayload(opt.report)
		if err != nil {
			return protocol.StoreResult{}, err
		}
		p = canonical
	}
	work := strings.TrimSpace(p.Work)
	// task_id 可由 work 派生（仅普通 store）：补报（Report != nil）的 TaskID 一律取账本
	// row.Task（规格 §3.3 H12 #9），空就是空，不得回落到 TaskIDOfWork。
	taskID := strings.TrimSpace(p.TaskID)
	if p.Report == nil && taskID == "" {
		id, err := s.cfg.Store.TaskIDOfWork(context.Background(), work)
		if err != nil {
			return protocol.StoreResult{}, storeReceiptError(work, p.ClientItemID, err)
		}
		taskID = id
	}
	visibility := strings.TrimSpace(p.Visibility)
	if visibility == "" {
		visibility = "work" // 默认可见性：跨 work 读取默认不可见（INV-14）
	}
	switch visibility {
	case "work", "thread", "task":
	default:
		return protocol.StoreResult{}, spv2.ErrCode(spv2.CodeInvalidArgument,
			"store: visibility 只能是 work / thread / task，收到 "+visibility, false, nil)
	}
	payloadHash, err := storePayloadHash(p, visibility)
	if err != nil {
		return protocol.StoreResult{}, spv2.ErrCode(spv2.CodeInvalidArgument, "store: "+err.Error(), false, nil)
	}

	if err := validateStoreReport(p.Report, opt.unledgeredReport); err != nil {
		return protocol.StoreResult{}, spv2.ErrCode(spv2.CodeInvalidArgument, "store: "+err.Error(), false, nil)
	}

	cid := p.ConversationID
	// 普通 store 空会话 id 回落 default；补报只认账本 row.ConversationID（H12 #1），
	// 空值保持为空，不得回落 default。
	if p.Report == nil && cid == "" {
		cid = "default"
	}
	in := store.V2RecordInput{
		ConversationID: cid,
		Role:           p.Role,
		Kind:           p.Kind,
		Content:        p.Content,
		Meta:           p.Meta,
		TaskID:         taskID,
		WorkID:         work,
		Visibility:     visibility,
		ClientItemID:   p.ClientItemID,
		PayloadHash:    payloadHash,
	}
	if p.Report != nil {
		in.Report = &store.V2ReportInput{
			SourceService: p.Report.SourceService,
			ReportID:      p.Report.ReportID,
			ReportSeq:     p.Report.ReportSeq,
			CallID:        p.Report.CallID,
			Phase:         p.Report.Phase,
			Final:         p.Report.Final,
			Data:          p.Report.Data,
			RemoteItemID:  p.Report.RemoteItemID,
			SkipLedger:    opt.unledgeredReport,
		}
		if opt.report != nil {
			in.Report.Provenance = opt.report.Provenance
			in.Report.SourceKind = opt.report.Candidate.SourceKind
			in.Report.RawPhase = opt.report.Candidate.RawPhase
			in.Report.RawItemID = opt.report.Candidate.RemoteItemID
			in.Report.RawTextSHA256 = opt.report.Candidate.BodySHA256
			in.Report.SigAlg = opt.report.SigAlg
			in.Report.Sig = append([]byte(nil), opt.report.Sig...)
			in.Report.SignerKeyFP = opt.report.SignerKeyFP
			in.Report.InboundWitnessJSON = opt.report.InboundWitnessJSON
		}
	}
	res, err := s.cfg.Store.RecordV2Atomic(context.Background(), in)
	if err != nil {
		return protocol.StoreResult{}, storeReceiptError(work, p.ClientItemID, err)
	}
	// remote_item_id 与账本已有句柄不一致：补报照常入账，但必须可见（R-030）。
	if res.RemoteMismatch {
		s.logger.Printf("store: 补报 call %s 携带的 remote_item_id 与账本已有句柄冲突，保留原值", p.Report.CallID)
	}
	// 与旧 store 路径一致的派生记账（都不在原子事务里，失败只记日志、不影响 ACK）：
	//   - 用户消息进整理池，等 experience 分类；
	//   - 会话入口只在第一次写时落，用来在历史里分清"从哪扇门进来"；
	//   - 刷新任务活跃时间（历史列表按它排序）。
	if p.Role == "user" && (p.Kind == "" || p.Kind == "user") {
		if _, err := s.cfg.Store.Stage(cid, p.Role, p.Content); err != nil {
			s.logger.Printf("记忆候选入池失败（不影响落库）: %v", err)
		}
	}
	if err := s.cfg.Store.EnsureConversation(cid, "", p.Boss); err != nil {
		s.logger.Printf("记录会话入口失败: %v", err)
	}
	if err := s.cfg.Store.TouchTask(taskID); err != nil {
		s.logger.Printf("刷新任务活跃时间失败: %v", err)
	}
	return protocol.StoreResult{ItemID: res.ItemID, Seq: res.Seq, Deduped: res.Deduped}, nil
}

// validateStoreReport 校验补报载荷的最小语义：幂等键、执行 call 与 phase 词汇必须明确。
// 终态报告必须 final=true；非终态 accepted/approved 只表示 owner 已受理或审批通过。
// unledgered=true 表示这条补报不驱动账本（report_result 已判定 phase 不在词汇表内或者
// phase/final 不自洽）：只校验幂等键与句柄长度，phase 原样进入 report_receipts。
func validateStoreReport(r *protocol.StoreReport, unledgered bool) error {
	if r == nil {
		return nil
	}
	if strings.TrimSpace(r.SourceService) == "" || strings.TrimSpace(r.ReportID) == "" || strings.TrimSpace(r.CallID) == "" {
		return errors.New("补报 report.source_service / report_id / call_id 必填")
	}
	if r.ReportSeq <= 0 {
		return fmt.Errorf("补报 report.report_seq 必须从 1 开始，收到 %d", r.ReportSeq)
	}
	if len(r.RemoteItemID) > 512 {
		return fmt.Errorf("补报 report.remote_item_id 超长（%d > 512）", len(r.RemoteItemID))
	}
	if unledgered {
		return nil
	}
	switch r.Phase {
	case "accepted", "approved":
		if r.Final {
			return fmt.Errorf("补报 phase=%s 不能同时 final=true（终态只能是 done/failed/timeout/cancelled）", r.Phase)
		}
	case "done", "failed", "timeout", "cancelled":
		if !r.Final {
			return fmt.Errorf("补报 phase=%s 必须 final=true", r.Phase)
		}
	default:
		return fmt.Errorf("补报 phase %q 非法（accepted|approved|done|failed|timeout|cancelled）", r.Phase)
	}
	return nil
}

// storePayloadHash 计算 store 幂等用的 payload_hash（S-001 §3.0 规则 4）。
//
// 载荷形状与规范一致：{kind, role, content, meta, visibility, report?}；report 仅补报路径出现，
// 且覆盖 source_service / report_id / report_seq / call_id / phase / final / data 全字段
// （R-030 的 remote_item_id 非空时也进 hash；空值不进，保持旧补报的 hash 稳定）。
// 先按 JCS 归一（对象键排序、数字最短形式），再 sha256——键序 / 空白 / 数字写法不同但语义
// 相同的载荷必须得到同一个 hash，否则重试会被误判成 conflict。
func storePayloadHash(p *protocol.StorePayload, visibility string) (string, error) {
	meta, err := storeMetaValue(p.Meta)
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"kind":       p.Kind,
		"role":       p.Role,
		"content":    p.Content,
		"meta":       meta,
		"visibility": visibility,
	}
	if p.Report != nil {
		data, err := storeReportData(p.Report.Data)
		if err != nil {
			return "", err
		}
		report := map[string]any{
			"source_service": p.Report.SourceService,
			"report_id":      p.Report.ReportID,
			"report_seq":     p.Report.ReportSeq,
			"call_id":        p.Report.CallID,
			"phase":          p.Report.Phase,
			"final":          p.Report.Final,
			"data":           data,
		}
		// 只有非空才进 hash：旧补报（没有该字段）的 payload_hash 必须保持不变。
		if remote := strings.TrimSpace(p.Report.RemoteItemID); remote != "" {
			report["remote_item_id"] = remote
		}
		payload["report"] = report
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("payload 无法规范化: %w", err)
	}
	return jcs.Hash(raw)
}

// storeMetaValue 把 meta（JSON 字符串）解析成参与 hash 的对象。
//
// 规则：
//   - 空串 / 空对象 = 没有附加信息，hash 里记 null（两种写法语义相同，不能因此 conflict）；
//   - 非法 JSON / 重复键 = invalid_argument（JCS 先校验，重复键不算「语义相同」）；
//   - 非对象（数组 / 标量）= invalid_argument（meta 的契约是对象）。
func storeMetaValue(raw string) (any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	canon, err := jcs.Canonicalize([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("meta 不是合法 JSON（或含重复键）: %w", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(canon, &obj); err != nil {
		return nil, fmt.Errorf("meta 必须是 JSON 对象: %w", err)
	}
	if len(obj) == 0 {
		return nil, nil
	}
	return obj, nil
}

// storeReportData 把 report.data（owner 自定的 msgpack 透传字节）转成可参与 JCS 哈希的
// JSON 值。同一次补报的 outbox 重放带上来的字节相同，解出的值也相同，hash 因此稳定；
// 解不出来（非法 msgpack / 不可表示的值）按 invalid_argument 拒绝，不猜。
func storeReportData(raw []byte) (any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var v any
	if err := protocol.DecodeRaw(raw, &v); err != nil {
		return nil, fmt.Errorf("report.data 不是合法 msgpack: %w", err)
	}
	// 先探一次 JSON 编码：JCS 只接受 JSON 值，msgpack 里可能有无法落成 JSON 的东西。
	if _, err := json.Marshal(v); err != nil {
		return nil, fmt.Errorf("report.data 无法规范化（存在 JCS 不支持的值）: %w", err)
	}
	return v, nil
}

// storeReceiptError 把 store 的幂等 / 账本错误翻成 SPv2 错误码。
//
// 三类都是业务结论，不是服务端故障：
//   - ErrPayloadConflict：同一个幂等键两次说了不一样的话（conflict，交人工处置）；
//   - ErrCallNotFound：补报引用的 call 本地没有（not_found，owner 该重发 call_open 侧的事实）；
//   - ErrCallConflict：补报与 call 账本对不上（work / service 不符或非法转移，conflict）。
func storeReceiptError(work, key string, err error) error {
	switch {
	case errors.Is(err, store.ErrPayloadConflict):
		return spv2.ErrCode(spv2.CodeConflict,
			fmt.Sprintf("store: 幂等键 %s/%s 已存在但载荷不同", work, key), false, nil)
	case errors.Is(err, store.ErrCallNotFound):
		return spv2.ErrCode(spv2.CodeNotFound, "store: 补报引用的调用不存在: "+err.Error(), false, nil)
	case errors.Is(err, store.ErrCallConflict):
		return spv2.ErrCode(spv2.CodeConflict, "store: 补报与调用账本冲突: "+err.Error(), false, nil)
	}
	return spv2.ErrCode(spv2.CodeInternal, "store: 幂等记录写入失败: "+err.Error(), false, nil)
}
