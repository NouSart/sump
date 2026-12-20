package tests

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/shell/server"
	"github.com/NouSart/sump/spv2"
)

type signedCaptured struct {
	work    string
	callID  string
	fromID  string
	body    []byte
	payload protocol.AsyncResultPayload
}

type signedCapture struct {
	http *httptest.Server
	mu   sync.Mutex
	got  []signedCaptured
	// 按阶段控制替身回执：ignored 会消耗次数，rejectCode 非空返回确定性错误回执。
	ignored map[string]int
	rejects map[string]string
}

func startSignedCapture(t *testing.T, sc *stubCenter, name string) *signedCapture {
	t.Helper()
	capture := &signedCapture{ignored: map[string]int{}, rejects: map[string]string{}}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "signed-capture/1", Methods: []spv2.Method{
			{Name: "report_result", Shape: spv2.ShapeCall},
			{Name: "cap_verify", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Handle("cap_verify", func(_ context.Context, call *spv2.Call) error {
		if call.Frame.Cap == "" {
			return call.Reply(protocol.CapVerifyResult{OK: false})
		}
		return call.Reply(protocol.CapVerifyResult{OK: true, Caps: []string{protocol.CapShell}})
	})
	srv.Handle("report_result", capture.handleReport)
	capture.http = httptest.NewServer(srv.Handler())
	t.Cleanup(capture.http.Close)
	registerService(t, sc, name, "ws"+strings.TrimPrefix(capture.http.URL, "http")+"/spv2", protocol.CapPortal)
	return capture
}

func (c *signedCapture) handleReport(_ context.Context, call *spv2.Call) error {
	body := append([]byte(nil), call.Frame.Body...)
	var p protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	c.mu.Lock()
	c.got = append(c.got, signedCaptured{
		work: call.Frame.Work, callID: call.Frame.CallID, fromID: call.Frame.From.ID,
		body: body, payload: p,
	})
	status := "ok"
	if c.ignored[p.Phase] > 0 {
		c.ignored[p.Phase]--
		status = "ignored"
	}
	rejectCode := c.rejects[p.Phase]
	c.mu.Unlock()
	if rejectCode != "" {
		return call.ReplyError(rejectCode, "signed-capture-reject", spv2.RetryableByCode(rejectCode), nil)
	}
	return call.Reply(map[string]any{"status": status})
}

func (c *signedCapture) setIgnored(phase string, count int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ignored[phase] = count
}

func (c *signedCapture) setReject(phase, code string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rejects[phase] = code
}

func (c *signedCapture) captured(phase string) []signedCaptured {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []signedCaptured{}
	for _, item := range c.got {
		if item.payload.Phase == phase {
			out = append(out, item)
		}
	}
	return out
}

func (c *signedCapture) waitPhase(t *testing.T, phase string, want int) []signedCaptured {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got := c.captured(phase)
		if len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			c.mu.Lock()
			phases := make([]string, 0, len(c.got))
			for _, item := range c.got {
				phases = append(phases, item.payload.Phase)
			}
			c.mu.Unlock()
			t.Fatalf("等待补报 phase=%s 达到 %d 条超时；已收到 %v", phase, want, phases)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *signedCapture) phases() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.got))
	for _, item := range c.got {
		out = append(out, item.payload.Phase)
	}
	return out
}

