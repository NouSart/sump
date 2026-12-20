package session

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

const (
	ledgerJudgmentMetric = "sump_ledger_reconcile_judgments_total"

	judgmentPolicyExecDeadline  = "call.exec_deadline_ms"
	judgmentPolicyExecTimeout   = "call.exec_timeout_ms"
	judgmentPolicyAcceptTimeout = "call.accept_timeout_ms"
	judgmentPolicyRedispatchCap = "redispatch_cap"
	judgmentPolicyOwner         = "owner_reconcile"

	judgmentUncertaintyUnknown = "execution_outcome_unknown"

	judgmentActionWaitAndVerify   = "等待并查证：执行结果尚未确定，这是 session 的判断，不是工具终态；不要自动重试有副作用的操作，必要时上报人工。"
	judgmentActionReportAndVerify = "上报人工并查证：执行结果未知，这是 session 的判断，不是工具终态，也不证明结果不会送达；不要自动重试有副作用的操作。"
	judgmentActionReviseInfoOnly  = "查证并上报人工：新事实已入账，此判断仅作信息更新与审计，请以真实回执为准，不自动重放有副作用的操作。"
)

func waitExpiredJudgmentInput(row store.CallRow, cause, policyKey, policyValue, deadlineAt string, now time.Time) store.JudgmentInput {
	summary := fmt.Sprintf("调用 %s（%s__%s）等待策略到期（原因 %s），仍未有工具终态回执；执行真相未知，保持 calls 原状态。",
		row.ID, row.Service, row.Action, cause)
	if row.Reason == store.CallReasonReportPending {
		summary = fmt.Sprintf("调用 %s 的执行端已回报状态 %s，但等待结果到期，尚未收到最终补报。", row.ID, row.Exec)
	}
	return store.JudgmentInput{
		Work: row.Work, CallID: row.ID, Kind: store.JudgmentKindWaitExpired,
		PolicyKey: policyKey, PolicyValue: policyValue, Cause: cause,
		Summary: summary, DeadlineAt: deadlineAt,
		Uncertainty: judgmentUncertaintyUnknown, RecommendedAction: judgmentActionWaitAndVerify,
		Now: now,
	}
}

func executionUnknownJudgmentInput(row store.CallRow, cause, policyKey, policyValue, deadlineAt string, now time.Time) store.JudgmentInput {
	summary := fmt.Sprintf("调用 %s（%s__%s）进入执行未知（原因 %s）：owner 失联、不认识受理句柄或执行状态不可判定；结果未知，保持 calls 原状态，不压成 failed/done/timeout。",
		row.ID, row.Service, row.Action, cause)
	return store.JudgmentInput{
		Work: row.Work, CallID: row.ID, Kind: store.JudgmentKindExecutionUnknown,
		PolicyKey: policyKey, PolicyValue: policyValue, Cause: cause,
		Summary: summary, DeadlineAt: deadlineAt,
		Uncertainty: judgmentUncertaintyUnknown, RecommendedAction: judgmentActionReportAndVerify,
		Now: now,
	}
}

// appendJudgmentAndWake 在单个 SQLite 事务里追加判断并登记 judgment 触发，只有提交成功
// 且真正新增非修订判断后才通知 agent。judgment 唤醒不经过、也不清零 CountInFlightCalls；
// 是否真正起一步仍由 ClaimTrigger 的 work 级互斥决定（冲突时 pending 留存，由交接/规则 c 再唤醒）。
// 修订行（revises_id 非空）只写信息/审计，不建立可行动自动交付唤醒；stalled/终态只写不唤醒。
func (s *Server) appendJudgmentAndWake(ctx context.Context, w spv2.Work, in store.JudgmentInput, woken map[string]bool, metrics *spv2.Registry) (store.JudgmentRow, bool) {
	if in.Now.IsZero() {
		in.Now = s.now()
	}
	res, err := s.cfg.Store.AppendJudgmentWithTrigger(ctx, in)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("本地判断: 写入失败（work=%s call=%s kind=%s，下一轮对账重试）: %v", in.Work, in.CallID, in.Kind, err)
		}
		return store.JudgmentRow{}, false
	}
	if !res.Created {
		return res.Judgment, true
	}
	recordReconcileMetric(metrics, ledgerJudgmentMetric, 1, nil)
	if res.Judgment.RevisesID != "" || res.TriggerState == store.TriggerStateCompleted {
		return res.Judgment, true
	}
	if w.ID == "" || spv2.IsTerminal(w.Status) || w.Status == spv2.WorkStalled {
		return res.Judgment, true
	}
	if woken == nil {
		woken = map[string]bool{}
	}
	s.notifyReconcileWake(w, store.TriggerStateRow{
		Work: in.Work, TriggerKind: store.JudgmentTriggerKind, TriggerItem: res.Judgment.JudgmentID,
	}, "reason", woken, metrics)
	return res.Judgment, true
}

func (s *Server) ensureExecutionUnknownJudgment(ctx context.Context, row store.CallRow, cause, policyKey, policyValue, deadlineAt string, metrics *spv2.Registry) {
	w, err := s.cfg.Store.GetWork(ctx, row.Work)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("本地判断: 读 work %s 失败，跳过执行未知判断（call=%s）: %v", row.Work, row.ID, err)
		}
		return
	}
	in := executionUnknownJudgmentInput(row, cause, policyKey, policyValue, deadlineAt, s.now())
	s.appendJudgmentAndWake(ctx, w, in, nil, metrics)
}

// safeNotifyReconcilePhase 复用现有 resume 通知链，但对服务骨架未启动的直调测试容错：
// 触发已持久化，通知失败/未就绪由规则 c 周期重派兜底，不反过来打断对账落账。
func (s *Server) safeNotifyReconcilePhase(w spv2.Work, work, kind, item, phase string) {
	defer func() {
		if r := recover(); r != nil {
			if s.logger != nil {
				s.logger.Printf("本地判断: 通知跳过（服务未就绪）: work=%s trigger=%s/%s: %v", work, kind, item, r)
			}
		}
	}()
	s.notifyAgentPhase(w, work, kind, item, phase)
}

func (s *Server) waitDeadlineAt(row store.CallRow, deadlineMS int64) string {
	created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
	if err != nil {
		return ""
	}
	return created.Add(time.Duration(deadlineMS) * time.Millisecond).UTC().Format(time.RFC3339Nano)
}

func (s *Server) waitExpiredJudgmentForExpiredTrigger(row store.CallRow, reason string, redispatchCount int, now time.Time) store.JudgmentInput {
	if reason == "redispatch_cap" {
		return waitExpiredJudgmentInput(row, "redispatch_cap", judgmentPolicyRedispatchCap,
			strconv.Itoa(redispatchCap), fmt.Sprintf("redispatch_count=%d", redispatchCount), now)
	}
	limitMS := int64(s.currentCallAcceptTimeoutMS())
	return waitExpiredJudgmentInput(row, "accept_timeout", judgmentPolicyAcceptTimeout,
		strconv.FormatInt(limitMS, 10), s.waitDeadlineAt(row, limitMS), now)
}

func (s *Server) hasTerminalWaitJudgment(ctx context.Context, work, callID string) bool {
	ok, err := s.cfg.Store.HasJudgmentWithPolicy(ctx, work, callID, store.JudgmentKindWaitExpired,
		judgmentPolicyAcceptTimeout, judgmentPolicyRedispatchCap)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 查询 call %s 的等待到期判断失败: %v", callID, err)
		}
		return false
	}
	return ok
}
