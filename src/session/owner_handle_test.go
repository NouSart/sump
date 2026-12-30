package session

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// 用户停止等待后仍可主动核实远端。只读查询不改变原取消回执，也不重新打开等待。
func TestOwnerStatusAfterUnconfirmedCancel(t *testing.T) {
	owner := &fakeOwner{cancelExec: protocol.OwnerExecRunning, statusRecovery: true}
	s, st := newOwnerContractServer(t, owner)
	seedCallsWork(t, st, "w", "alice", "agent")
	id := openReconcileCall(t, s, "w", "worker", 300000)
	markReconcileRunning(t, st, id, "handle")
	ctl := protocol.CallControlPayload{ID: id, ControlID: "cancel", Op: "cancel"}
	got, err := controlCalls(t, s, ctl)
	if err != nil || got.Reason != "cancel_unconfirmed" {
		t.Fatalf("取消未确认时回执错误 %+v %v", got, err)
	}
	before := mustCallRow(t, st, id)
	for _, state := range []string{protocol.OwnerExecRunning, protocol.OwnerExecCancelled} {
		owner.statusStates = map[string]string{"handle": state}
		out, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: []string{id}})
		if err != nil || !out.OwnerRecoveryComplete || len(out.Items) != 1 || out.Items[0].Exec != state || out.Items[0].Observe != store.CallObserveClosed {
			t.Errorf("未确认取消后仍可核对执行状态 %s: %+v %v", state, out, err)
		}
	}
	if after := mustCallRow(t, st, id); !reflect.DeepEqual(before, after) {
		t.Fatal("主动查询改写了取消记录")
	}
	if repeat, err := controlCalls(t, s, ctl); err != nil || repeat != got {
		t.Fatalf("控制重放有变 %+v %v", repeat, err)
	}
}

func TestOwnerAnswerCannotReplaceConfirmedOutcome(t *testing.T) {
	owner := &fakeOwner{statusRecovery: true, statusStates: map[string]string{"handle": protocol.OwnerExecRunning}}
	s, st := newOwnerContractServer(t, owner)
	seedCallsWork(t, st, "w", "alice", "agent")
	id := openReconcileCall(t, s, "w", "worker", 300000)
	markReconcileRunning(t, st, id, "handle")
	if err := st.SetCallState(t.Context(), id, store.CallObserveClosed, store.CallExecDone, store.CallPhaseDone, ""); err != nil {
		t.Fatal(err)
	}
	got, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: []string{id}})
	if err != nil || len(got.Items) != 1 || got.Items[0].Exec != store.CallExecDone || got.Items[0].Phase != store.CallPhaseDone {
		t.Fatalf("终态被覆盖 %+v %v", got, err)
	}
}

func TestOwnerStatusAfterOwnerFindsHandle(t *testing.T) {
	owner := &fakeOwner{statusRecovery: true}
	s, st := newOwnerContractServer(t, owner)
	seedCallsWork(t, st, "w", "alice", "agent")
	id := openReconcileCall(t, s, "w", "worker", 300000)
	markReconcileRunning(t, st, id, "handle")
	s.reconcileCallsTo(t.Context(), nil)
	before := mustCallRow(t, st, id)
	if before.Phase != store.CallPhaseOrphaned {
		t.Fatalf("预期原先未找到句柄 %+v", before)
	}
	owner.statusStates = map[string]string{"handle": protocol.OwnerExecRunning}
	got, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: []string{id}})
	if err != nil || len(got.Items) != 1 || got.Items[0].Exec != store.CallExecRunning || got.Items[0].Phase != "" {
		t.Errorf("已重新找到的句柄不应仍显示丢失 %+v %v", got, err)
	}
	if !reflect.DeepEqual(mustCallRow(t, st, id), before) {
		t.Error("查询提前改写了账本")
	}
	s.reconcileCallsTo(t.Context(), nil)
	if row := mustCallRow(t, st, id); row.Exec != store.CallExecRunning || row.Phase != "" {
		t.Errorf("后台对账未同步 %s/%s", row.Exec, row.Phase)
	}
}

