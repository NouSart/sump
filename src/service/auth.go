package service

// 连接认证（第四步 B）：签名密钥、hello 验签、连接身份与调用方身份。
//
// 与 spv2 的分工：spv2 只做与名册无关的检查（auth 四个字段完整、ts ±300 秒、
// nonce 在 10 分钟内没出现过），并把请求交给这里注入的 verifier。本文件负责
// 与「本服务私钥 + 名册」有关的部分：
//
//   - 启动时加载 / 生成 data/keys/<服务名>.key（32 字节 Ed25519 种子，无填充 base64url）；
//   - 骨架发起的每一条连接（设置中心连接 + 连接池拨号）都给 hello.auth 签名；
//   - 入站连接用名册里 auth.name 的公钥验签，通过后连接身份 = 该名字；
//   - strict 下入站帧的 from.id 必须等于连接身份，调用方身份统一经 s.Caller 取。
//
// 默认口径是 strict（DefaultAuthMode）：入站连接必须带可验签的 hello.auth。
// off 只能显式指定，仅供本地调试（启动日志会打警告），不是部署形态。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// 入站连接认证的两种模式。
const (
	// AuthModeOff 不验 hello 签名（仅供本地调试，启动日志会打警告）：帧里的 from 仍是
	// 发送方自称，s.Caller 只把 from.id 转出来并标明未认证。
	// 注意它只关掉「连接身份」这一层：帧带的能力令牌（cap）在两种模式下都必须验得过
	// （坏令牌是攻击，不是"没有令牌"，见 guardHandler）。
	AuthModeOff = "off"
	// AuthModeStrict 要求每条入站连接都带可验签的 hello.auth，通过后连接身份生效，
	// 且帧的 from.id 必须等于连接身份（否则 call 回 permission_denied、event 丢弃）。
	AuthModeStrict = "strict"
	// DefaultAuthMode 是入站认证的默认口径：strict。off 只能显式指定。
	DefaultAuthMode = AuthModeStrict
)

// helloNonceBytes 是 hello.auth.nonce 的随机字节数（协议规定 16 字节随机数的 base64url）。
const helloNonceBytes = 16

// ErrPeerKeyNotInRosterText 是「名册里还没有这个连接身份的公钥」这段文本，也就是 fail-closed
// 那个可观察信号：名册（及其异步广播）还没到位时，握手一定被拒。
//
// 它同时出现在**服务端日志**和**给客户端的拒绝回执**里，而且是同一段文本（见 verifyHelloAuth
// 的「只说一种理由」口径）：骨架只对「名册里还没有公钥」这一种拒绝把理由带回线上，签名不匹配
// 等其它拒绝仍用 spv2 的默认笼统文案。测试助手（service/authtest.DialUntilKnown）据此区分
// 「名册还没到，等一等」与「真的被拒了」——所以这段文本只许用在这一个理由上。
//
// 连接池只识别握手回执中的结构化原因，不匹配这段提示文字。
const ErrPeerKeyNotInRosterText = "名册里没有"

const reasonPeerKeyNotInRoster = "peer_key_not_in_roster"

// keyFileName 返回本服务的签名密钥文件路径：Config.KeyFile 优先，
// 空 = data/keys/<服务名>.key；"-" 表示只放内存（ensureSigningKey 里单独处理）。
func (s *Service) keyFileName() string {
	if s.cfg.KeyFile != "" {
		return s.cfg.KeyFile
	}
	return filepath.Join("data", "keys", s.cfg.Name+".key")
}

// ensureSigningKey 加载或生成签名密钥（幂等；成功后缓存，运行期只读）。
//
// 文件的生成规则：不存在就生成一对 Ed25519 密钥，私钥以 32 字节种子、无填充
// base64url 存进文件；存在就读取——内容不是 32 字节种子时启动失败，绝不静默
// 重新生成（重新生成会让名册里登记的公钥对不上，等于悄悄换了一把身份）。
func (s *Service) ensureSigningKey() error {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if s.keyReady {
		return nil
	}
	seed, pub, err := s.loadOrCreateKey()
	if err != nil {
		return err
	}
	s.keySeed, s.keyPub, s.keyReady = seed, pub, true
	return nil
}

