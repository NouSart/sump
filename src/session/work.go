package session

// work 账本的原生入口（spec §6.8 内部 method）：由入口 / reasoner 内部调用，
// 不标 Tool、不暴露给模型。会话库是 work 账本的唯一权威。

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/NouSart/sump/spv2"
)

// ---------- 请求体（线路键名即契约） ----------

type workGetRequest struct {
	Work string `msgpack:"work,omitempty" json:"work,omitempty"`
}

type leaseChargeRequest struct {
	Work  string      `msgpack:"work,omitempty" json:"work,omitempty"`
	Delta spv2.Charge `msgpack:"delta" json:"delta"`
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

// authorizeWork 是 §6.5 矩阵在生产的最小实现：owner/runtime 可控制任意 work；
// 其余调用方必须就是这条 work 的 agent/owner/entry（生产里 actor 是服务，按 ID 比对）。
func authorizeWork(w spv2.Work, from spv2.Ref) error {
	switch from.Authority {
	case spv2.AuthorityOwner, spv2.AuthorityRuntime:
		return nil
	}
	if from.ID != "" && (from.ID == w.Agent.ID || from.ID == w.Owner.ID || from.ID == w.Entry.ID) {
		return nil
	}
	return spv2.ErrCode(spv2.CodePermissionDenied, "无权控制 work "+w.ID, false, nil)
}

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
	if err := authorizeWork(w, call.Frame.From); err != nil {
		return replyWorkError(call, err)
	}
	rem, err := s.cfg.Store.Remaining(context.Background(), id)
	if err != nil {
		return replyWorkError(call, err)
	}
	return call.Reply(map[string]any{"work": w, "remaining": rem})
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
	c := callerOf(call)
	if err := s.authorizeConversationAccess(ctx, cid, "work_latest", c); err != nil {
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
	if err := authorizeWork(w, call.Frame.From); err != nil {
		return replyWorkError(call, err)
	}
	if err := s.cfg.Store.UpdateStatus(ctx, id, req.Status); err != nil {
		return replyWorkError(call, err)
	}
	s.recordWorkTransition(req.Status)
	return call.Reply(map[string]any{"status": req.Status})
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
	if err := authorizeWork(w, call.Frame.From); err != nil {
		return replyWorkError(call, err)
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
	if err := authorizeWork(w, call.Frame.From); err != nil {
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
	if err := s.authorizeInternal("work_sweep", call.Frame.From); err != nil {
		return replyWorkError(call, err)
	}
	return call.Reply(map[string]any{"stalled": s.sweepWorks(ctx)})
}
