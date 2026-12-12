package session

// step_open 三阶段与交付收口（M2 S1c-1）的包内测试：
//   - 重新打开（待处理）的触发带「已开账、未受理」调用 → phase=redispatch，
//     Redispatch[] 的 call_id / 服务 / 动作 / input 与开账时一致，上下文照常组装；
//     没有未受理调用 → phase=reason；
//   - completing 的触发 → phase=deliver，Deliver.DeliverID 与落账时一致，
//     认领后状态保持 completing（不误标为推理）；
//   - trigger_complete 把 completing 收口为 completed、交付行标已发送；幂等。

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// TestStepOpenRedispatchPhase 重新打开的触发带未受理调用 → redispatch（原样载荷）；
// 全部受理后重新打开 → reason。
func TestStepOpenRedispatchPhase(t *testing.T) {
	const workID = "w-step-redispatch"
	s, st, taskID := newContextBaseTestServer(t, workID)
	ctx := context.Background()
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}

	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	input0, err := protocol.EncodePayload(map[string]any{"command": "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	input1, err := protocol.EncodePayload(map[string]any{"id": "f1"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{
			ToolCalls: []protocol.LLMToolCall{
				{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"echo hi"}`, Input: input0},
				{ID: "tc-2", Name: "files__read", Arguments: `{"id":"f1"}`, Sync: true, Input: input1},
			},
		}},
	})
	if err != nil {
		t.Fatalf("calls 提交失败: %v", err)
	}

	// 重新打开（对账把过期触发回队为待处理的语义；这里直接置 pending）。
	if err := st.SetTriggerState(ctx, workID, "user", item, store.TriggerStatePending, ""); err != nil {
		t.Fatal(err)
	}
	again, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatalf("重新打开失败: %v", err)
	}
	if !again.Claimed || again.Phase != "redispatch" || again.Context == nil {
		t.Fatalf("带未受理调用的重新打开应 phase=redispatch 且照常组装上下文: %+v", again)
	}
	if len(again.Redispatch) != 2 {
		t.Fatalf("应带 2 个补派发项: %+v", again.Redispatch)
	}
	wantInputs := [][]byte{input0, input1}
	wantNames := [][2]string{{"shell", "run"}, {"files", "read"}}
	wantSync := []bool{false, true} // M2 S2-2：补派发项带上开账时保存的同步标志
	for i, r := range again.Redispatch {
		if r.CallID != resp.Calls[i].CallID || r.Service != wantNames[i][0] || r.Action != wantNames[i][1] ||
			!bytes.Equal(r.Input, wantInputs[i]) || r.Sync != wantSync[i] {
			t.Fatalf("补派发项 %d 应与开账时一致: %+v（期望 call_id=%s input=%x sync=%v）",
				i, r, resp.Calls[i].CallID, wantInputs[i], wantSync[i])
		}
	}

	// 两个调用都被受理（created→running）后，租约过期重新打开 → reason、无补派发项。
	for _, c := range resp.Calls {
		if err := st.SetCallState(ctx, c.CallID, store.CallObserveWaiting, store.CallExecRunning, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := st.DB().Exec(`UPDATE trigger_states SET lease_until=? WHERE work=? AND trigger_kind='user' AND trigger_item=?`, past, workID, item); err != nil {
		t.Fatal(err)
	}
	third, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatalf("受理后重新打开失败: %v", err)
	}
	if !third.Claimed || third.Phase != "reason" || len(third.Redispatch) != 0 || third.Context == nil {
		t.Fatalf("没有未受理调用应 phase=reason: %+v", third)
	}
}

// TestStepOpenDeliverKeepsCompleting completing 的触发认领后保持 completing：
// phase=deliver、同一 deliver_id、不组装上下文、不误标为推理（running）。
func TestStepOpenDeliverKeepsCompleting(t *testing.T) {
	const workID = "w-step-deliver"
	s, st, taskID := newContextBaseTestServer(t, workID)
	ctx := context.Background()
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{Text: "最终答复"}},
	})
	if err != nil || resp.Deliver == nil {
		t.Fatalf("final 提交失败: %+v err=%v", resp, err)
	}
	again, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatalf("completing 的 step_open 应成功: %v", err)
	}
	if !again.Claimed || again.Phase != "deliver" || again.Context != nil ||
		again.Deliver == nil || again.Deliver.DeliverID != resp.Deliver.DeliverID ||
		again.Deliver.Payload.Text != "最终答复" {
		t.Fatalf("应 phase=deliver 带落账时的交付意图: %+v", again)
	}
	if state, _, err := st.GetTriggerState(ctx, workID, "user", item); err != nil || state != store.TriggerStateCompleting {
		t.Fatalf("deliver 阶段不得把触发标成推理（应保持 completing）: %q err=%v", state, err)
	}
}

// TestTriggerCompleteDeliverySent trigger_complete 把 completing 收口为 completed、
// 交付行标已发送；重复收口幂等；普通（assembled）触发行为不变。
func TestTriggerCompleteDeliverySent(t *testing.T) {
	const workID = "w-step-dlv-complete"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{Text: "最终答复"}},
	}); err != nil {
		t.Fatalf("final 提交失败: %v", err)
	}
	done, err := callTriggerComplete(t, s, protocol.TriggerCompletePayload{Work: workID, Trigger: req.Trigger})
	if err != nil || !done.Completed {
		t.Fatalf("completing 收口应成功: %+v err=%v", done, err)
	}
	if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateCompleted {
		t.Fatalf("收口后触发应 completed: %q err=%v", state, err)
	}
	row, err := st.GetDelivery(context.Background(), workID, "user", item)
	if err != nil || row.State != store.DeliveryStateSent {
		t.Fatalf("交付行应标已发送: %+v err=%v", row, err)
	}
	// S4 缺口修复：交付收口把 work 经合法迁移推到 done（正常交付与重发共用这一收口点）。
	if w, wErr := st.GetWork(context.Background(), workID); wErr != nil || w.Status != spv2.WorkDone {
		t.Fatalf("交付收口后 work 应 done: %+v err=%v", w, wErr)
	}
	// 幂等：重复收口成功，交付行不重复、状态不回退。
	if again, err := callTriggerComplete(t, s, protocol.TriggerCompletePayload{Work: workID, Trigger: req.Trigger}); err != nil || !again.Completed {
		t.Fatalf("重复收口应幂等成功: %+v err=%v", again, err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM deliveries`); n != 1 {
		t.Fatalf("交付行应唯一: %d", n)
	}

	// 普通触发（context 组装 → assembled）行为不变：trigger_complete 照常收口，
	// 不碰交付表。用独立 work——交付收口会把原 work 置 done，终态 work 不能再组装上下文。
	const normalWork = "w-step-normal-complete"
	s2, st2, taskID2 := newContextBaseTestServer(t, normalWork)
	item2 := insertContextBaseMessage(t, st2, normalWork, taskID2, "user", "user", "第二条", "", 1)
	if _, err := callContextBase(t, s2, protocol.ContextRequest{Work: normalWork, Trigger: protocol.Trigger{Kind: "user", Item: item2}}); err != nil {
		t.Fatalf("context 组装失败: %v", err)
	}
	done2, err := callTriggerComplete(t, s2, protocol.TriggerCompletePayload{Work: normalWork, Trigger: protocol.Trigger{Kind: "user", Item: item2}})
	if err != nil || !done2.Completed {
		t.Fatalf("普通触发收口应不变: %+v err=%v", done2, err)
	}
	if n := stepCount(t, st2, `SELECT COUNT(*) FROM deliveries`); n != 0 {
		t.Fatalf("普通触发收口不得动交付表: %d", n)
	}
}
