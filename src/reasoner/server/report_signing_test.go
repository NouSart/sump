package server

// reasoner 同步终态补报的发签测试（B2.5 / B11 / B13）：
// 真 reasoner 实例 + 真 WS 会话替身逐字节抓取 report_result 的 Frame.Body，
// 只从线上帧与载荷重建原始字段并用名册同源公钥真实验签（角色固定 work_agent）。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
	"github.com/vmihailenco/msgpack/v5"
)

type signedToolReply struct {
	OK    bool   `msgpack:"ok"`
	Path  string `msgpack:"path"`
	ZLast string `msgpack:"z_last"`
	Bin   []byte `msgpack:"bin"`
	Large string `msgpack:"large,omitempty"`
}

type signedSyncTool struct {
	mu     sync.Mutex
	errMsg string
	large  string
}

func (ts *signedSyncTool) setError(msg string) {
	ts.mu.Lock()
	ts.errMsg = msg
	ts.mu.Unlock()
}

func (ts *signedSyncTool) setLarge(text string) {
	ts.mu.Lock()
	ts.large = text
	ts.mu.Unlock()
}

type syncWireReport struct {
	Method string
	FromID string
	ToID   string
	Work   string
	CallID string
	Body   []byte
}

type rawSyncSession struct {
	mu      sync.Mutex
	reports []syncWireReport
	commits []protocol.StepCommitRequest
}

func (m *rawSyncSession) snapshotReports() []syncWireReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]syncWireReport(nil), m.reports...)
}

func startSignedSyncEnv(t *testing.T, fake *llm.Fake) (*Server, *rawSyncSession, *signedSyncTool) {
	t.Helper()
	c := startStepCenter(t)
	sess := &rawSyncSession{}
	srv, url := stepEndpoint(t, "session",
		spv2.Method{Name: "step_open", Shape: spv2.ShapeCall},
		spv2.Method{Name: "step_commit", Shape: spv2.ShapeCall},
		spv2.Method{Name: "lease_charge", Shape: spv2.ShapeCall},
		spv2.Method{Name: "work_get", Shape: spv2.ShapeCall},
		spv2.Method{Name: "report_result", Shape: spv2.ShapeCall},
	)
	srv.Handle("step_open", func(_ context.Context, call *spv2.Call) error {
		var req protocol.StepOpenRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		return call.Reply(stepReasonOpen())
	})
	srv.Handle("step_commit", func(_ context.Context, call *spv2.Call) error {
		var req protocol.StepCommitRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		sess.mu.Lock()
		sess.commits = append(sess.commits, req)
		sess.mu.Unlock()
		resp := protocol.StepCommitResponse{}
		if req.Outcome.Calls != nil {
			for i := range req.Outcome.Calls.ToolCalls {
				resp.Calls = append(resp.Calls, protocol.CallCommitItem{
					Index: i, CallID: fmt.Sprintf("call-%d", i+1), State: "new",
				})
			}
		}
		return call.Reply(resp)
	})
	srv.Handle("lease_charge", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"remaining": spv2.Remaining{ToolCalls: 49}, "call_id": call.Frame.CallID})
	})
	// 这些模型回执不含 token 统计。派发前通过 work_get 读取工具余额。
	srv.Handle("work_get", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{
			"work":      spv2.Work{ID: call.Frame.Work},
			"remaining": spv2.Remaining{ToolCalls: 49},
		})
	})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		var req protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		sess.mu.Lock()
		sess.reports = append(sess.reports, syncWireReport{
			Method: call.Frame.Method,
			FromID: call.Frame.From.ID,
			ToID:   call.Frame.To.ID,
			Work:   call.Frame.Work,
			CallID: call.Frame.CallID,
			Body:   append([]byte(nil), call.Frame.Body...),
		})
		n := len(sess.reports)
		sess.mu.Unlock()
		return call.Reply(map[string]any{
			"status": "recorded", "item_id": "rmsg", "seq": int64(100 + n), "ledgered": true,
		})
	})
	c.register(t, "session", url, srv.Card().Methods)

	tool := &signedSyncTool{}
	tsrv, turl := stepEndpoint(t, "files", spv2.Method{
		Name: "save", Shape: spv2.ShapeCall, Tool: true,
		Input: map[string]any{"type": "object", "description": "{path, content}"},
	})
	tsrv.Handle("save", func(_ context.Context, call *spv2.Call) error {
		tool.mu.Lock()
		errMsg, large := tool.errMsg, tool.large
		tool.mu.Unlock()
		if errMsg != "" {
			return call.ReplyError(spv2.CodeInternal, errMsg, false, nil)
		}
		return call.Reply(signedToolReply{
			OK: true, Path: "a.txt", ZLast: "末项", Bin: []byte{0, 1, 2, 0xff}, Large: large,
		})
	})
	c.register(t, "files", turl, tsrv.Card().Methods)

	s := New(strictTestConfig(t, Config{
		Name: "reasoner", Listen: "127.0.0.1:0", Center: c.url,
		HeartbeatInterval: 100 * time.Millisecond, Session: "session",
		LLM: fake, SecretFile: "-", Reflect: false,
	}), log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	return s, sess, tool
}