func TestOwnerStatusMalformedWireReply(t *testing.T) {
	for _, value := range []string{"", "out-of-contract"} {
		sc := startStubCenter(t)
		fake := &wireFakeOwner{complete: true, states: map[string]string{
			"bad": value, "good": protocol.OwnerExecPaused, "extra": protocol.OwnerExecDone,
		}}
		startWireOwner(t, sc.URL(), "worker", fake)
		s, _ := newWireOwnerSession(t, sc.URL(), "worker")
		states, complete, err := s.owner().Status(t.Context(), "worker", []string{"bad", "good", "missing"})
		if err != nil || complete || len(states) != 1 || states["good"] != protocol.OwnerExecPaused {
			t.Errorf("无效执行状态 %q 不应证明其他句柄丢失，仍可用有效回答 %v %v %v", value, states, complete, err)
		}
	}
}

func TestOwnerStatusInvalidExecIsNotEvidence(t *testing.T) {
	owner := &fakeOwner{statusRecovery: true, statusStates: map[string]string{"bad": "out-of-contract", "good": protocol.OwnerExecPaused}}
	s, st := newOwnerContractServer(t, owner)
	seedCallsWork(t, st, "w", "alice", "agent")
	var ids []string
	for _, handle := range []string{"bad", "missing", "good"} {
		id := openReconcileCall(t, s, "w", "worker", 300000)
		markReconcileRunning(t, st, id, handle)
		ids = append(ids, id)
	}
	got, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: ids})
	if err != nil || got.OwnerRecoveryComplete || len(got.Items) != 3 || got.Items[0].Exec != store.CallExecRunning || got.Items[1].Phase != "" || got.Items[2].Exec != store.CallExecPaused {
		t.Errorf("异常回答不应改变状态或证明其他句柄丢失 %+v %v", got, err)
	}
	s.reconcileCallsTo(t.Context(), nil)
	for i, id := range ids {
		want := store.CallExecRunning
		if i == 2 {
			want = store.CallExecPaused
		}
		if row := mustCallRow(t, st, id); row.Exec != want || row.Phase != "" {
			t.Errorf("第%d项误合并为 %s/%s", i, row.Exec, row.Phase)
		}
	}
}

// 同一执行服务在不同工作里复用句柄。owner_status 和 owner_control 都只能传句柄。
func TestOwnerHandleReusedAcrossWorks(t *testing.T) {
	owner := &fakeOwner{statusRecovery: true, statusStates: map[string]string{"shared": protocol.OwnerExecDone, "unique": protocol.OwnerExecPaused}}
	s, st := newOwnerContractServer(t, owner)
	add := func(work, handle string) string {
		id := openReconcileCall(t, s, work, "worker", 300000)
		markReconcileRunning(t, st, id, handle)
		return id
	}
	seedCallsWork(t, st, "w1", "alice", "agent")
	seedCallsWork(t, st, "w2", "bob", "agent")
	a, b, unique := add("w1", "shared"), add("w2", "shared"), add("w1", "unique")
	states := []store.CallRow{mustCallRow(t, st, a), mustCallRow(t, st, b)}
	got, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: []string{a, unique}})
	if err != nil || len(got.Items) != 2 {
		t.Fatalf("查询失败 %+v %v", got, err)
	}
	if got.OwnerRecoveryComplete || got.Items[0].Exec != store.CallExecUnknown || got.Items[0].Phase != "" || got.Items[1].Exec != store.CallExecPaused {
		t.Errorf("同名句柄的答案不能归给任意工作，独立句柄仍应可查 %+v", got)
	}
	for _, op := range []string{"pause", "cancel"} {
		_, err := controlCalls(t, s, protocol.CallControlPayload{ID: a, ControlID: "op-" + op, Op: op})
		if !spv2.IsCode(err, spv2.CodeConflict) {
			t.Errorf("控制 %s 未拒绝歧义句柄 %v", op, err)
		}
	}
	if p, r, c, _ := owner.counts(); p+r+c != 0 {
		t.Errorf("向无法定位的对象发出了 %d 条控制", p+r+c)
	}
	s.reconcileCallsTo(t.Context(), nil)
	for _, row := range states {
		if current := mustCallRow(t, st, row.ID); !reflect.DeepEqual(current, row) {
			t.Errorf("对账或控制改写了 %s 的本地状态 %s", row.Work, current.Exec)
		}
	}
	if row := mustCallRow(t, st, unique); row.Exec != store.CallExecPaused {
		t.Errorf("独立句柄对账失败 %s", row.Exec)
	}
}

