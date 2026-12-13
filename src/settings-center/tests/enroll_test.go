package tests

// 注册名字所有权：strict 模式校验注册令牌（哈希常量时间比较）并把公钥写进名册；
// 缺失 / 错误令牌一律 permission_denied 且名册不变；off 模式保持旧行为；
// heartbeat{status:bye} 只接受注册了该名字的那条连接（与鉴权模式无关）。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/bootstrap"
	"github.com/NouSart/sump/settings-center/server"
	"github.com/NouSart/sump/spv2"
)

// startStrictCenter 生成引导材料并起一个 strict 模式的设置中心。
// 签名密钥落在临时目录（仓库里不留测试产物）。
func startStrictCenter(t *testing.T, services ...string) (*server.Server, bootstrap.Result) {
	t.Helper()
	return startStrictCenterOpts(t, nil, services...)
}

// startStrictCenterOpts 同上，并允许调用方补 / 改配置（如指定 KeyFile）。
func startStrictCenterOpts(t *testing.T, tune func(*server.Config), services ...string) (*server.Server, bootstrap.Result) {
	t.Helper()
	dir := t.TempDir()
	res, err := bootstrap.Ensure(bootstrap.Options{DataDir: dir, Services: services})
	if err != nil {
		t.Fatalf("生成引导材料失败: %v", err)
	}
	cfg := server.Config{
		Addr:           "127.0.0.1:0",
		SettingsPath:   filepath.Join(dir, "settings.json"),
		AuthMode:       server.AuthModeStrict,
		EnrollmentPath: res.ManifestPath,
		KeyFile:        filepath.Join(dir, "keys", "settings-center.key"),
	}
	if tune != nil {
		tune(&cfg)
	}
	s, err := server.Start(cfg, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("启动 strict 设置中心失败: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	return s, res
}

// tokenOf 读某服务的注册令牌明文。
func tokenOf(t *testing.T, res bootstrap.Result, name string) string {
	t.Helper()
	path, ok := res.TokenPaths[name]
	if !ok {
		t.Fatalf("引导结果里没有 %s 的令牌: %+v", name, res.TokenPaths)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读令牌文件 %s 失败: %v", path, err)
	}
	return strings.TrimSpace(string(raw))
}

// testPubkey 生成一把真实的 Ed25519 公钥（32 字节无填充 base64url）。
func testPubkey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(pub)
}

// registerIdentity 发一条带 / 不带身份字段的 register，返回回执名册或错误。
func registerIdentity(t *testing.T, c *spv2.Client, p protocol.RegisterPayload) (protocol.RosterPayload, error) {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(p.Name), spv2.ServiceRef("settings-center"), "register", p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, f, &roster); err != nil {
		return protocol.RosterPayload{}, err
	}
	return roster, nil
}

// expectCode 断言错误是某个协议错误码。
func expectCode(t *testing.T, err error, code, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s 应被拒绝，实际成功", what)
	}
	var coded *spv2.Error
	if !errors.As(err, &coded) || coded.Code != code {
		t.Fatalf("%s 应回 %s，实际 %v", what, code, err)
	}
}

// TestStrictRegisterEnrollToken：正确令牌 → 成功且名册带 pubkey；错误 / 缺失 / 未登记名字
// 与非法公钥 → 拒绝，且名册与 revision 完全不变。
//
// strict 下注册连接还要过 hello 认证：每条连接都用自己的私钥签 hello.auth，
// 名册里已有的名字当场验签；register 再用载荷里的 pubkey 复核签名（见 hello_auth_test.go）。
func TestStrictRegisterEnrollToken(t *testing.T) {
	s, res := startStrictCenter(t, "svc-secret")
	url := centerURL(s)
	token := tokenOf(t, res, "svc-secret")
	seed, pub := newCenterIdentity(t)

	c := dialSigned(t, url, "svc-secret", seed)
	roster, err := registerIdentity(t, c, protocol.RegisterPayload{
		Name: "svc-secret", Addr: "ws://127.0.0.1:1/spv2",
		EnrollToken: token, Pubkey: pub,
	})
	if err != nil {
		t.Fatalf("持正确注册令牌应注册成功: %v", err)
	}
	card, ok := cardByName(roster, "svc-secret")
	if !ok {
		t.Fatalf("名册里没有刚注册的服务: %+v", roster)
	}
	if card.Pubkey != pub {
		t.Fatalf("名册条目的 pubkey = %q，期望 %q", card.Pubkey, pub)
	}

	// 名册不变的口径：快照（含 revision）逐字段相等。
	before := pullRoster(t, url)
	unknownSeed, unknownPub := newCenterIdentity(t)
	cases := []struct {
		name string
		p    protocol.RegisterPayload
		seed []byte
		want string
	}{
		{
			name: "错误令牌",
			p: protocol.RegisterPayload{Name: "svc-secret", Addr: "ws://127.0.0.1:2/spv2",
				EnrollToken: "wrong-" + token, Pubkey: pub},
			seed: seed,
			want: spv2.CodePermissionDenied,
		},
		{
			name: "缺失令牌",
			p: protocol.RegisterPayload{Name: "svc-secret", Addr: "ws://127.0.0.1:3/spv2",
				Pubkey: pub},
			seed: seed,
			want: spv2.CodePermissionDenied,
		},
		{
			name: "未登记的名字",
			p: protocol.RegisterPayload{Name: "svc-unknown", Addr: "ws://127.0.0.1:4/spv2",
				EnrollToken: token, Pubkey: unknownPub},
			seed: unknownSeed,
			want: spv2.CodePermissionDenied,
		},
		{
			name: "非法公钥",
			p: protocol.RegisterPayload{Name: "svc-secret", Addr: "ws://127.0.0.1:5/spv2",
				EnrollToken: token, Pubkey: "not-base64url!"},
			seed: seed,
			want: spv2.CodeInvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c2 := dialSigned(t, url, tc.p.Name, tc.seed)
			_, err := registerIdentity(t, c2, tc.p)
			expectCode(t, err, tc.want, tc.name)
			after := pullRoster(t, url)
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("%s 不应改变名册:\nbefore: %+v\nafter:  %+v", tc.name, before, after)
			}
		})
	}

	// 注册了该名字的连接发 bye → 正常下线。
	f, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef("svc-secret"), spv2.ServiceRef("settings-center"),
		"heartbeat", protocol.HeartbeatPayload{Status: "bye"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(f); err != nil {
		t.Fatal(err)
	}
	waitInRoster(t, url, "svc-secret", false, 3*time.Second)
}

