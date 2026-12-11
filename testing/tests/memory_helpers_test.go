package tests

// 跨服务 e2e 用共享助手：设置中心替身、调用方替身、辅助注册。
// 不 import 任何业务服务模块（session/experience），只走 SPv2 网络调用。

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

// stubCenter 是设置中心测试替身：注册即回名册、可查名片。
type stubCenter struct {
	srv  *spv2.Server
	http *httptest.Server

	mu       sync.Mutex
	cards    map[string]protocol.ServiceCard
	settings map[string][]protocol.Setting
	calls    map[string]*spv2.Call
}

func startStubCenter(t *testing.T) *stubCenter {
	t.Helper()
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "heartbeat", Shape: spv2.ShapeEvent},
			{Name: "list_settings", Shape: spv2.ShapeCall},
			{Name: "roster", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}
	srv, err := spv2.NewServer(card)
	if err != nil {
		t.Fatal(err)
	}
	sc := &stubCenter{
		srv: srv, cards: map[string]protocol.ServiceCard{},
		settings: map[string][]protocol.Setting{}, calls: map[string]*spv2.Call{},
	}
	srv.Handle("register", sc.handleRegister)
	srv.Handle("heartbeat", func(_ context.Context, _ *spv2.Call) error { return nil })
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	srv.Handle("roster", sc.handleRoster)
	sc.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sc.http.Close)
	sc.cards["stub-center"] = protocol.ServiceCard{
		Name: "stub-center", Addr: sc.URL(), Description: "设置中心测试替身",
	}
	return sc
}

func (sc *stubCenter) URL() string {
	return "ws" + strings.TrimPrefix(sc.http.URL, "http") + "/spv2"
}

func (sc *stubCenter) DeclaredSettings(name string) []protocol.Setting {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return append([]protocol.Setting(nil), sc.settings[name]...)
}

func (sc *stubCenter) handleRegister(_ context.Context, call *spv2.Call) error {
	var reg protocol.RegisterPayload
	if err := call.Frame.DecodeBody(&reg); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	sc.mu.Lock()
	sc.cards[reg.Name] = reg.Card()
	sc.settings[reg.Name] = reg.Settings
	sc.calls[reg.Name] = call
	roster := sc.snapshotLocked()
	sc.mu.Unlock()
	if err := call.Reply(roster); err != nil {
		return err
	}
	sc.broadcast(roster)
	return nil
}

func (sc *stubCenter) handleRoster(_ context.Context, call *spv2.Call) error {
	sc.mu.Lock()
	roster := sc.snapshotLocked()
	sc.mu.Unlock()
	return call.Reply(roster)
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

// registerService 用一个原生 call 把替身注册进名册（注册后连接即可关闭）。
func registerService(t *testing.T, centerURL, name, addr string) {
	t.Helper()
	c, err := spv2.Dial(context.Background(), centerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call, err := spv2.NewCall("w-reg-"+name, spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{Name: name, Addr: addr, Description: name + " 替身"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		t.Fatalf("%s 注册失败: %v", name, err)
	}
}

// stubCaller 是调用方替身（扮演 reasoner）。
type stubCaller struct {
	srv  *spv2.Server
	http *httptest.Server
}

func startStubCaller(t *testing.T, centerURL string) *stubCaller {
	t.Helper()
	c := &stubCaller{}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "reasoner", Actor: spv2.ServiceRef("reasoner"),
		Version: "stub/1", Methods: []spv2.Method{},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.srv = srv
	c.http = httptest.NewServer(srv.Handler())
	t.Cleanup(c.http.Close)
	registerService(t, centerURL, "reasoner", c.URL())
	return c
}

func (c *stubCaller) URL() string {
	return "ws" + strings.TrimPrefix(c.http.URL, "http") + "/spv2"
}

// callTo 直连版 call：to 指定目标服务本名（session / experience）。
func (c *stubCaller) callTo(t *testing.T, url, to, action string, input any) callResult {
	t.Helper()
	return c.callToAsWork(t, url, to, "trace-test", action, input)
}

// callToAsWork 指定目标服务与帧头 work 的原生调用。
func (c *stubCaller) callToAsWork(t *testing.T, url, to, work, action string, input any) callResult {
	t.Helper()
	conn, err := spv2.Dial(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call, err := spv2.NewCall(work, spv2.ServiceRef("reasoner"), spv2.ServiceRef(to), action, input)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := conn.Call(ctx, call)
	if err != nil {
		return callResult{OK: false, Error: err.Error()}
	}
	return callResult{OK: true, Data: resp.Body}
}

// openWorkOn 直连版 openWork：to 指定目标服务本名。
func (c *stubCaller) openWorkOn(t *testing.T, url, to, work, cid, taskName string) protocol.WorkOpenResult {
	t.Helper()
	rp := c.callToAsWork(t, url, to, work, "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: cid, TaskName: taskName, Boss: "stub-boss",
	})
	if !rp.OK {
		t.Fatalf("work_open 失败: %s", rp.Error)
	}
	var out protocol.WorkOpenResult
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		t.Fatalf("work_open 回执无法解码: %v", err)
	}
	return out
}

// storeV2On 直连版 storeV2：to 指定目标服务本名。
func (c *stubCaller) storeV2On(t *testing.T, url, to, work, cid, taskID, role, content, key string) protocol.StoreResult {
	t.Helper()
	rp := c.callToAsWork(t, url, to, work, "store", protocol.StorePayload{
		ConversationID: cid, Work: work, TaskID: taskID, Boss: "stub-boss",
		Role: role, Content: content, ClientItemID: key,
	})
	if !rp.OK {
		t.Fatalf("store 失败: %s", rp.Error)
	}
	var out protocol.StoreResult
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		t.Fatalf("store 回执无法解码: %v", err)
	}
	return out
}

// contextForOn 直连版 contextFor：to 指定目标服务本名。
// 直连 session 时只回基座；记忆块由调用方用 composeExperience 拼装。
func (c *stubCaller) contextForOn(t *testing.T, url, to, work string, trigger protocol.Trigger) protocol.ContextResponse {
	t.Helper()
	rp := c.callToAsWork(t, url, to, work, "context", protocol.ContextRequest{Work: work, Trigger: trigger})
	if !rp.OK {
		t.Fatalf("context 失败: %s", rp.Error)
	}
	var out protocol.ContextResponse
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		t.Fatalf("context 回执无法解码: %v", err)
	}
	return out
}
