package session

// 账本对账（批 B 去合成后）：启动即扫 + 周期扫库（间隔 = 设置项 reconcile.interval_ms），
// 与既有 owner 对账（reconcile.go 的 reconcileCalls）共用同一个循环。
//
// **硬边界：对账只做账本读写、本地判断与向 work.agent 发 resume，绝不调用 shell / files /
// mcp 等业务工具的业务方法，也不合成工具终态。** 补派发 = 把触发重新打开为待处理并唤醒
// agent，由 reasoner 在 step_open 的 redispatch 阶段拿原 call_id / input 按原幂等键重发；
// 等待到期 / 未受理收口 = 写 local_judgments 并在同一事务登记 judgment 触发，提交成功后
// 经现有 resume 链唤醒（revises_id 非空的修订只写信息/审计，不建立可行动唤醒）。
//
// 逐类规则（一轮内按序执行；同一触发一轮内至多唤醒一次，woken 集合去重）：
//
//	a. 过期租约的触发（running 且 lease_until 已过）：
//	   先 releaseA2AForTrigger 回队本次领取的 A2A 消息；
//	   - 有「已开账、未受理」的调用：受理期限（call.accept_timeout_ms，自开账起算）
//	     已过或补派发已达上限（redispatchCap=3，计数落 trigger_states.redispatch_count）
//	     → 为每个未受理调用写 wait_expired 本地判断，再把触发收口为 completed（不改 calls 行）；
//	     否则记一次补派发、重新打开为待处理并唤醒（step_open 返回 redispatch）。
//	   - 没有未受理调用：直接重新打开为待处理并唤醒（模型可能调到一半崩溃，提交尚未发生）。
//	a′. completed 触发带未受理调用（step_commit(calls) 已落账但派发前崩溃——M2 边界 1
//	   的场景；提交即收口触发，这类崩溃不会留下 running 租约）：开账仍在受理期限内
//	   → 不动（派发可能正在进行）；已过期限 → 补派发未达上限时重新打开为待处理并唤醒
//	   （redispatch），达上限或已有等待到期判断后只写 wait_expired 判断（触发保持 completed）。
//	b. 超期未终态的在途调用（已受理 running）→ 写 wait_expired 本地判断并唤醒；
//	   calls 行保持原值；paused 不判（暂停的收口归 owner / cancel）。
//	b′. exec=unknown 的调用 → 幂等确保 execution_unknown 判断存在（崩溃恢复），不压成 failed/done。
//	c. 无存活租约的待处理触发 → 唤醒（上一次通知可能丢失）；judgment 触发不经在途计数闸门。
//	d. completing 的交付超过 deliver.retry_ms 仍未收口 → 以 deliver 阶段唤醒
//	   （持有活租约 = 正有人重发，不打扰；session 自己不投递任何交付）。
//	e. 闲置 work（running、无在途调用、无存活租约、任务未收口）→ 建 continue 触发并唤醒；
//	   stalled（等人工重试）与终态 work 不自动唤醒。
//
// 幂等（f）：状态转移都带围栏（store 层单事务先判后写）；本地判断按
// (work, call_id, kind, policy, 证据水位) 的幂等键去重（重复对账不增行、不重复唤醒）；
// 补派发计数只在重新打开成功时 +1；continue 触发经 EnsureTriggerPending 幂等建。
// 连续两轮对账账本结果一致（仍待处理的触发会按 c 再通知——那是丢失唤醒的兜底语义，
// 不是重复的账本动作）。
//
// 「当前时间」经 s.now() 可注入（测试推进时间）；对账不改 work 状态（waiting/stalled
// 联动随 S2 收尾链路）。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

