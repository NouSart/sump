package service

// 能力令牌的骨架侧判定（第四步 D）：verifyCapability 的每一步拒绝、callerOf 的形状、
// CapsFor 的放行口径。
//
// 这里不联网：名册直接写进 Service，令牌用 protocol.SignCapability 现签，
// 「现在几点」通过 s.capClock 注入（exp 边界必须能钉死，不能靠 sleep）。
// 网络那一层（守卫是否真的没执行处理器）在 tests/ 的集成用例里验。

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// capTestNow 是注入的「当前时间」：exp 边界按它算，不依赖真实时钟。
var capTestNow = time.Unix(1800000000, 0)

// newCapService 建一个不启动的骨架实例（不联网、不落盘）。
func newCapService(t *testing.T, mode string) *Service {
	t.Helper()
	return New(Config{
		Name:       "svc-cap",
		AuthMode:   mode,
		KeyFile:    "-",
		SecretFile: "-",
		Logger:     log.New(io.Discard, "", 0),
	})
}

// capTestIdentity 生成一对测试密钥并返回 32 字节公钥的 base64url（名册里登记的形状）。
func capTestIdentity(t *testing.T) (seed []byte, pubB64 string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}
	return priv.Seed(), base64.RawURLEncoding.EncodeToString(pub)
}

// trustCapIssuer 把某个名字的公钥写进服务名册（模拟设置中心广播的名册）。
func trustCapIssuer(s *Service, name, pubB64 string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roster[name] = protocol.ServiceCard{Name: name, Pubkey: pubB64}
}

// signCapTestToken 签一条测试令牌。
func signCapTestToken(t *testing.T, seed []byte, claims protocol.CapabilityClaims) string {
	t.Helper()
	token, err := protocol.SignCapability(seed, claims)
	if err != nil {
		t.Fatalf("签发测试令牌失败: %v", err)
	}
	return token
}

// capTestClaims 是一条默认合法的令牌（签发者 settings-center，owner，未过期）。
func capTestClaims(exp int64) protocol.CapabilityClaims {
	return protocol.CapabilityClaims{
		V: 1, Iss: settingsCenterName, Sub: "owner:local", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapAdmin}, Exp: exp, Jti: "jti-cap-test",
	}
}

