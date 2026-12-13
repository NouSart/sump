package tests

// 连接认证测试助手（第四步 B5c-3b）：为测试客户端生成签名密钥、把公钥登记进假设置中心，
// 并以登记身份签名 hello 连接被测的 reasoner。
//
// 为什么需要：strict 下骨架用名册里该名字的公钥验 hello，通过后连接身份生效、帧的
// from.id 必须等于它。测试不能再「裸拨号 + 在帧里自称 from」；一条连接的身份在握手时
// 确定，所以每个 from 都有自己的一条签名连接（见 dialAs）。
//
// 名册广播是异步的：登记完公钥不等于对端名册里已经有它（对端按 fail-closed 拒握手）。
// 所以「等对端名册出现该身份」这件事统一交给共享助手 authtest.DialUntilKnown——它是
// 测试侧对可观察前置条件的有界等待，不是生产骨架里的名册等待。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/server"
	"github.com/NouSart/sump/service/authtest"
	"github.com/NouSart/sump/spv2"
)

const (
	// testHelloNonceBytes 是 hello.auth.nonce 的随机字节数（协议规定 16 字节随机数的 base64url）。
	testHelloNonceBytes = 16
	// testHandshakeWait 是**单次** hello 调用的上限。
	testHandshakeWait = 5 * time.Second
	// testDialWait 是「等对端名册里出现该身份」的上限，**明确小于**本包用例的整体超时
	// （10~15 秒），留出时间给断言与清理；真正的重试语义与期限在 authtest.DialUntilKnown 里。
	testDialWait = 8 * time.Second
)

// testAuthSeeds 是包内测试身份的 Ed25519 种子（进程内缓存，不落盘）。
var testAuthSeeds = struct {
	mu sync.Mutex
	m  map[string][]byte
}{m: map[string][]byte{}}

// testAuthCenters 是当前用例里活跃的假设置中心：登记测试身份时逐个补进名册。
// 用例结束由 startStubCenter 的 cleanup 摘掉，避免污染后续用例。
var testAuthCenters = struct {
	mu sync.Mutex
	m  map[*stubCenter]bool
}{m: map[*stubCenter]bool{}}

// registerAuthCenter 登记一个活跃的假设置中心，返回摘除函数（供 t.Cleanup）。
func registerAuthCenter(sc *stubCenter) func() {
	testAuthCenters.mu.Lock()
	testAuthCenters.m[sc] = true
	testAuthCenters.mu.Unlock()
	return func() {
		testAuthCenters.mu.Lock()
		delete(testAuthCenters.m, sc)
		testAuthCenters.mu.Unlock()
	}
}

// testSeed 返回 name 的签名密钥种子：首次使用时生成，之后同一进程内复用。
func testSeed(name string) []byte {
	testAuthSeeds.mu.Lock()
	defer testAuthSeeds.mu.Unlock()
	if seed, ok := testAuthSeeds.m[name]; ok {
		return seed
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		panic(fmt.Sprintf("生成测试身份 %q 的签名密钥失败: %v", name, err))
	}
	testAuthSeeds.m[name] = seed
	return seed
}

// testPubkey 返回 name 对应的验签公钥（32 字节、无填充 base64url）。
func testPubkey(name string) string {
	pub := ed25519.NewKeyFromSeed(testSeed(name)).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// testSigner 返回以 name 身份签 hello 的签名器。
// actor 与 name 不一致时直接失败：绝不降级成「不带认证的 hello」。
func testSigner(name string) spv2.HelloAuthSigner {
	return func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("身份 %q 的连接声明 actor=%q：strict 下 from.id 必须等于连接身份", name, req.Actor.ID)
		}
		nonceRaw := make([]byte, testHelloNonceBytes)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig := spv2.SignHello(testSeed(name), name, nonce, ts)
		if sig == "" {
			return nil, fmt.Errorf("hello 签名失败：%q 的签名密钥种子不是 %d 字节", name, ed25519.SeedSize)
		}
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}, nil
	}
}

