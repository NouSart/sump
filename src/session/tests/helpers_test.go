package tests

// 会话服务的集成测试助手：真 WS + 真 SQLite + 设置中心替身。
// 不 import experience / facade / memory，只依赖 session 及其子包。

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// ---------- 通用类型 ----------

// callResult 是测试侧对一次原生 call 的转述。
type callResult struct {
	OK    bool
	Data  []byte
	Error string
}

// ---------- 设置中心替身 ----------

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

// registerService 用一个原生 call 把替身注册进名册。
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

// ---------- 调用方替身 ----------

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

func (c *stubCaller) call(t *testing.T, targetURL, action string, input any) callResult {
	t.Helper()
	return c.callAsWork(t, targetURL, "trace-test", action, input)
}

func (c *stubCaller) callAsWork(t *testing.T, targetURL, work, action string, input any) callResult {
	t.Helper()
	conn, err := spv2.Dial(context.Background(), targetURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call, err := spv2.NewCall(work, spv2.ServiceRef("reasoner"), spv2.ServiceRef("session"), action, input)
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

// callAsRef 同 callAsWork，但调用方身份由用例指定（入口隔离 / owner 视角用）。
func (c *stubCaller) callAsRef(t *testing.T, targetURL, work string, from spv2.Ref, action string, input any) callResult {
	t.Helper()
	conn, err := spv2.Dial(context.Background(), targetURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call, err := spv2.NewCall(work, from, spv2.ServiceRef("session"), action, input)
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

func (c *stubCaller) openWork(t *testing.T, targetURL, work, cid, taskName string) protocol.WorkOpenResult {
	t.Helper()
	rp := c.callAsWork(t, targetURL, work, "work_open", protocol.WorkOpenPayload{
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

func (c *stubCaller) storeV2(t *testing.T, targetURL, work, cid, taskID, role, content, key string) protocol.StoreResult {
	t.Helper()
	rp := c.callAsWork(t, targetURL, work, "store", protocol.StorePayload{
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

func (c *stubCaller) contextFor(t *testing.T, targetURL, work string, trigger protocol.Trigger) protocol.ContextResponse {
	t.Helper()
	rp := c.callAsWork(t, targetURL, work, "context_base", protocol.ContextRequest{Work: work, Trigger: trigger})
	if !rp.OK {
		t.Fatalf("context_base 失败: %s", rp.Error)
	}
	var out protocol.ContextResponse
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		t.Fatalf("context_base 回执无法解码: %v", err)
	}
	return out
}

// ---------- 会话服务栈 ----------

type stackConfig struct {
	Store *store.Store
	// Registered 为 true 时真的连设置中心并注册（名册闸门测试需要非空名册）。
	Registered bool
}

// testStack 是测试里的会话服务栈。
type testStack struct {
	*session.Server
	st *store.Store
}

func (s *testStack) WsURL() string { return s.Server.WsURL() }
func (s *testStack) Roster() []protocol.ServiceCard {
	return s.Server.Roster()
}
func (s *testStack) SettingValue(key string) string {
	return s.Server.SettingValue(key)
}
func (s *testStack) addPeer(name, addr string) {
	s.Server.SetPeer(name, addr)
}

// metricsOf 读 session 的 SPv2 metrics。
func metricsOf(t *testing.T, srv *testStack) []spv2.Metric {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := spv2.Dial(ctx, srv.WsURL())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	frame, err := spv2.NewCall("metrics-read", spv2.ServiceRef("test"), spv2.ServiceRef("session"), "metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := conn.Call(ctx, frame)
	if err != nil {
		t.Fatal(err)
	}
	var out spv2.MetricsResponse
	if err := protocol.DecodeRaw(resp.Body, &out); err != nil {
		t.Fatalf("解析 metrics 失败: %v", err)
	}
	return out.Metrics
}

// startSession 起一个独立模式的会话服务（不连设置中心）。
// 测试通过 WS 直连；名册注册由 stubCenter 管理。
func startSession(t *testing.T, centerURL string, historyLimit int, opts ...func(*stackConfig)) *testStack {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := stackConfig{Store: st}
	for _, opt := range opts {
		opt(&cfg)
	}
	logger := log.New(io.Discard, "", 0)
	sess := session.New(session.Config{
		Name: "session", Listen: "127.0.0.1:0", Standalone: !cfg.Registered, Center: centerURL,
		Store: st, HistoryLimit: historyLimit, DBPath: "test-session.db",
	}, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sess.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Shutdown)
	return &testStack{Server: sess, st: st}
}
