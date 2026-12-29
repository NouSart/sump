package session

// step_open / step_commit（第三步 M2 S1a）：单步认领与提交的原生入口。
//
//   - step_open：agent 原子认领一次触发（claim_id 围栏 + 租约，时长取设置项 step.lease_ms），
//     按范围组装上下文——入口根 work（无父 work）按**任务**组装（跨该任务的全部 work），
//     子 work 仍按 work；completed 只回 ACK；他人持有未过期租约回 conflict。
//     上下文是认领时的活组装（与 context 方法同一套 assemble 规则与预算），不落快照：
//     既有 context / trigger_complete 保持只读投影，行为不变。
//   - step_commit：先校验围栏（claim_id 必须等于当前存活租约的 claim_id，否则 conflict
//     且零副作用），再单事务落账并释放认领（store.CommitStepAtomic）。
//     outcome 四选一：calls / final / parked / failed；判定（judge）并入 outcome。
//     failed 在同一事务里落失败原文、收口触发并把 work 合法迁移到 stalled（claim 围栏
//     不过的迟到失败一律拒绝且零副作用）。
//
// 鉴权：调用方必须是该 work 的 agent（或 owner / runtime）——入口服务（entry）不算：
// 单步推理是 agent 的职责，入口只投递输入与接收交付。授权先于任何读写。
//
// M2 S1b 接入：outcome.calls 的工具调用项可带 wake / sync / input 派发选项，
// 开账时随 calls 行落库（store 层已具备）；step_open 认领时原子领取 A2A 消息进上下文
// （step_a2a 记录），trigger_complete 时 ack，租约过期由对账回队（releaseA2AForTrigger）。
//
// M2 S1c-1 接入：step_open 的 phase 三选一——reason（正常单步推理，与 wake 的 resume
// 帧同词）/ redispatch（该触发有「已开账、未受理」的调用，回执带 Redispatch[]：
// 原 call_id、服务、动作、开账时保存的 input，由 reasoner 按原幂等键补派发；上下文照常组装）/
// deliver（触发处于 completing，只重发同一 deliver_id 的交付，不重新认领为推理）。
// 对账循环本身在下一小块接入；这里提供认领时的判定与数据来源。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/assemble"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// defaultStepLeaseMS 是单步认领租约的默认时长（毫秒）：须不小于 reasoner 的
// 模型调用超时加余量；生产经设置项 step.lease_ms 调整。
const defaultStepLeaseMS = 180000

// registerSteps 注册单步认领与提交（在 registerNative 里调用；都不是工具）。
func (s *Server) registerSteps() {
	s.HandleNative(stepOpenMethod(), s.nativeStepOpen)
	s.HandleNative(stepCommitMethod(), s.nativeStepCommit)
}

// stepOpenMethod 是 step_open 的服务卡声明。
func stepOpenMethod() spv2.Method {
	return spv2.Method{
		Name:        "step_open",
		Description: "支持逐项许可的执行端带幂等键 dispatch:<本次请求编号>，旧执行端只可认领非补派发步骤。认领一次触发并按范围组装上下文（claim_id 围栏 + 租约；phase=reason 推理 / redispatch 补派发未受理调用 / deliver 重发交付；completed 只回 ACK；租约内他人认领回 conflict）",
		Input: withDesc(objectSchema(map[string]any{
			"work": stringSchema(),
			"trigger": objectSchema(map[string]any{
				"kind": stringSchema(),
				"item": stringSchema(),
			}, "kind", "item"),
		}, "work", "trigger"), "{work, trigger:{kind,item}}（原子认领；根 work 按任务组装，子 work 按 work）"),
		Output: withDesc(objectSchema(map[string]any{
			"claimed":       booleanSchema(),
			"claim_id":      stringSchema(),
			"lease_until":   stringSchema(),
			"scope":         stringSchema(),
			"context":       map[string]any{"type": "object"},
			"phase":         stringSchema(),
			"redispatch":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"completed_ack": booleanSchema(),
			"deliver":       map[string]any{"type": "object"},
			"warnings":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"cap":           stringSchema(),
			"judgment":      map[string]any{"type": "object"},
		}, "claimed", "phase"), "{claimed, claim_id, lease_until, scope, context, phase, redispatch, completed_ack, deliver, warnings, cap, judgment?}（judgment 为可选的只读本地判断投影；不暴露给模型）"),
		Tool: false,
	}
}