// 控制已经发出后出现第二个同名记录，旧回执不能作为唯一归属证明。
func TestOwnerHandleReusedDuringControl(t *testing.T) {
	s, st, o := newControlReceiptServer(t, 1)
	seedCallsWork(t, st, "w2", "bob", "agent")
	a := openReconcileCall(t, s, "w1", "worker", 300000)
	b := openReconcileCall(t, s, "w2", "worker", 300000)
	markReconcileRunning(t, st, a, "shared")
	reply := o.start(t, s, protocol.CallControlPayload{ID: a, ControlID: "cancel", Op: "cancel"})
	select {
	case <-o.arrived:
	case <-time.After(3 * time.Second):
		close(o.release)
		t.Fatal("未发出控制")
	}
	markReconcileRunning(t, st, b, "shared")
	close(o.release)
	if got := <-reply; !spv2.IsCode(got.err, spv2.CodeConflict) {
		t.Errorf("迟到回执不能确认归属 %+v %v", got.result, got.err)
	}
	if row := mustCallRow(t, st, a); row.Exec != store.CallExecRunning {
		t.Errorf("迟到回执改写账本 %s", row.Exec)
	}
}

type onStatusOwner struct {
	fakeOwner
	arrive func()
}

func (o *onStatusOwner) Status(ctx context.Context, service string, ids []string) (map[string]string, bool, error) {
	o.arrive()
	return o.fakeOwner.Status(ctx, service, ids)
}

func TestOwnerReplyWithChangedBinding(t *testing.T) {
	for _, mode := range []string{"query", "reconcile"} {
		t.Run(mode, func(t *testing.T) {
			owner := &onStatusOwner{}
			s, st := newOwnerContractServer(t, owner)
			seedCallsWork(t, st, "w1", "alice", "agent")
			seedCallsWork(t, st, "w2", "bob", "agent")
			a := openReconcileCall(t, s, "w1", "worker", 300000)
			b := openReconcileCall(t, s, "w2", "worker", 300000)
			markReconcileRunning(t, st, a, "shared")
			owner.statusStates = map[string]string{"shared": protocol.OwnerExecDone}
			owner.statusRecovery = true
			owner.arrive = func() { markReconcileRunning(t, st, b, "shared") }
			if mode == "query" {
				got, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: []string{a}})
				if err != nil || got.OwnerRecoveryComplete || len(got.Items) != 1 || got.Items[0].Exec != store.CallExecUnknown {
					t.Errorf("查询在途时出现重名，不能确认旧结果 %+v %v", got, err)
				}
			} else {
				s.reconcileCallsTo(t.Context(), nil)
			}
			if row := mustCallRow(t, st, a); row.Exec != store.CallExecRunning {
				t.Errorf("在途答案改写了已无法区分的句柄 %s", row.Exec)
			}
		})
	}
}

