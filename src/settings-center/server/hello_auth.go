package server

// 设置中心的连接认证（第四步 B 的特殊接线）。
//
// 各服务用自己的 Ed25519 私钥给 hello.auth 签名，别的服务用名册里的公钥验签；
// 设置中心的问题是没有「持久名册」：它刚刚启动时谁都不认识。于是：
//
//   - 名册（hub）里已有该名字且登记了公钥 → 当场用名册公钥验签（重连走这条）；
//   - 名册里还没有该名字（服务首次注册 / 中心重启后第一次注册）→ spv2 已经做完
//     与名册无关的检查（字段完整、ts ±300 秒、nonce 去重），这里先记下这次 hello.auth，
//     等 register 到达时再用**注册载荷里的 pubkey** 验签（checkRegisterHelloAuth）。
//
// 为什么不能「没有公钥就拒」：register 帧排在 hello 之后，中心在 hello 时拿不到
// 载荷里的公钥，先拒就永远没人能完成第一次注册。名字所有权仍由注册令牌把关
// （A 步已做），公钥与连接的绑定由这里的 register 验签补上。
//
// 已知限制（如实记录，留给「默认严格」那一小步）：名册外的名字在完成 register 之前
// 只拿到一个「待验证」的连接身份；strict 下它的其它调用还没有被拒绝（管理面收口是
// C 步的能力令牌判定）。要彻底堵住这条缝，需要协议层把 hello.auth 与连接句柄一起
// 交给 verifier（spv2 当前没有这个钩子），不在本小步改协议。

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

const (
	// pendingHelloMaxPerName 是每个名字保留的待验证 hello.auth 条数上限：
	// 只需覆盖「刚连上、马上 register」的窗口；多留几条是为了容忍同一名字并发重连。
	pendingHelloMaxPerName = 8
	// pendingHelloMaxNames 是待验证名字的总数上限（有界缓存，防止对端用无限名字撑爆内存）。
	pendingHelloMaxNames = 512
	// pendingHelloTTL 是待验证 hello.auth 的保留时长：ts 窗口只有 ±300 秒，
	// 过了这个时长还没 register 的 hello 不可能再用来注册。
	pendingHelloTTL = 10 * time.Minute
)

// pendingHelloAuth 是一次尚未与公钥绑定的 hello 认证。
type pendingHelloAuth struct {
	auth spv2.HelloAuth
	at   time.Time
}

// verifyHelloAuth 是 strict 模式下设置中心的 HelloAuthVerifier。
func (s *Server) verifyHelloAuth(req spv2.HelloRequest) (string, bool) {
	auth := req.Auth
	if auth == nil || auth.Name == "" {
		return "", false
	}
	// auth.name 必须等于这条连接声明的 actor 名（hello.actor 取首帧 from）。
	if req.Actor.ID != auth.Name {
		s.logger.Printf("拒绝连接认证：auth.name=%q 与声明的 actor=%q 不符", auth.Name, req.Actor.ID)
		return "", false
	}
	s.rememberHelloAuth(*auth)

	// 名册里已有公钥：当场验签（重连 / 已被别的路径登记过的名字）。
	if card, ok := s.hub.Lookup(auth.Name); ok && card.Pubkey != "" {
		pub, err := base64.RawURLEncoding.DecodeString(card.Pubkey)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			s.logger.Printf("拒绝连接认证：名册里 %q 的公钥不是 %d 字节 base64url", auth.Name, ed25519.PublicKeySize)
			return "", false
		}
		if !spv2.VerifyHello(pub, auth.Name, auth.Nonce, auth.TS, auth.Sig) {
			s.logger.Printf("拒绝连接认证：%q 的 hello 签名验不过", auth.Name)
			return "", false
		}
		return auth.Name, true
	}

	// 名册里还没有这个名字：真正的验签在 register 时用载荷里的 pubkey 完成。
	return auth.Name, true
}

