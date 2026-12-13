package tests

// 会话服务的集成测试助手：真 WS + 真 SQLite + 设置中心替身。
// 不 import experience / facade / memory，只依赖 session 及其子包。

import (
	"context"
	"errors"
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
	t.Cleanup(registerAuthCenter(sc))
	sc.cards["stub-center"] = protocol.ServiceCard{
		Name: "stub-center", Addr: sc.URL(), Description: "设置中心测试替身",
	}
	return sc
}

// enrollIdentity 把测试身份的验签公钥放进名册：已有名片保留地址与 method，只补公钥
// （strict 下被测服务要用它验该身份的 hello）。登记后广播一次名册。
//
// 测试身份演的就是入口（门户 / 网页终端 / qq）：名片声明 portal 标签，它自签的能力令牌
// 才构成跨会话能力（第四步 E1 加固）。要构造「普通服务自签」的负面用例用 enrollIdentityCaps
// 且不传标签。
func (sc *stubCenter) enrollIdentity(name, pubkey string) {
	sc.enrollIdentityCaps(name, pubkey, protocol.CapPortal)
}

// enrollIdentityCaps 同 enrollIdentity，并给名片声明给定能力标签（空 = 普通服务）。
func (sc *stubCenter) enrollIdentityCaps(name, pubkey string, caps ...string) {
	sc.mu.Lock()
	card, ok := sc.cards[name]
	if !ok {
		card = protocol.ServiceCard{Name: name, Addr: "ws://127.0.0.1:1/spv2", Description: name + " 测试身份"}
	}
	card.Pubkey = pubkey
	card.Capabilities = append([]string(nil), caps...)
	// 每次都广播：旧广播可能覆盖掉刚补的公钥，重播当前快照能让名册收敛。
	sc.cards[name] = card
	roster := sc.snapshotLocked()
	sc.mu.Unlock()
	sc.broadcast(roster)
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

// registerService 用一个原生 call 把替身注册进名册；Pubkey 填测试身份的公钥，
// strict 下被测服务据此验该身份以替身名字发起的 hello。
func registerService(t *testing.T, centerURL, name, addr string) {
	t.Helper()
	c, err := spv2.Dial(context.Background(), centerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call, err := spv2.NewCall("w-reg-"+name, spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{Name: name, Addr: addr, Description: name + " 替身", Pubkey: testPubkey(name)})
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
	// auth 为真时每条调用都按 from 的登记身份签名连接（strict）；为假时保持旧的
	// 「裸拨号 + 自称 from」口径，只给 off 模式下才成立的用例用。
	auth bool
}

func startStubCaller(t *testing.T, centerURL string) *stubCaller {
	t.Helper()
	return startStubCallerMode(t, centerURL, true)
}

// startStubCallerOff 起一个不签名的调用方替身：只给「内部面名册闸门」这类只能在
// off 模式验证的用例用——strict 下陌生身份在 hello 阶段就被拒，进不到业务闸门。
func startStubCallerOff(t *testing.T, centerURL string) *stubCaller {
	t.Helper()
	return startStubCallerMode(t, centerURL, false)
}

func startStubCallerMode(t *testing.T, centerURL string, auth bool) *stubCaller {
	t.Helper()
	c := &stubCaller{auth: auth}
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
	return c.callAs(t, targetURL, work, spv2.ServiceRef("reasoner"), action, input)
}

// callAsRef 同 callAsWork，但调用方身份由用例指定（入口隔离 / owner 视角用）。
func (c *stubCaller) callAsRef(t *testing.T, targetURL, work string, from spv2.Ref, action string, input any) callResult {
	t.Helper()
	return c.callAs(t, targetURL, work, from, action, input)
}

// callAs 以 from 的身份发一跳。strict 下连接身份在握手时确定，所以每个 from 都
// 用一条自己的签名连接（身份必须已在名册里登记，见 dialAs）。
func (c *stubCaller) callAs(t *testing.T, targetURL, work string, from spv2.Ref, action string, input any) callResult {
	t.Helper()
	rp, _ := c.send(t, targetURL, work, from, "", action, input)
	return rp
}

// callAsWithCap 同 callAs，但帧头带一枚能力令牌（"" = 不带；第四步 D3-1b 的跨会话用例用）。
func (c *stubCaller) callAsWithCap(t *testing.T, targetURL, work string, from spv2.Ref, token, action string, input any) callResult {
	t.Helper()
	rp, _ := c.send(t, targetURL, work, from, token, action, input)
	return rp
}

// send 发一跳，同时把回执与原始错误都交给用例：错误码断言（permission_denied 等）要原样
// 拿到 *spv2.Error，不能只靠错误文案。
func (c *stubCaller) send(t *testing.T, targetURL, work string, from spv2.Ref, token, action string, input any) (callResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var conn *spv2.Client
	if c.auth {
		if from.ID == "" {
			t.Fatal("strict 模式下网络调用必须给出调用方身份")
		}
		conn = dialAs(t, ctx, targetURL, "session", from.ID)
	} else {
		var err error
		conn, err = spv2.Dial(ctx, targetURL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	call, err := spv2.NewCall(work, from, spv2.ServiceRef("session"), action, input)
	if err != nil {
		t.Fatal(err)
	}
	call.Cap = token
	resp, err := conn.Call(ctx, call)
	if err != nil {
		var se *spv2.Error
		if errors.As(err, &se) {
			return callResult{OK: false, Error: se.Error()}, err
		}
		return callResult{OK: false, Error: err.Error()}, err
	}
	return callResult{OK: true, Data: resp.Body}, nil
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
	rp := c.callAsWork(t, targetURL, work, "context", protocol.ContextRequest{Work: work, Trigger: trigger})
	if !rp.OK {
		t.Fatalf("context 失败: %s", rp.Error)
	}
	var out protocol.ContextResponse
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		t.Fatalf("context 回执无法解码: %v", err)
	}
	return out
}

// ---------- 会话服务栈 ----------

type stackConfig struct {
	Store *store.Store
	// AuthMode 是被测会话服务的入站认证口径：默认 strict（显式写死，不依赖骨架默认值）。
	AuthMode string
}

// withAuthMode 覆盖被测服务的入站认证口径；只有确实只能在 off 下验证的用例才传 "off"。
func withAuthMode(mode string) func(*stackConfig) {
	return func(c *stackConfig) { c.AuthMode = mode }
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

// waitRosterCapability 等被测服务的名册里 name 的名片出现（或去掉）portal 标签：
// 名册广播是异步的，能力路径的用例要等名册收敛后再断言，否则「被拒」可能只是坏令牌。
func waitRosterCapability(t *testing.T, srv *testStack, name string, want bool) protocol.ServiceCard {
	t.Helper()
	deadline := time.Now().Add(testHandshakeWait)
	for {
		for _, card := range srv.Roster() {
			if card.Name != name {
				continue
			}
			has := false
			for _, got := range card.Capabilities {
				if got == protocol.CapPortal {
					has = true
					break
				}
			}
			if has == want {
				return card
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("名册里 %q 的 portal 标签一直没变成 %v（当前名册 %+v）", name, want, srv.Roster())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// metricsOf 读 session 的 SPv2 metrics。
func metricsOf(t *testing.T, srv *testStack) []spv2.Metric {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn := dialAs(t, ctx, srv.WsURL(), "session", "test")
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

// startSession 起一个接入设置中心替身的会话服务：注册后按名册互相发现。
func startSession(t *testing.T, centerURL string, historyLimit int, opts ...func(*stackConfig)) *testStack {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := stackConfig{Store: st, AuthMode: "strict"}
	for _, opt := range opts {
		opt(&cfg)
	}
	logger := log.New(io.Discard, "", 0)
	sess := session.New(session.Config{
		Name: "session", Listen: "127.0.0.1:0", Center: centerURL,
		Store: st, HistoryLimit: historyLimit, DBPath: "test-session.db",
		AuthMode: cfg.AuthMode, KeyFile: "-", EnrollFile: testEnrollFile(t),
	}, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sess.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Shutdown)
	return &testStack{Server: sess, st: st}
}
