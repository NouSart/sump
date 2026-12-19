package protocol

import (
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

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

	// final / parked / failed 三个分支各自往返。
	for _, oc := range []StepOutcome{
		{Final: &StepFinal{Text: "最终答复", Silent: true, Judgement: &StepJudgement{Status: "done"}}},
		{Parked: &StepParked{Text: "先停一下", Reason: "等工具结果"}},
		{Failed: &StepFailed{Text: "（本轮推理失败）\n模型接口炸了"}},
	} {
		raw, err := EncodePayload(StepCommitRequest{Work: "w", Trigger: Trigger{Kind: "report", Item: "7"}, ClaimID: "c", Outcome: oc})
		if err != nil {
			t.Fatal(err)
		}
		var back StepCommitRequest
		if err := DecodeRaw(raw, &back); err != nil {
			t.Fatal(err)
		}
		if (back.Outcome.Final == nil) != (oc.Final == nil) || (back.Outcome.Parked == nil) != (oc.Parked == nil) ||
			(back.Outcome.Failed == nil) != (oc.Failed == nil) || (back.Outcome.Calls == nil) != (oc.Calls == nil) {
			t.Fatalf("outcome 分支往返变形: %+v", back.Outcome)
		}
		if oc.Failed != nil && back.Outcome.Failed.Text != oc.Failed.Text {
			t.Fatalf("failed.text 往返变形: %q", back.Outcome.Failed.Text)
		}
	}
}

// TestStepOutcomeFailedIsAdditive：failed 是只增分支——上线键名只含 failed.text，
// calls/final/parked 既有分支与旧形状（无 failed 键）原样不变；只认识旧三分支的解码器
// 读到 failed 帧时忽略未知键、不报错。
func TestStepOutcomeFailedIsAdditive(t *testing.T) {
	req := StepCommitRequest{
		Work: "w-failed", Trigger: Trigger{Kind: "report", Item: "7"}, ClaimID: "claim-1",
		Outcome: StepOutcome{Failed: &StepFailed{Text: "（本轮推理失败）\n模型接口炸了"}},
	}
	raw, err := EncodePayload(req)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := DecodeRaw(raw, &wire); err != nil {
		t.Fatal(err)
	}
	outcome, ok := wire["outcome"].(map[string]any)
	if !ok {
		t.Fatalf("outcome 应是对象: %#v", wire["outcome"])
	}
	if len(outcome) != 1 {
		t.Fatalf("failed outcome 线上只应有一个分支键: %#v", outcome)
	}
	failed, ok := outcome["failed"].(map[string]any)
	if !ok || len(failed) != 1 || failed["text"] != req.Outcome.Failed.Text {
		t.Fatalf("failed 线上形状应为 {text}: %#v", outcome["failed"])
	}

	// 既有分支不带 failed 键（omitempty，旧读者不受影响）。
	for _, oc := range []StepOutcome{
		{Calls: &StepCalls{ToolCalls: []LLMToolCall{{ID: "tc", Name: "shell__run", Arguments: "{}"}}}},
		{Final: &StepFinal{Text: "答复"}},
		{Parked: &StepParked{Text: "等等", Reason: "empty_response"}},
	} {
		raw, err := EncodePayload(StepCommitRequest{Work: "w", Trigger: Trigger{Kind: "user", Item: "1"}, ClaimID: "c", Outcome: oc})
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := DecodeRaw(raw, &wire); err != nil {
			t.Fatal(err)
		}
		branches, _ := wire["outcome"].(map[string]any)
		if _, has := branches["failed"]; has {
			t.Fatalf("未填 failed 时线上不应出现该键: %#v", branches)
		}
	}

	// 旧解码器（只认识 calls/final/parked）读新帧：未知键被忽略，不报错，既有分支均为空。
	var old struct {
		Work      string  `msgpack:"work"`
		Trigger   Trigger `msgpack:"trigger"`
		ClaimID   string  `msgpack:"claim_id"`
		Reasoning any     `msgpack:"reasoning,omitempty"`
		Outcome   struct {
			Calls  *StepCalls  `msgpack:"calls,omitempty"`
			Final  *StepFinal  `msgpack:"final,omitempty"`
			Parked *StepParked `msgpack:"parked,omitempty"`
		} `msgpack:"outcome"`
	}
	if err := DecodeRaw(raw, &old); err != nil {
		t.Fatalf("旧解码器读 failed 帧不应报错（未知键忽略）: %v", err)
	}
	if old.ClaimID != "claim-1" || old.Outcome.Calls != nil || old.Outcome.Final != nil || old.Outcome.Parked != nil {
		t.Fatalf("旧解码器应保留已知字段并忽略 failed: %+v", old)
	}

	// 旧帧（无 failed 键）由新解码器读：Failed 为 nil，既有分支原样。
	oldReq := StepCommitRequest{
		Work: "w-old", Trigger: Trigger{Kind: "user", Item: "1"}, ClaimID: "claim-old",
		Outcome: StepOutcome{Parked: &StepParked{Text: "旧帧", Reason: "missing_judgement"}},
	}
	rawOld, err := EncodePayload(oldReq)
	if err != nil {
		t.Fatal(err)
	}
	var back StepCommitRequest
	if err := DecodeRaw(rawOld, &back); err != nil {
		t.Fatal(err)
	}
	if back.Outcome.Failed != nil || back.Outcome.Parked == nil || back.Outcome.Parked.Text != "旧帧" {
		t.Fatalf("旧帧应原样解码且 Failed 为空: %+v", back.Outcome)
	}
}

