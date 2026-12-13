package tests

// 严格鉴权（默认 strict）下的测试身份助手。
//
// 被测 files 服务用名册里的公钥验入站 hello，帧的 from.id 必须等于连接身份；
// 测试客户端因此需要一把身份密钥、名册里带公钥的名片，并按这个身份签名的连接。
// 身份密钥由名字确定性派生，替身中心的名片与客户端签名器共用这一份——「谁连接、
// 谁发帧」是同一件事，不再出现随便自称 from 的写法。
//
// 替身中心不校验注册令牌，所以服务的 EnrollFile 留空；真设置中心的严格注册
// （引导令牌 + 公钥上报）由基础模块的 service/authtest 覆盖，不在这里重复。

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"time"

	"github.com/NouSart/sump/files/server"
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
	sum := sha256.Sum256([]byte("sump-files-test-identity/" + name))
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

// testAuthConfig 把测试服务的入站认证钉在 strict，并让签名密钥只放内存
// （KeyFile 留空会往 data/keys/files.key 落盘，测试不该写仓库目录）。
func testAuthConfig(cfg server.Config) server.Config {
	cfg.AuthMode = "strict"
	cfg.KeyFile = "-"
	return cfg
}

// testCapabilityToken 用 name 自己的签名密钥签一枚能力令牌（10 分钟）。
// role / caps 由用例给：owner + files.write 是放行路径，guest（caps 为空）与
// 别的签发者是拒绝路径。签发者必须已登记进名册，否则骨架验签时就拒（名册没有公钥）。
//
// 不带 *testing.T：令牌是测试客户端每次拨号都要带的东西，助手统一从这里取；
// 签不出来直接 panic，绝不把「签不出令牌」悄悄降级成「没带令牌」。
func testCapabilityToken(name, role string, caps []string) string {
	token, err := protocol.SignCapability(testIdentitySeed(name), protocol.CapabilityClaims{
		V: 1, Iss: name, Sub: "owner:" + name, Role: role,
		Caps: caps, Exp: time.Now().Add(10 * time.Minute).Unix(), Jti: spv2.NewID(),
	})
	if err != nil {
		panic("签发 " + name + " 的能力令牌失败: " + err.Error())
	}
	return token
}

// filesWriteToken 是 name 自签的 files.write 令牌（第四步 D3-1b 的放行凭据）。
func filesWriteToken(name string) string {
	return testCapabilityToken(name, protocol.RoleOwner, []string{protocol.CapFilesWrite})
}
