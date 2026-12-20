package session

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func admSignResult(t *testing.T, work, callID, source, role string, p protocol.AsyncResultPayload) protocol.AsyncResultPayload {
	t.Helper()
	raw := reportsig.RawFields{
		Work: work, CallID: callID, SourceService: source, ReportID: p.ReportID,
		ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID, RawPhase: p.Phase,
		Final: p.Final, Text: p.Text, Data: append([]byte(nil), p.Data...),
	}
	env, err := reportsig.Sign(raw, role, testSeed(source))
	if err != nil {
		pub := ed25519.NewKeyFromSeed(testSeed(source)).Public().(ed25519.PublicKey)
		fp, ferr := reportsig.KeyFingerprint(pub)
		if ferr != nil {
			t.Fatal(ferr)
		}
		p.SigAlg, p.SignerKeyFP, p.Sig = reportsig.AlgEd25519, fp, make([]byte, ed25519.SignatureSize)
		return p
	}
	p.SigAlg, p.SignerKeyFP, p.Sig = env.SigAlg, env.SignerKeyFP, append([]byte(nil), env.Sig...)
	return p
}

func admSignStore(t *testing.T, p protocol.StorePayload, source, role string) protocol.StorePayload {
	t.Helper()
	r := p.Report
	raw := reportsig.RawFields{
		Work: p.Work, CallID: r.CallID, SourceService: r.SourceService, ReportID: r.ReportID,
		ReportSeq: r.ReportSeq, RemoteItemID: r.RemoteItemID, RawPhase: r.Phase,
		Final: r.Final, Text: p.Content, Data: append([]byte(nil), r.Data...),
	}
	env, err := reportsig.Sign(raw, role, testSeed(source))
	if err != nil {
		t.Fatalf("签 store+Report: %v", err)
	}
	p.ReportSig = &protocol.ReportSignature{
		SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: append([]byte(nil), env.Sig...),
	}
	return p
}

func admFingerprint(name string) string {
	pub := ed25519.NewKeyFromSeed(testSeed(name)).Public().(ed25519.PublicKey)
	fp, _ := reportsig.KeyFingerprint(pub)
	return fp
}

func admSendResult(t *testing.T, env *t9Env, conn *spv2.Client, fx t9Fixture, source, role string, p protocol.AsyncResultPayload) (reportResultReceipt, error) {
	t.Helper()
	p = admSignResult(t, fx.work, fx.call, source, role, p)
	raw, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef(source), p))
	if err != nil {
		return reportResultReceipt{}, err
	}
	var out reportResultReceipt
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatalf("解码 report_result 回执: %v", err)
	}
	return out, nil
}

func admSendStore(t *testing.T, conn *spv2.Client, fx t9Fixture, source, role string, p protocol.StorePayload) (protocol.StoreResult, error) {
	t.Helper()
	p = admSignStore(t, p, source, role)
	raw, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef(source), p))
	if err != nil {
		return protocol.StoreResult{}, err
	}
	var out protocol.StoreResult
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatalf("解码 store 回执: %v", err)
	}
	return out, nil
}

func admExpectReject(t *testing.T, err error, code, reason string, retryable *bool) bool {
	t.Helper()
	if err == nil {
		t.Errorf("期望拒绝 code=%q reason=%q，实际成功", code, reason)
		return false
	}
	var se *spv2.Error
	if !errors.As(err, &se) {
		t.Errorf("期望 *spv2.Error，实际 %T: %v", err, err)
		return false
	}
	ok := true
	if code != "" && se.Code != code {
		t.Errorf("外层 code=%q，期望 %q (message=%q details=%v)", se.Code, code, se.Message, se.Details)
		ok = false
	}
	gotReason := ""
	if se.Details != nil {
		gotReason, _ = se.Details["reason"].(string)
	}
	if reason != "" && gotReason != reason {
		t.Errorf("reason=%q，期望 %q (code=%q message=%q details=%v)", gotReason, reason, se.Code, se.Message, se.Details)
		ok = false
	}
	if retryable != nil && se.Retryable != *retryable {
		t.Errorf("Retryable=%v，期望 %v (reason=%q)", se.Retryable, *retryable, reason)
		ok = false
	}
	return ok
}

func admBool(v bool) *bool { return &v }

func TestAdmissionA09SignedReportResultAccepted(t *testing.T) {
	t.Run("owner_tool", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a09-owner", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := protocol.AsyncResultPayload{
			ItemID: "owner-item-1", Phase: "done", Text: "签名的终态正文", Final: true,
			ReportID: "r-a09-owner", ReportSeq: 1,
			Data: []byte{0x81, 0xa1, 'k', 0x01},
		}
		signed := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
		res, err := admSendResult(t, env, conn, fx, "shell", reportsig.RoleOwnerTool, p)
		if err != nil {
			t.Fatalf("strict 有效签名 report_result 应入账: %v", err)
		}
		if res.Status != "recorded" || !res.Ledgered || res.ItemID == "" {
			t.Fatalf("回执应为 recorded/ledgered，实际 %+v", res)
		}
		if observe, exec, phase, resultRef := callState(t, env.st, fx.call); observe != store.CallObserveClosed ||
			exec != store.CallExecDone || phase != store.CallPhaseDone || resultRef != res.ItemID {
			t.Fatalf("calls 状态应推进终态，实际 %s/%s/%s/%s", observe, exec, phase, resultRef)
		}
		var provenance, sourceKind, rawPhase, remoteItem, rawHash, sigAlg, fp, witness string
		var sig []byte
		if err := env.st.DB().QueryRow(`SELECT provenance, source_kind, raw_phase, remote_item_id, raw_text_sha256,
			sig_alg, sig, signer_key_fp, inbound_witness_json FROM report_receipts WHERE work = ? AND report_id = ?`,
			fx.work, "r-a09-owner").Scan(&provenance, &sourceKind, &rawPhase, &remoteItem, &rawHash, &sigAlg, &sig, &fp, &witness); err != nil {
			t.Fatalf("读取已签回执列: %v", err)
		}
		if provenance != store.ProvenanceSignedVerified || sourceKind != reportsig.RoleOwnerTool || rawPhase != "done" ||
			remoteItem != "owner-item-1" || rawHash != reportsig.TextSHA256(p.Text) || sigAlg != reportsig.AlgEd25519 ||
			!bytes.Equal(sig, signed.Sig) || fp != signed.SignerKeyFP {
			t.Fatalf("已签回执列不符: prov=%q kind=%q rawPhase=%q item=%q hash=%q alg=%q sigEqual=%v fp=%q",
				provenance, sourceKind, rawPhase, remoteItem, rawHash, sigAlg, bytes.Equal(sig, signed.Sig), fp)
		}
		var w store.InboundWitness
		if err := json.Unmarshal([]byte(witness), &w); err != nil {
			t.Fatalf("见证快照不是 JSON: %v", err)
		}
		if w.AuthMode != store.InboundAuthModeStrict || !w.Authenticated || w.PeerID != "shell" || w.ClaimedID != "shell" ||
			w.Method != store.InboundMethodReportResult || w.FrameID == "" || w.WorkID != fx.work || w.CallID != fx.call {
			t.Fatalf("strict 见证字段不符: %+v", w)
		}
	})

	t.Run("work_agent_sync", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a09-agent", "reasoner", "frontend")
		if _, err := env.st.DB().Exec(`UPDATE calls SET sync = 1 WHERE id = ?`, fx.call); err != nil {
			t.Fatal(err)
		}
		conn := env.conn(t, "reasoner")
		p := protocol.AsyncResultPayload{
			ItemID: "item-agent", Phase: "done", Text: "同步 agent 补报", Final: true,
			ReportID: "r-a09-agent", ReportSeq: 1,
		}
		if _, err := admSendResult(t, env, conn, fx, "reasoner", reportsig.RoleWorkAgent, p); err != nil {
			t.Fatalf("严格同步 work_agent 有效签应入账: %v", err)
		}
		var prov, role string
		if err := env.st.DB().QueryRow(`SELECT provenance, source_kind FROM report_receipts WHERE work = ? AND report_id = ?`,
			fx.work, "r-a09-agent").Scan(&prov, &role); err != nil {
			t.Fatal(err)
		}
		if prov != store.ProvenanceSignedVerified || role != reportsig.RoleWorkAgent {
			t.Fatalf("应落 signed_verified/work_agent，实际 %q/%q", prov, role)
		}
	})
}

