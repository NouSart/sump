package session

// 账本对账（M2 S1c-2）的 session 层测试：真 WS + 真 SQLite + 设置中心替身，
// 「当前时间」经 nowFn 注入推进。
//
// 硬边界的取证：假设置中心里同时注册假 agent 与假业务工具（shell / files / mcp /
// timer / batch），业务工具的服务端指标记录**全部**入站 call（含未知 method 与
// hello 握手）——对账后断言业务工具零入站、agent 只收到 resume。
//
// 本文件覆盖规则 a / a′（过期租约与提交后崩溃的补派发、受理超时标败）；
// b / c / d / e / f 的用例在各自小节追加。

import (
	"context"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// reconcileEnv 是对账测试环境：session + 假 agent（捕获 resume）+ 假业务工具
// + 假入口 frontend（捕获 progress 实况；对账的超时终态按 M2 边界 3 由 session 推）。
type reconcileEnv struct {
	srv           *Server
	st            *store.Store
	resumes       chan protocol.ResumePayload
	agent         *service.Service
	tools         map[string]*service.Service
	entry         *service.Service
	entryProgress chan progressPayload
}

// startReconcileEnv 起 session、假 agent（agent-r）与五个假业务工具，全部注册进
// 同一个设置中心替身。业务工具的 run / read 等 method 若被调用会直接判失败；
// 服务端指标另兜住未知 method 的入站（sump_request_bytes 对每个入站 call 都观测）。
func startReconcileEnv(t *testing.T) *reconcileEnv {
	t.Helper()
	sc := startStubCenter(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(Config{
		Listen: "127.0.0.1:0", Center: sc.URL(), Store: st, DBPath: "test-reconcile.db",
		HeartbeatInterval: 200 * time.Millisecond,
		// 显式严格模式：入站 hello 必须验签，帧的 from.id 必须等于连接身份。
		AuthMode: "strict", KeyFile: "-", EnrollFile: testEnrollFile(t),
	}, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	env := &reconcileEnv{srv: srv, st: st, resumes: make(chan protocol.ResumePayload, 32), tools: map[string]*service.Service{}}

	env.agent = service.New(service.Config{
		Name: "agent-r", Listen: "127.0.0.1:0", Center: sc.URL(), SecretFile: "-",
		KeyFile: "-", // 只放内存：测试不落 data/keys
		Logger:  log.New(io.Discard, "", 0),
	})
	env.agent.HandleNative(spv2.Method{
		Name: "resume", Input: map[string]any{"type": "object"},
	}, func(_ context.Context, call *spv2.Call) error {
		var p protocol.ResumePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		env.resumes <- p
		return call.Reply(map[string]any{"ok": true})
	})
	if err := env.agent.Start(ctx); err != nil {
		t.Fatalf("启动假 agent: %v", err)
	}
	t.Cleanup(env.agent.Shutdown)
	waitRosterName(t, srv, "agent-r")

	for _, name := range []string{"shell", "files", "mcp", "timer", "batch"} {
		tool := service.New(service.Config{
			Name: name, Listen: "127.0.0.1:0", Center: sc.URL(), SecretFile: "-",
			KeyFile: "-", // 只放内存：测试不落 data/keys
			Logger:  log.New(io.Discard, "", 0),
		})
		for _, action := range []string{"run", "read", "write", "list", "call", "sleep", "deliver", "progress"} {
			tool.HandleNative(spv2.Method{
				Name: action, Input: map[string]any{"type": "object"},
			}, func(_ context.Context, call *spv2.Call) error {
				t.Errorf("对账越界：session 向业务工具 %s 发出了 %s 调用", name, call.Frame.Method)
				return call.ReplyError(spv2.CodeInternal, "对账不得调用业务工具", false, nil)
			})
		}
		if err := tool.Start(ctx); err != nil {
			t.Fatalf("启动假工具 %s: %v", name, err)
		}
		t.Cleanup(tool.Shutdown)
		env.tools[name] = tool
		waitRosterName(t, srv, name)
	}

	// 假入口 frontend：不是业务工具——对账生成可见超时终态后按 M2 边界 3 向入口
	// 推一条 tool_result 实况（progress_push.go），这里捕获供断言；除 progress 外
	// 的任何动作（deliver / 业务方法）仍属越界，调到即失败。
	env.entryProgress = make(chan progressPayload, 32)
	env.entry = service.New(service.Config{
		Name: "frontend", Listen: "127.0.0.1:0", Center: sc.URL(), SecretFile: "-",
		KeyFile: "-", // 只放内存：测试不落 data/keys
		Logger:  log.New(io.Discard, "", 0),
	})
	env.entry.HandleNative(spv2.Method{
		Name: "progress", Input: map[string]any{"type": "object"},
	}, func(_ context.Context, call *spv2.Call) error {
		var p progressPayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		env.entryProgress <- p
		return call.Reply(map[string]any{"accepted": true})
	})
	for _, action := range []string{"run", "read", "write", "list", "call", "sleep", "deliver"} {
		env.entry.HandleNative(spv2.Method{
			Name: action, Input: map[string]any{"type": "object"},
		}, func(_ context.Context, call *spv2.Call) error {
			t.Errorf("对账越界：session 向入口 frontend 发出了 %s 调用（只允许 progress 实况）", call.Frame.Method)
			return call.ReplyError(spv2.CodeInternal, "对账只向入口推实况", false, nil)
		})
	}
	if err := env.entry.Start(ctx); err != nil {
		t.Fatalf("启动假入口 frontend: %v", err)
	}
	t.Cleanup(env.entry.Shutdown)
	waitRosterName(t, srv, "frontend")
	return env
}

// assertNoBusinessCalls 断言 session 没有向任何业务工具发出调用：服务端指标
// sump_request_bytes 对每个入站 call（含未知 method / hello）都记一次，零观测
// = 零入站。agent 侧只允许 hello（传输握手）与 resume。
func assertNoBusinessCalls(t *testing.T, env *reconcileEnv) {
	t.Helper()
	for name, tool := range env.tools {
		for _, m := range tool.Metrics().Snapshot() {
			if (m.Name == "sump_request_bytes" && m.Count > 0) || (m.Name == "sump_requests_total" && m.Value > 0) {
				t.Fatalf("对账越界：业务工具 %s 收到入站调用: %+v", name, m)
			}
		}
	}
	for _, m := range env.agent.Metrics().Snapshot() {
		if m.Name == "sump_requests_total" && m.Value > 0 {
			if method := m.Labels["method"]; method != "resume" && method != "hello" {
				t.Fatalf("agent 只应收 resume，实际收到 %s: %+v", method, m)
			}
		}
	}
	// 入口不是业务工具：只允许 progress 实况（M2 边界 3 的超时终态推送）与握手。
	for _, m := range env.entry.Metrics().Snapshot() {
		if m.Name == "sump_requests_total" && m.Value > 0 {
			if method := m.Labels["method"]; method != "progress" && method != "hello" {
				t.Fatalf("入口只应收 progress 实况，实际收到 %s: %+v", method, m)
			}
		}
	}
}

// seedReconcileWork 登记 work（agent=agent-r）+ 任务 + 一条触发消息，返回 item id。
func seedReconcileWork(t *testing.T, env *reconcileEnv, work string) string {
	t.Helper()
	seedReportWork(t, env.st, work, "agent-r")
	task, err := env.st.OpenTask("conv-"+work, "对账任务")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.LinkWorkTask(context.Background(), work, task.ID); err != nil {
		t.Fatal(err)
	}
	return insertContextBaseMessage(t, env.st, work, task.ID, "user", "user", "触发", "", 1)
}

// reconcileStepOpen / reconcileStepCommitCalls 以 agent-r 身份打共享实现。
func reconcileStepOpen(t *testing.T, env *reconcileEnv, work, kind, item string) (protocol.StepOpenResponse, error) {
	t.Helper()
	body, err := protocol.EncodePayload(protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}})
	if err != nil {
		t.Fatal(err)
	}
	c := testCaller(work, spv2.AgentRef("agent-r"))
	c.idempotencyKey = "dispatch:" + spv2.NewID()
	out, err := env.srv.stepOpen(context.Background(), body, c)
	if err != nil {
		return protocol.StepOpenResponse{}, err
	}
	return out.(protocol.StepOpenResponse), nil
}

func reconcileStepCommitCalls(t *testing.T, env *reconcileEnv, work, kind, item, claim string, calls []protocol.LLMToolCall) protocol.StepCommitResponse {
	t.Helper()
	body, err := protocol.EncodePayload(protocol.StepCommitRequest{
		Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}, ClaimID: claim,
		Outcome: protocol.StepOutcome{Calls: &protocol.StepCalls{ToolCalls: calls}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := testCaller(work, spv2.AgentRef("agent-r"))
	c.idempotencyKey = "dispatch:" + claim
	out, err := env.srv.stepCommit(context.Background(), body, c)
	if err != nil {
		t.Fatalf("step_commit(calls): %v", err)
	}
	return out.(protocol.StepCommitResponse)
}

// seedExpiredStepWithCalls 走完整链路造出「running 租约已过期 + 已开账未受理调用」：
// step_open → step_commit(calls)（触发 completed）→ 置回 pending → 以极短租约重新认领。
// 返回触发 item 与开账回执。
func seedExpiredStepWithCalls(t *testing.T, env *reconcileEnv, work string) (string, protocol.StepCommitResponse) {
	t.Helper()
	item := seedReconcileWork(t, env, work)
	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil {
		t.Fatal(err)
	}
	input, err := protocol.EncodePayload(map[string]any{"command": "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	resp := reconcileStepCommitCalls(t, env, work, "user", item, open.ClaimID, []protocol.LLMToolCall{
		{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"echo hi"}`, Input: input},
	})
	ctx := context.Background()
	if err := env.st.SetTriggerState(ctx, work, "user", item, store.TriggerStatePending, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.ClaimTrigger(ctx, work, "user", item, time.Millisecond, time.Now()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // 让极短租约确定过期
	return item, resp
}

// triggerRow 读一条触发行（对账断言用）。
func triggerRow(t *testing.T, st *store.Store, work, kind, item string) store.TriggerStateRow {
	t.Helper()
	rows, err := st.ListTriggerStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Work == work && r.TriggerKind == kind && r.TriggerItem == item {
			return r
		}
	}
	t.Fatalf("触发行不存在: %s/%s/%s", work, kind, item)
	return store.TriggerStateRow{}
}

// waitReconcileResume / assertNoReconcileResume 与 report 测试同口径。
func waitReconcileResume(t *testing.T, env *reconcileEnv) protocol.ResumePayload {
	t.Helper()
	select {
	case p := <-env.resumes:
		return p
	case <-time.After(5 * time.Second):
		t.Fatal("假 agent 未收到 resume")
		return protocol.ResumePayload{}
	}
}

func assertNoReconcileResume(t *testing.T, env *reconcileEnv) {
	t.Helper()
	select {
	case p := <-env.resumes:
		t.Fatalf("不应唤醒 agent，却收到: %+v", p)
	case <-time.After(300 * time.Millisecond):
	}
}

// 规则 a：过期租约 + 未受理调用且受理期限未过 → 记一次补派发、重新打开为待处理并唤醒；
// step_open 以 redispatch 阶段返回原 call_id / 服务 / 动作 / input；
// session 全程没有向任何业务工具发出调用；本次领取的 A2A 消息回队。
func TestReconcileExpiredLeaseRedispatch(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-a1"
	item, resp := seedExpiredStepWithCalls(t, env, work)
	ctx := context.Background()

	// 本触发领取一条 A2A 消息（租约已过期），对账应先回队。
	m := postStepA2A(t, env.st, work, "agent-r", "同伴消息")
	if _, err := env.st.ClaimA2AForStep(ctx, work, "user", item, "agent-r", time.Millisecond, time.Now()); err != nil {
		t.Fatal(err)
	}

	env.srv.nowFn = func() time.Time { return time.Now().Add(5 * time.Second) }
	env.srv.reconcileLedger(ctx)

	got := waitReconcileResume(t, env)
	if got.Work != work || got.Trigger.Kind != "user" || got.Trigger.Item != item || got.Phase != "reason" {
		t.Fatalf("补派发应唤醒同一触发（phase=reason）: %+v", got)
	}
	row := triggerRow(t, env.st, work, "user", item)
	if row.State != store.TriggerStatePending || row.RedispatchCount != 1 || row.LeaseUntil != "" {
		t.Fatalf("应重新打开为待处理并计数 1: %+v", row)
	}
	if state := workMsgState(t, env.st, m.ID); state != store.WorkMsgPending {
		t.Fatalf("过期领取的 A2A 消息应回队: %q", state)
	}
	assertNoBusinessCalls(t, env)

	// 重新打开的触发经 step_open 返回 redispatch 与正确内容。
	again, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Claimed || again.Phase != "redispatch" || len(again.Redispatch) != 1 {
		t.Fatalf("应 phase=redispatch 带 1 个补派发项: %+v", again)
	}
	r := again.Redispatch[0]
	if r.CallID != resp.Calls[0].CallID || r.Service != "shell" || r.Action != "run" || len(r.Input) == 0 {
		t.Fatalf("补派发项应与开账一致: %+v（期望 call_id=%s）", r, resp.Calls[0].CallID)
	}
	assertNoBusinessCalls(t, env)
}

// 规则 a：受理期限已过 → 为未受理调用写 wait_expired 本地判断并唤醒 judgment 触发，
// 触发收口 completed；不合成工具终态、不写 report_receipts/tool_result、不改 calls 行。
func TestReconcileExpiredLeaseAcceptTimeout(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-a2"
	item, resp := seedExpiredStepWithCalls(t, env, work)
	ctx := context.Background()
	callID := resp.Calls[0].CallID

	env.srv.nowFn = func() time.Time { return time.Now().Add(61 * time.Second) }
	env.srv.reconcileLedger(ctx)

	got := waitReconcileResume(t, env)
	if got.Work != work || got.Trigger.Kind != "judgment" || got.Report != nil || got.Trigger.Item == "" {
		t.Fatalf("等待到期应以 judgment 触发唤醒（不携带工具报告）: %+v", got)
	}
	j, found, err := env.st.GetJudgment(ctx, work, got.Trigger.Item)
	if err != nil || !found {
		t.Fatalf("judgment 触发 item 应指向 local_judgments 权威行: found=%v err=%v", found, err)
	}
	if j.Kind != store.JudgmentKindWaitExpired || j.CallID != callID || j.PolicyKey != "call.accept_timeout_ms" || j.PolicyValue != "60000" || j.RevisesID != "" || j.Producer != "session" {
		t.Fatalf("wait_expired 判断字段不对: %+v", j)
	}
	if _, err := store.ParseJudgmentBasis(j.BasisJSON); err != nil {
		t.Fatalf("basis_json 应带类别: %v", err)
	}
	// calls 行保持 created 原值（未受理、未标败、未关闭）。
	observe, exec, phase, resultRef := callState(t, env.st, callID)
	if observe != store.CallObserveWaiting || exec != store.CallExecCreated || phase != "" || resultRef != "" {
		t.Fatalf("去合成后 calls 不得被改写: (%s,%s,%s,%s)", observe, exec, phase, resultRef)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 0 {
		t.Fatalf("不得写工具回执: %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 0 {
		t.Fatalf("不得写 tool_result 消息: %d", n)
	}
	select {
	case p := <-env.entryProgress:
		t.Fatalf("本地判断不得推成 tool_result 实况: %+v", p)
	default:
	}
	// 触发收口 completed；judgment 触发同事务登记且 pending。
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleted {
		t.Fatalf("等待到期收口后触发应 completed: %+v", row)
	}
	if row := triggerRow(t, env.st, work, "judgment", j.JudgmentID); row.State != store.TriggerStatePending {
		t.Fatalf("judgment 触发应 pending: %+v", row)
	}
	assertNoBusinessCalls(t, env)

	// 下一轮：calls 仍是 created，但已完成 accept_timeout 判断的触发不得被 a′ 重新打开。
	env.srv.reconcileLedger(ctx)
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleted || row.RedispatchCount != 0 {
		t.Fatalf("已作出等待到期判断的 completed 触发不得被重新打开: %+v", row)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("重复对账不得新增判断: %d", n)
	}
}

// 规则 a：补派发达到上限（3 次）后转为超时报告（受理期限未过也标败），不再重发。
func TestReconcileRedispatchCapBecomesTimeout(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-a3"
	item, resp := seedExpiredStepWithCalls(t, env, work)
	ctx := context.Background()
	env.srv.nowFn = func() time.Time { return time.Now().Add(5 * time.Second) }

	// 三轮：每轮补派发后 agent 认领又崩溃（极短租约过期），计数 1→2→3。
	for i := 1; i <= 3; i++ {
		env.srv.reconcileLedger(ctx)
		waitReconcileResume(t, env)
		if row := triggerRow(t, env.st, work, "user", item); row.RedispatchCount != i || row.State != store.TriggerStatePending {
			t.Fatalf("第 %d 轮应计数 %d 且 pending: %+v", i, i, row)
		}
		if _, err := env.st.ClaimTrigger(ctx, work, "user", item, time.Millisecond, time.Now()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // 让极短租约确定过期
	}
	// 第四轮：达上限 → wait_expired 本地判断（不合成工具终态），触发 completed，计数不再增长。
	env.srv.reconcileLedger(ctx)
	got := waitReconcileResume(t, env)
	if got.Trigger.Kind != "judgment" || got.Report != nil {
		t.Fatalf("达上限应转本地判断唤醒: %+v", got)
	}
	j, found, err := env.st.GetJudgment(ctx, work, got.Trigger.Item)
	if err != nil || !found {
		t.Fatalf("judgment 触发 item 应指向权威判断: found=%v err=%v", found, err)
	}
	if j.Kind != store.JudgmentKindWaitExpired || j.PolicyKey != "redispatch_cap" || j.PolicyValue != "3" || j.CallID != resp.Calls[0].CallID {
		t.Fatalf("补派发上限判断字段不对: %+v", j)
	}
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleted || row.RedispatchCount != 3 {
		t.Fatalf("达上限后应 completed 且计数停在 3: %+v", row)
	}
	if observe, exec, phase, resultRef := callState(t, env.st, resp.Calls[0].CallID); observe != store.CallObserveWaiting || exec != store.CallExecCreated || phase != "" || resultRef != "" {
		t.Fatalf("去合成后 calls 应保持 created 原值: (%s,%s,%s,%s)", observe, exec, phase, resultRef)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 0 {
		t.Fatalf("不得写工具回执: %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != 0 {
		t.Fatalf("不得写 tool_result 消息: %d", n)
	}
	assertNoBusinessCalls(t, env)
}

// 规则 a：没有未受理调用的过期触发 → 直接重新打开为待处理并唤醒（不计数）。
func TestReconcileExpiredLeaseNoCallsReopens(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-a4"
	item := seedReconcileWork(t, env, work)
	ctx := context.Background()
	if _, err := env.st.ClaimTrigger(ctx, work, "user", item, time.Millisecond, time.Now()); err != nil {
		t.Fatal(err)
	}
	env.srv.nowFn = func() time.Time { return time.Now().Add(5 * time.Second) }
	env.srv.reconcileLedger(ctx)

	got := waitReconcileResume(t, env)
	if got.Trigger.Kind != "user" || got.Trigger.Item != item || got.Phase != "reason" {
		t.Fatalf("应重新唤醒同一触发: %+v", got)
	}
	row := triggerRow(t, env.st, work, "user", item)
	if row.State != store.TriggerStatePending || row.RedispatchCount != 0 {
		t.Fatalf("应 pending 且不计数: %+v", row)
	}
	// 重新打开后 step_open 正常认领为 reason（没有未受理调用）。
	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil || !open.Claimed || open.Phase != "reason" || len(open.Redispatch) != 0 {
		t.Fatalf("应 phase=reason: %+v err=%v", open, err)
	}
	assertNoBusinessCalls(t, env)
}

// 规则 a′：step_commit(calls) 已落账但派发前崩溃（触发 completed、调用未受理）：
// 受理期限内不动；过期后补派发重新打开（redispatch）；补派发后再崩溃 → 超时标败。
func TestReconcileCompletedUnacceptedRedispatchThenTimeout(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-a5"
	item := seedReconcileWork(t, env, work)
	ctx := context.Background()
	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil {
		t.Fatal(err)
	}
	input, _ := protocol.EncodePayload(map[string]any{"command": "echo hi"})
	resp := reconcileStepCommitCalls(t, env, work, "user", item, open.ClaimID, []protocol.LLMToolCall{
		{ID: "tc-1", Name: "shell__run", Arguments: `{"command":"echo hi"}`, Input: input},
	})

	// 受理期限内：不动、不唤醒（派发可能正在进行）。
	env.srv.nowFn = func() time.Time { return time.Now().Add(5 * time.Second) }
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleted || row.RedispatchCount != 0 {
		t.Fatalf("期限内不得改写: %+v", row)
	}

	// 期限已过：补派发重新打开为待处理并唤醒；step_open 返回 redispatch。
	env.srv.nowFn = func() time.Time { return time.Now().Add(61 * time.Second) }
	env.srv.reconcileLedger(ctx)
	got := waitReconcileResume(t, env)
	if got.Trigger.Kind != "user" || got.Trigger.Item != item {
		t.Fatalf("应唤醒同一触发补派发: %+v", got)
	}
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStatePending || row.RedispatchCount != 1 {
		t.Fatalf("应重新打开并计数 1: %+v", row)
	}
	again, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil || again.Phase != "redispatch" || len(again.Redispatch) != 1 || again.Redispatch[0].CallID != resp.Calls[0].CallID {
		t.Fatalf("step_open 应返回 redispatch: %+v err=%v", again, err)
	}
	assertNoBusinessCalls(t, env)

	// 补派发后 reasoner 又崩溃（租约过期、仍未受理）：受理期限已过 → 写 wait_expired 判断，
	// 触发收口 completed；不合成工具终态。
	// 把 step_open 发放的租约直接置为过期（模拟崩溃后时间流逝）。
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := env.st.DB().Exec(
		`UPDATE trigger_states SET lease_until=? WHERE work=? AND trigger_kind='user' AND trigger_item=?`,
		past, work, item); err != nil {
		t.Fatal(err)
	}
	env.srv.nowFn = func() time.Time { return time.Now().Add(122 * time.Second) }
	env.srv.reconcileLedger(ctx)
	got = waitReconcileResume(t, env)
	if got.Trigger.Kind != "judgment" || got.Report != nil {
		t.Fatalf("补派发后仍未受理应转本地判断唤醒: %+v", got)
	}
	j, found, err := env.st.GetJudgment(ctx, work, got.Trigger.Item)
	if err != nil || !found || j.Kind != store.JudgmentKindWaitExpired || j.PolicyKey != "call.accept_timeout_ms" {
		t.Fatalf("等待到期判断字段不对: %+v found=%v err=%v", j, found, err)
	}
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleted {
		t.Fatalf("等待到期收口后触发应 completed: %+v", row)
	}
	if _, exec, phase, _ := callState(t, env.st, resp.Calls[0].CallID); exec != store.CallExecCreated || phase != "" {
		t.Fatalf("去合成后调用应保持 created 原值: (%s,%s)", exec, phase)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 0 {
		t.Fatalf("不得写工具回执: %d", n)
	}
	// 再对账一轮：已作出等待到期判断，不得被 a′ 重新打开或重复追加判断。
	env.srv.reconcileLedger(ctx)
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleted || row.RedispatchCount != 1 {
		t.Fatalf("不得重新打开已作等待到期判断的触发: %+v", row)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("重复对账不得新增判断: %d", n)
	}
	assertNoBusinessCalls(t, env)
}

// drainResumes 取走当前已到达的全部 resume（通知在 reconcileLedger 返回前已同步送达）。
func drainResumes(env *reconcileEnv) []protocol.ResumePayload {
	var out []protocol.ResumePayload
	for {
		select {
		case p := <-env.resumes:
			out = append(out, p)
		default:
			return out
		}
	}
}

// judgmentResumes 过滤出 judgment 触发的唤醒帧（不携带工具报告摘要）。
func judgmentResumes(ps []protocol.ResumePayload) []protocol.ResumePayload {
	var out []protocol.ResumePayload
	for _, p := range ps {
		if p.Trigger.Kind == "judgment" && p.Report == nil {
			out = append(out, p)
		}
	}
	return out
}

// 规则 b：已受理（running）且超过 calls 行 exec_deadline_ms 仍无终态 → 写 wait_expired
// 本地判断并唤醒 judgment 触发；calls 行保持 running（不合成 failed/timeout、不写工具回执），
// paused 不判执行超时；不越界调用业务工具。
func TestReconcileExecDeadlineTimeout(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-b1"
	seedReconcileWork(t, env, work)
	ctx := context.Background()
	rp := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}

	c1, err := env.st.CreateCall(ctx, work, "shell", "run", store.CallModeOnce, false, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := env.st.CreateCall(ctx, work, "timer", "sleep", store.CallModeOnce, false, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doReport(t, rp, work, c1, spv2.ServiceRef("shell"), acceptedReport("r1", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := doReport(t, rp, work, c2, spv2.ServiceRef("timer"), acceptedReport("r2", 1)); err != nil {
		t.Fatal(err)
	}
	// c2 进入 paused：暂停是 owner 确认的事实，对账不得替它宣判失败或写等待到期判断。
	if err := env.st.SetCallState(ctx, c2, store.CallObserveNotWaiting, store.CallExecPaused, "", ""); err != nil {
		t.Fatal(err)
	}
	drainResumes(env) // 受理补报的 each 唤醒先取走
	beforeToolResults := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work)

	env.srv.nowFn = func() time.Time { return time.Now().Add(2 * time.Second) }
	env.srv.reconcileLedger(ctx)

	got := judgmentResumes(drainResumes(env))
	if len(got) != 1 {
		t.Fatalf("只有 running 的超期调用应写判断并唤醒（paused 不判）: %+v", got)
	}
	if _, exec, phase, _ := callState(t, env.st, c2); exec != store.CallExecPaused || phase != "" {
		t.Fatalf("paused 调用不得被改写: (%s,%s)", exec, phase)
	}
	j, found, err := env.st.GetJudgment(ctx, work, got[0].Trigger.Item)
	if err != nil || !found {
		t.Fatalf("judgment 触发 item 应指向权威判断: found=%v err=%v", found, err)
	}
	if j.Kind != store.JudgmentKindWaitExpired || j.CallID != c1 || j.PolicyKey != "call.exec_deadline_ms" || j.PolicyValue != "1000" {
		t.Fatalf("执行期限判断字段不对: %+v", j)
	}
	observe, exec, phase, resultRef := callState(t, env.st, c1)
	if observe != store.CallObserveWaiting || exec != store.CallExecRunning || phase != "" || resultRef != "" {
		t.Fatalf("去合成后超期调用应保持 running 原值: (%s,%s,%s,%s)", observe, exec, phase, resultRef)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 2 {
		t.Fatalf("只应有两条真实受理回执，不得新增合成回执: %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != beforeToolResults {
		t.Fatalf("不得写合成 tool_result 消息: %d -> %d", beforeToolResults, n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("只应为 c1 写一条判断，实际 %d", n)
	}
	select {
	case p := <-env.entryProgress:
		t.Fatalf("本地判断不得推成 tool_result 实况: %+v", p)
	default:
	}
	assertNoBusinessCalls(t, env)
}

// 规则 b：calls 行没有期限字段时用设置项 call.exec_timeout_ms（默认 3600000）兜底：
// 期限内不写判断；超过后写 wait_expired 判断并唤醒，calls 保持 running。
func TestReconcileExecTimeoutDefaultSetting(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-b2"
	seedReconcileWork(t, env, work)
	ctx := context.Background()
	rp := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}
	callID, err := env.st.CreateCall(ctx, work, "shell", "run", store.CallModeOnce, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doReport(t, rp, work, callID, spv2.ServiceRef("shell"), acceptedReport("r1", 1)); err != nil {
		t.Fatal(err)
	}
	drainResumes(env)
	base := time.Now() // 期限以开账时间为基准；固定 base 避免环境耗时吃掉边界余量

	// 期限内（3599s < 3600s）：不写判断、不唤醒。
	env.srv.nowFn = func() time.Time { return base.Add(3599 * time.Second) }
	env.srv.reconcileLedger(ctx)
	if len(judgmentResumes(drainResumes(env))) != 0 {
		t.Fatal("期限内不得生成等待到期判断")
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 0 {
		t.Fatalf("期限内不得写判断: %d", n)
	}
	if _, exec, phase, _ := callState(t, env.st, callID); exec != store.CallExecRunning || phase != "" {
		t.Fatalf("期限内调用应保持 running: (%s,%s)", exec, phase)
	}

	// 超过兜底期限：wait_expired 判断 + 唤醒；calls 仍保持 running。
	env.srv.nowFn = func() time.Time { return base.Add(3601 * time.Second) }
	env.srv.reconcileLedger(ctx)
	got := judgmentResumes(drainResumes(env))
	if len(got) != 1 {
		t.Fatalf("超期应产生一次 judgment 唤醒: %+v", got)
	}
	j, found, err := env.st.GetJudgment(ctx, work, got[0].Trigger.Item)
	if err != nil || !found || j.CallID != callID || j.PolicyKey != "call.exec_timeout_ms" || j.PolicyValue != "3600000" {
		t.Fatalf("兜底期限判断字段不对: %+v found=%v err=%v", j, found, err)
	}
	if _, exec, phase, _ := callState(t, env.st, callID); exec != store.CallExecRunning || phase != "" {
		t.Fatalf("超期后 calls 仍应保持 running: (%s,%s)", exec, phase)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 1 {
		t.Fatalf("只应有真实受理回执，不得新增合成回执: %d", n)
	}
	assertNoBusinessCalls(t, env)
}

// 规则 b + judgment 唤醒豁免：两个 batch 调用在途（CountInFlightCalls=2）同轮超期时，
// 仍各自写 wait_expired 判断并唤醒（不受 batch 的终态计数闸门约束），calls 保持 running。
func TestReconcileExecDeadlineBatchCallsStillJudged(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-b3"
	seedReconcileWork(t, env, work)
	ctx := context.Background()
	rp := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}
	c1, err := env.st.CreateCallWithOptions(ctx, work, "shell", "run", store.CallModeOnce, false, 0, 1000, store.CallOptions{Wake: store.CallWakeBatch})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := env.st.CreateCallWithOptions(ctx, work, "timer", "sleep", store.CallModeOnce, false, 0, 1000, store.CallOptions{Wake: store.CallWakeBatch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doReport(t, rp, work, c1, spv2.ServiceRef("shell"), acceptedReport("r1", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := doReport(t, rp, work, c2, spv2.ServiceRef("timer"), acceptedReport("r2", 1)); err != nil {
		t.Fatal(err)
	}
	drainResumes(env) // batch 受理不唤醒，这里应为空
	beforeToolResults := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work)

	env.srv.nowFn = func() time.Time { return time.Now().Add(2 * time.Second) }
	env.srv.reconcileLedger(ctx)

	got := judgmentResumes(drainResumes(env))
	if len(got) != 2 {
		t.Fatalf("两个在途超期调用应各产生一次 judgment 唤醒（不经 in-flight 闸门）: %+v", got)
	}
	seenCalls := map[string]bool{}
	for _, p := range got {
		j, found, err := env.st.GetJudgment(ctx, work, p.Trigger.Item)
		if err != nil || !found || j.Kind != store.JudgmentKindWaitExpired {
			t.Fatalf("judgment 唤醒应指向 wait_expired 判断: %+v found=%v err=%v", j, found, err)
		}
		seenCalls[j.CallID] = true
		if row := triggerRow(t, env.st, work, "judgment", j.JudgmentID); row.State != store.TriggerStatePending {
			t.Fatalf("judgment 触发应 pending: %+v", row)
		}
	}
	if !seenCalls[c1] || !seenCalls[c2] {
		t.Fatalf("两条判断应分别对应 c1/c2: %v", seenCalls)
	}
	for _, cid := range []string{c1, c2} {
		if _, exec, phase, _ := callState(t, env.st, cid); exec != store.CallExecRunning || phase != "" {
			t.Fatalf("去合成后调用应保持 running: %s (%s,%s)", cid, exec, phase)
		}
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 2 {
		t.Fatalf("应写两条 wait_expired 判断: %d", n)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM messages WHERE work_id = ? AND kind = 'tool_result'`, work); n != beforeToolResults {
		t.Fatalf("不得写合成 tool_result 消息: %d -> %d", beforeToolResults, n)
	}
	if n, err := env.st.CountInFlightCalls(ctx, work); err != nil || n != 2 {
		t.Fatalf("unknown/running 在途计数不得被清零或改写: n=%d err=%v", n, err)
	}
	assertNoBusinessCalls(t, env)
}

// 规则 c：无存活租约的待处理触发 → 唤醒（丢失唤醒的兜底）；触发保持待处理、
// 账本零改写；连续两轮都会再通知（通知可能再次丢失），但账本结果一致。
func TestReconcilePendingTriggerRewake(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-c1"
	item := seedReconcileWork(t, env, work)
	ctx := context.Background()
	if _, err := env.st.EnsureTriggerPending(ctx, work, "user", item, time.Now()); err != nil {
		t.Fatal(err)
	}
	env.srv.nowFn = func() time.Time { return time.Now().Add(time.Second) }

	for round := 1; round <= 2; round++ {
		env.srv.reconcileLedger(ctx)
		got := waitReconcileResume(t, env)
		if got.Work != work || got.Trigger.Kind != "user" || got.Trigger.Item != item || got.Phase != "reason" {
			t.Fatalf("第 %d 轮应唤醒待处理触发: %+v", round, got)
		}
		row := triggerRow(t, env.st, work, "user", item)
		if row.State != store.TriggerStatePending || row.RedispatchCount != 0 || row.LeaseUntil != "" {
			t.Fatalf("第 %d 轮不得改写账本: %+v", round, row)
		}
		if extra := drainResumes(env); len(extra) != 0 {
			t.Fatalf("第 %d 轮同一触发不得重复唤醒: %+v", round, extra)
		}
	}
	assertNoBusinessCalls(t, env)
}

// 规则 c：终态 work 的待处理触发不唤醒；stalled work 也不唤醒（等人工重试）。
func TestReconcilePendingTriggerTerminalOrStalledNotWoken(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := context.Background()
	for _, tc := range []struct {
		work   string
		status string
	}{
		{"w-rc-c2", spv2.WorkDone},
		{"w-rc-c3", spv2.WorkStalled},
	} {
		item := seedReconcileWork(t, env, tc.work)
		if _, err := env.st.EnsureTriggerPending(ctx, tc.work, "user", item, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := env.st.UpdateStatus(ctx, tc.work, tc.status); err != nil {
			t.Fatal(err)
		}
	}
	env.srv.nowFn = func() time.Time { return time.Now().Add(time.Second) }
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)
	assertNoBusinessCalls(t, env)
}

// reconcileStepCommitFinal 以 agent-r 身份提交 final（交付落账，触发 completing）。
func reconcileStepCommitFinal(t *testing.T, env *reconcileEnv, work, kind, item, claim, text string) protocol.StepCommitResponse {
	t.Helper()
	body, err := protocol.EncodePayload(protocol.StepCommitRequest{
		Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}, ClaimID: claim,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{Text: text}},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := env.srv.stepCommit(context.Background(), body, testCaller(work, spv2.AgentRef("agent-r")))
	if err != nil {
		t.Fatalf("step_commit(final): %v", err)
	}
	return out.(protocol.StepCommitResponse)
}

// 规则 d：completing 的交付超过 deliver.retry_ms 仍未收口 → 以 deliver 阶段唤醒
// （同一触发；step_open 返回 phase=deliver 与同一 deliver_id）；等待期内不唤醒；
// session 不向入口投递交付（零业务出站）。
func TestReconcileCompletingDeliverRewake(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-d1"
	item := seedReconcileWork(t, env, work)
	ctx := context.Background()
	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil {
		t.Fatal(err)
	}
	resp := reconcileStepCommitFinal(t, env, work, "user", item, open.ClaimID, "最终答复")
	if resp.Deliver == nil {
		t.Fatalf("final 应落交付意图: %+v", resp)
	}

	// 等待期内（10s < 15s）：不唤醒。
	env.srv.nowFn = func() time.Time { return time.Now().Add(10 * time.Second) }
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)

	// 超过等待：以 deliver 阶段唤醒同一触发；账本不改写（仍 completing、交付仍 pending）。
	env.srv.nowFn = func() time.Time { return time.Now().Add(16 * time.Second) }
	env.srv.reconcileLedger(ctx)
	got := waitReconcileResume(t, env)
	if got.Work != work || got.Trigger.Kind != "user" || got.Trigger.Item != item || got.Phase != "deliver" {
		t.Fatalf("应以 deliver 阶段唤醒同一触发: %+v", got)
	}
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleting {
		t.Fatalf("对账不得改写 completing: %+v", row)
	}
	dlv, err := env.st.GetDelivery(ctx, work, "user", item)
	if err != nil || dlv.State != "pending" || dlv.DeliverID != resp.Deliver.DeliverID {
		t.Fatalf("交付意图应保持 pending、同一 deliver_id: %+v err=%v", dlv, err)
	}
	assertNoBusinessCalls(t, env)

	// reasoner 经 step_open 取同一 deliver_id 重发（phase=deliver）。
	again, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil || again.Phase != "deliver" || again.Deliver == nil || again.Deliver.DeliverID != resp.Deliver.DeliverID {
		t.Fatalf("step_open 应返回 deliver 与同一 deliver_id: %+v err=%v", again, err)
	}
	assertNoBusinessCalls(t, env)

	// 持有活租约（刚被认领去重发）：即使超过等待也不打扰。
	env.srv.nowFn = func() time.Time { return time.Now().Add(40 * time.Second) }
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)
	assertNoBusinessCalls(t, env)
}

// 规则 d：终态 work 的 completing 触发不唤醒。
func TestReconcileCompletingTerminalWorkNotWoken(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-d2"
	item := seedReconcileWork(t, env, work)
	ctx := context.Background()
	open, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil {
		t.Fatal(err)
	}
	reconcileStepCommitFinal(t, env, work, "user", item, open.ClaimID, "最终答复")
	if err := env.st.UpdateStatus(ctx, work, spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	env.srv.nowFn = func() time.Time { return time.Now().Add(time.Minute) }
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)
	assertNoBusinessCalls(t, env)
}

// 规则 e：闲置 work（running、无在途调用、无存活租约、无交付、触发全部 completed）
// → 建 continue 触发（item=最近一条消息）并唤醒；第二轮不重复建触发（幂等），
// 待处理的 continue 触发由 c 兜底重通知。
func TestReconcileIdleWorkContinue(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-e1"
	item := seedReconcileWork(t, env, work)
	ctx := context.Background()
	// 最近一次触发已 completed、没有交付、没有在途调用：任务未收口的闲置 work。
	if err := env.st.SetTriggerState(ctx, work, "user", item, store.TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	env.srv.nowFn = func() time.Time { return time.Now().Add(time.Second) }
	env.srv.reconcileLedger(ctx)

	got := waitReconcileResume(t, env)
	if got.Work != work || got.Trigger.Kind != "continue" || got.Trigger.Item != item || got.Phase != "reason" {
		t.Fatalf("闲置 work 应建 continue 触发并唤醒: %+v", got)
	}
	if row := triggerRow(t, env.st, work, "continue", item); row.State != store.TriggerStatePending {
		t.Fatalf("continue 触发应 pending: %+v", row)
	}
	// continue 触发可被 step_open 正常认领为推理。
	open, err := reconcileStepOpen(t, env, work, "continue", item)
	if err != nil || !open.Claimed || open.Phase != "reason" {
		t.Fatalf("continue 触发应可认领推理: %+v err=%v", open, err)
	}
	assertNoBusinessCalls(t, env)
}

// 规则 e 的排除项：stalled / 终态 work 不自动唤醒；有在途调用、有待处理触发、
// 有交付意图（completing）的 work 不算闲置、不建 continue 触发。
func TestReconcileIdleWorkExclusions(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := context.Background()

	// stalled：completed 触发 + 消息，但不唤醒。
	wStalled := "w-rc-e2"
	itemS := seedReconcileWork(t, env, wStalled)
	if err := env.st.SetTriggerState(ctx, wStalled, "user", itemS, store.TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	if err := env.st.UpdateStatus(ctx, wStalled, spv2.WorkStalled); err != nil {
		t.Fatal(err)
	}
	// 终态：同上。
	wDone := "w-rc-e3"
	itemD := seedReconcileWork(t, env, wDone)
	if err := env.st.SetTriggerState(ctx, wDone, "user", itemD, store.TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	if err := env.st.UpdateStatus(ctx, wDone, spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	// 有在途调用（已开账未受理，无 step_calls 关联）：不算闲置。
	wCall := "w-rc-e4"
	seedReconcileWork(t, env, wCall)
	if _, err := env.st.CreateCall(ctx, wCall, "shell", "run", store.CallModeOnce, false, 0, 0); err != nil {
		t.Fatal(err)
	}
	// 有待处理触发：归 c 唤醒（user 触发），不建 continue。
	wPending := "w-rc-e5"
	itemP := seedReconcileWork(t, env, wPending)
	if _, err := env.st.EnsureTriggerPending(ctx, wPending, "user", itemP, time.Now()); err != nil {
		t.Fatal(err)
	}
	// 有交付意图（completing，等待期内）：不算闲置。
	wDeliver := "w-rc-e6"
	itemF := seedReconcileWork(t, env, wDeliver)
	open, err := reconcileStepOpen(t, env, wDeliver, "user", itemF)
	if err != nil {
		t.Fatal(err)
	}
	reconcileStepCommitFinal(t, env, wDeliver, "user", itemF, open.ClaimID, "最终答复")

	env.srv.nowFn = func() time.Time { return time.Now().Add(time.Second) }
	env.srv.reconcileLedger(ctx)

	got := drainResumes(env)
	if len(got) != 1 || got[0].Work != wPending || got[0].Trigger.Kind != "user" {
		t.Fatalf("只应唤醒待处理触发（c），其余不唤醒: %+v", got)
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE trigger_kind='continue'`); n != 0 {
		t.Fatalf("排除项不得建 continue 触发: %d", n)
	}
	assertNoBusinessCalls(t, env)
}

// ledgerSnapshot 把对账相关账本表拼成可比较的文本（幂等断言用）。
func ledgerSnapshot(t *testing.T, st *store.Store) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT work, trigger_kind, trigger_item, state, claim_id, lease_until, redispatch_count FROM trigger_states ORDER BY work, trigger_kind, trigger_item`,
		`SELECT id, observe_state, exec_state, COALESCE(phase,''), result_ref FROM calls ORDER BY id`,
		`SELECT id, role, kind, content FROM messages ORDER BY id`,
		`SELECT work, source_service, report_id, call_id, report_seq, phase, final FROM report_receipts ORDER BY work, source_service, report_id`,
		`SELECT deliver_id, state FROM deliveries ORDER BY deliver_id`,
		`SELECT judgment_id, idempotency_key, work, COALESCE(call_id,''), kind, producer, policy_key, policy_value, basis_json, uncertainty, recommended_action, COALESCE(revises_id,''), created_at FROM local_judgments ORDER BY judgment_id`,
	} {
		rows, err := st.DB().Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for _, v := range vals {
				b.WriteString(stringOf(v))
				b.WriteByte('|')
			}
			b.WriteByte('\n')
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		b.WriteString("----\n")
	}
	return b.String()
}

func stringOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "<nil>"
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

// 规则 f：混合场景（a 补派发 + c 待处理 + d 交付重发）同一轮各触发至多唤醒一次；
// 连续两轮对账账本结果一致（第二轮只有丢失唤醒的兜底通知，无新写入、计数不涨）。
func TestReconcileTwoRoundsIdempotent(t *testing.T) {
	env := startReconcileEnv(t)
	ctx := context.Background()

	// work1：过期租约 + 未受理调用（受理期限内）→ a 补派发。
	const w1 = "w-rc-f1"
	item1, _ := seedExpiredStepWithCalls(t, env, w1)
	// work2：待处理触发 → c。
	const w2 = "w-rc-f2"
	item2 := seedReconcileWork(t, env, w2)
	if _, err := env.st.EnsureTriggerPending(ctx, w2, "user", item2, time.Now()); err != nil {
		t.Fatal(err)
	}
	// work3：completing 交付超过等待 → d。
	const w3 = "w-rc-f3"
	item3 := seedReconcileWork(t, env, w3)
	open, err := reconcileStepOpen(t, env, w3, "user", item3)
	if err != nil {
		t.Fatal(err)
	}
	reconcileStepCommitFinal(t, env, w3, "user", item3, open.ClaimID, "最终答复")

	now := time.Now().Add(20 * time.Second)
	env.srv.nowFn = func() time.Time { return now }

	// 第一轮：a / c / d 各唤醒一次，同一触发不重复。
	env.srv.reconcileLedger(ctx)
	got := drainResumes(env)
	if len(got) != 3 {
		t.Fatalf("三个触发应各唤醒一次: %+v", got)
	}
	seen := map[string]int{}
	for _, p := range got {
		seen[p.Work+"/"+p.Trigger.Kind+"/"+p.Trigger.Item]++
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("同一触发一轮内唤醒 %d 次: %s", n, k)
		}
	}
	snap1 := ledgerSnapshot(t, env.st)

	// 第二轮（同一当前时间）：账本零变化；只有 c/d 的兜底通知（a 已让位给 pending）。
	env.srv.reconcileLedger(ctx)
	snap2 := ledgerSnapshot(t, env.st)
	if snap1 != snap2 {
		t.Fatalf("连续两轮对账账本应一致:\n第一轮:\n%s\n第二轮:\n%s", snap1, snap2)
	}
	got2 := drainResumes(env)
	for _, p := range got2 {
		if p.Work == w1 && p.Trigger.Item == item1 && p.Trigger.Kind == "user" {
			// w1 的触发已 pending：第二轮由 c 兜底通知（不是再次补派发）。
			if row := triggerRow(t, env.st, w1, "user", item1); row.RedispatchCount != 1 {
				t.Fatalf("第二轮不得再计补派发: %+v", row)
			}
		}
	}
	if row := triggerRow(t, env.st, w1, "user", item1); row.RedispatchCount != 1 {
		t.Fatalf("补派发计数两轮后应仍为 1: %+v", row)
	}
	assertNoBusinessCalls(t, env)
}

// 规则 f：等待到期判断幂等——连续两轮对账不写第二条判断、不重复登记触发；
// 账本零变化（pending judgment 触发由规则 c 兜底重通知同一 judgment_id，不是重复判定）。
func TestReconcileTimeoutIdempotentTwoRounds(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-f4"
	item, _ := seedExpiredStepWithCalls(t, env, work)
	ctx := context.Background()
	env.srv.nowFn = func() time.Time { return time.Now().Add(61 * time.Second) }

	env.srv.reconcileLedger(ctx)
	got := judgmentResumes(drainResumes(env))
	if len(got) != 1 {
		t.Fatalf("第一轮应生成一次 judgment 唤醒: %+v", got)
	}
	judgmentID := got[0].Trigger.Item
	snap1 := ledgerSnapshot(t, env.st)

	env.srv.reconcileLedger(ctx)
	snap2 := ledgerSnapshot(t, env.st)
	if snap1 != snap2 {
		t.Fatalf("等待到期判断应幂等（账本零变化）:\n%s\n%s", snap1, snap2)
	}
	for _, p := range judgmentResumes(drainResumes(env)) {
		if p.Trigger.Item != judgmentID {
			t.Fatalf("第二轮不得产生新判断唤醒: %+v（期望仅重通知 %s）", p, judgmentID)
		}
	}
	if n := countStoreV2Rows(t, env.st, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("两轮后应恰一条判断: %d", n)
	}
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateCompleted {
		t.Fatalf("触发应保持 completed: %+v", row)
	}
	assertNoBusinessCalls(t, env)
}

// 终态 work 的过期触发：不唤醒、不改写（收口后的 work 只剩历史事实）。
func TestReconcileTerminalWorkNotWoken(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "w-rc-a6"
	item, _ := seedExpiredStepWithCalls(t, env, work)
	ctx := context.Background()
	if err := env.st.UpdateStatus(ctx, work, spv2.WorkDone); err != nil {
		t.Fatal(err)
	}
	env.srv.nowFn = func() time.Time { return time.Now().Add(61 * time.Second) }
	env.srv.reconcileLedger(ctx)
	assertNoReconcileResume(t, env)
	if row := triggerRow(t, env.st, work, "user", item); row.State != store.TriggerStateRunning {
		t.Fatalf("终态 work 的触发不得改写: %+v", row)
	}
	assertNoBusinessCalls(t, env)
}
