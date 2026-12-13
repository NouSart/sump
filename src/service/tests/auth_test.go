package tests

// 骨架的连接认证：签名密钥生成与复用、注册带公钥、出站 hello 签名、
// strict 入站验签与连接身份、from 以连接身份为准、off 行为不变。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// newAuthService 建一个尚未启动的骨架服务（测试先注册 handler，再 Start）。
func newAuthService(t *testing.T, sc *stubCenter, name, mode, keyFile string) *service.Service {
	t.Helper()
	return service.New(service.Config{
		Name:              name,
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: time.Second,
		AuthMode:          mode,
		KeyFile:           keyFile,
		Logger:            log.New(os.Stdout, "["+name+"] ", log.LstdFlags),
	})
}

// startAuthService 启动服务并登记清理。
func startAuthService(t *testing.T, s *service.Service, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("启动 %s 失败: %v", name, err)
	}
	t.Cleanup(s.Shutdown)
}

// newTestIdentity 生成一把测试用 Ed25519 身份（32 字节种子 + base64url 公钥）。
func newTestIdentity(t *testing.T) ([]byte, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv.Seed(), base64.RawURLEncoding.EncodeToString(pub)
}

// testSigner 返回一个按固定名字签 hello.auth 的客户端选项。
func testSigner(t *testing.T, seed []byte, name string) spv2.ClientOption {
	t.Helper()
	return spv2.WithHelloAuthSigner(func(spv2.HelloRequest) (*spv2.HelloAuth, error) {
		nonceRaw := make([]byte, 16)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, err
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: spv2.SignHello(seed, name, nonce, ts)}, nil
	})
}

// waitRosterHas 等待服务名册里出现某个名字（strict 验签要用对端公钥）。
func waitRosterHas(t *testing.T, s *service.Service, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, card := range s.Roster() {
			if card.Name == name {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("名册里等不到 %q: %+v", name, s.Roster())
}

// decodePubkey 把 base64url 公钥解成 32 字节（不对就失败）。
func decodePubkey(t *testing.T, text string) []byte {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		t.Fatalf("公钥 %q 不是无填充 base64url: %v", text, err)
	}
	if len(raw) != ed25519.PublicKeySize {
		t.Fatalf("公钥应为 %d 字节，实际 %d", ed25519.PublicKeySize, len(raw))
	}
	return raw
}

// TestSigningKeyGeneratedAndReused：首次启动生成 data/keys 风格的私钥文件
// （32 字节种子的无填充 base64url），换一个服务名复用同一文件时公钥不变。
func TestSigningKeyGeneratedAndReused(t *testing.T) {
	sc := startStubCenter(t)
	keyPath := filepath.Join(t.TempDir(), "svc-key.key")

	s1 := newAuthService(t, sc, "svc-key-first", service.AuthModeStrict, keyPath)
	startAuthService(t, s1, "svc-key-first")
	pub1 := s1.PublicKey()
	rawPub := decodePubkey(t, pub1)
	if strings.Contains(s1.PublicKey(), "=") {
		t.Fatalf("公钥必须是无填充 base64url: %q", s1.PublicKey())
	}

	// 文件里存的是 32 字节私钥种子，且与公钥成对。
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("读签名密钥文件失败: %v", err)
	}
	seed, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("签名密钥文件不是无填充 base64url: %v", err)
	}
	if len(seed) != ed25519.SeedSize {
		t.Fatalf("签名密钥文件应为 %d 字节种子，实际 %d", ed25519.SeedSize, len(seed))
	}
	if got := base64.RawURLEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)); got != pub1 {
		t.Fatalf("文件里的种子推出的公钥 %q 与 s.PublicKey()=%q 不符", got, pub1)
	}

	// 同一文件、另一个服务名：公钥必须复用（不重新生成）。
	s2 := newAuthService(t, sc, "svc-key-second", service.AuthModeStrict, keyPath)
	startAuthService(t, s2, "svc-key-second")
	if got := s2.PublicKey(); got != pub1 {
		t.Fatalf("复用密钥文件时公钥应保持不变：%q → %q", pub1, got)
	}
	if bytesPub := decodePubkey(t, s2.PublicKey()); string(bytesPub) != string(rawPub) {
		t.Fatal("复用密钥文件后公钥字节不一致")
	}
}