// 自名同步调用（例如 reasoner 走未声明工具 reasoner__echo）由 work agent 在本步内执行并补报；
// 当 calls.service 与 work.agent 同名时优先按 sync/work_agent 判角色，不能先命中 owner_tool。
// 普通同步调用由受理方工具补报的既有通道仍由 owner_tool 兜底（见 report_sync_test.go）。
func TestReportResultSelfNameSyncRoleClassification(t *testing.T) {
	t.Run("strict_self_name_sync", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-sync-self-strict", "reasoner", "frontend")
		callID := seedSyncCall(t, env.st, fx.work, "reasoner", "echo")
		sfx := fx
		sfx.call = callID
		conn := env.conn(t, "reasoner")

		before := t9TakeSnapshot(t, env.st)
		bad := protocol.AsyncResultPayload{
			ItemID: callID, Phase: "failed", Text: "错误: 工具不可用（未提供或属保留动作）: reasoner__echo",
			Final: true, ReportID: "r-self-owner-claim", ReportSeq: 1,
		}
		_, err := admSendResult(t, env, conn, sfx, "reasoner", reportsig.RoleOwnerTool, bad)
		if !admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false)) {
			t.Fatalf("自名 sync 的 owner_tool 签应被拒: %v", err)
		}
		t9RequireNoBusinessWrite(t, before, t9TakeSnapshot(t, env.st))

		good := bad
		good.ReportID = "r-self-work-agent"
		res, err := admSendResult(t, env, conn, sfx, "reasoner", reportsig.RoleWorkAgent, good)
		if err != nil {
			t.Fatalf("自名 sync 的 work_agent 补报应入账: %v", err)
		}
		if res.Status != "recorded" || !res.Ledgered || res.ItemID == "" {
			t.Fatalf("自名 sync failed 终态应 recorded/ledgered: %+v", res)
		}
		if observe, exec, phase, resultRef := callState(t, env.st, callID); observe != store.CallObserveClosed ||
			exec != store.CallExecFailed || phase != store.CallPhaseFailed || resultRef != res.ItemID {
			t.Fatalf("自名 sync failed 应关闭调用并指向结果消息，实际 (%s,%s,%s,%s)", observe, exec, phase, resultRef)
		}
		var provenance, sourceKind string
		if err := env.st.DB().QueryRow(`SELECT provenance, source_kind FROM report_receipts WHERE work = ? AND report_id = ?`,
			fx.work, good.ReportID).Scan(&provenance, &sourceKind); err != nil {
			t.Fatal(err)
		}
		if provenance != store.ProvenanceSignedVerified || sourceKind != reportsig.RoleWorkAgent {
			t.Fatalf("自名 sync 终报应为 signed_verified/work_agent，实际 %q/%q", provenance, sourceKind)
		}
	})

	t.Run("off_self_name_sync", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "adm-sync-self-off", "reasoner", "frontend")
		callID := seedSyncCall(t, env.st, fx.work, "reasoner", "echo")
		sfx := fx
		sfx.call = callID
		conn := env.conn(t, "reasoner")
		p := protocol.AsyncResultPayload{
			ItemID: callID, Phase: "failed", Text: "错误: 工具不可用（未提供或属保留动作）: reasoner__echo",
			Final: true, ReportID: "r-self-off", ReportSeq: 1,
		}
		res, err := admSendResult(t, env, conn, sfx, "reasoner", reportsig.RoleWorkAgent, p)
		if err != nil {
			t.Fatalf("off 自名 sync 补报应入账: %v", err)
		}
		if res.Status != "recorded" || !res.Ledgered {
			t.Fatalf("off 自名 sync 应 recorded/ledgered: %+v", res)
		}
		if observe, exec, phase, _ := callState(t, env.st, callID); observe != store.CallObserveClosed ||
			exec != store.CallExecFailed || phase != store.CallPhaseFailed {
			t.Fatalf("off 自名 sync failed 应关闭调用，实际 (%s,%s,%s)", observe, exec, phase)
		}
		var provenance, sourceKind string
		if err := env.st.DB().QueryRow(`SELECT provenance, source_kind FROM report_receipts WHERE work = ? AND report_id = ?`,
			fx.work, p.ReportID).Scan(&provenance, &sourceKind); err != nil {
			t.Fatal(err)
		}
		if provenance != store.ProvenanceUnsignedSelfReport || sourceKind != reportsig.RoleWorkAgent {
			t.Fatalf("off 自名 sync 应落 unsigned_self_report/work_agent，实际 %q/%q", provenance, sourceKind)
		}
	})

	t.Run("sync_unrelated_caller_denied", func(t *testing.T) {
		for _, mode := range []string{t9ModeStrict, t9ModeOff} {
			t.Run(mode, func(t *testing.T) {
				env, fx := t9Fresh(t, mode, "adm-sync-unrelated-"+mode, "reasoner", "frontend")
				callID := seedSyncCall(t, env.st, fx.work, "reasoner", "echo")
				sfx := fx
				sfx.call = callID
				conn := env.conn(t, "shell")
				p := protocol.AsyncResultPayload{
					ItemID: callID, Phase: "failed", Text: "错误: 工具不可用", Final: true, ReportID: "r-unrelated", ReportSeq: 1,
				}
				before := t9TakeSnapshot(t, env.st)
				_, err := admSendResult(t, env, conn, sfx, "shell", reportsig.RoleOwnerTool, p)
				if !admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSourceUnauthorized, admBool(false)) {
					t.Fatalf("既非该 work 的 agent 也非受理服务的调用方不得补报 sync 调用: %v", err)
				}
				t9RequireNoBusinessWrite(t, before, t9TakeSnapshot(t, env.st))
			})
		}
	})
}

func TestAdmissionA10SignedStoreReportAccepted(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-a10", "shell", "frontend")
	conn := env.conn(t, "shell")
	p := t9CanonicalStoreReport(fx, "r-a10", "已签 store 正文")
	p = admSignStore(t, p, "shell", reportsig.RoleOwnerTool)
	res, err := admSendStore(t, conn, fx, "shell", reportsig.RoleOwnerTool, p)
	if err != nil {
		t.Fatalf("strict 有效签名 store+Report 应入账: %v", err)
	}
	if res.ItemID == "" || res.Deduped {
		t.Fatalf("首次 store+Report 应新入账，实际 %+v", res)
	}
	t9RequireCanonicalStoreReport(t, env, fx, "r-a10", p.Content)
	t9RequireReportRow(t, env, fx.work, "r-a10", store.ProvenanceSignedVerified)
	var sig []byte
	var fp, alg string
	if err := env.st.DB().QueryRow(`SELECT sig, signer_key_fp, sig_alg FROM report_receipts WHERE work = ? AND report_id = ?`,
		fx.work, "r-a10").Scan(&sig, &fp, &alg); err != nil {
		t.Fatal(err)
	}
	if len(sig) != ed25519.SignatureSize || fp != p.ReportSig.SignerKeyFP || alg != reportsig.AlgEd25519 {
		t.Fatalf("已签列不符 len=%d fp=%q alg=%q", len(sig), fp, alg)
	}
}