func verifySignedCapture(t *testing.T, s *server.Server, captured signedCaptured, wantWork, wantCallID string) reportsig.RawFields {
	t.Helper()
	p := captured.payload
	if captured.fromID != "shell" {
		t.Fatalf("账本补报来源身份 = %q, want shell", captured.fromID)
	}
	if captured.work != wantWork || captured.callID != wantCallID {
		t.Fatalf("账本补报帧头偏移: work=%q call_id=%q", captured.work, captured.callID)
	}
	if p.SigAlg != reportsig.AlgEd25519 || p.SignerKeyFP == "" || len(p.Sig) != 64 {
		t.Fatalf("账本补报签名字段不完整: alg=%q fp=%q siglen=%d", p.SigAlg, p.SignerKeyFP, len(p.Sig))
	}
	pub, err := base64.RawURLEncoding.DecodeString(s.PublicKey())
	if err != nil {
		t.Fatalf("解析 shell 公钥失败: %v", err)
	}
	fp, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	if p.SignerKeyFP != fp {
		t.Fatalf("signer_key_fp = %q, want %q", p.SignerKeyFP, fp)
	}
	raw := reportsig.RawFields{
		Work: captured.work, CallID: captured.callID, SourceService: captured.fromID,
		ReportID: p.ReportID, ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID,
		RawPhase: p.Phase, Final: p.Final, Text: p.Text, Data: p.Data,
	}
	env := reportsig.Envelope{SigAlg: p.SigAlg, SignerKeyFP: p.SignerKeyFP, Sig: p.Sig}
	if err := reportsig.Verify(pub, raw, reportsig.RoleOwnerTool, env); err != nil {
		t.Fatalf("线上补报真实签名不可验: %v（payload=%+v）", err, p)
	}
	badText := raw
	badText.Text += "!"
	if err := reportsig.Verify(pub, badText, reportsig.RoleOwnerTool, env); err == nil {
		t.Fatal("篡改线上正文后验签不应通过")
	}
	badData := raw
	badData.Data = append([]byte(nil), raw.Data...)
	if len(badData.Data) == 0 {
		badData.Data = []byte{0}
	} else {
		badData.Data[len(badData.Data)-1] ^= 0x01
	}
	if err := reportsig.Verify(pub, badData, reportsig.RoleOwnerTool, env); err == nil {
		t.Fatal("篡改线上 Data 后验签不应通过")
	}
	return raw
}

func TestB07ShellLedgerReportsSignedAcrossLifecycle(t *testing.T) {
	sc := startStubCenter(t)
	target := startSignedCapture(t, sc, "ledger-non-session")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}})
	c := sc.dialAs(t, "caller-b07", s.WsURL())
	reportTo := spv2.ServiceRef("ledger-non-session")
	res := dispatch(t, c, ledgerFrame(t, "w-b07", "caller-b07", "call-b07", "", &reportTo,
		protocol.ShellRunPayload{Command: echoCommand("sump-b07-signed")}))

	accepted := target.waitPhase(t, "accepted", 1)[0]
	approved := target.waitPhase(t, "approved", 1)[0]
	done := target.waitPhase(t, "done", 1)[0]
	for _, captured := range []signedCaptured{accepted, approved, done} {
		verifySignedCapture(t, s, captured, "w-b07", "call-b07")
		if captured.payload.ItemID != res.ItemID {
			t.Fatalf("补报句柄 = %q, want %q", captured.payload.ItemID, res.ItemID)
		}
	}
	if accepted.payload.Final || approved.payload.Final || !done.payload.Final {
		t.Fatalf("final 标志不符: accepted=%v approved=%v done=%v", accepted.payload.Final, approved.payload.Final, done.payload.Final)
	}
	if accepted.payload.ReportSeq != 1 || approved.payload.ReportSeq != 2 || done.payload.ReportSeq != 3 {
		t.Fatalf("报告序号不连续: %d,%d,%d", accepted.payload.ReportSeq, approved.payload.ReportSeq, done.payload.ReportSeq)
	}
	ids := map[string]bool{}
	for _, captured := range []signedCaptured{accepted, approved, done} {
		if captured.payload.ReportID == "" || ids[captured.payload.ReportID] {
			t.Fatalf("每条报告应有独立非空 report_id: %q", captured.payload.ReportID)
		}
		ids[captured.payload.ReportID] = true
	}
	if d := eventData(t, done.payload); d.ExitCode != 0 || !strings.Contains(d.Stdout, "sump-b07-signed") {
		t.Fatalf("签名终态 Data 不符: %+v", d)
	}
	if got := strings.Join(target.phases(), ","); got != "accepted,approved,done" {
		t.Fatalf("账本调用报告序列不符: %s", got)
	}
}

