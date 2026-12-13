package service

// 严格鉴权下的测试助手（本包 in-package 用例共用）。
//
// 默认 AuthMode 已经是 strict（见 auth.go 的 DefaultAuthMode）：入站 hello 必须用名册里的
// 公钥验签、出站连接要用自己的私钥签名。这里给测试提供两件夹具：
//
//   - testIdentity：一把按名字签 hello 的测试身份，给裸 spv2 客户端用；
//   - registerSkeleton / trustSkeleton：把骨架自己的公钥互相登记进名册，
//     让「骨架 → 骨架」的调用在 strict 下能验签（调用方不再需要每个用例手写名册样板）。
//
// 只补身份，不改任何断言语义：帧的 from.id 仍是各用例原来的名字，连接也仍是原来那条。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

// testIdentity 是测试用签名身份（32 字节种子 + 32 字节公钥的 base64url）。
type testIdentity struct {
	seed []byte
	pub  string
}

// newTestIdentity 生成一把测试身份。
func newTestIdentity(t *testing.T) *testIdentity {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试身份失败: %v", err)
	}
	return &testIdentity{seed: priv.Seed(), pub: base64.RawURLEncoding.EncodeToString(pub)}
}

// signer 返回按 name 签 hello.auth 的客户端选项。
// strict 下连接身份取首帧 from.id，所以 name 必须与用例帧里的 from.id 一致。
func (id *testIdentity) signer(name string) spv2.ClientOption {
	return spv2.WithHelloAuthSigner(func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("测试身份 %q 的连接声明的 actor 是 %q：strict 下两者必须一致", name, req.Actor.ID)
		}
		nonceRaw := make([]byte, helloNonceBytes)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig := spv2.SignHello(id.seed, name, nonce, ts)
		if sig == "" {
			return nil, fmt.Errorf("hello 签名失败：%q 的种子不是 %d 字节", name, ed25519.SeedSize)
		}
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}, nil
	})
}

// trustKey 把 name 的公钥写进服务名册（strict 入站验签用；已有字段原样保留）。
func trustKey(s *Service, name, pub string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	card := s.roster[name]
	card.Name = name
	card.Pubkey = pub
	s.roster[name] = card
}

// trustSkeleton 让 to 的名册认识 from 的公钥：strict 下 from 的出站 hello 才验得过。
// 公钥取 from 自己的签名密钥（KeyFile 为空时落在 data/keys/<名字>.key，与运行时一致）。
func trustSkeleton(t *testing.T, to, from *Service) {
	t.Helper()
	pub := from.PublicKey()
	if pub == "" {
		t.Fatalf("骨架 %q 取不到签名公钥，无法登记进 %q 的名册", from.cfg.Name, to.cfg.Name)
	}
	trustKey(to, from.cfg.Name, pub)
}

// skeletonSet 是一个测试里起过的骨架集合。
type skeletonSet struct {
	mu   sync.Mutex
	svcs []*Service
}

// testSkeletons 按测试记账：同一用例里起的骨架两两登记公钥，
// 于是「谁先谁后 / 谁调谁」都不必在每个用例里重复。
var testSkeletons sync.Map // *testing.T → *skeletonSet

// registerSkeleton 记下本测试的一个骨架，并把它与已出现的骨架互相登记公钥。
func registerSkeleton(t *testing.T, s *Service) {
	t.Helper()
	v, loaded := testSkeletons.LoadOrStore(t, &skeletonSet{})
	set := v.(*skeletonSet)
	if !loaded {
		t.Cleanup(func() { testSkeletons.Delete(t) })
	}
	set.mu.Lock()
	set.svcs = append(set.svcs, s)
	all := append([]*Service(nil), set.svcs...)
	set.mu.Unlock()
	for _, to := range all {
		for _, from := range all {
			if to != from {
				trustKey(to, from.cfg.Name, from.PublicKey())
			}
		}
	}
}

// dialAsTest 以 identity 的 name 身份连接 /spv2（strict：hello 带签名）；
// 调用方负责先把该名字的公钥登记进对端名册（trustSkeleton / trustKey）。
// 测试结束自动关闭。
func dialAsTest(t *testing.T, url, name string, id *testIdentity) *spv2.Client {
	t.Helper()
	c, err := spv2.Dial(t.Context(), url, id.signer(name))
	if err != nil {
		t.Fatalf("以 %q 的身份连接 %s 失败: %v", name, url, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}