func TestAdmissionA01NoStampBothEntries(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-a01", "shell", "frontend")
	rr := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "x", Final: true, ReportID: "r-a01", ReportSeq: 1}
	rr = admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, rr)
	rrCall := &spv2.Call{Frame: t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), rr)}
	before := t9TakeSnapshot(t, env.st)
	_, err := env.srv.reportResult(context.Background(), rrCall)
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonInboundStampMissing, admBool(false))
	st := t9CanonicalStoreReport(fx, "r-a01-st", "x")
	st = admSignStore(t, st, "shell", reportsig.RoleOwnerTool)
	stCall := &spv2.Call{Frame: t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), st)}
	_, _, err = env.srv.prepareStoreCall(context.Background(), stCall)
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonInboundStampMissing, admBool(false))
	after := t9TakeSnapshot(t, env.st)
	t9RequireNoBusinessWrite(t, before, after)
}

func TestAdmissionA06MissingAndMalformed(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-a06", "shell", "frontend")
	conn := env.conn(t, "shell")
	rr := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "x", Final: true, ReportID: "r-a06", ReportSeq: 1}
	st := t9CanonicalStoreReport(fx, "r-a06-st", "x")
	before := t9TakeSnapshot(t, env.st)
	_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), rr))
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureMissing, admBool(false))
	_, err = t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), st))
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureMissing, admBool(false))

	malformed := []protocol.AsyncResultPayload{}
	p1 := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, rr)
	p1.SigAlg = "rsa"
	malformed = append(malformed, p1)
	p2 := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, rr)
	p2.Sig = p2.Sig[:63]
	malformed = append(malformed, p2)
	p3 := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, rr)
	p3.SignerKeyFP = strings.ToUpper(p3.SignerKeyFP)
	malformed = append(malformed, p3)
	p4 := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, rr)
	p4.SigAlg = ""
	malformed = append(malformed, p4)
	for i, p := range malformed {
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if !admExpectReject(t, err, spv2.CodeInvalidArgument, reportReasonSignatureMalformed, admBool(false)) {
			t.Logf("malformed case %d", i)
		}
	}
	stBad := admSignStore(t, st, "shell", reportsig.RoleOwnerTool)
	stBad.ReportSig.Sig = stBad.ReportSig.Sig[:10]
	_, err = t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), stBad))
	admExpectReject(t, err, spv2.CodeInvalidArgument, reportReasonSignatureMalformed, admBool(false))
	after := t9TakeSnapshot(t, env.st)
	t9RequireNoBusinessWrite(t, before, after)
}

func TestAdmissionA02D03BadSignatureByteFlip(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-a02", "shell", "frontend")
	conn := env.conn(t, "shell")
	p := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "合法正文", Final: true, ReportID: "r-a02", ReportSeq: 1}
	p = admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
	p.Sig[0] ^= 1
	before := t9TakeSnapshot(t, env.st)
	_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
	st := t9CanonicalStoreReport(fx, "r-a02-st", "合法正文")
	st = admSignStore(t, st, "shell", reportsig.RoleOwnerTool)
	st.ReportSig.Sig[10] ^= 1
	_, err = t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), st))
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
	after := t9TakeSnapshot(t, env.st)
	t9RequireNoBusinessWrite(t, before, after)
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != 0 {
		t.Fatalf("指纹匹配但签名坏不得写 unknown 审计，实际 %d", n)
	}
}

func TestAdmissionA04StoreCrossServiceImpersonationSigned(t *testing.T) {
	t.Run("non_sync_reasoner", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a04a", "reasoner", "frontend")
		conn := env.conn(t, "reasoner")
		p := t9CanonicalStoreReport(fx, "r-a04a", "代报")
		p.Report.SourceService = "shell"
		raw := reportsig.RawFields{
			Work: fx.work, CallID: fx.call, SourceService: "shell", ReportID: "r-a04a", ReportSeq: 1,
			RemoteItemID: "item-1", RawPhase: "done", Final: true, Text: p.Content,
		}
		envlp, err := reportsig.Sign(raw, reportsig.RoleOwnerTool, testSeed("reasoner"))
		if err != nil {
			t.Fatal(err)
		}
		p.ReportSig = &protocol.ReportSignature{SigAlg: envlp.SigAlg, SignerKeyFP: envlp.SignerKeyFP, Sig: envlp.Sig}
		before := t9TakeSnapshot(t, env.st)
		_, err = t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("reasoner"), p))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSourceUnauthorized, admBool(false))
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("sync_work_agent_cannot_claim_shell", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a04b", "reasoner", "frontend")
		if _, err := env.st.DB().Exec(`UPDATE calls SET sync = 1 WHERE id = ?`, fx.call); err != nil {
			t.Fatal(err)
		}
		conn := env.conn(t, "reasoner")
		p := t9CanonicalStoreReport(fx, "r-a04b", "代报")
		raw := reportsig.RawFields{
			Work: fx.work, CallID: fx.call, SourceService: "shell", ReportID: "r-a04b", ReportSeq: 1,
			RemoteItemID: "item-1", RawPhase: "done", Final: true, Text: p.Content,
		}
		envlp, err := reportsig.Sign(raw, reportsig.RoleOwnerTool, testSeed("reasoner"))
		if err != nil {
			t.Fatal(err)
		}
		p.ReportSig = &protocol.ReportSignature{SigAlg: envlp.SigAlg, SignerKeyFP: envlp.SignerKeyFP, Sig: envlp.Sig}
		before := t9TakeSnapshot(t, env.st)
		_, err = t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("reasoner"), p))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSourceUnauthorized, admBool(false))
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
}

func TestAdmissionA13OffSignedEnvelopeStillUnsigned(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeOff, "adm-a13", "shell", "frontend")
	conn := env.conn(t, "shell")
	rr := protocol.AsyncResultPayload{ItemID: " off-item ", Phase: " DONE ", Text: "带签的低档", Final: true, ReportID: "r-a13", ReportSeq: 1}
	rr = admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, rr)
	if _, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), rr)); err != nil {
		t.Fatalf("off 带完整信封仍应受理低档: %v", err)
	}
	st := t9CanonicalStoreReport(fx, "r-a13-st", "带签低档 store")
	st.Report.ReportSeq = 2
	st = admSignStore(t, st, "shell", reportsig.RoleOwnerTool)
	if _, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), st)); err != nil {
		t.Fatalf("off store+Report 带信封仍应受理低档: %v", err)
	}
	for _, rid := range []string{"r-a13", "r-a13-st"} {
		var prov, role, rawPhase, remote, rawHash, alg, fp, witness string
		var sig []byte
		if err := env.st.DB().QueryRow(`SELECT provenance, source_kind, raw_phase, remote_item_id, raw_text_sha256,
			sig_alg, sig, signer_key_fp, inbound_witness_json FROM report_receipts WHERE work = ? AND report_id = ?`,
			fx.work, rid).Scan(&prov, &role, &rawPhase, &remote, &rawHash, &alg, &sig, &fp, &witness); err != nil {
			t.Fatalf("读 off 回执 %s: %v", rid, err)
		}
		if prov != store.ProvenanceUnsignedSelfReport || role != reportsig.RoleOwnerTool || rawPhase == "" || remote == "" ||
			rawHash == "" || alg != "" || len(sig) != 0 || fp != "" {
			t.Fatalf("off %s 必须永久低档且签名字段清空: prov=%q role=%q raw=%q remote=%q hash=%q alg=%q siglen=%d fp=%q",
				rid, prov, role, rawPhase, remote, rawHash, alg, len(sig), fp)
		}
		var w store.InboundWitness
		if err := json.Unmarshal([]byte(witness), &w); err != nil {
			t.Fatal(err)
		}
		if w.AuthMode != store.InboundAuthModeOff || w.Authenticated || w.PeerID != "" || w.ClaimedID != "shell" {
			t.Fatalf("off %s 见证不符: %+v", rid, w)
		}
	}
	if got := t9StringColumn(t, env, `SELECT raw_phase FROM report_receipts WHERE report_id = 'r-a13'`); len(got) != 1 || got[0] != " DONE " {
		t.Fatalf("off raw_phase 应保留原值，实际 %v", got)
	}
}

