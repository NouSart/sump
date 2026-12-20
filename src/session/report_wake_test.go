package session

// report_result 的唤醒策略（第三步 M2 S1b）：入账成功（非重复）后按调用行的
// wake（each / batch）评估唤醒，收口在 wakeAfterReport 一个函数里。
//
// 覆盖：each 每条非重复补报都建 report 触发并通知（含账本词表外的进展补报）；
// batch 仅当该 work 的在途调用全部终态才唤醒（在途时不建触发、不通知）；
// batch 下词表外进展补报遵循同一策略；策略按调用行各自评估（each 不受别的
// batch 在途调用影响）；终态 work 只入账不建触发；重放不重复建触发。

import (
	"context"
	"testing"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// seedV2CallWithWake 经 store 的开账入口落一条带唤醒策略的 call 行。
func seedV2CallWithWake(t *testing.T, st *store.Store, work, service, wake string) string {
	t.Helper()
	ensureStoreV2Work(t, st, work, "reasoner")
	id, err := st.CreateCallWithOptions(context.Background(), work, service, "run",
		store.CallModeOnce, false, 0, 0, store.CallOptions{Wake: wake})
	if err != nil {
		t.Fatalf("开账（wake=%s）: %v", wake, err)
	}
	return id
}

// reportTriggerState 读某条补报消息对应的 report 触发状态（空 = 未建）。
func reportTriggerState(t *testing.T, env *reportEnv, work, item string) string {
	t.Helper()
	state, _, err := env.st.GetTriggerState(context.Background(), work, "report", item)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// each：每条非重复补报（受理 / 进展 / 终态）都建 report 触发并通知；重放不重复建。
func TestReportWakeEachPersistsTrigger(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-we1", "agent-r")
	callID := seedV2CallWithWake(t, env.st, "w-we1", "shell", store.CallWakeEach)

	// 受理补报：建触发 + 通知。
	r1, err := doReport(t, env, "w-we1", callID, spv2.ServiceRef("shell"), acceptedReport("r1", 1))
	if err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)
	if state := reportTriggerState(t, env, "w-we1", r1.ItemID); state != store.TriggerStatePending {
		t.Fatalf("each 的受理补报应建 pending 触发: %q", state)
	}
	// 词表外进展补报：同样建触发 + 通知。
	r2, err := doReport(t, env, "w-we1", callID, spv2.ServiceRef("shell"), progressReport("r2", 2))
	if err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)
	if r2.Ledgered {
		t.Fatalf("进展补报不应推进账本: %+v", r2)
	}
	if state := reportTriggerState(t, env, "w-we1", r2.ItemID); state != store.TriggerStatePending {
		t.Fatalf("each 的进展补报应建 pending 触发: %q", state)
	}
	// 终态补报：建触发 + 通知。
	r3, err := doReport(t, env, "w-we1", callID, spv2.ServiceRef("shell"), doneReport("r3", 3))
	if err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)
	if state := reportTriggerState(t, env, "w-we1", r3.ItemID); state != store.TriggerStatePending {
		t.Fatalf("each 的终态补报应建 pending 触发: %q", state)
	}
	// 重放：不重复建触发、不再通知。
	before := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work='w-we1' AND trigger_kind='report'`)
	again, err := doReport(t, env, "w-we1", callID, spv2.ServiceRef("shell"), doneReport("r3", 3))
	if err != nil || again.Status != "duplicate" {
		t.Fatalf("重放应 duplicate: %+v err=%v", again, err)
	}
	after := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work='w-we1' AND trigger_kind='report'`)
	if after != before || before != 3 {
		t.Fatalf("重放不得重复建触发: %d → %d（期望 3 条）", before, after)
	}
	assertNoResume(t, env)
}

