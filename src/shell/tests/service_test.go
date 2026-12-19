// Package tests 是 shell 的服务内集成测试：最小“设置中心”替身 + 真 shell 实例，
// 走真实 WS 通信，命令用真实子进程执行（执行路径本身不假）。
package tests

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/shell/payloads"
	"github.com/NouSart/sump/shell/server"
	"github.com/NouSart/sump/spv2"
)

// ---------- 设置中心的最小替身（SPv2：注册是 call、名册是 event）----------

// callerPlaceholderAddr 是「纯调用方身份」在名册里的占位地址：只为让名字连同公钥进名册
// （strict 下每条入站连接都要有名册公钥），它不提供可达的 /spv2。
const callerPlaceholderAddr = "ws://127.0.0.1:1/spv2"

type stubCenter struct {
	srv  *spv2.Server
	http *httptest.Server

	mu    sync.Mutex
	cards map[string]protocol.ServiceCard
	calls map[string]*spv2.Call
	ids   *identityKeys // 替身身份的签名密钥（strict 下名册要带公钥）
}

func startStubCenter(t *testing.T) *stubCenter {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "list_settings", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := &stubCenter{
		srv: srv, cards: map[string]protocol.ServiceCard{},
		calls: map[string]*spv2.Call{}, ids: newIdentityKeys(),
	}
	srv.Handle("register", sc.handleRegister)
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	sc.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sc.http.Close)
	sc.cards["settings-center"] = protocol.ServiceCard{
		Name: "settings-center", Addr: sc.URL(), Description: "设置中心替身",
		Pubkey: sc.pubkey("settings-center"),
		Methods: []spv2.Method{
			{Name: "list_settings", Shape: spv2.ShapeCall},
			{Name: "roster", Shape: spv2.ShapeCall},
		},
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

// registerService 用一个原生 call 把替身登记进名册（地址就是替身自己的 /spv2）。
// strict 下名册条目要带该身份的公钥：被测服务据此验它入站连接的 hello 签名。
// caps 是名片上的能力标签（第四步 D：扮演门户 / 网页终端的测试调用方声明 portal，
// 这样它自签的能力令牌才构成能力——见 service.RequireCap 的直调口径）。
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

// adminToken 用替身中心自己的密钥签一条含 admin 能力的 owner 令牌（10 分钟）。
//
// 第四步 C 起 configure 只接受「持 admin 能力的调用方」或「设置中心自己的连接身份」；
// 以普通身份（caller）下发设置的用例必须带上这样一条令牌。签发者是名册里的
// settings-center（名册条目带它的公钥），被测服务据此验签。
func (sc *stubCenter) adminToken(t *testing.T) string {
	t.Helper()
	token, err := protocol.SignCapability(sc.ids.seed("settings-center"), protocol.CapabilityClaims{
		V: 1, Iss: "settings-center", Sub: "owner:shell-test", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapAdmin},
		Exp:  time.Now().Add(10 * time.Minute).Unix(),
		Jti:  spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("签发管理令牌失败: %v", err)
	}
	return token
}

// shellToken 用 name 自己的签名密钥签一枚含 shell 能力的 owner 令牌（10 分钟）。
//
// 第四步 D 的口径：入口服务（门户 / qq / reasoner）替自己的主体调用执行类服务时，
// 令牌的签发者就是它**自己的连接身份**。测试客户端以某个身份连接，就用那个身份的
// 密钥签——这样令牌既是合法的，也不需要伪造别人的身份。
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
// 为什么放在客户端而不是每个用例里：shell 的 run 从第四步 D 起要求 shell 能力，
// 既有用例全都是以测试身份直调 run。这里是**只做加法**的迁移：用例代码不变，
// 令牌由这一个助手统一带上。要验"没有能力"的用例必须用 dialRaw 拿裸客户端——
// 绝不能让助手替被拒绝的路径补上令牌。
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

// withCap 只在帧头令牌为空时补上自己的那枚：显式传入的管理令牌（configure）不被覆盖。
func (c *testClient) withCap(f spv2.Frame) spv2.Frame {
	if f.Cap == "" {
		f.Cap = c.sc.shellToken(c.t, c.name)
	}
	return f
}

// dialAs 以已登记身份 name 连接 shell 的 /spv2，返回可收发帧的测试客户端（测试结束自动关闭）。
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
		_, herr := c.Hello(ctx, spv2.ServiceRef(name), spv2.ServiceRef("shell"))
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

// waitRoster 轮询被测服务的名册直到出现 name：名册广播是异步的，刚补登记的身份
// （例如一枚令牌的签发者）要等对端收到 roster 事件之后才验得过签。
//
// 骨架的 Resolve / 验签从不等待名册（fail closed，见 service.verifyHelloAuth 与
// service.RequireCap）：名册没到就立刻拒绝。所以用例必须自己等，不能靠"注册完就发调用"。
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

// ---------- 调用方替身：收补报 ----------

// observedReport 是一条收到的补报：载荷 + 帧头里与账本相关的字段。
// call_id 单独留一份：第三步 M1 起补报要回传调用账本标识（帧头 call_id）。
type observedReport struct {
	payload protocol.AsyncResultPayload
	callID  string // 补报帧头 call_id（未走账本时为空）
}

type caller struct {
	srv     *spv2.Server
	http    *httptest.Server
	reports chan observedReport
	seen    []observedReport // 已到但当前断言还用不上的补报（不能丢，见 waitReportItem）

	mu          sync.Mutex
	capVerifies int // 替身作为账本被问过几次 cap_verify（第四步 D 收口的接线证据）
}

func (c *caller) capVerifyCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.capVerifies
}

