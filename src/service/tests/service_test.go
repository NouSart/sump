// service 骨架测试：注册（声明心跳）→ 断线自动重连并重新注册 → 关停时告别（bye）。
package tests

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"log"
	"net"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// ---------- 设置中心替身（原生 /spv2 控制面） ----------

type stubCenter struct {
	ln  net.Listener
	srv *http.Server

	mu       sync.Mutex
	regs     []protocol.RegisterPayload
	byes     int
	conns    map[*spv2.Call]struct{}
	reports  []reportRecord
	announce []announceRecord        // 收到的设置回传（report_setting）
	settings protocol.SettingsResult // list_settings 的应答

	settingRegistration string // 非空便与内置 configure 协商下发版本，仅在注册回执返回
	beforeSettingsReply func() // 控制下一次快照取出后、回执发出前的时序

	// cards / rev 是替身中心的名册：真中心会把名片（含 pubkey）广播给所有服务，
	// strict 模式下各服务要靠这份名册验对端 hello，所以这里照做。
	cards map[string]protocol.ServiceCard
	rev   int64
	// broadcastMu 串行化「取名册快照 → 发送」这一整段：名册事件必须按 revision 递增的顺序
	// 到达每个服务。注册回执与广播分属不同 goroutine 时，旧快照可能晚于新快照发出——
	// 骨架现在按版本单调应用名册（旧快照会被丢弃），但替身中心不该靠生产代码兜底，
	// 也不该自己制造倒序：实测倒序会让刚登记的身份"从名册里消失"。
	broadcastMu sync.Mutex
	// hellos 是配置了 hello verifier 时收到的 hello.auth（出站签名测试用）。
	hellos []spv2.HelloAuth
	// selfSeed / selfPub 是替身中心自己的签名身份：strict 下各服务用这张名片里的公钥
	// 验「中心发起的那条连接」（configure 下发走的就是它）。
	selfSeed []byte
	selfPub  string
}

// announceRecord 是中心收到的一条设置回传。
type announceRecord struct {
	From string
	P    protocol.ReportSettingPayload
}

// reportRecord 是中心收到的一条错误上报。
type reportRecord struct {
	From string
	P    protocol.ReportPayload
}

func startStubCenter(t *testing.T) *stubCenter {
	t.Helper()
	return newStubCenter(t, false)
}

// startStubCenterAuth 起一个会接收并记录 hello.auth 的替身中心：
// 它只记录、不做验签（验签由测试自己用公钥做），用来证明骨架出站连接确实签了名。
func startStubCenterAuth(t *testing.T) *stubCenter {
	t.Helper()
	return newStubCenter(t, true)
}

func newStubCenter(t *testing.T, recordHelloAuth bool) *stubCenter {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "ws://" + ln.Addr().String() + "/spv2"
	selfPub, selfPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sc := &stubCenter{
		ln: ln, conns: map[*spv2.Call]struct{}{}, rev: 1,
		selfSeed: selfPriv.Seed(),
		selfPub:  base64.RawURLEncoding.EncodeToString(selfPub),
		cards: map[string]protocol.ServiceCard{
			"settings-center": {
				Name: "settings-center", Addr: url, Pubkey: base64.RawURLEncoding.EncodeToString(selfPub),
				// 设置中心是部署凭据的签发者：configure 的令牌路径认它的 admin 令牌
				//（与 set_setting / 执行类服务直调的口径一致，见 service.adminIssuerAllowed）。
				Capabilities: []string{protocol.CapPortal},
			},
		},
	}
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub-center/0.1",
		Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall, Version: 1},
			{Name: "heartbeat", Shape: spv2.ShapeEvent, Version: 1},
			{Name: "report", Shape: spv2.ShapeCall, Version: 1},
			{Name: "report_setting", Shape: spv2.ShapeCall, Version: 1},
			{Name: "list_settings", Shape: spv2.ShapeCall, Version: 1},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}
	opts := []spv2.ServerOption{}
	if recordHelloAuth {
		opts = append(opts, spv2.WithHelloAuth(func(req spv2.HelloRequest) (string, bool) {
			if req.Auth == nil {
				return "", false
			}
			sc.mu.Lock()
			sc.hellos = append(sc.hellos, *req.Auth)
			sc.mu.Unlock()
			return req.Auth.Name, true
		}))
	}
	srv, err := spv2.NewServer(card, opts...)
	if err != nil {
		t.Fatal(err)
	}
	srv.Handle("register", sc.handleRegister)
	srv.Handle("heartbeat", sc.handleHeartbeat)
	srv.Handle("report", sc.handleReport)
	srv.Handle("report_setting", sc.handleReportSetting)
	srv.Handle("list_settings", sc.handleListSettings)

	mux := http.NewServeMux()
	mux.Handle("/spv2", srv.Handler())
	sc.srv = &http.Server{Handler: mux}
	go func() { _ = sc.srv.Serve(ln) }()
	t.Cleanup(func() { _ = sc.srv.Close() })
	return sc
}

