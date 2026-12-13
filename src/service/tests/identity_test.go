package tests

// 严格模式测试助手（本包用例共用）。
//
// 注册鉴权的默认值已经是 strict（setting-center 的 -auth-mode 默认 strict，骨架的
// Config.AuthMode 默认 strict）：入站 hello 必须能用名册里的公钥验签，帧的 from.id 还要
// 等于连接身份。所以这里不再允许「裸拨号 + 在帧里自称 from」：
//
//   - 替身中心（stubCenter）自己也持有一把密钥，并把公钥写进 settings-center 名片——
//     用例以 settings-center 身份连骨架时用它签名（configure 下发走的就是这条路）；
//   - 其它身份（探针 / 调用方）先 PutCard 把公钥登记进替身中心名册，等骨架收到名册后再连。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strconv"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// identityNonceBytes 是 hello.auth.nonce 的随机字节数（协议规定 16 字节的 base64url）。
const identityNonceBytes = 16

// testIdentity 是测试用签名身份（32 字节种子 + base64url 公钥）。
type testIdentity struct {
	seed []byte
	pub  string
}

// newSignedIdentity 生成一把测试身份。
func newSignedIdentity(t *testing.T) *testIdentity {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试身份失败: %v", err)
	}
	return &testIdentity{seed: priv.Seed(), pub: base64.RawURLEncoding.EncodeToString(pub)}
}

// signer 返回按 name 签 hello.auth 的客户端选项：strict 下 name 必须等于帧的 from.id。
func (id *testIdentity) signer(name string) spv2.ClientOption {
	return spv2.WithHelloAuthSigner(func(spv2.HelloRequest) (*spv2.HelloAuth, error) {
		nonceRaw := make([]byte, identityNonceBytes)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, err
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: spv2.SignHello(id.seed, name, nonce, ts)}, nil
	})
}

// dialSigned 以 id 的 name 身份连 addr（测试结束自动关闭）。
func dialSigned(t *testing.T, addr, name string, id *testIdentity) *spv2.Client {
	t.Helper()
	c, err := spv2.Dial(t.Context(), addr, id.signer(name))
	if err != nil {
		t.Fatalf("以 %q 的身份连接 %s 失败: %v", name, addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// centerIdentity 返回替身中心自己的测试身份（公钥已写进它的 settings-center 名片）。
func centerIdentity(sc *stubCenter) *testIdentity {
	return &testIdentity{seed: sc.selfSeed, pub: sc.selfPub}
}

// dialAsCenter 以 settings-center 身份连骨架：用例替身中心「下发 configure」就走这条路。
func dialAsCenter(t *testing.T, sc *stubCenter, addr string) *spv2.Client {
	t.Helper()
	return dialSigned(t, addr, "settings-center", centerIdentity(sc))
}

// dialAsProbe 以 name 身份连骨架：先把 name 的公钥登记进替身中心的名册，
// 等骨架收到名册（否则 strict 下它会因为「名册里没有该名字的公钥」拒绝握手）。
func dialAsProbe(t *testing.T, sc *stubCenter, s *service.Service, name string) *spv2.Client {
	t.Helper()
	id := newSignedIdentity(t)
	sc.PutCard(protocol.ServiceCard{Name: name, Addr: "ws://127.0.0.1:1/spv2", Pubkey: id.pub})
	waitRosterPubkey(t, s, name, id.pub)
	return dialSigned(t, s.WsURL(), name, id)
}

// waitRosterPubkey 等骨架名册里出现该名字且公钥一致。
func waitRosterPubkey(t *testing.T, s *service.Service, name, pub string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, card := range s.Roster() {
			if card.Name == name && card.Pubkey == pub {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("名册里等不到 %q 的公钥（strict 入站验签要用它）: %+v", name, s.Roster())
}
