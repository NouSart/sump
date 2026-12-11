package service

// R-027 窗口外未命中的自愈：立即报错的同时异步向设置中心拉一次最新名册，
// 让「对端刚注册、roster 广播还没到或丢了」在下一次调用就能命中；拉取全局限速。

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// rosterStubCenter 是最小设置中心替身：register 回全量名册，roster 拉取计数。
type rosterStubCenter struct {
	srv  *spv2.Server
	http *httptest.Server

	mu    sync.Mutex
	cards []protocol.ServiceCard
	pulls int
}

func startRosterStubCenter(t *testing.T) *rosterStubCenter {
	t.Helper()
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1",
		Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "heartbeat", Shape: spv2.ShapeEvent},
			{Name: "roster", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}
	srv, err := spv2.NewServer(card)
	if err != nil {
		t.Fatal(err)
	}
	c := &rosterStubCenter{srv: srv}
	srv.Handle("register", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(c.roster())
	})
	srv.Handle("heartbeat", func(context.Context, *spv2.Call) error { return nil })
	srv.Handle("roster", func(_ context.Context, call *spv2.Call) error {
		c.mu.Lock()
		c.pulls++
		c.mu.Unlock()
		return call.Reply(c.roster())
	})
	c.http = httptest.NewServer(srv.Handler())
	t.Cleanup(c.http.Close)
	return c
}

func (c *rosterStubCenter) URL() string {
	return "ws" + strings.TrimPrefix(c.http.URL, "http") + "/spv2"
}

func (c *rosterStubCenter) roster() protocol.RosterPayload {
	c.mu.Lock()
	defer c.mu.Unlock()
	return protocol.RosterPayload{Services: append([]protocol.ServiceCard(nil), c.cards...), Revision: 1}
}

func (c *rosterStubCenter) addCard(name, addr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cards = append(c.cards, protocol.ServiceCard{Name: name, Addr: addr})
}

func (c *rosterStubCenter) pullCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pulls
}

// waitPullCount 等中心被拉取名册到 want 次（异步拉取，不能同步断言）。
func waitPullCount(t *testing.T, c *rosterStubCenter, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for c.pullCount() < want {
		if time.Now().After(deadline) {
			t.Fatalf("等名册拉取 %d 次超时：实际 %d 次", want, c.pullCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitResolve 等某名字出现在本地名册（异步拉取的回执落地）。
func waitResolve(t *testing.T, s *Service, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, _, err := s.Resolve(name); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("名册刷新后仍未解析到 %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestCallOutsideWindowPullsRosterThrottled：窗口外未命中 → 立即报错 + 异步拉一次名册；
// 连续未命中被全局 1s 限速；拉回来的名册让下一次调用自愈。
func TestCallOutsideWindowPullsRosterThrottled(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-late", nil)
	center := startRosterStubCenter(t)
	caller := New(Config{
		Name: "caller", Listen: "127.0.0.1:0", Center: center.URL(), SecretFile: "-",
		RosterWaitTimeout: 300 * time.Millisecond, HeartbeatInterval: time.Second,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := caller.Start(ctx); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	t.Cleanup(caller.Shutdown)
	time.Sleep(400 * time.Millisecond) // 启动窗口过去

	// 窗口外连发 3 次未命中：都立即报同一个错，但只触发一次拉取（限速）。
	for i := 0; i < 3; i++ {
		start := time.Now()
		_, err := caller.Call(context.Background(), "peer-late", "echo", "hi", "")
		if err == nil || !strings.Contains(err.Error(), "未知目标服务: peer-late") {
			t.Fatalf("第 %d 次错误 = %v, want 未知目标服务: peer-late", i, err)
		}
		if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
			t.Fatalf("第 %d 次等了 %v：窗口外应立即返回", i, elapsed)
		}
	}
	waitPullCount(t, center, 1)
	time.Sleep(250 * time.Millisecond)
	if got := center.pullCount(); got != 1 {
		t.Fatalf("限速失效：窗口外连续未命中触发了 %d 次名册拉取，want 1", got)
	}

	// 对端「刚注册但广播丢了」：中心名册里有它，本地还没有。
	center.addCard("peer-late", peerURL)
	time.Sleep(time.Second) // 越过全局拉取间隔
	if _, err := caller.Call(context.Background(), "peer-late", "echo", "hi", ""); err == nil ||
		!strings.Contains(err.Error(), "未知目标服务: peer-late") {
		t.Fatalf("窗口外未命中应先报错（异步自愈在后），实际: %v", err)
	}
	waitPullCount(t, center, 2)
	waitResolve(t, caller, "peer-late")

	// 名册已刷新：下一次调用直接命中，不再等待也不再报错。
	raw, err := caller.Call(context.Background(), "peer-late", "echo", "hi", "")
	if err != nil {
		t.Fatalf("名册刷新后调用失败: %v", err)
	}
	var out string
	if err := protocol.DecodeRaw(raw, &out); err != nil || out != "echo:hi" {
		t.Fatalf("回复 = %q, err %v", out, err)
	}
}
