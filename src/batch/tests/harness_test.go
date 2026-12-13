// Package tests 是 batch 的服务内集成测试：最小"设置中心"替身 + 真 batch 实例 + 一个可批量
// 的目标服务 + 一个"调用方"服务（它同时收补报），全部走 /spv2 原生通信。
package tests

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/batch/payloads"
	"github.com/NouSart/sump/batch/server"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// ---------- 设置中心替身（register 是 call、heartbeat 是 event、roster 是 event）----------

// callerPlaceholderAddr 是「纯调用方身份」在名册里的占位地址：只为让名字连同公钥进名册
// （strict 下每条入站连接都要有名册公钥），它不提供可达的 /spv2。
const callerPlaceholderAddr = "ws://127.0.0.1:1/spv2"

type stubCenter struct {
	srv  *spv2.Server
	http *httptest.Server

	mu    sync.Mutex
	cards map[string]protocol.ServiceCard
	calls map[string]*spv2.Call // 每个注册者的那条 register call（roster 事件沿它推回去）
	ids   *identityKeys         // 替身身份的签名密钥（strict 下名册要带公钥）
}

func startStubCenter(t *testing.T) *stubCenter {
	t.Helper()
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "list_settings", Shape: spv2.ShapeCall},
			{Name: "heartbeat", Shape: spv2.ShapeEvent},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}
	srv, err := spv2.NewServer(card)
	if err != nil {
		t.Fatal(err)
	}
	sc := &stubCenter{srv: srv, cards: map[string]protocol.ServiceCard{}, calls: map[string]*spv2.Call{}, ids: newIdentityKeys()}
	srv.Handle("register", sc.handleRegister)
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	// 心跳是事件，没有回执可发；收下即可（连接还活着就是活着）。
	srv.Handle("heartbeat", func(context.Context, *spv2.Call) error { return nil })
	sc.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sc.http.Close)
	sc.cards["settings-center"] = protocol.ServiceCard{
		Name: "settings-center", Addr: sc.URL(), Description: "设置中心替身",
		Pubkey:  sc.pubkey("settings-center"),
		Methods: []spv2.Method{{Name: "list_settings"}, {Name: "roster"}},
	}
	return sc
}

func (sc *stubCenter) URL() string {
	return "ws" + strings.TrimPrefix(sc.http.URL, "http") + "/spv2"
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

// registerService 用一个原生 register call 把替身登进名册（注册后连接即可关闭）。
// strict 下名册条目要带该身份的公钥：被测服务据此验它入站连接的 hello 签名。
// caps 是名片上的能力标签（第四步 D：扮演门户 / 网页终端的测试调用方声明 portal，
// 它自签的能力令牌才构成能力——见 service.RequireCap 的直调口径）。
func registerService(t *testing.T, sc *stubCenter, name, addr string, caps ...string) {
	t.Helper()
	c, err := spv2.Dial(context.Background(), sc.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call, err := spv2.NewCall("w-reg-"+name, spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{Name: name, Addr: addr, Description: name + " 替身",
			Pubkey: sc.pubkey(name), Capabilities: caps})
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

// ---------- 严格鉴权的替身身份（第四步 B）----------

// identityKeys 给替身身份发签名密钥：strict 下名册要带每条连接的公钥、连接要签名，
// 且帧的 from.id 必须等于连接身份。同一个名字只生成一次密钥——同一个身份既可能先以
// 「纯调用方」占位、后来又由真替身注册真实地址，两处必须复用同一把，否则名册里的公钥
// 和连接签名对不上。
type identityKeys struct {
	mu    sync.Mutex
	seeds map[string][]byte
}

func newIdentityKeys() *identityKeys { return &identityKeys{seeds: map[string][]byte{}} }

// seed 返回名字的 Ed25519 种子（32 字节；没有就现生成），返回副本。
func (k *identityKeys) seed(name string) []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	if s, ok := k.seeds[name]; ok {
		return append([]byte(nil), s...)
	}
	s := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(s); err != nil {
		panic("生成替身签名密钥失败: " + err.Error())
	}
	k.seeds[name] = s
	return append([]byte(nil), s...)
}

// pubkey 返回名字的无填充 base64url 公钥（名册条目里登记的就是它）。
func (k *identityKeys) pubkey(name string) string {
	pub := ed25519.NewKeyFromSeed(k.seed(name)).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// signHelloAs 返回用 name 的密钥签 hello.auth 的 signer：actor 与 name 不一致时握手失败
// （strict 下连接身份就是 from.id，绝不降级成「不带认证的 hello」）。
func signHelloAs(name string, seed []byte) spv2.HelloAuthSigner {
	return func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("身份 %q 的连接声明了 actor %q：strict 下 from.id 必须等于连接身份", name, req.Actor.ID)
		}
		nonceRaw := make([]byte, 16)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: spv2.SignHello(seed, name, nonce, ts)}, nil
	}
}

