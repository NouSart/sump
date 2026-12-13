package tests

// 帧级能力令牌的入站守卫与出站透传（第四步 D）。
//
// 三条口径各自验一次：
//   - 带合法令牌 → 处理器从 s.Caller 拿到 Token / Claims（签发者 = 设置中心，名册里有它的公钥）；
//   - 带坏令牌（篡改 / 过期 / 签发者不在名册 / guest 带禁止能力）→ permission_denied，
//     处理器**一次都不执行**（拒绝要看得见，不能渲染成"没有能力"继续跑）；
//   - 不带令牌 → 行为与接入令牌之前一致（Claims 为 nil）；
//   - 出站 CallHeader{Cap} → 对端收到同一个 cap（逐跳透传，中间服务不改写）。

import (
	"context"
	"encoding/base64"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// capToken 签一条测试令牌（用设置中心自己的签名身份）。
func capToken(t *testing.T, seed []byte, claims protocol.CapabilityClaims) string {
	t.Helper()
	token, err := protocol.SignCapability(seed, claims)
	if err != nil {
		t.Fatalf("签发测试令牌失败: %v", err)
	}
	return token
}

// capClaims 是一条默认合法的令牌（签发者 = 设置中心，owner，10 分钟后过期）。
func capClaims() protocol.CapabilityClaims {
	return protocol.CapabilityClaims{
		V: 1, Iss: "settings-center", Sub: "owner:local", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapAdmin, protocol.CapSessionRead},
		Exp:  time.Now().Add(10 * time.Minute).Unix(), Jti: "jti-" + spv2.NewID(),
	}
}

// capMutatePayload 改坏令牌载荷里的一个字节并重新编码（保留原签名）：
// 在字节层改而不是在 base64 文本层改，避免"改了个不影响解码结果的尾字符"导致假绿。
func capMutatePayload(t *testing.T, token string) string {
	t.Helper()
	payloadText, sigText, _ := strings.Cut(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		t.Fatalf("令牌载荷不是无填充 base64url: %v", err)
	}
	payload[len(payload)/2] ^= 0x01
	return base64.RawURLEncoding.EncodeToString(payload) + "." + sigText
}

// capMutateSignature 改坏令牌签名的第一个字节（保留原载荷）。
func capMutateSignature(t *testing.T, token string) string {
	t.Helper()
	payloadText, sigText, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil {
		t.Fatalf("令牌签名不是无填充 base64url: %v", err)
	}
	raw[0] ^= 0x01
	return payloadText + "." + base64.RawURLEncoding.EncodeToString(raw)
}