// batch：在途调用未全部终态时不建触发、不通知；最后一条终态补报才唤醒。
func TestReportWakeBatchWaitsAllTerminal(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wb1", "agent-r")
	c1 := seedV2CallWithWake(t, env.st, "w-wb1", "shell", store.CallWakeBatch)
	c2 := seedV2CallWithWake(t, env.st, "w-wb1", "timer", store.CallWakeBatch)

	// 第一条终态补报：另一个调用还在途 → 不建触发、不通知。
	r1, err := doReport(t, env, "w-wb1", c1, spv2.ServiceRef("shell"), doneReport("r1", 1))
	if err != nil {
		t.Fatal(err)
	}
	assertNoResume(t, env)
	if state := reportTriggerState(t, env, "w-wb1", r1.ItemID); state != "" {
		t.Fatalf("batch 在途时不得建触发: %q", state)
	}
	// 第二条终态补报：全部终态 → 建触发 + 通知（trigger.item 是本条消息）。
	r2, err := doReport(t, env, "w-wb1", c2, spv2.ServiceRef("timer"), doneReport("r2", 1))
	if err != nil {
		t.Fatal(err)
	}
	got := waitResume(t, env)
	if got.Trigger.Kind != "report" || got.Trigger.Item != r2.ItemID {
		t.Fatalf("batch 唤醒应指向最后一条补报消息: %+v（item=%s）", got.Trigger, r2.ItemID)
	}
	if state := reportTriggerState(t, env, "w-wb1", r2.ItemID); state != store.TriggerStatePending {
		t.Fatalf("batch 全部终态后应建 pending 触发: %q", state)
	}
	if state := reportTriggerState(t, env, "w-wb1", r1.ItemID); state != "" {
		t.Fatalf("被 batch 抑制的补报不得补建触发: %q", state)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work='w-wb1'`); n != 1 {
		t.Fatalf("batch 只应建一个触发: %d", n)
	}
}

// batch 下词表外的进展补报遵循同一策略：在途时不唤醒；全部终态后的进展补报唤醒。
func TestReportWakeBatchUnledgeredProgress(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wb2", "agent-r")
	callID := seedV2CallWithWake(t, env.st, "w-wb2", "batch", store.CallWakeBatch)

	// 在途时的进展补报：只入消息，不建触发、不通知。
	r1, err := doReport(t, env, "w-wb2", callID, spv2.ServiceRef("batch"), progressReport("r1", 1))
	if err != nil || r1.Ledgered {
		t.Fatalf("进展补报应 recorded + ledgered=false: %+v err=%v", r1, err)
	}
	assertNoResume(t, env)
	if state := reportTriggerState(t, env, "w-wb2", r1.ItemID); state != "" {
		t.Fatalf("batch 在途时的进展补报不得建触发: %q", state)
	}
	// 终态补报：全部终态 → 唤醒。
	r2, err := doReport(t, env, "w-wb2", callID, spv2.ServiceRef("batch"), doneReport("r2", 2))
	if err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)
	if state := reportTriggerState(t, env, "w-wb2", r2.ItemID); state != store.TriggerStatePending {
		t.Fatalf("batch 终态补报应建 pending 触发: %q", state)
	}
	// 全部终态之后又来一条进展补报（owner 迟到但非重复）：同一策略 → 唤醒。
	r3, err := doReport(t, env, "w-wb2", callID, spv2.ServiceRef("batch"), progressReport("r3", 3))
	if err != nil {
		t.Fatal(err)
	}
	got := waitResume(t, env)
	if got.Trigger.Item != r3.ItemID || got.Report == nil || got.Report.Phase != "progress" {
		t.Fatalf("终态后的进展补报应按同一策略唤醒: %+v", got)
	}
	if state := reportTriggerState(t, env, "w-wb2", r3.ItemID); state != store.TriggerStatePending {
		t.Fatalf("终态后的进展补报应建 pending 触发: %q", state)
	}
}

// 策略按调用行各自评估：each 调用的补报立即唤醒，不受同 work 其它 batch 在途调用影响。
func TestReportWakePolicyPerCallRow(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wm1", "agent-r")
	cEach := seedV2CallWithWake(t, env.st, "w-wm1", "shell", store.CallWakeEach)
	_ = seedV2CallWithWake(t, env.st, "w-wm1", "timer", store.CallWakeBatch)

	r1, err := doReport(t, env, "w-wm1", cEach, spv2.ServiceRef("shell"), doneReport("r1", 1))
	if err != nil {
		t.Fatal(err)
	}
	got := waitResume(t, env)
	if got.Trigger.Item != r1.ItemID {
		t.Fatalf("each 调用应立即唤醒: %+v", got)
	}
	if state := reportTriggerState(t, env, "w-wm1", r1.ItemID); state != store.TriggerStatePending {
		t.Fatalf("each 调用应建 pending 触发: %q", state)
	}
}

// 终态 work：只入账，不建触发、不通知（each 与 batch 都不唤醒）。
func TestReportWakeTerminalWorkNoTrigger(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wt1", "agent-r")
	callID := seedV2CallWithWake(t, env.st, "w-wt1", "shell", store.CallWakeEach)
	if err := env.st.UpdateStatus(context.Background(), "w-wt1", spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	res, err := doReport(t, env, "w-wt1", callID, spv2.ServiceRef("shell"), doneReport("r1", 1))
	if err != nil || res.Status != "recorded" {
		t.Fatalf("终态 work 的补报仍应入账: %+v err=%v", res, err)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work='w-wt1'`); n != 0 {
		t.Fatalf("终态 work 不得建触发: %d", n)
	}
	assertNoResume(t, env)
}

// 缺省策略（call_open 不带 wake）= each：与 M1 的通知行为等价，但经持久化路径。
func TestReportWakeDefaultIsEach(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-wd1", "agent-r")
	callID := seedV2Call(t, env.st, "w-wd1", "shell") // 老式开账：wake 列缺省
	res, err := doReport(t, env, "w-wd1", callID, spv2.ServiceRef("shell"), doneReport("r1", 1))
	if err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)
	if state := reportTriggerState(t, env, "w-wd1", res.ItemID); state != store.TriggerStatePending {
		t.Fatalf("缺省策略应按 each 建 pending 触发: %q", state)
	}
}