const (
	// defaultReconcileIntervalMS 是对账周期默认值（与既有 owner 对账的 30s 一致）。
	defaultReconcileIntervalMS = 30000
	// defaultCallAcceptTimeoutMS 是调用开账后的受理期限默认值：工具受理后应立即
	// 直报 accepted（M1 契约），60s 仍未受理按丢失处理。
	defaultCallAcceptTimeoutMS = 60000
	// defaultDeliverRetryMS 是交付落账后等待入口确认的默认时长（15s）：超过仍未
	// 收口（trigger_complete）的 completing 触发以 deliver 阶段唤醒，reasoner 用
	// 同一 deliver_id 重发，入口按幂等键去重（精确一次由入口侧保证）。
	defaultDeliverRetryMS = 15000
	// defaultCallExecTimeoutMS 是已受理调用的执行期限兜底默认值（1 小时）：
	// 覆盖调用的整个生命周期，比业务工具自身的执行超时宽裕得多——只有工具
	// 永不回报（进程消失 / 补报丢失）才会触到它，任务不会无限挂起。
	defaultCallExecTimeoutMS = 3600000
	// redispatchCap 是同一触发的补派发上限（规格定值 3）：达上限后未受理调用
	// 由 wait_expired 本地判断给出说法并把触发收口为 completed，不再无限重发。
	redispatchCap = 3
)

// 对账动作的低基数指标（不带业务 label）。
const (
	ledgerRedispatchMetric = "sump_ledger_reconcile_redispatch_total"
	ledgerWakeMetric       = "sump_ledger_reconcile_wakes_total"
)

// reconcileLedger 跑一轮账本对账（周期循环与测试共用）。
func (s *Server) reconcileLedger(ctx context.Context) {
	s.reconcileLedgerAt(ctx, s.now(), s.Metrics())
}

// reconcileLedgerAt 是可测形态：now 可注入，metrics 可为 nil（未启动的服务骨架）。
func (s *Server) reconcileLedgerAt(ctx context.Context, now time.Time, metrics *spv2.Registry) {
	triggers, err := s.cfg.Store.ListTriggerStates(ctx)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 读触发状态失败: %v", err)
		}
		return
	}
	// woken 记录本轮已唤醒的触发（f：a 与 c 等同时命中时不重复唤醒同一触发）。
	woken := map[string]bool{}

	// a：过期租约的触发。
	for _, tr := range triggers {
		if tr.State != store.TriggerStateRunning || !triggerLeaseExpired(tr, now) {
			continue
		}
		s.reconcileExpiredTrigger(ctx, tr, now, woken, metrics)
	}
	// a′：completed 触发带未受理调用（提交与派发之间崩溃）。
	for _, tr := range triggers {
		if tr.State != store.TriggerStateCompleted {
			continue
		}
		s.reconcileCompletedUnaccepted(ctx, tr, now, woken, metrics)
	}
	// b：超期未终态的在途调用（在 a/a′ 之后读账本，calls 行保持原值，只写 wait_expired 判断）。
	s.reconcileOverdueCalls(ctx, now, metrics)
	// b′：exec=unknown 的调用幂等补齐 execution_unknown 判断（崩溃恢复；不改 calls 行、不压终态）。
	s.reconcileUnknownCallJudgments(ctx, now, metrics)
	// c：无存活租约的待处理触发 → 唤醒（上一次通知可能丢失）。
	// a/a′ 本轮刚重新打开并唤醒过的触发经 woken 去重，不再重复通知。
	for _, tr := range triggers {
		if tr.State != store.TriggerStatePending || triggerLeaseActive(tr, now) {
			continue
		}
		if woken[triggerKey(tr.Work, tr.TriggerKind, tr.TriggerItem)] {
			continue
		}
		w, ok := s.workForReconcile(ctx, tr.Work)
		if !ok {
			continue
		}
		s.notifyReconcileWake(w, tr, "reason", woken, metrics)
	}
	// d：completing 的交付落账后超过 deliver.retry_ms 仍未收口 → 以 deliver 阶段唤醒。
	// reasoner 经 step_open（phase=deliver）取同一 deliver_id 重发；session 不投递交付。
	// 持有活租约的 completing 触发说明正有人在重发，不打扰。
	for _, tr := range triggers {
		if tr.State != store.TriggerStateCompleting || triggerLeaseActive(tr, now) {
			continue
		}
		if woken[triggerKey(tr.Work, tr.TriggerKind, tr.TriggerItem)] {
			continue
		}
		w, ok := s.workForReconcile(ctx, tr.Work)
		if !ok {
			continue
		}
		row, err := s.cfg.Store.GetDelivery(ctx, tr.Work, tr.TriggerKind, tr.TriggerItem)
		if err != nil {
			if s.logger != nil {
				s.logger.Printf("账本对账: completing 触发（%s/%s/%s）读不到交付意图（不改写，留日志）: %v",
					tr.Work, tr.TriggerKind, tr.TriggerItem, err)
			}
			continue
		}
		if row.State == store.DeliveryStateSent {
			continue // 已送达待收口的竞态：trigger_complete 会收口，不重发
		}
		updated, err := time.Parse(time.RFC3339Nano, row.UpdatedAt)
		if err != nil {
			if s.logger != nil {
				s.logger.Printf("账本对账: 交付意图 %s 的 updated_at 无法解析，跳过重发判定: %v", row.DeliverID, err)
			}
			continue
		}
		if now.Sub(updated) <= time.Duration(s.currentDeliverRetryMS())*time.Millisecond {
			continue
		}
		s.notifyReconcileWake(w, tr, "deliver", woken, metrics)
	}
	// e：闲置 work → 建 continue 触发并唤醒。
	s.reconcileIdleWorks(ctx, now, woken, metrics)
}