// enrollIdentity 把 name 的公钥补进所有活跃假设置中心的名册（已有名片保留地址与 method）。
func enrollIdentity(name string) {
	pub := testPubkey(name)
	testAuthCenters.mu.Lock()
	centers := make([]*stubCenter, 0, len(testAuthCenters.m))
	for sc := range testAuthCenters.m {
		centers = append(centers, sc)
	}
	testAuthCenters.mu.Unlock()
	for _, sc := range centers {
		sc.enrollIdentity(name, pub)
	}
}

// dialAs 以 name 身份连接 addr（目标服务名 target），返回完成握手的客户端。
//
// 先登记公钥再拨号：strict 对端要在自己的名册里查到 name 的公钥才验得过 hello。
// 名册广播是异步的，所以整段经 authtest.DialUntilKnownCtx 包一层——它**只**等
// 「对端名册里出现该身份」这一个可观察前置条件（回执里带「名册里没有」那段理由），
// 签名不匹配等其它拒绝立即失败；不放宽断言、也不重试业务调用。
//
// 只用于「本测试自己登记的身份」：拒绝为预期的用例不要走这里（那会把明确的拒绝变成
// 延迟后的失败），用 authtest.DialOnce 或裸 spv2.Dial。
func dialAs(t *testing.T, ctx context.Context, addr, target, name string) *spv2.Client {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	// 期限小于用例整体超时：等不到就带着最后一次原始错误（含尝试次数 / 耗时）失败。
	dctx, dcancel := context.WithTimeout(ctx, testDialWait)
	defer dcancel()
	c, err := authtest.DialUntilKnownCtx(dctx, func() (*spv2.Client, error) {
		// 每次重试都重新登记一次：假中心的名册广播是「先拍快照、后异步发送」，
		// 先拍快照的旧广播可能覆盖掉刚补的公钥；重新广播能让名册收敛到最后状态。
		enrollIdentity(name)
		c, err := spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(testSigner(name)))
		if err != nil {
			return nil, err
		}
		hctx, cancel := context.WithTimeout(ctx, testHandshakeWait)
		defer cancel()
		if _, herr := c.Hello(hctx, spv2.ServiceRef(name), spv2.ServiceRef(target)); herr != nil {
			_ = c.Close()
			return nil, herr
		}
		return c, nil
	})
	if err != nil {
		t.Fatalf("以 %q 身份连接 %s（目标 %q）握手失败: %v", name, addr, target, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// testAdminToken 用测试身份 issuer 的私钥签一条含 admin 能力的 owner 令牌（10 分钟）。
//
// 第四步 C 起各服务的 configure 只接受「持 admin 能力的调用方」或「设置中心自己的连接身份」；
// 第四步 E3 起 admin 令牌还要求签发者是门户（名册名片声明 portal）。测试以 from=test 下发
// 设置时必须带上这样一条令牌。issuer 的公钥与 portal 标签由 dialAs 登记进名册
// （dialAs 每次重试都重新广播一次），被测 reasoner 据此验签与核对签发者。
func testAdminToken(t *testing.T, issuer string) string {
	t.Helper()
	token, err := protocol.SignCapability(testSeed(issuer), protocol.CapabilityClaims{
		V: 1, Iss: issuer, Sub: "owner:reasoner-test", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapAdmin},
		Exp:  time.Now().Add(10 * time.Minute).Unix(),
		Jti:  spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("用 %q 的密钥签发管理令牌失败: %v", issuer, err)
	}
	return token
}

// testEnrollFile 写一个测试用注册令牌文件：假设置中心不校验令牌，但被测服务要按
// 严格模式的启动口径读到非空令牌（配置了 EnrollFile 却读不到会启动失败）。
func testEnrollFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "enroll.token")
	if err := os.WriteFile(path, []byte("s4b-strict-test-token"), 0o600); err != nil {
		t.Fatalf("写注册令牌文件失败: %v", err)
	}
	return path
}

// strictConfig 把测试里的 reasoner 配置收敛到严格鉴权口径：显式 strict、只放内存的
// 签名密钥、指向临时文件的注册令牌（假设置中心不校验令牌，但配置了就要能读到）。
func strictConfig(t *testing.T, cfg server.Config) server.Config {
	t.Helper()
	cfg.AuthMode = "strict"
	if cfg.KeyFile == "" {
		cfg.KeyFile = "-"
	}
	if cfg.EnrollFile == "" {
		cfg.EnrollFile = testEnrollFile(t)
	}
	return cfg
}