// TestVerifyCapability：验签 / 过期 / 签发者 / 角色各步的放行与拒绝。
func TestVerifyCapability(t *testing.T) {
	seed, pubB64 := capTestIdentity(t)
	otherSeed, otherPubB64 := capTestIdentity(t)
	_ = otherPubB64
	now := capTestNow.Unix()

	s := newCapService(t, AuthModeStrict)
	s.capClock = func() time.Time { return capTestNow }
	trustCapIssuer(s, settingsCenterName, pubB64)
	// 名册里有名字但没公钥 / 公钥长度不对：都必须在"选钥匙"这一步就拒。
	s.mu.Lock()
	s.roster["no-pubkey"] = protocol.ServiceCard{Name: "no-pubkey"}
	s.roster["bad-pubkey"] = protocol.ServiceCard{
		Name:   "bad-pubkey",
		Pubkey: base64.RawURLEncoding.EncodeToString([]byte("short")),
	}
	s.mu.Unlock()

	valid := signCapTestToken(t, seed, capTestClaims(now+60))
	guestForged := capTestClaims(now + 60)
	guestForged.Role = protocol.RoleGuest
	guestForged.Caps = []string{protocol.CapShell}
	guestOK := capTestClaims(now + 60)
	guestOK.Role = protocol.RoleGuest
	guestOK.Caps = []string{"chat"}
	unknownRole := capTestClaims(now + 60)
	unknownRole.Role = "root"

	otherIssuer := capTestClaims(now + 60)
	otherIssuer.Iss = "no-pubkey"
	badPubIssuer := capTestClaims(now + 60)
	badPubIssuer.Iss = "bad-pubkey"
	unknownIssuer := capTestClaims(now + 60)
	unknownIssuer.Iss = "ghost"
	// 别人的私钥签、但自称 settings-center：验签阶段必须失败。
	forgedByOther := signCapTestToken(t, otherSeed, capTestClaims(now+60))

	for _, tc := range []struct {
		name    string
		token   string
		wantErr string // 空 = 应当放行
	}{
		{"合法令牌", valid, ""},
		{"guest 不含禁止能力", signCapTestToken(t, seed, guestOK), ""},
		{"篡改载荷", mutatePayload(t, valid), "验签失败"},
		{"篡改签名", mutateSignature(t, valid), "验签"},
		{"别人的私钥签", forgedByOther, "验签失败"},
		{"过期", signCapTestToken(t, seed, capTestClaims(now-1)), "已过期"},
		{"恰好到期（now == exp）", signCapTestToken(t, seed, capTestClaims(now)), "已过期"},
		{"签发者不在名册", signCapTestToken(t, seed, unknownIssuer), "不在名册"},
		{"签发者没有公钥", signCapTestToken(t, seed, otherIssuer), "没有登记验签公钥"},
		{"签发者公钥长度不对", signCapTestToken(t, seed, badPubIssuer), "公钥不是"},
		{"guest 带 shell", signCapTestToken(t, seed, guestForged), "不得包含能力"},
		{"未知 role", signCapTestToken(t, seed, unknownRole), "role"},
		{"格式非法（没有分隔符）", "not-a-token", "格式非法"},
		{"空令牌", "", "格式非法"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims, err := s.verifyCapability(tc.token)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("应放行，实际: %v", err)
				}
				if claims.Iss != settingsCenterName {
					t.Fatalf("放行的声明应来自 %q，实际 %q", settingsCenterName, claims.Iss)
				}
				return
			}
			if err == nil {
				t.Fatalf("应拒绝（错误信息应含 %q），实际放行: %+v", tc.wantErr, claims)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("错误信息应含 %q，实际: %v", tc.wantErr, err)
			}
			if claims.Iss != "" || claims.Caps != nil {
				t.Fatalf("拒绝时不得返回声明: %+v", claims)
			}
		})
	}
}

// TestVerifyCapabilityClockInjection：exp 判定走注入的时钟（测试不必等时间）。
// 同一个令牌：时钟拨到 exp 之前通过，拨到 exp 之后拒绝。
func TestVerifyCapabilityClockInjection(t *testing.T) {
	seed, pubB64 := capTestIdentity(t)
	s := newCapService(t, AuthModeStrict)
	trustCapIssuer(s, settingsCenterName, pubB64)
	exp := capTestNow.Add(time.Minute)
	token := signCapTestToken(t, seed, capTestClaims(exp.Unix()))

	s.capClock = func() time.Time { return exp.Add(-time.Second) }
	if _, err := s.verifyCapability(token); err != nil {
		t.Fatalf("exp 之前 1 秒应放行: %v", err)
	}
	s.capClock = func() time.Time { return exp }
	if _, err := s.verifyCapability(token); err == nil {
		t.Fatal("到达 exp 这个时刻即视为过期（now >= exp）")
	}
}

