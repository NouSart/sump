package store

// M2 S1b 的 store 层测试：wake 的触发持久化（EnsureTriggerPending）、
// call_open / step_commit 的派发选项落库（wake/sync/input）、在途调用计数
// （batch 唤醒判据）与老库补列迁移。

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// TestEnsureTriggerPending 不存在建为 pending；重复 wake 幂等（不重复建、不改围栏）；
// completed 不重新打开；running 的存活租约不被 wake 改写。
func TestEnsureTriggerPending(t *testing.T) {
	const work = "w-wake-pending"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	state, err := st.EnsureTriggerPending(ctx, work, "user", item, now)
	if err != nil || state != TriggerStatePending {
		t.Fatalf("首次 wake 应建为 pending: state=%q err=%v", state, err)
	}
	// 重复 wake：幂等，不重复建行。
	state, err = st.EnsureTriggerPending(ctx, work, "user", item, now.Add(time.Second))
	if err != nil || state != TriggerStatePending {
		t.Fatalf("重复 wake 应幂等: state=%q err=%v", state, err)
	}
	var n int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='user' AND trigger_item=?`,
		work, item).Scan(&n); err != nil || n != 1 {
		t.Fatalf("重复 wake 不得建第二行: n=%d err=%v", n, err)
	}

	// running 的存活租约：wake 不改围栏。
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	state, err = st.EnsureTriggerPending(ctx, work, "user", item, now.Add(time.Second))
	if err != nil || state != TriggerStateRunning {
		t.Fatalf("running 触发 wake 后应保持 running: state=%q err=%v", state, err)
	}
	gotClaim, lease, err := st.TriggerLease(ctx, work, "user", item)
	if err != nil || gotClaim != claim.ClaimID || lease == "" {
		t.Fatalf("wake 不得改写认领围栏: claim=%q lease=%q err=%v", gotClaim, lease, err)
	}

	// completed：不重新打开。
	if err := st.SetTriggerState(ctx, work, "user", item, TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	state, err = st.EnsureTriggerPending(ctx, work, "user", item, now.Add(2*time.Second))
	if err != nil || state != TriggerStateCompleted {
		t.Fatalf("completed 不得被 wake 重开: state=%q err=%v", state, err)
	}
	// completing：同样不改写（交付待确认的事实不丢）。
	if err := st.SetTriggerState(ctx, work, "user", item, TriggerStateCompleting, ""); err != nil {
		t.Fatal(err)
	}
	state, err = st.EnsureTriggerPending(ctx, work, "user", item, now.Add(3*time.Second))
	if err != nil || state != TriggerStateCompleting {
		t.Fatalf("completing 不得被 wake 改写: state=%q err=%v", state, err)
	}
}

// TestCreateCallOptionsPersisted 派发选项随 calls 行落库；缺省 each / 非同步 / 无载荷；
// 非法 wake 拒绝且零写入。
func TestCreateCallOptionsPersisted(t *testing.T) {
	st := openCallsTestStore(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")

	input := []byte{0x81, 0xa7, 'c', 'o', 'm', 'm', 'a', 'n', 'd', 0xa3, 'p', 'w', 'd'} // {"command":"pwd"} 的 msgpack
	id, err := st.CreateCallWithOptions(ctx, "w1", "shell", "run", CallModeOnce, false, 0, 0,
		CallOptions{Wake: CallWakeBatch, Sync: true, Input: input})
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.GetCall(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Wake != CallWakeBatch || !row.Sync || string(row.Input) != string(input) {
		t.Fatalf("派发选项落库不对: wake=%q sync=%v input=%x", row.Wake, row.Sync, row.Input)
	}

	// 缺省：each / false / nil（旧 CreateCall 行为不变）。
	id2, err := st.CreateCall(ctx, "w1", "shell", "run", CallModeOnce, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	row2, err := st.GetCall(ctx, id2)
	if err != nil {
		t.Fatal(err)
	}
	if row2.Wake != CallWakeEach || row2.Sync || row2.Input != nil {
		t.Fatalf("缺省选项应为 each/false/nil: wake=%q sync=%v input=%v", row2.Wake, row2.Sync, row2.Input)
	}

	// 非法 wake：拒绝且零写入。
	before := 0
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM calls`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateCallWithOptions(ctx, "w1", "shell", "run", CallModeOnce, false, 0, 0,
		CallOptions{Wake: "sometimes"}); err == nil {
		t.Fatal("非法 wake 应报错")
	}
	var after int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM calls`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("非法 wake 不得开账: %d → %d", before, after)
	}
}

// TestCommitStepCallOptions step_commit(calls) 开账时把 wake/sync/input 一并写入。
func TestCommitStepCallOptions(t *testing.T) {
	const work = "w-step-opts"
	st, taskID, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, taskID, now)
	in.OutcomeKind = "calls"
	in.Calls = []StepCallInput{
		{Service: "shell", Action: "run", Name: "shell__run", Arguments: `{"command":"pwd"}`,
			Wake: CallWakeBatch, Sync: true, Input: []byte{0x80}},
		{Service: "files", Action: "read", Name: "files__read", Arguments: `{"id":"f1"}`},
	}
	receipt, err := st.CommitStepAtomic(ctx, in)
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	row, err := st.GetCall(ctx, receipt.Calls[0].CallID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Wake != CallWakeBatch || !row.Sync || string(row.Input) != string([]byte{0x80}) {
		t.Fatalf("首个调用的派发选项未落库: wake=%q sync=%v input=%x", row.Wake, row.Sync, row.Input)
	}
	row2, err := st.GetCall(ctx, receipt.Calls[1].CallID)
	if err != nil {
		t.Fatal(err)
	}
	if row2.Wake != CallWakeEach || row2.Sync || row2.Input != nil {
		t.Fatalf("未填选项的调用应为缺省: wake=%q sync=%v input=%v", row2.Wake, row2.Sync, row2.Input)
	}
}

// TestCountInFlightCalls batch 判据：已开账未终态（含 created/running/paused/unknown）
// 计入在途；done/failed/cancelled 不计；按 work 隔离。
func TestCountInFlightCalls(t *testing.T) {
	st := openCallsTestStore(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")
	ensureCallsWork(t, st, "w2", "alice")

	c1 := createCallsTestCall(t, st, "w1", "shell", CallModeOnce, false) // created
	c2 := createCallsTestCall(t, st, "w1", "shell", CallModeOnce, false)
	createCallsTestCall(t, st, "w2", "shell", CallModeOnce, false) // 别的 work，不计

	if n, err := st.CountInFlightCalls(ctx, "w1"); err != nil || n != 2 {
		t.Fatalf("两条 created 应计入在途: n=%d err=%v", n, err)
	}
	// c2 推进到终态 done（created → running → done）。
	if err := st.SetCallState(ctx, c2, CallObserveWaiting, CallExecRunning, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallState(ctx, c2, CallObserveClosed, CallExecDone, CallPhaseDone, ""); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountInFlightCalls(ctx, "w1"); err != nil || n != 1 {
		t.Fatalf("终态不得计入在途: n=%d err=%v", n, err)
	}
	// unknown 不是终态（对账可修正），仍计入。
	if err := st.SetCallState(ctx, c1, CallObserveNotWaiting, CallExecUnknown, "", "cancel_unconfirmed"); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountInFlightCalls(ctx, "w1"); err != nil || n != 1 {
		t.Fatalf("unknown 应仍计入在途: n=%d err=%v", n, err)
	}
	if n, err := st.CountInFlightCalls(ctx, "w-none"); err != nil || n != 0 {
		t.Fatalf("无调用的 work 应为 0: n=%d err=%v", n, err)
	}
}

// TestCallsOptionsMigration 老库（calls 表无 wake/sync/input 列、带存量行、version=1）：
// Open 幂等补列，存量行按缺省值可读（each / 非同步 / 无载荷）。
func TestCallsOptionsMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old-calls.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// 手工造「上个版本」的 calls 表（S1a 形状：无 wake/sync/input）。
	for _, ddl := range []string{schema, workSchema, a2aSchema, `
CREATE TABLE calls (
  id TEXT PRIMARY KEY, work TEXT NOT NULL, service TEXT NOT NULL,
  action TEXT NOT NULL DEFAULT '', mode TEXT NOT NULL DEFAULT 'once',
  pausable INTEGER NOT NULL DEFAULT 0, ttl_ms INTEGER NOT NULL DEFAULT 0,
  exec_deadline_ms INTEGER NOT NULL DEFAULT 0, remote_item_id TEXT,
  observe_state TEXT NOT NULL DEFAULT 'waiting', exec_state TEXT NOT NULL DEFAULT 'created',
  phase TEXT, reason TEXT NOT NULL DEFAULT '', result_ref TEXT NOT NULL DEFAULT '',
  remote_may_continue INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);`} {
		if _, err := db.Exec(ddl); err != nil {
			_ = db.Close()
			t.Fatalf("造旧库失败: %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO works(id, root, class, status, owner_kind, owner_id, agent_kind, agent_id, entry_kind, entry_id, created_at, updated_at,
		tools_left, tokens_left, approvals_left, children_left, depth_left, max_tools, max_tokens, max_approvals, max_children, max_depth)
		VALUES('w1','w1','request','running','human','alice','agent','reasoner','service','frontend','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',0,0,0,0,0,0,0,0,0,0)`); err != nil {
		_ = db.Close()
		t.Fatalf("造存量 work 失败: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO calls(id, work, service, created_at, updated_at)
		VALUES('call-old','w1','shell','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
		_ = db.Close()
		t.Fatalf("造存量 call 失败: %v", err)
	}
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion)); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("老库应允许幂等补列: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	row, err := st.GetCall(context.Background(), "call-old")
	if err != nil {
		t.Fatalf("存量行应可读: %v", err)
	}
	if row.Wake != CallWakeEach || row.Sync || row.Input != nil {
		t.Fatalf("存量行缺省选项不对: wake=%q sync=%v input=%v", row.Wake, row.Sync, row.Input)
	}
	// 补列后新开账可带选项。
	id, err := st.CreateCallWithOptions(context.Background(), "w1", "shell", "run", CallModeOnce, false, 0, 0,
		CallOptions{Wake: CallWakeBatch})
	if err != nil {
		t.Fatal(err)
	}
	if row, err := st.GetCall(context.Background(), id); err != nil || row.Wake != CallWakeBatch {
		t.Fatalf("补列后应可写 batch: %+v err=%v", row, err)
	}
	// step_a2a 新表也应在老库建出来。
	if !tableExists(t, st.DB(), "step_a2a") {
		t.Fatal("老库迁移后应建出 step_a2a 表")
	}
}
