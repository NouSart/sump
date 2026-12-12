package session

// store(wake:true) 的用户消息触发（第三步 M2 S1b）：kind=user 的消息入账事务提交后
// 创建 user 触发并尽力唤醒 work.agent；重放不重复唤醒；其它 kind 带 true 不生效；
// 终态 work 只入账不唤醒；通知失败触发仍待处理（消息已落库，回执不受影响）。

import (
	"context"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// doStoreWake 以入口服务身份（frontend，生产投递用户消息的口径）打一次 store。
func doStoreWake(t *testing.T, env *reportEnv, p protocol.StorePayload) (protocol.StoreResult, error) {
	t.Helper()
	body, err := protocol.EncodePayload(p)
	if err != nil {
		t.Fatal(err)
	}
	out, err := env.srv.store(body, caller{work: p.Work, from: spv2.ServiceRef("frontend")})
	if err != nil {
		return protocol.StoreResult{}, err
	}
	res, ok := out.(protocol.StoreResult)
	if !ok {
		t.Fatalf("store 应返回 protocol.StoreResult，实际 %T", out)
	}
	return res, nil
}

// userWakePayload 是一条带 wake:true 的用户消息载荷。
func userWakePayload(work, key, content string) protocol.StorePayload {
	return protocol.StorePayload{
		ConversationID: "conv-" + work, Work: work, Role: "user", Kind: "user",
		Content: content, ClientItemID: key, Wake: true,
	}
}

// kind=user + wake:true：入账后建 user 触发并通知（phase=reason，不带 report 摘要）。
func TestStoreUserWakeCreatesTriggerAndNotifies(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-sw1", "agent-r")

	res, err := doStoreWake(t, env, userWakePayload("w-sw1", "frontend:u1", "帮我看看目录"))
	if err != nil || res.ItemID == "" || res.Deduped {
		t.Fatalf("首次入账应成功且非重放: %+v err=%v", res, err)
	}
	state, _, err := env.st.GetTriggerState(context.Background(), "w-sw1", "user", res.ItemID)
	if err != nil || state != store.TriggerStatePending {
		t.Fatalf("应建 pending 的 user 触发: %q err=%v", state, err)
	}
	got := waitResume(t, env)
	if got.Work != "w-sw1" || got.Trigger.Kind != "user" || got.Trigger.Item != res.ItemID {
		t.Fatalf("通知的 work/trigger 不对: %+v（item=%s）", got, res.ItemID)
	}
	if got.Phase != "reason" || got.Report != nil {
		t.Fatalf("用户消息唤醒应 phase=reason 且不带 report 摘要: %+v", got)
	}
	// 重放（同 client_item_id 同载荷）：deduped，不重复建触发、不再唤醒。
	again, err := doStoreWake(t, env, userWakePayload("w-sw1", "frontend:u1", "帮我看看目录"))
	if err != nil || !again.Deduped || again.ItemID != res.ItemID {
		t.Fatalf("重放应 deduped 且指向同一行: %+v err=%v", again, err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work='w-sw1'`); n != 1 {
		t.Fatalf("重放不得重复建触发: %d", n)
	}
	assertNoResume(t, env)
}

// kind 空 + role=user：有效 kind 按 role 推断，wake:true 同样生效。
func TestStoreUserWakeInferredKind(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-sw2", "agent-r")
	p := userWakePayload("w-sw2", "frontend:u1", "推断 kind 的用户消息")
	p.Kind = ""
	res, err := doStoreWake(t, env, p)
	if err != nil {
		t.Fatal(err)
	}
	state, _, err := env.st.GetTriggerState(context.Background(), "w-sw2", "user", res.ItemID)
	if err != nil || state != store.TriggerStatePending {
		t.Fatalf("kind 空 + role=user 应建 user 触发: %q err=%v", state, err)
	}
	waitResume(t, env)
}

// 其它 kind 带 wake:true 不生效；不带 wake 的用户消息也不唤醒（旧行为不变）。
func TestStoreWakeOnlyForUserKind(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-sw3", "agent-r")

	p := userWakePayload("w-sw3", "frontend:a1", "助手的话不唤醒")
	p.Kind, p.Role = "assistant", "assistant"
	if _, err := doStoreWake(t, env, p); err != nil {
		t.Fatal(err)
	}
	p2 := userWakePayload("w-sw3", "frontend:u2", "不带 wake 的用户消息")
	p2.Wake = false
	if _, err := doStoreWake(t, env, p2); err != nil {
		t.Fatal(err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work='w-sw3'`); n != 0 {
		t.Fatalf("非 user kind / 不带 wake 不得建触发: %d", n)
	}
	assertNoResume(t, env)
}

// 终态 work：只入账不建触发、不唤醒。
func TestStoreUserWakeTerminalWork(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-sw4", "agent-r")
	if err := env.st.UpdateStatus(context.Background(), "w-sw4", spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	res, err := doStoreWake(t, env, userWakePayload("w-sw4", "frontend:u1", "迟到的用户消息"))
	if err != nil || res.ItemID == "" {
		t.Fatalf("终态 work 的消息仍应入账: %+v err=%v", res, err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work='w-sw4'`); n != 0 {
		t.Fatalf("终态 work 不得建触发: %d", n)
	}
	assertNoResume(t, env)
}

// 通知失败（agent 不在名册）：消息已落库、触发仍待处理，回执不受影响，指标计 1。
func TestStoreUserWakeNotifyFailureKeepsPending(t *testing.T) {
	env := startReportEnv(t, "")
	seedReportWork(t, env.st, "w-sw5", "ghost-agent")
	res, err := doStoreWake(t, env, userWakePayload("w-sw5", "frontend:u1", "通知不到的用户消息"))
	if err != nil || res.ItemID == "" {
		t.Fatalf("通知失败不得影响入账回执: %+v err=%v", res, err)
	}
	state, _, err := env.st.GetTriggerState(context.Background(), "w-sw5", "user", res.ItemID)
	if err != nil || state != store.TriggerStatePending {
		t.Fatalf("通知失败后触发应仍待处理: %q err=%v", state, err)
	}
	var failures float64
	for _, m := range env.srv.Metrics().Snapshot() {
		if m.Name == wakeNotifyFailureMetric {
			failures = m.Value
		}
	}
	if failures != 1 {
		t.Fatalf("通知失败应计 1 次 %s，实际 %v", wakeNotifyFailureMetric, failures)
	}
}
