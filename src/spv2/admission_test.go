package spv2

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// 先完成握手，再占住全部普通名额。传输层取消、业务控制和补报各走原本的入口。
func TestFullServerControlAndReport(t *testing.T) {
	card := wsTestCard(wsTestMethod("produce"), wsTestMethod("read"), wsTestMethod("owner_control"),
		wsTestMethod("call_control"), wsTestMethod("work_cancel"), wsTestMethod("report_result"))
	srv, url := wsStartServer(t, card, WithMaxInflight(1))
	defer srv.Close()
	stopped := make(chan struct{})
	srv.Handle("produce", func(ctx context.Context, c *Call) error {
		defer close(stopped)
		if err := c.SendStream("full", 1, false, "start", ""); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	})
	for _, m := range card.Methods[1:] {
		srv.Handle(m.Name, func(_ context.Context, c *Call) error { return c.Reply(c.Frame.Method) })
	}

	ctx, from, to := wsCtx(t), AgentRef("client"), ServiceRef(wsTestService)
	client := wsDialClient(t, url)
	stream, err := client.Stream(ctx, wsCall(t, from, "produce", nil))
	if err != nil {
		t.Fatal(err)
	}
	nextPart(t, stream)
	requireInflightLimit(t, client, "read")
	for _, method := range []string{"owner_control", "call_control", "work_cancel", "report_result"} {
		frame, err := client.Call(ctx, wsCall(t, from, method, nil))
		var result string
		if err != nil || frame.DecodeBody(&result) != nil || result != method {
			t.Errorf("满载时 %s 无法完成: %v (%q)", method, err, result)
		}
	}
	fresh := wsDialClient(t, url)
	if _, err := fresh.Hello(ctx, from, to); err != nil {
		t.Errorf("满载时新连接握手失败: %v", err)
	} else {
		requireInflightLimit(t, fresh, "read")
		if _, err := fresh.Call(ctx, wsCall(t, from, "report_result", nil)); err != nil {
			t.Errorf("满载时新连接补报失败: %v", err)
		}
	}

	n, err := client.CancelStream(ctx, from, to, wsTestWork, "full")
	if n != 1 || err != nil {
		t.Fatalf("传输层取消: %d, %v", n, err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("生产者没有退出")
	}
	awaitNormalCapacity(t, srv)
	if _, err := client.Call(ctx, wsCall(t, from, "read", nil)); err != nil {
		t.Fatalf("释放后普通业务没有恢复: %v", err)
	}
}

func requireInflightLimit(t *testing.T, client *Client, method string) {
	t.Helper()
	_, err := client.Call(wsCtx(t), wsCall(t, AgentRef("client"), method, nil))
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeResourceExhausted || !e.Retryable {
		t.Fatalf("%s 未明确拒绝超额调用: %v", method, err)
	}
}

// 同时占住补报、控制及允许借用的普通名额，另一类控制和普通业务仍可推进。
func TestReserveIsolation(t *testing.T) {
	card := wsTestCard(wsTestMethod("read"), wsTestMethod("call_control"), wsTestMethod("report_result"))
	srv, url := wsStartServer(t, card, WithMaxInflight(4))
	defer srv.Close()
	entered, release := make(chan string, 12), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	for _, m := range card.Methods {
		srv.Handle(m.Name, func(ctx context.Context, c *Call) error {
			entered <- c.Frame.Method
			select {
			case <-release:
				return c.Reply(true)
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}
	ctx := wsCtx(t)
	client := wsDialClient(t, url)
	done := make(chan error, 12)
	hold := func(method string) {
		t.Helper()
		f := wsCall(t, AgentRef("client"), method, nil)
		go func() {
			_, err := client.Call(ctx, f)
			done <- err
		}()
		select {
		case got := <-entered:
			if got != method {
				t.Fatalf("收到 %q，预期 %q", got, method)
			}
		case err := <-done:
			t.Fatalf("%s 未获并发名额: %v", method, err)
		case <-ctx.Done():
			t.Fatalf("%s 未进入处理器", method)
		}
	}
	for range 4 {
		hold("report_result")
	}
	requireInflightLimit(t, client, "report_result")
	for range 2 {
		hold("call_control")
	}
	requireInflightLimit(t, client, "call_control")
	for range 2 {
		hold("read")
	}
	requireInflightLimit(t, client, "read")
	fresh := wsDialClient(t, url)
	if _, err := fresh.Hello(ctx, AgentRef("other"), ServiceRef(wsTestService)); err != nil {
		t.Fatal(err)
	}
	for method, want := range map[string]float64{"read": 2, "call_control": 2, "report_result": 4} {
		if got := gaugeValue(srv.Metrics().Snapshot(), "sump_inflight_requests", method); got != want {
			t.Fatalf("%s 在途计数 %v，预期 %v", method, got, want)
		}
	}
	unblock()
	for range 8 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	awaitNormalCapacity(t, srv)
}

func TestReserveRequiresDeclaredControl(t *testing.T) {
	for _, method := range []Method{
		{Name: "call_control", Shape: ShapeCall, Tool: true, Input: map[string]any{"type": "object"}},
		{Name: "owner_control", Shape: ShapeCall, LongRunning: true},
		{Name: "report_result", Shape: ShapeCall, Streaming: true},
		{Name: "work_cancel", Shape: ShapeEvent},
		wsTestMethod("cancel"), wsTestMethod("owner_status"),
	} {
		srv, _ := wsStartServer(t, wsTestCard(method))
		if srv.reservedSlots(method.Name) != nil || srv.reservedSlots("unregistered") != nil {
			t.Fatalf("%s 不应占用保留名额", method.Name)
		}
	}
	srv, _ := wsStartServer(t, wsTestCard())
	if srv.reservedSlots("report_result") != nil {
		t.Fatal("未声明的方法不能占用保留名额")
	}
}

func TestReserveKeepsConnectionBound(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("read"), wsTestMethod("report_result")))
	defer srv.Close()
	entered, release := make(chan struct{}, 64), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	srv.Handle("read", func(ctx context.Context, c *Call) error {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return c.Reply(true)
		}
	})
	srv.Handle("report_result", func(_ context.Context, c *Call) error { return c.Reply(true) })
	client := wsDialClient(t, url)
	from, ctx := AgentRef("client"), wsCtx(t)
	done := make(chan error, 64)
	for range 64 {
		f := wsCall(t, from, "read", nil)
		go func() { _, err := client.Call(ctx, f); done <- err }()
	}
	for range 64 {
		select {
		case <-entered:
		case err := <-done:
			t.Fatalf("未达到默认普通负载: %v", err)
		case <-ctx.Done():
			t.Fatal("普通请求未全部进入")
		}
	}
	requireInflightLimit(t, client, "report_result")
	other := wsDialClient(t, url)
	if _, err := other.Call(ctx, wsCall(t, from, "report_result", nil)); err != nil {
		t.Fatal(err)
	}
	unblock()
	for range 64 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	awaitNormalCapacity(t, srv)
}

func awaitNormalCapacity(t *testing.T, srv *Server) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for len(srv.sem)+len(srv.reserve.borrow)+len(srv.reserve.control)+len(srv.reserve.hello)+len(srv.reserve.report) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("并发名额未归还")
		}
		time.Sleep(time.Millisecond)
	}
}

// 已经握手的连接也要能并发停止执行器。停止信号、执行器退出、收到回执分别观察。
func TestFullServerStopRunningOperation(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("run"), wsTestMethod("owner_control")), WithMaxInflight(1))
	defer srv.Close()
	entered, stopped, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	stop := sync.OnceFunc(func() { close(release) })
	defer stop()
	srv.Handle("run", func(ctx context.Context, c *Call) error {
		close(entered)
		select {
		case <-release:
			close(stopped)
			return c.Reply("stopped")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	srv.Handle("owner_control", func(ctx context.Context, c *Call) error {
		stop()
		select {
		case <-stopped:
			return c.Reply("confirmed")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	client := wsDialClient(t, url)
	ctx, from := wsCtx(t), AgentRef("client")
	run := wsCall(t, from, "run", nil)
	done := make(chan error, 1)
	go func() {
		_, err := client.Call(ctx, run)
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("执行器未开始")
	}
	reply, err := client.Call(ctx, wsCall(t, from, "owner_control", map[string]string{"op": "cancel", "id": "job"}))
	var result string
	if err != nil || reply.DecodeBody(&result) != nil || result != "confirmed" {
		t.Fatalf("控制未确认，执行器仍在占用名额: %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("操作未实际停止")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
