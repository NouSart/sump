package session

// tool_result 实况的会话侧唯一责任点（M2 边界 3，progress_push.go）：
//   - 异步调用的非重复终态补报入账后，向 work 的入口推**恰好一条** tool_result；
//     中间态（accepted）不推；同键重放（duplicate）不再推；
//   - 同步调用的补报来自 reasoner（它自己推实况），session 不再推；
//   - 入口在名册上没声明 progress 就不推（负向对照用入口指标取证）；
//   - 本地判断（等待到期/执行未知）不是工具结果，不推实况、不写 tool_result。

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// waitEntryProgress 等假入口收到一条实况（Fire 是后台一跳，留足余量）。
func waitEntryProgress(t *testing.T, env *reportEnv) progressPayload {
	t.Helper()
	select {
	case p := <-env.entryProgress:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("假入口未收到 tool_result 实况")
		return progressPayload{}
	}
}

// assertNoEntryProgress 断言短时间内没有实况到达。
func assertNoEntryProgress(t *testing.T, env *reportEnv) {
	t.Helper()
	select {
	case p := <-env.entryProgress:
		t.Fatalf("不应推送实况，却收到: %+v", p)
	case <-time.After(300 * time.Millisecond):
	}
}

// assertEntryGotNoProgressCall 用入口服务端指标取证：没有 progress 入站
// （入口没声明 progress 时 session 误推也会留下指标）。
func assertEntryGotNoProgressCall(t *testing.T, env *reportEnv) {
	t.Helper()
	for _, m := range env.entry.Metrics().Snapshot() {
		if m.Name == "sump_requests_total" && m.Value > 0 && m.Labels["method"] == "progress" {
			t.Fatalf("入口未声明 progress，session 不该推实况: %+v", m)
		}
	}
}

// TestReportProgressAsyncFinalPushedOnce 异步终态补报：恰好一条 tool_result 实况，
// 内容与落库消息同源；accepted 不推；同键重放不再推。
func TestReportProgressAsyncFinalPushedOnce(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-pg1", "agent-r")
	callID := seedV2Call(t, env.st, "w-pg1", "shell")

	// 中间态（accepted）：入账照常，但不推实况。
	if _, err := doReport(t, env, "w-pg1", callID, spv2.ServiceRef("shell"), acceptedReport("r1", 1)); err != nil {
		t.Fatalf("受理补报失败: %v", err)
	}
	waitResume(t, env)
	assertNoEntryProgress(t, env)

	// 终态（done, final）：入账后推恰好一条 tool_result。
	res, err := doReport(t, env, "w-pg1", callID, spv2.ServiceRef("shell"), doneReport("r2", 2))
	if err != nil || res.Status != "recorded" {
		t.Fatalf("终态补报应 recorded: %+v err=%v", res, err)
	}
	waitResume(t, env)
	p := waitEntryProgress(t, env)
	if p.Kind != "tool_result" || p.Content != "命令完成" || p.Seq != res.Seq {
		t.Fatalf("实况应与落库消息同源（kind/content/seq）: %+v（seq 期望 %d）", p, res.Seq)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(p.Meta), &meta); err != nil {
		t.Fatalf("实况 meta 应是 JSON: %q", p.Meta)
	}
	if meta["call_id"] != callID || meta["tool"] != "shell" || meta["phase"] != "done" {
		t.Fatalf("实况 meta 应带调用归属: %+v", meta)
	}
	assertNoEntryProgress(t, env)

	// 同键同载荷重放：duplicate，不写第二条消息、不再推实况。
	again, err := doReport(t, env, "w-pg1", callID, spv2.ServiceRef("shell"), doneReport("r2", 2))
	if err != nil || again.Status != "duplicate" {
		t.Fatalf("同键重放应 duplicate: %+v err=%v", again, err)
	}
	assertNoEntryProgress(t, env)
}

// TestReportProgressSyncNotPushed 同步调用的补报（reasoner 补报）：session 不推实况
// ——同步 tool_result 由 reasoner 自己推一次，两侧不重叠。
func TestReportProgressSyncNotPushed(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-pg2", "agent-r")
	callID := seedSyncCall(t, env.st, "w-pg2", "files", "read")

	res, err := doReport(t, env, "w-pg2", callID, spv2.AgentRef("agent-r"), doneReport("r1", 1))
	if err != nil || res.Status != "recorded" {
		t.Fatalf("同步补报应 recorded: %+v err=%v", res, err)
	}
	waitResume(t, env)
	assertNoEntryProgress(t, env)
	assertEntryGotNoProgressCall(t, env)
}

// TestReportProgressEntryWithoutProgressNotPushed 入口没声明 progress：不推。
func TestReportProgressEntryWithoutProgressNotPushed(t *testing.T) {
	env := startReportEnvEntry(t, "agent-r", false)
	seedReportWork(t, env.st, "w-pg3", "agent-r")
	callID := seedV2Call(t, env.st, "w-pg3", "shell")

	if _, err := doReport(t, env, "w-pg3", callID, spv2.ServiceRef("shell"), doneReport("r1", 1)); err != nil {
		t.Fatalf("终态补报失败: %v", err)
	}
	waitResume(t, env)
	assertNoEntryProgress(t, env)
	assertEntryGotNoProgressCall(t, env)
}

// 去合成后等待到期只写本地判断并通过 judgment 触发唤醒：session 不得把判断推成
// tool_result 实况（入口零 progress），calls 行保持原值，连续两轮都不推。
func TestReconcileWaitExpiredDoesNotPushToolProgress(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-pg-timeout"
	_, resp := seedExpiredStepWithCalls(t, env, work)
	ctx := context.Background()
	callID := resp.Calls[0].CallID

	env.srv.nowFn = func() time.Time { return time.Now().Add(61 * time.Second) }
	env.srv.reconcileLedger(ctx)

	select {
	case p := <-env.entryProgress:
		t.Fatalf("本地判断不得推成 tool_result 实况: %+v", p)
	case <-time.After(300 * time.Millisecond):
	}
	got := waitReconcileResume(t, env)
	if got.Trigger.Kind != "judgment" || got.Report != nil {
		t.Fatalf("应以 judgment 触发唤醒且不携带工具报告: %+v", got)
	}
	if observe, exec, phase, resultRef := callState(t, env.st, callID); observe != store.CallObserveWaiting || exec != store.CallExecCreated || phase != "" || resultRef != "" {
		t.Fatalf("去合成后 calls 不得被推成终态: (%s,%s,%s,%s)", observe, exec, phase, resultRef)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 0 {
		t.Fatalf("判断不得写 report_receipts: %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 0 {
		t.Fatalf("判断不得写 tool_result 消息: %d", n)
	}
	assertNoBusinessCalls(t, env)

	// 第二轮对账：判断幂等，仍不推任何工具实况。
	env.srv.reconcileLedger(ctx)
	select {
	case p := <-env.entryProgress:
		t.Fatalf("第二轮对账也不应推实况: %+v", p)
	case <-time.After(300 * time.Millisecond):
	}
	drainResumes(env)
}
