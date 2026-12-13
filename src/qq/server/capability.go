package server

// qq 的能力令牌（第四步 D）：按发言者签发 owner / guest 令牌，并随每一帧出站携带。
//
// 分工与边界：
//   - 令牌形状、签名与验签在 protocol（SignCapability / ParseCapability）；
//     qq 只负责「谁在说话 → 签哪条令牌」，不判定某个动作够不够能力——
//     那是各服务协议入口的事（qq 不替对端做授权，也不因为模型说了什么而增权）。
//   - 令牌的 iss 是本服务名（qq 是 QQ 消息这个 work 的入口服务），
//     骨架的 CapsFor 据此认定这条令牌在这次 work 里有效。
//   - 令牌是**发言者的身份**而不是 qq 的身份：主人拿到 owner，群友只拿到 guest
//     （caps 为空）。qq 自己发起、不代表任何发言者的调用不带令牌，按连接身份访问。
//   - 签名种子来自骨架的 PrivateKeySeed()（与 hello 同一把私钥），所以 `-key -`
//     （只放内存）时也能签发；令牌原文不进日志、错误信息或任何落盘材料。
//   - 缓存只是省一次签名的派生数据：丢了就重签，不参与任何判定，也不跨进程持久化。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
)

const (
	// ownerTokenTTL 是主人令牌的有效期（12 小时）。
	ownerTokenTTL = 12 * time.Hour
	// guestTokenTTL 是群友令牌的有效期（1 小时）：群友的会话更短，令牌不该比人待得久。
	guestTokenTTL = time.Hour
	// tokenReuseMargin 是复用令牌时要求的最小剩余寿命：剩不到一分钟就重签，
	// 免得把一条马上要过期的令牌发给下一跳。
	tokenReuseMargin = time.Minute
	// tokenCacheMax 是令牌缓存的上限（有界：QQ 群里说话的人不可控）。
	tokenCacheMax = 256
)

// ownerCapabilityNames 是主人令牌携带的能力：与第四步 D 的口径一致，只增不改。
// 返回新切片，调用方改了也不影响下一次签发。
func ownerCapabilityNames() []string {
	return []string{
		protocol.CapShell,
		protocol.CapFilesWrite,
		protocol.CapAdmin,
		protocol.CapApprove,
		protocol.CapSessionRead,
		protocol.CapSessionWrite,
	}
}

// cachedToken 是缓存里的一条令牌：exp 用来判断还能不能再发出去。
type cachedToken struct {
	token string
	exp   int64
}

// tokenSigner 按（角色，QQ 号）签发并复用能力令牌。
//
// 签名种子来自骨架的 PrivateKeySeed()：那就是本服务给 hello 签名的那把私钥，名册里登记
// 的公钥只对应这一把，所以签出来的令牌对端一定验得过；`-key -`（密钥只放内存、不落盘）
// 时同样能签发——不再需要 qq 自己复刻一遍密钥文件路径口径（那是同一件事的第二份真相）。
//
// pub 保留为一次自证：种子推出的公钥必须等于骨架报出的公钥，对不上就不签（宁可不带令牌，
// 也不拿一把名册不认的钥匙去签）。骨架正常时这条永远成立；它守住的是「种子来源被换错」。
type tokenSigner struct {
	name   string                 // iss：本服务名（取自配置，不写死）
	seed   func() ([]byte, error) // 签名种子（骨架的 PrivateKeySeed；返回副本）
	pub    func() string          // 骨架加载的公钥（无填充 base64url），用来核对种子没配错
	logger *log.Logger
	now    func() time.Time // 测试注入时钟；nil = time.Now

	mu      sync.Mutex
	seedVal []byte                 // 已核对的签名种子（nil = 还没读到 / 不可用）
	loadErr error                  // 取种子失败的固定原因（不再每次消息都重试）
	warned  bool                   // 首次不可用时是否已经打过日志（避免每条消息刷一行）
	cache   map[string]cachedToken // role + "\x00" + sub → 令牌
}

// newTokenSigner 创建签发器；now 留空时用 time.Now。seed / pub 传骨架的两个入口即可。
func newTokenSigner(name string, seed func() ([]byte, error), pub func() string, logger *log.Logger, now func() time.Time) *tokenSigner {
	if logger == nil {
		logger = log.Default()
	}
	if now == nil {
		now = time.Now
	}
	return &tokenSigner{
		name: name, seed: seed, pub: pub, logger: logger, now: now,
		cache: map[string]cachedToken{},
	}
}