// stepCommitMethod 是 step_commit 的服务卡声明。
func stepCommitMethod() spv2.Method {
	return spv2.Method{
		Name:        "step_commit",
		Description: "工具开账时用幂等键 dispatch:<claim_id> 声明派发前逐项申请许可。校验认领围栏后单事务落账本步结果并释放认领（outcome 四选一：calls/final/parked/failed；围栏不匹配回 conflict 且零副作用；同一 work 已有待确认交付时非静默 final 回 conflict 且零副作用；failed 落失败原文并把 work 合法迁移到 stalled）",
		Input: withDesc(objectSchema(map[string]any{
			"work": stringSchema(),
			"trigger": objectSchema(map[string]any{
				"kind": stringSchema(),
				"item": stringSchema(),
			}, "kind", "item"),
			"claim_id":  stringSchema(),
			"reasoning": map[string]any{"type": "object"},
			"outcome":   map[string]any{"type": "object"},
		}, "work", "trigger", "claim_id", "outcome"), "{work, trigger:{kind,item}, claim_id, reasoning?, outcome:{calls|final|parked|failed}}（failed.text 为失败原文；判定并入 outcome；不暴露给模型）"),
		Output: withDesc(objectSchema(map[string]any{
			"calls":   map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"deliver": map[string]any{"type": "object"},
		}), "{calls:[{index, call_id, state:new|exists}], deliver?:{deliver_id, payload}}（不暴露给模型）"),
		Tool: false,
	}
}

// ---------- 原生入口 ----------

