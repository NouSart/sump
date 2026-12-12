package service

// 带账本帧头的出站一跳（CallWithHeader）与补报目标助手（ReportTarget）的验收：
//   - 设置帧头后对端收到的 call_id / report_to / idempotency_key 正确；
//   - 零值帧头（含 ReportTo=nil）时三个键都不上线（与 Call 的线上形状完全一致）；
//   - ReportTo 非法（缺 id）时帧不发出，直接报错；
//   - ReportTarget 的两种取值：帧头 report_to 优先，空则回退 from。

import (
	"context"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/spv2"
)

// frameWireKeys 把收到的帧编回 msgpack 再解成 map，检查线上键的存在性
// （omitempty 的承诺要看线上形状，不是 Go 零值）。
func frameWireKeys(t *testing.T, f spv2.Frame) map[string]any {
	t.Helper()
	raw, err := spv2.Marshal(f)
	if err != nil {
		t.Fatalf("编码帧: %v", err)
	}
	var m map[string]any
	if err := msgpack.Unmarshal(raw, &m); err != nil {
		t.Fatalf("解码帧为 map: %v", err)
	}
	return m
}

// callWithHeader 发一跳并从对端捕获通道（startPoolPeer 的 in）取回收到的帧。
func callWithHeader(t *testing.T, s *Service, hdr CallHeader, in chan spv2.Frame) spv2.Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.CallWithHeader(ctx, "peer", "echo", "hi", "w-header", hdr); err != nil {
		t.Fatalf("CallWithHeader 失败: %v", err)
	}
	select {
	case f := <-in:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("对端未收到帧")
		return spv2.Frame{}
	}
}

func TestCallWithHeaderSendsLedgerFields(t *testing.T) {
	url, in := startPoolPeer(t, "peer", nil)
	s := newPoolCaller(t, Config{})
	callerRoster(s, "peer", url)

	f := callWithHeader(t, s, CallHeader{
		CallID:         "call-01J",
		ReportTo:       &spv2.Ref{Kind: "service", ID: "session"},
		IdempotencyKey: "call-01J",
	}, in)
	if f.CallID != "call-01J" {
		t.Fatalf("对端收到的 call_id = %q, want call-01J", f.CallID)
	}
	if f.ReportTo == nil || f.ReportTo.Kind != "service" || f.ReportTo.ID != "session" {
		t.Fatalf("对端收到的 report_to = %+v, want service:session", f.ReportTo)
	}
	if f.IdempotencyKey != "call-01J" {
		t.Fatalf("对端收到的 idempotency_key = %q, want call-01J", f.IdempotencyKey)
	}
	// 账本帧头不得挤占 RPC 关联字段：这是 call 帧，不带 reply_to。
	if f.ReplyTo != "" {
		t.Fatalf("call 帧不应带 reply_to，实际 %q", f.ReplyTo)
	}
}

func TestCallWithHeaderZeroKeepsWireShape(t *testing.T) {
	url, in := startPoolPeer(t, "peer", nil)
	s := newPoolCaller(t, Config{})
	callerRoster(s, "peer", url)

	// ReportTo=nil、其余为空：三个键都不得出现在线上（老对端按未知字段忽略也兼容，
	// 但契约承诺是「未设置不上线」）。
	f := callWithHeader(t, s, CallHeader{}, in)
	m := frameWireKeys(t, f)
	for _, key := range []string{"call_id", "report_to", "idempotency_key"} {
		if _, has := m[key]; has {
			t.Fatalf("零值帧头不应上线键 %q（当前键：%v）", key, m)
		}
	}

	// 只设 CallID：另外两个键仍不上线。
	f = callWithHeader(t, s, CallHeader{CallID: "call-02J"}, in)
	m = frameWireKeys(t, f)
	if _, has := m["call_id"]; !has {
		t.Fatal("设置了 CallID 但线上没有 call_id 键")
	}
	for _, key := range []string{"report_to", "idempotency_key"} {
		if _, has := m[key]; has {
			t.Fatalf("未设置的键 %q 不应上线", key)
		}
	}
}

func TestCallWithHeaderRejectsInvalidReportTo(t *testing.T) {
	url, in := startPoolPeer(t, "peer", nil)
	s := newPoolCaller(t, Config{})
	callerRoster(s, "peer", url)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := s.CallWithHeader(ctx, "peer", "echo", "hi", "w-bad", CallHeader{
		ReportTo: &spv2.Ref{Kind: "service", ID: ""},
	})
	if err == nil {
		t.Fatal("ReportTo 缺 id 应报错")
	}
	select {
	case f := <-in:
		t.Fatalf("非法帧头不应发出帧，对端却收到: %+v", f)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestReportTarget(t *testing.T) {
	from := spv2.ServiceRef("reasoner")
	// report_to 非空：补报发给它。
	call := &spv2.Call{Frame: spv2.Frame{From: from, ReportTo: &spv2.Ref{Kind: "service", ID: "session"}}}
	if got := ReportTarget(call); got.Kind != "service" || got.ID != "session" {
		t.Fatalf("ReportTarget 应取帧头 report_to，实际 %+v", got)
	}
	// report_to 为 nil：回退原调用方。
	call = &spv2.Call{Frame: spv2.Frame{From: from}}
	if got := ReportTarget(call); got.ID != "reasoner" {
		t.Fatalf("ReportTo=nil 应回退 from，实际 %+v", got)
	}
	// report_to 有对象但 ID 为空：同样回退（空引用不是目标）。
	call = &spv2.Call{Frame: spv2.Frame{From: from, ReportTo: &spv2.Ref{Kind: "service"}}}
	if got := ReportTarget(call); got.ID != "reasoner" {
		t.Fatalf("ReportTo.ID 为空应回退 from，实际 %+v", got)
	}
}
