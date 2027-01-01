package session

import (
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func openDispatchStep(t *testing.T, env *reconcileEnv, work string, mixed bool) (string, protocol.StepCommitResponse) {
	t.Helper()
	item := seedReconcileWork(t, env, work)
	o, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil {
		t.Fatal(err)
	}
	input, err := protocol.EncodePayload(map[string]any{"id": "f1"})
	if err != nil {
		t.Fatal(err)
	}
	calls := []protocol.LLMToolCall{{ID: "tc-1", Name: "files__save", Arguments: `{"id":"f1"}`, Sync: true, Input: input}}
	if mixed {
		calls = append(calls, protocol.LLMToolCall{ID: "tc-2", Name: "files__save", Arguments: `{"id":"f1"}`, Sync: true, Input: input},
			protocol.LLMToolCall{ID: "tc-3", Name: "worker__run", Arguments: `{"id":"f1"}`, Input: input})
	}
	return item, reconcileStepCommitCalls(t, env, work, "user", item, o.ClaimID, calls)
}

func TestSyncDispatchMixedRecovery(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := t.Context()
	const work = "mixed-recovery"
	item, r := openDispatchStep(t, env, work, true)
	id := r.Calls[0].CallID
	charge := func(client *service.Service, frameWork string, delta spv2.Charge) error {
		raw, err := client.CallWithHeader(ctx, "session", "lease_charge", map[string]any{"work": work, "delta": delta}, frameWork, service.CallHeader{CallID: id})
		if err != nil {
			return err
		}
		var reply struct {
			CallID string `msgpack:"call_id"`
		}
		if protocol.DecodeRaw(raw, &reply) != nil || reply.CallID != id {
			t.Fatal("缺少匹配的同步派发许可")
		}
		return nil
	}
	one := spv2.Charge{ToolCalls: 1}
	if err := charge(env.entry, work, one); err == nil {
		t.Fatal("入口不能代替 agent 领派发许可")
	}
	if err := charge(env.agent, "another-work", one); err == nil {
		t.Fatal("帧与请求中的 work 不一致")
	}
	if err := charge(env.agent, work, spv2.Charge{Tokens: 1}); err == nil {
		t.Fatal("同步许可不能用其他预算替代")
	}
	if err := charge(env.agent, work, one); err != nil {
		t.Fatal(err)
	}
	if err := charge(env.agent, work, one); err == nil {
		t.Fatal("重复授予派发许可")
	}
	now := time.Now().Add(61 * time.Second)
	env.srv.reconcileLedgerAt(ctx, now, nil)
	for i, c := range r.Calls {
		j, ok, err := env.st.LatestJudgmentForCall(ctx, work, c.CallID)
		if err != nil || ok != (i == 0) || ok && (j.Kind != store.JudgmentKindWaitExpired || j.Uncertainty != judgmentUncertaintyUnknown) {
			t.Fatalf("调用%d判断有误 %+v %v %v", i, j, ok, err)
		}
	}
	msg := postStepA2A(t, env.st, work, "agent-r", "恢复期间的新消息")
	again, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil || again.Phase != "redispatch" || len(again.Redispatch) != 2 || again.Redispatch[0].CallID != r.Calls[1].CallID || !again.Redispatch[0].Sync || again.Redispatch[1].CallID != r.Calls[2].CallID || again.Redispatch[1].Sync {
		t.Fatalf("应仅补派发其余两项: %+v %v", again.Redispatch, err)
	}
	// 重新认领只允许原调用收尾。即使拿着本次正确的 claim_id 也不能改写这一步。
	change := protocol.StepCommitRequest{
		Work: work, Trigger: protocol.Trigger{Kind: "user", Item: item}, ClaimID: again.ClaimID,
		Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{Reason: "等待新结果"}},
	}
	if _, err := callStepCommitAs(t, env.srv, change, testCaller(work, spv2.AgentRef("agent-r"))); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("补派发认领不能重新提交结果: %v", err)
	}
	closeStep := func(client *service.Service, claim string) error {
		_, err := client.CallWithHeader(ctx, "session", "trigger_complete", protocol.TriggerCompletePayload{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: item}}, work, service.CallHeader{IdempotencyKey: "redispatch:" + claim})
		return err
	}
	if err := closeStep(env.entry, again.ClaimID); err == nil {
		t.Fatal("入口不能代替 agent 收口")
	}
	if err := closeStep(env.agent, "stale"); err == nil {
		t.Fatal("过期的认领者不能收口")
	}
	for range 2 {
		if err := closeStep(env.agent, again.ClaimID); err != nil {
			t.Fatal(err)
		}
	}
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleted || row.RedispatchCount != 1 {
		t.Fatalf("补派发未收口: %+v", row)
	}
	if state := workMsgState(t, env.st, msg.ID); state != store.WorkMsgPending {
		t.Fatalf("补派发不经过模型，不得领取新消息，实际 %s", state)
	}
	assertNoBusinessCalls(t, env)
}