func (sc *stubCenter) URL() string { return "ws://" + sc.ln.Addr().String() + "/spv2" }

func (sc *stubCenter) handleRegister(_ context.Context, call *spv2.Call) error {
	var reg protocol.RegisterPayload
	if err := call.Frame.DecodeBody(&reg); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	// 整段（取快照 → 回执 → 广播）持有 broadcastMu：见该字段的注释。
	sc.broadcastMu.Lock()
	defer sc.broadcastMu.Unlock()
	sc.mu.Lock()
	sc.regs = append(sc.regs, reg)
	sc.conns[call] = struct{}{}
	card := reg.Card()
	if old, ok := sc.cards[card.Name]; !ok || !reflect.DeepEqual(old, card) {
		sc.rev++
	}
	sc.cards[card.Name] = card
	roster := sc.rosterLocked()
	reply := roster
	if reg.SettingOrder {
		reply.SettingRegistration = sc.settingRegistration
	}
	sc.mu.Unlock()
	if err := call.Reply(reply); err != nil {
		return err
	}
	// 真相在中心：注册/重连后把最新名册广播给所有已连接服务（与真中心一致）。
	sc.broadcastEvent("roster", roster)
	return nil
}

// rosterLocked 返回当前名册快照（调用方持锁）。
func (sc *stubCenter) rosterLocked() protocol.RosterPayload {
	names := make([]string, 0, len(sc.cards))
	for n := range sc.cards {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]protocol.ServiceCard, 0, len(names))
	for _, n := range names {
		out = append(out, sc.cards[n])
	}
	return protocol.RosterPayload{Services: out, Revision: sc.rev}
}

// PutCard 模拟中心广播一张名片（strict 测试需要名册里有对端公钥）。
func (sc *stubCenter) PutCard(card protocol.ServiceCard) {
	// 与 handleRegister 共用 broadcastMu：快照必须按 revision 顺序发出（见字段注释）。
	sc.broadcastMu.Lock()
	defer sc.broadcastMu.Unlock()
	sc.mu.Lock()
	sc.cards[card.Name] = card
	sc.rev++
	roster := sc.rosterLocked()
	sc.mu.Unlock()
	sc.broadcastEvent("roster", roster)
}

// Hellos 返回替身中心收到的 hello.auth 快照（只有 startStubCenterAuth 会记录）。
func (sc *stubCenter) Hellos() []spv2.HelloAuth {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := make([]spv2.HelloAuth, len(sc.hellos))
	copy(out, sc.hellos)
	return out
}

func (sc *stubCenter) handleHeartbeat(_ context.Context, call *spv2.Call) error {
	var hb protocol.HeartbeatPayload
	_ = call.Frame.DecodeBody(&hb)
	if hb.Status == "bye" {
		sc.mu.Lock()
		sc.byes++
		sc.mu.Unlock()
	}
	return nil
}