func reportingPublicKey(t *testing.T, s *Server) []byte {
	t.Helper()
	encoded := s.PublicKey()
	if encoded == "" {
		t.Fatal("reasoner 公钥为空")
	}
	pub, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(pub) != 32 {
		t.Fatalf("reasoner 公钥格式错误: len=%d err=%v", len(pub), err)
	}
	return pub
}

func decodeSignedSyncReport(t *testing.T, rep syncWireReport) protocol.AsyncResultPayload {
	t.Helper()
	var payload protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(rep.Body, &payload); err != nil {
		t.Fatalf("线上补报无法解码: %v", err)
	}
	return payload
}

func syncWireRawFields(rep syncWireReport, payload protocol.AsyncResultPayload) reportsig.RawFields {
	return reportsig.RawFields{
		Work:          rep.Work,
		CallID:        rep.CallID,
		SourceService: rep.FromID,
		ReportID:      payload.ReportID,
		ReportSeq:     int64(payload.ReportSeq),
		RemoteItemID:  payload.ItemID,
		RawPhase:      payload.Phase,
		Final:         payload.Final,
		Text:          payload.Text,
		Data:          payload.Data,
	}
}

func wireEnvelope(payload protocol.AsyncResultPayload) reportsig.Envelope {
	return reportsig.Envelope{SigAlg: payload.SigAlg, SignerKeyFP: payload.SignerKeyFP, Sig: payload.Sig}
}

