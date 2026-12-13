package tests

// 经验服务的集成测试助手：真 WS + 真 SQLite + 设置中心替身。
// 不 import session，只依赖 experience 及其子包。

import (
	"context"
	"database/sql"
	"io"
	"log"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/experience"
	"github.com/NouSart/sump/experience/longterm"
	experiencepayloads "github.com/NouSart/sump/experience/payloads"
	"github.com/NouSart/sump/experience/shared"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
	_ "modernc.org/sqlite"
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
	// 中心自己的名片：名字与连接身份都是 settings-center，地址就是它监听的 /spv2。
	// 被测服务按 -center 地址在名册里反查「哪个名字是设置中心」（见 service/configure_auth.go），
	// 因此这里的名字必须是 settings-center——写成别的名字会让「以设置中心身份下发 configure」
	// 对不上身份而被拒。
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
	// 每次都广播：旧广播可能覆盖掉刚补的公钥，重播当前快照能让名册收敛。
	card.Pubkey = pubkey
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

// declareEntry 以真实注册路径把一个入口服务登记进名册，并在名片上声明它的展示名（title）。
// 「入口怎么显示给人看」现在只有这一个来源：门户自己给自己起名，经验服务按名册渲染，
// 不在核心代码里写死门户名。
func declareEntry(t *testing.T, centerURL, name, title string) {
	t.Helper()
	c, err := spv2.Dial(context.Background(), centerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call, err := spv2.NewCall("w-entry-"+name, spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{
			Name: name, Addr: "ws://127.0.0.1:1/spv2", Title: title,
			Description: name + " 测试入口", Pubkey: testPubkey(name),
		})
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn := dialAs(t, ctx, targetURL, "experience", "reasoner")
	call, err := spv2.NewCall(work, spv2.ServiceRef("reasoner"), spv2.ServiceRef("experience"), action, input)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := conn.Call(ctx, call)
	if err != nil {
		return callResult{OK: false, Error: err.Error()}
	}
	return callResult{OK: true, Data: resp.Body}
}

func (c *stubCaller) openWork(t *testing.T, targetURL, work, cid, taskName string) protocol.WorkOpenResult {
	t.Helper()
	// work_open 是 session 方法，从 experience 侧通过 SPv2 调用。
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

// ---------- 经验服务栈 ----------

type stackConfig struct {
	Shared *shared.Store
}

// testStack 是测试里的经验服务栈。
type testStack struct {
	*experience.Server
	sh *shared.Store
}

func (s *testStack) WsURL() string { return s.Server.WsURL() }
func (s *testStack) Roster() []protocol.ServiceCard {
	return s.Server.Roster()
}
func (s *testStack) SettingValue(key string) string {
	return s.Server.SettingValue(key)
}

// startExperience 起一个接入设置中心替身的经验服务（名册/设置下发走真实注册路径）。
// 假对端也注册到同一个替身，双方按名册互相发现。
func startExperience(t *testing.T, centerURL string, _ int, opts ...func(*stackConfig)) *testStack {
	t.Helper()
	sh, err := shared.Open(filepath.Join(t.TempDir(), "experience.db"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sh.Close() })
	cfg := stackConfig{Shared: sh}
	for _, opt := range opts {
		opt(&cfg)
	}
	logger := log.New(io.Discard, "", 0)
	exp := experience.New(experience.Config{
		Name: "experience", Listen: "127.0.0.1:0",
		Center: centerURL,
		Shared: cfg.Shared, SharedPath: "test-experience.db",
		// 显式严格模式：入站 hello 必须验签，帧的 from.id 必须等于连接身份。
		AuthMode: "strict", KeyFile: "-", EnrollFile: testEnrollFile(t),
	}, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := exp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(exp.Shutdown)
	return &testStack{Server: exp, sh: sh}
}

// openLT 打开一套临时长期记忆库。
func openLT(t *testing.T) *longterm.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "lt.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	lt, err := longterm.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	return lt
}

// findEntry 在条目列表中按内容查找。
func findEntry(entries []longterm.Entry, content string) (longterm.Entry, bool) {
	for _, e := range entries {
		if e.Content == content {
			return e, true
		}
	}
	return longterm.Entry{}, false
}

// callMemory 向 experience 发一次原生调用并等回执（短连接）。
func callMemory(t *testing.T, targetURL, method string, in, out any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn := dialAs(t, ctx, targetURL, "experience", "tester")
	call, err := spv2.NewCall("w-test", spv2.ServiceRef("tester"), spv2.ServiceRef("experience"), method, in)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := conn.Call(ctx, call)
	if err != nil {
		return err
	}
	if out != nil {
		return resp.DecodeBody(out)
	}
	return nil
}

// injectSections 以指定来源 / 查询向 experience 取一次经验四节。
// 门面组合 context 时调的就是这个内部 method：测试直接走它，不经过 session（experience 不持有会话库）。
func injectSections(t *testing.T, caller *stubCaller, srv *testStack, origin, query string) experiencepayloads.InjectResult {
	t.Helper()
	rp := caller.call(t, srv.WsURL(), "inject", experiencepayloads.InjectPayload{
		Viewer: "reasoner", Origin: origin, Query: query,
	})
	if !rp.OK {
		t.Fatalf("inject 失败: %s", rp.Error)
	}
	var out experiencepayloads.InjectResult
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		t.Fatalf("inject 回执无法解码: %v", err)
	}
	return out
}

// sectionText 把四节拼成一段文本，便于沿用「块里有没有某句话」的断言。
func sectionText(out experiencepayloads.InjectResult) string {
	lines := make([]string, 0, len(out.Core)+len(out.Relevant)+len(out.Experience)+len(out.Others))
	lines = append(lines, out.Core...)
	lines = append(lines, out.Relevant...)
	lines = append(lines, out.Experience...)
	lines = append(lines, out.Others...)
	return strings.Join(lines, "\n")
}

// pushConfigure 以设置中心身份向服务地址推送一条 configure（单键）并取回执。
func pushConfigure(t *testing.T, addr string, p protocol.ConfigurePayload) callResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialAs(t, ctx, addr, "experience", "settings-center")
	call, err := spv2.NewCall("trace-cfg", spv2.ServiceRef("settings-center"), spv2.ServiceRef("experience"), "configure", p)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Call(ctx, call)
	if err != nil {
		return callResult{OK: false, Error: err.Error()}
	}
	return callResult{OK: true, Data: resp.Body}
}
