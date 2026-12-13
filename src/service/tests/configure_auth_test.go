package tests

// configure 的鉴权（第四步 C：控制面收口）。
//
// 规则：configure 只接受
//  1. 设置中心自己的连接身份（严格模式下由 hello 验签确立），或
//  2. 带验签通过、含 admin 能力、且签发者是设置中心管理凭据或门户服务的令牌的调用方。
//
// 其余来源一律 permission_denied，配置不变、应用回调不触发（零副作用）；
// off 模式同样生效（控制面收口与连接认证模式无关）。

import (
	"context"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// startConfigureService 起一个骨架服务，声明一个可设置项 demo.mode（预设 each），
// 返回服务与「已应用值」的快照函数（应用回调 = OnSetting 路径）。
func startConfigureService(t *testing.T, sc *stubCenter, name, mode string) (*service.Service, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		applied []string
	)
	s := service.New(service.Config{
		Name: name, Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: time.Second, AuthMode: mode,
		KeyFile: filepath.Join(t.TempDir(), name+".key"),
		Logger:  log.New(&logBuffer{}, "", 0),
	})
	s.HandleSetting("demo.mode", "each", func(v string) error {
		mu.Lock()
		applied = append(applied, v)
		mu.Unlock()
		return nil
	})
	startAuthService(t, s, name)
	return s, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), applied...)
	}
}

// configureFrom 以 from 身份向骨架发一条 configure；capToken 非空时把它填进帧头 cap。
// 返回对端回执（权限拒绝时是 permission_denied 错误）。
func configureFrom(t *testing.T, c *spv2.Client, from, to, capToken, key, value string) error {
	t.Helper()
	f, err := spv2.NewCall("trace-cfg", spv2.ServiceRef(from), spv2.ServiceRef(to), "configure",
		protocol.ConfigurePayload{Key: key, Value: value})
	if err != nil {
		t.Fatal(err)
	}
	f.Cap = capToken
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = c.Call(ctx, f)
	return err
}

// TestConfigureAcceptsSettingsCenter：设置中心身份的 configure 成功并真正应用。
func TestConfigureAcceptsSettingsCenter(t *testing.T) {
	sc := startStubCenter(t)
	s, applied := startConfigureService(t, sc, "svc-cfg-center", service.AuthModeStrict)
	waitRosterHas(t, s, "settings-center")

	// 中心下发配置走的就是这条路：连接用中心自己名片的公钥验得过 hello。
	c := dialAsCenter(t, sc, s.WsURL())
	if err := configureFrom(t, c, "settings-center", "svc-cfg-center", "", "demo.mode", "batch"); err != nil {
		t.Fatalf("设置中心身份的 configure 应成功: %v", err)
	}
	if got := s.SettingValue("demo.mode"); got != "batch" {
		t.Fatalf("生效值应为 batch，实际 %q", got)
	}
	if got := applied(); len(got) != 1 || got[0] != "batch" {
		t.Fatalf("应用回调应被调用 1 次且值为 batch，实际 %+v", got)
	}
}

// TestConfigureAcceptsAdminCapability：门户服务带 admin 能力也能下发；不带能力则被拒。
func TestConfigureAcceptsAdminCapability(t *testing.T) {
	sc := startStubCenter(t)
	s, applied := startConfigureService(t, sc, "svc-cfg-admin", service.AuthModeStrict)

	seed, pub := newTestIdentity(t)
	// 调用方在名册上声明 portal：只有门户签发的 admin 令牌才构成 configure 能力。
	sc.PutCard(protocol.ServiceCard{
		Name: "admin-caller", Addr: "ws://127.0.0.1:1/spv2", Pubkey: pub,
		Capabilities: []string{protocol.CapPortal},
	})
	waitRosterHas(t, s, "admin-caller")
	c := dialCapCaller(t, s.WsURL(), "admin-caller", seed)

	// 令牌由调用方自己签发（名册里有它的公钥），caps 含 admin、role=owner。
	claims := capClaims()
	claims.Iss = "admin-caller"
	token := capToken(t, seed, claims)
	if err := configureFrom(t, c, "admin-caller", "svc-cfg-admin", token, "demo.mode", "batch"); err != nil {
		t.Fatalf("持 admin 能力的 configure 应成功: %v", err)
	}
	if got := s.SettingValue("demo.mode"); got != "batch" {
		t.Fatalf("生效值应为 batch，实际 %q", got)
	}
	if got := applied(); len(got) != 1 || got[0] != "batch" {
		t.Fatalf("应用回调应被调用 1 次且值为 batch，实际 %+v", got)
	}
}