// TestSyncTerminalReportSignedAsWorkAgentMatchesWire 覆盖 B11/B13：
// 同步终态发往 session，角色固定 work_agent；原始字段只从线上帧与载荷重建后验签通过；错角色、签后改字段、错 work 均验签失败。
func TestSyncTerminalReportSignedAsWorkAgentMatchesWire(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{
		Role:      "assistant",
		ToolCalls: []llm.ToolCall{stepToolCall("files__save", `{"path":"a.txt","content":"x"}`)},
	}}}
	s, sess, _ := startSignedSyncEnv(t, fake)
	out, err := runStep(t, s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	reports := sess.snapshotReports()
	if len(reports) != 1 {
		t.Fatalf("同步终态应只发一条补报，实际 %d", len(reports))
	}
	rep := reports[0]
	if rep.Method != "report_result" || rep.FromID != "reasoner" || rep.ToID != "session" ||
		rep.Work != "w-step" || rep.CallID != "call-1" {
		t.Fatalf("补报帧头与同步终态不一致: %+v", rep)
	}
	payload := decodeSignedSyncReport(t, rep)
	if payload.ReportID == "" || payload.ReportSeq != 1 || !payload.Final ||
		payload.ItemID != "call-1" || payload.Phase != "done" {
		t.Fatalf("终态补报字段不符: %+v", payload)
	}
	if !strings.Contains(payload.Text, "a.txt") {
		t.Fatalf("补报正文不符: %q", payload.Text)
	}
	wantData, err := protocol.EncodePayload(signedToolReply{OK: true, Path: "a.txt", ZLast: "末项", Bin: []byte{0, 1, 2, 0xff}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload.Data, wantData) {
		t.Fatalf("补报 Data 不是工具原始响应字节: got %x want %x", payload.Data, wantData)
	}
	pub := reportingPublicKey(t, s)
	fp, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	if payload.SigAlg != reportsig.AlgEd25519 || payload.SignerKeyFP != fp || len(payload.Sig) != ed25519.SignatureSize {
		t.Fatalf("签名字段形状不符: alg=%q fp=%q siglen=%d wantFp=%q", payload.SigAlg, payload.SignerKeyFP, len(payload.Sig), fp)
	}
	env := wireEnvelope(payload)
	rawWire := syncWireRawFields(rep, payload)
	if err := reportsig.Verify(pub, rawWire, reportsig.RoleWorkAgent, env); err != nil {
		t.Fatalf("按线上帧与载荷重建原始字段后以 work_agent 角色验签失败: %v", err)
	}
	if err := reportsig.Verify(pub, rawWire, reportsig.RoleOwnerTool, env); err == nil {
		t.Fatal("同步终态补报不得以 owner_tool 角色验签通过")
	}
	mutations := []struct {
		name   string
		mutate func(*reportsig.RawFields)
	}{
		{"work", func(r *reportsig.RawFields) { r.Work = "w-other" }},
		{"call_id", func(r *reportsig.RawFields) { r.CallID = "call-other" }},
		{"source_service", func(r *reportsig.RawFields) { r.SourceService = "other" }},
		{"report_id", func(r *reportsig.RawFields) { r.ReportID += "-changed" }},
		{"report_seq", func(r *reportsig.RawFields) { r.ReportSeq = 2 }},
		{"remote_item_id", func(r *reportsig.RawFields) { r.RemoteItemID = "call-other" }},
		{"raw_phase", func(r *reportsig.RawFields) { r.RawPhase = "failed" }},
		{"final", func(r *reportsig.RawFields) { r.Final = false }},
		{"text", func(r *reportsig.RawFields) { r.Text += "改" }},
		{"data", func(r *reportsig.RawFields) { r.Data = []byte{0x81, 0xa1, 'x', 0x01} }},
	}
	for _, tc := range mutations {
		mutated := rawWire
		mutated.Data = append([]byte(nil), rawWire.Data...)
		tc.mutate(&mutated)
		if err := reportsig.Verify(pub, mutated, reportsig.RoleWorkAgent, env); err == nil {
			t.Fatalf("签后改动 %s 仍验签通过", tc.name)
		}
	}

	// 固定字节：线上 Body 必须就是最终已签载荷的单次编码，且各字段原样出现在线上。
	reencoded, err := protocol.EncodePayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rep.Body, reencoded) {
		t.Fatal("线上字节不是最终已签载荷的单次固定编码")
	}
	var wireFields map[string]msgpack.RawMessage
	if err := msgpack.Unmarshal(rep.Body, &wireFields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"item_id", "phase", "text", "data", "final", "report_id", "report_seq", "sig_alg", "signer_key_fp", "sig"} {
		if _, ok := wireFields[key]; !ok {
			t.Fatalf("线上载荷缺字段 %q", key)
		}
	}
	if !bytes.Equal(wireFields["data"], wantData) {
		t.Fatal("线上 data 原始字节与工具响应不一致")
	}
	var wireSig []byte
	if err := msgpack.Unmarshal(wireFields["sig"], &wireSig); err != nil || !bytes.Equal(wireSig, payload.Sig) {
		t.Fatalf("线上 sig 与解码签名不一致: err=%v", err)
	}
	var wireAlg, wireFP string
	if err := msgpack.Unmarshal(wireFields["sig_alg"], &wireAlg); err != nil || wireAlg != reportsig.AlgEd25519 {
		t.Fatalf("线上 sig_alg 不符: %q err=%v", wireAlg, err)
	}
	if err := msgpack.Unmarshal(wireFields["signer_key_fp"], &wireFP); err != nil || wireFP != fp {
		t.Fatalf("线上 signer_key_fp 不符: %q err=%v", wireFP, err)
	}
	var wireSeq int64
	if err := msgpack.Unmarshal(wireFields["report_seq"], &wireSeq); err != nil || wireSeq != 1 {
		t.Fatalf("线上 report_seq 不符: %d err=%v", wireSeq, err)
	}
	var wireFinal bool
	if err := msgpack.Unmarshal(wireFields["final"], &wireFinal); err != nil || !wireFinal {
		t.Fatalf("线上 final 不符: %v err=%v", wireFinal, err)
	}
	assertNoStepState(t, s)
}