// pubkey 返回替身名字的公钥（登记名册条目时带上）。
func (sc *stubCenter) pubkey(name string) string { return sc.ids.pubkey(name) }

// shellToken 用 name 自己的签名密钥签一枚含 shell 能力的 owner 令牌（10 分钟）。
//
// 第四步 D 的口径：入口服务（门户 / qq / reasoner）替自己的主体调用执行类服务时，
// 令牌的签发者就是它**自己的连接身份**。测试客户端以某个身份连接，就用那个身份的
// 密钥签——令牌既合法，也不需要伪造别人的身份。
func (sc *stubCenter) shellToken(t *testing.T, name string) string {
	t.Helper()
	token, err := protocol.SignCapability(sc.ids.seed(name), protocol.CapabilityClaims{
		V: 1, Iss: name, Sub: "owner:" + name, Role: protocol.RoleOwner,
		Caps: []string{protocol.CapShell},
		Exp:  time.Now().Add(10 * time.Minute).Unix(),
		Jti:  spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("签发 %q 的 shell 令牌失败: %v", name, err)
	}
	return token
}

// testClient 是带自动能力令牌的测试客户端：调用时帧头没带令牌就补上一枚
// 由它自己签发的 shell 令牌（模拟入口服务替主体调用）。
//
// batch 的 run 从第四步 D 起要求 shell 能力，既有用例全是以测试身份直调 run。
// 这里是**只做加法**的迁移：用例代码不变，令牌由这一个助手统一带上。
// 要验"没有能力"的用例必须用 dialRaw 拿裸客户端——绝不能让助手替被拒绝的路径补上令牌。
type testClient struct {
	*spv2.Client
	t    *testing.T
	sc   *stubCenter
	name string
}

// Call 发一帧（帧头没有令牌时补上自己的那枚）。
func (c *testClient) Call(ctx context.Context, f spv2.Frame) (spv2.Frame, error) {
	return c.Client.Call(ctx, c.withCap(f))
}

// CallDecode 同 Call，把响应体解进 dst。
func (c *testClient) CallDecode(ctx context.Context, f spv2.Frame, dst any) error {
	return c.Client.CallDecode(ctx, c.withCap(f), dst)
}

// withCap 只在帧头令牌为空时补上自己的那枚：只读查询带不带令牌都按原规则走，
// 显式传入的令牌（若有）不被覆盖。
func (c *testClient) withCap(f spv2.Frame) spv2.Frame {
	if f.Cap == "" {
		f.Cap = c.sc.shellToken(c.t, c.name)
	}
	return f
}

// dialAs 以已登记身份 name 连接 batch 的 /spv2，返回可收发帧的测试客户端（测试结束自动关闭）。
//
// 名册是异步广播的：刚补登记的身份可能还没到对端，所以这里只重试**握手**（握手错误在客户端
// 是粘住的，每次换一条新连接），不重试任何业务调用——业务错误一律原样交给用例断言。
func (sc *stubCenter) dialAs(t *testing.T, name, addr string) *testClient {
	t.Helper()
	return &testClient{Client: sc.dialRaw(t, name, addr), t: t, sc: sc, name: name}
}

// dialRaw 与 dialAs 相同，但不自动带能力令牌（验"缺失 / 不足即拒绝"的用例用它）。
func (sc *stubCenter) dialRaw(t *testing.T, name, addr string) *spv2.Client {
	t.Helper()
	sc.ensureCaller(t, name)
	seed := sc.ids.seed(name)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, err := spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(signHelloAs(name, seed)))
		if err != nil {
			cancel()
			t.Fatalf("以 %q 身份连接 %s 失败: %v", name, addr, err)
		}
		_, herr := c.Hello(ctx, spv2.ServiceRef(name), spv2.ServiceRef("batch"))
		cancel()
		if herr == nil {
			t.Cleanup(func() { _ = c.Close() })
			return c
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatalf("以 %q 身份连接 %s 握手失败: %v", name, addr, herr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ensureCaller 给 name 在名册里补一条「纯调用方身份」（占位地址 + 公钥）；已有条目不动
// （真替身注册的真实地址优先，稍后注册也会覆盖占位地址）。
func (sc *stubCenter) ensureCaller(t *testing.T, name string) {
	t.Helper()
	sc.mu.Lock()
	_, ok := sc.cards[name]
	sc.mu.Unlock()
	if ok {
		return
	}
	registerService(t, sc, name, callerPlaceholderAddr, protocol.CapPortal)
}

// waitRoster 轮询被测服务的名册直到出现 name：名册广播是异步的，刚补登记的身份
// （例如一枚令牌的签发者）要等对端收到 roster 事件之后才验得过签。
func waitRoster(t *testing.T, s *service.Service, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, card := range s.Roster() {
			if card.Name == name {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待名册出现 %q 超时（被测服务还没收到 roster 事件）", name)
}

// batchConfig 是测试用的 batch 配置：显式严格口径 + 临时目录里的签名密钥（别写进工作目录）。
func batchConfig(t *testing.T, sc *stubCenter, name, dbPath string) server.Config {
	t.Helper()
	return server.Config{
		Name: name, Listen: "127.0.0.1:0", Center: sc.URL(), DBPath: dbPath,
		AuthMode: service.AuthModeStrict,
		KeyFile:  filepath.Join(t.TempDir(), name+".key"),
	}
}

// ---------- 目标服务：一个可批量的假服务 ----------

type target struct {
	*service.Service
	mu    sync.Mutex
	calls map[string]int
}

func startTarget(t *testing.T, sc *stubCenter) *target {
	t.Helper()
	tg := &target{calls: map[string]int{}}
	tg.Service = service.New(service.Config{
		Name: "worker", Listen: "127.0.0.1:0", Center: sc.URL(), Logger: log.New(testWriter{t}, "", 0),
		// 目标服务也是骨架：同样显式严格口径，密钥落临时目录。
		AuthMode: service.AuthModeStrict,
		KeyFile:  filepath.Join(t.TempDir(), "worker.key"),
	})
	// 动作的可批量标志声明在 method 上（名册以 methods 为准）。
	tg.HandleNative(spv2.Method{Name: "ok", Tool: true, Batchable: true}, func(_ context.Context, call *spv2.Call) error {
		var p struct {
			N int `msgpack:"n"`
		}
		_ = call.Frame.DecodeBody(&p)
		tg.bump("ok")
		return call.Reply(map[string]any{"n": p.N, "doubled": p.N * 2})
	})
	tg.HandleNative(spv2.Method{Name: "fail", Tool: true, Batchable: true}, func(_ context.Context, call *spv2.Call) error {
		tg.bump("fail")
		return call.ReplyError(spv2.CodeInvalidArgument, "目标说这个不行", false, nil)
	})
	tg.HandleNative(spv2.Method{Name: "slow", Tool: true, Batchable: true}, func(ctx context.Context, call *spv2.Call) error {
		var p struct {
			MS int `msgpack:"ms"`
		}
		_ = call.Frame.DecodeBody(&p)
		tg.bump("slow")
		select {
		case <-time.After(time.Duration(p.MS) * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		return call.Reply(map[string]any{"slept": p.MS})
	})
	tg.HandleNative(spv2.Method{Name: "plain", Tool: true}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"ok": true})
	})
	if err := tg.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tg.Shutdown)
	return tg
}

func (tg *target) bump(action string) {
	tg.mu.Lock()
	tg.calls[action]++
	tg.mu.Unlock()
}

func (tg *target) count(action string) int {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	return tg.calls[action]
}

// testWriter 把服务日志接到 t.Log（失败时能看）。
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Logf("%s", p)
	return len(p), nil
}

// ---------- 调用方替身：直连 batch 的 /spv2 发调用，同时收 report_result ----------

type caller struct {
	name   string
	srv    *spv2.Server
	http   *httptest.Server
	client *testClient // 打 batch /spv2 的连接（自动带自己签发的 shell 令牌）
}

func startCaller(t *testing.T, sc *stubCenter, name, batchURL string, reports chan protocol.AsyncResultPayload) *caller {
	t.Helper()
	c := &caller{name: name}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "report_result", Shape: spv2.ShapeCall},
			// 这个替身同时扮演账本：带 work + report_to 的派发会让 batch 来问 cap_verify
			// （第四步 D 收口：能力由账本裁定，工具有 work 时不再自己猜签发者）。
			{Name: "cap_verify", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.srv = srv
	srv.Handle("cap_verify", func(_ context.Context, call *spv2.Call) error {
		// 本替身不读会话库：带了令牌就回「账本确认、具备 shell」
		// （这个替身验的是补报路由，不是能力口径）。
		if call.Frame.Cap == "" {
			return call.Reply(protocol.CapVerifyResult{OK: false})
		}
		return call.Reply(protocol.CapVerifyResult{OK: true, Caps: []string{protocol.CapShell}})
	})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		var p protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&p); err == nil && reports != nil {
			select {
			case reports <- p:
			default:
			}
		}
		return call.Reply(map[string]string{"status": "accepted"})
	})
	c.http = httptest.NewServer(srv.Handler())
	t.Cleanup(c.http.Close)
	registerService(t, sc, name, c.URL(), protocol.CapPortal)
	c.client = sc.dialAs(t, name, batchURL)
	return c
}

