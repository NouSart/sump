package session

import (
	"context"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func TestReportResultPausedCallOnlySignedFinalCloses(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	const work = "w-paused-real"
	seedReportWork(t, env.st, work, "agent-r")
	callID := seedV2Call(t, env.st, work, "shell")
	ctx := context.Background()

	accepted, err := doReport(t, env, work, callID, spv2.ServiceRef("shell"), acceptedReport("r-paused-accepted", 1))
	if err != nil || !accepted.Ledgered {
		t.Fatalf("初始已签受理应推进账本: res=%+v err=%v", accepted, err)
	}
	waitResume(t, env)
	if err := env.st.SetCallState(ctx, callID, store.CallObserveNotWaiting, store.CallExecPaused, "", "pause_confirmed"); err != nil {
		t.Fatalf("call 置 paused: %v", err)
	}

	progress, err := doReport(t, env, work, callID, spv2.ServiceRef("shell"), protocol.AsyncResultPayload{
		ItemID: "owner-item-1", Phase: "progress", Text: "批量进展", ReportID: "r-paused-progress", ReportSeq: 2,
	})
	if err != nil || progress.Ledgered {
		t.Fatalf("已签进度应只入消息和回执: res=%+v err=%v", progress, err)
	}
	observe, exec, phase, resultRef := callState(t, env.st, callID)
	if observe != store.CallObserveNotWaiting || exec != store.CallExecPaused || phase != "" || resultRef != "" {
		t.Fatalf("进度不得关闭或改写 paused call，实际 %s/%s/%q/%q", observe, exec, phase, resultRef)
	}

	conn := dialAs(t, ctx, env.srv.WsURL(), "session", "shell")
	unsignedFinal := protocol.AsyncResultPayload{
		ItemID: "owner-item-1", Phase: "failed", Text: "未签终报", Final: true,
		ReportID: "r-paused-unsigned", ReportSeq: 3,
	}
	_, err = t9Send(t, conn, t9ReportResultFrame(t, work, callID, spv2.ServiceRef("shell"), unsignedFinal))
	admExpectReject(t, err, spv2.CodePermissionDenied, reportReasonSignatureMissing, admBool(false))
	observe, exec, phase, resultRef = callState(t, env.st, callID)
	if observe != store.CallObserveNotWaiting || exec != store.CallExecPaused || phase != "" || resultRef != "" {
		t.Fatalf("未签终报不得关闭或改写 paused call，实际 %s/%s/%q/%q", observe, exec, phase, resultRef)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ?`, work); n != 2 {
		t.Fatalf("未签终报被拒后应只有受理与进展两条消息，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 2 {
		t.Fatalf("未签终报被拒后应只有受理与进展两条回执，实际 %d", n)
	}

	finalRes, err := doReport(t, env, work, callID, spv2.ServiceRef("shell"), protocol.AsyncResultPayload{
		ItemID: "owner-item-1", Phase: "failed", Text: "批量结束：1 项失败", Final: true,
		ReportID: "r-paused-final", ReportSeq: 3,
	})
	if err != nil || !finalRes.Ledgered {
		t.Fatalf("已签终报应合法收口 paused call: res=%+v err=%v", finalRes, err)
	}
	observe, exec, phase, resultRef = callState(t, env.st, callID)
	if observe != store.CallObserveClosed || exec != store.CallExecFailed || phase != store.CallPhaseFailed || resultRef != finalRes.ItemID {
		t.Fatalf("已签 failed 终报后应为 closed/failed/failed 且 result_ref=%s，实际 %s/%s/%s/%s",
			finalRes.ItemID, observe, exec, phase, resultRef)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND provenance = 'signed_verified'`, work); n != 3 {
		t.Fatalf("三条回执均应为 signed_verified，实际 %d", n)
	}
	for _, seq := range []int{1, 2, 3} {
		if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND report_seq = ? AND provenance = 'signed_verified'`, work, seq); n != 1 {
			t.Fatalf("缺少 seq=%d 的 signed_verified 回执", seq)
		}
	}
}
