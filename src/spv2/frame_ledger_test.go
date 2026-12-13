package spv2

// call_id / report_to 是调用账本的两个可选帧头（M1 新增，只增不改）。
// 这里钉住三件事，缺一件就会悄悄坏掉：
//  1. 设置了就要能原样往返（键名是跨实现契约，不只看 Go 结构体对称）；
//  2. 没设置时线上不得出现这两个键——旧实现只认自己那 15 个键，多一个都可能被当成漂移；
//  3. 它们与 reply_to 各管各的：reply_to 关联请求与响应，call_id/report_to 关联调用与补报，
//     写其中一个不能把另一个顶掉，也不能让校验拿错字段。

import (
	"testing"
)

// ledgerCall 返回一个已填 call_id + report_to 的 call 帧。
func ledgerCall(t *testing.T) Frame {
	t.Helper()
	f, err := NewCall("w1", AgentRef("reasoner"), ServiceRef("shell"), "run", map[string]any{"command": "ls"})
	if err != nil {
		t.Fatalf("NewCall: %v", err)
	}
	f.CallID = "call-01J"
	f.ReportTo = &Ref{Kind: "service", ID: "session"}
	if err := f.Validate(); err != nil {
		t.Fatalf("带 call_id/report_to 的 call 校验失败: %v", err)
	}
	return f
}

// TestFrameLedgerFieldsRoundTrip：编码再解码后两个字段原样回来，body 也还能解。
func TestFrameLedgerFieldsRoundTrip(t *testing.T) {
	f := ledgerCall(t)
	raw, err := Marshal(f)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	got, err := Unmarshal(raw)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.CallID != "call-01J" {
		t.Fatalf("call_id 往返后 = %q, want call-01J", got.CallID)
	}
	if got.ReportTo == nil || got.ReportTo.Kind != "service" || got.ReportTo.ID != "session" {
		t.Fatalf("report_to 往返后 = %+v, want service:session", got.ReportTo)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("往返后的帧校验失败: %v", err)
	}
	var body map[string]any
	if err := got.DecodeBody(&body); err != nil || body["command"] != "ls" {
		t.Fatalf("body = %+v, %v", body, err)
	}
}

// TestFrameLedgerFieldsAbsentWhenUnset：未设置时线上不得出现 call_id / report_to，
// 且 reply_to 为空时同样不出现——这条就是「与旧实现互通」的守卫。
func TestFrameLedgerFieldsAbsentWhenUnset(t *testing.T) {
	f, err := NewCall("w1", AgentRef("reasoner"), ServiceRef("shell"), "run", nil)
	if err != nil {
		t.Fatalf("NewCall: %v", err)
	}
	for _, keys := range [][]string{wireKeys(t, f), jsonKeys(t, f)} {
		for _, k := range keys {
			if k == "call_id" || k == "report_to" {
				t.Fatalf("未设置时线上出现了键 %q: %v", k, keys)
			}
		}
	}
	if raw, err := Marshal(f); err != nil {
		t.Fatalf("Marshal: %v", err)
	} else if len(raw) == 0 {
		t.Fatal("Marshal 返回空载荷")
	}
}

// TestFrameReplyToAndReportToAreIndependent：reply 同时带 reply_to 与账本两字段时互不覆盖；
// 清掉 report_to 不影响 reply_to（反之亦然），线上键名也各是各的。
func TestFrameReplyToAndReportToAreIndependent(t *testing.T) {
	req := ledgerCall(t)
	reply, err := NewReply(req, ServiceRef("shell"), map[string]any{"item_id": "i1"})
	if err != nil {
		t.Fatalf("NewReply: %v", err)
	}
	if reply.ReplyTo != req.ID {
		t.Fatalf("reply_to = %q, want 原 call 的 id %q", reply.ReplyTo, req.ID)
	}
	// 账本字段写在 reply 上也保留原值：语义上只有 call 会填，但出现时不静默改写。
	reply.CallID = "call-01J"
	reply.ReportTo = &Ref{Kind: "service", ID: "session"}
	if err := reply.Validate(); err != nil {
		t.Fatalf("reply 带账本字段校验失败（未知/附加字段不得导致拒绝）: %v", err)
	}
	raw, err := Marshal(reply)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	keys := wireKeys(t, reply)
	for _, want := range []string{"reply_to", "call_id", "report_to"} {
		found := false
		for _, k := range keys {
			if k == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("线上缺键 %q: %v", want, keys)
		}
	}
	got, err := Unmarshal(raw)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.ReplyTo != req.ID || got.CallID != "call-01J" ||
		got.ReportTo == nil || got.ReportTo.ID != "session" {
		t.Fatalf("往返后字段串了: reply_to=%q call_id=%q report_to=%+v", got.ReplyTo, got.CallID, got.ReportTo)
	}

	// 只留 reply_to：report_to / call_id 消失，reply_to 不受影响。
	reply.CallID = ""
	reply.ReportTo = nil
	raw, err = Marshal(reply)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	got, err = Unmarshal(raw)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.CallID != "" || got.ReportTo != nil || got.ReplyTo != req.ID {
		t.Fatalf("清空账本字段影响了 reply_to: %+v", got)
	}
}