func TestB07ShellCancelledLedgerReportSigned(t *testing.T) {
	sc := startStubCenter(t)
	target := startSignedCapture(t, sc, "ledger-cancel")
	approver := &gatedApprover{entered: make(chan struct{})}
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: approver, ApprovalTimeout: 30 * time.Second})
	c := sc.dialAs(t, "caller-cancel", s.WsURL())
	oc := sc.dialAs(t, "memory", s.WsURL())
	reportTo := spv2.ServiceRef("ledger-cancel")
	res := dispatch(t, c, ledgerFrame(t, "w-cancel", "caller-cancel", "call-cancel", "", &reportTo,
		protocol.ShellRunPayload{Command: echoCommand("sump-cancel-must-not-run")}))
	accepted := target.waitPhase(t, "accepted", 1)[0]
	select {
	case <-approver.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("审批未被调用")
	}
	if ctl := ownerControl(t, oc, res.ItemID, protocol.OwnerOpCancel); ctl.Exec != protocol.OwnerExecCancelled {
		t.Fatalf("审批中取消应确认 cancelled: %+v", ctl)
	}
	cancelled := target.waitPhase(t, "cancelled", 1)[0]
	verifySignedCapture(t, s, accepted, "w-cancel", "call-cancel")
	verifySignedCapture(t, s, cancelled, "w-cancel", "call-cancel")
	if !cancelled.payload.Final || cancelled.payload.ReportSeq != 2 || !strings.Contains(cancelled.payload.Text, "未执行") {
		t.Fatalf("取消补报字段不符: %+v", cancelled.payload)
	}
}

type denyApprovalStub struct {
	http             *httptest.Server
	mu               sync.Mutex
	approvalRequests int
	reportResults    int
}

func startDenyApprovalStub(t *testing.T, sc *stubCenter, name string) *denyApprovalStub {
	t.Helper()
	stub := &denyApprovalStub{}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "deny-approval/1", Methods: []spv2.Method{
			{Name: protocol.ApprovalAction, Shape: spv2.ShapeCall},
			{Name: "report_result", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Handle(protocol.ApprovalAction, func(_ context.Context, call *spv2.Call) error {
		var req protocol.CommandApprovalRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		stub.mu.Lock()
		stub.approvalRequests++
		stub.mu.Unlock()
		return call.Reply(protocol.CommandApprovalResult{
			Version: protocol.ApprovalVersion, ItemID: req.ItemID, DecisionID: "decision-b12",
			Decision: protocol.DecisionDeny, PlanDigest: req.Plan.Digest(),
			PolicyVersion: "policy-v1", ReasonCode: "rule_denied",
			Feedback: protocol.ModelFeedback{
				Summary: "摘要-需人工复核", RuleIDs: []string{"R-1", "R-2"}, Unknowns: []string{"U-1", "U-2"},
			},
		})
	})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		stub.mu.Lock()
		stub.reportResults++
		stub.mu.Unlock()
		return call.Reply(map[string]any{"status": "ok"})
	})
	stub.http = httptest.NewServer(srv.Handler())
	t.Cleanup(stub.http.Close)
	registerService(t, sc, name, "ws"+strings.TrimPrefix(stub.http.URL, "http")+"/spv2")
	return stub
}