// TestCallerOfCarriesToken：帧不带 cap → Claims 为 nil、Token 为空（行为不变）；
// 帧带合法 cap → Token 是原文、Claims 是验签后的载荷；带坏 cap → 报错且不给出能力。
func TestCallerOfCarriesToken(t *testing.T) {
	seed, pubB64 := capTestIdentity(t)
	s := newCapService(t, AuthModeOff)
	trustCapIssuer(s, settingsCenterName, pubB64)
	token := signCapTestToken(t, seed, capTestClaims(time.Now().Add(time.Hour).Unix()))

	frame := func(cap string) *spv2.Call {
		f, err := spv2.NewCall("w1", spv2.ServiceRef("frontend"), spv2.ServiceRef("svc-cap"), "run", []byte("body"))
		if err != nil {
			t.Fatal(err)
		}
		f.Cap = cap
		return &spv2.Call{Frame: f}
	}

	// 不带令牌：ID 仍是 from.id（off 口径），没有能力。
	c, err := s.callerOf(frame(""))
	if err != nil {
		t.Fatalf("不带令牌不应报错: %v", err)
	}
	if c.ID != "frontend" || c.Authenticated || c.Token != "" || c.Claims != nil {
		t.Fatalf("不带令牌的调用方结构不对: %+v", c)
	}
	// 带合法令牌：Token 是原文，Claims 是验签后的载荷。
	c, err = s.callerOf(frame(token))
	if err != nil {
		t.Fatalf("合法令牌应通过: %v", err)
	}
	if c.Token != token {
		t.Fatalf("Caller.Token 应是令牌原文（透传用），实际 %q", c.Token)
	}
	if c.Claims == nil || c.Claims.Iss != settingsCenterName || !c.Claims.Has(protocol.CapAdmin) {
		t.Fatalf("Caller.Claims 应与令牌一致: %+v", c.Claims)
	}
	// 带坏令牌：报错，且不给出任何能力。
	c, err = s.callerOf(frame("bad.token.here"))
	if err == nil {
		t.Fatal("坏令牌必须报错")
	}
	if c.Token != "" || c.Claims != nil {
		t.Fatalf("坏令牌不得留下能力: %+v", c)
	}
	// nil call 不 panic、给零值。
	if c := s.Caller(nil); c.ID != "" || c.Claims != nil || c.Token != "" {
		t.Fatalf("nil call 应给零值 Caller: %+v", c)
	}
}

// TestCapsFor：签发者必须是该 work 的入口服务、调用方自己的连接身份或设置中心。
func TestCapsFor(t *testing.T) {
	claims := func(iss string) *protocol.CapabilityClaims {
		return &protocol.CapabilityClaims{Iss: iss, Role: protocol.RoleOwner, Caps: []string{protocol.CapShell}}
	}
	workAt := func(entry string) spv2.Work {
		return spv2.Work{ID: "w1", Root: "w1", Entry: spv2.Ref{Kind: "service", ID: entry}}
	}
	for _, tc := range []struct {
		name   string
		caller Caller
		work   spv2.Work
		want   bool
	}{
		{"没有令牌", Caller{}, workAt("frontend"), false},
		{"签发者就是入口服务", Caller{Claims: claims("frontend")}, workAt("frontend"), true},
		{"签发者是设置中心", Caller{Claims: claims("settings-center")}, workAt("frontend"), true},
		{"签发者是链上的中间服务", Caller{Claims: claims("reasoner")}, workAt("frontend"), false},
		{"签发者是无关服务", Caller{Claims: claims("files")}, workAt("frontend"), false},
		{"work 没有入口：设置中心仍可用", Caller{Claims: claims("settings-center")}, workAt(""), true},
		{"work 没有入口：别的签发者不可用", Caller{Claims: claims("frontend")}, workAt(""), false},
		// D 阶段放宽后的第二条口径：没有 work 可参照时，签发者 = 调用方自己的连接身份也算数
		// （门户 / qq 直接替自己的主体调用服务，例如网页终端直调 shell）。
		{"调用方自签：帧头不带 work", Caller{ID: "frontend", Authenticated: true, Claims: claims("frontend")}, workAt(""), true},
		{"调用方自签：work 入口是别人", Caller{ID: "frontend", Authenticated: true, Claims: claims("frontend")}, workAt("reasoner"), true},
		{"调用方自签：身份与 work 入口相同", Caller{ID: "frontend", Authenticated: true, Claims: claims("frontend")}, workAt("frontend"), true},
		{"调用方自签：签发者与自称身份不符", Caller{ID: "files", Authenticated: true, Claims: claims("frontend")}, workAt(""), false},
		{"身份为空串：不会被空签发者蒙混", Caller{ID: "", Claims: claims("")}, workAt(""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CapsFor(tc.caller, tc.work)
			if tc.want {
				if got != tc.caller.Claims {
					t.Fatalf("应放行并返回原声明，实际 %+v", got)
				}
				return
			}
			if got != nil {
				t.Fatalf("应拒绝（返回 nil），实际 %+v", got)
			}
		})
	}
}

