package session

import (
	"testing"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// 在临时数据库模拟触发登记失败，验证消息、回执与调用状态不会部分提交。
func TestReportWakeRollback(t *testing.T) {
	for _, phase := range []string{"done", "outcome_unknown"} {
		t.Run(phase, func(t *testing.T) { testReportWakeRollback(t, phase) })
	}
}

func testReportWakeRollback(t *testing.T, phase string) {
	t.Helper()
	env := startReportEnv(t, "agent-r")
	const work = "wake-rollback"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2CallWithWake(t, env.st, work, "timer", store.CallWakeBatch)
	caller := spv2.ServiceRef("timer")
	if _, err := doReport(t, env, work, id, caller, acceptedReport("r1", 1)); err != nil {
		t.Fatal(err)
	}
	db := env.st.DB()
	var before int
	if err := db.QueryRow("SELECT count(*) FROM messages WHERE work_id=?", work).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER deny_test_wake BEFORE INSERT ON trigger_states
        WHEN NEW.trigger_kind='report' BEGIN SELECT RAISE(ABORT,'test wake fail'); END`); err != nil {
		t.Fatal(err)
	}
	done := doneReport("r2", 2)
	done.Phase = phase
	if _, err := doReport(t, env, work, id, caller, done); err == nil {
		t.Fatal("触发登记失败时不应返回成功")
	}
	assertNoResume(t, env)
	observe, exec, _, ref := callState(t, env.st, id)
	var messages, receipts, triggers int
	if err := db.QueryRow(`SELECT
        (SELECT count(*) FROM messages WHERE work_id=?),
        (SELECT count(*) FROM report_receipts WHERE work=? AND report_id='r2'),
        (SELECT count(*) FROM trigger_states WHERE work=? AND trigger_kind='report')`, work, work, work).Scan(&messages, &receipts, &triggers); err != nil {
		t.Fatal(err)
	}
	row, err := env.st.GetCall(t.Context(), id)
	if err != nil || row.Reason != "" || row.RemoteMayContinue {
		t.Fatalf("触发登记回滚后留下标记: %+v err=%v", row, err)
	}
	if observe != store.CallObserveWaiting || exec != store.CallExecRunning || ref != "" || before != messages || receipts != 0 || triggers != 0 {
		t.Fatalf("登记失败留下部分结果: %s %s %q messages=%d/%d receipts=%d triggers=%d", observe, exec, ref, before, messages, receipts, triggers)
	}
	if _, err := db.Exec("DROP TRIGGER deny_test_wake"); err != nil {
		t.Fatal(err)
	}
	ack, err := doReport(t, env, work, id, caller, done)
	if err != nil || !ack.Ledgered || ack.Status != "recorded" {
		t.Fatalf("原补报重新提交失败: %+v %v", ack, err)
	}
	if got := waitResume(t, env); got.Trigger.Item != ack.ItemID {
		t.Fatal("唤醒没有对应本次提交")
	}
	if replay, err := doReport(t, env, work, id, caller, done); err != nil || replay.Status != "duplicate" || replay.ItemID != ack.ItemID {
		t.Fatalf("重复提交异常: %+v %v", replay, err)
	}
	assertNoResume(t, env)
}
