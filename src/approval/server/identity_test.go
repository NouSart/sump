package server

// 严格鉴权（默认 strict）下的测试身份助手。
//
// 被测服务用名册里的公钥验入站 hello，帧的 from.id 必须等于连接身份；测试客户端
// 因此需要三件东西：一把身份密钥、名册里带公钥的名片、按这个身份签名的连接。
// 身份密钥由名字确定性派生，替身中心的名片与客户端的签名器共用这一份，所以
// 「谁连接、谁发帧」是同一件事——不会再出现随便自称 from 的写法。
//
// 这里只服务于 approval 自己的替身中心（nativeTestCenter）；起真设置中心的跨服务
// 测试用基础模块的 service/authtest。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

const (
	// testIdentityPlaceholderAddr 是纯调用方身份在名册里的占位地址：只用于让名字连同
	// 公钥进名册（strict 下每条连接身份都要有名册公钥），不提供可达的 /spv2。
	testIdentityPlaceholderAddr = "ws://127.0.0.1:1/spv2"
	// testHelloNonceBytes 是 hello.auth.nonce 的随机字节数（协议规定 16 字节随机数的 base64url）。
	testHelloNonceBytes = 16
)

// testIdentitySeed 返回测试身份的确定性 Ed25519 种子：名字不同即身份不同，
// 同一名字在多次连接之间保持一致（名册公钥与签名必须对得上）。
func testIdentitySeed(name string) []byte {
	sum := sha256.Sum256([]byte("sump-approval-test-identity/" + name))
	return sum[:]
}

// testIdentityPubkey 返回身份的 base64url 公钥（写进名册的就是它）。
func testIdentityPubkey(name string) string {
	pub := ed25519.NewKeyFromSeed(testIdentitySeed(name)).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// testIdentitySigner 返回按 name 签 hello.auth 的签名器；actor 与 name 不一致时直接
// 失败，不退化成无认证 hello（与生产骨架的口径一致）。
func testIdentitySigner(name string) spv2.HelloAuthSigner {
	seed := testIdentitySeed(name)
	return func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("测试身份 %q 的连接声明了 actor %q：strict 下 from.id 必须等于连接身份", name, req.Actor.ID)
		}
		nonceRaw := make([]byte, testHelloNonceBytes)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig := spv2.SignHello(seed, name, nonce, ts)
		if sig == "" {
			return nil, fmt.Errorf("hello 签名失败：%q 的测试密钥种子不是 %d 字节", name, ed25519.SeedSize)
		}
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}, nil
	}
}

// enrollIdentity 把测试身份连同公钥登记进替身中心的名册（strict 入站验签要用）。
// 只登记名字与公钥：真实服务名不会被它覆盖（同名时以服务自己的注册为准）。
//
// 测试调用方扮演的是**门户**（替自己的主体签发令牌直调 decide），所以名片声明 portal：
// 第四步 D 收口起，普通服务自签的令牌不再构成能力（见 service.RequireCap 的直调口径）。
func (c *nativeTestCenter) enrollIdentity(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.cards[name]; ok {
		return
	}
	c.cards[name] = protocol.ServiceCard{
		Name: name, Addr: testIdentityPlaceholderAddr, Pubkey: testIdentityPubkey(name),
		Description:  "测试调用方身份（占位地址，不可投递）",
		Capabilities: []string{protocol.CapPortal},
	}
}

// dialIdentity 以 name 的身份连接 addr：hello 用该身份的密钥签名，
// 之后这条连接上的帧都必须以 name 为 from.id（strict 的同一口径）。
func dialIdentity(t *testing.T, addr, name string) *spv2.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(testIdentitySigner(name)))
	if err != nil {
		t.Fatalf("以 %q 身份连接 %s 失败: %v", name, addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// testCapabilityToken 用 name 自己的签名密钥签一枚能力令牌（10 分钟）。
// role / caps 由用例给：owner + approve 是放行路径，guest（caps 为空）与
// 别的签发者是拒绝路径。签发者必须已在名册里（骨架用它的公钥验签）。
func testCapabilityToken(t *testing.T, name, role string, caps []string) string {
	t.Helper()
	token, err := protocol.SignCapability(testIdentitySeed(name), protocol.CapabilityClaims{
		V: 1, Iss: name, Sub: "owner:" + name, Role: role,
		Caps: caps, Exp: time.Now().Add(10 * time.Minute).Unix(), Jti: spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("签发 %q 的能力令牌失败: %v", name, err)
	}
	return token
}

// approveToken 是 name 自签的 approve 令牌（第四步 D3-1b 的裁决凭据）。
func approveToken(t *testing.T, name string) string {
	t.Helper()
	return testCapabilityToken(t, name, protocol.RoleOwner, []string{protocol.CapApprove})
}