func (s *Server) nativeStepOpen(ctx context.Context, call *spv2.Call) error {
	out, err := s.stepOpen(ctx, call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyContextBaseError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeStepCommit(ctx context.Context, call *spv2.Call) error {
	out, err := s.stepCommit(ctx, call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyContextBaseError(call, err)
	}
	return call.Reply(out)
}

// ---------- 鉴权 ----------

// authorizeStepAgent 校验调用方能否代表该 work 走单步：先过 authorizeTargetWork
// （载荷 work 必填、身份属于该 work、匿名拒绝），再收紧到 agent——
// 入口服务（entry）与 owner 都不属于单步推理的调用方；帧里的 authority 不参与判定。
// 认领围栏（claim_id）在 step_commit 内另行校验，这里不放宽。
//
// 第四步 D3-1b：跨会话访问（身份不属于该 work）持 session.write 能力可放行，
// 此时「必须是 agent」这道收紧不适用——能力令牌取代的是身份归属判断，不是认领围栏。
func (s *Server) authorizeStepAgent(ctx context.Context, targetWork string, c caller, op string) (spv2.Work, error) {
	w, err := s.authorizeTargetWork(ctx, targetWork, c, op, protocol.CapSessionWrite)
	if err != nil {
		return spv2.Work{}, err
	}
	if c.crossSession(protocol.CapSessionWrite) && !workMember(w, c.identity()) {
		return w, nil
	}
	if c.identity() != strings.TrimSpace(w.Agent.ID) {
		return spv2.Work{}, authDenied(op, "调用方不是该 work 的 agent")
	}
	return w, nil
}

// ---------- step_open ----------

// stepOpen 是 step_open 的共享实现（handler 只做转发）。
func (s *Server) stepOpen(ctx context.Context, body []byte, c caller) (any, error) {
	var req protocol.StepOpenRequest
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return nil, v2Error(spv2.CodeInvalidArgument, "step_open body 无效: %v", err)
	}
	work := strings.TrimSpace(req.Work)
	kind := strings.TrimSpace(req.Trigger.Kind)
	item := strings.TrimSpace(req.Trigger.Item)
	if work == "" || kind == "" || item == "" {
		return nil, v2Error(spv2.CodeInvalidArgument, "step_open: work / trigger.kind / trigger.item 必填")
	}
	// 授权先于触发存在性 / 认领：越权请求不改任何状态。
	w, err := s.authorizeStepAgent(ctx, work, c, "step_open")
	if err != nil {
		return nil, err
	}
	if spv2.IsTerminal(w.Status) {
		return nil, v2Error(spv2.CodeConflict, "step_open: work %s 已终态（%s），不能再开单步", work, w.Status)
	}
	exists, err := s.cfg.Store.TriggerItemExists(ctx, work, kind, item)
	if err != nil {
		return nil, v2Error(spv2.CodeInternal, "step_open: %v", err)
	}
	if !exists {
		return nil, v2Error(spv2.CodeInvalidArgument, "step_open: trigger.item %s 未落库或不属于 work %s", item, work)
	}

	now := time.Now()
	lease := time.Duration(s.currentStepLeaseMS()) * time.Millisecond
	// 第四步 D3-2：回执带上该 work 当前保存的帧头令牌（触发后续步骤的唤醒里没有令牌，
	// reasoner 只能从这里拿回）；读失败不改认领结论之前的状态——它在认领之前读，失败即整步失败。
	capToken, err := s.cfg.Store.WorkCapToken(ctx, work)
	if err != nil {
		return nil, mapCallError(err)
	}
	claimStep := s.cfg.Store.ClaimFreshTrigger
	if id, ok := strings.CutPrefix(c.idempotencyKey, "dispatch:"); ok && id != "" {
		claimStep = s.cfg.Store.ClaimTrigger
	}
	claim, err := claimStep(ctx, work, kind, item, lease, now)
	if errors.Is(err, store.ErrTriggerConflict) {
		return nil, v2Error(spv2.CodeConflict, "step_open: %v", err)
	}
	if err != nil {
		return nil, v2Error(spv2.CodeInternal, "step_open: %v", err)
	}
	if claim.CompletedAck {
		resp := protocol.StepOpenResponse{
			Phase:        "step",
			CompletedAck: true,
			Warnings:     []string{"本轮触发已完成，只补 ACK；要开始新一轮请换 trigger.item"},
		}
		if err := s.attachStepOpenJudgment(ctx, work, kind, item, &resp); err != nil {
			return nil, v2Error(spv2.CodeInternal, "step_open: %v", err)
		}
		return resp, nil
	}
	resp := protocol.StepOpenResponse{
		Claimed:    true,
		ClaimID:    claim.ClaimID,
		LeaseUntil: claim.LeaseUntil.UTC().Format(time.RFC3339Nano),
		Phase:      "reason",
		Cap:        capToken,
	}
	if claim.State == store.TriggerStateCompleting {
		// 交付已落账、等待入口确认：本步只做重发（同一 deliver_id），不重新组装，
		// 也不把触发重新认领为推理（认领后状态保持 completing，租约照常发放）。
		resp.Phase = "deliver"
		row, err := s.cfg.Store.GetDelivery(ctx, work, kind, item)
		if err != nil {
			return nil, v2Error(spv2.CodeInternal, "step_open: 触发处于 completing 但读不到交付意图: %v", err)
		}
		intent, err := deliveryIntentOf(row)
		if err != nil {
			return nil, v2Error(spv2.CodeInternal, "step_open: %v", err)
		}
		resp.Deliver = &intent
		if err := s.attachStepOpenJudgment(ctx, work, kind, item, &resp); err != nil {
			return nil, v2Error(spv2.CodeInternal, "step_open: %v", err)
		}
		return resp, nil
	}

	// 补派发（M2 S1c-1）：该触发被重新打开（待处理）且 calls 行里有「已开账、未受理」
	// 的调用时，phase=redispatch，回执带原 call_id / 服务 / 动作 / 开账时保存的 input，
	// 已安排补派发后，迟到回报可能让列表变空。仍走补派发收口，避免重复推理。
	unaccepted, err := s.cfg.Store.UnacceptedStepCalls(ctx, work, kind, item)
	if err != nil {
		return nil, v2Error(spv2.CodeInternal, "step_open: %v", err)
	}
	if claim.Redispatch || len(unaccepted) > 0 {
		resp.Phase = "redispatch"
		for _, r := range unaccepted {
			// 已获许可的同步调用以及超过幂等期限的异步调用不能重发。
			if !r.CanDispatch(now) {
				continue
			}
			entry := protocol.RedispatchItem{
				CallID: r.ID, Service: r.Service, Action: r.Action, Input: r.Input, Sync: r.Sync,
			}
			if r.RedispatchUntilMS > 0 {
				// 执行端也要按它看到的名册核对剩余窗口。缺少原始时间时不能当作首次派发。
				start, err := time.Parse(time.RFC3339Nano, r.CreatedAt)
				if err != nil || start.UnixMilli() <= 0 {
					continue
				}
				entry.RetrySinceMS, entry.RetryUntilMS = start.UnixMilli(), r.RedispatchUntilMS
			}
			resp.Redispatch = append(resp.Redispatch, entry)
		}
	}

	// S4 缺口修复：推理阶段认领成功 = 有新的一步在跑，把非终态 work 经合法迁移置回
	// running（waiting → running）。收尾（静默 final / 交付收口）再从 running 走到 done；
	// 不改迁移表放行 waiting → done。redispatch / deliver 阶段不改 work 状态。
	var claimed []store.StepA2AMessage
	if resp.Phase == "reason" {
		s.workStepRunning(ctx, work)
		// 只有新推理才会消费 A2A。恢复原调用时把新消息留给下一步。
		claimed, err = s.cfg.Store.ClaimA2AForStep(ctx, work, kind, item, strings.TrimSpace(w.Agent.ID), lease, now)
		if err != nil {
			return nil, v2Error(spv2.CodeInternal, "step_open: A2A 领取失败: %v", err)
		}
	}

	ctxResp, scope, err := s.assembleStepContext(ctx, w, work, kind, item, now, a2aStepRecords(work, claimed))
	if err != nil {
		return nil, err
	}
	resp.Scope = scope
	resp.Context = &ctxResp
	if err := s.attachStepOpenJudgment(ctx, work, kind, item, &resp); err != nil {
		return nil, v2Error(spv2.CodeInternal, "step_open: %v", err)
	}
	return resp, nil
}

// a2aStepRecords 把本次领取的 A2A 消息投影成组装输入：按用户输入渲染（role=user，
// kind=a2a），归属本 work（默认可见），Seq 用正文消息的会话内序号参与稳定排序。
// 正文只在 messages 存一份（BodyRef 指向它），这里不复制第二份真相。
func a2aStepRecords(work string, msgs []store.StepA2AMessage) []assemble.Record {
	var out []assemble.Record
	for _, m := range msgs {
		out = append(out, assemble.Record{
			ItemID:     strconv.FormatInt(m.BodyRef, 10),
			Current:    true,
			Role:       "user",
			Kind:       "a2a",
			Content:    m.Body,
			WorkID:     work,
			Visibility: "work",
			Seq:        m.Seq,
		})
	}
	return out
}

// releaseA2AForTrigger 供对账在单步租约过期时把本次领取的 A2A 消息回队
// （claimed → pending，清租约与领取记录；只回队租约已过期的 claimed，不抢别人的在途消息）。
// 对账循环在下一小块接入；这里先提供与 ClaimA2AForStep / AckA2AForTrigger 同口径的入口。
func (s *Server) releaseA2AForTrigger(ctx context.Context, work string, trigger protocol.Trigger) (int, error) {
	return s.cfg.Store.ReleaseA2AForTrigger(ctx, work, trigger.Kind, trigger.Item, time.Now())
}

// assembleStepContext 按范围组装本步上下文：入口根 work（无父 work）按任务
// （跨该任务的全部 work，经 assemble 的显式授权通道放行跨 work 记录）；
// 子 work 仍按 work。预算与截断沿用 context 的同一套 assemble 规则。
// 不落快照：这是认领时的活组装，重复认领（租约过期后）会重新组装最新事实。
func (s *Server) assembleStepContext(ctx context.Context, w spv2.Work, work, kind, item string, now time.Time, a2a []assemble.Record) (protocol.ContextResponse, string, error) {
	taskID, err := s.cfg.Store.TaskIDOfWork(ctx, work)
	if errors.Is(err, store.ErrWorkNotFound) {
		return protocol.ContextResponse{}, "", v2Error(spv2.CodeNotFound, "step_open: work %s 不存在", work)
	}
	if err != nil {
		return protocol.ContextResponse{}, "", v2Error(spv2.CodeInternal, "step_open: %v", err)
	}
	if taskID == "" {
		return protocol.ContextResponse{}, "", v2Error(spv2.CodeNotFound,
			"step_open: work %s 未关联任务（先调 work_open 登记 work 与任务）", work)
	}
	task, err := s.cfg.Store.TaskByID(taskID)
	if err != nil {
		return protocol.ContextResponse{}, "", v2Error(spv2.CodeNotFound, "step_open: work %s 所属任务 %q 不存在", work, taskID)
	}

	scope := "work"
	if strings.TrimSpace(w.Parent) == "" {
		scope = "task"
	}
	limit := s.currentHistoryLimit()
	historyTask := ""
	if scope == "task" && limit > 0 {
		historyTask = taskID
	}
	rows, err := s.cfg.Store.ContextMessages(ctx, work, historyTask, currentInput(kind, item), limit)
	if err != nil {
		return protocol.ContextResponse{}, "", v2Error(spv2.CodeInternal, "step_open: %v", err)
	}
	var grants []assemble.Grant
	scopeNote := ""
	if historyTask != "" {
		// 任务范围的跨 work 可见性由 session（账本 owner）显式授权，
		// 不改写消息行自己的 visibility 事实。
		for _, r := range rows {
			grants = append(grants, assemble.Grant{RefKind: "message", RefID: r.ItemID})
		}
		nWorks, err := s.cfg.Store.CountWorksOfTask(ctx, taskID)
		if err != nil {
			return protocol.ContextResponse{}, "", v2Error(spv2.CodeInternal, "step_open: %v", err)
		}
		scopeNote = fmt.Sprintf("按任务组装：本任务含 %d 个 work，上下文跨该任务的全部 work", nWorks)
	}
	history, toolCalls, toolResults := recordsFromMessageRows(rows)
	// 本次领取的 A2A 消息是本步的新输入，不受 history_limit 约束（0 = 不带历史也要带上它们）。
	history = append(history, a2a...)
	out, err := assemble.Assemble(assemble.Input{
		WorkID:         work,
		TaskID:         task.ID,
		ConversationID: task.ConversationID,
		Owner:          w.Owner.ID,
		Entry:          w.Entry.ID,
		TaskName:       task.Name,
		EntryTitles:    s.entryTitles(), // 入口怎么显示看名册名片，不写死门户名
		History:        history,
		ToolCalls:      toolCalls,
		ToolResults:    toolResults,
		Grants:         grants,
		Config:         assemble.DefaultConfig(),
		Trigger:        assemble.Trigger{Kind: kind, Item: item},
		Now:            now,
	})
	if err != nil {
		return protocol.ContextResponse{}, "", v2Error(spv2.CodeInternal, "step_open: 组装失败: %v", err)
	}
	warnings := out.Warnings
	if scopeNote != "" {
		warnings = append(warnings, scopeNote)
	}
	return protocol.ContextResponse{
		Schema:       contextBaseSchema,
		Messages:     toProtocolMessages(out.Messages),
		Task:         task,
		Work:         workViewOf(work, task.ID, w),
		Degraded:     toProtocolDegraded(out.Degraded),
		Warnings:     warnings,
		AssembledAt:  now.UTC().Format(time.RFC3339Nano),
		TriggerState: store.TriggerStateRunning,
	}, scope, nil
}

// ---------- step_commit ----------

// stepCommit 是 step_commit 的共享实现：解码 / 鉴权 / 形状校验后交 store 单事务落账。
func (s *Server) stepCommit(ctx context.Context, body []byte, c caller) (any, error) {
	var req protocol.StepCommitRequest
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return nil, v2Error(spv2.CodeInvalidArgument, "step_commit body 无效: %v", err)
	}
	work := strings.TrimSpace(req.Work)
	kind := strings.TrimSpace(req.Trigger.Kind)
	item := strings.TrimSpace(req.Trigger.Item)
	claimID := strings.TrimSpace(req.ClaimID)
	if work == "" || kind == "" || item == "" || claimID == "" {
		return nil, v2Error(spv2.CodeInvalidArgument, "step_commit: work / trigger.kind / trigger.item / claim_id 必填")
	}
	w, err := s.authorizeStepAgent(ctx, work, c, "step_commit")
	if err != nil {
		return nil, err
	}
	if spv2.IsTerminal(w.Status) {
		return nil, v2Error(spv2.CodeConflict, "step_commit: work %s 已终态（%s），不能再提交", work, w.Status)
	}
	exists, err := s.cfg.Store.TriggerItemExists(ctx, work, kind, item)
	if err != nil {
		return nil, v2Error(spv2.CodeInternal, "step_commit: %v", err)
	}
	if !exists {
		return nil, v2Error(spv2.CodeInvalidArgument, "step_commit: trigger.item %s 未落库或不属于 work %s", item, work)
	}
	taskID, err := s.cfg.Store.TaskIDOfWork(ctx, work)
	if err != nil || taskID == "" {
		return nil, v2Error(spv2.CodeNotFound, "step_commit: work %s 未关联任务，无法落账", work)
	}
	task, err := s.cfg.Store.TaskByID(taskID)
	if err != nil {
		return nil, v2Error(spv2.CodeNotFound, "step_commit: work %s 所属任务 %q 不存在", work, taskID)
	}

	in := store.StepCommitInput{
		Work: work, TriggerKind: kind, TriggerItem: item, ClaimID: claimID,
		// 未声明逐项许可的旧调用方可能已经出站。仅凭 created 不足以重发。
		UntrackedDispatch: c.idempotencyKey != "dispatch:"+claimID,
		ConversationID:    task.ConversationID, TaskID: task.ID, Now: time.Now(),
	}
	if req.Reasoning != nil {
		in.Reasoning = req.Reasoning.Content
	}
	if err := fillStepOutcome(&in, req.Outcome, task); err != nil {
		return nil, err
	}

	receipt, err := s.cfg.Store.CommitStepAtomic(ctx, in)
	if errors.Is(err, store.ErrTriggerConflict) {
		return nil, v2Error(spv2.CodeConflict, "step_commit: %v", err)
	}
	if err != nil {
		return nil, mapCallError(err)
	}
	resp := protocol.StepCommitResponse{}
	for _, r := range receipt.Calls {
		resp.Calls = append(resp.Calls, protocol.CallCommitItem{Index: r.Index, CallID: r.CallID, State: r.State})
	}
	if receipt.DeliverID != "" {
		row, err := s.cfg.Store.GetDelivery(ctx, work, kind, item)
		if err != nil {
			return nil, v2Error(spv2.CodeInternal, "step_commit: 交付意图已落账但读不回: %v", err)
		}
		intent, err := deliveryIntentOf(row)
		if err != nil {
			return nil, v2Error(spv2.CodeInternal, "step_commit: %v", err)
		}
		resp.Deliver = &intent
	}
	// M2 S2-2：缺判定停车登记的催办触发立即唤醒（不等 30s 对账周期），模型据此补判定。
	// best-effort：通知失败（含服务未启动的直调测试）不影响已落账的催办触发。
	if receipt.ReminderItem != "" && !receipt.Replayed {
		if w, werr := s.cfg.Store.GetWork(ctx, work); werr == nil && !spv2.IsTerminal(w.Status) {
			s.safeNotifyAgentWake(w, work, "reminder", receipt.ReminderItem)
		}
	}
	// 静默收尾的 work→done 已与触发收口在同一事务（store.CommitStepAtomic）；非静默 final
	// 的 work 收口在交付收口（trigger_complete 的同一事务）时做——交付未被入口确认前
	// work 保持 running（且有 pending 交付），对账才能以 deliver 阶段唤醒重发。
	// calls / parked / failed 提交成功即清租约：事务提交后交接该 work 最早的 eligible
	// pending 触发（best-effort；通知失败或本进程崩溃由对账规则 c 周期重派兜底）。
	switch in.OutcomeKind {
	case "calls", "parked", "failed":
		s.drainNextPendingTrigger(ctx, work)
	}
	if s.logger != nil {
		s.logger.Printf("step_commit: %s/%s/%s outcome=%s replayed=%v calls=%d deliver=%s",
			work, kind, item, in.OutcomeKind, receipt.Replayed, len(receipt.Calls), receipt.DeliverID)
	}
	return resp, nil
}

