package protocol

import "testing"

// TestStepPayloadsRoundTrip 单步认领与提交载荷（第三步 M2 S1a）的编解码保真：
// 三选一 outcome、判定、交付意图与开账回执经 msgpack 往返不变形；
// 空可选字段不出现在线上（omitempty，老读者不受影响）。
func TestStepPayloadsRoundTrip(t *testing.T) {
	open := StepOpenRequest{Work: "w-1", Trigger: Trigger{Kind: "user", Item: "42"}}
	raw, err := EncodePayload(open)
	if err != nil {
		t.Fatal(err)
	}
	var openBack StepOpenRequest
	if err := DecodeRaw(raw, &openBack); err != nil {
		t.Fatal(err)
	}
	if openBack != open {
		t.Fatalf("step_open 请求不符: %+v", openBack)
	}

	resp := StepOpenResponse{
		Claimed: true, ClaimID: "claim-1", LeaseUntil: "2026-12-11T00:03:00Z",
		Scope: "task", Phase: "step",
		Context: &ContextResponse{Schema: "context/2", TriggerState: "running"},
	}
	raw, err = EncodePayload(resp)
	if err != nil {
		t.Fatal(err)
	}
	var respBack StepOpenResponse
	if err := DecodeRaw(raw, &respBack); err != nil {
		t.Fatal(err)
	}
	if !respBack.Claimed || respBack.ClaimID != "claim-1" || respBack.Scope != "task" ||
		respBack.Context == nil || respBack.Context.TriggerState != "running" {
		t.Fatalf("step_open 回执不符: %+v", respBack)
	}
	if respBack.CompletedAck || len(respBack.Redispatch) != 0 || respBack.Deliver != nil {
		t.Fatalf("未设置的可选字段不应出现: %+v", respBack)
	}

	commit := StepCommitRequest{
		Work: "w-1", Trigger: Trigger{Kind: "user", Item: "42"}, ClaimID: "claim-1",
		Reasoning: &LLMMessage{Role: "assistant", Content: "想了一下"},
		Outcome: StepOutcome{Calls: &StepCalls{
			Text:      "先看看目录",
			ToolCalls: []LLMToolCall{{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"pwd"}`}},
			Judgement: &StepJudgement{Status: "continue", Title: "看目录"},
		}},
	}
	raw, err = EncodePayload(commit)
	if err != nil {
		t.Fatal(err)
	}
	var commitBack StepCommitRequest
	if err := DecodeRaw(raw, &commitBack); err != nil {
		t.Fatal(err)
	}
	if commitBack.ClaimID != "claim-1" || commitBack.Reasoning == nil ||
		commitBack.Outcome.Calls == nil || commitBack.Outcome.Final != nil || commitBack.Outcome.Parked != nil {
		t.Fatalf("step_commit 请求不符: %+v", commitBack)
	}
	if len(commitBack.Outcome.Calls.ToolCalls) != 1 || commitBack.Outcome.Calls.ToolCalls[0].Name != "shell__run" ||
		commitBack.Outcome.Calls.Judgement == nil || commitBack.Outcome.Calls.Judgement.Status != "continue" {
		t.Fatalf("calls outcome 不符: %+v", commitBack.Outcome.Calls)
	}

	cr := StepCommitResponse{
		Calls: []CallCommitItem{{Index: 0, CallID: "call-1", State: "new"}},
		Deliver: &DeliveryIntent{
			DeliverID: "dlv-1",
			Payload:   DeliverPayload{Text: "答复", ConversationID: "c-1", TaskID: "t-1"},
		},
	}
	raw, err = EncodePayload(cr)
	if err != nil {
		t.Fatal(err)
	}
	var crBack StepCommitResponse
	if err := DecodeRaw(raw, &crBack); err != nil {
		t.Fatal(err)
	}
	if len(crBack.Calls) != 1 || crBack.Calls[0] != cr.Calls[0] ||
		crBack.Deliver == nil || crBack.Deliver.DeliverID != "dlv-1" || crBack.Deliver.Payload.Text != "答复" {
		t.Fatalf("step_commit 回执不符: %+v", crBack)
	}

	// final / parked 两个分支各自往返。
	for _, oc := range []StepOutcome{
		{Final: &StepFinal{Text: "最终答复", Silent: true, Judgement: &StepJudgement{Status: "done"}}},
		{Parked: &StepParked{Text: "先停一下", Reason: "等工具结果"}},
	} {
		raw, err := EncodePayload(StepCommitRequest{Work: "w", Trigger: Trigger{Kind: "report", Item: "7"}, ClaimID: "c", Outcome: oc})
		if err != nil {
			t.Fatal(err)
		}
		var back StepCommitRequest
		if err := DecodeRaw(raw, &back); err != nil {
			t.Fatal(err)
		}
		if (back.Outcome.Final == nil) != (oc.Final == nil) || (back.Outcome.Parked == nil) != (oc.Parked == nil) {
			t.Fatalf("outcome 分支往返变形: %+v", back.Outcome)
		}
	}
}