func TestB12ShellSignsApprovalFeedbackTextAndData(t *testing.T) {
	sc := startStubCenter(t)
	target := startSignedCapture(t, sc, "ledger-b12")
	approval := startDenyApprovalStub(t, sc, "approval")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), ApprovalService: "approval"})
	waitRoster(t, s.Service, "approval")
	c := sc.dialAs(t, "caller-b12", s.WsURL())
	reportTo := spv2.ServiceRef("ledger-b12")
	res := dispatch(t, c, ledgerFrame(t, "w-b12", "caller-b12", "call-b12", "", &reportTo,
		protocol.ShellRunPayload{Command: echoCommand("sump-b12-not-run")}))

	accepted := target.waitPhase(t, "accepted", 1)[0]
	rejected := target.waitPhase(t, "rejected", 1)[0]
	verifySignedCapture(t, s, accepted, "w-b12", "call-b12")
	verifySignedCapture(t, s, rejected, "w-b12", "call-b12")
	if accepted.payload.ItemID != res.ItemID || rejected.payload.ItemID != res.ItemID {
		t.Fatal("审批反馈补报的句柄与受理不符")
	}
	if accepted.payload.ReportSeq != 1 || rejected.payload.ReportSeq != 2 || !rejected.payload.Final {
		t.Fatalf("审批拒绝补报标识不符: accepted=%+v rejected=%+v", accepted.payload, rejected.payload)
	}
	if eventData(t, accepted.payload).Approval != nil {
		t.Fatal("accepted 阶段不应提前携带审批结果")
	}
	for _, want := range []string{
		"[审批 deny / rule_denied / 规则 policy-v1] 摘要-需人工复核",
		"命中规则：R-1, R-2",
		"未覆盖结构：U-1, U-2",
		"未执行：审批未通过——rule_denied: 摘要-需人工复核",
	} {
		if !strings.Contains(rejected.payload.Text, want) {
			t.Fatalf("已签拒绝正文缺少审批反馈 %q: %q", want, rejected.payload.Text)
		}
	}
	data := eventData(t, rejected.payload)
	if data.Approval == nil {
		t.Fatal("已签拒绝报告的 Data.Approval 缺失")
	}
	got := data.Approval
	if got.Decision != protocol.DecisionDeny || got.ReasonCode != "rule_denied" || got.PolicyVersion != "policy-v1" ||
		got.Feedback.Summary != "摘要-需人工复核" || got.ItemID != res.ItemID {
		t.Fatalf("Data.Approval 审批反馈不符: %+v", got)
	}
	if strings.Join(got.Feedback.RuleIDs, ",") != "R-1,R-2" || strings.Join(got.Feedback.Unknowns, ",") != "U-1,U-2" {
		t.Fatalf("Data.Approval 规则/未覆盖结构不符: %+v", got.Feedback)
	}
	if len(target.captured("approved")) != 0 || len(target.captured("done")) != 0 {
		t.Fatalf("审批拒绝后不应出现执行阶段报告: %v", target.phases())
	}
	approval.mu.Lock()
	approvalRequests, reportResults := approval.approvalRequests, approval.reportResults
	approval.mu.Unlock()
	if approvalRequests != 1 || reportResults != 0 {
		t.Fatalf("审批替身应只收到裁决请求且零补报出站: requests=%d report_results=%d", approvalRequests, reportResults)
	}
}

func TestB14ShellIgnoredRetryReusesFixedBytesAndReportIdentity(t *testing.T) {
	sc := startStubCenter(t)
	target := startSignedCapture(t, sc, "ledger-retry")
	target.setIgnored("accepted", 2)
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}})
	c := sc.dialAs(t, "caller-b14", s.WsURL())
	reportTo := spv2.ServiceRef("ledger-retry")
	dispatch(t, c, ledgerFrame(t, "w-retry", "caller-b14", "call-retry", "", &reportTo,
		protocol.ShellRunPayload{Command: echoCommand("sump-b14-retry")}))

	accepted := target.waitPhase(t, "accepted", 3)
	done := target.waitPhase(t, "done", 1)[0]
	if got := len(target.captured("accepted")); got != 3 {
		t.Fatalf("accepted 报告尝试次数 = %d, want 3", got)
	}
	first := accepted[0]
	verifySignedCapture(t, s, first, "w-retry", "call-retry")
	if first.payload.ReportID == "" || first.payload.ReportSeq != 1 {
		t.Fatalf("重试报告标识不符: %+v", first.payload)
	}
	for i, attempt := range accepted {
		if !bytes.Equal(attempt.body, first.body) {
			t.Fatalf("第 %d 次 accepted 重试的线上字节与原固定字节不同", i+1)
		}
		if attempt.payload.ReportID != first.payload.ReportID || attempt.payload.ReportSeq != first.payload.ReportSeq ||
			attempt.work != first.work || attempt.callID != first.callID || !bytes.Equal(attempt.payload.Sig, first.payload.Sig) {
			t.Fatalf("第 %d 次 accepted 重试重新生成/改写了报告: %+v", i+1, attempt.payload)
		}
		if !bytes.Equal(attempt.payload.Data, first.payload.Data) {
			t.Fatalf("第 %d 次 accepted 重试的 Data 字节改变", i+1)
		}
	}
	verifySignedCapture(t, s, done, "w-retry", "call-retry")
	if done.payload.ReportSeq != 3 || !done.payload.Final {
		t.Fatalf("重试确认后的终态报告序号不符: %+v", done.payload)
	}
	if got := len(target.captured("done")); got != 1 {
		t.Fatalf("终态报告明确回执后不应重发: %d", got)
	}
}

