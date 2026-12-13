package server

// 裁决入口的能力检查（第四步 D3-1b，approval 侧）：approval_decide（批准 / 驳回）要求
// `approve` 能力；只读查询（approval_list）与 approval_pending 通知不要求。
//
// 三条边界各自验一次，且拒绝必须**零副作用**（待审项原样挂着、没有裁决记录、调用方
// 拿不到任何裁决）：
//   - 门户带自己签发的 approve 令牌 → 裁决送达，调用方拿回 allow；
//   - 不带令牌 / guest 令牌（caps 为空）/ 无关签发者 → permission_denied；
//   - 「只有门户能裁决」的业务契约不因令牌而放宽：持 approve 令牌的非门户仍被 decide 拒
//     （由 native_test.go 钉住）。
//
// 这里走真 WS + 真令牌：证的是入口（骨架验签 → Caller.Claims）那一条路，
// 不是直接构造 caller 的包内捷径。

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/approval/engine"
	"github.com/NouSart/sump/approval/policy"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// approveRequest 构造一条会被判成 review 的审批请求：假解析器把任何命令都判成
// 「没有命中规则」，于是 engine 给出 review（挂起等门户裁决）。
func approveRequest(exe, item string) protocol.CommandApprovalRequest {
	return protocol.CommandApprovalRequest{Version: 1, ItemID: item, Plan: protocol.ExecutionPlan{
		Version: 1, Command: "Get-Process", WorkDir: filepath.Dir(exe), ShellPath: exe, Args: protocol.PowerShellArgs(),
		Dialect: "powershell", Platform: runtime.GOOS, Profile: protocol.PowerShellProfile,
		TimeoutMS: 5000, MaxOutputBytes: 4096,
	}}
}

func TestDecideRequiresApproveCapability(t *testing.T) {
	center := startNativeTestCenter(t)
	// strict 下每个身份都要有名册公钥：门户 tester、发起审批的 reasoner、攻击者 intruder。
	center.enrollIdentity("tester")
	center.enrollIdentity("reasoner")
	center.enrollIdentity("intruder")

	exe := filepath.Join(t.TempDir(), "pwsh.exe")
	e, err := engine.New(reviewParser{path: exe}, policy.DefaultJSON)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{
		Name: "approval", Listen: "127.0.0.1:0", Center: center.URL(),
		Engine: e, PolicyJSON: policy.DefaultJSON, Logger: log.New(io.Discard, "", 0),
		Portal: "tester", ReviewTTL: 3 * time.Second,
		AuthMode: "strict", KeyFile: "-",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown()
	s.portalReady = func() bool { return true }

	// 一条 review 命令挂起（approval_request 不要求 approve 能力）。
	requester := dialIdentity(t, s.WsURL(), "reasoner")
	reqCall, err := spv2.NewCall("w-cap", spv2.ServiceRef("reasoner"), spv2.ServiceRef("approval"),
		protocol.ApprovalAction, approveRequest(exe, "item-cap"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan protocol.CommandApprovalResult, 1)
	go func() {
		var got protocol.CommandApprovalResult
		if err := requester.CallDecode(ctx, reqCall, &got); err == nil {
			done <- got
		}
	}()
	waitPending(t, s, "item-cap")
	before := s.pendingSnapshot()

	// 攻击者：connection 身份 intruder，三种令牌形态。
	intruder := dialIdentity(t, s.WsURL(), "intruder")
	for _, tk := range []struct {
		name  string
		token string
	}{
		{"不带令牌", ""},
		{"guest 令牌", testCapabilityToken(t, "intruder", protocol.RoleGuest, nil)},
		{"无关签发者", testCapabilityToken(t, "reasoner", protocol.RoleOwner, []string{protocol.CapApprove})},
	} {
		t.Run(tk.name, func(t *testing.T) {
			call, err := spv2.NewCall("w-cap", spv2.ServiceRef("intruder"), spv2.ServiceRef("approval"),
				protocol.ApprovalDecideAction,
				protocol.ApprovalDecision{ItemID: "item-cap", Decision: protocol.DecisionAllow})
			if err != nil {
				t.Fatal(err)
			}
			call.Cap = tk.token
			err = intruder.CallDecode(ctx, call, &map[string]any{})
			if !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("没有 approve 能力的裁决应回 permission_denied，实际: %v", err)
			}
			if !strings.Contains(err.Error(), protocol.CapApprove) {
				t.Fatalf("拒绝信息应点名缺少的能力 %q: %v", protocol.CapApprove, err)
			}
			// 零副作用：待审项原样挂着，调用方没收到任何裁决。
			now := s.pendingSnapshot()
			if len(now) != len(before) || now[0].ItemID != "item-cap" {
				t.Fatalf("被拒的裁决改动了待审队列: %+v", now)
			}
			select {
			case got := <-done:
				t.Fatalf("被拒的裁决居然送达了调用方: %+v", got)
			default:
			}
		})
	}

	// 门户带自己签发的 approve 令牌 → 裁决送达，调用方拿回 allow。
	portal := dialIdentity(t, s.WsURL(), "tester")
	okCall, err := spv2.NewCall("w-cap", spv2.ServiceRef("tester"), spv2.ServiceRef("approval"),
		protocol.ApprovalDecideAction,
		protocol.ApprovalDecision{ItemID: "item-cap", Decision: protocol.DecisionAllow, Note: "带令牌裁决"})
	if err != nil {
		t.Fatal(err)
	}
	okCall.Cap = approveToken(t, "tester")
	var decided struct {
		Status   string `msgpack:"status"`
		ItemID   string `msgpack:"item_id"`
		Decision string `msgpack:"decision"`
	}
	if err := portal.CallDecode(ctx, okCall, &decided); err != nil {
		t.Fatalf("门户带 approve 令牌的裁决应放行: %v", err)
	}
	if decided.Status != "accepted" || decided.ItemID != "item-cap" || decided.Decision != protocol.DecisionAllow {
		t.Fatalf("裁决回执不对: %+v", decided)
	}
	select {
	case got := <-done:
		if got.Decision != protocol.DecisionAllow || got.ReasonCode != protocol.ReasonUserApproved {
			t.Fatalf("调用方没拿到用户批准: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("裁决后调用方没被唤醒")
	}
	if left := s.pendingSnapshot(); len(left) != 0 {
		t.Fatalf("裁决成功后待审项应清空: %+v", left)
	}
}