// 接手补派发的 agent 再次退出。真实结果、已获许可但未回报、尚未获许可三者不能混淆。
func TestRedispatchLeaseExpiresWithMixedPermissions(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := t.Context()
	const work = "mixed-lease"
	item, r := openDispatchStep(t, env, work, true)
	done, pending, unsent := r.Calls[0].CallID, r.Calls[1].CallID, r.Calls[2].CallID
	before, err := env.st.Remaining(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.ReserveDispatch(ctx, work, store.DispatchRequest{CallID: done}); err != nil {
		t.Fatal(err)
	}
	reply, err := doReport(t, &reportEnv{st: env.st, srv: env.srv}, work, done, spv2.AgentRef("agent-r"), doneReport("done-"+done, 1))
	if err != nil || !reply.Ledgered {
		t.Fatalf("首项结果未入账 %+v %v", reply, err)
	}
	env.srv.reconcileLedgerAt(ctx, time.Now().Add(61*time.Second), nil)
	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil || open.Phase != "redispatch" || len(open.Redispatch) != 2 ||
		open.Redispatch[0].CallID != pending || open.Redispatch[1].CallID != unsent {
		t.Fatalf("恢复时只应返回剩余两项 %+v %v", open.Redispatch, err)
	}
	if _, err := env.st.ReserveDispatch(ctx, work, store.DispatchRequest{CallID: pending, ClaimID: open.ClaimID}); err != nil {
		t.Fatal(err)
	}
	expires, err := time.Parse(time.RFC3339Nano, open.LeaseUntil)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		env.srv.reconcileLedgerAt(ctx, expires.Add(time.Minute), nil)
	}
	if tr := triggerRow(t, env.st, work, "user", item); tr.State != store.TriggerStateCompleted || tr.RedispatchCount != 1 {
		t.Fatalf("过期触发未收口 %+v", tr)
	}
	if row := mustCallRow(t, env.st, done); row.Exec != store.CallExecDone || row.ResultRef == "" {
		t.Fatalf("首项结果被覆盖 %s/%s", row.Exec, row.ResultRef)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 2 {
		t.Fatalf("应当恰有两条本地判断，实有 %d", n)
	}
	for id, uncertainty := range map[string]string{pending: judgmentUncertaintyUnknown, unsent: "dispatch_not_granted"} {
		j, ok, err := env.st.LatestJudgmentForCall(ctx, work, id)
		if err != nil || !ok || j.Kind != store.JudgmentKindWaitExpired || j.PolicyKey != judgmentPolicyAcceptTimeout {
			t.Fatalf("缺少受理期限判断 %s %v", id, err)
		}
		if j.Uncertainty != uncertainty || (id == unsent && !strings.Contains(j.BasisJSON, "未获派发许可")) {
			t.Errorf("调用 %s 记录为 %q，期望 %q", id, j.Uncertainty, uncertainty)
		}
		if row := mustCallRow(t, env.st, id); row.Exec != store.CallExecCreated || row.ResultRef != "" {
			t.Errorf("本地判断不能充当工具结果 %s/%s", row.Exec, row.ResultRef)
		}
		if _, err := env.st.ReserveDispatch(ctx, work, store.DispatchRequest{CallID: id, ClaimID: open.ClaimID}); !spv2.IsCode(err, spv2.CodeConflict) {
			t.Errorf("过期认领不应获派发许可 %v", err)
		}
	}
	after, err := env.st.Remaining(ctx, work)
	if err != nil || before.ToolCalls-after.ToolCalls != 2 {
		t.Fatalf("两次许可应恰扣两份额度，实际 %d %v", before.ToolCalls-after.ToolCalls, err)
	}
	assertNoBusinessCalls(t, env)
}

func TestUnacceptedStandaloneCallHasNoDispatchProof(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "standalone"
	seedReconcileWork(t, env, work)
	id := openReconcileCall(t, env.srv, work, "worker", 300000)
	row := mustCallRow(t, env.st, id)
	in := env.srv.waitExpiredJudgmentForExpiredTrigger(row, "accept_timeout", 0, time.Now().Add(time.Minute))
	result, err := env.st.AppendJudgmentWithTrigger(t.Context(), in)
	if err != nil || !result.Created || result.Judgment.Uncertainty != judgmentUncertaintyUnknown ||
		strings.Contains(result.Judgment.BasisJSON, "未获派发许可") {
		t.Fatalf("独立 call_open 没有步骤许可可查，不能断言未发送 %q %v", result.Judgment.Uncertainty, err)
	}
}

// 扫描和写判断之间，派发许可可能已被提交，此时不能声明“未派发”。
func TestDispatchGrantedAfterExpirySnapshot(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := t.Context()
	const work = "late-permit"
	_, r := openDispatchStep(t, env, work, false)
	id := r.Calls[0].CallID
	snapshot := mustCallRow(t, env.st, id)
	in := env.srv.waitExpiredJudgmentForExpiredTrigger(snapshot, "accept_timeout", 0, time.Now().Add(time.Minute))
	if _, err := env.st.ReserveDispatch(ctx, work, store.DispatchRequest{CallID: id}); err != nil {
		t.Fatal(err)
	}
	result, err := env.st.AppendJudgmentWithTrigger(ctx, in)
	if err != nil || !result.Created || result.Judgment.Uncertainty != judgmentUncertaintyUnknown ||
		strings.Contains(result.Judgment.BasisJSON, "未获派发许可") {
		t.Fatalf("错误使用了旧许可快照 %q %v", result.Judgment.Uncertainty, err)
	}
}

func TestSyncDispatchLateReceipt(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := t.Context()
	for _, point := range []string{"before_claim", "during_recovery"} {
		t.Run(point, func(t *testing.T) {
			work := "late-" + point
			item, r := openDispatchStep(t, env, work, false)
			id := r.Calls[0].CallID
			now := time.Now().Add(61 * time.Second)
			// 对账读到未发记录后，首次派发抢先获准。模拟在这两次事务之间插队。
			pending, err := env.st.UnacceptedStepCalls(ctx, work, "user", item)
			if err != nil || len(pending) != 1 || !pending[0].CanDispatch(now) {
				t.Fatalf("未读到待派发调用: %+v %v", pending, err)
			}
			if _, err := env.st.ReserveDispatch(ctx, work, store.DispatchRequest{CallID: id}); err != nil {
				t.Fatal(err)
			}
			if _, err := env.st.ReopenCompletedTrigger(ctx, work, "user", item, now); err != nil {
				t.Fatal(err)
			}
			var open protocol.StepOpenResponse
			if point == "during_recovery" {
				open, err = reconcileStepOpen(t, env, work, "user", item)
				if err != nil || open.Phase != "redispatch" || len(open.Redispatch) != 0 {
					t.Fatalf("未能补派发: %+v %v", open, err)
				}
			}
			row, err := env.st.GetCall(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			stale := env.srv.waitExpiredJudgmentForExpiredTrigger(row, "accept_timeout", 1, now)
			reply, err := doReport(t, &reportEnv{st: env.st, srv: env.srv}, work, id, spv2.AgentRef("agent-r"), doneReport("late-"+id, 1))
			if err != nil || !reply.Ledgered {
				t.Fatalf("真实回报应入账: %+v %v", reply, err)
			}
			if j, err := env.st.AppendJudgmentWithTrigger(ctx, stale); err != nil || j.Created {
				t.Fatalf("过期快照覆盖了真实回报: %+v %v", j, err)
			}
			if point == "before_claim" {
				open, err = reconcileStepOpen(t, env, work, "user", item)
				if err != nil || open.Phase != "redispatch" || len(open.Redispatch) != 0 {
					t.Fatalf("迟到回报已入账，不能重新推理: phase=%s calls=%d err=%v", open.Phase, len(open.Redispatch), err)
				}
			}
			if _, err := env.st.DB().Exec("UPDATE trigger_states SET lease_until=? WHERE work=? AND trigger_kind='user' AND trigger_item=?", time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), work, item); err != nil {
				t.Fatal(err)
			}
			if err := env.st.CompleteRedispatch(ctx, work, "user", item, open.ClaimID, time.Now()); err == nil {
				t.Fatal("过期的认领者不能收口")
			}
			env.srv.reconcileLedgerAt(ctx, now, nil)
			if tr := triggerRow(t, env.st, work, "user", item); tr.State != store.TriggerStateCompleted || tr.RedispatchCount != 1 {
				t.Fatalf("已收到结果，恢复进程崩溃也不得重新推理: %+v", tr)
			}
		})
	}
}

// 升级过渡期，旧 agent 不使用逐项派发许可。不能把它的 created 行当作未发送。
func TestUntrackedStepDoesNotReplay(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := t.Context()
	const work = "untracked-agent"
	item := seedReconcileWork(t, env, work)
	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil {
		t.Fatal(err)
	}
	trigger := protocol.Trigger{Kind: "user", Item: item}
	req := protocol.StepCommitRequest{Work: work, ClaimID: open.ClaimID, Trigger: trigger, Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{ToolCalls: []protocol.LLMToolCall{
		{ID: "old-1", Name: "files__write", Sync: true, Arguments: "{}", Input: []byte{0x80}},
		{ID: "old-2", Name: "timer__sleep", Arguments: "{}", Input: []byte{0x80}},
	}}}}
	raw, err := env.agent.Call(ctx, "session", "step_commit", req, work)
	if err != nil {
		t.Fatal(err)
	}
	var r protocol.StepCommitResponse
	if err := protocol.DecodeRaw(raw, &r); err != nil || len(r.Calls) != 2 {
		t.Fatalf("旧调用方提交: %+v %v", r, err)
	}
	for i := 1; i <= 2; i++ {
		env.srv.reconcileLedgerAt(ctx, time.Now().Add(time.Duration(i)*61*time.Second), nil)
	}
	if tr := triggerRow(t, env.st, work, "user", item); tr.State != store.TriggerStateCompleted || tr.RedispatchCount != 0 {
		t.Fatalf("不应补派发: %+v", tr)
	}
	for _, c := range r.Calls {
		var n int
		if err := env.st.DB().QueryRow("SELECT COUNT(*) FROM local_judgments WHERE call_id=? AND uncertainty=?", c.CallID, judgmentUncertaintyUnknown).Scan(&n); err != nil || n != 1 {
			t.Fatalf("应保留一条待核实判断: %d %v", n, err)
		}
	}
	assertNoBusinessCalls(t, env)
}

