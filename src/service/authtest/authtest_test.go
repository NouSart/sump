package authtest

// 助手自身的验收：真设置中心的 -bootstrap 与 strict 启动 + 进程内 strict 骨架服务。
//
// 证明四件事：
//  1. Enroll → Bootstrap → CenterArgs/Args → DialAs 这条链在 strict 下走得通，而且调用方身份
//     就是登记的名字（骨架的 service.Caller 回报 hello 验签得到的连接身份）；
//  2. 未登记身份（有密钥、但没进名册）被骨架拒绝；
//  3. 裸连接（不带 hello.auth）被骨架拒绝；
//  4. DialUntilKnown 只是对「名册就绪」的有界等待：先被拒、名册就绪后成功；别的错误不重试；
//     期限用完返回最后一次的错误。
//
// 不联网：设置中心二进制从仓库根用 go.work 构建（依赖都在模块缓存里），其余都在本进程内。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// TestHarnessStrictStack 是助手的端到端自检（顺序与生产里的用法完全一致）。
func TestHarnessStrictStack(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	h, err := New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// 先登记全部名字：设置中心自己、骨架服务、测试客户端、一个只 Enroll 不登记的名字。
	for _, name := range []string{"settings-center", "skeleton", "probe", "stranger"} {
		if err := h.Enroll(name); err != nil {
			t.Fatalf("Enroll(%q) 失败: %v", name, err)
		}
	}
	if err := h.Enroll("probe"); err != nil {
		t.Fatalf("重复 Enroll 应当幂等: %v", err)
	}
	if err := h.Enroll("  "); err == nil {
		t.Fatal("空名字应当被拒")
	}
	centerBin := buildCenterBinary(t)
	if err := h.Bootstrap(centerBin); err != nil {
		t.Fatalf("Bootstrap 失败: %v", err)
	}
	// 引导清单只生成一次：在此之后的登记不会拿到令牌，必须明确失败。
	if err := h.Enroll("late"); err == nil {
		t.Fatal("Bootstrap 之后 Enroll 应当失败")
	}
	if _, err := h.KeyFor("late"); err == nil {
		t.Fatal("没有登记的名字不该拿到密钥")
	}

	// 起严格模式的设置中心：参数全部来自助手（CenterArgs），只补 -addr / -settings。
	port := freePort(t)
	centerURL := fmt.Sprintf("ws://127.0.0.1:%d/spv2", port)
	startCenterProc(t, centerBin, h, port)
	waitWSReady(t, centerURL, 30*time.Second)
	if err := h.AttachCenter(centerURL); err != nil {
		t.Fatalf("AttachCenter 失败: %v", err)
	}

	// 起严格模式的骨架服务：注册令牌与签名密钥都来自助手（Args 给出的三个参数）。
	skeletonURL := startSkeleton(t, h, "skeleton", centerURL)
	if err := h.WaitRoster(ctx, "skeleton", 30*time.Second); err != nil {
		t.Fatalf("等待骨架服务注册失败: %v", err)
	}

	// 1) 以已登记身份调用成功，且调用方身份 = 连接身份（不是帧里自称的字段）。
	c, err := h.DialAs(ctx, "probe", skeletonURL)
	if err != nil {
		t.Fatalf("DialAs(probe) 失败: %v", err)
	}
	if err := h.WaitRoster(ctx, "probe", 5*time.Second); err != nil {
		t.Fatalf("纯调用方身份没有进名册: %v", err)
	}
	var who struct {
		ID            string `msgpack:"id"`
		Authenticated bool   `msgpack:"authenticated"`
	}
	call, err := spv2.NewCall("authtest-whoami", spv2.ServiceRef("probe"), spv2.ServiceRef("skeleton"), "whoami", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CallDecode(ctx, call, &who); err != nil {
		t.Fatalf("以 probe 身份调用 skeleton.whoami 失败: %v", err)
	}
	if who.ID != "probe" || !who.Authenticated {
		t.Fatalf("调用方身份不符（want probe / 已验证）: %+v", who)
	}
	// 1b) 帧里自称别的名字（≠ 连接身份）必须被拒：身份只认 hello 验签，不认帧里的 from。
	spoof, err := spv2.NewCall("authtest-spoof", spv2.ServiceRef("settings-center"), spv2.ServiceRef("skeleton"), "whoami", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CallDecode(ctx, spoof, &who); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("帧自称他人身份应被拒（from.id 必须等于连接身份），实际: %v", err)
	}

	// 2) 未登记身份被拒：stranger 有密钥（Enroll 过）但没进名册，骨架拿不到它的公钥。
	strangerSeed, err := h.KeyFor("stranger")
	if err != nil {
		t.Fatalf("KeyFor(stranger) 失败: %v", err)
	}
	stranger, err := spv2.Dial(ctx, skeletonURL, spv2.WithHelloAuthSigner(signerFor("stranger", strangerSeed)))
	if err != nil {
		t.Fatalf("以 stranger 身份拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = stranger.Close() })
	if _, err := hello(ctx, stranger, "stranger", "skeleton"); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("未登记身份的 hello 应被拒（permission_denied），实际: %v", err)
	}

	// 3) 裸连接被拒：不带 hello.auth 的连接在 strict 下拿不到身份。
	bare, err := spv2.Dial(ctx, skeletonURL)
	if err != nil {
		t.Fatalf("裸连接拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = bare.Close() })
	_, bareErr := hello(ctx, bare, "probe", "skeleton")
	if !spv2.IsCode(bareErr, spv2.CodePermissionDenied) || !strings.Contains(bareErr.Error(), "hello.auth 缺失") {
		t.Fatalf("裸连接（无 hello.auth）应被拒（permission_denied / auth 缺失），实际: %v", bareErr)
	}
}

// hello 做一次握手，把「被拒」变成可断言的错误。
func hello(ctx context.Context, c *spv2.Client, from, to string) (spv2.Card, error) {
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.Hello(hctx, spv2.ServiceRef(from), spv2.ServiceRef(to))
}

// ---------- DialUntilKnown 的验收 ----------
//
// 对端是真骨架（strict）+ 一个最小替身中心：名册里还没有某身份的公钥时，骨架按 fail-closed
// 拒握手；把公钥补进名册（模拟异步广播到达）后，同一份拨号就能成。全程进程内，不联网、
// 不构建任何二进制。

// TestDialUntilKnownWaitsForRoster：先被拒、名册就绪后成功，且拿到的连接真的能用。
func TestDialUntilKnownWaitsForRoster(t *testing.T) {
	const peer = "strict-peer"
	center := startFakeCenter(t)
	svc := startStrictSkeleton(t, peer, center.URL())

	name := "late-peer"
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatalf("生成测试身份 %q 的密钥失败: %v", name, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1) 名册里还没有 late-peer 的公钥：现在拨号一定被拒。顺手把「客户端能看到的错误文本」
	// 钉在这里——DialUntilKnown 就是靠它判断的，不能凭猜测写匹配条件。
	_, firstErr := dialSignedHello(ctx, svc.WsURL(), peer, name, seed)
	if !spv2.IsCode(firstErr, spv2.CodePermissionDenied) || !strings.Contains(firstErr.Error(), helloRejectedText) {
		t.Fatalf("名册里没有该身份时握手应被 fail-closed 拒（permission_denied + %q），实际: %v", helloRejectedText, firstErr)
	}

	// 2) 名册就绪：稍后把公钥补进中心并广播（模拟名册广播的异步到达）。
	go func() {
		time.Sleep(150 * time.Millisecond)
		center.setPubkey(name, pubkey(seed))
	}()

	attempts := 0
	c, err := DialUntilKnown(func() (*spv2.Client, error) {
		attempts++
		return dialSignedHello(ctx, svc.WsURL(), peer, name, seed)
	})
	if err != nil {
		t.Fatalf("名册就绪后 DialUntilKnown 应当成功（已试 %d 次）: %v", attempts, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if attempts < 2 {
		t.Fatalf("应当先因名册未就绪被拒、重试后成功，实际只拨了 %d 次", attempts)
	}

	// 3) 等到的不是「一条连不通的连接」：这条连接带着认证过的身份，能真的收发。
	var who struct {
		ID            string `msgpack:"id"`
		Authenticated bool   `msgpack:"authenticated"`
	}
	call, err := spv2.NewCall("authtest-dial-until-known", spv2.ServiceRef(name), spv2.ServiceRef(peer), "whoami", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CallDecode(ctx, call, &who); err != nil {
		t.Fatalf("重试成功后 whoami 失败: %v", err)
	}
	if who.ID != name || !who.Authenticated {
		t.Fatalf("连接身份不符（want %q / 已验证）: %+v", name, who)
	}
}

// TestDialUntilKnownReturnsOtherErrorsImmediately：不是「名册还没到」的错误一律不重试。
//
// 三种都要立即返回：地址不通（普通错误）、hello.auth 缺失、时钟偏差——后两种同样是
// permission_denied，但文本不同，所以匹配的是「错误码 + 线上文本片段」，不是只看错误码。
func TestDialUntilKnownReturnsOtherErrorsImmediately(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"地址不通", errors.New("dial tcp 127.0.0.1:1: connectex: 目标计算机积极拒绝，无法连接")},
		{"hello.auth 缺失", spv2.ErrCode(spv2.CodePermissionDenied, "hello.auth 缺失：本服务要求连接认证", false, nil)},
		{"时钟偏差", spv2.ErrCode(spv2.CodePermissionDenied, "hello.auth.ts 与本地时间偏差超过 5m0s", false, nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			calls := 0
			_, err := DialUntilKnownCtx(ctx, func() (*spv2.Client, error) {
				calls++
				return nil, tc.err
			})
			if calls != 1 {
				t.Fatalf("非「名册未就绪」的错误不应重试，实际拨了 %d 次", calls)
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("应原样返回 dial 的错误，实际: %v", err)
			}
		})
	}
}

// TestDialUntilKnownDeadlineReturnsLastError：名册始终不含该身份时，期限用完返回最后一次的错误。
func TestDialUntilKnownDeadlineReturnsLastError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	calls := 0
	last := ""
	_, err := DialUntilKnownCtx(ctx, func() (*spv2.Client, error) {
		calls++
		last = fmt.Sprintf("hello.auth 验签失败（第 %d 次）", calls)
		return nil, spv2.ErrCode(spv2.CodePermissionDenied, last, false, nil)
	})
	if err == nil {
		t.Fatal("名册始终没有该身份时应当返回错误")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("期限用完应带上 ctx 的期限错误（errors.Is DeadlineExceeded）: %v", err)
	}
	var e *spv2.Error
	if !errors.As(err, &e) || e.Code != spv2.CodePermissionDenied {
		t.Fatalf("应当带上最后一次的 permission_denied（errors.As *spv2.Error）: %v", err)
	}
	if calls < 2 {
		t.Fatalf("应当重试到期限用完，实际只拨了 %d 次", calls)
	}
	if !strings.Contains(err.Error(), last) {
		t.Fatalf("返回的应当是最后一次错误（%q），实际: %v", last, err)
	}
}

// dialSignedHello 以 name 的密钥签 hello 连上 addr（目标服务名 target），成功才返回连接。
func dialSignedHello(ctx context.Context, addr, target, name string, seed []byte) (*spv2.Client, error) {
	c, err := spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(signerFor(name, seed)))
	if err != nil {
		return nil, err
	}
	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := c.Hello(hctx, spv2.ServiceRef(name), spv2.ServiceRef(target)); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// startStrictSkeleton 起一个进程内 strict 骨架服务：入站 hello 用名册验签、名册里没有就拒。
func startStrictSkeleton(t *testing.T, name, centerURL string) *service.Service {
	t.Helper()
	enroll := filepath.Join(t.TempDir(), name+".token")
	if err := os.WriteFile(enroll, []byte("authtest-skeleton-token"), 0o600); err != nil {
		t.Fatalf("写注册令牌文件失败: %v", err)
	}
	svc := service.New(service.Config{
		Name:        name,
		Title:       "骨架",
		Description: "DialUntilKnown 验收用的严格骨架（只声明 whoami）",
		Listen:      "127.0.0.1:0",
		Center:      centerURL,
		EnrollFile:  enroll,
		KeyFile:     "-", // 只放内存：本用例不需要落盘的签名密钥
		AuthMode:    service.AuthModeStrict,
		SecretFile:  "-",
		Logger:      log.New(os.Stdout, "["+name+"] ", log.LstdFlags|log.Lmicroseconds),
	})
	svc.HandleNative(spv2.Method{Name: "whoami"}, func(_ context.Context, call *spv2.Call) error {
		who := svc.Caller(call)
		return call.Reply(map[string]any{"id": who.ID, "authenticated": who.Authenticated})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("起严格骨架 %s 失败: %v", name, err)
	}
	t.Cleanup(svc.Shutdown)
	return svc
}

// fakeCenter 是最小替身设置中心：接 register（回名册 + 广播）、list_settings（not_found）、
// heartbeat；测试可以随时把某个名字的公钥补进名册并广播（模拟名册广播的异步到达）。
type fakeCenter struct {
	http  *httptest.Server
	mu    sync.Mutex
	cards map[string]protocol.ServiceCard
	calls map[string]*spv2.Call // 服务名 → 它的注册连接（名册事件往这上面推）
}

func startFakeCenter(t *testing.T) *fakeCenter {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "fake/1",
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
	c := &fakeCenter{cards: map[string]protocol.ServiceCard{}, calls: map[string]*spv2.Call{}}
	srv.Handle("register", c.handleRegister)
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.ReplyError(spv2.CodeNotFound, "unknown action: list_settings", false, nil)
	})
	srv.Handle("heartbeat", func(context.Context, *spv2.Call) error { return nil })
	c.http = httptest.NewServer(srv.Handler())
	t.Cleanup(c.http.Close)
	return c
}

func (c *fakeCenter) URL() string {
	return "ws" + strings.TrimPrefix(c.http.URL, "http") + "/spv2"
}

func (c *fakeCenter) handleRegister(_ context.Context, call *spv2.Call) error {
	var reg protocol.RegisterPayload
	if err := call.Frame.DecodeBody(&reg); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	c.mu.Lock()
	c.cards[reg.Name] = reg.Card()
	c.calls[reg.Name] = call
	roster := c.snapshotLocked()
	c.mu.Unlock()
	if err := call.Reply(roster); err != nil {
		return err
	}
	c.broadcast(roster)
	return nil
}

// setPubkey 把 name 的公钥补进名册并广播一次（名册里没有这个名字就先建一张占位名片）。
func (c *fakeCenter) setPubkey(name, pubkey string) {
	c.mu.Lock()
	card, ok := c.cards[name]
	if !ok {
		card = protocol.ServiceCard{Name: name, Addr: CallerPlaceholderAddr, Description: name + " 测试身份"}
	}
	card.Pubkey = pubkey
	c.cards[name] = card
	roster := c.snapshotLocked()
	c.mu.Unlock()
	c.broadcast(roster)
}

func (c *fakeCenter) snapshotLocked() protocol.RosterPayload {
	names := make([]string, 0, len(c.cards))
	for n := range c.cards {
		names = append(names, n)
	}
	sort.Strings(names)
	services := make([]protocol.ServiceCard, 0, len(names))
	for _, n := range names {
		services = append(services, c.cards[n])
	}
	return protocol.RosterPayload{Services: services, Revision: 1}
}

func (c *fakeCenter) broadcast(roster protocol.RosterPayload) {
	c.mu.Lock()
	targets := make([]*spv2.Call, 0, len(c.calls))
	for _, call := range c.calls {
		targets = append(targets, call)
	}
	c.mu.Unlock()
	for _, call := range targets {
		_ = call.SendEvent("roster", roster)
	}
}

// ---------- 起栈辅助（本文件自用） ----------

// buildCenterBinary 从仓库根构建设置中心二进制：Bootstrap 的 -bootstrap 模式与主流程都要它。
// 走仓库根的 go.work，不联网（依赖都在模块缓存里）。
func buildCenterBinary(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	name := "settings-center"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", bin, "github.com/NouSart/sump/settings-center")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建设置中心失败: %v\n%s", err, out)
	}
	return bin
}

// startCenterProc 用助手的 CenterArgs 起设置中心（-settings "" = 本用例不落盘设置）。
func startCenterProc(t *testing.T, bin string, h *Harness, port int) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "settings-center.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	args := append(h.CenterArgs(),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-settings", "",
	)
	cmd := exec.Command(bin, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("起设置中心失败: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		_ = logFile.Close()
		if t.Failed() {
			raw, _ := os.ReadFile(logPath)
			t.Logf("设置中心日志:\n%s", raw)
		}
	})
}