func TestAdmissionA15OrdinaryStoreMsgPackOnly(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-a15-ord", "shell", "frontend")
	conn := env.conn(t, "shell")
	p := protocol.StorePayload{
		ConversationID: fx.conv, Work: fx.work, Role: "user", Kind: "user", Content: "普通 store", ClientItemID: "adm:ordinary",
	}
	body := t9Encode(t, p)
	f := t9NewFrame(t, fx.work, "", "store", spv2.ServiceRef("shell"), body, func(f *spv2.Frame) { f.ContentType = spv2.ContentTypeJSON })
	before := t9TakeSnapshot(t, env.st)
	_, err := t9Send(t, conn, f)
	admExpectReject(t, err, spv2.CodeInvalidArgument, reportReasonUnsupportedContentType, admBool(false))
	after := t9TakeSnapshot(t, env.st)
	t9RequireNoBusinessWrite(t, before, after)
	okFrame := t9NewFrame(t, fx.work, "", "store", spv2.ServiceRef("shell"), body, nil)
	if _, err := t9Send(t, conn, okFrame); err != nil {
		t.Fatalf("普通 store 的合法 MsgPack 路径应保持不变: %v", err)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
		t.Fatalf("普通 store 不得写补报回执，实际 %d", n)
	}
	badSig := p
	badSig.ClientItemID = "adm:ordinary-sig"
	badSig.ReportSig = &protocol.ReportSignature{}
	_, err = t9Send(t, conn, t9NewFrame(t, fx.work, "", "store", spv2.ServiceRef("shell"), t9Encode(t, badSig), nil))
	admExpectReject(t, err, spv2.CodeInvalidArgument, reportReasonSignatureMalformed, admBool(false))
}

