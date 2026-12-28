package session

import (
	"encoding/json"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func TestCompletedFinalReport(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	const work = "completed-final"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2Call(t, env.st, work, "lookup")
	caller := spv2.ServiceRef("lookup")
	if _, err := doReport(t, env, work, id, caller, acceptedReport("r1", 1)); err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)
	p := doneReport("r2", 2)
	p.Phase = "completed"
	ack, err := doReport(t, env, work, id, caller, p)
	if err != nil {
		t.Fatal(err)
	}
	observe, exec, phase, ref := callState(t, env.st, id)
	if ack.Status != "recorded" || !ack.Ledgered || ack.ItemID == "" || ref != ack.ItemID ||
		phase != store.CallPhaseDone || exec != store.CallExecDone || observe != store.CallObserveClosed {
		t.Fatalf("完成补报未关联到结果: ack=%+v exec=%s observe=%s phase=%s ref=%s", ack, exec, observe, phase, ref)
	}
	resume := waitResume(t, env)
	if resume.Report == nil || resume.Report.Phase != "done" || resume.Report.CallID != id || resume.Trigger.Item != ref {
		t.Fatal("唤醒未指向规范化后的调用结果")
	}
	replay, err := doReport(t, env, work, id, caller, p)
	if err != nil || replay.Status != "duplicate" || replay.ItemID != ack.ItemID || replay.Seq != ack.Seq || !replay.Ledgered {
		t.Fatalf("终态重发回执不符: %+v err=%v", replay, err)
	}
	assertNoResume(t, env)
}

func TestFinalPhaseBoundaries(t *testing.T) {
	tests := []struct {
		phase string
		final bool
		want  string
	}{
		{"completed", true, "done"},
		{"completed", false, ""},
		{"done", true, "done"},
		{"done", false, ""},
		{"outcome_unknown", true, ""},
		{"outcome_unknown", false, ""},
		{"accepted", true, ""},
		{"progress", true, ""},
		{"failed", true, "failed"},
		{"rejected", true, "failed"},
		{"canceled", true, "cancelled"},
	}
	for _, tt := range tests {
		phase, ok := ledgerPhaseOf(tt.phase, tt.final)
		if phase != tt.want || ok != (tt.want != "") {
			t.Errorf("phase=%s final=%v 得到 (%s,%v)，期望 %q", tt.phase, tt.final, phase, ok, tt.want)
		}
	}
}

// 构造旧版严格模式下的已签回执。重放仍走真实连接和当前准入逻辑。
func savePreviousReceipt(t *testing.T, env *reportEnv, work, id string, p protocol.AsyncResultPayload) store.V2RecordResult {
	t.Helper()
	const owner = "lookup"
	signed := admSignResult(t, work, id, owner, reportsig.RoleOwnerTool, p)
	witness, err := json.Marshal(store.InboundWitness{
		AuthMode: store.InboundAuthModeStrict, Authenticated: true, PeerID: owner, ClaimedID: owner,
		Method: store.InboundMethodReportResult, FrameID: spv2.NewID(), WorkID: work, CallID: id,
	})
	if err != nil {
		t.Fatal(err)
	}
	row, err := env.st.GetCall(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(map[string]any{"tool": owner, "call_id": id, "item_id": p.ItemID, "phase": p.Phase})
	if err != nil {
		t.Fatal(err)
	}
	payload := &protocol.StorePayload{
		Work: work, Role: "tool", Kind: "tool_result", Content: p.Text, Meta: string(meta), ClientItemID: "report:lookup:" + p.ReportID,
		Report: &protocol.StoreReport{SourceService: owner, ReportID: p.ReportID, ReportSeq: int64(p.ReportSeq),
			CallID: id, Phase: p.Phase, Final: true, RemoteItemID: p.ItemID},
	}
	hash, err := storePayloadHash(payload, "work")
	if err != nil {
		t.Fatal(err)
	}
	out, err := env.st.RecordV2Atomic(t.Context(), store.V2RecordInput{
		ConversationID: row.ConversationID, TaskID: row.Task, WorkID: work, Visibility: "work",
		Role: payload.Role, Kind: payload.Kind, Content: payload.Content, Meta: payload.Meta,
		ClientItemID: payload.ClientItemID, PayloadHash: hash,
		Report: &store.V2ReportInput{
			CallID: id, SourceService: owner, SourceKind: reportsig.RoleOwnerTool, ReportID: p.ReportID,
			ReportSeq: int64(p.ReportSeq), Phase: p.Phase, Final: true, RemoteItemID: p.ItemID, SkipLedger: true,
			RawPhase: p.Phase, RawItemID: p.ItemID, RawTextSHA256: reportsig.TextSHA256(p.Text),
			Provenance: store.ProvenanceSignedVerified, InboundWitnessJSON: string(witness),
			SigAlg: signed.SigAlg, SignerKeyFP: signed.SignerKeyFP, Sig: signed.Sig,
		},
	})
	if err != nil || out.Deduped || out.Ledgered {
		t.Fatalf("旧版回执写入失败: %+v err=%v", out, err)
	}
	return out
}

// 已保存但当时未推进调用的旧回执只用于去重，重放不得伪造账本成功。
func TestCompletedReplayFromBeforeNormalization(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	const work = "completed-old"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2CallWithWake(t, env.st, work, "lookup", store.CallWakeBatch)
	caller := spv2.ServiceRef("lookup")
	if _, err := doReport(t, env, work, id, caller, acceptedReport("r1", 1)); err != nil {
		t.Fatal(err)
	}
	p := doneReport("r2", 2)
	p.Phase = "completed"
	old := savePreviousReceipt(t, env, work, id, p)
	ack, err := doReport(t, env, work, id, caller, p)
	if err != nil || ack.Status != "duplicate" || ack.ItemID != old.ItemID || ack.Seq != old.Seq || ack.Ledgered {
		t.Fatalf("历史补报应保留原有的消息编号及账本标记: %+v err=%v", ack, err)
	}
	_, exec, _, ref := callState(t, env.st, id)
	if exec != store.CallExecRunning || ref != "" {
		t.Fatal("重放不应改写旧调用的执行状态")
	}
	assertNoResume(t, env)
	p.Text += " changed"
	if _, err := doReport(t, env, work, id, caller, p); err == nil {
		t.Fatal("相同编号下不能接受不同内容")
	}
}