// startSkeleton 用助手的 Args 起一个进程内 strict 骨架服务，返回它的 /spv2 地址。
// 骨架只声明一个 whoami：回自报调用方身份，用来钉「连接身份 = 调用方身份」。
func startSkeleton(t *testing.T, h *Harness, name, centerURL string) string {
	t.Helper()
	args := h.Args(name)
	var enrollFile, keyFile, authMode string
	for i := 0; i+1 < len(args); i += 2 {
		switch args[i] {
		case "-enroll":
			enrollFile = args[i+1]
		case "-key":
			keyFile = args[i+1]
		case "-auth-mode":
			authMode = args[i+1]
		}
	}
	if enrollFile == "" || keyFile == "" || authMode != "strict" {
		t.Fatalf("Args(%q) 没给出严格模式的三件参数: %v", name, args)
	}

	svc := service.New(service.Config{
		Name:        name,
		Title:       "骨架",
		Description: "authtest 骨架服务（只声明 whoami）",
		Listen:      "127.0.0.1:0",
		Center:      centerURL,
		EnrollFile:  enrollFile,
		KeyFile:     keyFile,
		AuthMode:    authMode,
		SecretFile:  filepath.Join(t.TempDir(), name+"-secret.json"),
		Logger:      log.New(os.Stdout, "["+name+"] ", log.LstdFlags|log.Lmicroseconds),
	})
	svc.HandleNative(spv2.Method{Name: "whoami"}, func(_ context.Context, call *spv2.Call) error {
		who := svc.Caller(call)
		return call.Reply(map[string]any{"id": who.ID, "authenticated": who.Authenticated})
	})
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("起骨架服务 %s 失败: %v", name, err)
	}
	t.Cleanup(svc.Shutdown)
	return svc.WsURL()
}

// freePort 探测一个空闲端口（先占再放，供子进程使用）。
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("探测空闲端口失败: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// waitWSReady 重试拨号直到目标可连接（只证明端口在听，不做握手）。
func waitWSReady(t *testing.T, url string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := spv2.Dial(context.Background(), url)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等待 %s 就绪超时", url)
}
