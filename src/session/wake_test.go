package session

// wake（第三步 M2 S1b）的行为测试：真 WS + 真 SQLite + 设置中心替身，
// 通知用真实假 agent 服务接收（与 report_result_test.go 同一套 reportEnv 助手）。
//
// 覆盖：持久化为 pending 并通知（resume phase=reason、不带 report 摘要）；
// 重复 wake 幂等（不重复建、不改既有认领围栏）；completed 不重开、不通知；
// 无权被拒且零副作用（匿名 / 无关服务 / 跨 work；入口与 owner 放行）；
// 通知失败触发仍待处理（低基数指标计 1）；终态 work conflict；
// 形状错误与 item 未落库 invalid_argument；方法声明与回执键契约。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// callWakeAs 以指定调用方调 wake 共享实现。
func callWakeAs(t *testing.T, s *Server, req protocol.WakePayload, c caller) (protocol.WakeResult, error) {
	t.Helper()
	body, err := protocol.EncodePayload(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.wake(context.Background(), body, c)
	if err != nil {
		return protocol.WakeResult{}, err
	}
	res, ok := out.(protocol.WakeResult)
	if !ok {
		t.Fatalf("wake 应返回 protocol.WakeResult，实际 %T", out)
	}
	return res, nil
}

// callWake 以「本 work 的 agent」调 wake（生产链路口径）。
func callWake(t *testing.T, s *Server, req protocol.WakePayload) (protocol.WakeResult, error) {
	t.Helper()
	return callWakeAs(t, s, req, caller{work: req.Work, from: spv2.AgentRef("agent-r")})
}

// seedWakeMessage 给 work 落一条可作 trigger.item 的用户消息。
func seedWakeMessage(t *testing.T, env *reportEnv, work string) string {
	t.Helper()
	return insertContextBaseMessage(t, env.st, work, "", "user", "user", "唤醒触发", "", 1)
}

// triggerRowCount 统计某触发的行数（幂等断言：不得重复建）。
func triggerRowCount(t *testing.T, env *reportEnv, work, kind, item string) int {
	t.Helper()
	return countStoreV2Rows(t, env.st,
		`SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind=? AND trigger_item=?`, work, kind, item)
}

// 首次 wake：持久化为 pending，并通知 agent（phase=reason，不带 report 摘要）。
func TestWakePersistsPendingAndNotifies(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wake1", "agent-r")
	item := seedWakeMessage(t, env, "w-wake1")

	res, err := callWake(t, env.srv, protocol.WakePayload{
		Work: "w-wake1", Trigger: protocol.Trigger{Kind: "user", Item: item},
	})
	if err != nil || !res.Pending {
		t.Fatalf("首次 wake 应 pending=true: %+v err=%v", res, err)
	}
	state, _, err := env.st.GetTriggerState(context.Background(), "w-wake1", "user", item)
	if err != nil || state != store.TriggerStatePending {
		t.Fatalf("触发应持久化为 pending: %q err=%v", state, err)
	}
	got := waitResume(t, env)
	if got.Work != "w-wake1" || got.Trigger.Kind != "user" || got.Trigger.Item != item {
		t.Fatalf("通知的 work/trigger 不对: %+v", got)
	}
	if got.Phase != "reason" {
		t.Fatalf("wake 通知应带 phase=reason: %+v", got)
	}
	if got.Report != nil {
		t.Fatalf("wake 通知不带 report 摘要（不是补报通知）: %+v", got.Report)
	}
}

// 重复 wake：不重复建、状态不变、照常通知；已认领的触发围栏不被 wake 改写。
func TestWakeRepeatIdempotentKeepsFence(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wake2", "agent-r")
	item := seedWakeMessage(t, env, "w-wake2")
	req := protocol.WakePayload{Work: "w-wake2", Trigger: protocol.Trigger{Kind: "user", Item: item}}

	for i := 0; i < 2; i++ {
		res, err := callWake(t, env.srv, req)
		if err != nil || !res.Pending {
			t.Fatalf("第 %d 次 wake 应 pending=true: %+v err=%v", i+1, res, err)
		}
		waitResume(t, env) // 重复 wake 照常通知；防重复派发靠 step_open 围栏，不靠抑制通知
	}
	if n := triggerRowCount(t, env, "w-wake2", "user", item); n != 1 {
		t.Fatalf("重复 wake 不得重复建触发: %d", n)
	}

	// 认领后再 wake：running 状态与 claim_id / lease_until 都不得被改写。
	claim, err := env.st.ClaimTrigger(context.Background(), "w-wake2", "user", item, time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	res, err := callWake(t, env.srv, req)
	if err != nil || !res.Pending {
		t.Fatalf("已认领触发的 wake 应 pending=true（既有待处理）: %+v err=%v", res, err)
	}
	waitResume(t, env)
	state, _, err := env.st.GetTriggerState(context.Background(), "w-wake2", "user", item)
	if err != nil || state != store.TriggerStateRunning {
		t.Fatalf("wake 不得改 running 状态: %q err=%v", state, err)
	}
	claimID, lease, err := env.st.TriggerLease(context.Background(), "w-wake2", "user", item)
	if err != nil || claimID != claim.ClaimID || lease == "" {
		t.Fatalf("wake 不得改认领围栏: claim=%q lease=%q err=%v（原 %q）", claimID, lease, err, claim.ClaimID)
	}
	if n := triggerRowCount(t, env, "w-wake2", "user", item); n != 1 {
		t.Fatalf("wake 不得重复建触发: %d", n)
	}
}

// completed 的触发：pending=false，不重开、不通知。
func TestWakeCompletedNotReopened(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wake3", "agent-r")
	item := seedWakeMessage(t, env, "w-wake3")
	ctx := context.Background()
	if err := env.st.SetTriggerState(ctx, "w-wake3", "user", item, store.TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	res, err := callWake(t, env.srv, protocol.WakePayload{
		Work: "w-wake3", Trigger: protocol.Trigger{Kind: "user", Item: item},
	})
	if err != nil {
		t.Fatalf("completed 触发的 wake 应正常回执而不是报错: %v", err)
	}
	if res.Pending {
		t.Fatalf("completed 触发应 pending=false: %+v", res)
	}
	state, _, err := env.st.GetTriggerState(ctx, "w-wake3", "user", item)
	if err != nil || state != store.TriggerStateCompleted {
		t.Fatalf("completed 不得被重开: %q err=%v", state, err)
	}
	assertNoResume(t, env)
}

// 鉴权：匿名 / 无关服务 / 跨 work 一律 permission_denied 且零副作用；
// 入口（entry）与 owner 放行（入口投递用户消息后要能 wake）。
func TestWakeAuthRejectsZeroSideEffects(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wake4", "agent-r")
	item := seedWakeMessage(t, env, "w-wake4")
	req := protocol.WakePayload{Work: "w-wake4", Trigger: protocol.Trigger{Kind: "user", Item: item}}

	for _, tc := range []struct {
		name string
		c    caller
	}{
		{"匿名", caller{work: "w-wake4", from: spv2.Ref{}}},
		{"无关服务", caller{work: "w-wake4", from: spv2.ServiceRef("unrelated")}},
		{"跨 work 的 agent", caller{work: "w-other", from: spv2.AgentRef("agent-r")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := callWakeAs(t, env.srv, req, tc.c); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("应 permission_denied，实际: %v", err)
			}
			if n := triggerRowCount(t, env, "w-wake4", "user", item); n != 0 {
				t.Fatalf("越权 wake 不得建触发: %d", n)
			}
			assertNoResume(t, env)
		})
	}
	// 入口服务放行。
	res, err := callWakeAs(t, env.srv, req, caller{work: "w-wake4", from: spv2.ServiceRef("frontend")})
	if err != nil || !res.Pending {
		t.Fatalf("入口应可 wake: %+v err=%v", res, err)
	}
	waitResume(t, env)
	// owner（与 works.owner 精确匹配）放行。
	res, err = callWakeAs(t, env.srv, req, caller{work: "w-别的", from: spv2.HumanRef("owner")})
	if err != nil || !res.Pending {
		t.Fatalf("owner 应可 wake: %+v err=%v", res, err)
	}
	waitResume(t, env)
}

// 通知失败（agent 不在名册）：触发仍持久化为 pending，回执仍 pending=true，
// 只记日志与低基数指标（不带业务 label）。
func TestWakeNotifyFailureKeepsPending(t *testing.T) {
	env := startReportEnv(t, "") // 不起假 agent
	seedReportWork(t, env.st, "w-wake5", "ghost-agent")
	item := seedWakeMessage(t, env, "w-wake5")

	res, err := callWakeAs(t, env.srv, protocol.WakePayload{
		Work: "w-wake5", Trigger: protocol.Trigger{Kind: "user", Item: item},
	}, caller{work: "w-wake5", from: spv2.AgentRef("ghost-agent")})
	if err != nil || !res.Pending {
		t.Fatalf("通知失败不得影响 wake 回执: %+v err=%v", res, err)
	}
	state, _, err := env.st.GetTriggerState(context.Background(), "w-wake5", "user", item)
	if err != nil || state != store.TriggerStatePending {
		t.Fatalf("通知失败后触发应仍待处理: %q err=%v", state, err)
	}
	var failures float64
	for _, m := range env.srv.Metrics().Snapshot() {
		if m.Name == wakeNotifyFailureMetric {
			failures = m.Value
			if len(m.Labels) != 0 {
				t.Fatalf("通知失败指标不应带业务 label: %+v", m.Labels)
			}
		}
	}
	if failures != 1 {
		t.Fatalf("通知失败应计 1 次 %s，实际 %v", wakeNotifyFailureMetric, failures)
	}
}

// 终态 work：conflict，零副作用（唤醒一个已收口的 work 无意义）。
func TestWakeTerminalWorkConflict(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wake6", "agent-r")
	item := seedWakeMessage(t, env, "w-wake6")
	if err := env.st.UpdateStatus(context.Background(), "w-wake6", spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	_, err := callWake(t, env.srv, protocol.WakePayload{
		Work: "w-wake6", Trigger: protocol.Trigger{Kind: "user", Item: item},
	})
	if !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("终态 work 应 conflict，实际: %v", err)
	}
	if n := triggerRowCount(t, env, "w-wake6", "user", item); n != 0 {
		t.Fatalf("被拒 wake 不得建触发: %d", n)
	}
	assertNoResume(t, env)
}

// 形状错误与 item 未落库：invalid_argument，零副作用。
func TestWakeInvalidRequests(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wake7", "agent-r")
	item := seedWakeMessage(t, env, "w-wake7")

	for _, tc := range []struct {
		name string
		req  protocol.WakePayload
	}{
		{"缺 work", protocol.WakePayload{Trigger: protocol.Trigger{Kind: "user", Item: item}}},
		{"缺 kind", protocol.WakePayload{Work: "w-wake7", Trigger: protocol.Trigger{Item: item}}},
		{"缺 item", protocol.WakePayload{Work: "w-wake7", Trigger: protocol.Trigger{Kind: "user"}}},
		{"item 未落库", protocol.WakePayload{Work: "w-wake7", Trigger: protocol.Trigger{Kind: "user", Item: "99999"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := caller{work: tc.req.Work, from: spv2.AgentRef("agent-r")}
			if tc.req.Work == "" {
				c.work = "w-wake7"
			}
			if _, err := callWakeAs(t, env.srv, tc.req, c); !spv2.IsCode(err, spv2.CodeInvalidArgument) {
				t.Fatalf("应 invalid_argument，实际: %v", err)
			}
		})
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states`); n != 0 {
		t.Fatalf("被拒 wake 不得建触发: %d", n)
	}
	assertNoResume(t, env)
}

// 方法声明：名字 / 非工具 / schema 必填项 / 回执键与载荷类型单一真相。
func TestWakeMethodDeclaration(t *testing.T) {
	m := wakeMethod()
	if m.Name != "wake" {
		t.Fatalf("method 名不符合契约: %q", m.Name)
	}
	if m.Tool {
		t.Fatal("wake 不应暴露给模型（Tool 必须为 false）")
	}
	if !schemaRequires(m.Input, "work") || !schemaRequires(m.Input, "trigger") {
		t.Fatalf("input 应必填 work 与 trigger: %+v", m.Input)
	}
	if !schemaRequires(m.Output, "pending") {
		t.Fatalf("output 应必填 pending: %+v", m.Output)
	}
	if wakePendingKey() != "pending" {
		t.Fatalf("回执键应与 protocol.WakeResult 的 msgpack tag 一致: %q", wakePendingKey())
	}
}
