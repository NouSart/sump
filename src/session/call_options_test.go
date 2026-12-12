package session

// 派发选项（wake / sync / input，第三步 M2 S1b）的接线测试：
// call_open 与 step_commit(calls) 开账时把三个字段写进 calls 行（store 层已具备），
// 词表校验与 call_open 同口径；形状错误零副作用。

import (
	"bytes"
	"context"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// callOptionsOf 读一行 call 的派发选项。
func callOptionsOf(t *testing.T, st *store.Store, callID string) (wake string, sync bool, input []byte) {
	t.Helper()
	row, err := st.GetCall(context.Background(), callID)
	if err != nil {
		t.Fatalf("读 call %s: %v", callID, err)
	}
	return row.Wake, row.Sync, row.Input
}

// call_open 带 wake / sync / input：三个字段原样落 calls 行；缺省 = each / 非同步 / 不保存。
func TestCallOpenDispatchOptionsPersisted(t *testing.T) {
	s, st := newCallsTestServer(t)
	seedCallsWork(t, st, "w-opt1", "owner", "reasoner")
	input, err := protocol.EncodePayload(map[string]any{"command": "pwd"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.openCall(context.Background(), callOpenBody(t, protocol.CallOpenPayload{
		Work: "w-opt1", Service: "shell", Action: "run",
		Wake: store.CallWakeBatch, Sync: true, Input: input,
	}), caller{work: "w-opt1", from: spv2.AgentRef("reasoner")})
	if err != nil {
		t.Fatalf("call_open: %v", err)
	}
	wake, sync, gotInput := callOptionsOf(t, st, res.CallID)
	if wake != store.CallWakeBatch || !sync || !bytes.Equal(gotInput, input) {
		t.Fatalf("派发选项落库不符: wake=%q sync=%v input=%x（期望 batch/true/%x）", wake, sync, gotInput, input)
	}
	// 缺省：each / 非同步 / 不保存派发载荷。
	res2, err := s.openCall(context.Background(), callOpenBody(t, protocol.CallOpenPayload{
		Work: "w-opt1", Service: "files", Action: "read",
	}), caller{work: "w-opt1", from: spv2.AgentRef("reasoner")})
	if err != nil {
		t.Fatal(err)
	}
	wake, sync, gotInput = callOptionsOf(t, st, res2.CallID)
	if wake != store.CallWakeEach || sync || gotInput != nil {
		t.Fatalf("缺省选项应为 each/false/nil: wake=%q sync=%v input=%x", wake, sync, gotInput)
	}
}

// call_open 的 wake 词表外：invalid_argument，零副作用。
func TestCallOpenRejectsBadWake(t *testing.T) {
	s, st := newCallsTestServer(t)
	seedCallsWork(t, st, "w-opt2", "owner", "reasoner")
	_, err := s.openCall(context.Background(), callOpenBody(t, protocol.CallOpenPayload{
		Work: "w-opt2", Service: "shell", Action: "run", Wake: "sometimes",
	}), caller{work: "w-opt2", from: spv2.AgentRef("reasoner")})
	if !spv2.IsCode(err, spv2.CodeInvalidArgument) {
		t.Fatalf("wake 词表外应 invalid_argument，实际: %v", err)
	}
	if n := countStoreV2Rows(t, st, `SELECT COUNT(*) FROM calls`); n != 0 {
		t.Fatalf("被拒 call_open 不得开账: %d", n)
	}
}

// step_commit(calls)：工具调用项的 wake / sync / input 随开账落 calls 行。
func TestStepCommitCallOptionsPersisted(t *testing.T) {
	const workID = "w-opt3"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	input, err := protocol.EncodePayload(map[string]any{"command": "ls"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{
			ToolCalls: []protocol.LLMToolCall{
				{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"ls"}`,
					Wake: store.CallWakeBatch, Sync: true, Input: input},
				{ID: "tc-2", Name: "files__read", Arguments: `{"id":"f1"}`},
			},
		}},
	})
	if err != nil || len(resp.Calls) != 2 {
		t.Fatalf("calls 提交失败: %+v err=%v", resp, err)
	}
	wake, sync, gotInput := callOptionsOf(t, st, resp.Calls[0].CallID)
	if wake != store.CallWakeBatch || !sync || !bytes.Equal(gotInput, input) {
		t.Fatalf("首个调用的派发选项落库不符: wake=%q sync=%v input=%x", wake, sync, gotInput)
	}
	wake, sync, gotInput = callOptionsOf(t, st, resp.Calls[1].CallID)
	if wake != store.CallWakeEach || sync || gotInput != nil {
		t.Fatalf("缺省调用的选项应为 each/false/nil: wake=%q sync=%v input=%x", wake, sync, gotInput)
	}
	// 同触发重放：exists，不改已落库的选项。
	replay, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{
			ToolCalls: []protocol.LLMToolCall{
				{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"ls"}`,
					Wake: store.CallWakeBatch, Sync: true, Input: input},
				{ID: "tc-2", Name: "files__read", Arguments: `{"id":"f1"}`},
			},
		}},
	})
	if err != nil || len(replay.Calls) != 2 || replay.Calls[0].State != "exists" {
		t.Fatalf("重放应返回既有行: %+v err=%v", replay, err)
	}
	wake, sync, gotInput = callOptionsOf(t, st, resp.Calls[0].CallID)
	if wake != store.CallWakeBatch || !sync || !bytes.Equal(gotInput, input) {
		t.Fatalf("重放不得改写派发选项: wake=%q sync=%v input=%x", wake, sync, gotInput)
	}
}

// step_commit 的 wake 词表外：invalid_argument，零副作用（不开账、不写消息、不改触发）。
func TestStepCommitRejectsBadWake(t *testing.T) {
	const workID = "w-opt4"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	msgBefore := stepCount(t, st, `SELECT COUNT(*) FROM messages`)
	_, err = callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{
			ToolCalls: []protocol.LLMToolCall{
				{ID: "tc-1", Name: "shell__run", Arguments: `{}`, Wake: "sometimes"},
			},
		}},
	})
	if !spv2.IsCode(err, spv2.CodeInvalidArgument) {
		t.Fatalf("wake 词表外应 invalid_argument，实际: %v", err)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM calls`); n != 0 {
		t.Fatalf("形状错误不得开账: %d", n)
	}
	if n := stepCount(t, st, `SELECT COUNT(*) FROM messages`); n != msgBefore {
		t.Fatalf("形状错误不得写消息: %d → %d", msgBefore, n)
	}
	if state, _, err := st.GetTriggerState(context.Background(), workID, "user", item); err != nil || state != store.TriggerStateRunning {
		t.Fatalf("形状错误不得改触发状态: %q err=%v", state, err)
	}
}