// tokenFor 返回该发言者这次该带的令牌；签发不可用时返回空串（调用方不带 cap 发帧）。
//
// 同一发言者在有效期内复用同一枚令牌：缓存里剩的寿命还够（> tokenReuseMargin）就直接用，
// 否则重签并把新的放进去。签名失败不阻断消息——发出去的帧只是没有能力，高危动作由
// 对端在协议入口拒绝，这比让整条消息消失更安全也更诚实。
func (t *tokenSigner) tokenFor(sub string, owner bool) string {
	sub = strings.TrimSpace(sub)
	if sub == "" {
		return ""
	}
	role, ttl, caps := protocol.RoleGuest, guestTokenTTL, []string{}
	if owner {
		role, ttl, caps = protocol.RoleOwner, ownerTokenTTL, ownerCapabilityNames()
	}
	now := t.now()
	key := role + "\x00" + sub

	t.mu.Lock()
	defer t.mu.Unlock()
	if cached, ok := t.cache[key]; ok && cached.exp-now.Unix() > int64(tokenReuseMargin/time.Second) {
		return cached.token
	}
	seed, err := t.seedLocked()
	if err != nil {
		t.warnLocked(err)
		return ""
	}
	claims := protocol.CapabilityClaims{
		V: 1, Iss: t.name, Sub: sub, Role: role, Caps: caps,
		Exp: now.Add(ttl).Unix(), Jti: newTokenJti(),
	}
	token, err := protocol.SignCapability(seed, claims)
	if err != nil {
		t.warnLocked(err)
		return ""
	}
	t.storeLocked(key, cachedToken{token: token, exp: claims.Exp})
	return token
}

// seedLocked 读取并核对签名种子（调用方持锁）。失败原因会缓存：种子只取一次，
// 骨架没加载好时重复取没有意义，只会把日志刷满。
func (t *tokenSigner) seedLocked() ([]byte, error) {
	if t.seedVal != nil {
		return t.seedVal, nil
	}
	if t.loadErr != nil {
		return nil, t.loadErr
	}
	if t.seed == nil {
		return nil, errors.New("没有配置签名种子来源，无法签发能力令牌")
	}
	seed, err := t.seed()
	if err != nil {
		t.loadErr = err
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		t.loadErr = fmt.Errorf("签名种子应为 %d 字节，实际 %d 字节", ed25519.SeedSize, len(seed))
		return nil, t.loadErr
	}
	want := strings.TrimSpace(t.pub())
	if want == "" {
		t.loadErr = errors.New("骨架还没有加载签名密钥（公钥为空），无法核对种子")
		return nil, t.loadErr
	}
	if got := publicKeyText(seed); got != want {
		t.loadErr = fmt.Errorf("签名种子与骨架报出的公钥不一致（种子 %s，骨架 %s）：拒绝用它签发能力令牌", got, want)
		return nil, t.loadErr
	}
	t.seedVal = seed
	return seed, nil
}

// storeLocked 放一条令牌进缓存；满了先清过期的，还满就丢最早过期的。
// 小缓存不追求 LRU 语义：令牌丢了只是重签一次，不是正确性问题。
func (t *tokenSigner) storeLocked(key string, entry cachedToken) {
	if len(t.cache) >= tokenCacheMax {
		now := t.now().Unix()
		oldestKey, oldestExp := "", int64(0)
		for k, v := range t.cache {
			if v.exp <= now {
				delete(t.cache, k)
				continue
			}
			if oldestKey == "" || v.exp < oldestExp {
				oldestKey, oldestExp = k, v.exp
			}
		}
		if len(t.cache) >= tokenCacheMax && oldestKey != "" {
			delete(t.cache, oldestKey)
		}
	}
	t.cache[key] = entry
}

// warnLocked 只把第一次不可用记进日志：同一进程里原因固定，重复打印没有新信息。
func (t *tokenSigner) warnLocked(err error) {
	if t.warned {
		return
	}
	t.warned = true
	t.logger.Printf("能力令牌签发不可用（%s 发出的帧将不带 cap，高危动作会在对端协议入口被拒）: %v", t.name, err)
}

// publicKeyText 返回种子对应的公钥（32 字节，无填充 base64url），口径同骨架的 publicKeyB64。
func publicKeyText(seed []byte) string {
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// newTokenJti 生成令牌的随机标识（16 字节随机数的无填充 base64url）。
// 随机源不可用时退回协议包的 ULID：jti 只用于审计与区分，不承担不可预测性。
func newTokenJti() string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return protocol.NewID()
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}