// TestSyncTerminalReportFailedPhaseSignedAsWorkAgent 失败终态同样真实签发（work_agent / seq=1 / final=true），raw_phase 为原样 failed。
func TestSyncTerminalReportFailedPhaseSignedAsWorkAgent(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{
		Role:      "assistant",
		ToolCalls: []llm.ToolCall{stepToolCall("files__save", `{"path":"a.txt"}`)},
	}}}
	s, sess, tool := startSignedSyncEnv(t, fake)
	tool.setError("磁盘满了")
	out, err := runStep(t, s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	reports := sess.snapshotReports()
	if len(reports) != 1 {
		t.Fatalf("失败终态也应只发一条补报，实际 %d", len(reports))
	}
	rep := reports[0]
	if rep.FromID != "reasoner" || rep.ToID != "session" || rep.Work != "w-step" || rep.CallID != "call-1" {
		t.Fatalf("失败补报帧头不符: %+v", rep)
	}
	payload := decodeSignedSyncReport(t, rep)
	if payload.Phase != "failed" || !payload.Final || payload.ReportSeq != 1 || payload.ReportID == "" ||
		payload.ItemID != "call-1" || !strings.Contains(payload.Text, "磁盘满了") {
		t.Fatalf("失败终态补报字段不符: %+v", payload)
	}
	pub := reportingPublicKey(t, s)
	env := wireEnvelope(payload)
	rawWire := syncWireRawFields(rep, payload)
	if err := reportsig.Verify(pub, rawWire, reportsig.RoleWorkAgent, env); err != nil {
		t.Fatalf("失败终态补报应按 work_agent 真实签名: %v", err)
	}
	if err := reportsig.Verify(pub, rawWire, reportsig.RoleOwnerTool, env); err == nil {
		t.Fatal("失败终态补报不得以 owner_tool 角色验签通过")
	}
}

