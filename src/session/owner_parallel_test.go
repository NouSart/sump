package session

import (
	"context"
	"reflect"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
)

// 挂住首个进入的查询，不依赖服务遍历顺序。另一个服务仍走真实 SPv2。
type gatedStatusClient struct {
	OwnerClient
	first    atomic.Bool
	held     chan string
	release  chan struct{}
	returned chan string
}

func TestOwnerQueryWorkersBoundedAndCancellable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		groups := make(map[string]bool)
		for i := range 100 {
			groups[strconv.Itoa(i)] = true
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var started atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			forEachOwner(ctx, groups, func(string, bool) {
				started.Add(1)
				<-ctx.Done()
			})
		}()
		synctest.Wait()
		if n := started.Load(); n != ownerStatusParallelism {
			t.Errorf("100 组全部阻塞时启动了 %d 组", n)
		}
		cancel()
		<-done
		if n := started.Load(); n != ownerStatusParallelism {
			t.Errorf("取消后又启动了等待中的分组，总数 %d", n)
		}
	})
}

func (c *gatedStatusClient) Status(ctx context.Context, service string, ids []string) (map[string]string, bool, error) {
	if c.first.CompareAndSwap(false, true) {
		c.held <- service
		select {
		case <-c.release:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	states, complete, err := c.OwnerClient.Status(ctx, service, ids)
	c.returned <- service
	return states, complete, err
}

type partialStatusOwner struct{ fakeOwner }

func (c *partialStatusOwner) Status(ctx context.Context, name string, ids []string) (map[string]string, bool, error) {
	switch name {
	case "timeout":
		return nil, false, context.DeadlineExceeded
	case "fault":
		panic("owner query")
	case "missing":
		return nil, true, nil
	default:
		return c.fakeOwner.Status(ctx, name, ids)
	}
}

func TestOwnerPartialStatusKeepsBatchIncomplete(t *testing.T) {
	owner := &partialStatusOwner{}
	owner.statusStates = map[string]string{"job": protocol.OwnerExecDone}
	owner.statusRecovery = true
	s, st := newOwnerContractServer(t, owner)
	seedCallsWork(t, st, "w1", "alice", "agent")
	var ids []string
	for _, service := range []string{"timeout", "missing", "fault", "ready"} {
		id := openReconcileCall(t, s, "w1", service, 300000)
		markReconcileRunning(t, st, id, "job")
		ids = append(ids, id)
	}
	// 恢复标志是整批承诺。即使其中一个服务已恢复，也不能把缺项判为 orphaned。
	ids = append(ids, ids[0])
	got, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: ids})
	if err != nil || got.OwnerRecoveryComplete || len(got.Items) != len(ids) {
		t.Fatalf("部分失败的对账结果 %+v, %v", got, err)
	}
	for i, item := range got.Items {
		want := store.CallExecRunning
		if item.OwnerService == "ready" {
			want = store.CallExecDone
		}
		if item.ID != ids[i] || item.Exec != want || item.Phase != "" {
			t.Errorf("第 %d 项不符合预期 %+v", i, item)
		}
	}
}

func TestOwnerStatusProgressByService(t *testing.T) {
	for _, mode := range []string{"query", "reconcile"} {
		t.Run(mode, func(t *testing.T) {
			sc := startStubCenter(t)
			names := []string{"ownerb", "ownera"}
			for i, exec := range []string{protocol.OwnerExecPaused, protocol.OwnerExecCancelled} {
				startWireOwner(t, sc.URL(), names[i], &wireFakeOwner{complete: true, states: map[string]string{"job": exec}})
			}
			s, st := newWireOwnerSession(t, sc.URL(), names[0])
			waitRosterName(t, s, names[1])
			seedCallsWork(t, st, "w1", "alice", "reasoner")
			var ids []string
			var single []protocol.CallStatusItem
			var before []store.CallRow
			for _, name := range names {
				id := openReconcileCall(t, s, "w1", name, 300000)
				markReconcileRunning(t, st, id, "job")
				ids = append(ids, id)
				before = append(before, mustCallRow(t, st, id))
				got, err := statusCalls(t, s, protocol.CallStatusPayload{IDs: []string{id}})
				if err != nil || !got.OwnerRecoveryComplete || len(got.Items) != 1 {
					t.Fatalf("单项查询 %+v, %v", got, err)
				}
				single = append(single, got.Items[0])
			}
			gate := &gatedStatusClient{
				OwnerClient: s.owner(), held: make(chan string, 1),
				release: make(chan struct{}), returned: make(chan string, 2),
			}
			s.SetOwnerClient(gate)
			body := callStatusBody(t, protocol.CallStatusPayload{IDs: ids})
			caller := callerForIDs(t, s, ids)
			var got protocol.CallStatusResult
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				if mode == "query" {
					got, err = s.callStatus(t.Context(), body, caller)
				} else {
					s.reconcileCallsTo(t.Context(), nil)
				}
			}()
			select {
			case slow := <-gate.held:
				select {
				case fast := <-gate.returned:
					if fast == slow {
						t.Error("受阻的服务在放行前返回")
					}
				case <-time.After(2 * time.Second):
					t.Errorf("%s 受阻，另一服务未能独立返回", slow)
				}
			case <-time.After(2 * time.Second):
				t.Error("未发出状态查询")
			}
			close(gate.release)
			<-done
			if mode == "query" {
				if err != nil || !got.OwnerRecoveryComplete || !slices.Equal(got.Items, single) {
					t.Fatalf("批量结果与按输入顺序的单查不一致 %+v / %+v, %v", got, single, err)
				}
				for i, id := range ids {
					if !reflect.DeepEqual(mustCallRow(t, st, id), before[i]) {
						t.Fatalf("只读查询修改了 %s", id)
					}
				}
			} else {
				for i, id := range ids {
					if row := mustCallRow(t, st, id); row.Exec != single[i].Exec {
						t.Fatalf("对账后 %s 状态为 %s，期望 %s", id, row.Exec, single[i].Exec)
					}
				}
			}
		})
	}
}