// drainNextPendingTrigger 是单步完成后的交接 drain（事务提交后调用，best-effort）：
// 找出该 work 按 (created_at, kind, item) 最早的 pending 触发并尽力唤醒它的 agent。
// work 已终态或 stalled 不自动唤醒（stalled 等人工 retry / 新消息）；没有 pending 触发
// 或通知失败只记日志——触发已持久化，由对账规则 c（与 kind 无关的周期重派）兜底，
// 不会出现「锁住后无人唤醒」的丢唤醒。
func (s *Server) drainNextPendingTrigger(ctx context.Context, work string) {
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("step_commit: 交接读 work %s 失败（触发已持久化，对账兜底）: %v", work, err)
		}
		return
	}
	if spv2.IsTerminal(w.Status) || w.Status == spv2.WorkStalled {
		return
	}
	kind, item, ok, err := s.cfg.Store.NextPendingTrigger(ctx, work)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("step_commit: 交接读 work %s 的待处理触发失败（对账兜底）: %v", work, err)
		}
		return
	}
	if !ok {
		return
	}
	s.safeNotifyAgentResume(w, work, kind, item)
}

// safeNotifyAgentResume 与 notifyAgentPhase 相同，但对「服务骨架未启动」的直调测试容错：
// 通知是 best-effort（触发已持久化、对账兜底），不能反过来打断已提交的 step_commit。
func (s *Server) safeNotifyAgentResume(w spv2.Work, work, kind, item string) {
	defer func() {
		if r := recover(); r != nil {
			if s.logger != nil {
				s.logger.Printf("step_commit: 交接通知跳过（服务未就绪）: work=%s trigger=%s/%s: %v", work, kind, item, r)
			}
		}
	}()
	s.notifyAgentPhase(w, work, kind, item, "reason")
}