// TestOffModeKeepsRegistrationBehavior：off 模式不校验令牌，也不要求 pubkey；
// 带了 pubkey 仍登记进名册（协议加法不因模式丢字段）。
//
// 这里显式要求 AuthMode=off：本用例验证的正是「off 模式的行为」，默认已经是 strict。
// 也刻意不走 startCenter 夹具——夹具会自动补令牌与公钥，那样就测不出「不带身份字段」了。
func TestOffModeKeepsRegistrationBehavior(t *testing.T) {
	s, err := server.Start(server.Config{Addr: "127.0.0.1:0", AuthMode: server.AuthModeOff}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	url := centerURL(s)

	c := dialCenter(t, url)
	pub := testPubkey(t)
	roster, err := registerIdentity(t, c, protocol.RegisterPayload{
		Name: "svc-free", Addr: "ws://127.0.0.1:6/spv2",
		EnrollToken: "bogus-token", Pubkey: pub,
	})
	if err != nil {
		t.Fatalf("off 模式不应校验注册令牌: %v", err)
	}
	if card, ok := cardByName(roster, "svc-free"); !ok || card.Pubkey != pub {
		t.Fatalf("off 模式也应把 pubkey 写入名册: %+v", roster)
	}

	// 不带任何身份字段的老注册照常成功。
	c2 := dialCenter(t, url)
	if _, err := registerIdentity(t, c2, protocol.RegisterPayload{
		Name: "svc-legacy", Addr: "ws://127.0.0.1:7/spv2",
	}); err != nil {
		t.Fatalf("off 模式应保持旧注册行为: %v", err)
	}
}

// heartbeatByeCall 用 **call**（而不是 event）发一条 bye：只有 call 有回执，
// 被拒时调用方能拿到 permission_denied。
func heartbeatByeCall(t *testing.T, c *spv2.Client, name string) error {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"),
		"heartbeat", protocol.HeartbeatPayload{Status: "bye"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = c.Call(ctx, f)
	return err
}

// TestByeOnlyFromRegisteredConnection：别的连接（含已注册成另一个名字的连接）发 bye
// 一律 permission_denied、名册不变；注册了该名字的连接发 bye 才摘除。
func TestByeOnlyFromRegisteredConnection(t *testing.T) {
	s := startMethodCenter(t, "svc-bye", "svc-other")
	url := centerURL(s)

	c1 := registerRaw(t, url, "svc-bye", 60000, "bye 归属测试")
	waitInRoster(t, url, "svc-bye", true, 3*time.Second)

	// 另一条「没注册任何名字」的连接冒充 svc-bye 发 bye：strict 下每条连接都有 hello 身份，
	// 所以这条用另一个名字连接、帧却自称 svc-bye —— 在分发到处理器之前就被拒。
	strangerSeed, _ := newCenterIdentity(t)
	stranger := dialSigned(t, url, "svc-stranger", strangerSeed)
	expectCode(t, heartbeatByeCall(t, stranger, "svc-bye"), spv2.CodePermissionDenied, "陌生连接的 bye")
	waitInRoster(t, url, "svc-bye", true, time.Second)

	// 已注册为另一个名字的连接，同样不能替别人下线。
	other := registerRaw(t, url, "svc-other", 60000, "另一个服务")
	waitInRoster(t, url, "svc-other", true, 3*time.Second)
	expectCode(t, heartbeatByeCall(t, other, "svc-bye"), spv2.CodePermissionDenied, "别的服务代发的 bye")
	waitInRoster(t, url, "svc-bye", true, time.Second)
	waitInRoster(t, url, "svc-other", true, time.Second)

	// 注册了该名字的连接发 bye → 正常下线。
	f, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef("svc-bye"), spv2.ServiceRef("settings-center"),
		"heartbeat", protocol.HeartbeatPayload{Status: "bye"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c1.Send(f); err != nil {
		t.Fatal(err)
	}
	waitInRoster(t, url, "svc-bye", false, 2*time.Second)
}
