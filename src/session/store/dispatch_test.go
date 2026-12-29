package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

func dispatchCalls(t *testing.T, work string) (*Store, []string) {
	t.Helper()
	st, task, conv, item := newStepStore(t, work)
	ctx, now := t.Context(), time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, task, now)
	in.OutcomeKind = "calls"
	syncCall := StepCallInput{Service: "writer", Action: "save", Name: "writer__save", Arguments: "{}", Sync: true, Input: []byte{0x80}}
	in.Calls = []StepCallInput{syncCall, syncCall, {Service: "worker", Action: "run", Name: "worker__run", Arguments: "{}", Input: []byte{0x80}}}
	res, err := st.CommitStepAtomic(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(res.Calls))
	for i, c := range res.Calls {
		ids[i] = c.CallID
	}
	return st, ids
}

func TestReserveDispatchRace(t *testing.T) {
	const work = "concurrent-dispatch"
	st, ids := dispatchCalls(t, work)
	ctx := t.Context()
	if err := st.Renew(ctx, work, spv2.Lease{MaxToolCalls: 1}); err != nil {
		t.Fatal(err)
	}
	const n = 32
	var group sync.WaitGroup
	ready := make(chan struct{})
	replies := make(chan error, n)
	for range n {
		group.Go(func() {
			<-ready
			_, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[0]})
			replies <- err
		})
	}
	close(ready)
	group.Wait()
	close(replies)
	sent := 0
	for err := range replies {
		if err == nil {
			sent++
		} else if !spv2.IsCode(err, spv2.CodeConflict) {
			t.Fatal(err)
		}
	}
	rem, err := st.Remaining(ctx, work)
	if err != nil || sent != 1 || rem.ToolCalls != 0 {
		t.Fatalf("许可数=%d, 余额=%+v, err=%v", sent, rem, err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[1]}); !spv2.IsCode(err, spv2.CodeResourceExhausted) {
		t.Fatalf("余额不足应回滚: %v", err)
	}
	if err := st.Renew(ctx, work, spv2.Lease{MaxToolCalls: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[1]}); err != nil {
		t.Fatalf("同参数的独立调用应获许可: %v", err)
	}
}