// reconcileIdleWorks 处理闲置 work（规则 e）：状态 running、没有在途调用、没有
// 存活租约、任务尚未收口 → 创建 continue 触发（item 指向该 work 最近一条消息）
// 并唤醒。stalled（等人工重试）与终态 work 不自动唤醒（状态筛选已排除）。
//
// 「任务尚未收口」以账本能判断的事实为准：无交付意图行（final 已落账 = 收口或
// 在等入口确认）、无在途调用、无未完成的触发（pending/completing/assembled/running
// 任一存在都不算闲置——pending 归 c、completing 归 d、running 归 a 或正在进行）。
// 判定（judgement=done）落任务状态的联动随 S2 收尾链路，这里不猜消息 meta。
//
// 幂等：continue 触发经 EnsureTriggerPending 建（同 item 已存在不重复建；已
// completed 不重开不唤醒）；建出 pending 后本轮若再扫到也经 woken 去重。下一轮
// 该 work 因存在 pending 触发不再算闲置，由 c 兜底重通知。
func (s *Server) reconcileIdleWorks(ctx context.Context, now time.Time, woken map[string]bool, metrics *spv2.Registry) {
	ids, err := s.cfg.Store.ListWorkIDsByStatus(ctx, spv2.WorkRunning)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 列举 running work 失败（本轮跳过闲置判定）: %v", err)
		}
		return
	}
	if len(ids) == 0 {
		return
	}
	// 重新读触发状态：a/a′ 本轮的重新打开 / 收口要反映到闲置判定里。
	triggers, err := s.cfg.Store.ListTriggerStates(ctx)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 重读触发状态失败（本轮跳过闲置判定）: %v", err)
		}
		return
	}
	unfinished := map[string]bool{} // 有未完成触发的 work
	for _, tr := range triggers {
		switch tr.State {
		case store.TriggerStatePending, store.TriggerStateCompleting, store.TriggerStateAssembled, store.TriggerStateRunning:
			unfinished[tr.Work] = true
		}
	}
	for _, id := range ids {
		if unfinished[id] {
			continue
		}
		n, err := s.cfg.Store.CountInFlightCalls(ctx, id)
		if err != nil || n > 0 {
			continue
		}
		nd, err := s.cfg.Store.CountDeliveriesOfWork(ctx, id)
		if err != nil || nd > 0 {
			continue
		}
		msgs, err := s.cfg.Store.RecentMessagesByWork(ctx, id, 1)
		if err != nil || len(msgs) == 0 {
			continue // 没有任何消息：没有可组装的触发条目，等第一条输入
		}
		item := msgs[len(msgs)-1].ItemID
		state, err := s.cfg.Store.EnsureTriggerPending(ctx, id, "continue", item, now)
		if err != nil {
			if s.logger != nil {
				s.logger.Printf("账本对账: 建 continue 触发失败（work=%s item=%s）: %v", id, item, err)
			}
			continue
		}
		if state != store.TriggerStatePending {
			continue // completed = 同一事实已推进过；running/completing 不动既有围栏
		}
		w, ok := s.workForReconcile(ctx, id)
		if !ok {
			continue
		}
		s.notifyReconcileWake(w, store.TriggerStateRow{Work: id, TriggerKind: "continue", TriggerItem: item}, "reason", woken, metrics)
	}
}

