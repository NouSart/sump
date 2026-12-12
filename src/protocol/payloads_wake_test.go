package protocol

// 第三步 M2 S1b 的加法载荷契约：wake 的入参 / 回执、call_open 的 wake/sync/input、
// store 的 wake、resume 的 phase、step_commit 工具调用项的 wake/sync/input。
// 钉住线路键名与「未设置不上线」：旧调用方的载荷形状与 hash 不能因新增字段而漂移。

import "testing"

// TestWakePayloadWireShape wake 的入参 / 回执线路形状与往返。
func TestWakePayloadWireShape(t *testing.T) {
	raw, err := EncodePayload(WakePayload{Work: "w-1", Trigger: Trigger{Kind: "retry", Item: "42"}})
	if err != nil {
		t.Fatal(err)
	}
	m := decodeMap(t, raw)
	if m["work"] != "w-1" {
		t.Fatalf("work 线路键不对: %v", m)
	}
	trigger := m["trigger"].(map[string]any)
	if trigger["kind"] != "retry" || trigger["item"] != "42" {
		t.Fatalf("trigger 线路形状不对: %v", trigger)
	}
	var back WakePayload
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Work != "w-1" || back.Trigger.Kind != "retry" || back.Trigger.Item != "42" {
		t.Fatalf("wake 入参往返丢失: %+v", back)
	}

	// 回执：pending 必须显式上线（false 也有意义：completed 不重开）。
	for _, pending := range []bool{true, false} {
		raw, err = EncodePayload(WakeResult{Pending: pending})
		if err != nil {
			t.Fatal(err)
		}
		m = decodeMap(t, raw)
		if m["pending"] != pending {
			t.Fatalf("pending=%v 应显式上线: %v", pending, m)
		}
		var res WakeResult
		if err := DecodeRaw(raw, &res); err != nil {
			t.Fatal(err)
		}
		if res.Pending != pending {
			t.Fatalf("pending 往返丢失: %+v", res)
		}
	}
}

// TestCallOpenWakeKeys call_open 的三个新字段：设置时上线、零值不上线。
func TestCallOpenWakeKeys(t *testing.T) {
	input, err := EncodePayload(map[string]any{"command": "pwd"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncodePayload(CallOpenPayload{
		Work: "w-1", Service: "shell", Action: "run",
		Wake: "batch", Sync: true, Input: input,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := decodeMap(t, raw)
	if m["wake"] != "batch" || m["sync"] != true {
		t.Fatalf("wake/sync 线路键不对: %v", m)
	}
	if _, has := m["input"]; !has {
		t.Fatalf("缺少线路键 input（当前键：%v）", keysOf(m))
	}
	var back CallOpenPayload
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Wake != "batch" || !back.Sync || string(back.Input) != string(input) {
		t.Fatalf("call_open 新字段往返丢失: %+v", back)
	}

	// 零值：三个新键都不得上线（旧派发载荷形状不变）。
	raw, err = EncodePayload(CallOpenPayload{Work: "w-1", Service: "shell", Action: "run"})
	if err != nil {
		t.Fatal(err)
	}
	m = decodeMap(t, raw)
	for _, key := range []string{"wake", "sync", "input"} {
		if _, has := m[key]; has {
			t.Fatalf("零值不应上线键 %q（当前键：%v）", key, keysOf(m))
		}
	}
}

// TestStoreWakeKey store 的 wake：true 上线、false 不上线（旧载荷 hash 不漂移）。
func TestStoreWakeKey(t *testing.T) {
	raw, err := EncodePayload(StorePayload{Work: "w-1", Role: "user", Content: "你好", Wake: true})
	if err != nil {
		t.Fatal(err)
	}
	m := decodeMap(t, raw)
	if m["wake"] != true {
		t.Fatalf("wake=true 应上线: %v", m)
	}
	var back StorePayload
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !back.Wake {
		t.Fatalf("wake 往返丢失: %+v", back)
	}
	raw, err = EncodePayload(StorePayload{Work: "w-1", Role: "user", Content: "你好"})
	if err != nil {
		t.Fatal(err)
	}
	if _, has := decodeMap(t, raw)["wake"]; has {
		t.Fatal("wake=false 不应上线")
	}
}

// TestResumePhaseKey resume 的 phase：设置时上线、空值不上线（M1 通知形状不变）。
func TestResumePhaseKey(t *testing.T) {
	raw, err := EncodePayload(ResumePayload{
		Work: "w-1", Trigger: Trigger{Kind: "user", Item: "42"}, Phase: "reason",
	})
	if err != nil {
		t.Fatal(err)
	}
	m := decodeMap(t, raw)
	if m["phase"] != "reason" {
		t.Fatalf("phase 线路键不对: %v", m)
	}
	var back ResumePayload
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Phase != "reason" {
		t.Fatalf("phase 往返丢失: %+v", back)
	}
	raw, err = EncodePayload(ResumePayload{Work: "w-1", Trigger: Trigger{Kind: "report", Item: "42"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, has := decodeMap(t, raw)["phase"]; has {
		t.Fatal("phase 为空不应上线（M1 通知形状不变）")
	}
}

// TestStepToolCallWakeKeys step_commit 工具调用项的三个新字段：设置时上线、零值不上线。
func TestStepToolCallWakeKeys(t *testing.T) {
	input, err := EncodePayload(map[string]any{"command": "ls"})
	if err != nil {
		t.Fatal(err)
	}
	req := StepCommitRequest{
		Work: "w-1", Trigger: Trigger{Kind: "user", Item: "42"}, ClaimID: "claim-1",
		Outcome: StepOutcome{Calls: &StepCalls{
			ToolCalls: []LLMToolCall{
				{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"ls"}`, Wake: "batch", Sync: true, Input: input},
				{ID: "tc-2", Name: "files__read", Arguments: `{"id":"f1"}`},
			},
		}},
	}
	raw, err := EncodePayload(req)
	if err != nil {
		t.Fatal(err)
	}
	var back StepCommitRequest
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	tc := back.Outcome.Calls.ToolCalls
	if tc[0].Wake != "batch" || !tc[0].Sync || string(tc[0].Input) != string(input) {
		t.Fatalf("工具调用项新字段往返丢失: %+v", tc[0])
	}
	if tc[1].Wake != "" || tc[1].Sync || len(tc[1].Input) != 0 {
		t.Fatalf("未填写的工具调用项新字段应为零值: %+v", tc[1])
	}
	// 零值不上线：context 回灌的 LLMToolCall 形状不变。
	raw, err = EncodePayload(LLMToolCall{ID: "tc-1", Name: "shell__run", Arguments: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	m := decodeMap(t, raw)
	for _, key := range []string{"wake", "sync", "input"} {
		if _, has := m[key]; has {
			t.Fatalf("零值不应上线键 %q（当前键：%v）", key, keysOf(m))
		}
	}
}