func startCaller(t *testing.T, sc *stubCenter, name string) *caller {
	t.Helper()
	c := &caller{reports: make(chan observedReport, 16)}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "report_result", Shape: spv2.ShapeCall},
			// 这个替身同时扮演账本：带 work + report_to 的派发会让 shell 来问 cap_verify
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
		// 本替身不读会话库：带了令牌就回「账本确认、具备 shell」——
		// 这个替身验的是补报路由 / 握手，不是能力口径（能力口径在 capability_test.go）。
		if call.Frame.Cap == "" {
			return call.Reply(protocol.CapVerifyResult{OK: false})
		}
		c.mu.Lock()
		c.capVerifies++
		c.mu.Unlock()
		return call.Reply(protocol.CapVerifyResult{OK: true, Caps: []string{protocol.CapShell}})
	})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		var p protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&p); err == nil {
			select {
			case c.reports <- observedReport{payload: p, callID: call.Frame.CallID}:
			default:
			}
		}
		// 回执带 status：shell 只对 ignored 做短暂重试。
		return call.Reply(map[string]any{"status": "ok"})
	})
	c.http = httptest.NewServer(srv.Handler())
	t.Cleanup(c.http.Close)
	registerService(t, sc, name, c.URL(), protocol.CapPortal)
	return c
}

func (c *caller) URL() string {
	return "ws" + strings.TrimPrefix(c.http.URL, "http") + "/spv2"
}

// waitReport 取一条指定阶段的补报（超时即失败）。
// 只有一条命令在跑时用它；并存多条命令时必须用 waitReportItem 认句柄。
func waitReport(t *testing.T, c *caller, phase string) protocol.AsyncResultPayload {
	t.Helper()
	return takeReport(t, c, phase, "").payload
}

// waitObserved 取一条指定阶段的补报，连同它的帧头 call_id 一起返回（账本用例认帧头）。
func waitObserved(t *testing.T, c *caller, phase string) observedReport {
	t.Helper()
	return takeReport(t, c, phase, "")
}

// waitReportItem 取指定条目（句柄）的指定阶段补报。
//
// 为什么按句柄等：补报由骨架的 Fire 各自成 goroutine 投递，**条目之间的到达顺序没有保证**
// （CI 上实测到过：第三条的「被拒」早于第二条的「已排队」）。所以这里
//   - 不匹配的补报留着而不丢掉——丢掉会把后面还要用的那条吃掉，最后一条等待必然超时；
//   - 断言认句柄，不认「第几条到」。
func waitReportItem(t *testing.T, c *caller, phase, itemID string) protocol.AsyncResultPayload {
	t.Helper()
	return takeReport(t, c, phase, itemID).payload
}

// assertNoReports 在一个观察窗口内确认这个调用方一条补报都没收到。
// 「补报只发单一目标、不双发」与「旧调用方不该收到 accepted」两条都靠它取证。
func assertNoReports(t *testing.T, c *caller, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		drainReports(c)
		time.Sleep(20 * time.Millisecond)
	}
	drainReports(c)
	if len(c.seen) > 0 {
		t.Fatalf("不该收到的补报却到了（%d 条）: %v", len(c.seen), phasesOf(c.seen))
	}
}

