package service

// T9 样本 5（规格 §7.2）：裸造零值 Call 与带合法形状 Frame 但 conn=nil 的裸 Call 直接打守卫，
// 守卫必须返回 permission_denied、不调用探针处理器；strict 与 off 两种口径都不例外。
// 「不铸章」的可观察断言依赖 I-02 InboundStamp（pending-B3），见本文件 pending 子用例。

import (
	"context"
	"errors"
	"io"
	"log"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func TestT9Sample05GuardRejectsBareCall(t *testing.T) {
	makeBareFrameCall := func(t *testing.T) *spv2.Call {
		t.Helper()
		p := protocol.AsyncResultPayload{
			ItemID: "item-1", Phase: "done", Text: "裸造帧", Final: true, ReportID: "r-t9-05", ReportSeq: 1,
		}
		body, err := protocol.EncodePayload(p)
		if err != nil {
			t.Fatalf("编码裸造帧载荷: %v", err)
		}
		f, err := spv2.NewCall("w-t9-05", spv2.ServiceRef("shell"), spv2.ServiceRef("t9-probe"), "report_result", body)
		if err != nil {
			t.Fatalf("构造合法形状的裸造帧: %v", err)
		}
		f.CallID = "call-t9-05"
		return &spv2.Call{Frame: f}
	}
	cases := []struct {
		name  string
		mode  string
		build func(t *testing.T) *spv2.Call
	}{
		{"strict/zero_value_call", AuthModeStrict, func(*testing.T) *spv2.Call { return &spv2.Call{} }},
		{"strict/valid_frame_conn_nil", AuthModeStrict, makeBareFrameCall},
		{"off/zero_value_call", AuthModeOff, func(*testing.T) *spv2.Call { return &spv2.Call{} }},
		{"off/valid_frame_conn_nil", AuthModeOff, makeBareFrameCall},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Name: "t9-probe", AuthMode: tc.mode, KeyFile: "-", SecretFile: "-", Logger: log.New(io.Discard, "", 0)})
			probeCalled := 0
			guarded := s.guardHandler("report_result", func(context.Context, *spv2.Call) error {
				probeCalled++
				return nil
			})
			call := tc.build(t)
			err, panicked := invokeGuard(guarded, context.Background(), call)
			if panicked != nil {
				t.Fatalf("守卫对裸造 Call 发生 panic（%v），期望返回 permission_denied 且不调用探针处理器", panicked)
			}
			if probeCalled != 0 {
				t.Errorf("守卫把裸造 Call（conn=nil）放进了探针处理器：probeCalled=%d，期望 0", probeCalled)
			}
			if err == nil {
				t.Fatalf("守卫未拒绝裸造 Call：期望 permission_denied 错误，实际返回 nil")
			}
			var se *spv2.Error
			if !errors.As(err, &se) {
				t.Fatalf("守卫应返回 *spv2.Error（permission_denied），实际 %T: %v", err, err)
			}
			if se.Code != spv2.CodePermissionDenied {
				t.Errorf("守卫拒绝裸造 Call 的错误码应为 %q，实际 %q（message=%q）", spv2.CodePermissionDenied, se.Code, se.Message)
			}
		})
	}
	t.Run("strict/no_stamp_minted_pending_B3", func(t *testing.T) {
		t.Skip("pending-B3: 需 I-02 InboundStampFrom 落地后，在探针处理器里取章断言取不到（不铸章）；session 侧零值章不能过门禁见 src/session/t9_credibility_test.go 样本 5c")
	})
}

func invokeGuard(h spv2.Handler, ctx context.Context, call *spv2.Call) (err error, panicked any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = r
		}
	}()
	err = h(ctx, call)
	return err, nil
}
