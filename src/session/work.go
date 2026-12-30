package session

// work 账本的原生入口（spec §6.8 内部 method）：由入口 / reasoner 内部调用，
// 不标 Tool、不暴露给模型。会话库是 work 账本的唯一权威。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// ---------- 请求体（线路键名即契约） ----------

type workGetRequest struct {
	Work string `msgpack:"work,omitempty" json:"work,omitempty"`
}

type leaseChargeRequest struct {
	ClaimID string      `msgpack:"claim_id,omitempty" json:"claim_id,omitempty"` // 补派发的认领编号
	Work    string      `msgpack:"work,omitempty" json:"work,omitempty"`
	Delta   spv2.Charge `msgpack:"delta" json:"delta"`
}

type leaseReleaseRequest struct {
	Work  string      `msgpack:"work,omitempty" json:"work,omitempty"`
	Delta spv2.Charge `msgpack:"delta" json:"delta"`
}

type workUpdateRequest struct {
	Work   string `msgpack:"work,omitempty" json:"work,omitempty"`
	Status string `msgpack:"status" json:"status"`
}

func workIDOf(call *spv2.Call, reqID string) string {
	if reqID != "" {
		return reqID
	}
	return call.WorkID()
}

// authorizeWork 在 authorize.go：身份必须是该 work 的 agent / owner / entry 三者之一
// （第四步 B4 起不再看帧里的 authority）。

func replyWorkError(call *spv2.Call, err error) error {
	var e *spv2.Error
	if errors.As(err, &e) {
		return call.ReplyError(e.Code, e.Message, e.Retryable, e.Details)
	}
	return call.ReplyError(spv2.CodeInternal, err.Error(), true, nil)
}

func (s *Server) nativeWorkGet(_ context.Context, call *spv2.Call) error {
	var req workGetRequest
	if err := call.Frame.DecodeBody(&req); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "work_get body 无效: "+err.Error(), false, nil)
	}
	id := workIDOf(call, req.Work)
	if id == "" {
		return call.ReplyError(spv2.CodeInvalidArgument, "work_get 需要 work id", false, nil)
	}
	w, err := s.cfg.Store.GetWork(context.Background(), id)
	if err != nil {
		return replyWorkError(call, err)
	}
	if err := authorizeWork(w, s.callerOf(call).identity()); err != nil {
		return replyWorkError(call, err)
	}
	rem, err := s.cfg.Store.Remaining(context.Background(), id)
	if err != nil {
		return replyWorkError(call, err)
	}
	// 第四步 D3-2：回执带上该 work 当前保存的帧头令牌（"cap"），供需要转发的调用方使用。
	// 空串 = 该 work 没有保存过令牌，回执里就不出现这个键（msgpack map 原样照发）。
	capToken, err := s.cfg.Store.WorkCapToken(context.Background(), id)
	if err != nil {
		return replyWorkError(call, err)
	}
	reply := map[string]any{"work": w, "remaining": rem}
	if capToken != "" {
		reply["cap"] = capToken
	}
	return call.Reply(reply)
}

// workLatestRequest 是 work_latest 的入参（M2 S2-2）：按会话解析最近 work 与一个触发条目。
type workLatestRequest struct {
	ConversationID string `msgpack:"conversation_id" json:"conversation_id"`
}

// nativeWorkLatest 按 conversation_id 返回最近更新的 work 及其最近一条消息 id（内部）。
// 门户的 retry / user_hold 只带会话号，reasoner 经此解析目标 work 后再经 work_get 鉴权。
// 归属：authorizeConversationAccess（入口隔离 / work 绑定），越权零副作用。
func (s *Server) nativeWorkLatest(ctx context.Context, call *spv2.Call) error {
	var req workLatestRequest
	if err := call.Frame.DecodeBody(&req); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "work_latest body 无效: "+err.Error(), false, nil)
	}
	cid := strings.TrimSpace(req.ConversationID)
	if cid == "" {
		return call.ReplyError(spv2.CodeInvalidArgument, "work_latest: conversation_id 必填", false, nil)
	}
	c := s.callerOf(call)
	if err := s.authorizeConversationAccess(ctx, cid, "work_latest", c, protocol.CapSessionRead); err != nil {
		return replyWorkError(call, err)
	}
	work, item, ok, err := s.cfg.Store.LatestWorkByConversation(ctx, cid)
	if err != nil {
		return replyWorkError(call, err)
	}
	if !ok {
		return call.ReplyError(spv2.CodeNotFound, "work_latest: 会话 "+cid+" 没有登记过 work", false, nil)
	}
	return call.Reply(map[string]any{"work": work, "item": item})
}