func TestB14ShellAmbiguousFailureDoesNotRetryAsIgnored(t *testing.T) {
	sc := startStubCenter(t)
	target := startSignedCapture(t, sc, "ledger-ambiguous")
	target.setReject("accepted", spv2.CodeUnavailable)
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}})
	c := sc.dialAs(t, "caller-ambiguous", s.WsURL())
	reportTo := spv2.ServiceRef("ledger-ambiguous")
	dispatch(t, c, ledgerFrame(t, "w-amb", "caller-ambiguous", "call-amb", "", &reportTo,
		protocol.ShellRunPayload{Command: echoCommand("sump-b14-ambiguous")}))

	done := target.waitPhase(t, "done", 1)[0]
	accepted := target.captured("accepted")
	if len(accepted) != 1 {
		t.Fatalf("非 ignored 的失败回执不应被当作 ignored 重试: %d", len(accepted))
	}
	verifySignedCapture(t, s, accepted[0], "w-amb", "call-amb")
	verifySignedCapture(t, s, done, "w-amb", "call-amb")
}

func TestB15NonLedgerLegacyReportsStayUnsignedEvenToSessionName(t *testing.T) {
	sc := startStubCenter(t)
	target := startSignedCapture(t, sc, "session")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}})
	c := sc.dialAs(t, "session", s.WsURL())
	res := dispatch(t, c, ledgerFrame(t, "w-b15", "session", "legacy-call", "", nil,
		protocol.ShellRunPayload{Command: echoCommand("sump-b15-legacy")}))

	approved := target.waitPhase(t, "approved", 1)[0]
	done := target.waitPhase(t, "done", 1)[0]
	for _, captured := range []signedCaptured{approved, done} {
		p := captured.payload
		if p.ItemID != res.ItemID {
			t.Fatalf("旧回调补报句柄不符: %q != %q", p.ItemID, res.ItemID)
		}
		if p.ReportID != "" || p.ReportSeq != 0 || p.SigAlg != "" || p.SignerKeyFP != "" || len(p.Sig) != 0 {
			t.Fatalf("非账本旧回调不得携带账本标识或签名: %+v", p)
		}
		if captured.work != "w-b15" || captured.callID != "legacy-call" || captured.fromID != "shell" {
			t.Fatalf("非账本旧回调帧头被改动: work=%q call_id=%q from=%q", captured.work, captured.callID, captured.fromID)
		}
		var generic map[string]any
		if err := protocol.DecodeRaw(captured.body, &generic); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"report_id", "report_seq", "sig_alg", "signer_key_fp", "sig"} {
			if _, ok := generic[key]; ok {
				t.Fatalf("非账本旧回调线上出现新增字段 %q: %v", key, generic)
			}
		}
	}
	if approved.payload.Final || !done.payload.Final {
		t.Fatalf("旧回调 final 标志不符: approved=%v done=%v", approved.payload.Final, done.payload.Final)
	}
	if got := len(target.captured("accepted")); got != 0 {
		t.Fatalf("非账本旧回调不应收到 accepted: %d", got)
	}
	if d := eventData(t, done.payload); d.ExitCode != 0 || !strings.Contains(d.Stdout, "sump-b15-legacy") {
		t.Fatalf("非账本旧回调执行结果不符: %+v", d)
	}
	if got := strings.Join(target.phases(), ","); got != "approved,done" {
		t.Fatalf("非账本旧回调报告序列不符: %s", got)
	}
}