// 升级中若旧执行端先重连，它不能领取要求逐项许可的待补发调用。
func TestSyncDispatchUntrackedRecovery(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := t.Context()
	const work = "no-legacy-recovery"
	item, receipt := openDispatchStep(t, env, work, false)
	env.srv.reconcileLedgerAt(ctx, time.Now().Add(61*time.Second), nil)
	req := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	if _, err := env.agent.Call(ctx, "session", "step_open", req, work); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("旧执行端不能绕开许可直接补发: %v", err)
	}
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStatePending {
		t.Fatalf("拒绝旧执行端不应占用租约: %+v", row)
	}
	raw, err := env.agent.CallWithHeader(ctx, "session", "step_open", req, work, service.CallHeader{IdempotencyKey: "dispatch:" + spv2.NewID()})
	if err != nil {
		t.Fatal(err)
	}
	var open protocol.StepOpenResponse
	if err := protocol.DecodeRaw(raw, &open); err != nil || open.Phase != "redispatch" || len(open.Redispatch) != 1 || open.Redispatch[0].CallID != receipt.Calls[0].CallID {
		t.Fatalf("新执行端未能立即接管: %+v, err=%v", open, err)
	}
}

func TestRedispatchCarriesOriginalWindow(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := t.Context()
	const work = "original-window"
	item, receipt := openDispatchStep(t, env, work, true)
	id := receipt.Calls[2].CallID
	if _, err := env.st.ReserveDispatch(ctx, work, store.DispatchRequest{CallID: id, TTLMS: time.Hour.Milliseconds()}); err != nil {
		t.Fatal(err)
	}
	row, err := env.st.GetCall(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	start, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.ReopenCompletedTrigger(ctx, work, "user", item, time.Now()); err != nil {
		t.Fatal(err)
	}
	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil || len(open.Redispatch) != 3 {
		t.Fatalf("补派发清单: %+v %v", open, err)
	}
	for i, c := range open.Redispatch {
		if c.CallID != receipt.Calls[i].CallID {
			t.Fatal("调用编号错位")
		}
		if c.CallID == id {
			if c.RetrySinceMS != start.UnixMilli() || c.RetryUntilMS != start.Add(time.Hour).UnixMilli() {
				t.Fatalf("原始期限丢失或漂移: %+v", c)
			}
		} else if c.RetrySinceMS != 0 || c.RetryUntilMS != 0 {
			t.Fatalf("未获许可项不得被标成重试: %+v", c)
		}
	}
}