// rememberHelloAuth 记下一次待验证的 hello.auth（有界 + 过期清理）。
func (s *Server) rememberHelloAuth(auth spv2.HelloAuth) {
	now := time.Now()
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.pendingHello == nil {
		s.pendingHello = map[string][]pendingHelloAuth{}
	}
	// 先清过期：窗口外的记录不能再用来注册，也不该只增不减。
	for name, list := range s.pendingHello {
		fresh := list[:0]
		for _, p := range list {
			if now.Sub(p.at) < pendingHelloTTL {
				fresh = append(fresh, p)
			}
		}
		if len(fresh) == 0 {
			delete(s.pendingHello, name)
			continue
		}
		s.pendingHello[name] = fresh
	}
	// 名字总数有上限：满了丢最旧的一条（注册会重连重来，不会因为丢记录而放行）。
	if _, ok := s.pendingHello[auth.Name]; !ok && len(s.pendingHello) >= pendingHelloMaxNames {
		oldestName, oldestAt := "", now
		for name, list := range s.pendingHello {
			at := list[len(list)-1].at
			if oldestName == "" || at.Before(oldestAt) {
				oldestName, oldestAt = name, at
			}
		}
		delete(s.pendingHello, oldestName)
	}
	list := append(s.pendingHello[auth.Name], pendingHelloAuth{auth: auth, at: now})
	if len(list) > pendingHelloMaxPerName {
		list = list[len(list)-pendingHelloMaxPerName:]
	}
	s.pendingHello[auth.Name] = list
}

// pendingHelloAuths 返回某个名字未过期的待验证 hello.auth 快照。
func (s *Server) pendingHelloAuths(name string) []spv2.HelloAuth {
	now := time.Now()
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	list := s.pendingHello[name]
	out := make([]spv2.HelloAuth, 0, len(list))
	for _, p := range list {
		if now.Sub(p.at) < pendingHelloTTL {
			out = append(out, p.auth)
		}
	}
	return out
}

// clearHelloAuths 清掉某个名字的待验证记录（register 成功后再也不需要）。
func (s *Server) clearHelloAuths(name string) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	delete(s.pendingHello, name)
}

// guardHandler 把「帧的 from 以连接身份为准」落实到中心的每个入站 method：
// 连接身份一旦由 hello 确立，后续帧的 from.id 必须等于它，才交给处理器。
//
// 顺序在中心自己的分派之前：call 回 permission_denied、event 丢弃并记日志，
// 处理器一次都不执行（零副作用）。连接身份取自 spv2 的 Call.Peer()——它在 hello
// 通过时写入、之后只读，帧里任何字段都改不了它；strict 下未经认证的连接（空身份）
// 同样在这里被拒，天然 fail closed。off 模式原样返回处理器，行为与接入认证之前一致。
func (s *Server) guardHandler(name string, h spv2.Handler) spv2.Handler {
	if s.authMode != AuthModeStrict {
		return h
	}
	return func(ctx context.Context, call *spv2.Call) error {
		peer := call.Peer()
		if peer == "" || call.Frame.From.ID != peer {
			if call.Frame.Type == spv2.TypeEvent {
				s.logger.Printf("丢弃 event %q：from.id=%q 与连接身份 %q 不一致", name, call.Frame.From.ID, peer)
				return nil
			}
			return call.ReplyError(spv2.CodePermissionDenied,
				fmt.Sprintf("from.id=%q 与连接身份 %q 不符，拒绝执行 %s", call.Frame.From.ID, peer, name), false, nil)
		}
		return h(ctx, call)
	}
}

// checkRegisterHelloAuth 在 strict 模式下把 register 与这条连接的 hello.auth 绑定：
// 用注册载荷里的 pubkey 验签，通过才算这条连接真的持有该名字的私钥。
//
// 非 strict 模式什么都不做（off 保持旧行为）。失败返回的错误由调用方转成 permission_denied；
// 所有检查都在名册 / 设置声明的任何改动之前。
func (s *Server) checkRegisterHelloAuth(reg protocol.RegisterPayload, call *spv2.Call) error {
	if s.authMode != AuthModeStrict {
		return nil
	}
	if reg.Pubkey == "" {
		return fmt.Errorf("strict 模式注册必须提交验签公钥 pubkey")
	}
	peer := call.Peer()
	if peer == "" || peer != reg.Name {
		return fmt.Errorf("连接身份 %q 与注册名 %q 不符", peer, reg.Name)
	}
	if call.Frame.From.ID != reg.Name {
		return fmt.Errorf("register 的 from.id=%q 与注册名 %q 不符", call.Frame.From.ID, reg.Name)
	}
	pub, err := base64.RawURLEncoding.DecodeString(reg.Pubkey)
	if err != nil {
		return fmt.Errorf("pubkey 不是无填充 base64url: %w", err)
	}
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("pubkey 应为 %d 字节，实际 %d 字节", ed25519.PublicKeySize, len(pub))
	}
	for _, a := range s.pendingHelloAuths(reg.Name) {
		if a.Name == reg.Name && spv2.VerifyHello(pub, a.Name, a.Nonce, a.TS, a.Sig) {
			return nil
		}
	}
	return fmt.Errorf("register 载荷里的 pubkey 与本次连接的 hello.auth 验签不符")
}