// drainReports 把渠道里已经到达的补报全部搬进 seen（不消费、不丢弃）。
func drainReports(c *caller) {
	for {
		select {
		case p := <-c.reports:
			c.seen = append(c.seen, p)
		default:
			return
		}
	}
}

func takeReport(t *testing.T, c *caller, phase, itemID string) observedReport {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		for i, p := range c.seen {
			if p.payload.Phase == phase && (itemID == "" || p.payload.ItemID == itemID) {
				c.seen = append(c.seen[:i], c.seen[i+1:]...)
				return p
			}
		}
		select {
		case p := <-c.reports:
			c.seen = append(c.seen, p)
		case <-deadline:
			t.Fatalf("等待补报超时：phase=%s item=%q；已收到 %v", phase, itemID, phasesOf(c.seen))
		}
	}
}

// phasesOf 列出已到的补报，超时时一眼看出是谁先到了。
func phasesOf(ps []observedReport) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, fmt.Sprintf("%s/%s", p.payload.Phase, p.payload.ItemID))
	}
	return out
}

// TestWaitReportItemIgnoresArrivalOrder：补报按**倒序**到达（CI 上真实发生过），
// 三条仍应各自认领得到——旧写法（不匹配即丢）在这里会丢掉 a 的"被拒"，然后卡在等待。
func TestWaitReportItemIgnoresArrivalOrder(t *testing.T) {
	c := &caller{reports: make(chan observedReport, 8)}
	c.reports <- observedReport{payload: protocol.AsyncResultPayload{ItemID: "c", Phase: "rejected", Text: "队列已满"}}
	c.reports <- observedReport{payload: protocol.AsyncResultPayload{ItemID: "b", Phase: "approved", Text: "已排队"}}
	c.reports <- observedReport{payload: protocol.AsyncResultPayload{ItemID: "a", Phase: "approved", Text: "开始执行"}}

	for _, tc := range []struct{ item, phase, text string }{
		{"a", "approved", "开始执行"},
		{"b", "approved", "已排队"},
		{"c", "rejected", "队列已满"},
	} {
		if p := waitReportItem(t, c, tc.phase, tc.item); p.Text != tc.text {
			t.Fatalf("%s 的补报认错: %+v", tc.item, p)
		}
	}
}

// ---------- shell 实例 ----------

// allowAll 是测试用的“一律通过”裁决（生产默认是 FailClosed，见 approval.go）。
type allowAll struct{}

func (allowAll) Approve(context.Context, server.ApprovalRequest) error { return nil }

func startShell(t *testing.T, sc *stubCenter, cfg server.Config) *server.Server {
	t.Helper()
	cfg.Name = "shell"
	cfg.Listen = "127.0.0.1:0"
	cfg.Center = sc.URL()
	cfg.HeartbeatInterval = 100 * time.Millisecond
	// 第四步 B：被测服务显式跑在严格模式（骨架默认也是它），签名密钥落在临时目录。
	cfg.AuthMode = service.AuthModeStrict
	cfg.KeyFile = filepath.Join(t.TempDir(), "shell.key")
	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(t.TempDir(), "shell.db")
	}
	logger := log.New(os.Stdout, "[shell-test] ", log.LstdFlags|log.Lmicroseconds)
	s := server.New(cfg, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel) // ctx 需活到测试结束：骨架的后台工作（心跳 / 设置拉取）挂在它上面
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// 先停服务，再等执行中的子进程退出，最后才轮到 t.TempDir 的清理。
	// Windows 上子进程还占着工作目录时，TempDir RemoveAll 会报
	// "The process cannot access the file because it is being used by another process"。
	t.Cleanup(func() {
		s.Shutdown()
		deadline := time.Now().Add(15 * time.Second)
		for s.RunningCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
	})
	return s
}

// outcome 把原生 reply 摊平成测试关心的两件事：成功数据 / 错误文本。
type outcome struct {
	OK    bool
	Data  []byte
	Error string
}

// jump 对 shell 发起一次原生 call 并返回结果。
func jump(t *testing.T, c *testClient, to, action string, input any) outcome {
	t.Helper()
	return jumpCap(t, c, "", to, action, input)
}

