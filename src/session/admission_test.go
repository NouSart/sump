package session

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// 两个服务的常规名额同时占满。经真实 Session → owner 连接下达停止，
// 另一项工具从已握手的连接补报。账本、执行器退出和重送去重都必须成立。
func TestControlAndReportWhileBothServicesFull(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	sc := startStubCenter(t)
	logger := log.New(io.Discard, "", 0)
	db := filepath.Join(t.TempDir(), "session.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := New(Config{Listen: "127.0.0.1:0", Center: sc.URL(), Store: st, DBPath: db,
		KeyFile: "-", EnrollFile: testEnrollFile(t), AuthMode: "strict"}, logger)
	s.SetOwnerClient(NewSPv2OwnerClient(s.Service))
	peer := service.New(service.Config{Name: "executor", Listen: "127.0.0.1:0", Center: sc.URL(),
		KeyFile: "-", SecretFile: "-", Logger: logger})
	job := &fullOwner{stop: make(chan struct{}), stopped: make(chan struct{})}
	peer.SetOwnerControl(job)
	go func() {
		select {
		case <-job.stop:
			close(job.stopped)
		case <-ctx.Done():
		}
	}()

	const limit = 64
	entered, release := make(chan struct{}, 2*limit), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	for _, svc := range []*service.Service{peer, s.Service} {
		svc.HandleNative(spv2.Method{Name: "occupy"}, func(cctx context.Context, c *spv2.Call) error {
			entered <- struct{}{}
			select {
			case <-release:
				return c.Reply(true)
			case <-cctx.Done():
				return cctx.Err()
			}
		})
		if err := svc.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Shutdown)
	}
	waitRosterName(t, s, "executor")
	const work = "control-load"
	seedCallsWork(t, st, work, "owner", "agent-r")
	target := openCallForService(t, s, work, "executor", true, 300000)
	if err := st.SetCallState(ctx, target, store.CallObserveWaiting, store.CallExecRunning, "", "started"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallRemote(ctx, target, "running-job"); err != nil {
		t.Fatal(err)
	}
	result := seedV2Call(t, st, work, "reporter")
	agent := dialAs(t, ctx, s.WsURL(), "session", "agent-r")
	reporter := dialAs(t, ctx, s.WsURL(), "session", "reporter")
	p := t9SignResult(t, work, result, "reporter", reportsig.RoleOwnerTool, doneReport("r-full", 1))
	frame := func() spv2.Frame {
		return t9ReportResultFrame(t, work, result, spv2.ServiceRef("reporter"), p)
	}
	results := make(chan error, 2*limit)
	for _, target := range []struct{ name, addr string }{{"executor", peer.WsURL()}, {"session", s.WsURL()}} {
		client := dialAs(t, ctx, target.addr, target.name, "load")
		for range limit {
			f, err := spv2.NewCall(work, spv2.ServiceRef("load"), spv2.ServiceRef(target.name), "occupy", nil)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				_, err := client.Call(ctx, f)
				results <- err
			}()
		}
	}
	for range 2 * limit {
		select {
		case <-entered:
		case err := <-results:
			t.Fatalf("普通业务提前结束: %v", err)
		case <-ctx.Done():
			t.Fatal("两个服务未达到默认满载")
		}
	}

	ordinary := t9NewFrame(t, work, "", "work_get", spv2.AgentRef("agent-r"), t9Encode(t, map[string]string{"work": work}), nil)
	if _, err := agent.Call(ctx, ordinary); !spv2.IsCode(err, spv2.CodeResourceExhausted) {
		t.Fatalf("满载应拒绝新的普通读: %v", err)
	}
	ctl := protocol.CallControlPayload{ID: target, ControlID: "stop-at-capacity", Op: "cancel"}
	raw, err := t9Send(t, agent, t9NewFrame(t, work, "", "call_control", spv2.AgentRef("agent-r"), callControlBody(t, ctl), nil))
	var receipt protocol.CallControlResult
	if err != nil || protocol.DecodeRaw(raw, &receipt) != nil || receipt.Exec != store.CallExecCancelled {
		t.Errorf("满载时未确认停止: %+v, %v", receipt, err)
	}
	select {
	case <-job.stopped:
	default:
		t.Error("执行端实际任务仍在运行")
	}

	raw, err = t9Send(t, reporter, frame())
	first := reportResultReceipt{}
	if err != nil {
		t.Errorf("满载时终态补报失败: %v", err)
	} else {
		first = t9DecodeResultReceipt(t, raw)
		if first.Status != "recorded" || !first.Ledgered || first.ItemID == "" {
			t.Fatalf("首次补报未生效: %+v", first)
		}
	}
	unblock()
	for range 2 * limit {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	raw, err = t9Send(t, reporter, frame())
	if err != nil {
		t.Fatal(err)
	}
	again := t9DecodeResultReceipt(t, raw)
	if again.Status != "duplicate" || again.ItemID != first.ItemID || !again.Ledgered {
		t.Errorf("释放后重放未指向原消息: %+v", again)
	}
	observed, exec, _, ref := callState(t, st, result)
	if observed != store.CallObserveClosed || exec != store.CallExecDone || ref != again.ItemID ||
		countStoreV2Rows(t, st, "SELECT count(*) FROM messages") != 1 ||
		countStoreV2Rows(t, st, "SELECT count(*) FROM report_receipts") != 1 {
		t.Fatalf("终态或入账数量不符: %s %s %s", observed, exec, ref)
	}
}

type fullOwner struct {
	wireFakeOwner
	stop, stopped chan struct{}
}

func (o *fullOwner) OwnerControl(ctx context.Context, id, op string, _ time.Duration) (string, string, error) {
	if id != "running-job" || op != protocol.OwnerOpCancel {
		return "", "", spv2.ErrCode(spv2.CodeInvalidArgument, "目标错误", false, nil)
	}
	close(o.stop)
	select {
	case <-o.stopped:
		return protocol.OwnerExecCancelled, "", nil
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}