func TestAdmissionD01KeyChangedUnknownAuditAndR2(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-d01", "shell", "frontend")
	conn := env.conn(t, "shell")
	p := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "旧钥签", Final: true, ReportID: "r-d01", ReportSeq: 1}
	raw := reportsig.RawFields{Work: fx.work, CallID: fx.call, SourceService: "shell", ReportID: p.ReportID, ReportSeq: 1,
		RemoteItemID: p.ItemID, RawPhase: p.Phase, Final: true, Text: p.Text}
	envlp, err := reportsig.Sign(raw, reportsig.RoleOwnerTool, testSeed("adm-other-key"))
	if err != nil {
		t.Fatal(err)
	}
	p.SigAlg, p.SignerKeyFP, p.Sig = envlp.SigAlg, envlp.SignerKeyFP, envlp.Sig
	before := t9TakeSnapshot(t, env.st)
	_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
	if !admExpectReject(t, err, spv2.CodeUnavailable, reportReasonKeyChangedUnverifiable, admBool(true)) {
		t.Fatalf("unknown 回执不符: %v", err)
	}
	var se *spv2.Error
	if !errors.As(err, &se) || se.Details["class"] != "unknown" {
		t.Fatalf("unknown Details 应含 class=unknown，实际 %#v", se)
	}
	after := t9TakeSnapshot(t, env.st)
	for _, table := range []string{"report_admission_unknown", "report_admission_unknown_buckets"} {
		before.tables[table] = after.tables[table]
	}
	t9RequireNoBusinessWrite(t, before, after)
	var claimed, rosterFP, reason, class string
	if err := env.st.DB().QueryRow(`SELECT claimed_fp, roster_fp, reason, class FROM report_admission_unknown`).Scan(&claimed, &rosterFP, &reason, &class); err != nil {
		t.Fatal(err)
	}
	if claimed != envlp.SignerKeyFP || rosterFP != admFingerprint("shell") || reason != reportReasonKeyChangedUnverifiable || class != "unknown" {
		t.Fatalf("unknown 审计内容不符: %q/%q/%q/%q", claimed, rosterFP, reason, class)
	}
	// 同名元组重试：返回同一 unknown，不新增审计、不增桶。
	_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
	admExpectReject(t, err, spv2.CodeUnavailable, reportReasonKeyChangedUnverifiable, admBool(true))
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != 1 {
		t.Fatalf("同元组重试应仅 1 行审计，实际 %d", n)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown_buckets`); n != 1 {
		t.Fatalf("同元组重试不应新增桶，实际 %d", n)
	}
	var count int64
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("同元组重试桶计数应保持 1，实际 %d err=%v", count, err)
	}
}

func TestAdmissionD02KeyUnavailable(t *testing.T) {
	for _, tc := range []struct{ name, pub string }{{"empty", ""}, {"invalid_base64", "!!bad"}, {"wrong_length", "AAAA"}} {
		t.Run(tc.name, func(t *testing.T) {
			sc := startStubCenter(t)
			st, err := store.Open(t.TempDir() + "/memory.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			srv := New(Config{Name: "session", Listen: "127.0.0.1:0", Center: sc.URL(), Store: st, DBPath: "adm-d02.db",
				HeartbeatInterval: 200 * time.Millisecond, AuthMode: "strict", KeyFile: "-", EnrollFile: testEnrollFile(t)}, log.New(io.Discard, "", 0))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := srv.Start(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(srv.Shutdown)
			env := &t9Env{st: st, srv: srv, mode: t9ModeStrict}
			fx := t9Seed(t, env, "adm-d02-"+tc.name, "shell", "frontend")
			conn := env.conn(t, "shell")
			sc.enrollIdentity("shell", tc.pub)
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				ok := false
				for _, card := range srv.Roster() {
					if card.Name == "shell" && card.Pubkey == tc.pub {
						ok = true
					}
				}
				if ok {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			p := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "名册无钥", Final: true, ReportID: "r-d02", ReportSeq: 1}
			p = admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
			before := t9TakeSnapshot(t, st)
			_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
			admExpectReject(t, err, spv2.CodeUnavailable, reportReasonKeyUnavailable, admBool(true))
			after := t9TakeSnapshot(t, st)
			for _, table := range []string{"report_admission_unknown", "report_admission_unknown_buckets"} {
				before.tables[table] = after.tables[table]
			}
			t9RequireNoBusinessWrite(t, before, after)
			var reason, class string
			if err := st.DB().QueryRow(`SELECT reason, class FROM report_admission_unknown`).Scan(&reason, &class); err != nil {
				t.Fatal(err)
			}
			if reason != reportReasonKeyUnavailable || class != "unknown" {
				t.Fatalf("key_unavailable 审计不符: %q/%q", reason, class)
			}
		})
	}
}

func TestAdmissionA14UnexpectedSignatureReasonDistinct(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-a14", "shell", "frontend")
	conn := env.conn(t, "shell")
	p := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "缘由", Final: true, ReportID: "r-a14", ReportSeq: 1}
	_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureMissing, nil)
	badAlg := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
	badAlg.SigAlg = "ed448"
	_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), badAlg))
	admExpectReject(t, err, spv2.CodeInvalidArgument, reportReasonSignatureMalformed, nil)
	badSig := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
	badSig.Sig[5] ^= 0xff
	_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), badSig))
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, nil)
	other := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "缘由", Final: true, ReportID: "r-a14-key", ReportSeq: 1}
	raw := reportsig.RawFields{Work: fx.work, CallID: fx.call, SourceService: "shell", ReportID: other.ReportID, ReportSeq: 1,
		RemoteItemID: "i", RawPhase: "done", Final: true, Text: other.Text}
	envlp, _ := reportsig.Sign(raw, reportsig.RoleOwnerTool, testSeed("unknown-key"))
	other.SigAlg, other.SignerKeyFP, other.Sig = envlp.SigAlg, envlp.SignerKeyFP, envlp.Sig
	_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), other))
	admExpectReject(t, err, spv2.CodeUnavailable, reportReasonKeyChangedUnverifiable, nil)
}

func TestAdmissionA03SignedTamperMatrix(t *testing.T) {
	prefix := strings.Repeat("a", reportRecordMaxChars)
	orig := protocol.AsyncResultPayload{
		ItemID: "item-1", Phase: "done", Text: prefix + "TAIL-A", Final: true,
		ReportID: "r-a03", ReportSeq: 1,
		Data: []byte{0x81, 0xa1, 'k', 0x01},
	}
	cases := []struct {
		name   string
		mutate func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (work, callID string)
	}{
		{"phase", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Phase = "failed"
			return fx.work, fx.call
		}},
		{"final", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Final = false
			return fx.work, fx.call
		}},
		{"text_tail_beyond_8000", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Text = prefix + "TAIL-B"
			return fx.work, fx.call
		}},
		{"data", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Data = []byte{0x81, 0xa1, 'k', 0x02}
			return fx.work, fx.call
		}},
		{"call_id", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			return fx.work, seedV2Call(t, env.st, fx.work, "shell")
		}},
		{"work", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			other := t9Seed(t, env, fx.work+"-other", "shell", "frontend")
			return other.work, other.call
		}},
		{"report_id", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.ReportID = "r-a03-changed"
			return fx.work, fx.call
		}},
		{"report_seq", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.ReportSeq = 2
			return fx.work, fx.call
		}},
		{"remote_item_id", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.ItemID = "item-2"
			return fx.work, fx.call
		}},
		{"raw_phase_spelling", func(t *testing.T, env *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Phase = " DONE "
			return fx.work, fx.call
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, fx := t9Fresh(t, t9ModeStrict, "adm-a03-"+strings.ReplaceAll(tc.name, "_", "-"), "shell", "frontend")
			conn := env.conn(t, "shell")
			signed := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, orig)
			mutated := signed
			work, callID := tc.mutate(t, env, fx, &mutated)
			before := t9TakeSnapshot(t, env.st)
			_, err := t9Send(t, conn, t9ReportResultFrame(t, work, callID, spv2.ServiceRef("shell"), mutated))
			admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
			after := t9TakeSnapshot(t, env.st)
			t9RequireNoBusinessWrite(t, before, after)
		})
	}
	t.Run("store_content_post_sign", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a03-st-content", "shell", "frontend")
		conn := env.conn(t, "shell")
		st := t9CanonicalStoreReport(fx, "r-a03-st-content", "原正文")
		st = admSignStore(t, st, "shell", reportsig.RoleOwnerTool)
		st.Content = "签后偷改正文"
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), st))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("store_report_subfield_post_sign", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a03-st-report", "shell", "frontend")
		conn := env.conn(t, "shell")
		st := t9CanonicalStoreReport(fx, "r-a03-st-report", "原正文")
		st = admSignStore(t, st, "shell", reportsig.RoleOwnerTool)
		st.Report.RemoteItemID = "item-tampered"
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), st))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
}

func TestAdmissionA11ValidSignatureDoesNotExemptShapeAndBusiness(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-a11", "shell", "frontend")
	conn := env.conn(t, "shell")
	before := t9TakeSnapshot(t, env.st)
	resultCases := []struct {
		name   string
		mutate func(*protocol.AsyncResultPayload)
	}{
		{"missing_item", func(p *protocol.AsyncResultPayload) { p.ItemID = "" }},
		{"missing_phase", func(p *protocol.AsyncResultPayload) { p.Phase = "" }},
		{"missing_report_id", func(p *protocol.AsyncResultPayload) { p.ReportID = "" }},
		{"seq_zero", func(p *protocol.AsyncResultPayload) { p.ReportSeq = 0 }},
		{"oversized_remote", func(p *protocol.AsyncResultPayload) { p.ItemID = strings.Repeat("x", 513) }},
	}
	for i, tc := range resultCases {
		p := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "形状样本", Final: true, ReportID: fmt.Sprintf("r-a11-%d", i), ReportSeq: 1}
		tc.mutate(&p)
		signed := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if !admExpectReject(t, err, spv2.CodeInvalidArgument, "", nil) {
			t.Logf("shape case %s", tc.name)
		}
	}
	st := t9CanonicalStoreReport(fx, "r-a11-st-bad", "形状样本")
	st.Report.Phase = "done"
	st.Report.Final = false
	st = admSignStore(t, st, "shell", reportsig.RoleOwnerTool)
	_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), st))
	admExpectReject(t, err, spv2.CodeInvalidArgument, "", nil)

	unknownCall := t9CanonicalStoreReport(fx, "r-a11-unknown-call", "未知调用")
	unknownCall.Report.CallID = "call-does-not-exist"
	unknownCall = admSignStore(t, unknownCall, "shell", reportsig.RoleOwnerTool)
	_, err = t9Send(t, conn, t9StoreReportFrame(t, fx.work, "call-does-not-exist", spv2.ServiceRef("shell"), unknownCall))
	admExpectReject(t, err, spv2.CodeNotFound, "", nil)
	after := t9TakeSnapshot(t, env.st)
	t9RequireNoBusinessWrite(t, before, after)
}

func TestAdmissionA12SignedReplayAndBadRetry(t *testing.T) {
	t.Run("report_result", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a12-rr", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "重放与坏签重试", Final: true, ReportID: "r-a12", ReportSeq: 1}
		signed := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
		firstRaw, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("首次有效签应入账: %v", err)
		}
		var first reportResultReceipt
		if err := protocol.DecodeRaw(firstRaw, &first); err != nil {
			t.Fatal(err)
		}
		before := t9TakeSnapshot(t, env.st)
		againRaw, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("同签同载荷重放应成功回原回执: %v", err)
		}
		var again reportResultReceipt
		if err := protocol.DecodeRaw(againRaw, &again); err != nil {
			t.Fatal(err)
		}
		if again.Status != "duplicate" || again.ItemID != first.ItemID || again.Seq != first.Seq {
			t.Fatalf("重放应 duplicate 且指向原回执: first=%+v again=%+v", first, again)
		}
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before.withoutColumn("tasks", "updated_at"), after.withoutColumn("tasks", "updated_at"))

		bad := signed
		bad.Sig = append([]byte(nil), signed.Sig...)
		bad.Sig[0] ^= 1
		before = t9TakeSnapshot(t, env.st)
		_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), bad))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
		unsigned := signed
		unsigned.SigAlg, unsigned.SignerKeyFP, unsigned.Sig = "", "", nil
		_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), unsigned))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureMissing, admBool(false))
		after = t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("store_report", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a12-st", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9CanonicalStoreReport(fx, "r-a12-st", "重放与坏签重试")
		signed := admSignStore(t, p, "shell", reportsig.RoleOwnerTool)
		first, err := admSendStore(t, conn, fx, "shell", reportsig.RoleOwnerTool, signed)
		if err != nil || first.Deduped {
			t.Fatalf("首次有效签 store 应新入账: %+v err=%v", first, err)
		}
		before := t9TakeSnapshot(t, env.st)
		again, err := admSendStore(t, conn, fx, "shell", reportsig.RoleOwnerTool, signed)
		if err != nil || !again.Deduped || again.ItemID != first.ItemID {
			t.Fatalf("同签同载荷 store 重放应 Deduped 原回执: %+v err=%v", again, err)
		}
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before.withoutColumn("tasks", "updated_at"), after.withoutColumn("tasks", "updated_at"))
		bad := signed
		bad.ReportSig = &protocol.ReportSignature{SigAlg: signed.ReportSig.SigAlg, SignerKeyFP: signed.ReportSig.SignerKeyFP, Sig: append([]byte(nil), signed.ReportSig.Sig...)}
		bad.ReportSig.Sig[1] ^= 1
		before = t9TakeSnapshot(t, env.st)
		_, err = t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), bad))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
		after = t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
}

func TestAdmissionA16StrictSignedOriginalValueDedup(t *testing.T) {
	prefix := strings.Repeat("a", reportRecordMaxChars)
	t.Run("tail_beyond_8000", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a16-tail", "shell", "frontend")
		conn := env.conn(t, "shell")
		first := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: prefix + "TAIL-A", Final: true, ReportID: "r-a16-tail", ReportSeq: 1}
		if _, err := admSendResult(t, env, conn, fx, "shell", reportsig.RoleOwnerTool, first); err != nil {
			t.Fatalf("首份严格已签报告应入账: %v", err)
		}
		second := first
		second.Text = prefix + "TAIL-B"
		signed := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, second)
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		admExpectReject(t, err, spv2.CodeConflict, "", nil)
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("data_raw_wire_bytes", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a16-data", "shell", "frontend")
		conn := env.conn(t, "shell")
		d1 := []byte{0x81, 0xa1, 'n', 0x01}
		d2 := []byte{0x81, 0xa1, 'n', 0xcc, 0x01}
		first := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "数据原字节", Final: true, ReportID: "r-a16-data", ReportSeq: 1, Data: d1}
		if _, err := admSendResult(t, env, conn, fx, "shell", reportsig.RoleOwnerTool, first); err != nil {
			t.Fatalf("首份严格已签报告应入账: %v", err)
		}
		second := first
		second.Data = d2
		signed := admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, second)
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		admExpectReject(t, err, spv2.CodeConflict, "", nil)
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
}

func TestAdmissionA18OuterFourteenFields(t *testing.T) {
	type outerCase struct {
		name string
		edit func(p *protocol.StorePayload, fx t9Fixture)
	}
	const sentinelSeq = int64(424242)
	cases := []outerCase{
		{"conversation_id", func(p *protocol.StorePayload, fx t9Fixture) { p.ConversationID = "evil-conv" }},
		{"work", func(p *protocol.StorePayload, fx t9Fixture) { p.Work = fx.work + "-evil" }},
		{"boss", func(p *protocol.StorePayload, fx t9Fixture) { p.Boss = "evil-boss" }},
		{"role", func(p *protocol.StorePayload, fx t9Fixture) { p.Role = "user" }},
		{"kind", func(p *protocol.StorePayload, fx t9Fixture) { p.Kind = "user" }},
		{"meta", func(p *protocol.StorePayload, fx t9Fixture) { p.Meta = `{"tool":"evil","forged":true}` }},
		{"seq", func(p *protocol.StorePayload, fx t9Fixture) { p.Seq = sentinelSeq }},
		{"task_id", func(p *protocol.StorePayload, fx t9Fixture) { p.TaskID = "evil-task" }},
		{"task_name", func(p *protocol.StorePayload, fx t9Fixture) { p.TaskName = "evil-task-name" }},
		{"client_item_id", func(p *protocol.StorePayload, fx t9Fixture) { p.ClientItemID = "caller-chosen-key" }},
		{"visibility", func(p *protocol.StorePayload, fx t9Fixture) { p.Visibility = "thread" }},
		{"wake", func(p *protocol.StorePayload, fx t9Fixture) { p.Wake = true }},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("outer/%02d-%s", i+1, tc.name), func(t *testing.T) {
			env, fx := t9Fresh(t, t9ModeStrict, fmt.Sprintf("adm-a18-%d", i+1), "shell", "frontend")
			conn := env.conn(t, "shell")
			rid := fmt.Sprintf("r-a18-%d", i+1)
			const original = "T9 规范正文"
			p := t9CanonicalStoreReport(fx, rid, original)
			signed := admSignStore(t, p, "shell", reportsig.RoleOwnerTool)
			tc.edit(&signed, fx)
			before := t9TakeSnapshot(t, env.st)
			_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
			after := t9TakeSnapshot(t, env.st)
			if err != nil {
				if !admExpectReject(t, err, "", "", nil) {
					return
				}
				if spv2.IsCode(err, spv2.CodeInternal) {
					t.Fatalf("外层 %s 不得内部错误", tc.name)
				}
				t9RequireNoBusinessWrite(t, before, after)
				return
			}
			t9RequireCanonicalStoreReport(t, env, fx, rid, original)
			t9RequireReportRow(t, env, fx.work, rid, store.ProvenanceSignedVerified)
		})
	}
	t.Run("14-content_post_sign", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a18-content", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9CanonicalStoreReport(fx, "r-a18-content", "原正文")
		signed := admSignStore(t, p, "shell", reportsig.RoleOwnerTool)
		signed.Content = "签名后篡改正文"
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("14-report_subfield_post_sign", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "adm-a18-report", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9CanonicalStoreReport(fx, "r-a18-report", "原正文")
		signed := admSignStore(t, p, "shell", reportsig.RoleOwnerTool)
		signed.Report.RemoteItemID = "item-tampered"
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureInvalid, admBool(false))
		after := t9TakeSnapshot(t, env.st)
		t9RequireNoBusinessWrite(t, before, after)
	})
}

func TestAdmissionC05C06MethodWhitelistAndContextBinding(t *testing.T) {
	sc := startStubCenter(t)
	st, err := store.Open(t.TempDir() + "/memory.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := service.New(service.Config{
		Name: "session", Listen: "127.0.0.1:0", Center: sc.URL(), HeartbeatInterval: 200 * time.Millisecond,
		AuthMode: "strict", KeyFile: "-", EnrollFile: testEnrollFile(t), Logger: log.New(io.Discard, "", 0),
	})
	type capturedStamp struct {
		ctx   context.Context
		stamp service.InboundStamp
		frame spv2.Frame
	}
	captured := make(chan capturedStamp, 4)
	svc.HandleNative(spv2.Method{Name: "report_result", Input: objectSchema(nil), Output: objectSchema(nil)},
		func(ctx context.Context, call *spv2.Call) error {
			stamp, ok := service.InboundStampFrom(ctx)
			if !ok {
				return call.ReplyError(spv2.CodeInternal, "probe got no stamp", false, nil)
			}
			captured <- capturedStamp{ctx: ctx, stamp: stamp, frame: call.Frame}
			return call.Reply(map[string]any{"ok": true})
		})
	srv := &Server{Service: svc, cfg: Config{Store: st}, logger: log.New(io.Discard, "", 0)}
	env := &t9Env{st: st, srv: srv, mode: t9ModeStrict}
	fx := t9Seed(t, env, "adm-c05-c06", "shell", "frontend")
	ctxStart, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.Start(ctxStart); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Shutdown)
	conn := dialAs(t, context.Background(), svc.WsURL(), "session", "shell")
	probeBody := t9Encode(t, protocol.AsyncResultPayload{ItemID: "probe", Phase: "done", ReportID: "probe", ReportSeq: 1})
	probeFrame := t9NewFrame(t, fx.work, fx.call, "report_result", spv2.ServiceRef("shell"), probeBody, nil)
	if _, err := t9Send(t, conn, probeFrame); err != nil {
		t.Fatalf("探针帧应进入处理器并取得真章: %v", err)
	}
	got := <-captured
	if got.stamp.Method() != "report_result" || got.stamp.FrameID() != probeFrame.ID ||
		got.stamp.WorkID() != fx.work || got.stamp.CallID() != fx.call || !got.stamp.Authenticated() || got.stamp.PeerID() != "shell" {
		t.Fatalf("探针取到的真章不符: %+v", got.stamp)
	}
	rr := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "绑定", Final: true, ReportID: "r-c06", ReportSeq: 1}
	rr = admSignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, rr)
	makeReq := func(work, callID string) reportAdmissionRequest {
		c := reportCandidateFromResult(&spv2.Call{Frame: spv2.Frame{Work: work, CallID: callID}}, rr)
		return reportAdmissionRequest{Method: store.InboundMethodReportResult, Candidate: c, Envelope: reportEnvelopeFromResult(rr)}
	}
	t.Run("frame_id_moved", func(t *testing.T) {
		f := t9NewFrame(t, fx.work, fx.call, "report_result", spv2.ServiceRef("shell"), probeBody, nil)
		call := &spv2.Call{Frame: f}
		before := t9TakeSnapshot(t, st)
		_, err := srv.admitReport(got.ctx, call, makeReq(fx.work, fx.call))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonInboundStampMismatch, admBool(false))
		after := t9TakeSnapshot(t, st)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("call_id_moved", func(t *testing.T) {
		call2 := seedV2Call(t, st, fx.work, "shell")
		f := t9NewFrame(t, fx.work, call2, "report_result", spv2.ServiceRef("shell"), probeBody, nil)
		call := &spv2.Call{Frame: f}
		before := t9TakeSnapshot(t, st)
		_, err := srv.admitReport(got.ctx, call, makeReq(fx.work, call2))
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonInboundStampMismatch, admBool(false))
		after := t9TakeSnapshot(t, st)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("work_id_moved", func(t *testing.T) {
		other := t9Seed(t, env, "adm-c06-other", "shell", "frontend")
		rr2 := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "绑定", Final: true, ReportID: "r-c06-other", ReportSeq: 1}
		rr2 = admSignResult(t, other.work, other.call, "shell", reportsig.RoleOwnerTool, rr2)
		f := t9NewFrame(t, other.work, other.call, "report_result", spv2.ServiceRef("shell"), probeBody, nil)
		call := &spv2.Call{Frame: f}
		cand := reportCandidateFromResult(call, rr2)
		before := t9TakeSnapshot(t, st)
		_, err := srv.admitReport(got.ctx, call, reportAdmissionRequest{Method: store.InboundMethodReportResult, Candidate: cand, Envelope: reportEnvelopeFromResult(rr2)})
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonInboundStampMismatch, admBool(false))
		after := t9TakeSnapshot(t, st)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("method_not_whitelisted_for_admission", func(t *testing.T) {
		f := t9NewFrame(t, fx.work, fx.call, "store", spv2.ServiceRef("shell"), t9Encode(t, t9CanonicalStoreReport(fx, "r-c05-st", "x")), nil)
		call := &spv2.Call{Frame: f}
		p := t9CanonicalStoreReport(fx, "r-c05-st", "x")
		before := t9TakeSnapshot(t, st)
		_, err := srv.admitReport(got.ctx, call, reportAdmissionRequest{Method: store.InboundMethodStore, Candidate: reportCandidateFromStore(&p)})
		admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonInboundStampMismatch, admBool(false))
		after := t9TakeSnapshot(t, st)
		t9RequireNoBusinessWrite(t, before, after)
	})
}

func admStrictEnvForTest(t *testing.T, work, agent string) (*stubCenter, *t9Env, t9Fixture) {
	t.Helper()
	sc := startStubCenter(t)
	st, err := store.Open(t.TempDir() + "/memory.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(Config{
		Name: "session", Listen: "127.0.0.1:0", Center: sc.URL(), Store: st, DBPath: "adm-test.db",
		HeartbeatInterval: 200 * time.Millisecond, AuthMode: "strict", KeyFile: "-", EnrollFile: testEnrollFile(t),
	}, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	env := &t9Env{st: st, srv: srv, mode: t9ModeStrict}
	fx := t9Seed(t, env, work, agent, "frontend")
	return sc, env, fx
}

func TestAdmissionD10UnknownAuditTwoLayerKeysAndRecovery(t *testing.T) {
	sc, env, fx := admStrictEnvForTest(t, "adm-d10", "shell")
	conn := env.conn(t, "shell")
	baseNow := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	env.srv.nowFn = func() time.Time { return baseNow }
	unknownRR := func(work, callID, reportID, seedName string) protocol.AsyncResultPayload {
		p := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "未知审计样本", Final: true, ReportID: reportID, ReportSeq: 1}
		raw := reportsig.RawFields{Work: work, CallID: callID, SourceService: "shell", ReportID: reportID, ReportSeq: 1,
			RemoteItemID: p.ItemID, RawPhase: p.Phase, Final: true, Text: p.Text}
		envlp, err := reportsig.Sign(raw, reportsig.RoleOwnerTool, testSeed(seedName))
		if err != nil {
			t.Fatal(err)
		}
		p.SigAlg, p.SignerKeyFP, p.Sig = envlp.SigAlg, envlp.SignerKeyFP, envlp.Sig
		return p
	}
	sendUnknown := func(conn *spv2.Client, work, callID string, p protocol.AsyncResultPayload) {
		t.Helper()
		_, err := t9Send(t, conn, t9ReportResultFrame(t, work, callID, spv2.ServiceRef("shell"), p))
		admExpectReject(t, err, spv2.CodeUnavailable, reportReasonKeyChangedUnverifiable, admBool(true))
	}
	first := unknownRR(fx.work, fx.call, "r-d10-0", "adm-d10-other")
	sendUnknown(conn, fx.work, fx.call, first)
	sendUnknown(conn, fx.work, fx.call, first)
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != 1 {
		t.Fatalf("同元组重试应只有 1 条审计，实际 %d", n)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown_buckets`); n != 1 {
		t.Fatalf("同元组重试应只有 1 个桶，实际 %d", n)
	}
	var count int64
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'shell'`, fx.work).Scan(&count); err != nil || count != 1 {
		t.Fatalf("同元组重试不应重复耗桶，count=%d err=%v", count, err)
	}
	limit, _ := env.st.ReportAdmissionUnknownPolicy()
	for i := 1; i < limit; i++ {
		p := unknownRR(fx.work, fx.call, fmt.Sprintf("r-d10-%d", i), "adm-d10-other")
		sendUnknown(conn, fx.work, fx.call, p)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != limit {
		t.Fatalf("K=%d 时应落 %d 条不同元组审计，实际 %d", limit, limit, n)
	}
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'shell'`, fx.work).Scan(&count); err != nil || count != int64(limit) {
		t.Fatalf("桶计数应达 K=%d，实际 %d err=%v", limit, count, err)
	}
	for i := 0; i < 2; i++ {
		p := unknownRR(fx.work, fx.call, fmt.Sprintf("r-d10-over-%d", i), "adm-d10-other")
		sendUnknown(conn, fx.work, fx.call, p)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != limit {
		t.Fatalf("超 K 后新未知请求不得再落审计，实际 %d 行", n)
	}
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'shell'`, fx.work).Scan(&count); err != nil || count != int64(limit) {
		t.Fatalf("超 K 后桶计数不得递增，实际 %d err=%v", count, err)
	}
	var suppressed float64
	for _, m := range env.srv.Metrics().Snapshot() {
		if m.Name == reportInboundUnknownSuppressedMetric {
			suppressed = m.Value
		}
	}
	if suppressed != 2 {
		t.Fatalf("超限应计 2 次抑制指标，实际 %v", suppressed)
	}
	// 同元组重试在桶满后仍走 duplicate，零写入且不耗桶。
	sendUnknown(conn, fx.work, fx.call, first)
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'shell'`, fx.work).Scan(&count); err != nil || count != int64(limit) {
		t.Fatalf("桶满后的同元组重试不得耗桶，实际 %d err=%v", count, err)
	}

	// 不同 work 分桶：再落一条，计数独立为 1。
	fx2 := t9Seed(t, env, "adm-d10-w2", "shell", "frontend")
	p2 := unknownRR(fx2.work, fx2.call, "r-d10-w2", "adm-d10-other")
	sendUnknown(conn, fx2.work, fx2.call, p2)
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'shell'`, fx2.work).Scan(&count); err != nil || count != 1 {
		t.Fatalf("不同 work 应独立分桶计数 1，实际 %d err=%v", count, err)
	}

	// 不同 source_service 分桶：同 work 下 timer 的新未知独立为 1。
	callTimer := seedV2Call(t, env.st, fx.work, "timer")
	connTimer := env.conn(t, "timer")
	timerP := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "未知审计样本", Final: true, ReportID: "r-d10-timer", ReportSeq: 1}
	timerRaw := reportsig.RawFields{Work: fx.work, CallID: callTimer, SourceService: "timer", ReportID: timerP.ReportID, ReportSeq: 1,
		RemoteItemID: timerP.ItemID, RawPhase: timerP.Phase, Final: true, Text: timerP.Text}
	timerEnv, err := reportsig.Sign(timerRaw, reportsig.RoleOwnerTool, testSeed("adm-d10-other-timer"))
	if err != nil {
		t.Fatal(err)
	}
	timerP.SigAlg, timerP.SignerKeyFP, timerP.Sig = timerEnv.SigAlg, timerEnv.SignerKeyFP, timerEnv.Sig
	_, err = t9Send(t, connTimer, t9ReportResultFrame(t, fx.work, callTimer, spv2.ServiceRef("timer"), timerP))
	admExpectReject(t, err, spv2.CodeUnavailable, reportReasonKeyChangedUnverifiable, admBool(true))
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'timer'`, fx.work).Scan(&count); err != nil || count != 1 {
		t.Fatalf("同 work 不同 source 应独立分桶计数 1，实际 %d err=%v", count, err)
	}

	// 窗口滑过后同 (work,source) 新元组恢复计数，旧审计与旧桶不删除。
	beforeResetRows := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`)
	env.srv.nowFn = func() time.Time { return baseNow.Add(2 * time.Minute) }
	resetP := unknownRR(fx.work, fx.call, "r-d10-reset", "adm-d10-other")
	sendUnknown(conn, fx.work, fx.call, resetP)
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != beforeResetRows+1 {
		t.Fatalf("窗口重置后新元组应再落 1 条审计，实际 %d → %d", beforeResetRows, n)
	}
	var newWindowCount int64
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'shell' ORDER BY window_start DESC LIMIT 1`, fx.work).Scan(&newWindowCount); err != nil || newWindowCount != 1 {
		t.Fatalf("窗口重置应产生新桶计数 1，实际 %d err=%v", newWindowCount, err)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'shell'`, fx.work); n < 2 {
		t.Fatalf("窗口重置不得删除旧桶，实际桶数 %d", n)
	}

	// 有效签直接接受，不进入/不消耗未知桶。
	auditBeforeValid := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`)
	callValid := seedV2Call(t, env.st, fx.work, "shell")
	valid := protocol.AsyncResultPayload{ItemID: "i", Phase: "done", Text: "有效签", Final: true, ReportID: "r-d10-valid", ReportSeq: 1}
	if _, err := admSendResult(t, env, conn, t9Fixture{work: fx.work, call: callValid}, "shell", reportsig.RoleOwnerTool, valid); err != nil {
		t.Fatalf("有效签应正常入账: %v", err)
	}
	if err := env.st.DB().QueryRow(`SELECT count FROM report_admission_unknown_buckets WHERE work = ? AND source_service = 'shell' ORDER BY window_start DESC LIMIT 1`, fx.work).Scan(&newWindowCount); err != nil || newWindowCount != 1 {
		t.Fatalf("有效签不得消耗桶计数，实际 %d err=%v", newWindowCount, err)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != auditBeforeValid {
		t.Fatalf("有效签不得写未知审计，实际 %d → %d", auditBeforeValid, n)
	}

	// 名册更新为匹配公钥后，同一被 unknowns 拒绝过的请求仍须走完整 Verify 并正常入账。
	sc.enrollIdentity("shell", testPubkey("adm-d10-other"))
	deadline := time.Now().Add(3 * time.Second)
	updated := false
	for time.Now().Before(deadline) {
		for _, card := range env.srv.Roster() {
			if card.Name == "shell" && card.Pubkey == testPubkey("adm-d10-other") {
				updated = true
			}
		}
		if updated {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !updated {
		t.Fatal("名册未更新到匹配公钥")
	}
	rawRecover, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first))
	if err != nil {
		t.Fatalf("名册更新后同一请求应完整验签成功: %v", err)
	}
	var rec reportResultReceipt
	if err := protocol.DecodeRaw(rawRecover, &rec); err != nil || rec.Status != "recorded" {
		t.Fatalf("恢复后回执应为 recorded: %+v err=%v", rec, err)
	}
	var prov, fp string
	if err := env.st.DB().QueryRow(`SELECT provenance, signer_key_fp FROM report_receipts WHERE work = ? AND report_id = ?`, fx.work, "r-d10-0").Scan(&prov, &fp); err != nil {
		t.Fatal(err)
	}
	if prov != store.ProvenanceSignedVerified || fp != first.SignerKeyFP {
		t.Fatalf("恢复后应落 signed_verified/匹配指纹，实际 %q/%q", prov, fp)
	}
}
