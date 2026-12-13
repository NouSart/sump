package tests

// 设置中心自己的接入身份（第四步 B3）：
//   - 自持 Ed25519 签名密钥（data/keys/settings-center.key），同一文件重启公钥不变；
//   - 自身名册条目带 pubkey（各服务 strict 时据此验中心的 hello）；
//   - 中心主动发起的连接（下发设置）给 hello 签名，strict 服务能验过；
//   - strict 下入站帧的 from.id 必须等于连接身份：不一致的帧被拒且零副作用。

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/settings-center/server"
	"github.com/NouSart/sump/spv2"
)

// callAsFrom 在一条已建立的连接上以指定 from.id 调中心的方法（out 为 nil 时只看错误）。
func callAsFrom(t *testing.T, c *spv2.Client, from, method string, in, out any) error {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef("settings-center"), method, in)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out == nil {
		_, err := c.Call(ctx, f)
		return err
	}
	return c.CallDecode(ctx, f, out)
}

// sendEventAs 以指定 from.id 发一条事件（事件没有回执，用名册观察结果）。
func sendEventAs(t *testing.T, c *spv2.Client, from, method string, body any) {
	t.Helper()
	f, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef("settings-center"), method, body)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(f); err != nil {
		t.Fatalf("发送 %s 事件失败: %v", method, err)
	}
}

// registerStrict 用给定身份完成 strict 注册（令牌 + 公钥 + 签名 hello），返回这条连接。
func registerStrict(t *testing.T, url, name, addr string, seed []byte, pub, token string) *spv2.Client {
	t.Helper()
	c := dialSigned(t, url, name, seed)
	if _, err := registerIdentity(t, c, protocol.RegisterPayload{
		Name: name, Addr: addr, EnrollToken: token, Pubkey: pub, HeartbeatMS: 60000,
	}); err != nil {
		t.Fatalf("strict 注册 %s 失败: %v", name, err)
	}
	return c
}

// TestCenterSigningKeyGeneratedAndReused：首次启动生成 32 字节种子、无填充 base64url 的密钥文件；
// 同一文件再次启动 → 公钥一致（不静默换身份）。
func TestCenterSigningKeyGeneratedAndReused(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "keys", "settings-center.key")
	s1, _ := startStrictCenterOpts(t, func(cfg *server.Config) { cfg.KeyFile = keyPath })
	pub1 := s1.PublicKey()
	if pub1 == "" {
		t.Fatal("设置中心应加载 / 生成自己的签名密钥")
	}

	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("读密钥文件 %s 失败: %v", keyPath, err)
	}
	seed, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("密钥文件不是无填充 base64url: %v", err)
	}
	if len(seed) != ed25519.SeedSize {
		t.Fatalf("密钥文件应为 %d 字节种子，实际 %d 字节", ed25519.SeedSize, len(seed))
	}
	want := base64.RawURLEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
	if pub1 != want {
		t.Fatalf("公钥 %q 与密钥文件推出的 %q 不符", pub1, want)
	}
	if err := s1.Shutdown(); err != nil {
		t.Fatalf("关闭第一个中心失败: %v", err)
	}

	s2, _ := startStrictCenterOpts(t, func(cfg *server.Config) { cfg.KeyFile = keyPath })
	if pub2 := s2.PublicKey(); pub2 != pub1 {
		t.Fatalf("同一密钥文件两次启动公钥应一致: %q vs %q", pub1, pub2)
	}
}