// TestValidateReportTo：report_to 非空时 id 必填、kind 必须是合法取值；
// call_id 只要求非空（不限制格式）；两者可省略。
func TestValidateReportTo(t *testing.T) {
	base := func() Frame {
		f, err := NewCall("w1", AgentRef("reasoner"), ServiceRef("shell"), "run", nil)
		if err != nil {
			t.Fatalf("NewCall: %v", err)
		}
		return f
	}

	if err := base().Validate(); err != nil {
		t.Fatalf("两个字段都省略时必须通过: %v", err)
	}

	for _, tc := range []struct {
		name   string
		report *Ref
	}{
		{"id 为空", &Ref{Kind: "service"}},
		{"kind 为空", &Ref{ID: "session"}},
		{"kind 是 work（不是调用方一侧）", &Ref{Kind: "work", ID: "w1"}},
		{"kind 是 capability", &Ref{Kind: "capability", ID: "cap-1"}},
		{"kind 拼错", &Ref{Kind: "sessoin", ID: "session"}},
	} {
		t.Run("拒绝/"+tc.name, func(t *testing.T) {
			f := base()
			f.ReportTo = tc.report
			err := f.Validate()
			if err == nil {
				t.Fatalf("report_to=%+v 应当被拒绝", tc.report)
			}
			if !IsCode(err, CodeInvalidArgument) {
				t.Fatalf("错误码应为 invalid_argument，实际: %v", err)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		report *Ref
	}{
		{"service", &Ref{Kind: "service", ID: "session"}},
		{"agent", &Ref{Kind: "agent", ID: "agent-01J"}},
		{"human", humanRefPtr("portal")},
		{"system", &Ref{Kind: "system", ID: "scheduler"}},
	} {
		t.Run("接受/"+tc.name, func(t *testing.T) {
			f := base()
			f.ReportTo = tc.report
			if err := f.Validate(); err != nil {
				t.Fatalf("report_to=%+v 应当通过: %v", tc.report, err)
			}
		})
	}

	// call_id 不限制格式：非空即可，空串等同未设置。
	for _, id := range []string{"01J", "  ", "a b/c", "调用账本-1"} {
		f := base()
		f.CallID = id
		if err := f.Validate(); err != nil {
			t.Fatalf("call_id=%q 不应因格式被拒: %v", id, err)
		}
	}
}

// humanRefPtr 把 HumanRef 的返回值取地址，供表驱动用例使用。
func humanRefPtr(id string) *Ref {
	r := HumanRef(id)
	return &r
}

// TestValidateLedgerFieldsNotTypeRestricted：这两个字段只有 call 会填；
// 出现在 reply / event / stream 上时按未知字段忽略，不拒绝帧（否则新实现把 call_id
// 带在进度事件上就会被旧接收方打断，违反只增不改）。
func TestValidateLedgerFieldsNotTypeRestricted(t *testing.T) {
	call, err := NewCall("w1", AgentRef("reasoner"), ServiceRef("shell"), "run", nil)
	if err != nil {
		t.Fatalf("NewCall: %v", err)
	}
	reply, err := NewReply(call, ServiceRef("shell"), nil)
	if err != nil {
		t.Fatalf("NewReply: %v", err)
	}
	event, err := NewEvent("w1", ServiceRef("shell"), AgentRef("reasoner"), "progress", nil)
	if err != nil {
		t.Fatalf("NewEvent: %v", err)
	}
	stream, err := NewStreamFrame(call, ServiceRef("shell"), "s1", 1, true, nil, StatusOK)
	if err != nil {
		t.Fatalf("NewStreamFrame: %v", err)
	}

	for _, tc := range []struct {
		name string
		f    *Frame
	}{
		{"reply", &reply},
		{"event", &event},
		{"stream", &stream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.f.CallID = "call-01J"
			tc.f.ReportTo = &Ref{Kind: "service", ID: "session"}
			if err := tc.f.Validate(); err != nil {
				t.Fatalf("%s 上的 call_id/report_to 不应导致拒绝: %v", tc.name, err)
			}
			// 但字段本身仍要自洽：坏的 report_to 在任何 type 上都被拒。
			tc.f.ReportTo = &Ref{Kind: "work", ID: "w1"}
			if err := tc.f.Validate(); err == nil {
				t.Fatalf("%s 上的坏 report_to 应当被拒绝", tc.name)
			}
		})
	}
}