// TestStepOpenResponseCapRoundTrip cap 是第四步 D3-2 的加法字段（随任务落账的帧头令牌）：
// 有值时原样往返（令牌是凭据原文，不做任何规范化），省略时线上不出现该键。
func TestStepOpenResponseCapRoundTrip(t *testing.T) {
	const token = "eyJ2IjoxfQ.c2ln" // 形状与真实令牌一致：base64url(payload).base64url(sig)
	raw, err := EncodePayload(StepOpenResponse{Claimed: true, Phase: "reason", Cap: token})
	if err != nil {
		t.Fatal(err)
	}
	var back StepOpenResponse
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Cap != token {
		t.Fatalf("step_open 回执的 cap 往返变形: %q，期望 %q", back.Cap, token)
	}
	// 省略（该 work 没有保存过令牌）：键不上线，老读者行为不变。
	raw, err = EncodePayload(StepOpenResponse{Claimed: true, Phase: "reason"})
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := DecodeRaw(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["cap"]; ok {
		t.Fatalf("没有令牌时 cap 不应上线: %+v", wire)
	}
}

// TestRedispatchItemSyncRoundTrip 补派发项的 sync 加法字段（M2 S2-2）往返保真：
// sync=true 原样带回；省略 / false 不上线（omitempty，旧读者不受影响）。
func TestRedispatchItemSyncRoundTrip(t *testing.T) {
	in := msgpack.RawMessage{0x91, 0xA1, 0x78} // {"x"} 的最小 msgpack（原样字节，不改写）
	resp := StepOpenResponse{
		Claimed: true, ClaimID: "claim-r", Phase: "redispatch",
		Redispatch: []RedispatchItem{
			{CallID: "call-1", Service: "files", Action: "save", Input: in, Sync: true},
			{CallID: "call-2", Service: "shell", Action: "run", Input: in},
		},
	}
	raw, err := EncodePayload(resp)
	if err != nil {
		t.Fatal(err)
	}
	var back StepOpenResponse
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Redispatch) != 2 {
		t.Fatalf("补派发项数量不符: %+v", back.Redispatch)
	}
	if !back.Redispatch[0].Sync || back.Redispatch[0].CallID != "call-1" || string(back.Redispatch[0].Input) != string(in) {
		t.Fatalf("sync 补派发项往返变形: %+v", back.Redispatch[0])
	}
	if back.Redispatch[1].Sync {
		t.Fatalf("未设置 sync 的补派发项不应为真: %+v", back.Redispatch[1])
	}
	// 省略 sync 时线上不出现该键（旧 reasoner 忽略未知字段，形状不变）。
	solo, err := EncodePayload(RedispatchItem{CallID: "c", Service: "shell", Action: "run"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := DecodeRaw(solo, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["sync"]; ok {
		t.Fatalf("省略的 sync 不应上线: %+v", m)
	}
}
