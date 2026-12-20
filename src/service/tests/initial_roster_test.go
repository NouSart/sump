package tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// 模拟中心已读到注册，回执尚未被服务应用时，另一条连接上的首次 configure 抢先到达。
// 设置生效必须来自这次推送。替身不提供可拉取的覆盖值，也不重试握手。
func TestConfigureWhileReceivingInitialRoster(t *testing.T) {
	t.Run("registered", func(t *testing.T) { checkEarlyConfigure(t, false) })
	t.Run("shutdown", func(t *testing.T) { checkEarlyConfigure(t, true) })
}

func checkEarlyConfigure(t *testing.T, stop bool) {
	const name = "joining"
	center, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"), Version: "test",
		Methods: []spv2.Method{{Name: "register", Shape: spv2.ShapeCall, Version: 1}, {Name: "list_settings", Shape: spv2.ShapeCall, Version: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer center.Close()
	ts := httptest.NewUnstartedServer(center.Handler())
	centerURL := "ws://" + ts.Listener.Addr().String() + "/spv2"
	identity := newSignedIdentity(t)
	got := make(chan string, 1)
	allow := make(chan struct{})
	release := sync.OnceFunc(func() { close(allow) })
	center.Handle("register", func(_ context.Context, c *spv2.Call) error {
		var reg protocol.RegisterPayload
		if err := c.Frame.DecodeBody(&reg); err != nil {
			return err
		}
		got <- reg.Addr
		<-allow
		return c.Reply(protocol.RosterPayload{Revision: 1, Services: []protocol.ServiceCard{
			{Name: "settings-center", Addr: centerURL, Pubkey: identity.pub},
			reg.Card(),
		}})
	})
	center.Handle("list_settings", func(_ context.Context, c *spv2.Call) error { return c.Reply(protocol.SettingsResult{}) })
	ts.Start()
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	applied, values := newRecorder()
	s := service.New(service.Config{Name: name, Listen: "127.0.0.1:0", Center: centerURL, KeyFile: "-", SecretFile: "-"})
	s.HandleSetting("test.mode", "first", applied)
	defer s.Shutdown()
	defer release()
	start := make(chan error, 1)
	go func() { start <- s.Start(ctx) }()
	var addr string
	select {
	case addr = <-got:
	case err := <-start:
		t.Fatalf("未等到注册即退出 %v", err)
	case <-ctx.Done():
		t.Fatal("未收到首次注册")
	}
	probe := func(path string, want int) {
		t.Helper()
		base := "http" + strings.TrimSuffix(strings.TrimPrefix(addr, "ws"), "/spv2")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s 返回 %d，期望 %d", path, res.StatusCode, want)
		}
	}
	probe("/healthz", http.StatusOK)
	probe("/readyz", http.StatusServiceUnavailable)
	change := protocol.ConfigurePayload{Key: "test.mode", Value: "next", Default: "first", Overridden: true}
	first, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("settings-center"), spv2.ServiceRef(name), "configure", change)
	if err != nil {
		t.Fatal(err)
	}
	connected := make(chan struct{}, 1)
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected <- struct{}{} }})
	pushed := make(chan error, 1)
	go func() {
		c, err := spv2.Dial(traced, addr, identity.signer("settings-center"))
		if err == nil {
			defer c.Close()
			_, err = c.Call(ctx, first)
		}
		pushed <- err
	}()
	select {
	case <-connected:
	case err := <-pushed:
		t.Fatalf("未连到服务 %v", err)
	case <-ctx.Done():
		t.Fatal("未连接")
	}
	select {
	case err := <-pushed:
		t.Fatalf("服务在安装首次名册前就结束了 configure，错误 %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if len(values()) != 0 {
		t.Fatal("注册前已应用设置")
	}
	if stop {
		s.Shutdown()
		for _, result := range []<-chan error{pushed, start} {
			select {
			case err := <-result:
				if err == nil {
					t.Fatal("关停期间未注册的服务意外成功")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("关停未释放等待中的连接或注册")
			}
		}
		if len(values()) != 0 {
			t.Fatal("关停时处理了等待中的请求")
		}
		return
	}
	release()
	select {
	case err := <-start:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("注册未完成")
	}
	select {
	case err := <-pushed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("没有收到首次 configure 的回执")
	}
	if v := values(); len(v) != 1 || v[0] != "next" {
		t.Fatalf("应用记录 %v，应只有一次", v)
	}
	probe("/readyz", http.StatusOK)
}
