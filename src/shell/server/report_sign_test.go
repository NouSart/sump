package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/shell/payloads"
	"github.com/NouSart/sump/spv2"
)

func newReportSignTestServer(t *testing.T, keyFile string) (*Server, *bytes.Buffer) {
	t.Helper()
	if keyFile == "" {
		keyFile = filepath.Join(t.TempDir(), "shell.key")
	}
	var logs bytes.Buffer
	s := New(Config{
		Name: "shell", Root: t.TempDir(), KeyFile: keyFile,
		DBPath: filepath.Join(t.TempDir(), "shell.db"),
	}, log.New(&logs, "", 0))
	return s, &logs
}

func reportSignPublicKey(t *testing.T, s *Server) []byte {
	t.Helper()
	pub, err := base64.RawURLEncoding.DecodeString(s.PublicKey())
	if err != nil {
		t.Fatalf("解析 shell 公钥失败: %v", err)
	}
	return pub
}

func TestBuildReportLedgerSignsFinalWireFieldsForEveryPhase(t *testing.T) {
	s, _ := newReportSignTestServer(t, "")
	pub := reportSignPublicKey(t, s)
	fp, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	approval := &protocol.CommandApprovalResult{
		Version: protocol.ApprovalVersion, ItemID: "item-b07", DecisionID: "decision-b07",
		Decision: protocol.DecisionDeny, PlanDigest: "plan-digest-b07",
		PolicyVersion: "policy-v1", ReasonCode: "rule_denied",
		Feedback: protocol.ModelFeedback{Summary: "摘要-需人工复核", RuleIDs: []string{"R-1", "R-2"}, Unknowns: []string{"U-1", "U-2"}},
	}
	j := &job{
		item: "item-b07", callID: "call-b07", trace: "work-b07",
		reportTo: spv2.ServiceRef("ledger-target"), ledgerCall: true,
	}
	cases := []struct {
		phase        string
		text         string
		withApproval bool
	}{
		{"accepted", "已受理，等待审批\n$ echo hi", false},
		{"approved", "审批通过，开始执行\n$ echo hi", true},
		{"rejected", "未执行：审批未通过——rule_denied: 摘要-需人工复核\n$ echo hi", true},
		{"done", "执行完成\n$ echo hi", true},
		{"failed", "未能执行：内部错误\n$ echo hi", true},
		{"cancelled", "命令已被取消（未执行）\n$ echo hi", true},
	}
	seenIDs := map[string]bool{}
	for i, tc := range cases {
		j.approval = nil
		if tc.withApproval {
			j.approval = approval
		}
		data := payloads.ShellEventData{Command: "echo hi", WorkDir: "/tmp/work", Shell: "bash", ExitCode: 0, Stdout: "hi\n", DurationMS: 42}
		pending, err := s.buildReport(j, tc.phase, tc.text, data)
		if err != nil {
			t.Fatalf("%s 构建签名补报失败: %v", tc.phase, err)
		}
		var wire protocol.AsyncResultPayload
		if err := protocol.DecodeRaw(pending.raw, &wire); err != nil {
			t.Fatalf("%s 解码固定字节失败: %v", tc.phase, err)
		}
		if wire.ItemID != j.item || wire.Phase != tc.phase || wire.Final != isFinalPhase(tc.phase) {
			t.Fatalf("%s 线上基本字段不符: %+v", tc.phase, wire)
		}
		if wire.ReportSeq != i+1 || wire.ReportID == "" || seenIDs[wire.ReportID] {
			t.Fatalf("%s 账本标识不符: report_id=%q seq=%d", tc.phase, wire.ReportID, wire.ReportSeq)
		}
		seenIDs[wire.ReportID] = true
		if pending.key != (reportCacheKey{work: "work-b07", sourceService: "shell", callID: "call-b07", reportID: wire.ReportID}) {
			t.Fatalf("%s 固定字节缓存键不符: %+v", tc.phase, pending.key)
		}
		if pending.header.CallID != "call-b07" {
			t.Fatalf("%s 帧头 call_id 不符: %q", tc.phase, pending.header.CallID)
		}
		if wire.SigAlg != reportsig.AlgEd25519 || wire.SignerKeyFP != fp || len(wire.Sig) != 64 {
			t.Fatalf("%s 签名字段不完整: alg=%q fp=%q siglen=%d", tc.phase, wire.SigAlg, wire.SignerKeyFP, len(wire.Sig))
		}
		if !bytes.Equal(wire.Data, pending.payload.Data) {
			t.Fatalf("%s 解码后的 Data 与定型原值不一致", tc.phase)
		}
		var gotData payloads.ShellEventData
		if err := protocol.DecodeRaw(wire.Data, &gotData); err != nil {
			t.Fatalf("%s 解码 Data 失败: %v", tc.phase, err)
		}
		if gotData.Command != data.Command || gotData.WorkDir != data.WorkDir || gotData.Stdout != data.Stdout || gotData.DurationMS != data.DurationMS {
			t.Fatalf("%s Data 原值偏移: %+v", tc.phase, gotData)
		}
		if tc.withApproval {
			if !reflect.DeepEqual(gotData.Approval, approval) {
				t.Fatalf("%s Data.Approval 未原样进入线上: %+v", tc.phase, gotData.Approval)
			}
		} else if gotData.Approval != nil {
			t.Fatalf("%s 不应带 Data.Approval: %+v", tc.phase, gotData.Approval)
		}
		switch tc.phase {
		case "approved", "rejected":
			for _, want := range []string{
				"[审批 deny / rule_denied / 规则 policy-v1] 摘要-需人工复核",
				"命中规则：R-1, R-2", "未覆盖结构：U-1, U-2", tc.text,
			} {
				if !strings.Contains(wire.Text, want) {
					t.Fatalf("%s 最终审批正文缺少 %q: %q", tc.phase, want, wire.Text)
				}
			}
		default:
			if wire.Text != tc.text {
				t.Fatalf("%s 正文在定型后被改动: %q", tc.phase, wire.Text)
			}
		}
		raw := reportsig.RawFields{
			Work: "work-b07", CallID: "call-b07", SourceService: "shell",
			ReportID: wire.ReportID, ReportSeq: int64(wire.ReportSeq),
			RemoteItemID: wire.ItemID, RawPhase: wire.Phase, Final: wire.Final,
			Text: wire.Text, Data: wire.Data,
		}
		if raw.ReportID != pending.key.reportID || raw.RemoteItemID != j.item || raw.RawPhase != tc.phase || raw.Final != wire.Final {
			t.Fatalf("%s 原始字段与最终线上不一致: %+v", tc.phase, raw)
		}
		env := reportsig.Envelope{SigAlg: wire.SigAlg, SignerKeyFP: wire.SignerKeyFP, Sig: wire.Sig}
		if err := reportsig.Verify(pub, raw, reportsig.RoleOwnerTool, env); err != nil {
			t.Fatalf("%s 真实签名验签失败: %v", tc.phase, err)
		}
		badText := raw
		badText.Text += "!"
		if err := reportsig.Verify(pub, badText, reportsig.RoleOwnerTool, env); err == nil {
			t.Fatalf("%s 改动正文后验签仍通过", tc.phase)
		}
		badData := raw
		badData.Data = append([]byte(nil), raw.Data...)
		badData.Data[len(badData.Data)-1] ^= 0x01
		if err := reportsig.Verify(pub, badData, reportsig.RoleOwnerTool, env); err == nil {
			t.Fatalf("%s 改动 Data 后验签仍通过", tc.phase)
		}
	}
}