// TestRequireCap：放行与拒绝（拒绝必须是 permission_denied，且错误/日志里没有令牌内容）。
//
// 用 off 口径构造 Caller（连接身份 = 帧里自称的 from.id）：RequireCap 的判定完全复用
// s.Caller，strict 下连接身份由 hello 验签给出，这里不必再起一条真连接去验证同一件事
// （那件事在 tests/ 的集成用例里验）。
func TestRequireCap(t *testing.T) {
	callerSeed, callerPub := capTestIdentity(t)
	otherSeed, otherPub := capTestIdentity(t)
	var logBuf bytes.Buffer
	s := New(Config{
		Name: "svc-require-cap", AuthMode: AuthModeOff, KeyFile: "-", SecretFile: "-",
		Logger: log.New(&logBuf, "", 0),
	})
	trustCapIssuer(s, "frontend", callerPub) // 调用方自己的连接身份
	trustCapIssuer(s, "files", otherPub)     // 无关签发者（名册里有公钥，但不是本次调用方）
	s.capClock = func() time.Time { return capTestNow }

	claims := func(iss string) protocol.CapabilityClaims {
		return protocol.CapabilityClaims{
			V: 1, Iss: iss, Sub: "owner:local", Role: protocol.RoleOwner,
			Caps: []string{protocol.CapShell}, Exp: capTestNow.Add(time.Minute).Unix(), Jti: "jti-require-" + iss,
		}
	}
	callFrom := func(caller, token string) *spv2.Call {
		f, err := spv2.NewCall("w1", spv2.ServiceRef(caller), spv2.ServiceRef("svc-require-cap"), "run", []byte("body"))
		if err != nil {
			t.Fatal(err)
		}
		f.Cap = token
		return &spv2.Call{Frame: f}
	}

	selfToken := signCapTestToken(t, callerSeed, claims("frontend"))
	guestToken := signCapTestToken(t, callerSeed, protocol.CapabilityClaims{
		V: 1, Iss: "frontend", Sub: "guest:42", Role: protocol.RoleGuest, Caps: []string{},
		Exp: capTestNow.Add(time.Minute).Unix(), Jti: "jti-guest",
	})
	noShellToken := signCapTestToken(t, callerSeed, protocol.CapabilityClaims{
		V: 1, Iss: "frontend", Sub: "owner:local", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapFilesWrite}, Exp: capTestNow.Add(time.Minute).Unix(), Jti: "jti-noshell",
	})
	unrelatedToken := signCapTestToken(t, otherSeed, claims("files"))

	// 放行：调用方自签、含 shell 能力。
	if err := s.RequireCap(callFrom("frontend", selfToken), protocol.CapShell); err != nil {
		t.Fatalf("调用方自签的 shell 令牌应放行: %v", err)
	}

	deny := func(name string, call *spv2.Call, want string) {
		t.Helper()
		err := s.RequireCap(call, protocol.CapShell)
		if err == nil {
			t.Fatalf("%s：应拒绝，实际放行", name)
		}
		if !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("%s：拒绝的错误码应是 %s，实际 %v", name, spv2.CodePermissionDenied, err)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s：错误信息应含 %q，实际: %v", name, want, err)
		}
		if !strings.Contains(err.Error(), protocol.CapShell) {
			t.Fatalf("%s：错误信息应点名缺少的能力 %q，实际: %v", name, protocol.CapShell, err)
		}
		for _, tok := range []string{selfToken, guestToken, noShellToken, unrelatedToken} {
			if strings.Contains(err.Error(), tok) {
				t.Fatalf("%s：错误信息里不得出现令牌内容", name)
			}
		}
	}
	deny("不带令牌", callFrom("frontend", ""), "没有可用的能力令牌")
	deny("guest 令牌（caps 为空）", callFrom("frontend", guestToken), "没有授予该能力")
	deny("owner 令牌但不含 shell", callFrom("frontend", noShellToken), "没有授予该能力")
	deny("签发者是无关服务", callFrom("frontend", unrelatedToken), "没有可用的能力令牌")
	deny("令牌想给别的调用方用", callFrom("files", selfToken), "没有可用的能力令牌")

	// 日志同样不得泄露令牌内容（种子/令牌都是凭据）。
	for _, tok := range []string{selfToken, guestToken, noShellToken, unrelatedToken} {
		if strings.Contains(logBuf.String(), tok) {
			t.Fatalf("日志里不得出现令牌内容")
		}
	}
}