// triggerLeaseActive 判断触发行是否持有未过期租约（空 / 解析失败按无租约）。
func triggerLeaseActive(tr store.TriggerStateRow, now time.Time) bool {
	if tr.LeaseUntil == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, tr.LeaseUntil)
	if err != nil {
		return false
	}
	return t.After(now)
}

// reconcileOverdueCalls 处理「已受理但超过执行期限仍无终态」的调用（规则 b）：
// 写 wait_expired 本地判断（与 judgment 触发同事务）并在提交成功后经现有 resume 链唤醒；
// calls 行保持原值（不合成 timeout/failed 终态、不写工具回执/工具消息）。
//
// 期限取值：优先用 calls 行已有的 exec_deadline_ms；没有（<=0）用设置项
// call.exec_timeout_ms（默认 3600000）。起算点与既有 createdExpired 同口径——
// 自本地意图落库（created_at）起算：exec_deadline_ms 的既有语义就是「从开账起
// 允许执行的时长」，兜底期限沿用同一口径，不另造第二种时间基准。
//
// 只看 running（已受理且在执行）：created 的生死由 a/a′ 与既有 dispatch_unconfirmed
// 规则处理；paused 不判执行超时（暂停是 owner 确认的事实），其收口走 resume / cancel
// 或 owner 对账；unknown 由 owner 对账保守合并并在 b′ 幂等确保执行未知判断。
func (s *Server) reconcileOverdueCalls(ctx context.Context, now time.Time, metrics *spv2.Registry) {
	rows, err := s.cfg.Store.ListCallsForReconcile(ctx)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 读在途调用失败（本轮跳过超期判定）: %v", err)
		}
		return
	}
	works := map[string]spv2.Work{} // 本轮 work 缓存（终态 / 不存在的记零值）
	for _, row := range rows {
		if row.Exec != store.CallExecRunning {
			continue
		}
		expired, err := s.execDeadlineExpired(row, now)
		if err != nil {
			if s.logger != nil {
				s.logger.Printf("账本对账: call %s 的 created_at 无法解析，跳过超期判断: %v", row.ID, err)
			}
			continue
		}
		if !expired {
			continue
		}
		w, seen := works[row.Work]
		if !seen {
			var ok bool
			w, ok = s.workForReconcile(ctx, row.Work)
			if !ok {
				w = spv2.Work{}
			}
			works[row.Work] = w
		}
		if w.ID == "" {
			continue // work 不存在或已终态：不改写、不唤醒
		}
		deadlineMS := row.ExecDeadlineMS
		policyKey := judgmentPolicyExecDeadline
		if deadlineMS <= 0 {
			deadlineMS = int64(s.currentCallExecTimeoutMS())
			policyKey = judgmentPolicyExecTimeout
		}
		in := waitExpiredJudgmentInput(row, "exec_timeout", policyKey, fmt.Sprintf("%d", deadlineMS),
			s.waitDeadlineAt(row, deadlineMS), now)
		s.appendJudgmentAndWake(ctx, w, in, nil, metrics)
	}
}