func (sc *stubCenter) handleReport(_ context.Context, call *spv2.Call) error {
	var p protocol.ReportPayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	sc.mu.Lock()
	sc.reports = append(sc.reports, reportRecord{From: call.Frame.From.ID, P: p})
	sc.mu.Unlock()
	return call.Reply(map[string]any{"status": "ok"})
}

func (sc *stubCenter) handleReportSetting(_ context.Context, call *spv2.Call) error {
	var p protocol.ReportSettingPayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	sc.mu.Lock()
	sc.announce = append(sc.announce, announceRecord{From: call.Frame.From.ID, P: p})
	sc.mu.Unlock()
	return call.Reply(map[string]any{"status": "ok"})
}

func (sc *stubCenter) handleListSettings(_ context.Context, call *spv2.Call) error {
	sc.mu.Lock()
	res, before := sc.settings, sc.beforeSettingsReply
	sc.beforeSettingsReply = nil
	sc.mu.Unlock()
	if before != nil {
		before()
	}
	return call.Reply(res)
}

// Registers 返回已收到的注册快照。
func (sc *stubCenter) Registers() []protocol.RegisterPayload {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := make([]protocol.RegisterPayload, len(sc.regs))
	copy(out, sc.regs)
	return out
}

// Byes 返回已收到的告别心跳数。
func (sc *stubCenter) Byes() int {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.byes
}

// Reports 返回已收到的上报快照。
func (sc *stubCenter) Reports() []reportRecord {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := make([]reportRecord, len(sc.reports))
	copy(out, sc.reports)
	return out
}

// Announcements 返回收到的设置回传（并发安全快照）。
func (sc *stubCenter) Announcements() []announceRecord {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := make([]announceRecord, len(sc.announce))
	copy(out, sc.announce)
	return out
}

// SetSettings 设置 list_settings 的应答（并发安全）。
func (sc *stubCenter) SetSettings(res protocol.SettingsResult) {
	sc.mu.Lock()
	sc.settings = res
	sc.mu.Unlock()
}

// Broadcast 向所有已连接服务广播一条事件（测试骨架对已知 / 未知事件的处理）。
// 与注册 / PutCard 共用 broadcastMu，保证事件按产生顺序到达（见该字段的注释）。
func (sc *stubCenter) Broadcast(typ string, payload any) {
	sc.broadcastMu.Lock()
	defer sc.broadcastMu.Unlock()
	sc.broadcastEvent(typ, payload)
}

// broadcastEvent 是 Broadcast 的发送半段：调用方必须持有 broadcastMu。
func (sc *stubCenter) broadcastEvent(typ string, payload any) {
	sc.mu.Lock()
	targets := make([]*spv2.Call, 0, len(sc.conns))
	for c := range sc.conns {
		targets = append(targets, c)
	}
	sc.mu.Unlock()
	for _, c := range targets {
		_ = c.SendEvent(typ, payload)
	}
}