// TestPrivateKeySeed：种子入口返回 32 字节副本、与 PublicKey 对得上、落盘文件就是它。
func TestPrivateKeySeed(t *testing.T) {
	// 只放内存：同一实例两次返回相等的副本，改返回值不影响下一次。
	mem := New(Config{Name: "svc-seed-mem", KeyFile: "-", SecretFile: "-",
		Logger: log.New(io.Discard, "", 0)})
	seed, err := mem.PrivateKeySeed()
	if err != nil {
		t.Fatalf("取内存密钥种子失败: %v", err)
	}
	if len(seed) != ed25519.SeedSize {
		t.Fatalf("种子应为 %d 字节，实际 %d", ed25519.SeedSize, len(seed))
	}
	if want := publicKeyForSeed(seed); want != mem.PublicKey() {
		t.Fatalf("种子推出的公钥应与 PublicKey() 一致: %q != %q", want, mem.PublicKey())
	}
	seed[0] ^= 0xFF // 改副本
	again, err := mem.PrivateKeySeed()
	if err != nil {
		t.Fatalf("再次取种子失败: %v", err)
	}
	if again[0] == seed[0] {
		t.Fatal("PrivateKeySeed 应返回副本：改返回值不得影响本服务的密钥")
	}
	if want := publicKeyForSeed(again); want != mem.PublicKey() {
		t.Fatalf("改动返回的副本后本服务密钥变了: 公钥 %q 不再匹配 种子推导的 %q", mem.PublicKey(), want)
	}

	// 落盘：文件内容就是同一个种子（证明签发方能与 hello 用同一把钥匙）。
	dir := t.TempDir()
	path := filepath.Join(dir, "svc-seed-file.key")
	fromFile := New(Config{Name: "svc-seed-file", KeyFile: path, SecretFile: "-",
		Logger: log.New(io.Discard, "", 0)})
	fileSeed, err := fromFile.PrivateKeySeed()
	if err != nil {
		t.Fatalf("取文件密钥种子失败: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("启动应生成密钥文件: %v", err)
	}
	if strings.TrimSpace(string(raw)) != base64.RawURLEncoding.EncodeToString(fileSeed) {
		t.Fatal("密钥文件内容应就是 PrivateKeySeed 返回的种子（无填充 base64url）")
	}

	// 坏密钥文件：报错返回 nil 种子，且绝不静默重新生成（换钥匙 = 悄悄换身份）。
	bad := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(bad, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := New(Config{Name: "svc-seed-bad", KeyFile: bad, SecretFile: "-",
		Logger: log.New(io.Discard, "", 0)})
	if got, err := broken.PrivateKeySeed(); err == nil || got != nil {
		t.Fatalf("坏密钥文件应报错且不返回种子，实际 seed=%v err=%v", got, err)
	}
	// 不能因为读失败就把文件改写成新密钥。
	if raw, err := os.ReadFile(bad); err != nil || string(raw) != "short" {
		t.Fatalf("坏密钥文件不应被静默重写: %q err=%v", raw, err)
	}
}

// publicKeyForSeed 返回种子对应的无填充 base64url 公钥（与生产实现独立地推一遍）。
func publicKeyForSeed(seed []byte) string {
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// mutatePayload 改坏令牌载荷里的一个字节（保留原签名）。
func mutatePayload(t *testing.T, token string) string {
	t.Helper()
	payloadText, sigText, _ := strings.Cut(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		t.Fatal(err)
	}
	payload[len(payload)-3] ^= 0x01
	return base64.RawURLEncoding.EncodeToString(payload) + "." + sigText
}

// mutateSignature 改坏令牌签名的第一个字节（保留原载荷）。
func mutateSignature(t *testing.T, token string) string {
	t.Helper()
	payloadText, sigText, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] ^= 0x01
	return payloadText + "." + base64.RawURLEncoding.EncodeToString(raw)
}