// TestSyncTerminalReportSignsFullTextBeforeClamping 签署前不截断正文：超过 8000 rune 的原文全文都在签名覆盖内，只改尾字符也验签失败。
func TestSyncTerminalReportSignsFullTextBeforeClamping(t *testing.T) {
	large := strings.Repeat("甲", 9000)
	fake := &llm.Fake{Replies: []llm.Message{{
		Role:      "assistant",
		ToolCalls: []llm.ToolCall{stepToolCall("files__save", `{"path":"a.txt"}`)},
	}}}
	s, sess, tool := startSignedSyncEnv(t, fake)
	tool.setLarge(large)
	out, err := runStep(t, s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	reports := sess.snapshotReports()
	if len(reports) != 1 {
		t.Fatalf("应只发一条补报，实际 %d", len(reports))
	}
	rep := reports[0]
	payload := decodeSignedSyncReport(t, rep)
	if len([]rune(payload.Text)) <= 8000 {
		t.Fatalf("同步终态补报正文不应先被截断: runes=%d", len([]rune(payload.Text)))
	}
	if !strings.Contains(payload.Text, large) {
		t.Fatalf("补报正文未包含工具响应原文全文（len=%d）", len([]rune(payload.Text)))
	}
	pub := reportingPublicKey(t, s)
	env := wireEnvelope(payload)
	rawWire := syncWireRawFields(rep, payload)
	if err := reportsig.Verify(pub, rawWire, reportsig.RoleWorkAgent, env); err != nil {
		t.Fatalf("长正文终态补报应验签通过: %v", err)
	}
	tampered := rawWire
	runes := []rune(tampered.Text)
	runes[len(runes)-1] = '乙'
	tampered.Text = string(runes)
	if err := reportsig.Verify(pub, tampered, reportsig.RoleWorkAgent, env); err == nil {
		t.Fatal("只改第 8000 rune 之后的尾字符也必须验签失败")
	}
}

// TestSyncTerminalReportsPerCallSignedWithMatchingIDs 同一触发多个同步调用：每条补报各自以匹配的 call_id 签发、report_id 互不相同，借用另一调用的 call_id 验签失败。
func TestSyncTerminalReportsPerCallSignedWithMatchingIDs(t *testing.T) {
	fake := &llm.Fake{Replies: []llm.Message{{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{
			stepToolCall("files__save", `{"path":"a.txt","content":"one"}`),
			stepToolCall("files__save", `{"path":"b.txt","content":"two"}`),
		},
	}}}
	s, sess, _ := startSignedSyncEnv(t, fake)
	out, err := runStep(t, s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	reports := sess.snapshotReports()
	if len(reports) != 2 {
		t.Fatalf("两个同步调用应各发一条补报，实际 %d", len(reports))
	}
	pub := reportingPublicKey(t, s)
	byCall := map[string]protocol.AsyncResultPayload{}
	reportIDs := map[string]bool{}
	for _, rep := range reports {
		if rep.FromID != "reasoner" || rep.ToID != "session" || rep.Work != "w-step" {
			t.Fatalf("补报帧头不符: %+v", rep)
		}
		payload := decodeSignedSyncReport(t, rep)
		if payload.ItemID != rep.CallID || payload.ReportSeq != 1 || !payload.Final || payload.ReportID == "" {
			t.Fatalf("补报字段与调用不对齐: frame.call=%q payload=%+v", rep.CallID, payload)
		}
		if reportIDs[payload.ReportID] {
			t.Fatalf("不同调用复用 report_id: %q", payload.ReportID)
		}
		reportIDs[payload.ReportID] = true
		if _, dup := byCall[rep.CallID]; dup {
			t.Fatalf("同一调用发出两条补报: %q", rep.CallID)
		}
		envelope := wireEnvelope(payload)
		raw := syncWireRawFields(rep, payload)
		if err := reportsig.Verify(pub, raw, reportsig.RoleWorkAgent, envelope); err != nil {
			t.Fatalf("调用 %q 的补报验签失败: %v", rep.CallID, err)
		}
		byCall[rep.CallID] = payload
	}
	for _, callID := range []string{"call-1", "call-2"} {
		if _, ok := byCall[callID]; !ok {
			t.Fatalf("缺少调用 %q 的补报: %v", callID, byCall)
		}
	}
	for _, rep := range reports {
		if rep.CallID != "call-1" {
			continue
		}
		payload := byCall["call-1"]
		raw := syncWireRawFields(rep, payload)
		raw.CallID = "call-2"
		if err := reportsig.Verify(pub, raw, reportsig.RoleWorkAgent, wireEnvelope(payload)); err == nil {
			t.Fatal("借用另一调用的 call_id 仍验签通过")
		}
	}
}

// TestStepReportSyncSigningFailureDoesNotEmitUnsignedReport 密钥不可用导致签发失败时不发送任何未签名/半成品补报，如实记日志。
func TestStepReportSyncSigningFailureDoesNotEmitUnsignedReport(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "broken.key")
	if err := os.WriteFile(keyPath, []byte("not-a-valid-seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s := New(Config{
		Name: "reasoner", Listen: "127.0.0.1:0", Center: "ws://127.0.0.1:1/spv2",
		Session: "session", KeyFile: keyPath, AuthMode: "strict", SecretFile: "-",
	}, log.New(&logs, "", 0))
	s.stepReportSync(context.Background(), "w-step", nil,
		stepCallPlan{call: llm.ToolCall{ID: "tc", Type: "function", Function: llm.FunctionCall{Name: "files__save"}}},
		"call-1", "done", "正文", msgpack.RawMessage{0x80}, nil)
	logText := logs.String()
	if !strings.Contains(logText, "同步调用补报签发失败") {
		t.Fatalf("签发失败没有如实记日志: %q", logText)
	}
	if strings.Contains(logText, "同步调用补报失败") {
		t.Fatalf("签发失败后仍尝试发送补报: %q", logText)
	}
}

func TestSealSyncTerminalReportRequiresTerminalFactsAndSigner(t *testing.T) {
	payload := protocol.AsyncResultPayload{
		ItemID: "call-1", Phase: "done", Text: "正文", Final: false,
		ReportID: "r-1", ReportSeq: 1,
	}
	wire, err := sealSyncTerminalReport("w-step", "call-1", "reasoner", payload, func(reportsig.RawFields) (reportsig.Envelope, error) {
		t.Fatal("不完整终态不应进入签名")
		return reportsig.Envelope{}, nil
	})
	if err == nil || wire != nil {
		t.Fatalf("final=false 必须拒签且不返回字节: wire=%x err=%v", wire, err)
	}
	payload.Final = true
	payload.ReportSeq = 0
	wire, err = sealSyncTerminalReport("w-step", "call-1", "reasoner", payload, nil)
	if err == nil || wire != nil {
		t.Fatalf("缺签名器必须失败且不返回字节: wire=%x err=%v", wire, err)
	}
}