// reconcileUnknownCallJudgments 幂等补齐 exec=unknown 调用的 execution_unknown 判断（规则 b′）：
// 状态迁移与判断写入之间崩溃时由周期对账恢复；不改 calls 行、不把未知压成终态。
func (s *Server) reconcileUnknownCallJudgments(ctx context.Context, now time.Time, metrics *spv2.Registry) {
	rows, err := s.cfg.Store.ListCallsForReconcile(ctx)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 读未知调用失败（本轮跳过执行未知判断补齐）: %v", err)
		}
		return
	}
	for _, row := range rows {
		if row.Exec != store.CallExecUnknown {
			continue
		}
		w, ok := s.workForReconcile(ctx, row.Work)
		if !ok {
			continue
		}
		var in store.JudgmentInput
		switch {
		case row.Phase == store.CallPhaseOrphaned:
			in = executionUnknownJudgmentInput(row, "owner_handle_unknown", judgmentPolicyOwner, "orphaned", "", now)
		case row.Reason == "dispatch_unconfirmed":
			deadlineMS := row.ExecDeadlineMS
			if deadlineMS <= 0 {
				deadlineMS = int64(s.currentCallExecTimeoutMS())
			}
			in = executionUnknownJudgmentInput(row, "dispatch_unconfirmed", judgmentPolicyExecDeadline,
				fmt.Sprintf("%d", deadlineMS), s.waitDeadlineAt(row, deadlineMS), now)
		default:
			in = executionUnknownJudgmentInput(row, "owner_reports_unknown", judgmentPolicyOwner, "owner_reported_unknown", "", now)
		}
		s.appendJudgmentAndWake(ctx, w, in, nil, metrics)
	}
}

// execDeadlineExpired 判断已受理调用是否超过执行期限（自 created_at 起算）。
func (s *Server) execDeadlineExpired(row store.CallRow, now time.Time) (bool, error) {
	deadlineMS := row.ExecDeadlineMS
	if deadlineMS <= 0 {
		deadlineMS = int64(s.currentCallExecTimeoutMS())
	}
	created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
	if err != nil {
		return false, err
	}
	return now.Sub(created) > time.Duration(deadlineMS)*time.Millisecond, nil
}

// triggerKey 是本轮去重用的触发键。
func triggerKey(work, kind, item string) string {
	return work + "\x00" + kind + "\x00" + item
}

// triggerLeaseExpired 判断触发行是否「有租约且已过期」（lease_until 空 = 无租约）。
// 时间戳解析失败按未过期处理并留待下一轮（不把坏数据当过期去改写）。
func triggerLeaseExpired(tr store.TriggerStateRow, now time.Time) bool {
	if tr.LeaseUntil == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, tr.LeaseUntil)
	if err != nil {
		return false
	}
	return !t.After(now)
}

// workForReconcile 读触发所属 work；不存在 / 已终态返回 ok=false（终态 work 不唤醒、
// 不改触发——收口后的 work 只剩历史事实）。
func (s *Server) workForReconcile(ctx context.Context, work string) (spv2.Work, bool) {
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 读 work %s 失败（本轮跳过）: %v", work, err)
		}
		return spv2.Work{}, false
	}
	if spv2.IsTerminal(w.Status) {
		return spv2.Work{}, false
	}
	return w, true
}

