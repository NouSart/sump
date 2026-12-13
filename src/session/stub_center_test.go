package session

// 设置中心替身（原生 /spv2：register 是 call，roster 是 event）。
// 本包的单测用它让被测服务与假对端都真的注册、按名册互相发现——
// 骨架已经不再有「独立模式 + 静态对端」那条路。

import (
	"context"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

type stubCenter struct {
	http *httptest.Server

	mu    sync.Mutex
	cards map[string]protocol.ServiceCard
	calls map[string]*spv2.Call // 服务名 → 该服务的中心连接（roster 事件往这上面推）
}

func startStubCenter(t *testing.T) *stubCenter {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1",
		Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "list_settings", Shape: spv2.ShapeCall},
			{Name: "heartbeat", Shape: spv2.ShapeEvent},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := &stubCenter{cards: map[string]protocol.ServiceCard{}, calls: map[string]*spv2.Call{}}
	srv.Handle("register", sc.handleRegister)
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	srv.Handle("heartbeat", func(context.Context, *spv2.Call) error { return nil })
	sc.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sc.http.Close)
	t.Cleanup(registerAuthCenter(sc))
	// 中心自己也在名册里：服务的 refreshSettings 会按名册调 settings-center。
	sc.cards["settings-center"] = protocol.ServiceCard{
		Name: "settings-center", Addr: sc.URL(), Description: "设置中心测试替身",
	}
	return sc
}

// enrollIdentity 把测试身份的验签公钥放进名册：已有名片保留地址与 method，只补公钥
// （strict 下被测服务要用它验该身份的 hello）。登记后广播一次名册。
func (sc *stubCenter) enrollIdentity(name, pubkey string) {
	sc.mu.Lock()
	card, ok := sc.cards[name]
	if !ok {
		card = protocol.ServiceCard{Name: name, Addr: "ws://127.0.0.1:1/spv2", Description: name + " 测试身份"}
	}
	if card.Pubkey == pubkey {
		sc.mu.Unlock()
		return
	}
	card.Pubkey = pubkey
	sc.cards[name] = card
	roster := sc.snapshotLocked()
	sc.mu.Unlock()
	sc.broadcast(roster)
}

func (sc *stubCenter) URL() string {
	return "ws" + strings.TrimPrefix(sc.http.URL, "http") + "/spv2"
}

// addPlaceholderCard 把一个假对端名片放进名册：名册闸门只看名字与地址，
// 用例不需要真的连上它（地址不可达没关系）。
func (sc *stubCenter) addPlaceholderCard(t *testing.T, name string) {
	t.Helper()
	sc.mu.Lock()
	sc.cards[name] = protocol.ServiceCard{Name: name, Addr: "ws://127.0.0.1:1/spv2", Description: name + " 替身"}
	sc.mu.Unlock()
}

func (sc *stubCenter) handleRegister(_ context.Context, call *spv2.Call) error {
	var reg protocol.RegisterPayload
	if err := call.Frame.DecodeBody(&reg); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	sc.mu.Lock()
	sc.cards[reg.Name] = reg.Card()
	sc.calls[reg.Name] = call
	roster := sc.snapshotLocked()
	sc.mu.Unlock()
	if err := call.Reply(roster); err != nil {
		return err
	}
	sc.broadcast(roster)
	return nil
}

func (sc *stubCenter) snapshotLocked() protocol.RosterPayload {
	names := make([]string, 0, len(sc.cards))
	for n := range sc.cards {
		names = append(names, n)
	}
	sort.Strings(names)
	services := make([]protocol.ServiceCard, 0, len(names))
	for _, n := range names {
		services = append(services, sc.cards[n])
	}
	return protocol.RosterPayload{Services: services, Revision: 1}
}

func (sc *stubCenter) broadcast(roster protocol.RosterPayload) {
	sc.mu.Lock()
	targets := make([]*spv2.Call, 0, len(sc.calls))
	for _, call := range sc.calls {
		targets = append(targets, call)
	}
	sc.mu.Unlock()
	for _, call := range targets {
		_ = call.SendEvent("roster", roster)
	}
}

// waitRosterName 等被测服务的名册里出现某服务（注册广播是异步的）。
func waitRosterName(t *testing.T, srv *Server, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, c := range srv.Roster() {
			if c.Name == name {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("名册中未见 %s", name)
}