func TestReserveDispatchRollback(t *testing.T) {
	const work = "rollback-dispatch"
	st, ids := dispatchCalls(t, work)
	ctx := t.Context()
	before, err := st.Remaining(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[2], ClaimID: "not-held"}); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("不可冒用恢复许可: %v", err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: "absent"}); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("不存在的调用: %v", err)
	}
	if _, err := st.db.Exec(`CREATE TRIGGER fail_charge BEFORE UPDATE OF tools_left ON works BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[0]}); err == nil {
		t.Fatal("扣减失败却拿到许可")
	}
	if _, err := st.db.Exec("DROP TRIGGER fail_charge"); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.ReserveDispatch(canceled, work, DispatchRequest{CallID: ids[0]}); err == nil {
		t.Fatal("取消后拿到许可")
	}
	row, err := st.GetCall(ctx, ids[0])
	if err != nil || !row.CanDispatch(time.Now()) {
		t.Fatalf("未发出的许可残留标记: %+v %v", row, err)
	}
	rem, err := st.Remaining(ctx, work)
	if err != nil || rem.ToolCalls != before.ToolCalls {
		t.Fatalf("回滚后余额异常: %+v %v", rem, err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[0]}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallState(ctx, ids[1], CallObserveClosed, CallExecCancelled, "cancelled", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[1]}); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("调用已完成: %v", err)
	}
}

func TestReserveDispatchReopen(t *testing.T) {
	const work = "persist-dispatch"
	st, ids := dispatchCalls(t, work)
	ctx := t.Context()
	var path string
	if err := st.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[0]}); err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []bool{false, true} {
		if legacy {
			// 模拟升级前的账本，没有字段能证明历史调用尚未派发。
			if _, err := st.db.Exec("ALTER TABLE calls DROP COLUMN redispatch_until_ms"); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		var err error
		st, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close() // 断言中途失败也须释放本次重开的数据库。
		for i, id := range ids {
			want := i != 0 && !legacy
			row, err := st.GetCall(ctx, id)
			if err != nil || row.CanDispatch(time.Now()) != want {
				t.Fatalf("旧库=%t, 调用%d, 可派发=%t, err=%v", legacy, i, row.CanDispatch(time.Now()), err)
			}
			if !want {
				if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: id}); !spv2.IsCode(err, spv2.CodeConflict) {
					t.Fatalf("重启后重复派发: %v", err)
				}
			}
		}
	}
}

// 已扣过的异步调用仅在本次认领和原去重期限内复用额度。
func TestReserveDispatchAsyncRecovery(t *testing.T) {
	ctx := t.Context()
	const work = "async-recovery"
	st, ids := dispatchCalls(t, work)
	var item string
	if err := st.db.QueryRow("SELECT trigger_item FROM step_calls WHERE call_id=?", ids[2]).Scan(&item); err != nil {
		t.Fatal(err)
	}
	if err := st.Renew(ctx, work, spv2.Lease{MaxToolCalls: 1}); err != nil {
		t.Fatal(err)
	}
	req := DispatchRequest{CallID: ids[2], TTLMS: time.Hour.Milliseconds()}
	if rem, err := st.ReserveDispatch(ctx, work, req); err != nil || rem.ToolCalls != 0 {
		t.Fatalf("首次派发: %+v %v", rem, err)
	}
	row, err := st.GetCall(ctx, ids[2])
	if err != nil || !row.CanDispatch(time.Now()) || row.CanDispatch(time.UnixMilli(row.RedispatchUntilMS)) {
		t.Fatalf("重发时限: %+v %v", row, err)
	}
	reject := func(d DispatchRequest) {
		t.Helper()
		if _, err := st.ReserveDispatch(ctx, work, d); !spv2.IsCode(err, spv2.CodeConflict) {
			t.Fatalf("应拒绝 %+v: %v", d, err)
		}
	}
	reject(req)
	if _, err := st.ReopenCompletedTrigger(ctx, work, "user", item, time.Now()); err != nil {
		t.Fatal(err)
	}
	claim, err := st.ClaimTrigger(ctx, work, "user", item, time.Minute, time.Now())
	if err != nil || !claim.Redispatch {
		t.Fatalf("应重新认领补派发: %+v %v", claim, err)
	}
	reject(DispatchRequest{CallID: ids[2], ClaimID: "stale", TTLMS: req.TTLMS})
	reject(DispatchRequest{CallID: ids[2], ClaimID: claim.ClaimID})
	req.ClaimID = claim.ClaimID
	// 工具缩短了幂等承诺，原先较长的有效期不能继续沿用。
	if _, err := st.db.Exec("UPDATE calls SET created_at=? WHERE id=?", time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), req.CallID); err != nil {
		t.Fatal(err)
	}
	reject(DispatchRequest{CallID: req.CallID, ClaimID: req.ClaimID, TTLMS: 1000})
	if rem, err := st.ReserveDispatch(ctx, work, req); err != nil || rem.ToolCalls != 0 {
		t.Fatalf("同一异步调用应复用原预算: %+v %v", rem, err)
	}
	after, err := st.GetCall(ctx, ids[2])
	if err != nil || after.RedispatchUntilMS != row.RedispatchUntilMS {
		t.Fatalf("补派发不能延期: %+v %v", after, err)
	}
	if _, err := st.db.Exec("UPDATE calls SET redispatch_until_ms=? WHERE id=?", time.Now().Add(-time.Second).UnixMilli(), ids[2]); err != nil {
		t.Fatal(err)
	}
	reject(req)
}

func TestReserveDispatchRefusesUntrackedAndForeign(t *testing.T) {
	const work = "untracked"
	ctx := t.Context()
	st, ids := dispatchCalls(t, work)
	if _, err := st.EnsureWork(ctx, spv2.Work{ID: "other", Root: "other", Class: spv2.ClassRequest, Owner: spv2.HumanRef("owner"), Agent: spv2.AgentRef("reasoner"), Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReserveDispatch(ctx, "other", DispatchRequest{CallID: ids[0]}); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("跨 work 取得许可: %v", err)
	}
	detached, err := st.CreateCall(ctx, work, "writer", "save", CallModeOnce, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: detached}); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("不能为其他调用通道发许可: %v", err)
	}
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[2]}); err != nil {
		t.Fatal(err)
	}
	row, err := st.GetCall(ctx, ids[2])
	if err != nil || row.CanDispatch(time.Now()) {
		t.Fatalf("未声明幂等不能重发: %+v %v", row, err)
	}
}

// 原进程在排队期间超过受理期限。对账重新打开后，迟到的首次请求不能越过新认领。
func TestReserveDispatchFencesLateWorker(t *testing.T) {
	const work = "late-worker"
	st, ids := dispatchCalls(t, work)
	ctx := t.Context()
	var item string
	if err := st.db.QueryRow("SELECT trigger_item FROM step_calls WHERE call_id=?", ids[0]).Scan(&item); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReopenCompletedTrigger(ctx, work, "user", item, time.Now()); err != nil {
		t.Fatal(err)
	}
	check := func(id string) {
		t.Helper()
		if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: id}); !spv2.IsCode(err, spv2.CodeConflict) {
			t.Fatalf("旧执行端绕过恢复认领: %v", err)
		}
	}
	check(ids[0])
	claim, err := st.ClaimTrigger(ctx, work, "user", item, time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	check(ids[0])
	if _, err := st.ReserveDispatch(ctx, work, DispatchRequest{CallID: ids[0], ClaimID: claim.ClaimID}); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteRedispatch(ctx, work, "user", item, claim.ClaimID, time.Now()); err != nil {
		t.Fatal(err)
	}
	check(ids[1])
}