// reconcileExpiredTrigger 处理一个「running 且租约已过期」的触发（规则 a）。
func (s *Server) reconcileExpiredTrigger(ctx context.Context, tr store.TriggerStateRow, now time.Time, woken map[string]bool, metrics *spv2.Registry) {
	w, ok := s.workForReconcile(ctx, tr.Work)
	if !ok {
		return
	}
	// 先回队本次领取的 A2A 消息（只回队租约已过期的 claimed，不抢在途消息）。
	if _, err := s.cfg.Store.ReleaseA2AForTrigger(ctx, tr.Work, tr.TriggerKind, tr.TriggerItem, now); err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 回队触发（%s/%s/%s）的 A2A 消息失败: %v", tr.Work, tr.TriggerKind, tr.TriggerItem, err)
		}
	}
	unaccepted, err := s.cfg.Store.UnacceptedStepCalls(ctx, tr.Work, tr.TriggerKind, tr.TriggerItem)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("账本对账: 读触发（%s/%s/%s）的未受理调用失败: %v", tr.Work, tr.TriggerKind, tr.TriggerItem, err)
		}
		return
	}
	if len(unaccepted) == 0 {
		// 没有未受理调用：模型可能调到一半崩溃（提交尚未发生），重新打开并唤醒。
		if _, err := s.cfg.Store.ReopenExpiredTrigger(ctx, tr.Work, tr.TriggerKind, tr.TriggerItem, now, false); err != nil {
			s.logReconcileFence("重新打开", tr, err)
			return
		}
		s.notifyReconcileWake(w, tr, "reason", woken, metrics)
		return
	}
	if s.acceptWindowExpired(unaccepted, now) || tr.RedispatchCount >= redispatchCap {
		// 受理期限已过或补派发达上限：为每个未受理调用写 wait_expired 本地判断
		// （与 judgment 触发同事务；不写工具回执/工具消息、不改 calls 行），全部成功后
		// 再把触发收口为 completed（合法触发维护，不代表调用终态）。
		reason := "accept_timeout"
		if tr.RedispatchCount >= redispatchCap && !s.acceptWindowExpired(unaccepted, now) {
			reason = "redispatch_cap"
		}
		allOK := true
		for _, row := range unaccepted {
			in := s.waitExpiredJudgmentForExpiredTrigger(row, reason, tr.RedispatchCount, now)
			if _, ok := s.appendJudgmentAndWake(ctx, w, in, woken, metrics); !ok {
				allOK = false
			}
		}
		if !allOK {
			return
		}
		if err := s.cfg.Store.CompleteExpiredTrigger(ctx, tr.Work, tr.TriggerKind, tr.TriggerItem, now); err != nil {
			s.logReconcileFence("超时收口", tr, err)
		}
		return
	}
	// 补派发：计数落账本、重新打开为待处理并唤醒；session 不派发任何业务调用，
	// reasoner 的 step_open 会以 redispatch 阶段返回原 call_id / input。
	if _, err := s.cfg.Store.ReopenExpiredTrigger(ctx, tr.Work, tr.TriggerKind, tr.TriggerItem, now, true); err != nil {
		s.logReconcileFence("补派发重新打开", tr, err)
		return
	}
	recordReconcileMetric(metrics, ledgerRedispatchMetric, 1, nil)
	s.notifyReconcileWake(w, tr, "reason", woken, metrics)
}

