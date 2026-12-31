package session

import (
	"context"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// 执行端已执行操作，测试显式放行后才交付回执。
type controlReceiptOwner struct {
	fakeOwner
	arrived chan string
	release chan struct{}
	senders sync.WaitGroup
}

func newControlReceiptServer(t *testing.T, n int) (*Server, *store.Store, *controlReceiptOwner) {
	t.Helper()
	o := &controlReceiptOwner{arrived: make(chan string, n), release: make(chan struct{})}
	s, st := newOwnerContractServer(t, o)
	t.Cleanup(o.senders.Wait)
	seedCallsWork(t, st, "w1", "alice", "agent")
	return s, st, o
}

func (o *controlReceiptOwner) hold(ctx context.Context, service, id string, op func(context.Context, string, string) (string, error)) (string, error) {
	exec, err := op(ctx, service, id)
	select {
	case o.arrived <- id:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case <-o.release:
		return exec, err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (o *controlReceiptOwner) Pause(ctx context.Context, service, id string) (string, error) {
	return o.hold(ctx, service, id, o.fakeOwner.Pause)
}

func (o *controlReceiptOwner) Resume(ctx context.Context, service, id string) (string, error) {
	return o.hold(ctx, service, id, o.fakeOwner.Resume)
}

func (o *controlReceiptOwner) Cancel(ctx context.Context, service, id string) (string, error) {
	return o.hold(ctx, service, id, o.fakeOwner.Cancel)
}

type controlReceiptReply struct {
	result protocol.CallControlResult
	err    error
}

func (o *controlReceiptOwner) start(t *testing.T, s *Server, req protocol.CallControlPayload) <-chan controlReceiptReply {
	t.Helper()
	body := callControlBody(t, req)
	c := testCaller("w1", spv2.AgentRef("agent"))
	done := make(chan controlReceiptReply, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	o.senders.Go(func() {
		defer cancel()
		res, err := s.controlCall(ctx, body, c)
		done <- controlReceiptReply{res, err}
	})
	return done
}

func TestControlReceiptConcurrentReplay(t *testing.T) {
	for _, tc := range []struct{ op, observe, exec, reason string }{
		{"pause", store.CallObserveNotWaiting, store.CallExecPaused, "pause_confirmed"},
		{"resume", store.CallObserveWaiting, store.CallExecRunning, "resume_confirmed"},
		{"cancel", store.CallObserveClosed, store.CallExecCancelled, "cancelled"},
	} {
		t.Run(tc.op, func(t *testing.T) {
			s, st, o := newControlReceiptServer(t, 2)
			id := openCallsTestCall(t, s, "w1", store.CallModeOnce, true)
			if tc.op == "resume" {
				markCallsTestPaused(t, st, id)
			} else {
				dispatchCallsTestCall(t, st, id)
			}
			q := protocol.CallControlPayload{ID: id, ControlID: "ctl", Op: tc.op}
			first := o.start(t, s, q)
			select {
			case <-o.arrived:
			case res := <-first:
				t.Fatalf("执行端收到控制前已返回 %+v", res)
			case <-time.After(5 * time.Second):
				t.Fatal("执行端未收到首次控制")
			}
			duplicate := o.start(t, s, q)
			select {
			case res := <-duplicate:
				if !spv2.IsCode(res.err, spv2.CodeConflict) {
					t.Fatalf("同号在途请求应冲突，收到 %+v", res)
				}
			case <-o.arrived:
				t.Fatal("同号在途请求重复下发")
			case <-time.After(5 * time.Second):
				t.Fatal("同号在途请求被阻塞")
			}
			close(o.release)
			got := <-first
			want := protocol.CallControlResult{ID: id, ControlID: q.ControlID, Observe: tc.observe, Exec: tc.exec, Reason: tc.reason}
			replay, err := controlCalls(t, s, q)
			if got.err != nil || got.result != want || err != nil || replay != want {
				t.Fatalf("首次与重放回执应为 %+v，收到 %+v 和 %+v（%v）", want, got, replay, err)
			}
			row := mustCallRow(t, st, id)
			if row.Exec != want.Exec || row.Observe != want.Observe || row.Reason != want.Reason || o.state(id) != want.Exec {
				t.Fatalf("账本或执行端与首次回执不一致，账本 %+v，执行端 %q", row, o.state(id))
			}
			if p, r, c, _ := o.counts(); p+r+c != 1 {
				t.Fatalf("同号只能下发一次，暂停 %d，恢复 %d，取消 %d", p, r, c)
			}
		})
	}
}

func TestControlReceiptWriteFailureAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.db")
	o := &fakeOwner{cancelExec: store.CallExecRunning}
	open := func() (*Server, *store.Store) {
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return New(Config{Store: st, OwnerClient: o}, nil), st
	}
	s, st := open()
	seedCallsWork(t, st, "w1", "alice", "agent")
	id := openCallsTestCall(t, s, "w1", store.CallModeOnce, true)
	dispatchCallsTestCall(t, st, id)
	before := mustCallRow(t, st, id)
	q := protocol.CallControlPayload{ID: id, ControlID: "ctl", Op: "cancel"}
	if _, err := st.DB().ExecContext(t.Context(), `CREATE TEMP TRIGGER reject_receipt BEFORE UPDATE OF observe ON call_controls
		BEGIN SELECT RAISE(ABORT, '回执写入失败'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := controlCalls(t, s, q); err == nil {
		t.Fatal("首次回执写入失败却返回成功")
	}
	if _, _, n, _ := o.counts(); n != 1 {
		t.Fatalf("写入回执前应已下发一次取消，实际 %d 次", n)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, db := open()
	if _, err := controlCalls(t, fresh, q); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("重开数据库后未决控制应冲突，收到 %v", err)
	}
	record, ok, err := db.GetControl(t.Context(), q.ControlID)
	if err != nil || !ok || record.CallID != id || record.Op != q.Op || record.Result != "" {
		t.Fatalf("未保留原控制的空占位，记录 %+v，错误 %v", record, err)
	}
	if row := mustCallRow(t, db, id); !reflect.DeepEqual(row, before) {
		t.Fatalf("回执失败后调用行被修改，原行 %+v，现行 %+v", before, row)
	}
	if _, _, n, _ := o.counts(); n != 1 {
		t.Fatalf("重开前后应只下发一次取消，实际 %d 次", n)
	}
}

func TestControlReceiptIndependentCalls(t *testing.T) {
	const n = 8
	s, st, o := newControlReceiptServer(t, n)
	pending := make(map[string]<-chan controlReceiptReply, n)
	for range n {
		id := openCallsTestCall(t, s, "w1", store.CallModeOnce, true)
		dispatchCallsTestCall(t, st, id)
		pending[id] = nil
	}
	for id := range pending {
		pending[id] = o.start(t, s, protocol.CallControlPayload{ID: id, ControlID: "ctl-" + id, Op: "cancel"})
	}
	seen := make(map[string]bool, n)
	timeout := time.After(5 * time.Second)
	for len(seen) < n {
		select {
		case id := <-o.arrived:
			if pending[id] == nil || seen[id] {
				t.Fatalf("执行端收到未知或重复句柄 %q", id)
			}
			seen[id] = true
		case <-timeout:
			t.Fatalf("首条回执放行前只有 %d/%d 项到达执行端", len(seen), n)
		}
	}
	close(o.release)
	for id, done := range pending {
		got := <-done
		if got.err != nil || got.result.ID != id || got.result.ControlID != "ctl-"+id || got.result.Exec != store.CallExecCancelled {
			t.Fatalf("调用 %s 的取消回执异常 %+v", id, got)
		}
	}
	if left, err := st.CountInFlightCalls(t.Context(), "w1"); err != nil || left != 0 {
		t.Fatalf("独立控制完成后仍有 %d 项在途，错误 %v", left, err)
	}
	if _, _, count, _ := o.counts(); count != n {
		t.Fatalf("应下发 %d 次取消，实际 %d 次", n, count)
	}
}

func TestControlReceiptAndOwnerReport(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		cancelFirst, done, confirmed bool
	}{
		{"done-first", false, true, false},
		{"observation-first", false, false, false},
		{"confirmation-after-observation", false, false, true},
		{"cancel-before-observation", true, false, false},
		{"cancel-before-done", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := startReportEnv(t, "agent")
			seedReportWork(t, env.st, "w1", "agent")
			ensureStoreV2Work(t, env.st, "w1", "agent")
			o := &controlReceiptOwner{arrived: make(chan string, 1), release: make(chan struct{})}
			if !tc.confirmed {
				o.cancelExec = store.CallExecUnknown
			}
			t.Cleanup(o.senders.Wait)
			env.srv.SetOwnerClient(o)
			id, err := env.st.CreateCallWithOptions(t.Context(), "w1", "lookup", "run", store.CallModeOnce, true, 0, 0, store.CallOptions{Wake: store.CallWakeBatch})
			if err != nil {
				t.Fatal(err)
			}
			other := seedV2CallWithWake(t, env.st, "w1", "clock", store.CallWakeBatch)
			from := spv2.ServiceRef("lookup")
			if _, err := doReport(t, env, "w1", id, from, acceptedReport("ack", 1)); err != nil {
				t.Fatal(err)
			}
			q := protocol.CallControlPayload{ID: id, ControlID: "ctl", Op: "cancel"}
			ch := o.start(t, env.srv, q)
			select {
			case <-o.arrived:
			case <-time.After(5 * time.Second):
				t.Fatal("执行端没有收到取消请求")
			}
			p := unknownReport("obs", 2)
			if tc.done {
				p = doneReport("done", 2)
			}
			var first controlReceiptReply
			if tc.cancelFirst {
				close(o.release)
				first = <-ch
			}
			// 即使签名合法，原始句柄不同也不得替换本次调用的结果。
			rejectMismatch := func(seq int) {
				t.Helper()
				bad := doneReport("mismatch", seq)
				bad.ItemID = " " + bad.ItemID + " "
				before := mustCallRow(t, env.st, id)
				if _, err := doReport(t, env, "w1", id, from, bad); err == nil {
					t.Fatal("接受了不同的原始句柄")
				}
				if row := mustCallRow(t, env.st, id); !reflect.DeepEqual(row, before) {
					t.Fatalf("拒绝补报后调用行变化 %+v", row)
				}
			}
			rejectMismatch(2)
			ack, err := doReport(t, env, "w1", id, from, p)
			if err != nil || !ack.Ledgered || ack.ItemID == "" {
				t.Fatalf("回报未入账 %+v %v", ack, err)
			}
			if !tc.cancelFirst {
				close(o.release)
				first = <-ch
			}
			replay, err := controlCalls(t, env.srv, q)
			superseded := !tc.cancelFirst && (tc.done || tc.confirmed)
			if !superseded {
				if first.err != nil || first.result.Reason != "cancel_unconfirmed" || err != nil || replay != first.result {
					t.Fatalf("首次取消与重放不符 %+v %+v %v", first, replay, err)
				}
			} else if !spv2.IsCode(first.err, spv2.CodeConflict) || !spv2.IsCode(err, spv2.CodeConflict) {
				t.Fatalf("回报先到应保留冲突结果 %+v %+v %v", first, replay, err)
			}
			r, ok, err := env.st.GetControl(t.Context(), q.ControlID)
			if err != nil || !ok || r.Result == "" || (r.Reason == store.ControlSuperseded) != superseded {
				t.Fatalf("已发出的控制记录有误 %+v %v", r, err)
			}
			q.ControlID = "later"
			if _, err := controlCalls(t, env.srv, q); !spv2.IsCode(err, spv2.CodeConflict) {
				t.Fatalf("已结束观察不能再次取消 %v", err)
			}
			if _, ok, err := env.st.GetControl(t.Context(), q.ControlID); err != nil || ok {
				t.Fatalf("事后请求不应占位 %v", err)
			}
			if _, _, n, _ := o.counts(); n != 1 {
				t.Fatalf("取消下发 %d 次", n)
			}
			wantUnknown := !tc.done
			if row := mustCallRow(t, env.st, id); row.ResultRef != ack.ItemID || row.Observe != store.CallObserveClosed || row.RemoteMayContinue != wantUnknown || (wantUnknown && row.Reason != store.CallReasonOutcomeUnknown) || (!wantUnknown && row.Exec != store.CallExecDone) {
				t.Fatalf("执行端回报被覆盖 %+v", row)
			}
			if dup, err := doReport(t, env, "w1", id, from, p); err != nil || dup.Status != "duplicate" || dup.ItemID != ack.ItemID {
				t.Fatalf("重复回报 %+v %v", dup, err)
			}
			if trigger := reportTriggerState(t, env, "w1", ack.ItemID); trigger != "" {
				t.Fatalf("批次提前唤醒 %s", trigger)
			}
			last, err := doReport(t, env, "w1", other, spv2.ServiceRef("clock"), doneReport("last", 1))
			if err != nil || !last.Ledgered {
				t.Fatalf("批次没有唤醒 %+v %v", last, err)
			}
			if got := waitResume(t, env); got.Report == nil || got.Trigger.Item != last.ItemID || got.Report.CallID != other {
				t.Fatalf("批次唤醒未关联最后一项 %+v", got)
			}
			if wantUnknown {
				final, err := doReport(t, env, "w1", id, from, doneReport("real", 3))
				row := mustCallRow(t, env.st, id)
				if err != nil || !final.Ledgered || row.Exec != store.CallExecDone || row.ResultRef != final.ItemID || row.RemoteMayContinue {
					t.Fatalf("确定结果没有纠正未知状态 %+v %v", row, err)
				}
			}
			rejectMismatch(4)
			assertNoResume(t, env)
			if n := countStoreV2Rows(t, env.st, "SELECT COUNT(*) FROM trigger_states WHERE work='w1' AND trigger_kind='report'"); n != 1 {
				t.Fatalf("批次唤醒 %d 次", n)
			}
		})
	}
}

func TestControlReceiptLatePauseFailure(t *testing.T) {
	s, st, o := newControlReceiptServer(t, 1)
	o.pauseErr = context.DeadlineExceeded
	id := openCallsTestCall(t, s, "w1", store.CallModeOnce, true)
	dispatchCallsTestCall(t, st, id)
	ch := o.start(t, s, protocol.CallControlPayload{ID: id, ControlID: "old", Op: "pause"})
	select {
	case <-o.arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("执行端没有收到暂停请求")
	}
	s.SetOwnerClient(&fakeOwner{})
	got, err := controlCalls(t, s, protocol.CallControlPayload{ID: id, ControlID: "new", Op: "pause"})
	close(o.release)
	late := <-ch
	row := mustCallRow(t, st, id)
	if err != nil || got.Exec != store.CallExecPaused || !spv2.IsCode(late.err, spv2.CodeConflict) || row.Exec != got.Exec || row.Reason != got.Reason {
		t.Fatalf("旧失败覆盖新确认 %+v %v %+v %+v", got, err, late, row)
	}
}

func TestControlReceiptConcurrentCancel(t *testing.T) {
	for _, tc := range []struct {
		op            string
		confirmedLast bool
	}{
		{"pause", false}, {"resume", false}, {"cancel", false}, {"cancel", true},
	} {
		name := tc.op
		if tc.confirmedLast {
			name += "-confirmed-last"
		}
		t.Run(name, func(t *testing.T) {
			s, st, o := newControlReceiptServer(t, 1)
			id := openCallsTestCall(t, s, "w1", store.CallModeOnce, true)
			if tc.op == "resume" {
				markCallsTestPaused(t, st, id)
			} else {
				dispatchCallsTestCall(t, st, id)
			}
			between := &fakeOwner{}
			if tc.confirmedLast {
				between.cancelErr = context.DeadlineExceeded
			} else {
				o.cancelErr = context.DeadlineExceeded
			}
			q := protocol.CallControlPayload{ID: id, ControlID: "slow", Op: tc.op}
			slow := o.start(t, s, q)
			select {
			case <-o.arrived:
			case <-time.After(5 * time.Second):
				t.Fatal("执行端没有收到首条请求")
			}
			s.SetOwnerClient(between)
			fast := protocol.CallControlPayload{ID: id, ControlID: "fast", Op: "cancel"}
			res, err := controlCalls(t, s, fast)
			close(o.release)
			late := <-slow
			if err != nil {
				t.Fatal(err)
			}
			if tc.confirmedLast {
				if res.Reason != "cancel_unconfirmed" || late.err != nil || late.result.Exec != store.CallExecCancelled {
					t.Fatalf("在途确认未保留 %+v %+v", res, late)
				}
			} else if res.Exec != store.CallExecCancelled || !spv2.IsCode(late.err, spv2.CodeConflict) {
				t.Fatalf("取消后迟到的控制应冲突 %+v %+v", res, late)
			}
			if row := mustCallRow(t, st, id); row.Observe != store.CallObserveClosed || row.Exec != store.CallExecCancelled || row.RemoteMayContinue || row.Phase != store.CallPhaseCancelled {
				t.Fatalf("取消被覆盖 %+v", row)
			}
			if replay, err := controlCalls(t, s, fast); err != nil || replay != res {
				t.Fatalf("首次回执被改写 %+v %v", replay, err)
			}
		})
	}
}

func TestControlReceiptCallerGone(t *testing.T) {
	s, st, o := newControlReceiptServer(t, 1)
	id := openCallsTestCall(t, s, "w1", store.CallModeOnce, true)
	dispatchCallsTestCall(t, st, id)
	q := protocol.CallControlPayload{ID: id, ControlID: "cancelled-context", Op: "cancel"}
	body := callControlBody(t, q)
	c := testCaller("w1", spv2.AgentRef("agent"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch := make(chan controlReceiptReply, 1)
	o.senders.Go(func() {
		result, err := s.controlCall(ctx, body, c)
		ch <- controlReceiptReply{result, err}
	})
	select {
	case <-o.arrived:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("取消请求未到达执行端")
	}
	first := <-ch
	replay, err := controlCalls(t, s, q)
	if first.err != nil || first.result.Reason != "cancel_unconfirmed" || replay != first.result || err != nil {
		t.Fatalf("上游中断后回执写入异常 %+v %+v %v", first, replay, err)
	}
	if _, _, n, _ := o.counts(); n != 1 {
		t.Fatalf("请求中断后下发了 %d 次", n)
	}
}