// jumpCap 与 jump 相同，但把能力令牌填进帧头 cap（改设置类 method 用）。
func jumpCap(t *testing.T, c *testClient, cap, to, action string, input any) outcome {
	t.Helper()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("caller"), spv2.ServiceRef(to), action, input)
	if err != nil {
		t.Fatal(err)
	}
	call.Cap = cap
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, call)
	if err != nil {
		return outcome{Error: err.Error()}
	}
	return outcome{OK: true, Data: resp.Body}
}

// configureAsCaller 以 caller 身份下发一条 shell 设置（带中心签发的管理令牌）。
// 第四步 C 起 configure 必须持 admin 能力，所以走 jumpCap 而不是 jump。
func configureAsCaller(t *testing.T, sc *stubCenter, c *testClient, key, value string) outcome {
	t.Helper()
	return jumpCap(t, c, sc.adminToken(t), "shell", "configure", protocol.ConfigurePayload{Key: key, Value: value})
}

// run 发起一次 run 并断言受理回执的形状（受理即回执：state=queued + 句柄非空）。
func run(t *testing.T, c *testClient, command, workdir string) protocol.ShellRunResult {
	t.Helper()
	rp := jump(t, c, "shell", "run", protocol.ShellRunPayload{Command: command, WorkDir: workdir})
	if !rp.OK {
		t.Fatalf("run 未被受理: %s", rp.Error)
	}
	var res protocol.ShellRunResult
	if err := protocol.DecodeRaw(rp.Data, &res); err != nil {
		t.Fatal(err)
	}
	if res.ItemID == "" || res.Phase != "queued" {
		t.Fatalf("受理回执不符: %+v", res)
	}
	return res
}

// eventData 解出补报里的结构化补充。
func eventData(t *testing.T, p protocol.AsyncResultPayload) payloads.ShellEventData {
	t.Helper()
	var d payloads.ShellEventData
	if err := protocol.DecodeRaw(p.Data, &d); err != nil {
		t.Fatalf("补报 data 解析失败: %v", err)
	}
	return d
}

