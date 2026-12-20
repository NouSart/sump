package session

// 同步调用的补报鉴权（M2 S1c-1）：该 work 的 agent 可为 sync=true 的调用补报并入账
// （与工具直报同一路径：推进 calls、写消息、唤醒通知）；异步调用仍只认受理方工具，
// 其它来源一律 permission_denied 且零副作用。

import (
	"context"
	"testing"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// seedSyncCall 开一个 sync=true 的调用（agent 在本步内执行的同步工具）。
func seedSyncCall(t *testing.T, st *store.Store, work, service, action string) string {
	t.Helper()
	ensureStoreV2Work(t, st, work, "reasoner")
	id, err := st.CreateCallWithOptions(context.Background(), work, service, action,
		store.CallModeOnce, false, 0, 0, store.CallOptions{Sync: true})
	if err != nil {
		t.Fatalf("开同步调用失败: %v", err)
	}
	return id
}

// TestReportResultAgentSyncAccepted 该 work 的 agent（agent 或 service 身份、ID 与
// works.agent_id 一致）为同步调用补报：入账、推进 calls、通知照常。
func TestReportResultAgentSyncAccepted(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-sync-ok", "agent-r")

	// agent 身份补报终态：与工具直报完全同路。
	callID := seedSyncCall(t, env.st, "w-sync-ok", "files", "read")
	res, err := doReport(t, env, "w-sync-ok", callID, spv2.AgentRef("agent-r"), doneReport("r1", 1))
	if err != nil {
		t.Fatalf("agent 为同步调用补报应成功: %v", err)
	}
	if res.Status != "recorded" || !res.Ledgered {
		t.Fatalf("应 recorded 且推进账本: %+v", res)
	}
	observe, exec, phase, resultRef := callState(t, env.st, callID)
	if observe != store.CallObserveClosed || exec != store.CallExecDone ||
		phase != store.CallPhaseDone || resultRef != res.ItemID {
		t.Fatalf("同步补报应关闭调用并指向本次消息，实际 (%s,%s,%s,%s)", observe, exec, phase, resultRef)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE kind='tool_result'`); n != 1 {
		t.Fatalf("应写一条 tool 消息，实际 %d", n)
	}
	p := waitResume(t, env)
	if p.Work != "w-sync-ok" || p.Report == nil || p.Report.CallID != callID || p.Report.SourceService != "agent-r" {
		t.Fatalf("入账后应照常通知 agent（来源=补报方）: %+v", p)
	}

	// service 身份但 ID 是该 work 的 agent：同样放行（身份按 ID 与账本核对）。
	call2 := seedSyncCall(t, env.st, "w-sync-ok", "files", "read")
	res2, err := doReport(t, env, "w-sync-ok", call2, spv2.ServiceRef("agent-r"), doneReport("r2", 1))
	if err != nil || res2.Status != "recorded" {
		t.Fatalf("agent 以 service 身份补报同步调用应成功: %+v err=%v", res2, err)
	}
	waitResume(t, env)

	// 受理方工具为同步调用补报：原有通道不受影响。
	call3 := seedSyncCall(t, env.st, "w-sync-ok", "files", "read")
	if _, err := doReport(t, env, "w-sync-ok", call3, spv2.ServiceRef("files"), doneReport("r3", 1)); err != nil {
		t.Fatalf("受理方工具补报同步调用应不受影响: %v", err)
	}
	waitResume(t, env)
}

// TestReportResultAgentAsyncDenied agent 为异步调用补报被拒且零副作用；
// 无关服务 / 别的 work 的 agent 为同步调用补报同样被拒。
func TestReportResultAgentAsyncDenied(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-sync-deny", "agent-r")
	seedReportWork(t, env.st, "w-sync-other", "agent-x")

	cases := []struct {
		name   string
		callID string
		from   spv2.Ref
	}{
		{"agent 补报异步调用", seedV2Call(t, env.st, "w-sync-deny", "shell"), spv2.AgentRef("agent-r")},
		{"agent 以 service 身份补报异步调用", seedV2Call(t, env.st, "w-sync-deny", "shell"), spv2.ServiceRef("agent-r")},
		{"无关服务补报同步调用", seedSyncCall(t, env.st, "w-sync-deny", "files", "read"), spv2.ServiceRef("timer")},
		{"别的 work 的 agent 补报同步调用", seedSyncCall(t, env.st, "w-sync-deny", "files", "read"), spv2.AgentRef("agent-x")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := doReport(t, env, "w-sync-deny", tc.callID, tc.from, doneReport("r-"+tc.callID, 1))
			if !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("应 permission_denied，实际 %v", err)
			}
			observe, exec, _, _ := callState(t, env.st, tc.callID)
			if observe != store.CallObserveWaiting || exec != store.CallExecCreated {
				t.Fatalf("被拒补报不得推进 call，实际 (%s,%s)", observe, exec)
			}
			if got := callRemote(t, env.st, tc.callID); got != "" {
				t.Fatalf("被拒补报不得回填句柄，实际 %q", got)
			}
		})
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 0 {
		t.Fatalf("被拒补报不得写消息，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
		t.Fatalf("被拒补报不得写 receipt，实际 %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM store_receipts`); n != 0 {
		t.Fatalf("被拒补报不得写 store 回执，实际 %d", n)
	}
	assertNoResume(t, env)
}

// TestReportResultSyncReplay 同步补报的重放语义与工具直报一致：同键同载荷 duplicate。
func TestReportResultSyncReplay(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-sync-replay", "agent-r")
	callID := seedSyncCall(t, env.st, "w-sync-replay", "files", "read")
	p := doneReport("r1", 1)
	first, err := doReport(t, env, "w-sync-replay", callID, spv2.AgentRef("agent-r"), p)
	if err != nil {
		t.Fatal(err)
	}
	waitResume(t, env)
	again, err := doReport(t, env, "w-sync-replay", callID, spv2.AgentRef("agent-r"), p)
	if err != nil || again.Status != "duplicate" || again.ItemID != first.ItemID {
		t.Fatalf("重放应 duplicate 且指向同一行: %+v err=%v（首次 %+v）", again, err, first)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages`); n != 1 {
		t.Fatalf("重放不得写第二条消息，实际 %d", n)
	}
	assertNoResume(t, env)
}