// nativeWorkUpdate 按 §6.3 状态机推进 work 状态（生产里由 reasoner 在轮次边界调用）。
func (s *Server) nativeWorkUpdate(ctx context.Context, call *spv2.Call) error {
	var req workUpdateRequest
	if err := call.Frame.DecodeBody(&req); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "work_update body 无效: "+err.Error(), false, nil)
	}
	id := workIDOf(call, req.Work)
	if id == "" {
		return call.ReplyError(spv2.CodeInvalidArgument, "work_update 需要 work id", false, nil)
	}
	w, err := s.cfg.Store.GetWork(ctx, id)
	if err != nil {
		return replyWorkError(call, err)
	}
	if err := authorizeWork(w, s.callerOf(call).identity()); err != nil {
		return replyWorkError(call, err)
	}
	if err := s.cfg.Store.UpdateStatusFrom(ctx, id, w.Status, req.Status); err != nil {
		return replyWorkError(call, err)
	}
	s.recordWorkTransition(req.Status)
	return call.Reply(map[string]any{"status": req.Status})
}

// 只信名册上的异步幂等声明。超出声明期限或没有声明时，仍可首次派发。
func (s *Server) asyncRetryWindow(name, action string) int64 {
	for _, card := range s.Roster() {
		if card.Name != name {
			continue
		}
		for _, m := range card.Methods {
			if m.Name == action && m.Tool && m.LongRunning && m.Idempotent && m.Shape == spv2.ShapeCall && !m.Streaming {
				return max(m.IdempotencyTTLMS, 0)
			}
		}
	}
	return 0
}

func (s *Server) nativeLeaseCharge(ctx context.Context, call *spv2.Call) error {
	var req leaseChargeRequest
	if err := call.Frame.DecodeBody(&req); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "lease_charge body 无效: "+err.Error(), false, nil)
	}
	id := workIDOf(call, req.Work)
	if id == "" {
		return call.ReplyError(spv2.CodeInvalidArgument, "lease_charge 需要 work id", false, nil)
	}
	w, err := s.cfg.Store.GetWork(ctx, id)
	if err != nil {
		return replyWorkError(call, err)
	}
	actor := s.callerOf(call).identity()
	if err := authorizeWork(w, actor); err != nil {
		return replyWorkError(call, err)
	}
	if callID := call.Frame.CallID; callID != "" || req.ClaimID != "" {
		if actor != w.Agent.ID {
			return call.ReplyError(spv2.CodePermissionDenied, "仅 work 的 agent 可申请工具派发", false, nil)
		}
		if call.WorkID() != id || req.Delta != (spv2.Charge{ToolCalls: 1}) {
			return call.ReplyError(spv2.CodeInvalidArgument, "派发要求相同的 work 且仅扣一次工具额度", false, nil)
		}
		service, action, sync, err := s.cfg.Store.DispatchTarget(ctx, id, callID)
		if errors.Is(err, store.ErrCallNotFound) {
			return call.ReplyError(spv2.CodeConflict, "没有对应的工具调用", false, nil)
		}
		if err != nil {
			return replyWorkError(call, err)
		}
		reservation := store.DispatchRequest{CallID: callID, ClaimID: req.ClaimID}
		if !sync {
			reservation.TTLMS = s.asyncRetryWindow(service, action)
		}
		rem, err := s.cfg.Store.ReserveDispatch(ctx, id, reservation)
		if err != nil {
			return replyWorkError(call, err)
		}
		return call.Reply(map[string]any{"remaining": rem, "call_id": callID})
	}
	rem, err := s.cfg.Store.Charge(ctx, id, req.Delta)
	if err != nil {
		return replyWorkError(call, err)
	}
	return call.Reply(map[string]any{"remaining": rem})
}

func (s *Server) nativeLeaseRelease(ctx context.Context, call *spv2.Call) error {
	var req leaseReleaseRequest
	if err := call.Frame.DecodeBody(&req); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "lease_release body 无效: "+err.Error(), false, nil)
	}
	id := workIDOf(call, req.Work)
	if id == "" {
		return call.ReplyError(spv2.CodeInvalidArgument, "lease_release 需要 work id", false, nil)
	}
	w, err := s.cfg.Store.GetWork(ctx, id)
	if err != nil {
		return replyWorkError(call, err)
	}
	if err := authorizeWork(w, s.callerOf(call).identity()); err != nil {
		return replyWorkError(call, err)
	}
	if err := s.cfg.Store.Release(ctx, id, req.Delta); err != nil {
		return replyWorkError(call, err)
	}
	return call.Reply(map[string]any{"released": true})
}