// TestCenterSelfCardCarriesPubkey：中心放进名册的自己的名片带 pubkey，
// 与 PublicKey() 一致；其它服务注册（名册推进）后这项不变。
func TestCenterSelfCardCarriesPubkey(t *testing.T) {
	s, res := startStrictCenter(t, "svc-x")
	url := centerURL(s)
	selfPub := s.PublicKey()
	if selfPub == "" {
		t.Fatal("设置中心应加载 / 生成自己的签名密钥")
	}

	self, ok := cardByName(pullRoster(t, url), "settings-center")
	if !ok {
		t.Fatalf("名册里没有设置中心自己")
	}
	if self.Pubkey != selfPub {
		t.Fatalf("自身名片的 pubkey=%q 与 PublicKey()=%q 不符", self.Pubkey, selfPub)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(self.Pubkey); err != nil || len(raw) != ed25519.PublicKeySize {
		t.Fatalf("自身名片的 pubkey 应是 %d 字节无填充 base64url: %q（%v）", ed25519.PublicKeySize, self.Pubkey, err)
	}

	seed, pub := newCenterIdentity(t)
	registerStrict(t, url, "svc-x", "ws://127.0.0.1:1/spv2", seed, pub, tokenOf(t, res, "svc-x"))
	self2, ok := cardByName(pullRoster(t, url), "settings-center")
	if !ok || self2.Pubkey != selfPub {
		t.Fatalf("别的服务注册后自身名片的 pubkey 应不变: %+v", self2)
	}
}

// TestCenterOutboundHelloSignedToStrictService：strict 服务只接受「用名册里 settings-center
// 的公钥验得过」的 hello。中心下发 configure 是一条出站连接，签名不对就推不进去；
// 设置被应用即证明出站 hello 带的是可验签的 auth。
func TestCenterOutboundHelloSignedToStrictService(t *testing.T) {
	h := startCenter(t, "svc-strict")
	s, res := h.Server, h.res
	url := centerURL(s)

	applied := make(chan string, 4)
	svc := service.New(service.Config{
		Name:              "svc-strict",
		Listen:            "127.0.0.1:0",
		Center:            url,
		HeartbeatInterval: time.Second,
		EnrollFile:        res.TokenPaths["svc-strict"],
		KeyFile:           filepath.Join(t.TempDir(), "svc-strict.key"),
		AuthMode:          service.AuthModeStrict,
		Logger:            log.New(io.Discard, "", 0),
	})
	svc.HandleSetting("msg", "default", func(v string) error {
		select {
		case applied <- v:
		default:
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("strict 骨架服务应能连上 strict 设置中心: %v", err)
	}
	t.Cleanup(svc.Shutdown)
	waitInRoster(t, url, "svc-strict", true, 5*time.Second)

	// 从一条「待验证」身份的连接下发设置：中心据此拨号到 svc-strict 并推送 configure。
	// 改设置要 admin 能力（第四步 C），令牌由中心自己的密钥签发。
	seed, _ := newCenterIdentity(t)
	c := dialSigned(t, url, "tester", seed)
	if err := callAsFromCap(t, c, "tester", h.adminToken(t), "set_setting",
		protocol.SetSettingPayload{Service: "svc-strict", Key: "msg", Value: "hello"}, nil); err != nil {
		t.Fatalf("set_setting 失败: %v", err)
	}

	deadline := time.After(6 * time.Second)
	got := ""
	for got != "hello" {
		select {
		case v := <-applied:
			got = v // 其它值（如注册时下发的默认值）跳过，继续等这次 set_setting 的值
		case <-deadline:
			t.Fatal("strict 服务没有应用中心下发的 configure：中心的出站 hello 可能没有签名 / 验不过")
		}
	}
	// 中心已把「送达并生效」记进设置视图（面板口径）。
	pollUntil := time.Now().Add(2 * time.Second)
	for {
		var got2 protocol.SettingsResult
		if err := callAsFrom(t, c, "tester", "list_settings",
			protocol.SettingsListPayload{Service: "svc-strict"}, &got2); err != nil {
			t.Fatalf("list_settings 失败: %v", err)
		}
		for _, ss := range got2.Services {
			for _, it := range ss.Settings {
				if it.Key == "msg" && it.Value == "hello" && it.Overridden {
					return
				}
			}
		}
		if time.Now().After(pollUntil) {
			t.Fatalf("中心设置视图没有记下已推送的 msg=hello: %+v", got2)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestStrictCenterRejectsHelloWithWrongKeyForKnownName：名册里已有公钥的名字，
// 换一把私钥签 hello 会被握手拒掉（重连走名册公钥，不是 register 载荷）。
func TestStrictCenterRejectsHelloWithWrongKeyForKnownName(t *testing.T) {
	s, res := startStrictCenter(t, "svc-known")
	url := centerURL(s)
	seed, pub := newCenterIdentity(t)
	registerStrict(t, url, "svc-known", "ws://127.0.0.1:1/spv2", seed, pub, tokenOf(t, res, "svc-known"))
	before := pullRoster(t, url)

	wrongSeed, _ := newCenterIdentity(t)
	c := dialSigned(t, url, "svc-known", wrongSeed)
	err := callAsFrom(t, c, "svc-known", "roster", nil, nil)
	expectCode(t, err, spv2.CodePermissionDenied, "用错私钥冒充名册里的名字")
	assertRosterUnchanged(t, url, before, "用错私钥冒充名册里的名字")
}

// TestStrictCenterRejectsFrameFromMismatchedIdentity：连接身份确立后，后续帧的 from.id
// 必须等于它——冒充别人的写调用被拒且零副作用；冒充别人的心跳不能把已下线的名字拉回名册。
func TestStrictCenterRejectsFrameFromMismatchedIdentity(t *testing.T) {
	s, res := startStrictCenter(t, "svc-y", "svc-z")
	url := centerURL(s)
	seedY, pubY := newCenterIdentity(t)
	connY := registerStrict(t, url, "svc-y", "ws://127.0.0.1:1/spv2", seedY, pubY, tokenOf(t, res, "svc-y"))
	seedZ, pubZ := newCenterIdentity(t)
	connZ := registerStrict(t, url, "svc-z", "ws://127.0.0.1:2/spv2", seedZ, pubZ, tokenOf(t, res, "svc-z"))
	waitInRoster(t, url, "svc-y", true, 3*time.Second)
	waitInRoster(t, url, "svc-z", true, 3*time.Second)

	// call：svc-z 的连接自称 svc-y 改中心自己的设置 → 拒绝，且名册（含 revision）不变。
	before := pullRoster(t, url)
	err := callAsFrom(t, connZ, "svc-y", "set_setting",
		protocol.SetSettingPayload{Service: "settings-center", Key: "sweep_ms", Value: "900"}, nil)
	expectCode(t, err, spv2.CodePermissionDenied, "from.id 与连接身份不一致的 set_setting")
	assertRosterUnchanged(t, url, before, "from.id 与连接身份不一致的 set_setting")

	// 对照：同一条连接用真实身份读名册 → 成功（证明拒绝来自 from 不一致，不是连接本身被废）。
	var rosterFromZ protocol.RosterPayload
	if err := callAsFrom(t, connZ, "svc-z", "roster", nil, &rosterFromZ); err != nil {
		t.Fatalf("真实身份的调用应成功: %v", err)
	}

	// svc-y 正常告别下线；随后 svc-z 的连接冒充 svc-y 发心跳（NoteSeen 会从墓碑复活名字）。
	sendEventAs(t, connY, "svc-y", "heartbeat", protocol.HeartbeatPayload{Status: "bye"})
	waitInRoster(t, url, "svc-y", false, 3*time.Second)
	before2 := pullRoster(t, url)

	sendEventAs(t, connZ, "svc-y", "heartbeat", protocol.HeartbeatPayload{Status: "ok"})
	time.Sleep(300 * time.Millisecond)
	after2 := pullRoster(t, url)
	if hasService(after2, "svc-y") {
		t.Fatalf("冒充 svc-y 的心跳不应把它拉回名册: %+v", after2)
	}
	if !reflect.DeepEqual(before2, after2) {
		t.Fatalf("被丢弃的事件不应改变名册（含 revision）:\nbefore: %+v\nafter:  %+v", before2, after2)
	}
}
