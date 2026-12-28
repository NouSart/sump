package tests

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

func TestShutdownDisconnectsInboundCalls(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{Name: "incoming", Listen: "127.0.0.1:0", Center: sc.URL(), SecretFile: "-"})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	client := dialAsProbe(t, sc, s, "probe")
	if _, err := client.Hello(ctx, spv2.ServiceRef("probe"), spv2.ServiceRef("incoming")); err != nil {
		t.Fatal(err)
	}
	s.Shutdown()
	select {
	case <-client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("服务已停止，但对端仍持有可用的入站连接")
	}
}

// 故意让中心收到 register 却不发回执。此时首次注册连接还没成为 centerNative。
func TestShutdownDuringInitialRegistration(t *testing.T) {
	center, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "test", Methods: []spv2.Method{{Name: "register", Shape: spv2.ShapeCall, Version: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer center.Close()
	received := make(chan *spv2.EventSender, 1)
	allow := make(chan struct{})
	resume := sync.OnceFunc(func() { close(allow) })
	defer resume()
	done := make(chan struct{})
	center.Handle("register", func(_ context.Context, c *spv2.Call) error {
		received <- c.EventSender()
		<-allow
		defer close(done)
		return c.Reply(protocol.RosterPayload{Revision: 1, Services: []protocol.ServiceCard{{Name: "late", Addr: "ws://127.0.0.1:1/spv2"}}})
	})
	ts := httptest.NewServer(center.Handler())
	defer ts.Close()
	s := service.New(service.Config{Name: "joining", Listen: "127.0.0.1:0", Center: "ws" + strings.TrimPrefix(ts.URL, "http") + "/spv2", KeyFile: "-", SecretFile: "-"})
	defer s.Shutdown()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- s.Start(ctx) }()
	var c *spv2.EventSender
	select {
	case c = <-received:
	case err := <-result:
		t.Fatalf("未到注册阶段即返回 %v", err)
	case <-ctx.Done():
		t.Fatal("未到注册阶段")
	}
	s.Shutdown()
	select {
	case <-c.ConnectionDone():
	case <-time.After(2 * time.Second):
		t.Fatal("关停后首次注册连接仍在等待回执")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) && !errors.Is(err, spv2.ErrConnClosed) {
			t.Fatalf("首次注册未明确中止: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("首次注册未随关停退出")
	}
	resume()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("迟到回执没有结束")
	}
	if got := s.Roster(); len(got) != 0 {
		t.Fatalf("关停后仍应用了迟到名册: %d", len(got))
	}
}

func TestStartStopsOnceAndAllowsRetryAfterFailure(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{Name: "start-once", Listen: "127.0.0.1:0", Center: sc.URL(), KeyFile: "-", SecretFile: "-"})
	defer s.Shutdown()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Start(ctx); err == nil {
		t.Fatal("取消后启动成功")
	}
	ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	old := s.WsURL()
	if err := s.Start(ctx); err == nil || old != s.WsURL() || len(sc.Registers()) != 1 {
		t.Fatal("重复启动替换了运行中的监听")
	}
	s.Shutdown()
	if err := s.Start(ctx); !errors.Is(err, spv2.ErrConnClosed) {
		t.Fatalf("关停后重新启动: %v", err)
	}
}
