package session

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func unknownReport(key string, seq int) protocol.AsyncResultPayload {
	p := doneReport(key, seq)
	p.Phase, p.Text = "outcome_unknown", "已发出，尚不能确认远端结果"
	return p
}

func TestObservationEndsWithoutClaimingRemoteCompletion(t *testing.T) {
	ctx := context.Background()
	env := startReportEnv(t, "agent-r")
	const work = "observation"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2CallWithWake(t, env.st, work, "lookup", store.CallWakeBatch)
	from := spv2.ServiceRef("lookup")
	if _, err := doReport(t, env, work, id, from, acceptedReport("accepted", 1)); err != nil {
		t.Fatal(err)
	}
	before, err := env.st.GetCall(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	p := unknownReport("observed", 2)
	ack, err := doReport(t, env, work, id, from, p)
	if err != nil || !ack.Ledgered || ack.Status != "recorded" || ack.ItemID == "" {
		t.Fatalf("未关联最终观察: %+v err=%v", ack, err)
	}
	assert := func() {
		t.Helper()
		row, err := env.st.GetCall(ctx, id)
		if err != nil || row.ResultRef != ack.ItemID || row.Exec != store.CallExecUnknown ||
			row.Observe != store.CallObserveClosed || row.Phase != store.CallPhaseUnknown ||
			row.Reason != "outcome_unknown" || !row.RemoteMayContinue {
			t.Fatalf("最终观察丢失或被当作执行终态: %+v err=%v", row, err)
		}
		if wait, err := env.st.WaitingForResults(ctx, work); err != nil || wait {
			t.Fatalf("本地仍在等待: %v %v", wait, err)
		}
		if n, err := env.st.CountInFlightCalls(ctx, work); err != nil || n != 1 {
			t.Fatalf("远端可能继续执行: n=%d err=%v", n, err)
		}
	}
	assert()
	got := waitResume(t, env)
	if got.Report == nil || got.Report.Phase != p.Phase || !got.Report.Final || got.Report.CallID != id ||
		got.Trigger.Item != ack.ItemID || got.Report.Text != p.Text {
		t.Fatalf("通知丢失不确定性: %+v", got.Report)
	}
	replay, err := doReport(t, env, work, id, from, p)
	if err != nil || replay.Status != "duplicate" || !replay.Ledgered || replay.ItemID != ack.ItemID || replay.Seq != ack.Seq {
		t.Fatalf("重放回执不一致: %+v err=%v", replay, err)
	}
	// 对账已取到旧快照，入账时必须重新核对。不能把已知的不确定性改成超时失败。
	in := waitExpiredJudgmentInput(before, "exec_timeout", judgmentPolicyExecDeadline, "1", "", time.Now())
	in.CheckDeadlineState = true
	if res, err := env.st.AppendJudgmentWithTrigger(ctx, in); err != nil || res.Created {
		t.Fatalf("旧快照创建了过期判断: %+v %v", res, err)
	}
	if err := env.st.SetCallState(ctx, id, store.CallObserveClosed, store.CallExecUnknown, "", "cancel_unconfirmed"); err == nil {
		t.Fatal("迟到的控制结果覆盖了最终观察")
	}
	assert()
	assertNoResume(t, env)
}

// 经验证的消息可以明确说明结果未知。只有确定的执行结果才能修订本地判断。
func TestObservationAfterWaitDoesNotCertifyExecution(t *testing.T) {
	ctx := t.Context()
	env := startReportEnv(t, "agent-r")
	const work = "wait-then-observation"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2CallWithWake(t, env.st, work, "lookup", store.CallWakeBatch)
	from := spv2.ServiceRef("lookup")
	send := func(p protocol.AsyncResultPayload) string {
		t.Helper()
		ack, err := doReport(t, env, work, id, from, p)
		if err != nil || !ack.Ledgered || ack.ItemID == "" {
			t.Fatalf("补报未入账: %+v err=%v", ack, err)
		}
		return ack.ItemID
	}
	send(acceptedReport("start", 1))
	env.srv.reconcileOverdueCalls(ctx, time.Now().Add(2*time.Hour), nil)
	if got := waitResume(t, env); got.Trigger.Kind != store.JudgmentTriggerKind || got.Report != nil {
		t.Fatalf("等待到期应单独生成判断: %+v", got)
	}
	observed := send(unknownReport("seen", 2))
	row, err := env.st.GetCall(ctx, id)
	if err != nil || row.Exec != store.CallExecUnknown || !row.RemoteMayContinue || row.ResultRef != observed {
		t.Fatalf("观察结果未保持未知: %+v err=%v", row, err)
	}
	const revisions = "SELECT count(*) FROM local_judgments WHERE revises_id IS NOT NULL"
	if n := countStoreV2Rows(t, env.st, revisions); n != 0 {
		t.Fatalf("结果未知时不应修订为已确认: %d", n)
	}
	final := send(doneReport("complete", 3))
	row, err = env.st.GetCall(ctx, id)
	if err != nil || row.Exec != store.CallExecDone || row.ResultRef != final || row.RemoteMayContinue {
		t.Fatalf("迟到的执行结果未得到确认: %+v err=%v", row, err)
	}
	if n := countStoreV2Rows(t, env.st, revisions); n != 1 {
		t.Fatalf("应仅修订一次: %d", n)
	}
	assertNoResume(t, env)
}

func TestObservationDoesNotReleaseOtherCalls(t *testing.T) {
	ctx := context.Background()
	env := startReportEnv(t, "agent-r")
	const work = "mixed"
	seedReportWork(t, env.st, work, "agent-r")
	a := seedV2CallWithWake(t, env.st, work, "lookup", store.CallWakeBatch)
	b := seedV2CallWithWake(t, env.st, work, "other", store.CallWakeBatch)
	from := spv2.ServiceRef("lookup")
	// owner_status 先回 unknown，不能当作最终观察。
	if err := env.st.SetCallState(ctx, a, store.CallObserveNotWaiting, store.CallExecUnknown, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := doReport(t, env, work, b, spv2.ServiceRef("other"), doneReport("known", 1)); err != nil {
		t.Fatal(err)
	}
	if wait, err := env.st.WaitingForResults(ctx, work); err != nil || !wait {
		t.Fatalf("仅有状态查询却释放了等待: %v %v", wait, err)
	}
	c := seedV2CallWithWake(t, env.st, work, "third", store.CallWakeBatch)
	p := unknownReport("observed", 1)
	if ack, err := doReport(t, env, work, a, from, p); err != nil || !ack.Ledgered {
		t.Fatalf("查询先到后未接收最终观察: %+v %v", ack, err)
	}
	if wait, err := env.st.WaitingForResults(ctx, work); err != nil || !wait {
		t.Fatalf("另一项仍在执行: %v %v", wait, err)
	}
	assertNoResume(t, env)
	ack, err := doReport(t, env, work, c, spv2.ServiceRef("third"), doneReport("done", 1))
	if err != nil {
		t.Fatal(err)
	}
	if got := waitResume(t, env); got.Trigger.Item != ack.ItemID {
		t.Fatal("最后一项完成时应通知一次")
	}
	assertNoResume(t, env)
}

func TestObservationLaterDefinitiveReport(t *testing.T) {
	ctx := context.Background()
	env := startReportEnv(t, "agent-r")
	const work = "later"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2CallWithWake(t, env.st, work, "lookup", store.CallWakeBatch)
	from := spv2.ServiceRef("lookup")
	if ack, err := doReport(t, env, work, id, from, unknownReport("unknown", 1)); err != nil || !ack.Ledgered {
		t.Fatalf("未记录首次观察: %+v %v", ack, err)
	}
	waitResume(t, env)
	waitEntryProgress(t, env)
	if err := env.st.UpdateStatus(ctx, work, spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	ack, err := doReport(t, env, work, id, from, doneReport("done", 2))
	if err != nil || !ack.Ledgered {
		t.Fatalf("真实结果无法归档: %+v %v", ack, err)
	}
	if _, err := doReport(t, env, work, id, from, unknownReport("regress", 3)); err == nil {
		t.Fatal("不确定的补报不应覆盖已确认结果")
	}
	row, err := env.st.GetCall(ctx, id)
	if err != nil || row.RemoteMayContinue || row.Exec != store.CallExecDone || row.ResultRef != ack.ItemID || row.Reason != "" {
		t.Fatalf("迟到的真实结果未保留: %+v %v", row, err)
	}
	assertNoResume(t, env)
	assertNoEntryProgress(t, env)
}

func TestObservationCorrectionWhileActive(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	const work = "corrected-active"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2CallWithWake(t, env.st, work, "lookup", store.CallWakeBatch)
	from := spv2.ServiceRef("lookup")
	first, err := doReport(t, env, work, id, from, unknownReport("unknown", 1))
	if err != nil || !first.Ledgered {
		t.Fatalf("未记录最终观察: %+v %v", first, err)
	}
	waitResume(t, env)
	waitEntryProgress(t, env)
	// 工具违反 final 约定又发来确定结果。收下证据，但不再触发一次推理或实况。
	later, err := doReport(t, env, work, id, from, doneReport("done", 2))
	if err != nil || !later.Ledgered || later.ItemID == first.ItemID {
		t.Fatalf("未收下更正: %+v %v", later, err)
	}
	if state := reportTriggerState(t, env, work, later.ItemID); state != "" {
		t.Fatalf("更正不应产生另一次触发: %s", state)
	}
	if _, exec, _, ref := callState(t, env.st, id); exec != store.CallExecDone || ref != later.ItemID {
		t.Fatalf("未保留最新证据: %q %s", exec, ref)
	}
	correction, err := doReport(t, env, work, id, from, doneReport("confirmed", 3))
	if err != nil || !correction.Ledgered || reportTriggerState(t, env, work, correction.ItemID) != "" {
		t.Fatalf("再次确认不应重复触发: %+v err=%v", correction, err)
	}
	assertNoResume(t, env)
	assertNoEntryProgress(t, env)
}

func TestObservationScope(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name, mode  string
		sync, final bool
	}{
		{"nonfinal", store.CallModeOnce, false, false},
		{"sync", store.CallModeOnce, true, true},
		{"resident", store.CallModeResident, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := startReportEnv(t, "agent-r")
			ensureStoreV2Work(t, env.st, tt.name, "agent-r")
			id, err := env.st.CreateCallWithOptions(ctx, tt.name, "lookup", "run", tt.mode, false, 0, 0,
				store.CallOptions{Wake: store.CallWakeBatch, Sync: tt.sync})
			if err != nil {
				t.Fatal(err)
			}
			p := unknownReport(tt.name, 1)
			p.Final = tt.final
			ack, err := doReport(t, env, tt.name, id, spv2.ServiceRef("lookup"), p)
			if err != nil || ack.Ledgered || ack.Status != "recorded" {
				t.Fatalf("只应保留消息: %+v err=%v", ack, err)
			}
			if obs, exec, _, ref := callState(t, env.st, id); obs != store.CallObserveWaiting || exec != store.CallExecCreated || ref != "" {
				t.Fatalf("不应推进账本: %s %s %s", obs, exec, ref)
			}
			assertNoResume(t, env)
		})
	}
}

func TestObservationPreviousReceipt(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	const work = "old"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2CallWithWake(t, env.st, work, "lookup", store.CallWakeBatch)
	p := unknownReport("old", 1)
	payload := &protocol.StorePayload{
		Work: work, Role: "tool", Kind: "tool_result", Content: p.Text, ClientItemID: "report:lookup:old",
		Report: &protocol.StoreReport{SourceService: "lookup", ReportID: p.ReportID, ReportSeq: 1, CallID: id,
			Phase: p.Phase, Final: true, RemoteItemID: p.ItemID},
	}
	if _, err := env.srv.recordStoreV2With(payload, storeV2Options{}); err == nil {
		t.Fatal("普通 store 入口不应允许此阶段")
	}
	first := savePreviousReceipt(t, env, work, id, p)
	ack, err := doReport(t, env, work, id, spv2.ServiceRef("lookup"), p)
	if err != nil || ack.Ledgered || ack.Status != "duplicate" || ack.ItemID != first.ItemID || ack.Seq != first.Seq {
		t.Fatalf("没有保留原回执: %+v err=%v", ack, err)
	}
	assertNoResume(t, env)
}