func TestBuildReportNonLedgerSkipsSignerAndKeepsLegacyCallID(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "unused-shell.key")
	s, _ := newReportSignTestServer(t, keyFile)
	j := &job{
		item: "item-legacy", callID: "legacy-call", trace: "work-legacy",
		reportTo: spv2.ServiceRef("legacy-target"), ledgerCall: false,
	}
	pending, err := s.buildReport(j, "done", "legacy done", payloads.ShellEventData{Command: "echo hi", WorkDir: "/tmp"})
	if err != nil {
		t.Fatalf("非账本补报不应依赖签名密钥: %v", err)
	}
	if _, err := os.Stat(keyFile); !os.IsNotExist(err) {
		t.Fatalf("非账本补报不应加载或生成签名密钥: %v", err)
	}
	var wire protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(pending.raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.ReportID != "" || wire.ReportSeq != 0 || wire.SigAlg != "" || wire.SignerKeyFP != "" || len(wire.Sig) != 0 {
		t.Fatalf("非账本补报不得带签名或账本标识: %+v", wire)
	}
	if pending.key.reportID != "" {
		t.Fatalf("非账本补报不应生成 report_id: %q", pending.key.reportID)
	}
	if pending.header.CallID != "legacy-call" {
		t.Fatalf("非账本旧回调应保持透传入站 call_id: %q", pending.header.CallID)
	}
	if j.reportSeq != 0 {
		t.Fatalf("非账本补报不应占用报告序号: %d", j.reportSeq)
	}
}