func preferredBash() (string, bool) {
	for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files (x86)\Git\bin\bash.exe`} {
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p, true
	}
	return "", false
}

// slowCommand 给出“睡 n 秒”的可移植命令，并返回要用哪个解释器执行它
// （测试显式钉住解释器，不靠自动探测的运气；找不到任何一个就跳过用例）。
func slowCommand(t *testing.T, seconds int) (shell string, command string) {
	t.Helper()
	n := strconv.Itoa(seconds)
	if p, ok := preferredBash(); ok {
		return p, "sleep " + n
	}
	if p, err := exec.LookPath("sh"); err == nil {
		return p, "sleep " + n
	}
	if p, err := exec.LookPath("pwsh"); err == nil {
		return p, "Start-Sleep -Seconds " + n
	}
	if p, err := exec.LookPath("powershell"); err == nil {
		return p, "Start-Sleep -Seconds " + n
	}
	if p, err := exec.LookPath("cmd"); err == nil {
		return p, "timeout /t " + n + " /nobreak >nul"
	}
	t.Skip("找不到可用的 shell，跳过与时长相关的用例")
	return "", ""
}

// echoCommand 给出“输出一段文本”的可移植命令（bash / cmd / pwsh 都有 echo）。
func echoCommand(text string) string { return "echo " + text }

// ---------- 用例 ----------

// TestRunIsAcceptedThenRejectedByApproval：受理即回执（不等执行），未接入审批 → 命令不执行、补报未通过。
func TestRunIsAcceptedThenRejectedByApproval(t *testing.T) {
	root := t.TempDir()
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: root}) // 不注入 Approver → FailClosed
	c := sc.dialAs(t, "caller", s.WsURL())

	marker := filepath.Join(root, "marker.txt")
	res := run(t, c, "echo sump > "+marker, "")

	p := waitReport(t, cl, "rejected")
	if p.ItemID != res.ItemID {
		t.Fatalf("补报句柄不符: %s != %s", p.ItemID, res.ItemID)
	}
	if !p.Final {
		t.Fatal("rejected 应为终态（final=true）")
	}
	if !strings.Contains(p.Text, "未执行") {
		t.Fatalf("补报文本未说明未执行: %q", p.Text)
	}
	if d := eventData(t, p); d.Error == "" {
		t.Fatal("结构化补充应带上拒绝原因")
	}
	// 未通过 = 真的没执行。
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("未通过审批的命令却执行了")
	}
}

// TestRunExecutesAfterApproval：审批通过 → approved（非终态）→ done（终态）带退出码与输出。
func TestRunExecutesAfterApproval(t *testing.T) {
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}})
	c := sc.dialAs(t, "caller", s.WsURL())

	res := run(t, c, echoCommand("sump-shell-ok"), "")
	approved := waitReport(t, cl, "approved")
	if approved.Final {
		t.Fatal("approved 不是终态（其后还有执行结果）")
	}
	done := waitReport(t, cl, "done")
	if !done.Final || done.ItemID != res.ItemID {
		t.Fatalf("done 补报不符: %+v", done)
	}
	d := eventData(t, done)
	if d.ExitCode != 0 {
		t.Fatalf("退出码不符: %+v", d)
	}
	if !strings.Contains(d.Stdout, "sump-shell-ok") {
		t.Fatalf("stdout 未包含输出: %q", d.Stdout)
	}
	if d.Shell == "" {
		t.Fatal("结构化补充应记录实际使用的 shell")
	}
}

// TestWorkDirBoundary：工作目录越界 / 不存在 / 指向文件 → 同步拒绝（请求本身不合法，不入队列）。
func TestWorkDirBoundary(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "not-a-dir.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: root, Approver: allowAll{}})
	c := sc.dialAs(t, "caller", s.WsURL())

	if rp := jump(t, c, "shell", "run", protocol.ShellRunPayload{Command: echoCommand("x"), WorkDir: "sub"}); !rp.OK {
		t.Fatalf("根目录内的子目录应可用: %s", rp.Error)
	}
	waitReport(t, cl, "done")

	for _, wd := range []string{"..", filepath.Join(root, ".."), filepath.Join(root, "nope"), file} {
		rp := jump(t, c, "shell", "run", protocol.ShellRunPayload{Command: echoCommand("x"), WorkDir: wd})
		if rp.OK {
			t.Fatalf("越界 / 不存在 / 非目录的工作目录应被拒: %q", wd)
		}
	}
}

// ---------- 并发：来几条跑几条，超了明确拒绝 ----------

// TestUnrelatedCommandsAllStartImmediately：无关联的命令**全部立刻开跑**。
// 旧模型（并发 8 + FIFO 队列）在超过上限时会让后来的干等；现在只有熔断，没有队列。
func TestUnrelatedCommandsAllStartImmediately(t *testing.T) {
	sh, sleep := slowCommand(t, 2)
	sc := startStubCenter(t)
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Shell: sh, Approver: allowAll{}})
	c := sc.dialAs(t, "caller", s.WsURL())

	const n = 5
	for i := 0; i < n; i++ {
		run(t, c, sleep, "")
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if s.RunningCount() == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("应同时有 %d 条在执行，实际 %d 条（有人在排队 = 队列又回来了）", n, s.RunningCount())
}

// TestOverMaxRunningRejectedNotQueued：名额满了 → **同步拒绝**，不是"已排队"。
func TestOverMaxRunningRejectedNotQueued(t *testing.T) {
	sh, sleep := slowCommand(t, 2)
	sc := startStubCenter(t)
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Shell: sh, Approver: allowAll{}, MaxRunning: 1})
	c := sc.dialAs(t, "caller", s.WsURL())

	run(t, c, sleep, "") // 占住唯一的名额
	rp := jump(t, c, "shell", "run", protocol.ShellRunPayload{Command: sleep})
	if rp.OK {
		t.Fatalf("名额满时应同步拒绝，实际受理了: %+v", rp)
	}
	if !strings.Contains(rp.Error, "同时在跑") {
		t.Fatalf("拒绝原因应说清楚是在跑条数达到上限: %q", rp.Error)
	}
}

// TestSerialIsCallersJob：串行是调用方的选择——等上一条的补报再发下一条，总耗时自然串起来。
// 服务不做顺序承诺，也不会替调用方串行。
func TestSerialIsCallersJob(t *testing.T) {
	sh, sleep := slowCommand(t, 1)
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Shell: sh, Approver: allowAll{}})
	c := sc.dialAs(t, "caller", s.WsURL())

	start := time.Now()
	for i := 0; i < 2; i++ {
		res := run(t, c, sleep, "")
		waitReportItem(t, cl, "done", res.ItemID) // 等结果再发下一条 = 串行
	}
	elapsed := time.Since(start)
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("等补报再发下一条应当串行（总耗时 %v，串行应≈2s）", elapsed)
	}
}

// TestTimeoutTerminates：执行超时 → 记录 timed_out 与退出码 -1；命令被终止（不是任它跑完）。
func TestTimeoutTerminates(t *testing.T) {
	sh, sleep := slowCommand(t, 5)
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Shell: sh, Approver: allowAll{}, Timeout: 1200 * time.Millisecond})
	c := sc.dialAs(t, "caller", s.WsURL())

	start := time.Now()
	run(t, c, sleep, "")
	p := waitReport(t, cl, "done")
	d := eventData(t, p)
	if !d.TimedOut || d.ExitCode != -1 {
		t.Fatalf("超时应记录 timed_out 与退出码 -1: %+v", d)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("超时后应立即终止（耗时 %v）", elapsed)
	}
	if !strings.Contains(p.Text, "命令超时") {
		t.Fatalf("补报文本应说明超时: %q", p.Text)
	}
}

// TestOutputTruncated：单流输出超过上限 → 截断并标注总数（命令照常跑完）。
func TestOutputTruncated(t *testing.T) {
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}, MaxOutputBytes: 1024})
	c := sc.dialAs(t, "caller", s.WsURL())

	run(t, c, echoCommand(strings.Repeat("x", 4000)), "")
	waitReport(t, cl, "approved")
	p := waitReport(t, cl, "done")
	d := eventData(t, p)
	if !d.Truncated {
		t.Fatalf("应标记截断: %+v", d)
	}
	if d.StdoutBytes <= 1024 {
		t.Fatalf("stdout_bytes 应为真实总数: %d", d.StdoutBytes)
	}
	if len(d.Stdout) > 1024 {
		t.Fatalf("保留的 stdout 不应超过上限: %d", len(d.Stdout))
	}
	if !strings.Contains(p.Text, "已截断") {
		t.Fatalf("补报文本应标注截断: %q", p.Text)
	}
}

// TestCommandRequired：空命令 → 同步拒绝。
func TestCommandRequired(t *testing.T) {
	sc := startStubCenter(t)
	startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Approver: allowAll{}})
	c := sc.dialAs(t, "caller", s.WsURL())

	if rp := jump(t, c, "shell", "run", protocol.ShellRunPayload{Command: "   "}); rp.OK {
		t.Fatal("空命令应被拒")
	}
}

// TestChineseOutputDecoded：Windows PowerShell 5.1 在中文系统上按系统代码页（GBK）写 stdout，
// 直接当 UTF-8 解会把汉字全换成替换符（模型看到的就是 `2026�10�17�`）。
// 这里用**纯 ASCII 命令**产生中文输出（[char]0x4E2D+[char]0x6587 = 中文），避免参数编码干扰。
// 非 Windows / 无 PowerShell 的环境跳过（该缺陷只在 Windows 代码页下出现）。
func TestChineseOutputDecoded(t *testing.T) {
	if filepath.Separator != '\\' {
		t.Skip("只有 Windows 的 PowerShell 5.1 会按系统代码页输出")
	}
	pwsh, err := exec.LookPath("powershell")
	if err != nil {
		if pwsh, err = exec.LookPath("pwsh"); err != nil {
			t.Skip("没有 PowerShell")
		}
	}
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: t.TempDir(), Shell: pwsh, Approver: allowAll{}})
	c := sc.dialAs(t, "caller", s.WsURL())

	run(t, c, "Write-Output ([char]0x4E2D + [char]0x6587)", "")
	waitReport(t, cl, "approved")
	done := waitReport(t, cl, "done")
	d := eventData(t, done)
	if d.ExitCode != 0 {
		t.Fatalf("退出码不符: %+v", d)
	}
	if !strings.Contains(d.Stdout, "中文") {
		t.Fatalf("中文输出被解坏了（应含「中文」）: %q", d.Stdout)
	}
	if strings.ContainsRune(d.Stdout, 0xFFFD) {
		t.Fatalf("输出里出现了替换符（说明按错误编码解）: %q", d.Stdout)
	}
}