// dialCapCaller 以 name 的身份连到 /spv2（strict：hello 用 seed 签名）。
// 调用方负责先把该名字的公钥登记进对端名册（sc.PutCard + waitRosterHas）。
func dialCapCaller(t *testing.T, url, name string, seed []byte) *spv2.Client {
	t.Helper()
	c, err := spv2.Dial(t.Context(), url, testSigner(t, seed, name))
	if err != nil {
		t.Fatalf("以 %q 的身份连接 %s 失败: %v", name, url, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// startCapService 起一个 strict 骨架，带一个记录调用方的 method "inspect"。
func startCapService(t *testing.T, sc *stubCenter, name string, lb *logBuffer) (*service.Service, func() []service.Caller) {
	t.Helper()
	var (
		mu   sync.Mutex
		seen []service.Caller
	)
	var s *service.Service
	if lb == nil {
		lb = &logBuffer{}
	}
	s = service.New(service.Config{
		Name: name, Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: time.Second, AuthMode: service.AuthModeStrict,
		KeyFile: filepath.Join(t.TempDir(), name+".key"),
		Logger:  log.New(lb, "", 0),
	})
	s.HandleNative(spv2.Method{Name: "inspect", Shape: spv2.ShapeCall, Version: 1},
		func(_ context.Context, call *spv2.Call) error {
			mu.Lock()
			seen = append(seen, s.Caller(call))
			mu.Unlock()
			return call.Reply(map[string]any{"ok": true})
		})
	startAuthService(t, s, name)
	return s, func() []service.Caller {
		mu.Lock()
		defer mu.Unlock()
		return append([]service.Caller(nil), seen...)
	}
}

// TestInboundCapabilityTokenAccepted：带合法令牌的帧 → Caller 的 Token / Claims 正确。
func TestInboundCapabilityTokenAccepted(t *testing.T) {
	sc := startStubCenter(t)
	s, calls := startCapService(t, sc, "svc-cap-in", nil)

	// 调用方身份：一把测试身份，公钥先登记进对端名册（strict 下 hello 要验签）。
	seed, pub := newTestIdentity(t)
	sc.PutCard(protocol.ServiceCard{Name: "cap-caller", Addr: "ws://127.0.0.1:1/spv2", Pubkey: pub})
	waitRosterHas(t, s, "cap-caller")

	client := dialCapCaller(t, s.WsURL(), "cap-caller", seed)
	token := capToken(t, sc.selfSeed, capClaims())

	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("cap-caller"), spv2.ServiceRef("svc-cap-in"),
		"inspect", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}
	f.Cap = token
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Call(ctx, f); err != nil {
		t.Fatalf("带合法令牌的调用应成功: %v", err)
	}

	seen := calls()
	if len(seen) != 1 {
		t.Fatalf("处理器应执行 1 次，实际 %d 次", len(seen))
	}
	c := seen[0]
	if c.ID != "cap-caller" || !c.Authenticated {
		t.Fatalf("调用方身份应为 {cap-caller, true}，实际 %+v", c)
	}
	if c.Token != token {
		t.Fatalf("Caller.Token 应是令牌原文（逐跳透传用）:\n got %q\nwant %q", c.Token, token)
	}
	if c.Claims == nil {
		t.Fatal("带合法令牌时 Caller.Claims 不应为 nil")
	}
	if c.Claims.Iss != "settings-center" || c.Claims.Role != protocol.RoleOwner ||
		!c.Claims.Has(protocol.CapAdmin) || c.Claims.Has(protocol.CapShell) {
		t.Fatalf("Claims 应与令牌载荷一致: %+v", *c.Claims)
	}
}

// TestInboundBadCapabilityRejected：坏令牌一律 permission_denied，处理器零执行。
func TestInboundBadCapabilityRejected(t *testing.T) {
	sc := startStubCenter(t)
	lb := &logBuffer{}
	s, calls := startCapService(t, sc, "svc-cap-bad", lb)

	seed, pub := newTestIdentity(t)
	sc.PutCard(protocol.ServiceCard{Name: "cap-caller", Addr: "ws://127.0.0.1:1/spv2", Pubkey: pub})
	// 名册里登记一个"没有公钥"的签发者：iss 存在但无从验签，也必须拒。
	sc.PutCard(protocol.ServiceCard{Name: "no-pubkey-issuer", Addr: "ws://127.0.0.1:1/spv2"})
	waitRosterHas(t, s, "cap-caller")
	waitRosterHas(t, s, "no-pubkey-issuer")

	client := dialCapCaller(t, s.WsURL(), "cap-caller", seed)

	valid := capToken(t, sc.selfSeed, capClaims())
	// 篡改载荷：在字节层改一个字节，保留原签名（签名必然对不上）。
	tamperedPayload := capMutatePayload(t, valid)
	// 篡改签名：改签名里的一个字节，保留原载荷。
	tamperedSig := capMutateSignature(t, valid)

	expired := capClaims()
	expired.Exp = time.Now().Add(-time.Minute).Unix()
	unknownIssuer := capClaims()
	unknownIssuer.Iss = "ghost"
	noPubIssuer := capClaims()
	noPubIssuer.Iss = "no-pubkey-issuer"
	guestShell := capClaims()
	guestShell.Role = protocol.RoleGuest
	guestShell.Caps = []string{protocol.CapSessionRead, protocol.CapShell}

	call := func(cap string) error {
		t.Helper()
		f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("cap-caller"), spv2.ServiceRef("svc-cap-bad"),
			"inspect", map[string]any{"x": 1})
		if err != nil {
			t.Fatal(err)
		}
		f.Cap = cap
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err = client.Call(ctx, f)
		return err
	}

	for _, tc := range []struct {
		name  string
		token string
	}{
		{"篡改载荷", tamperedPayload},
		{"篡改签名", tamperedSig},
		{"已过期", capToken(t, sc.selfSeed, expired)},
		{"签发者不在名册", capToken(t, sc.selfSeed, unknownIssuer)},
		{"签发者没有公钥", capToken(t, sc.selfSeed, noPubIssuer)},
		{"guest 带 shell", capToken(t, sc.selfSeed, guestShell)},
		{"格式非法", "not-a-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectPermissionDenied(t, call(tc.token), tc.name)
			if got := len(calls()); got != 0 {
				t.Fatalf("%s 不应执行处理器，实际执行了 %d 次", tc.name, got)
			}
		})
	}

	// 拒绝要看得见：日志里必须有"能力令牌无效"，否则排障时只会看到"没反应"。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(lb.String(), "能力令牌无效") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(lb.String(), "能力令牌无效") {
		t.Fatalf("拒绝坏令牌时应记日志:\n%s", lb.String())
	}

	// event 上的坏令牌：丢弃（event 没有回执），处理器同样不执行。
	ev, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef("cap-caller"),
		spv2.ServiceRef("svc-cap-bad"), "inspect", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}
	ev.Cap = tamperedSig
	if err := client.Send(ev); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := len(calls()); got != 0 {
		t.Fatalf("坏令牌的 event 不应执行处理器，实际执行了 %d 次", got)
	}
	if !strings.Contains(lb.String(), "丢弃 event") {
		t.Fatalf("坏令牌的 event 应丢弃并记日志:\n%s", lb.String())
	}
}