func (c *caller) URL() string {
	return "ws" + strings.TrimPrefix(c.http.URL, "http") + "/spv2"
}

// call 以该调用方的名义对 batch 发起一次原生 call。
func (c *caller) call(t *testing.T, action string, in any) ([]byte, error) {
	t.Helper()
	f, err := spv2.NewCall("trace-1", spv2.ServiceRef(c.name), spv2.ServiceRef("batch"), action, in)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.client.Call(ctx, f)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// close 断开打 batch 的连接并关掉补报接收端（模拟调用方下线）。
func (c *caller) close() {
	_ = c.client.Close()
	c.http.Close()
}

// ---------- 夹具 ----------

type fixture struct {
	batch   *server.Server
	target  *target
	center  *stubCenter
	probe   *caller
	reports chan protocol.AsyncResultPayload
}

func startFixture(t *testing.T, over func(*server.Config)) *fixture {
	t.Helper()
	sc := startStubCenter(t)
	tg := startTarget(t, sc)
	cfg := batchConfig(t, sc, "batch", t.TempDir()+"/batch.db")
	if over != nil {
		over(&cfg)
	}
	b := server.New(cfg, log.New(testWriter{t}, "[batch] ", 0))
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Shutdown)

	f := &fixture{batch: b, target: tg, center: sc, reports: make(chan protocol.AsyncResultPayload, 64)}
	f.probe = startCaller(t, sc, "probe", b.WsURL(), f.reports)
	return f
}