// fillStepOutcome 校验 outcome 四选一并填好 store 输入（形状错误一律 invalid_argument，
// 发生在任何落账之前）。
func fillStepOutcome(in *store.StepCommitInput, oc protocol.StepOutcome, task protocol.Task) error {
	n := 0
	for _, set := range []bool{oc.Calls != nil, oc.Final != nil, oc.Parked != nil, oc.Failed != nil} {
		if set {
			n++
		}
	}
	if n != 1 {
		return v2Error(spv2.CodeInvalidArgument, "step_commit: outcome 必须恰好是 calls / final / parked / failed 之一（收到 %d 个）", n)
	}
	switch {
	case oc.Calls != nil:
		if len(oc.Calls.ToolCalls) == 0 {
			return v2Error(spv2.CodeInvalidArgument, "step_commit: outcome.calls 必须带 tool_calls")
		}
		in.OutcomeKind = "calls"
		in.Text = oc.Calls.Text
		j, err := stepJudgementOf(oc.Calls.Judgement)
		if err != nil {
			return err
		}
		in.Judgement = j
		for _, tc := range oc.Calls.ToolCalls {
			name := strings.TrimSpace(tc.Name)
			service, action, ok := strings.Cut(name, "__")
			if !ok || strings.TrimSpace(service) == "" {
				return v2Error(spv2.CodeInvalidArgument,
					"step_commit: 工具名 %q 不是 service__action 形状，无法开账", tc.Name)
			}
			// M2 S1b：派发选项随 calls 行落库（wake 空 = each；input 原样保存供补派发）。
			// 词表校验与 call_open 同口径，形状错误发生在任何落账之前。
			wake := strings.TrimSpace(tc.Wake)
			if wake != "" && wake != store.CallWakeEach && wake != store.CallWakeBatch {
				return v2Error(spv2.CodeInvalidArgument,
					"step_commit: 工具调用 %q 的 wake %q 非法（each|batch）", tc.Name, tc.Wake)
			}
			in.Calls = append(in.Calls, store.StepCallInput{
				Service: service, Action: action, Name: name,
				Arguments: tc.Arguments, Trace: stepCallTrace(name, tc.Arguments),
				Wake: wake, Sync: tc.Sync, Input: tc.Input,
			})
		}
	case oc.Final != nil:
		if strings.TrimSpace(oc.Final.Text) == "" {
			return v2Error(spv2.CodeInvalidArgument, "step_commit: outcome.final 必须带 text（静默也要留记录）")
		}
		in.OutcomeKind = "final"
		in.Text = oc.Final.Text
		in.Silent = oc.Final.Silent
		j, err := stepJudgementOf(oc.Final.Judgement)
		if err != nil {
			return err
		}
		in.Judgement = j
		if !in.Silent {
			payload, err := protocol.EncodePayload(protocol.DeliverPayload{
				Text: oc.Final.Text, ConversationID: task.ConversationID, TaskID: task.ID,
			})
			if err != nil {
				return v2Error(spv2.CodeInternal, "step_commit: 序列化交付载荷失败: %v", err)
			}
			in.DeliverPayload = payload
		}
	case oc.Parked != nil:
		if strings.TrimSpace(oc.Parked.Reason) == "" {
			return v2Error(spv2.CodeInvalidArgument, "step_commit: outcome.parked 必须带 reason")
		}
		in.OutcomeKind = "parked"
		in.Text = oc.Parked.Text
		in.Reason = oc.Parked.Reason
		j, err := stepJudgementOf(oc.Parked.Judgement)
		if err != nil {
			return err
		}
		in.Judgement = j
	case oc.Failed != nil:
		if strings.TrimSpace(oc.Failed.Text) == "" {
			return v2Error(spv2.CodeInvalidArgument, "step_commit: outcome.failed 必须带 text（失败原文）")
		}
		in.OutcomeKind = "failed"
		in.Text = oc.Failed.Text
	}
	return nil
}