// waitReports 等待至少 n 条上报（超时失败）。
func (sc *stubCenter) waitReports(t *testing.T, n int, timeout time.Duration) []reportRecord {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if got := sc.Reports(); len(got) >= n {
			return got
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等待 %d 条上报超时（实际 %d）", n, len(sc.Reports()))
	return nil
}

// DropConnections 模拟链路断开（如设置中心侧关闭全部连接）。
func (sc *stubCenter) DropConnections() {
	sc.mu.Lock()
	targets := make([]*spv2.Call, 0, len(sc.conns))
	for c := range sc.conns {
		targets = append(targets, c)
	}
	sc.mu.Unlock()
	for _, c := range targets {
		_ = c.Close()
	}
}

// ---------- 用例 ----------

// TestRegisterReconnectBye 验证骨架核心：注册（声明心跳）→ 断线自动重连并重新注册 → 关停时告别。
func TestRegisterReconnectBye(t *testing.T) {
	sc := startStubCenter(t)
	logger := log.New(os.Stdout, "[svc-test] ", log.LstdFlags)

	s := service.New(service.Config{
		Name:              "svc-t",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Description:       "骨架测试服务",
		Logger:            logger,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	regs := sc.Registers()
	if len(regs) != 1 {
		t.Fatalf("注册次数 = %d, want 1", len(regs))
	}
	if regs[0].Name != "svc-t" || regs[0].HeartbeatMS != 100 {
		t.Fatalf("注册名片不符: %+v", regs[0])
	}
	if !strings.HasSuffix(regs[0].Addr, "/spv2") {
		t.Fatalf("注册地址应指向 /spv2: %q", regs[0].Addr)
	}

	// 断线 → 应自动重连并重新注册
	sc.DropConnections()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(sc.Registers()) < 2 {
		time.Sleep(50 * time.Millisecond)
	}
	if got := len(sc.Registers()); got < 2 {
		t.Fatalf("断线后应重新注册，实际注册次数 = %d", got)
	}

	// 关停 → 应发一条 bye（中心据此立即摘除名册）
	s.Shutdown()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && sc.Byes() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if sc.Byes() == 0 {
		t.Fatal("关停时应发送 bye 心跳")
	}
}

// TestErrorReport 验证错误上报通道：Fire 未送达 → 骨架自动上报（kind=fire）；
// 连发被退避节流（1s 档）；退避窗口过后再次放行。
func TestErrorReport(t *testing.T) {
	sc := startStubCenter(t)
	logger := log.New(os.Stdout, "[svc-test] ", log.LstdFlags)

	s := service.New(service.Config{
		Name:              "svc-r",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            logger,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	// Fire 到未知服务 → "未送达" → 骨架自动上报。
	s.Fire("no-such-svc", "act", map[string]any{"x": 1}, "")
	got := sc.waitReports(t, 1, 5*time.Second)
	if got[0].From != "svc-r" || got[0].P.Kind != "fire" || !strings.Contains(got[0].P.Message, "no-such-svc") {
		t.Fatalf("上报内容不符: %+v", got[0])
	}

	// 防刷：紧跟着的连发应被退避节流（1s 档窗口内）。
	for i := 0; i < 3; i++ {
		s.Report("direct", "连发")
	}
	time.Sleep(400 * time.Millisecond)
	if n := len(sc.Reports()); n != 1 {
		t.Fatalf("退避应节流连发（期望仍 1 条，实际 %d）", n)
	}

	// 退避窗口过后（1s 档 → 2s 档），再次放行。
	deadline := time.Now().Add(3 * time.Second)
	sent := false
	for time.Now().Before(deadline) {
		s.Report("direct", "重试")
		if len(sc.Reports()) >= 2 {
			sent = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !sent {
		t.Fatal("退避窗口过后应再次放行上报")
	}
}

// TestShutdownStopsBackgroundLogging：Shutdown 之后后台循环不能再写日志。
// 回归：watchCenter 过去会在关闭连接后先打一条"1s 后重连"；测试 logger 绑 t 时
// 会在测试结束后 panic（batch/tests 的 TestPauseReleasesGlobalSlots 就这么炸的）。
func TestShutdownStopsBackgroundLogging(t *testing.T) {
	sc := startStubCenter(t)
	var lb logBuffer
	s := service.New(service.Config{
		Name:              "svc-quiet",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            log.New(&lb, "", 0),
	})
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.Shutdown()
	// watchCenter 由连接关闭信号唤醒：旧实现会在此后打"1s 后重连"。
	time.Sleep(300 * time.Millisecond)
	if logs := lb.String(); strings.Contains(logs, "重连") {
		t.Fatalf("Shutdown 后仍有重连日志:\n%s", logs)
	}
}
