package server

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/hub"
	"github.com/NouSart/sump/spv2"
)

// 在真实 TCP 连接上控制写入和关闭的时点，避免依赖操作系统的套接字缓冲区大小。
type gatedListener struct {
	net.Listener
	accepted chan *gatedSocket
}

func (l *gatedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	s := &gatedSocket{Conn: c, writing: make(chan struct{}, 1), closing: make(chan struct{}, 1), release: make(chan struct{})}
	l.accepted <- s
	return s, nil
}

type gatedSocket struct {
	net.Conn
	stall                     atomic.Bool
	writing, closing, release chan struct{}
}

func (c *gatedSocket) wait(ch chan struct{}) {
	if c.stall.Load() {
		select {
		case ch <- struct{}{}:
		default:
		}
		<-c.release
	}
}

func (c *gatedSocket) Write(p []byte) (int, error) {
	c.wait(c.writing)
	return c.Conn.Write(p)
}

func (c *gatedSocket) Close() error {
	c.wait(c.closing)
	return c.Conn.Close()
}

// 首条写入阻塞，另 64 条排队；第 66 条退役慢订阅。注册、广播、重读都走 SPv2。
func TestSlowSubscriptionReconnectAndReload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	logger := log.New(io.Discard, "", 0)
	settings, err := hub.NewSettings("", logger)
	if err != nil {
		t.Fatal(err)
	}
	// 仅隔离传输层，注册认证另由 strict 中心集成测试覆盖。
	s := &Server{hub: hub.New(logger), settings: settings, logger: logger, authMode: AuthModeOff, lifeCtx: ctx}
	native, err := newNativeServer(s)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewUnstartedServer(native.Handler())
	listener := &gatedListener{httpServer.Listener, make(chan *gatedSocket, 8)}
	httpServer.Listener = listener
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	t.Cleanup(func() { s.hub.Stop(); _ = native.Close() })
	url := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/spv2"
	call := func(c *spv2.Client, from, method string, in, out any) {
		t.Helper()
		f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef(selfServiceName), method, in)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.CallDecode(ctx, f, out); err != nil {
			t.Fatalf("%s.%s: %v", from, method, err)
		}
	}
	type sub struct {
		c    *spv2.Client
		sock *gatedSocket
		keys chan string
	}
	join := func(name string, decl []protocol.Setting) sub {
		t.Helper()
		keys := make(chan string, 128)
		c, err := spv2.Dial(ctx, url, spv2.WithOnEvent(func(f spv2.Frame) {
			if f.Method != protocol.TypeSettings {
				return
			}
			var body protocol.SettingsEventPayload
			if f.DecodeBody(&body) == nil && body.Cause == "report_setting" && len(body.Results) == 1 {
				select {
				case keys <- body.Results[0].Key:
				case <-ctx.Done():
				}
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		var roster protocol.RosterPayload
		call(c, name, "register", protocol.RegisterPayload{Name: name, Addr: "ws://127.0.0.1:1/spv2", Settings: decl}, &roster)
		if len(roster.Services) == 0 {
			t.Fatalf("%s 未收到注册快照", name)
		}
		return sub{c, <-listener.accepted, keys}
	}
	const count = 66
	decl := make([]protocol.Setting, count)
	for i := range decl {
		decl[i] = protocol.Setting{Key: fmt.Sprintf("mode%02d", i), ReadOnly: true}
	}
	src := join("source", decl)
	fast := join("fast", nil)
	slow := join("slow", nil)
	slow.sock.stall.Store(true)
	release := sync.OnceFunc(func() { close(slow.sock.release) })
	defer release()
	wait := func(ch <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(label)
		}
	}
	assertEvent := func(c sub, key string) {
		t.Helper()
		select {
		case got := <-c.keys:
			if got != key {
				t.Fatalf("收到 %s，期望 %s", got, key)
			}
		case <-ctx.Done():
			t.Fatalf("未收到设置事件 %s", key)
		}
	}
	report := func(key string, seq int64) {
		t.Helper()
		p := protocol.ReportSettingPayload{Service: "source", Key: key, Seq: seq, Value: "actual-" + key}
		var out protocol.SettingsResult
		call(src.c, "source", "report_setting", p, &out)
		assertEvent(fast, key)
	}
	for i, item := range decl {
		report(item.Key, int64(i+1))
		if i == 0 {
			wait(slow.sock.writing, "慢订阅的首条写入未开始")
		}
		if i == count-2 {
			if _, ok := s.hub.Conn("slow"); !ok {
				t.Fatal("队列未超过上限就已断开")
			}
		}
	}
	wait(slow.sock.closing, "未开始关闭积压的连接")
	replacement := join("slow", nil)
	report(decl[0].Key, count+1)
	assertEvent(replacement, decl[0].Key)
	release()
	wait(slow.c.Done(), "慢客户端未观测到真实断开")
	report(decl[1].Key, count+2)
	assertEvent(replacement, decl[1].Key)
	var snapshot protocol.SettingsResult
	call(replacement.c, "slow", "list_settings", protocol.SettingsListPayload{Service: "source"}, &snapshot)
	if len(snapshot.Services) != 1 || len(snapshot.Services[0].Settings) != count {
		t.Fatal("重连后未能读取完整设置")
	}
	for i, v := range snapshot.Services[0].Settings {
		if v.Key != decl[i].Key || !v.Reported || v.Actual != "actual-"+v.Key {
			t.Fatalf("重读第 %d 项的实际值错误: %+v", i, v)
		}
	}
}