// TestInboundNoCapabilityTokenUnchanged：不带 cap 的帧行为不变（Claims 为 nil，处理器照常执行）。
func TestInboundNoCapabilityTokenUnchanged(t *testing.T) {
	sc := startStubCenter(t)
	s, calls := startCapService(t, sc, "svc-cap-none", nil)

	seed, pub := newTestIdentity(t)
	sc.PutCard(protocol.ServiceCard{Name: "cap-caller", Addr: "ws://127.0.0.1:1/spv2", Pubkey: pub})
	waitRosterHas(t, s, "cap-caller")

	client := dialCapCaller(t, s.WsURL(), "cap-caller", seed)
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("cap-caller"), spv2.ServiceRef("svc-cap-none"),
		"inspect", map[string]any{"x": 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Call(ctx, f); err != nil {
		t.Fatalf("不带令牌的调用应照常成功: %v", err)
	}
	seen := calls()
	if len(seen) != 1 {
		t.Fatalf("处理器应执行 1 次，实际 %d 次", len(seen))
	}
	if seen[0].Token != "" || seen[0].Claims != nil {
		t.Fatalf("不带令牌时 Token/Claims 都应为空: %+v", seen[0])
	}
	if seen[0].ID != "cap-caller" || !seen[0].Authenticated {
		t.Fatalf("不带令牌时身份判定不应变化: %+v", seen[0])
	}
}

// TestOutboundCallHeaderCarriesCap：出站 CallHeader{Cap} 原样到达对端（逐跳透传），
// 对端同样能验签并取到 Claims。
func TestOutboundCallHeaderCarriesCap(t *testing.T) {
	sc := startStubCenter(t)
	dir := t.TempDir()

	// 接收方 b：把收到的帧头 cap 与自己的 Caller 记录下来。
	var (
		mu       sync.Mutex
		gotCap   string
		gotToken string
		gotIss   string
	)
	var handled atomic.Int32
	b := service.New(service.Config{
		Name: "svc-cap-relay-b", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: time.Second, AuthMode: service.AuthModeStrict,
		KeyFile: filepath.Join(dir, "b.key"),
		Logger:  log.New(&logBuffer{}, "", 0),
	})
	b.HandleNative(spv2.Method{Name: "inspect", Shape: spv2.ShapeCall, Version: 1},
		func(_ context.Context, call *spv2.Call) error {
			handled.Add(1)
			c := b.Caller(call)
			mu.Lock()
			gotCap = call.Frame.Cap
			gotToken = c.Token
			if c.Claims != nil {
				gotIss = c.Claims.Iss
			}
			mu.Unlock()
			return call.Reply(map[string]any{"ok": true})
		})
	startAuthService(t, b, "svc-cap-relay-b")
	waitRosterHas(t, b, "settings-center")

	a := service.New(service.Config{
		Name: "svc-cap-relay-a", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: time.Second, AuthMode: service.AuthModeStrict,
		KeyFile: filepath.Join(dir, "a.key"),
		Logger:  log.New(&logBuffer{}, "", 0),
	})
	startAuthService(t, a, "svc-cap-relay-a")
	waitRosterHas(t, a, "svc-cap-relay-b")
	waitRosterHas(t, b, "svc-cap-relay-a")

	token := capToken(t, sc.selfSeed, capClaims())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.CallWithHeader(ctx, "svc-cap-relay-b", "inspect", map[string]any{"x": 1}, "",
		service.CallHeader{Cap: token}); err != nil {
		t.Fatalf("带 Cap 的出站调用应成功: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if handled.Load() != 1 {
		t.Fatalf("对端处理器应执行 1 次，实际 %d", handled.Load())
	}
	if gotCap != token {
		t.Fatalf("对端收到的帧头 cap 应与发出的相同:\n got %q\nwant %q", gotCap, token)
	}
	if gotToken != token {
		t.Fatalf("对端 Caller.Token 应是同一个令牌原文，实际 %q", gotToken)
	}
	if gotIss != "settings-center" {
		t.Fatalf("对端应能用名册里设置中心的公钥验签成功，实际 Claims.Iss=%q", gotIss)
	}
}
