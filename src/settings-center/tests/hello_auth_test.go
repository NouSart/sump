package tests

// 设置中心的连接认证（strict）：它没有持久名册，名字第一次出现时用 **register 载荷里的
// 公钥** 完成 hello 验签；缺 hello.auth、缺 pubkey、pubkey 与签名不符一律 permission_denied
// 且名册不变。这里也放 strict 测试共用的「签名 hello」助手。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// newCenterIdentity 生成一把测试身份（32 字节种子 + base64url 公钥）。
func newCenterIdentity(t *testing.T) ([]byte, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv.Seed(), base64.RawURLEncoding.EncodeToString(pub)
}

// signedHello 返回一个按固定名字签 hello.auth 的客户端选项。
// strict 下 hello.actor 取首帧 from，所以 name 必须与首个调用帧的 from.id 一致。
func signedHello(seed []byte, name string) spv2.ClientOption {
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

// dialSigned 连到设置中心并给 hello 签名（测试结束自动关闭）。
func dialSigned(t *testing.T, url, name string, seed []byte) *spv2.Client {
	t.Helper()
	return dialCenter(t, url, signedHello(seed, name))
}

// assertRosterUnchanged 断言名册（含 revision）逐字段不变。
func assertRosterUnchanged(t *testing.T, url string, before protocol.RosterPayload, what string) {
	t.Helper()
	after := pullRoster(t, url)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s 不应改变名册:\nbefore: %+v\nafter:  %+v", what, before, after)
	}
}

// TestStrictRegisterBindsHelloAuthToPubkey：strict 下注册连接必须
//  1. 带 hello.auth（否则连握手都过不去）；
//  2. 带 register 载荷 pubkey；
//  3. hello.auth 能用该 pubkey 验签（签名不符 → 拒绝）。
//
// 三种拒绝都发生在名册改动之前。
func TestStrictRegisterBindsHelloAuthToPubkey(t *testing.T) {
	s, res := startStrictCenter(t, "svc-bind")
	url := centerURL(s)
	token := tokenOf(t, res, "svc-bind")
	before := pullRoster(t, url)
	payload := protocol.RegisterPayload{Name: "svc-bind", Addr: "ws://127.0.0.1:1/spv2", EnrollToken: token}

	// 1) 不带 hello.auth 的旧客户端：握手即被拒。
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	plain := dialCenter(t, url)
	p := payload
	p.Pubkey = base64.RawURLEncoding.EncodeToString(pub)
	_, err = registerIdentity(t, plain, p)
	expectCode(t, err, spv2.CodePermissionDenied, "缺 hello.auth 的注册连接")
	assertRosterUnchanged(t, url, before, "缺 hello.auth 的注册连接")

	// 2) 带 hello.auth 但 register 载荷没有 pubkey：无法绑定 → 拒绝。
	seed1, _ := newCenterIdentity(t)
	c2 := dialSigned(t, url, "svc-bind", seed1)
	_, err = registerIdentity(t, c2, payload)
	expectCode(t, err, spv2.CodePermissionDenied, "缺 pubkey 的注册")
	assertRosterUnchanged(t, url, before, "缺 pubkey 的注册")

	// 3) hello 用 K1 签、register 报 K2 的公钥：验签不符 → 拒绝。
	_, pub2 := newCenterIdentity(t)
	c3 := dialSigned(t, url, "svc-bind", seed1)
	p3 := payload
	p3.Pubkey = pub2
	_, err = registerIdentity(t, c3, p3)
	expectCode(t, err, spv2.CodePermissionDenied, "pubkey 与 hello 签名不符的注册")
	assertRosterUnchanged(t, url, before, "pubkey 与 hello 签名不符的注册")

	// 4) 正确的 welcome：同一个连接用对应私钥签名、载荷报同一把公钥 → 成功。
	seed4, pub4 := newCenterIdentity(t)
	c4 := dialSigned(t, url, "svc-bind", seed4)
	p4 := payload
	p4.Pubkey = pub4
	roster, err := registerIdentity(t, c4, p4)
	if err != nil {
		t.Fatalf("hello 与 pubkey 匹配时应注册成功: %v", err)
	}
	card, ok := cardByName(roster, "svc-bind")
	if !ok || card.Pubkey != pub4 {
		t.Fatalf("名册应登记 pubkey: %+v", roster)
	}
}

// TestStrictCenterAcceptsSkeletonService：真骨架服务连真 strict 设置中心：
// 注册用的那条连接靠「register 载荷里的公钥」完成绑定；之后连接池的**另一条**连接
// 也要能用名册里的公钥验签（第二条 hello 走 hub 公钥，不走 pending）。
func TestStrictCenterAcceptsSkeletonService(t *testing.T) {
	srv, res := startStrictCenter(t, "svc-skel")
	url := centerURL(srv)
	svc := service.New(service.Config{
		Name:              "svc-skel",
		Listen:            "127.0.0.1:0",
		Center:            url,
		HeartbeatInterval: time.Second,
		EnrollFile:        res.TokenPaths["svc-skel"],
		KeyFile:           filepath.Join(t.TempDir(), "svc-skel.key"),
		Logger:            log.New(io.Discard, "", 0),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("骨架服务应能连上 strict 设置中心: %v", err)
	}
	t.Cleanup(svc.Shutdown)

	card, ok := cardByName(pullRoster(t, url), "svc-skel")
	if !ok {
		t.Fatalf("strict 中心名册里没有刚注册的骨架服务: %+v", card)
	}
	if card.Pubkey != svc.PublicKey() || card.Pubkey == "" {
		t.Fatalf("名册里的 pubkey=%q 与骨架公钥=%q 不符", card.Pubkey, svc.PublicKey())
	}

	// 连接池的独立连接：hello 用名册里的公钥验签，能正常拉到设置清单。
	raw, err := svc.Call(ctx, "settings-center", "list_settings", nil, "")
	if err != nil {
		t.Fatalf("strict 中心下骨架的第二条连接应通过 hello 验签: %v", err)
	}
	var got protocol.SettingsResult
	if err := protocol.DecodeRaw(raw, &got); err != nil {
		t.Fatalf("list_settings 回执解不开: %v", err)
	}
}