// stepJudgementOf 校验并投影判定（status 只认 done / continue，与 reasoner task_status 同口径）。
func stepJudgementOf(j *protocol.StepJudgement) (*store.StepJudgementInput, error) {
	if j == nil {
		return nil, nil
	}
	status := strings.TrimSpace(strings.ToLower(j.Status))
	if status != "done" && status != "continue" {
		return nil, v2Error(spv2.CodeInvalidArgument, "step_commit: judgement.status 只能是 done 或 continue（收到 %q）", j.Status)
	}
	return &store.StepJudgementInput{
		Status: status, Title: protocol.ClampTaskName(j.Title), Note: j.Note, Silent: j.Silent,
	}, nil
}

// stepCallTrace 把一次工具调用变成给人看的轨迹原文（与 reasoner toolCallTrace 同口径）：
// 带 command 参数的工具直接拎出命令，其余显示工具名 + 参数原文。
func stepCallTrace(name, args string) string {
	args = strings.TrimSpace(args)
	if args != "" {
		var parsed struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal([]byte(args), &parsed); err == nil && strings.TrimSpace(parsed.Command) != "" {
			return parsed.Command
		}
		return name + " " + args
	}
	return name
}

// deliveryIntentOf 把 deliveries 行投影成线载荷（payload 是 deliver 载荷的 msgpack 字节）。
func deliveryIntentOf(row store.DeliveryRow) (protocol.DeliveryIntent, error) {
	var payload protocol.DeliverPayload
	if err := protocol.DecodeRaw(row.Payload, &payload); err != nil {
		return protocol.DeliveryIntent{}, fmt.Errorf("交付意图 %s 的载荷无法解析: %w", row.DeliverID, err)
	}
	return protocol.DeliveryIntent{DeliverID: row.DeliverID, Payload: payload}, nil
}