// loadOrCreateKey 读取或生成私钥种子，并返回对应的 base64url 公钥。
func (s *Service) loadOrCreateKey() ([]byte, string, error) {
	path := s.keyFileName()
	if path == "-" {
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return nil, "", fmt.Errorf("生成签名密钥失败: %w", err)
		}
		return seed, publicKeyB64(seed), nil
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		text := strings.TrimSpace(string(raw))
		seed, derr := base64.RawURLEncoding.DecodeString(text)
		if derr != nil {
			return nil, "", fmt.Errorf("签名密钥文件 %s 不是无填充 base64url: %w", path, derr)
		}
		if len(seed) != ed25519.SeedSize {
			return nil, "", fmt.Errorf("签名密钥文件 %s 应为 %d 字节种子，实际 %d 字节", path, ed25519.SeedSize, len(seed))
		}
		return seed, publicKeyB64(seed), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, "", fmt.Errorf("读签名密钥文件 %s 失败: %w", path, err)
	}

	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, "", fmt.Errorf("生成签名密钥失败: %w", err)
	}
	text := base64.RawURLEncoding.EncodeToString(seed)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", fmt.Errorf("创建签名密钥目录 %s 失败: %w", dir, err)
	}
	// 权限口径与引导材料一致：目录 0700、文件 0600。Windows 上 os.Chmod 只能
	// 切换只读位、设置不了 ACL（见 AGENTS.md 的部署前提）：这里不做有风险的权限改动，
	// 只打一行提示，别让人误以为已经按账户收口了。
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return nil, "", fmt.Errorf("写签名密钥文件 %s 失败: %w", path, err)
	}
	if runtime.GOOS == "windows" {
		s.logger.Printf("已生成签名密钥 %s（Windows 上 os.Chmod 只能设置只读位、未设置 ACL：请确认该文件仅本机当前用户可读）", path)
	} else {
		s.logger.Printf("已生成签名密钥 %s", path)
	}
	return seed, publicKeyB64(seed), nil
}