// next 等一条补报。
func (f *fixture) next(t *testing.T, within time.Duration) protocol.AsyncResultPayload {
	t.Helper()
	select {
	case p := <-f.reports:
		return p
	case <-time.After(within):
		t.Fatalf("%s 内没有收到补报", within)
		return protocol.AsyncResultPayload{}
	}
}

// quiet 确认在窗口内没有更多补报。
func (f *fixture) quiet(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case p := <-f.reports:
		t.Fatalf("不该再收到补报，却收到: phase=%s text=%q", p.Phase, p.Text)
	case <-time.After(within):
	}
}

// ---------- 调用助手 ----------

func mustRaw(v any) msgpack.RawMessage {
	raw, err := protocol.EncodePayload(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func items(n int) []payloads.BatchItem {
	out := make([]payloads.BatchItem, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, payloads.BatchItem{Input: mustRaw(map[string]any{"n": i})})
	}
	return out
}

func (f *fixture) callRun(t *testing.T, p payloads.BatchRunPayload) (payloads.BatchRunResult, error) {
	t.Helper()
	raw, err := f.probe.call(t, "run", p)
	if err != nil {
		return payloads.BatchRunResult{}, err
	}
	var res payloads.BatchRunResult
	if err := protocol.DecodeRaw(raw, &res); err != nil {
		t.Fatal(err)
	}
	return res, nil
}

func (f *fixture) mustRun(t *testing.T, p payloads.BatchRunPayload) payloads.BatchRunResult {
	t.Helper()
	res, err := f.callRun(t, p)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *fixture) call(t *testing.T, action string, in any) ([]byte, error) {
	t.Helper()
	return f.probe.call(t, action, in)
}

func decodeInto[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var out T
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustCall[T any](f *fixture, t *testing.T, action string, in any) T {
	t.Helper()
	raw, err := f.call(t, action, in)
	if err != nil {
		t.Fatal(err)
	}
	return decodeInto[T](t, raw)
}

func (f *fixture) status(t *testing.T, id string) payloads.BatchStatusResult {
	t.Helper()
	return mustCall[payloads.BatchStatusResult](f, t, "status", payloads.BatchStatusPayload{ItemID: id})
}

func (f *fixture) waitPhase(t *testing.T, id, want string, within time.Duration) payloads.BatchStatusResult {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		s := f.status(t, id)
		if s.Phase == want {
			return s
		}
		time.Sleep(20 * time.Millisecond)
	}
	s := f.status(t, id)
	t.Fatalf("%s 内没到 phase=%s，当前 %s（ok=%d failed=%d pending=%d）", within, want, s.Phase, s.Ok, s.Failed, s.Pending)
	return s
}

func (f *fixture) control(t *testing.T, p payloads.BatchControlPayload) payloads.BatchControlResult {
	t.Helper()
	return mustCall[payloads.BatchControlResult](f, t, "control", p)
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func countOccurrences(s, sub string) int { return strings.Count(s, sub) }
