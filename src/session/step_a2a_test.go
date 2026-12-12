package session

// A2A 并入触发（第三步 M2 S1b）的 session 层测试：
// step_open 认领时原子领取可领的 A2A 消息进上下文（沿用 message_claim 的领取规则），
// 写 step_a2a 领取记录；trigger_complete 时 ack；租约过期经 releaseA2AForTrigger 回队、
// 下一次认领重新领取。越权认领零副作用（消息不被领走）。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// postStepA2A 入队一条 A2A 消息（from=peer agent，to 指定消费者）。
func postStepA2A(t *testing.T, st *store.Store, work, to, body string) store.WorkMessage {
	t.Helper()
	m, err := st.PostWorkMessage(context.Background(), work,
		spv2.AgentRef("peer"), spv2.AgentRef(to), "message", body)
	if err != nil {
		t.Fatalf("入队 A2A 消息: %v", err)
	}
	return m
}

// stepA2ACount 统计某触发的领取记录条数。
func stepA2ACount(t *testing.T, st *store.Store, work, kind, item string) int {
	t.Helper()
	return stepCount(t, st,
		`SELECT COUNT(*) FROM step_a2a WHERE work=? AND trigger_kind=? AND trigger_item=?`, work, kind, item)
}

// workMsgState 读一条队列消息的状态。
func workMsgState(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	m, err := st.GetWorkMessage(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m.State
}

// 认领领取：可领的消息进上下文并记 step_a2a；to 指向别人的不领；越权认领零副作用。
func TestStepOpenClaimsA2AIntoContext(t *testing.T) {
	const workID = "w-sa2a1"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}

	mine := postStepA2A(t, st, workID, "reasoner", "来自同伴的消息")
	others := postStepA2A(t, st, workID, "someone-else", "给别人的消息")

	// 越权认领（入口服务不是 agent）：拒绝且消息不被领走、不写领取记录。
	if _, err := callStepOpenAs(t, s, req, caller{work: workID, from: spv2.ServiceRef("frontend")}); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("入口服务 step_open 应 permission_denied，实际: %v", err)
	}
	if state := workMsgState(t, st, mine.ID); state != store.WorkMsgPending {
		t.Fatalf("越权认领不得领走消息: %q", state)
	}
	if n := stepA2ACount(t, st, workID, "user", item); n != 0 {
		t.Fatalf("越权认领不得写领取记录: %d", n)
	}

	open, err := callStepOpen(t, s, req)
	if err != nil || !open.Claimed || open.Context == nil {
		t.Fatalf("认领失败: %+v err=%v", open, err)
	}
	if !hasMessage(open.Context.Messages, "user", "来自同伴的消息") {
		t.Fatalf("认领应把可领的 A2A 消息带进上下文: %+v", open.Context.Messages)
	}
	if hasMessage(open.Context.Messages, "user", "给别人的消息") {
		t.Fatalf("to 指向别人的消息不得领进上下文: %+v", open.Context.Messages)
	}
	if state := workMsgState(t, st, mine.ID); state != store.WorkMsgClaimed {
		t.Fatalf("领取后消息应 claimed: %q", state)
	}
	if state := workMsgState(t, st, others.ID); state != store.WorkMsgPending {
		t.Fatalf("别人的消息应保持 pending: %q", state)
	}
	if n := stepA2ACount(t, st, workID, "user", item); n != 1 {
		t.Fatalf("领取记录应恰 1 条: %d", n)
	}
	// 同一触发租约内重复认领：conflict，不重复领取。
	if _, err := callStepOpen(t, s, req); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("租约内重复认领应 conflict，实际: %v", err)
	}
	if n := stepA2ACount(t, st, workID, "user", item); n != 1 {
		t.Fatalf("被拒认领不得重复记录: %d", n)
	}
}

// trigger_complete：本次领取的消息 ack（claimed → delivered），领取记录清空；幂等。
func TestTriggerCompleteAcksStepA2A(t *testing.T) {
	const workID = "w-sa2a2"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	m := postStepA2A(t, st, workID, "reasoner", "要 ack 的消息")

	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	// 本步以 calls 收口（触发 completed），A2A 消息仍 claimed 等 trigger_complete。
	if _, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Parked: &protocol.StepParked{
			Reason: "等工具", Judgement: &protocol.StepJudgement{Status: "continue"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if state := workMsgState(t, st, m.ID); state != store.WorkMsgClaimed {
		t.Fatalf("step_commit 不 ack，消息应仍 claimed: %q", state)
	}
	for i := 0; i < 2; i++ {
		done, err := callTriggerComplete(t, s, protocol.TriggerCompletePayload{Work: workID, Trigger: req.Trigger})
		if err != nil || !done.Completed {
			t.Fatalf("第 %d 次 trigger_complete 应幂等成功: %+v err=%v", i+1, done, err)
		}
	}
	if state := workMsgState(t, st, m.ID); state != store.WorkMsgDelivered {
		t.Fatalf("trigger_complete 应把领取的消息 ack 成 delivered: %q", state)
	}
	if n := stepA2ACount(t, st, workID, "user", item); n != 0 {
		t.Fatalf("ack 后领取记录应清空: %d", n)
	}
}

// 租约过期：releaseA2AForTrigger 把消息回队（pending）、清记录；下一次认领重新领取。
func TestStepA2AReleaseRequeue(t *testing.T) {
	const workID = "w-sa2a3"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	m := postStepA2A(t, st, workID, "reasoner", "过期回队的消息")

	if _, err := callStepOpen(t, s, req); err != nil {
		t.Fatal(err)
	}
	// 租约未过期：不回队（不抢在途消息）。
	n, err := s.releaseA2AForTrigger(context.Background(), workID, req.Trigger)
	if err != nil || n != 0 {
		t.Fatalf("活租约不得回队: n=%d err=%v", n, err)
	}
	if state := workMsgState(t, st, m.ID); state != store.WorkMsgClaimed {
		t.Fatalf("活租约的消息应保持 claimed: %q", state)
	}
	// 单步租约与消息租约都过期 → 回队。
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(`UPDATE trigger_states SET lease_until=? WHERE work=? AND trigger_kind='user' AND trigger_item=?`, past, workID, item); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE work_messages SET lease_until=? WHERE id=?`, past, m.ID); err != nil {
		t.Fatal(err)
	}
	n, err = s.releaseA2AForTrigger(context.Background(), workID, req.Trigger)
	if err != nil || n != 1 {
		t.Fatalf("过期租约应回队 1 条: n=%d err=%v", n, err)
	}
	if state := workMsgState(t, st, m.ID); state != store.WorkMsgPending {
		t.Fatalf("回队后消息应 pending: %q", state)
	}
	if n := stepA2ACount(t, st, workID, "user", item); n != 0 {
		t.Fatalf("回队后领取记录应清空: %d", n)
	}
	// 重新认领：消息再次进上下文（attempts 已消耗一次，不回退）。
	again, err := callStepOpen(t, s, req)
	if err != nil || !again.Claimed || again.Context == nil {
		t.Fatalf("过期后应可重新认领: %+v err=%v", again, err)
	}
	if !hasMessage(again.Context.Messages, "user", "过期回队的消息") {
		t.Fatalf("重新认领应重新领取消息进上下文: %+v", again.Context.Messages)
	}
	got, err := st.GetWorkMessage(context.Background(), m.ID)
	if err != nil || got.State != store.WorkMsgClaimed || got.Attempts != 2 {
		t.Fatalf("重新领取应 claimed 且 attempts=2: %+v err=%v", got, err)
	}
}
