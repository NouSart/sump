package store

import (
	"errors"
	"testing"
)

func TestControlReportEvidence(t *testing.T) {
	const work = "cancel-report"
	ctx := t.Context()
	st, _, _, _ := newStepStore(t, work)
	if n := countTable(t, st, "SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_control_cancel'"); n != 1 {
		t.Fatal("缺少取消记录查询索引")
	}
	id := seedJudgmentCall(t, st, work)
	if err := st.SetCallState(ctx, id, CallObserveClosed, CallExecUnknown, "", "cancel_unconfirmed"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallRemoteMayContinue(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	report := func(phase string) V2RecordInput { return signedFinalReportInput(work, id, "result", phase, 1, true) }
	reject := func(in V2RecordInput) {
		t.Helper()
		if _, err := st.RecordV2Atomic(ctx, in); !errors.Is(err, ErrCallConflict) {
			t.Fatalf("回报应被拒绝 %v", err)
		}
		if n := countTable(t, st, "SELECT COUNT(*) FROM report_receipts WHERE work = ?", work); n != 0 {
			t.Fatalf("拒绝后留下 %d 条回执", n)
		}
		row, err := st.GetCall(ctx, id)
		if err != nil || row.ResultRef != "" || row.Exec != CallExecUnknown || !row.RemoteMayContinue {
			t.Fatalf("拒绝后调用状态异常 %+v %v", row, err)
		}
	}
	reject(report(CallReasonOutcomeUnknown))
	if got := callRemote(t, st, id); got != "" {
		t.Fatalf("未知观察不能抢占空句柄 %q", got)
	}
	for _, handle := range []string{"", "   "} {
		in := report("done")
		in.Report.RawItemID = handle
		in.Report.RemoteItemID = handle
		reject(in)
	}
	reject(unsignedPausedReportInput(report("done")))
	final, err := st.RecordV2Atomic(ctx, report("done"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.GetCall(ctx, id)
	if err != nil || row.RemoteItemID != "item-1" || row.Exec != CallExecDone || row.RemoteMayContinue || row.ResultRef != final.ItemID {
		t.Fatalf("首条确定终报未正确回填 %+v %v", row, err)
	}
}

func TestControlClaimChecksCurrentTarget(t *testing.T) {
	const work = "cancel-claim"
	ctx := t.Context()
	st, _, _, _ := newStepStore(t, work)
	id := seedPausedReportCall(t, st, work)
	before, err := st.GetCall(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallState(ctx, id, CallObserveWaiting, CallExecRunning, "", "resume_confirmed"); err != nil {
		t.Fatal(err)
	}
	check := func(key, op string, want bool) {
		t.Helper()
		claimed, err := st.ClaimControl(ctx, key, op, before)
		if err != nil || claimed != want {
			t.Fatalf("%s 占位 %v，期望 %v，错误 %v", key, claimed, want, err)
		}
	}
	check("stale-resume", "resume", false)
	check("same-target", "cancel", true)
	if err := st.SetCallRemote(ctx, id, "other"); err != nil {
		t.Fatal(err)
	}
	check("other-target", "cancel", false)
	next := ControlChange{ControlResult: ControlResult{Observe: CallObserveClosed, Exec: CallExecCancelled, Reason: "cancelled"}, Phase: CallPhaseCancelled}
	if err := st.CommitControl(ctx, "same-target", "cancel", before, next); !errors.Is(err, ErrCallConflict) {
		t.Fatalf("旧句柄取消了新目标 %v", err)
	}
	row, err := st.GetCall(ctx, id)
	if err != nil || row.RemoteItemID != "other" || row.Exec != CallExecRunning {
		t.Fatalf("目标串线 %+v %v", row, err)
	}
}