// TestConfigureRejectsNonPortalAdminToken：非门户服务自签的 admin 令牌不构成 configure
// 能力（第四步 E3 红队验收发现的漏洞：以前只验签 + 查 caps，不核对签发者）。
//
// 拒绝发生在设置改动与应用回调之前；同一条连接换成门户签发的令牌就能成功，
// 证明拒绝的是「签发者」这一维，不是连接或载荷。
func TestConfigureRejectsNonPortalAdminToken(t *testing.T) {
	sc := startStubCenter(t)
	s, applied := startConfigureService(t, sc, "svc-cfg-nonportal", service.AuthModeStrict)

	seed, pub := newTestIdentity(t)
	// 名册里合法、但名片不声明 portal 的普通服务。
	sc.PutCard(protocol.ServiceCard{Name: "nonportal-caller", Addr: "ws://127.0.0.1:1/spv2", Pubkey: pub})
	waitRosterHas(t, s, "nonportal-caller")
	c := dialCapCaller(t, s.WsURL(), "nonportal-caller", seed)

	claims := capClaims()
	claims.Iss = "nonportal-caller"
	selfSigned := capToken(t, seed, claims)
	err := configureFrom(t, c, "nonportal-caller", "svc-cfg-nonportal", selfSigned, "demo.mode", "batch")
	expectPermissionDenied(t, err, "非门户服务自签 admin 令牌的 configure")
	if !strings.Contains(err.Error(), "门户") {
		t.Fatalf("拒绝信息应指明签发者不是门户，实际: %v", err)
	}
	if strings.Contains(err.Error(), selfSigned) {
		t.Fatal("拒绝信息不得回显令牌内容")
	}
	if got := s.SettingValue("demo.mode"); got != "each" {
		t.Fatalf("被拒后配置不应改变，实际 %q", got)
	}
	if got := applied(); len(got) != 0 {
		t.Fatalf("被拒后应用回调不应执行，实际 %+v", got)
	}

	// 正向对照：同一连接、同一载荷，换成门户（设置中心管理凭据）签发的 admin 令牌 → 成功。
	portalToken := capToken(t, sc.selfSeed, capClaims())
	if err := configureFrom(t, c, "nonportal-caller", "svc-cfg-nonportal", portalToken, "demo.mode", "batch"); err != nil {
		t.Fatalf("门户签发的 admin 令牌应被受理: %v", err)
	}
	if got := s.SettingValue("demo.mode"); got != "batch" {
		t.Fatalf("门户令牌生效值应为 batch，实际 %q", got)
	}
	if got := applied(); len(got) != 1 || got[0] != "batch" {
		t.Fatalf("门户令牌应触发 1 次应用回调，实际 %+v", got)
	}
}

// TestConfigureRejectsOrdinaryCaller：普通服务身份（无 admin 令牌）被拒，配置与回调都不动；
// 同一条连接带上 admin 令牌即可成功（证明拒绝来自缺能力，而不是连接本身被废）。
func TestConfigureRejectsOrdinaryCaller(t *testing.T) {
	sc := startStubCenter(t)
	s, applied := startConfigureService(t, sc, "svc-cfg-plain", service.AuthModeStrict)

	seed, pub := newTestIdentity(t)
	sc.PutCard(protocol.ServiceCard{Name: "plain-caller", Addr: "ws://127.0.0.1:1/spv2", Pubkey: pub})
	waitRosterHas(t, s, "plain-caller")
	c := dialCapCaller(t, s.WsURL(), "plain-caller", seed)

	err := configureFrom(t, c, "plain-caller", "svc-cfg-plain", "", "demo.mode", "batch")
	expectPermissionDenied(t, err, "普通服务身份的 configure")
	if got := s.SettingValue("demo.mode"); got != "each" {
		t.Fatalf("被拒后配置不应改变，实际 %q", got)
	}
	if got := applied(); len(got) != 0 {
		t.Fatalf("被拒后应用回调不应执行，实际 %+v", got)
	}

	// 对照：同一条连接、同一个调用方，带 admin 令牌 → 成功。
	token := capToken(t, sc.selfSeed, capClaims())
	if err := configureFrom(t, c, "plain-caller", "svc-cfg-plain", token, "demo.mode", "batch"); err != nil {
		t.Fatalf("带 admin 令牌的 configure 应成功: %v", err)
	}
	if got := s.SettingValue("demo.mode"); got != "batch" {
		t.Fatalf("带令牌后生效值应为 batch，实际 %q", got)
	}
}

// TestConfigureOffModeRejectsUnrelatedCaller：off 模式下 configure 的收口照旧生效——
// 无关调用方被拒（自称是设置中心也不算数：off 没有连接身份），回调不执行、配置不变。
func TestConfigureOffModeRejectsUnrelatedCaller(t *testing.T) {
	sc := startStubCenter(t)
	s, applied := startConfigureService(t, sc, "svc-cfg-off", service.AuthModeOff)

	c, err := spv2.Dial(t.Context(), s.WsURL())
	if err != nil {
		t.Fatalf("连接 off 模式骨架失败: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	for _, from := range []string{"plain-caller", "settings-center"} {
		err := configureFrom(t, c, from, "svc-cfg-off", "", "demo.mode", "batch")
		expectPermissionDenied(t, err, "off 模式下 "+from+" 的 configure")
	}
	if got := s.SettingValue("demo.mode"); got != "each" {
		t.Fatalf("被拒后配置不应改变，实际 %q", got)
	}
	if got := applied(); len(got) != 0 {
		t.Fatalf("被拒后应用回调不应执行，实际 %+v", got)
	}
}