func TestLedgerReportSigningFailureRecordsGapWithoutSending(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "broken.key")
	if err := os.WriteFile(keyFile, []byte("not-a-valid-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, logs := newReportSignTestServer(t, keyFile)
	j := &job{
		item: "item-gap", callID: "call-gap", trace: "work-gap",
		reportTo: spv2.ServiceRef("ledger-target"), ledgerCall: true,
	}
	s.report(j, "accepted", "已受理", payloads.ShellEventData{Command: "echo hi", WorkDir: "/tmp"})
	out := logs.String()
	if !strings.Contains(out, "L2 缺口") || !strings.Contains(out, "加载报告签名密钥失败") {
		t.Fatalf("签名密钥失败应记 L2 缺口: %q", out)
	}
	if strings.Contains(out, "补报 item-gap（phase=accepted, final=") {
		t.Fatalf("签名失败后不得进入发送路径: %q", out)
	}
	if j.reportSeq != 1 {
		t.Fatalf("失败报告占用的序号不应回退复用: %d", j.reportSeq)
	}
	j.reportCacheMu.Lock()
	cacheLen := len(j.reportCache)
	j.reportCacheMu.Unlock()
	if cacheLen != 0 {
		t.Fatalf("签名失败不应留下固定字节缓存: %d", cacheLen)
	}

	valid, validLogs := newReportSignTestServer(t, "")
	jNoWork := &job{
		item: "item-no-work", callID: "call-no-work", trace: "",
		reportTo: spv2.ServiceRef("ledger-target"), ledgerCall: true,
	}
	valid.report(jNoWork, "accepted", "已受理", payloads.ShellEventData{Command: "echo hi", WorkDir: "/tmp"})
	if !strings.Contains(validLogs.String(), "L2 缺口") || !strings.Contains(validLogs.String(), "补报缺少 work") {
		t.Fatalf("无 work 的账本补报应拒绝签发并记缺口: %q", validLogs.String())
	}
	valid.recordReportGap(jNoWork, "done", "report-gap", context.DeadlineExceeded)
	if out := validLogs.String(); !strings.Contains(out, "L2 缺口") || !strings.Contains(out, "未确认送达") || !strings.Contains(out, "report-gap") {
		t.Fatalf("未确认送达应记明 L2 缺口: %q", out)
	}
}

func TestDeliverFixedReportReusesBytesWhenMapEncodingOrderChanges(t *testing.T) {
	s, _ := newReportSignTestServer(t, "")
	pub := reportSignPublicKey(t, s)
	j := &job{
		item: "item-map", callID: "call-map", trace: "work-map",
		reportTo: spv2.ServiceRef("ledger-target"), ledgerCall: true,
	}
	payloadMap := map[string]any{}
	for i := 0; i < 64; i++ {
		payloadMap[fmt.Sprintf("field-%02d", i)] = map[string]any{"n": i, "s": fmt.Sprintf("value-%02d", i)}
	}
	original, err := protocol.EncodePayload(payloadMap)
	if err != nil {
		t.Fatal(err)
	}
	changed := false
	for i := 0; i < 200; i++ {
		next, err := protocol.EncodePayload(payloadMap)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(next, original) {
			changed = true
			break
		}
	}
	if !changed {
		t.Fatal("未能通过重复编码 Go map 强制产生不同字节，测试前提不成立")
	}
	p := protocol.AsyncResultPayload{
		ItemID: j.item, Phase: "done", Text: "map-order", Data: original, Final: true,
		ReportID: "report-map-1", ReportSeq: 1,
	}
	env, err := s.signReport(j, p)
	if err != nil {
		t.Fatal(err)
	}
	p.SigAlg, p.SignerKeyFP, p.Sig = env.SigAlg, env.SignerKeyFP, env.Sig
	raw, err := protocol.EncodePayload(p)
	if err != nil {
		t.Fatal(err)
	}
	key := reportCacheKey{work: j.trace, sourceService: s.cfg.Name, callID: j.callID, reportID: p.ReportID}
	pending := pendingReport{key: key, header: service.CallHeader{CallID: j.callID}, payload: p, raw: raw}
	j.cacheReport(pending)
	cached, ok := j.cachedReport(key)
	if !ok || !bytes.Equal(cached.raw, pending.raw) {
		t.Fatal("固定字节缓存未命中或内容改变")
	}
	attempts := 0
	var sent [][]byte
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = deliverFixedReport(ctx, cached.raw, func(body msgpack.RawMessage) (msgpack.RawMessage, error) {
		attempts++
		sent = append(sent, append([]byte(nil), body...))
		status := "ignored"
		if attempts == 3 {
			status = "ok"
		}
		return protocol.EncodePayload(map[string]any{"status": status})
	})
	if err != nil {
		t.Fatalf("有限 ignored 重试应最终确认: %v", err)
	}
	if attempts != 3 || len(sent) != 3 {
		t.Fatalf("重试尝试次数不符: %d", attempts)
	}
	for i, body := range sent {
		if !bytes.Equal(body, pending.raw) || !bytes.Equal(body, sent[0]) {
			t.Fatalf("第 %d 次重试字节与原固定字节不一致", i+1)
		}
	}
	var wire protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(sent[0], &wire); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wire.Data, original) || wire.ReportID != p.ReportID || wire.ReportSeq != p.ReportSeq {
		t.Fatalf("重试线上报告偏移: report_id=%q seq=%d dataEqual=%v", wire.ReportID, wire.ReportSeq, bytes.Equal(wire.Data, original))
	}
	rawFields := reportsig.RawFields{
		Work: j.trace, CallID: j.callID, SourceService: "shell",
		ReportID: wire.ReportID, ReportSeq: int64(wire.ReportSeq), RemoteItemID: wire.ItemID,
		RawPhase: wire.Phase, Final: wire.Final, Text: wire.Text, Data: wire.Data,
	}
	if err := reportsig.Verify(pub, rawFields, reportsig.RoleOwnerTool, reportsig.Envelope{
		SigAlg: wire.SigAlg, SignerKeyFP: wire.SignerKeyFP, Sig: wire.Sig,
	}); err != nil {
		t.Fatalf("固定字节中的签名不可验: %v", err)
	}
	j.forgetReport(key)
	if _, ok := j.cachedReport(key); ok {
		t.Fatal("终态回执后固定字节缓存应被清理")
	}
}

func TestIgnoredRetryStopsAtContextDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()
	attempts := 0
	err := deliverFixedReport(ctx, msgpack.RawMessage("fixed-report-bytes"), func(msgpack.RawMessage) (msgpack.RawMessage, error) {
		attempts++
		return protocol.EncodePayload(map[string]any{"status": "ignored"})
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("窗口耗尽应返回超时而不是成功: %v", err)
	}
	if attempts < 2 || attempts > 6 {
		t.Fatalf("ignored 重试次数应有界且确实重试: %d", attempts)
	}
}

func TestDefinitiveRejectionClassification(t *testing.T) {
	if !isDefinitiveRejection(spv2.ErrCode(spv2.CodeConflict, "conflict", false, nil)) {
		t.Fatal("非重试的明确错误回执应视为确定性拒绝")
	}
	if isDefinitiveRejection(spv2.ErrCode(spv2.CodeUnavailable, "unavailable", true, nil)) {
		t.Fatal("可重试错误不应当作确定性拒绝")
	}
	if isDefinitiveRejection(context.DeadlineExceeded) || isDefinitiveRejection(errors.New("connection reset")) {
		t.Fatal("超时/断连等无明确回执错误应记缺口")
	}
}
