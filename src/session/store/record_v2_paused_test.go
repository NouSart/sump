package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func seedPausedReportCall(t *testing.T, st *Store, work string) string {
	t.Helper()
	ctx := context.Background()
	callID, err := st.CreateCall(ctx, work, "shell", "run", CallModeOnce, true, 0, 1000)
	if err != nil {
		t.Fatalf("建 call: %v", err)
	}
	if err := st.SetCallState(ctx, callID, CallObserveWaiting, CallExecRunning, "", ""); err != nil {
		t.Fatalf("call 置 running: %v", err)
	}
	if err := st.SetCallState(ctx, callID, CallObserveNotWaiting, CallExecPaused, "", "pause_confirmed"); err != nil {
		t.Fatalf("call 置 paused: %v", err)
	}
	return callID
}

func unsignedPausedReportInput(in V2RecordInput) V2RecordInput {
	in.Report.Provenance = ProvenanceUnsignedSelfReport
	in.Report.SigAlg = ""
	in.Report.Sig = nil
	in.Report.SignerKeyFP = ""
	in.Report.InboundWitnessJSON = fmt.Sprintf(
		`{"authMode":"off","authenticated":false,"peerID":"","claimedID":"shell","method":"report_result","frameID":"f-unsigned","workID":%q,"callID":%q}`,
		in.WorkID, in.Report.CallID)
	return in
}