// reconcileCompletedUnaccepted 处理 completed 触发下「已开账、未受理」的调用（规则 a′）：
// step_commit(calls) 落账即收口触发，reasoner 在派发前崩溃时不会留下 running 租约，
// 只有这里能兜住（M2 边界 1）。开账仍在受理期限内不动（派发可能正在进行，补派发
// 靠幂等键也不会重复执行，但没必要抢跑）；已过期限则补派发（重新打开 → redispatch），
// 达上限后写 wait_expired 本地判断（触发保持 completed，不合成工具终态）。
// 已完成 accept_timeout 结论的触发不再被重开：calls 保持 created（不再被本地合成标败），
// 以已写入的等待到期判断为停止条件。
func (s *Server) reconcileCompletedUnaccepted(ctx context.Context, tr store.TriggerStateRow, now time.Time, woken map[string]bool, metrics *spv2.Registry) {
	unaccepted, err := s.cfg.Store.UnacceptedStepCalls(ctx, tr.Work, tr.TriggerKind, tr.TriggerItem)
	if err != nil || len(unaccepted) == 0 {
		return
	}
	if !s.acceptWindowExpired(unaccepted, now) {
		return
	}
	w, ok := s.workForReconcile(ctx, tr.Work)
	if !ok {
		return
	}
	if tr.RedispatchCount >= redispatchCap {
		for _, row := range unaccepted {
			in := waitExpiredJudgmentInput(row, "redispatch_cap", judgmentPolicyRedispatchCap,
				fmt.Sprintf("%d", redispatchCap), fmt.Sprintf("redispatch_count=%d", tr.RedispatchCount), now)
			s.appendJudgmentAndWake(ctx, w, in, woken, metrics)
		}
		return
	}
	alreadyJudged := false
	for _, row := range unaccepted {
		if s.hasTerminalWaitJudgment(ctx, tr.Work, row.ID) {
			alreadyJudged = true
			break
		}
	}
	if alreadyJudged {
		for _, row := range unaccepted {
			if s.hasTerminalWaitJudgment(ctx, tr.Work, row.ID) {
				continue
			}
			in := s.waitExpiredJudgmentForExpiredTrigger(row, "accept_timeout", tr.RedispatchCount, now)
			s.appendJudgmentAndWake(ctx, w, in, woken, metrics)
		}
		return
	}
	if _, err := s.cfg.Store.ReopenCompletedTrigger(ctx, tr.Work, tr.TriggerKind, tr.TriggerItem, now); err != nil {
		s.logReconcileFence("补派发重新打开（completed）", tr, err)
		return
	}
	recordReconcileMetric(metrics, ledgerRedispatchMetric, 1, nil)
	s.notifyReconcileWake(w, tr, "reason", woken, metrics)
}

// acceptWindowExpired 判断是否有未受理调用已超过受理期限（自开账 created_at 起算）。
// created_at 解析失败按未过期处理（不把坏数据当超时依据）。
func (s *Server) acceptWindowExpired(rows []store.CallRow, now time.Time) bool {
	limit := time.Duration(s.currentCallAcceptTimeoutMS()) * time.Millisecond
	for _, row := range rows {
		created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
		if err != nil {
			continue
		}
		if now.Sub(created) > limit {
			return true
		}
	}
	return false
}

// notifyReconcileWake 唤醒触发的 agent（best-effort，触发状态已持久化）并记本轮去重。
// stalled 的 work 等待人工重试，不自动唤醒（账本维护动作照做，唤醒留给人工 retry）。
func (s *Server) notifyReconcileWake(w spv2.Work, tr store.TriggerStateRow, phase string, woken map[string]bool, metrics *spv2.Registry) {
	key := triggerKey(tr.Work, tr.TriggerKind, tr.TriggerItem)
	if woken[key] {
		return
	}
	if w.Status == spv2.WorkStalled {
		return
	}
	woken[key] = true
	recordReconcileMetric(metrics, ledgerWakeMetric, 1, nil)
	s.safeNotifyReconcilePhase(w, tr.Work, tr.TriggerKind, tr.TriggerItem, phase)
}

// logReconcileFence 记录围栏冲突（并发认领 / 收口抢先）与其它失败：冲突是正常竞态，
// 本轮让位；其它错误留日志待下一轮重试。
func (s *Server) logReconcileFence(op string, tr store.TriggerStateRow, err error) {
	if s.logger == nil || err == nil {
		return
	}
	if errors.Is(err, store.ErrTriggerConflict) {
		s.logger.Printf("账本对账: %s触发（%s/%s/%s）让位（围栏不符，可能已被认领或收口）: %v",
			op, tr.Work, tr.TriggerKind, tr.TriggerItem, err)
		return
	}
	s.logger.Printf("账本对账: %s触发（%s/%s/%s）失败: %v", op, tr.Work, tr.TriggerKind, tr.TriggerItem, err)
}