// sweepWorks 是 spec §6.9 的维护入口：把过期未终态的 work 扫成 stalled，并记指标。
// 失败只记日志（维护动作不阻塞服务），但不会静默改状态：状态只由 SQL 里的条件决定。
func (s *Server) sweepWorks(ctx context.Context) int {
	n, err := s.cfg.Store.SweepExpired(ctx, time.Now())
	if err != nil {
		s.logger.Printf("work sweep 失败: %v", err)
		return 0
	}
	if n > 0 {
		if m := s.Metrics(); m != nil {
			m.Counter("sump_work_stalled_total", "work 停滞数", map[string]string{"reason": "deadline"}, float64(n))
		}
		s.logger.Printf("work sweep: %d 条过期 work 置 stalled", n)
	}
	return n
}

// nativeWorkSweep 暴露一次手动 sweep（运维/测试用；周期 sweep 由 Start 的后台循环负责）。
// 内部面：匿名拒绝，普通调用方必须是名册里的已知服务（authorizeInternal）。
func (s *Server) nativeWorkSweep(ctx context.Context, call *spv2.Call) error {
	if err := s.authorizeInternal("work_sweep", call.Frame.From.Kind, s.callerOf(call).identity()); err != nil {
		return replyWorkError(call, err)
	}
	return call.Reply(map[string]any{"stalled": s.sweepWorks(ctx)})
}

// ---------- 单步收尾的 work 状态推进（S4 缺口修复） ----------
//
// 异步工具在途时 work 记 waiting（reasoner 的 stepCalls）；收尾要把它推到 done，
// 但迁移表不允许 waiting → done 直达（spv2.CanTransition）。这里按「先回 running
// 再收尾」走合法路径，不改迁移表放宽规则：
//   - workStepRunning：推理阶段认领成功（有新的一步在跑）时把非终态 work 置回 running；
//   - workFinishDone：静默 final / 交付收口时把 work 推到 done（已终态则幂等跳过）。

// workStepRunning 把认领了推理步的 work 置回 running。waiting / stalled / open 都经
// 合法迁移回到 running，收尾路径再从 running 走到 done。终态、已是 running、以及
// 迁移表不允许到 running 的状态（orphaned，灾难态由对账 / 人工处置）都不动。
// 失败只记日志：认领已成立，不因状态推进失败丢掉本步（收尾时 workFinishDone 兜底）。
func (s *Server) workStepRunning(ctx context.Context, work string) {
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		s.logWorkAdvance(work, spv2.WorkRunning, err)
		return
	}
	if spv2.IsTerminal(w.Status) || w.Status == spv2.WorkRunning || !spv2.CanTransition(w.Status, spv2.WorkRunning) {
		return
	}
	if err := s.cfg.Store.UpdateStatus(ctx, work, spv2.WorkRunning); err != nil {
		s.logWorkAdvance(work, spv2.WorkRunning, err)
		return
	}
	if s.Service != nil {
		s.recordWorkTransition(spv2.WorkRunning)
	}
}

// workFinishDone 把交付收口 / 静默收尾的 work 推到 done（幂等：已终态不再更新）。
// running 直达 done；waiting / stalled / open 先回 running 再 done（迁移表不允许
// waiting → done 直达，不改表放宽）；orphaned 按迁移表直达 done。失败只记日志。
func (s *Server) workFinishDone(ctx context.Context, work string) {
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		s.logWorkAdvance(work, spv2.WorkDone, err)
		return
	}
	if spv2.IsTerminal(w.Status) {
		return
	}
	if w.Status != spv2.WorkRunning && !spv2.CanTransition(w.Status, spv2.WorkDone) {
		if !spv2.CanTransition(w.Status, spv2.WorkRunning) {
			s.logWorkAdvance(work, spv2.WorkDone, fmt.Errorf("状态 %s 无法经合法迁移到 done", w.Status))
			return
		}
		if err := s.cfg.Store.UpdateStatus(ctx, work, spv2.WorkRunning); err != nil {
			s.logWorkAdvance(work, spv2.WorkRunning, err)
			return
		}
		if s.Service != nil {
			s.recordWorkTransition(spv2.WorkRunning)
		}
	}
	if err := s.cfg.Store.UpdateStatus(ctx, work, spv2.WorkDone); err != nil {
		s.logWorkAdvance(work, spv2.WorkDone, err)
		return
	}
	if s.Service != nil {
		s.recordWorkTransition(spv2.WorkDone)
	}
}

// logWorkAdvance 记录 work 状态推进失败（收尾是 best-effort，失败留痕不静默）。
func (s *Server) logWorkAdvance(work, to string, err error) {
	if s.logger != nil {
		s.logger.Printf("work %s 状态推进到 %s 失败: %v", work, to, err)
	}
}