func TestRecordV2AtomicSignedFinalClosesPausedCall(t *testing.T) {
	cases := []struct {
		phase     string
		wantExec  string
		wantPhase string
	}{
		{"done", CallExecDone, CallPhaseDone},
		{"failed", CallExecFailed, CallPhaseFailed},
		{"timeout", CallExecFailed, CallPhaseTimeout},
		{"cancelled", CallExecCancelled, CallPhaseCancelled},
	}
	for _, tc := range cases {
		t.Run(tc.phase, func(t *testing.T) {
			work := "w-paused-signed-" + tc.phase
			st, _, _, _ := newStepStore(t, work)
			ctx := context.Background()
			callID := seedPausedReportCall(t, st, work)
			in := signedFinalReportInput(work, callID, "r-paused-"+tc.phase, tc.phase, 1, true)

			res, err := st.RecordV2Atomic(ctx, in)
			if err != nil {
				t.Fatalf("paused call 收到已签终态 final 应合法收口: %v", err)
			}
			observe, exec, phase, resultRef := callState(t, st, callID)
			if observe != CallObserveClosed || exec != tc.wantExec || phase != tc.wantPhase || resultRef != res.ItemID {
				t.Fatalf("已签 final 后应为 closed/%s/%s 且 result_ref=%s，实际 %s/%s/%s/%s",
					tc.wantExec, tc.wantPhase, res.ItemID, observe, exec, phase, resultRef)
			}
			if n := countTable(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 1 {
				t.Fatalf("新终报应只落一条工具结果消息，实际 %d", n)
			}
			if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND provenance = ?`, work, ProvenanceSignedVerified); n != 1 {
				t.Fatalf("应恰有一条 signed_verified 回执，实际 %d", n)
			}

			dup, err := st.RecordV2Atomic(ctx, in)
			if err != nil || !dup.Deduped || dup.ItemID != res.ItemID {
				t.Fatalf("已落库终报重放应命中既有回执: dup=%+v err=%v", dup, err)
			}
			if n := countTable(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 1 {
				t.Fatalf("重放不得新增消息，实际 %d", n)
			}
			if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 1 {
				t.Fatalf("重放不得新增回执，实际 %d", n)
			}
		})
	}
}

func TestRecordV2AtomicUnsignedFinalCannotClosePausedCall(t *testing.T) {
	for _, phase := range []string{"done", "failed", "timeout", "cancelled"} {
		t.Run(phase, func(t *testing.T) {
			work := "w-paused-unsigned-" + phase
			st, _, _, _ := newStepStore(t, work)
			ctx := context.Background()
			callID := seedPausedReportCall(t, st, work)
			in := unsignedPausedReportInput(signedFinalReportInput(work, callID, "r-paused-unsigned", phase, 1, true))

			if _, err := st.RecordV2Atomic(ctx, in); !errors.Is(err, ErrCallConflict) {
				t.Fatalf("未签 final(%s) 不得关闭 paused call，应回 ErrCallConflict，实际 %v", phase, err)
			}
			observe, exec, gotPhase, resultRef := callState(t, st, callID)
			if observe != CallObserveNotWaiting || exec != CallExecPaused || gotPhase != "" || resultRef != "" {
				t.Fatalf("被拒的未签 final 不得改动 call，实际 %s/%s/%q/%q", observe, exec, gotPhase, resultRef)
			}
			if got := callRemote(t, st, callID); got != "" {
				t.Fatalf("整笔回滚不得回填 remote_item_id，实际 %q", got)
			}
			if n := countTable(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 0 {
				t.Fatalf("被拒的未签 final 不得留下工具结果消息，实际 %d", n)
			}
			for _, table := range []string{"store_receipts", "report_receipts"} {
				if n := countTable(t, st, `SELECT COUNT(*) FROM `+table+` WHERE work = ?`, work); n != 0 {
					t.Fatalf("被拒的未签 final 不得留下 %s 行，实际 %d", table, n)
				}
			}
		})
	}
}

func TestRecordV2AtomicSignedNonFinalDoesNotClosePausedCall(t *testing.T) {
	for _, phase := range []string{"accepted", "approved"} {
		t.Run(phase, func(t *testing.T) {
			work := "w-paused-nonfinal-" + phase
			st, _, _, _ := newStepStore(t, work)
			ctx := context.Background()
			callID := seedPausedReportCall(t, st, work)
			in := signedFinalReportInput(work, callID, "r-paused-"+phase, phase, 1, false)

			if _, err := st.RecordV2Atomic(ctx, in); err != nil {
				t.Fatalf("已签非终态 %s 应可入账: %v", phase, err)
			}
			observe, exec, gotPhase, resultRef := callState(t, st, callID)
			if observe != CallObserveWaiting || exec != CallExecRunning || gotPhase != "" || resultRef != "" {
				t.Fatalf("非终态 %s 只能恢复为 running、不得关闭 call，实际 %s/%s/%q/%q", phase, observe, exec, gotPhase, resultRef)
			}
		})
	}
}

func TestRecordV2AtomicSignedProgressCannotClosePausedCall(t *testing.T) {
	for _, final := range []bool{false, true} {
		t.Run(fmt.Sprintf("final=%v", final), func(t *testing.T) {
			work := fmt.Sprintf("w-paused-progress-%v", final)
			st, _, _, _ := newStepStore(t, work)
			ctx := context.Background()
			callID := seedPausedReportCall(t, st, work)
			in := signedFinalReportInput(work, callID, "r-paused-progress", "progress", 1, final)
			in.Report.SkipLedger = true

			res, err := st.RecordV2Atomic(ctx, in)
			if err != nil || res.Deduped {
				t.Fatalf("进度报告应只入消息与回执: res=%+v err=%v", res, err)
			}
			observe, exec, phase, resultRef := callState(t, st, callID)
			if observe != CallObserveNotWaiting || exec != CallExecPaused || phase != "" || resultRef != "" {
				t.Fatalf("已签进度不得关闭或改写 paused call，实际 %s/%s/%q/%q", observe, exec, phase, resultRef)
			}
			if got := callRemote(t, st, callID); got != "" {
				t.Fatalf("进度报告不得回填 owner 句柄，实际 %q", got)
			}
			if n := countTable(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 1 {
				t.Fatalf("进度正文仍应入账一条工具结果消息，实际 %d", n)
			}
			if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND phase = 'progress'`, work); n != 1 {
				t.Fatalf("进度回执应原样落库一条，实际 %d", n)
			}
		})
	}
}

func TestRecordV2AtomicSignedFinalCannotReviveCancelledCall(t *testing.T) {
	const work = "w-cancelled-signed"
	st, _, _, _ := newStepStore(t, work)
	ctx := context.Background()
	callID := seedPausedReportCall(t, st, work)
	if err := st.SetCallState(ctx, callID, CallObserveClosed, CallExecCancelled, CallPhaseCancelled, "cancelled"); err != nil {
		t.Fatalf("call 置 cancelled: %v", err)
	}
	in := signedFinalReportInput(work, callID, "r-cancelled-signed", "done", 1, true)

	if _, err := st.RecordV2Atomic(ctx, in); !errors.Is(err, ErrCallConflict) {
		t.Fatalf("已签 final 也不得复活 cancelled call，应回 ErrCallConflict，实际 %v", err)
	}
	observe, exec, phase, resultRef := callState(t, st, callID)
	if observe != CallObserveClosed || exec != CallExecCancelled || phase != CallPhaseCancelled || resultRef != "" {
		t.Fatalf("被拒终报不得改写 cancelled call，实际 %s/%s/%q/%q", observe, exec, phase, resultRef)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 0 {
		t.Fatalf("被拒终报不得留下工具结果消息，实际 %d", n)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 0 {
		t.Fatalf("被拒终报不得留下回执，实际 %d", n)
	}
}