// 同一服务的第二个受理也是真实证据。即使第二次绑定未成功，也不能把按句柄得到的
// 回答判给第一条调用，更不能据此取消。
func TestOwnerHandleCollisionWithinWork(t *testing.T) {
	for _, secondHandle := range []string{"job", "\u3000job\t"} {
		t.Run(secondHandle, func(t *testing.T) {
			env := startReportEnv(t, "agent")
			s, st := env.srv, env.st
			seedReportWork(t, st, "w1", "agent")
			ensureStoreV2Work(t, st, "w1", "agent")
			owner := &fakeOwner{statusRecovery: true, statusStates: map[string]string{"job": protocol.OwnerExecPaused}}
			s.SetOwnerClient(owner)
			create := func() string {
				t.Helper()
				id, err := st.CreateCallWithOptions(t.Context(), "w1", "lookup", "run", store.CallModeOnce, true, 0, 0, store.CallOptions{Wake: store.CallWakeBatch})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			send := func(id string, p protocol.AsyncResultPayload, ledgered bool) {
				t.Helper()
				reply, err := doReport(t, env, "w1", id, spv2.ServiceRef("lookup"), p)
				if err != nil || reply.Ledgered != ledgered {
					t.Fatalf("补报 %s %+v %v", p.ReportID, reply, err)
				}
			}
			a, b := create(), create()
			first := acceptedReport("first", 1)
			first.ItemID = "job"
			send(a, first, true)
			progress := progressReport("progress", 1)
			progress.ItemID = "job"
			send(b, progress, false)
			if mustCallRow(t, st, a).HandleAmbiguous {
				t.Fatal("纯进展消息不参与绑定")
			}
			second := acceptedReport("second", 2)
			second.ItemID = secondHandle
			send(b, second, true)
			if rowA, rowB := mustCallRow(t, st, a), mustCallRow(t, st, b); rowA.RemoteItemID != "job" || !rowA.HandleAmbiguous || rowB.RemoteItemID != "" {
				t.Fatal("应保留首次绑定并标明冲突，禁止重复绑定")
			}
			if n := countStoreV2Rows(t, st, "SELECT COUNT(*) FROM report_receipts WHERE call_id=? AND remote_item_id=? AND phase='accepted'", b, secondHandle); n != 1 {
				t.Fatal("必须保留第二条调用提交的原始句柄")
			}
			ids := []string{a, b}
			got, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: ids})
			if err != nil || got.OwnerRecoveryComplete || len(got.Items) != 2 || got.Items[0].Exec != store.CallExecUnknown || got.Items[1].Exec != store.CallExecRunning {
				t.Errorf("已知同工作重名却仍采信单凭句柄得到的回答 %+v %v", got, err)
			}
			s.reconcileCallsTo(t.Context(), nil)
			for _, id := range ids {
				if row := mustCallRow(t, st, id); row.Exec != store.CallExecRunning {
					t.Errorf("同名句柄使受理回执被错误推进为 %s", row.Exec)
				}
			}
			_, err = controlCalls(t, s, protocol.CallControlPayload{ID: a, ControlID: "stop", Op: "cancel"})
			if !spv2.IsCode(err, spv2.CodeConflict) {
				t.Errorf("重名的远程控制必须拒绝 %v", err)
			}
			if p, r, c, q := owner.counts(); p+r+c+q != 0 {
				t.Errorf("发出了 %d 条不明确控制、%d 次查询", p+r+c, q)
			}
		})
	}
}

func TestConfirmedControlResolvesOrphan(t *testing.T) {
	owner := &fakeOwner{statusRecovery: true, pauseExec: protocol.OwnerExecRunning}
	s, st := newOwnerContractServer(t, owner)
	seedCallsWork(t, st, "w", "alice", "agent")
	id := openReconcileCall(t, s, "w", "worker", 300000)
	markReconcileRunning(t, st, id, "job")
	s.reconcileCallsTo(t.Context(), nil)
	ctl := func(op, key string) store.CallRow {
		t.Helper()
		_, err := controlCalls(t, s, protocol.CallControlPayload{ID: id, ControlID: key, Op: op})
		if err != nil {
			t.Fatal(err)
		}
		return mustCallRow(t, st, id)
	}
	if row := ctl("pause", "failed"); row.Phase != store.CallPhaseOrphaned || row.Reason != "pause_failed" {
		t.Fatalf("暂停未确认应保留观察 %s/%s", row.Phase, row.Reason)
	}
	owner.pauseExec = protocol.OwnerExecPaused
	if row := ctl("pause", "pause"); row.Phase != "" || row.Exec != store.CallExecPaused {
		t.Errorf("明确暂停仍保留失联标记 %s/%s", row.Exec, row.Phase)
	}
	if row := ctl("resume", "resume"); row.Phase != "" || row.Exec != store.CallExecRunning {
		t.Errorf("已恢复仍保留失联标记 %s/%s", row.Exec, row.Phase)
	}
}