// publicKeyB64 返回种子对应的 Ed25519 公钥（32 字节，无填充 base64url）。
func publicKeyB64(seed []byte) string {
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// PublicKey 返回本服务的验签公钥（32 字节、无填充 base64url）。
//
// 密钥在 Start 时加载；这里也允许按需加载（New 之后、Start 之前的测试与工具
// 也能拿到公钥）。加载失败返回空串并记日志——空公钥在 strict 名册里必然验不过，
// 不会退化成「没有公钥也放行」。
func (s *Service) PublicKey() string {
	if err := s.ensureSigningKey(); err != nil {
		s.logger.Printf("%s: 加载签名密钥失败: %v", s.cfg.Name, err)
		return ""
	}
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	return s.keyPub
}

// PrivateKeySeed 返回本服务签名密钥的种子副本（32 字节 Ed25519 seed）。
//
// 为什么要有这个入口：服务自己签发能力令牌（qq 按发言者签 owner / guest、门户按登录态签
// owner）用的必须是**和 hello 同一把**私钥——名册里登记的公钥只对应这一把，换一把签出来的
// 令牌谁也验不过。此前只有 PublicKey()，`-key -`（只放内存）时没有文件可读，签发方只能
// 复刻密钥文件路径口径，等于在同一件事上留了第二份真相。
//
// 返回的是副本：调用方改了也不会影响本服务后续的 hello 签名与公钥。种子是凭据，
// 调用方不得写进日志、错误信息、事件或任何落盘材料；这里自己也不打印。
// 密钥在 Start 时加载；New 之后、Start 之前也允许按需加载（测试与工具可用）。
func (s *Service) PrivateKeySeed() ([]byte, error) {
	if err := s.ensureSigningKey(); err != nil {
		return nil, fmt.Errorf("加载签名密钥失败: %w", err)
	}
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	return append([]byte(nil), s.keySeed...), nil
}

// signHello 是骨架出站连接的 HelloAuthSigner：用本服务私钥签 hello.auth。
//
// nonce 每次握手现生成（16 字节随机数的 base64url），ts 取当前 Unix 秒；
// 签名对象由 spv2.HelloSignBytes 唯一给出（name || 0x00 || nonce || 0x00 || ts）。
// 任何失败都返回错误——spv2 会让握手失败，绝不退化成「不带 auth 的 hello」。
func (s *Service) signHello(_ spv2.HelloRequest) (*spv2.HelloAuth, error) {
	if err := s.ensureSigningKey(); err != nil {
		return nil, fmt.Errorf("加载签名密钥失败: %w", err)
	}
	s.keyMu.Lock()
	seed := append([]byte(nil), s.keySeed...)
	s.keyMu.Unlock()

	nonceRaw := make([]byte, helloNonceBytes)
	if _, err := rand.Read(nonceRaw); err != nil {
		return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	name := s.cfg.Name
	sig := spv2.SignHello(seed, name, nonce, ts)
	if sig == "" {
		return nil, fmt.Errorf("hello 签名失败：签名密钥种子不是 %d 字节", ed25519.SeedSize)
	}
	return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}, nil
}

// verifyHelloAuth 是骨架入站连接的 HelloAuthReasonVerifier：用名册里 auth.name 的公钥验签。
//
// 校验口径（其它检查由 spv2 先做）：
//  1. auth.name 必须等于这条连接声明的 actor 名（hello.actor.id）；
//  2. 名册里必须有这个名字且登记了公钥——本服务刚启动、名册尚未包含该名字时拒绝
//     （fail closed：没有公钥就没有身份，不猜）；
//  3. VerifyHello 通过才返回连接身份。
//
// 拒绝时**只说一种理由**：名册里还没有这个身份的公钥（ErrPeerKeyNotInRosterText）。这是
// 唯一一种「等一等就会好」的拒绝（名册广播是异步的），客户端据此能判断该重试而不是去查密钥；
// 其它拒绝（hello.auth 缺失 / 身份不符 / 公钥格式坏 / 签名验不过）一律不给理由，由 spv2 回
// 默认的笼统文案——签名不匹配与「还没登记」在线上必须长得不一样，但也不给攻击者更多区分信息。
// 错误码始终是 permission_denied，接收端立即关闭连接。是否再尝试握手由调用端判断。
func (s *Service) verifyHelloAuth(req spv2.HelloRequest) (string, *spv2.Error) {
	auth := req.Auth
	if auth == nil || auth.Name == "" {
		s.logger.Printf("%s: 拒绝连接认证：hello.auth 缺失", s.cfg.Name)
		return "", nil
	}
	if req.Actor.ID != auth.Name {
		s.logger.Printf("%s: 拒绝连接认证：auth.name=%q 与声明的 actor=%q 不符", s.cfg.Name, auth.Name, req.Actor.ID)
		return "", nil
	}
	s.mu.Lock()
	card, ok := s.roster[auth.Name]
	s.mu.Unlock()
	if !ok || card.Pubkey == "" {
		s.logger.Printf("%s: 拒绝连接认证：%s %q 的公钥", s.cfg.Name, ErrPeerKeyNotInRosterText, auth.Name)
		return "", spv2.ErrCode(spv2.CodePermissionDenied,
			fmt.Sprintf("%s %q 的公钥（名册广播是异步的，稍后重试即可）", ErrPeerKeyNotInRosterText, auth.Name),
			false, map[string]any{"reason": reasonPeerKeyNotInRoster})
	}
	pub, err := base64.RawURLEncoding.DecodeString(card.Pubkey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		s.logger.Printf("%s: 拒绝连接认证：名册里 %q 的公钥不是 %d 字节 base64url", s.cfg.Name, auth.Name, ed25519.PublicKeySize)
		return "", nil
	}
	if !spv2.VerifyHello(pub, auth.Name, auth.Nonce, auth.TS, auth.Sig) {
		s.logger.Printf("%s: 拒绝连接认证：%q 的 hello 签名验不过", s.cfg.Name, auth.Name)
		return "", nil
	}
	return auth.Name, nil
}

// Caller 是一次调用的调用方身份（骨架里取调用方身份的唯一点）。
//
// strict：ID 是连接身份（hello 验签通过的名字），Authenticated 为真；
// off：ID 仍是帧里自称的 from.id，Authenticated 为假——调用方不该把它当认证过的身份。
// 帧里自带的 authority 不在这里、也不被骨架采信。
//
// 能力令牌（第四步 D）：
//   - Token 是入站帧 cap 里那条令牌的原文（验签通过才有值），供本次调用逐跳透传——
//     中间服务不改写、不增权，下一跳照原样带上；
//   - Claims 是验签通过的载荷；帧不带 cap 时为 nil（行为与接入令牌之前一致）。
//
// 令牌无效的帧在守卫处就被拒（见 guardHandler），处理器不会执行，
// 所以处理器看到的 Claims 要么 nil、要么有合法令牌撑腰。
type Caller struct {
	ID            string
	Authenticated bool
	Token         string
	Claims        *protocol.CapabilityClaims
}

// Caller 返回这次调用的调用方身份与能力令牌；处理器统一从这里取，
// 不自己读 from / authority / 帧头 cap。
func (s *Service) Caller(call *spv2.Call) Caller {
	c, err := s.callerOf(call)
	if err != nil {
		// 守卫已经拒绝了坏令牌的调用，走到这里只可能是有人绕开守卫直接读帧：
		// 记一行日志并返回"没有能力"的身份，绝不放行。
		s.logger.Printf("%s: 能力令牌无效（调用方 %q），按无能力处理: %v", s.cfg.Name, c.ID, err)
	}
	return c
}

// guardHandler 在入站 method 之前做守卫（与 from 守卫同一处）：
//   - 调用必须来自真实入站连接（call 非 nil 且绑定服务端 conn）；不满足直接 permission_denied，不铸章、不调处理器；
//   - strict 下帧的 from.id 必须等于连接身份；不一致时 call 回 permission_denied、event 丢弃；
//   - 帧带 cap 时令牌必须验得过（strict 与 off 一致）：坏令牌是攻击，一律拒绝，
//     处理器不执行——「关掉连接认证」不等于「接受假令牌」。
//
// 全部通过后铸 InboundStamp 并经不可导出 context key 交付处理器：strict 记已验签 peer，off 只记未认证自称。
// off 模式且不带 cap 时业务行为与接入认证之前一致，只是处理器会读到未认证档的章。
func (s *Service) guardHandler(name string, h spv2.Handler) spv2.Handler {
	return func(ctx context.Context, call *spv2.Call) error {
		if call == nil || !call.HasLiveConn() {
			return spv2.ErrCode(spv2.CodePermissionDenied,
				fmt.Sprintf("拒绝执行 %s：入站调用没有真实连接", name), false, nil)
		}
		if s.cfg.AuthMode == AuthModeStrict {
			peer := call.Peer()
			if peer == "" || call.Frame.From.ID != peer {
				if call.Frame.Type == spv2.TypeEvent {
					s.logger.Printf("%s: 丢弃 event %q：from.id=%q 与连接身份 %q 不一致",
						s.cfg.Name, name, call.Frame.From.ID, peer)
					return nil
				}
				return call.ReplyError(spv2.CodePermissionDenied,
					fmt.Sprintf("from.id=%q 与连接身份 %q 不符，拒绝执行 %s", call.Frame.From.ID, peer, name), false, nil)
			}
		}
		if call.Frame.Cap != "" {
			if _, err := s.verifyCapability(call.Frame.Cap); err != nil {
				if call.Frame.Type == spv2.TypeEvent {
					// event 没有回执：丢弃并记日志（不执行处理器，不中断连接）。
					s.logger.Printf("%s: 丢弃 event %q：能力令牌无效: %v", s.cfg.Name, name, err)
					return nil
				}
				s.logger.Printf("%s: 拒绝调用 %q：能力令牌无效: %v", s.cfg.Name, name, err)
				return call.ReplyError(spv2.CodePermissionDenied,
					fmt.Sprintf("能力令牌无效，拒绝执行 %s: %v", name, err), false, nil)
			}
		}
		stamp, ok := mintInboundStamp(s.cfg.AuthMode, name, call)
		if !ok {
			if call.Frame.Type == spv2.TypeEvent {
				s.logger.Printf("%s: 丢弃 event %q：无法取得入站凭据", s.cfg.Name, name)
				return nil
			}
			return call.ReplyError(spv2.CodePermissionDenied,
				fmt.Sprintf("拒绝执行 %s：无法取得入站凭据", name), false, nil)
		}
		if ctx == nil {
			ctx = context.Background()
		}
		return h(context.WithValue(ctx, inboundStampContextKey{}, stamp), call)
	}
}

// validateAuthMode 拒绝非法的 AuthMode；New 不能返回错误，所以由 Start 把关。
func (s *Service) validateAuthMode() error {
	switch s.cfg.AuthMode {
	case AuthModeOff, AuthModeStrict:
		return nil
	}
	return fmt.Errorf("未知的连接认证模式 %q（只接受 strict / off）", s.cfg.AuthMode)
}

// logAuthMode 在启动日志里说清本次的入站验签口径：
// strict 是默认与部署形态；off 仅供本地调试，启动时打警告。
func (s *Service) logAuthMode() {
	if s.cfg.AuthMode == AuthModeStrict {
		s.logger.Printf("%s 连接认证: strict（入站 hello 验签；帧的 from.id 必须等于连接身份）", s.cfg.Name)
		return
	}
	s.logger.Printf("%s 警告: 连接认证 off（仅供本地调试）——入站不验签，from 是发送方自称，不可对外暴露", s.cfg.Name)
}