// TestSigningKeyMemoryOnly：KeyFile = "-" 只放内存，不落盘。
func TestSigningKeyMemoryOnly(t *testing.T) {
	sc := startStubCenter(t)
	const name = "svc-memkey-only"
	s := newAuthService(t, sc, name, service.AuthModeStrict, "-")
	startAuthService(t, s, name)
	if s.PublicKey() == "" {
		t.Fatal("内存密钥也应给出公钥")
	}
	decodePubkey(t, s.PublicKey())
	if _, err := os.Stat(filepath.Join("data", "keys", name+".key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("KeyFile=- 不应落盘，%v", err)
	}
}

// TestSigningKeyInvalidFileFailsStart：密钥文件内容不是 32 字节种子 → 启动失败且不注册
// （绝不静默重新生成一把新身份）。
func TestSigningKeyInvalidFileFailsStart(t *testing.T) {
	sc := startStubCenter(t)
	keyPath := filepath.Join(t.TempDir(), "bad.key")
	if err := os.WriteFile(keyPath, []byte("not-a-seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newAuthService(t, sc, "svc-badkey", service.AuthModeStrict, keyPath)
	err := s.Start(context.Background())
	if err == nil {
		s.Shutdown()
		t.Fatal("密钥文件非法时应启动失败")
	}
	if !strings.Contains(err.Error(), keyPath) {
		t.Fatalf("错误信息应指明密钥文件路径，实际: %v", err)
	}
	if regs := sc.Registers(); len(regs) != 0 {
		t.Fatalf("启动失败不应注册: %+v", regs)
	}
}

// TestRegisterCarriesPubkey：register 载荷带本服务公钥（base64url、32 字节）。
func TestRegisterCarriesPubkey(t *testing.T) {
	sc := startStubCenter(t)
	s := newAuthService(t, sc, "svc-pubkey", service.AuthModeStrict, filepath.Join(t.TempDir(), "k.key"))
	startAuthService(t, s, "svc-pubkey")

	regs := sc.Registers()
	if len(regs) != 1 {
		t.Fatalf("应注册 1 次，实际 %d", len(regs))
	}
	if regs[0].Pubkey == "" {
		t.Fatal("register 载荷必须带 pubkey")
	}
	if regs[0].Pubkey != s.PublicKey() {
		t.Fatalf("注册载荷的 pubkey=%q 与 s.PublicKey()=%q 不符", regs[0].Pubkey, s.PublicKey())
	}
	decodePubkey(t, regs[0].Pubkey)
}

// TestOutboundHelloAuthSigned：骨架发起的连接（到设置中心）的 hello 带可验签的 auth：
// name = 本服务名、ts 在窗口内、nonce 是 16 字节 base64url、签名用注册载荷里的公钥验得过。
func TestOutboundHelloAuthSigned(t *testing.T) {
	sc := startStubCenterAuth(t)
	s := newAuthService(t, sc, "svc-signer", service.AuthModeStrict, filepath.Join(t.TempDir(), "k.key"))
	startAuthService(t, s, "svc-signer")

	regs := sc.Registers()
	if len(regs) != 1 {
		t.Fatalf("应注册 1 次，实际 %d", len(regs))
	}
	pub := decodePubkey(t, regs[0].Pubkey)

	hellos := sc.Hellos()
	if len(hellos) == 0 {
		t.Fatal("设置中心替身没有收到 hello.auth")
	}
	var found bool
	for _, h := range hellos {
		if h.Name != "svc-signer" {
			continue
		}
		found = true
		ts, err := strconv.ParseInt(h.TS, 10, 64)
		if err != nil {
			t.Fatalf("hello.auth.ts 不是 Unix 秒: %q", h.TS)
		}
		if skew := time.Since(time.Unix(ts, 0)); skew > spv2.HelloAuthMaxSkew || skew < -spv2.HelloAuthMaxSkew {
			t.Fatalf("hello.auth.ts 偏差 %v 超出窗口", skew)
		}
		nonce, err := base64.RawURLEncoding.DecodeString(h.Nonce)
		if err != nil || len(nonce) != 16 {
			t.Fatalf("hello.auth.nonce 应是 16 字节 base64url: %q（err=%v）", h.Nonce, err)
		}
		if !spv2.VerifyHello(pub, h.Name, h.Nonce, h.TS, h.Sig) {
			t.Fatalf("hello.auth 用注册公钥验不过: %+v", h)
		}
	}
	if !found {
		t.Fatalf("没收到 svc-signer 的 hello.auth: %+v", hellos)
	}
}

// TestStrictServicesInterconnect：两个 strict 骨架服务（都有密钥）互通：
// 连接身份正确、处理器能从 s.Caller 取到（Authenticated=true）。
func TestStrictServicesInterconnect(t *testing.T) {
	sc := startStubCenter(t)
	dir := t.TempDir()

	b := newAuthService(t, sc, "svc-b", service.AuthModeStrict, filepath.Join(dir, "b.key"))
	type observed struct {
		caller service.Caller
		peer   string
	}
	var (
		mu   sync.Mutex
		seen []observed
	)
	b.HandleNative(spv2.Method{Name: "who", Shape: spv2.ShapeCall, Version: 1},
		func(_ context.Context, call *spv2.Call) error {
			mu.Lock()
			seen = append(seen, observed{caller: b.Caller(call), peer: call.Peer()})
			mu.Unlock()
			return call.Reply(map[string]any{"ok": true})
		})
	startAuthService(t, b, "svc-b")
	waitRosterHas(t, b, "settings-center")

	a := newAuthService(t, sc, "svc-a", service.AuthModeStrict, filepath.Join(dir, "a.key"))
	startAuthService(t, a, "svc-a")
	waitRosterHas(t, a, "svc-b")
	waitRosterHas(t, b, "svc-a")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := a.Call(ctx, "svc-b", "who", map[string]any{"x": 1}, "")
	if err != nil {
		t.Fatalf("strict 下两个骨架服务应能互通: %v", err)
	}
	var resp map[string]any
	if err := protocol.DecodeRaw(raw, &resp); err != nil || resp["ok"] != true {
		t.Fatalf("回执不符: %v / %v", resp, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("处理器应执行 1 次，实际 %d", len(seen))
	}
	if seen[0].caller.ID != "svc-a" || !seen[0].caller.Authenticated {
		t.Fatalf("Caller 应为 {svc-a, true}，实际 %+v", seen[0].caller)
	}
	if seen[0].peer != "svc-a" {
		t.Fatalf("Call.Peer() 应为 svc-a，实际 %q", seen[0].peer)
	}
}

// TestStrictRejectsUntrustedConnections：strict 下缺 auth / 签名验不过 / from.id 与
// 连接身份不一致 → permission_denied（event 丢弃），且处理器一次都不执行。
func TestStrictRejectsUntrustedConnections(t *testing.T) {
	sc := startStubCenter(t)
	lb := &logBuffer{}
	b := service.New(service.Config{
		Name: "svc-strict", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: time.Second, AuthMode: service.AuthModeStrict,
		KeyFile: filepath.Join(t.TempDir(), "b.key"),
		Logger:  log.New(lb, "", 0),
	})
	var handled atomic.Int32
	b.HandleNative(spv2.Method{Name: "guarded", Shape: spv2.ShapeCall, Version: 1},
		func(_ context.Context, call *spv2.Call) error {
			handled.Add(1)
			return call.Reply(map[string]any{"ok": true})
		})
	startAuthService(t, b, "svc-strict")

	// 名册里给「fake-x」登记一把测试公钥：后面用它区分「签名错」与「名字不在名册」。
	realSeed, realPub := newTestIdentity(t)
	sc.PutCard(protocol.ServiceCard{Name: "fake-x", Addr: "ws://127.0.0.1:1/spv2", Pubkey: realPub})
	waitRosterHas(t, b, "fake-x")

	dial := func(opts ...spv2.ClientOption) *spv2.Client {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, err := spv2.Dial(ctx, b.WsURL(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	call := func(c *spv2.Client, from, method string) error {
		t.Helper()
		f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef("svc-strict"), method,
			map[string]any{"x": 1})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err = c.Call(ctx, f)
		return err
	}

	// 1) 不带 auth 的旧客户端：hello 就被拒。
	expectPermissionDenied(t, call(dial(), "fake-x", "guarded"), "缺 hello.auth 的连接")
	// 2) 签名验不过（假的私钥）：hello 被拒。
	badSeed, _ := newTestIdentity(t)
	expectPermissionDenied(t, call(dial(testSigner(t, badSeed, "fake-x")), "fake-x", "guarded"), "hello 签名错误")
	// 3) 名册里没有这个名字（没有公钥可验）：拒绝，不猜。
	ghostSeed, _ := newTestIdentity(t)
	expectPermissionDenied(t, call(dial(testSigner(t, ghostSeed, "ghost")), "ghost", "guarded"), "名册未包含的名字")

	// 连接身份是 fake-x：先用 fake-x 的身份正常调用一次（hello 的 actor 取首帧 from），
	// 再在同一连接上冒名别人 —— 后者必须在处理器之前被拒。
	mismatch := dial(testSigner(t, realSeed, "fake-x"))
	if err := call(mismatch, "fake-x", "guarded"); err != nil {
		t.Fatalf("身份与帧一致的调用应成功: %v", err)
	}
	// 4) 连接身份是 fake-x，帧却自称别人：帧被拒。
	expectPermissionDenied(t, call(mismatch, "svc-imposter", "guarded"), "from.id 与连接身份不一致")
	// 5) 同样的不一致发生在 event 上：丢弃并记日志（event 没有回执）。
	ev, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef("svc-imposter"),
		spv2.ServiceRef("svc-strict"), "guarded", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := mismatch.Send(ev); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(lb.String(), "丢弃 event") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(lb.String(), "丢弃 event") {
		t.Fatalf("来自不一致 from 的 event 应丢弃并记日志:\n%s", lb.String())
	}

	if got := handled.Load(); got != 1 {
		t.Fatalf("只有身份一致的那次调用应执行处理器（期望 1 次），实际 %d 次", got)
	}
}

// TestOffModeKeepsOldBehavior：显式把 AuthMode 设为 off 时，不带 auth 的旧客户端照旧能连、
// 处理器能执行；Caller 只把帧里自称的 from.id 转出来，并标明未认证。
//
// 这条用例验证的正是 off 模式本身的行为（默认已经是 strict），所以必须显式设置 off：
// off 只是本地调试口径，不能靠「留空」拿到。
func TestOffModeKeepsOldBehavior(t *testing.T) {
	sc := startStubCenter(t)
	var (
		mu     sync.Mutex
		caller service.Caller
		peer   string
	)
	s := service.New(service.Config{
		Name: "svc-off", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: time.Second,
		AuthMode:          service.AuthModeOff, // 只能用 off 验证 off 行为
		KeyFile:           filepath.Join(t.TempDir(), "off.key"),
		Logger:            log.New(os.Stdout, "[svc-off] ", log.LstdFlags),
	})
	s.HandleNative(spv2.Method{Name: "who", Shape: spv2.ShapeCall, Version: 1},
		func(_ context.Context, call *spv2.Call) error {
			mu.Lock()
			caller, peer = s.Caller(call), call.Peer()
			mu.Unlock()
			return call.Reply(map[string]any{"ok": true})
		})
	startAuthService(t, s, "svc-off")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, s.WsURL())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("any-old-client"),
		spv2.ServiceRef("svc-off"), "who", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(ctx, f); err != nil {
		t.Fatalf("off 模式应保持旧行为（不带 auth 也能连、能调用）: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if caller.ID != "any-old-client" || caller.Authenticated {
		t.Fatalf("off 下 Caller 应为 {any-old-client, false}，实际 %+v", caller)
	}
	if peer != "" {
		t.Fatalf("off 下没有连接身份，Call.Peer() 应为空，实际 %q", peer)
	}
}

// expectPermissionDenied 断言错误是 permission_denied。
func expectPermissionDenied(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s 应被拒绝，实际成功", what)
	}
	var coded *spv2.Error
	if !errors.As(err, &coded) || coded.Code != spv2.CodePermissionDenied {
		t.Fatalf("%s 应回 permission_denied，实际 %v", what, err)
	}
}
