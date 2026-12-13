package server

// 严格鉴权（默认 strict）下的测试身份助手。
//
// 被测 mcp 用名册里的公钥验入站 hello，帧的 from.id 必须等于连接身份；测试客户端
// 因此需要一把身份密钥、名册里带公钥的名片，并按这个身份签名的连接。身份密钥由
// 名字确定性派生，替身名册与客户端签名器共用这一份——「谁连接、谁发帧」是同一件事，
// 不再出现随便自称 from 的写法。
//
// 起真设置中心的跨服务测试用基础模块的 service/authtest；这里只服务 mcp 自己的
// 进程内替身（newNativePeer / startGatewayCaptured）。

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

// testCallerIdentities 是会直接连 mcp 的 /spv2 发帧的测试身份：名册里必须有它们的
// 公钥，否则 strict 入站验签拿不到身份。真实服务名（timer / reasoner / origin 等）
// 若测试自带名片，就沿用那张名片（只补公钥），不会被占位名片覆盖。
var testCallerIdentities = []string{
	"probe", "probe-schema", "timer", "reasoner", "memory", "origin", "settings-center",
}

// testIdentitySeed 返回测试身份的确定性 Ed25519 种子：名字不同即身份不同，
// 同一名字在多次连接之间保持一致（名册公钥与签名必须对得上）。
func testIdentitySeed(name string) []byte {
	sum := sha256.Sum256([]byte("sump-mcp-test-identity/" + name))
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

// hasCapability 判断名片的能力标签里有没有 want（只增不重的辅助）。
func hasCapability(caps []string, want string) bool {
	for _, got := range caps {
		if got == want {
			return true
		}
	}
	return false
}

// testRoster 把用例给的名册补成 strict 口径：每张名片带上该名字的测试公钥，
// 并给会连 mcp 的测试身份补一张带公钥的占位名片（已存在则不重复）。
func testRoster(cards []protocol.ServiceCard) protocol.RosterPayload {
	seen := make(map[string]bool, len(cards)+len(testCallerIdentities))
	out := make([]protocol.ServiceCard, 0, len(cards)+len(testCallerIdentities))
	for _, card := range cards {
		if card.Pubkey == "" {
			card.Pubkey = testIdentityPubkey(card.Name)
		}
		// 进程内替身（reasoner / timer / origin …）在这些用例里扮演的是**入口**：
		// 它们替自己的主体签发能力令牌直调 mcp 的导入方法，所以名片声明 portal
		// （第四步 D 收口起，普通服务自签的令牌不构成能力，见 service.RequireCap）。
		if !hasCapability(card.Capabilities, protocol.CapPortal) {
			card.Capabilities = append(card.Capabilities, protocol.CapPortal)
		}
		seen[card.Name] = true
		out = append(out, card)
	}
	for _, name := range testCallerIdentities {
		if seen[name] {
			continue
		}
		out = append(out, protocol.ServiceCard{
			Name: name, Addr: testIdentityPlaceholderAddr, Pubkey: testIdentityPubkey(name),
			Description: "测试调用方身份（占位地址，不可投递）",
			// 测试调用方扮演门户（替自己的主体签发令牌直调 mcp 的导入方法）：
			// 第四步 D 收口起，普通服务自签的令牌不构成能力（见 service.RequireCap）。
			Capabilities: []string{protocol.CapPortal},
		})
	}
	return protocol.RosterPayload{Services: out, Revision: 1}
}

// testIdentityAdminToken 用测试身份 issuer 的私钥签一条含 admin 能力的 owner 令牌（10 分钟）。
//
// 第四步 C 起各服务的 configure 只接受「持 admin 能力的调用方」或「设置中心自己的连接身份」；
// 进程内替身名册里的中心名片是占位地址（testIdentityPlaceholderAddr），服务反查不到
// 「谁是中心」，所以以 settings-center 身份发 configure 时要带这条令牌（名册里有它的公钥）。
func testIdentityAdminToken(t *testing.T, issuer string) string {
	t.Helper()
	token, err := protocol.SignCapability(testIdentitySeed(issuer), protocol.CapabilityClaims{
		V: 1, Iss: issuer, Sub: "owner:mcp-test", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapAdmin},
		Exp:  time.Now().Add(10 * time.Minute).Unix(),
		Jti:  spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("用 %q 的密钥签发管理令牌失败: %v", issuer, err)
	}
	return token
}

// testIdentityShellToken 用测试身份 identity 的私钥签一条含 shell 能力的 owner 令牌（10 分钟）。
//
// 第四步 D 起 mcp 的各个导入方法在协议入口要求 shell 能力（它们会调用远端 MCP 工具）。
// 入口服务替自己的主体调用时，令牌的签发者就是它**自己的连接身份**——测试客户端以某个
// 身份连接，就用那个身份的密钥签，令牌既合法也不需要伪造别人的身份。
func testIdentityShellToken(t *testing.T, identity string) string {
	t.Helper()
	token, err := protocol.SignCapability(testIdentitySeed(identity), protocol.CapabilityClaims{
		V: 1, Iss: identity, Sub: "owner:" + identity, Role: protocol.RoleOwner,
		Caps: []string{protocol.CapShell},
		Exp:  time.Now().Add(10 * time.Minute).Unix(),
		Jti:  spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("用 %q 的密钥签发 shell 令牌失败: %v", identity, err)
	}
	return token
}

// dialIdentity 以 name 的身份连接 addr：hello 用该身份的密钥签名，
// 之后这条连接上的帧都必须以 name 为 from.id（strict 的同一口径）。
func dialIdentity(t *testing.T, addr, name string) *spv2.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(testIdentitySigner(name)))
	if err != nil {
		t.Fatalf("以 %q 身份连接 %s 失败: %v", name, addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}
