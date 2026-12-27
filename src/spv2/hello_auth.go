package spv2

// 连接认证（第四步 B 的协议钩子）：hello 载荷的可选字段 auth。
//
// 线上形状（hello 是 body，不是帧头；这里只做加法，旧实现不认识就忽略）：
//
//	hello.auth = {name, ts, nonce, sig}
//
// 签名的字节对象由 HelloSignBytes 给出：
//
//	utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)
//
// 三个字段都是 ASCII / UTF-8 字符串，**不做任何 Map 重序列化**——Go / Node / Python
// 各自按同一份字节算签名，签名才对得上（把 JSON 或 msgpack 的 map 重排一次就可能漂移）。
// 签名、公钥与私钥种子在线上与文件里一律用无填充的 base64url。
//
// 分工：spv2 只做「与名册无关」的校验（字段完整、ts 窗口、nonce 去重），
// 与名册相关的部分（用 auth.name 登记的公钥验签）由 HelloAuthVerifier 注入；
// 客户端侧把「用什么密钥签」由 HelloAuthSigner 注入。

import (
	"crypto/ed25519"
	"encoding/base64"
	"strconv"
	"sync"
	"time"
)

// HelloAuth 是 hello 载荷里的连接认证（可选）。
//
// 未设置时线上不出现 auth 键（HelloRequest.Auth 为 nil），与旧实现互通；
// 设置时四个字段都必填——缺任一字段在服务端算认证失败，不是「部分认证」。
type HelloAuth struct {
	Name  string `msgpack:"name" json:"name"`
	TS    string `msgpack:"ts" json:"ts"`
	Nonce string `msgpack:"nonce" json:"nonce"`
	Sig   string `msgpack:"sig" json:"sig"`
}

// HelloAuthMaxSkew 是 hello.auth.ts 与本地时间允许的最大偏差（spec：±300 秒）。
const HelloAuthMaxSkew = 300 * time.Second

// HelloAuthNonceTTL 是 nonce 去重窗口：窗口内重复出现的 nonce 一律拒（重放防护）。
const HelloAuthNonceTTL = 10 * time.Minute

// helloNonceCap 是 nonce 缓存上限：有界缓存，不能被对端用无限 nonce 撑爆内存。
const helloNonceCap = 4096

// HelloSignBytes 返回 hello 认证签名覆盖的字节对象：
//
//	utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)
//
// NUL 是分隔符，三个字段各自不含 NUL 时才无歧义（协议规定它们都是 ASCII / UTF-8
// 字符串；base64url 与十进制秒都不会出现 NUL）。这个函数是签名对象的唯一来源：
// 签名与验签都从这里取字节，不允许任一实现自己拼接或改成序列化 Map。
func HelloSignBytes(name, nonce, ts string) []byte {
	b := make([]byte, 0, len(name)+len(nonce)+len(ts)+2)
	b = append(b, name...)
	b = append(b, 0)
	b = append(b, nonce...)
	b = append(b, 0)
	b = append(b, ts...)
	return b
}

// SignHello 用 Ed25519 私钥种子（32 字节）签名 hello 认证载荷，返回无填充 base64url 的签名。
//
// 种子长度非法（≠32 字节）时返回空串：空签名永远验不过（服务端回 permission_denied），
// 不会静默放行。需要区分「密钥文件坏了」的调用方应在调用前自己校验种子长度，
// 而不是把空签名当成一次正常签名。
func SignHello(seed []byte, name, nonce, ts string) string {
	if len(seed) != ed25519.SeedSize {
		return ""
	}
	key := ed25519.NewKeyFromSeed(seed)
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, HelloSignBytes(name, nonce, ts)))
}

// VerifyHello 用 Ed25519 公钥（32 字节原值，不是 base64url 文本）校验 hello 认证签名；
// sig 是无填充 base64url 的签名文本。
//
// 公钥长度不对、签名不是无填充 base64url、签名长度不对，一律返回 false：
// 这些都是「验不过」，不区分原因，也不把解析细节漏给对端。
func VerifyHello(pub []byte, name, nonce, ts, sig string) bool {
	if len(pub) != ed25519.PublicKeySize {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pub), HelloSignBytes(name, nonce, ts), raw)
}

// HelloAuthSigner 在客户端握手发 hello 之前生成 auth。
//
// 参数是即将发出的 hello 载荷（protocol / actor / capabilities），返回要填进 auth 的认证载荷。
// 返回错误或 nil auth 时握手失败：绝不退化成「不带认证的 hello」——那会在要求认证的
// 服务端变成一条未认证连接，把配错的密钥伪装成「对端不需要认证」。
//
// ts / nonce 由 signer 负责生成：ts = Unix 秒的十进制 ASCII，nonce = 16 字节随机数的 base64url。
type HelloAuthSigner func(req HelloRequest) (*HelloAuth, error)

// HelloAuthVerifier 在服务端校验 hello.auth，返回连接身份与是否通过。
//
// spv2 先做与名册无关的检查（四个字段完整、ts 在 ±HelloAuthMaxSkew 内、nonce 在
// HelloAuthNonceTTL 内没出现过），再把整个 hello 请求交给 verifier；verifier 用名册里
// auth.name 的公钥调 VerifyHello 验签，并决定连接身份。
//
// 通过后连接身份 = 返回的 peer，此后该连接上的 Call.Peer() 都是它；ok=false 或 peer 为空
// 都算拒绝（没有身份就不是认证通过，fail closed）。「auth.name 是否就是该连接该有的身份」
// 只有掌握名册的一方（即 verifier）能判定，spv2 不替它猜。
//
// 拒绝时客户端一律只看到「hello.auth 验签失败」——这个接口没有理由位；需要把「名册里还
// 没有这个身份的公钥」与「签名不匹配」区分开（例如测试助手要有界等待名册广播）时，用
// WithHelloAuthReason。
type HelloAuthVerifier func(req HelloRequest) (peer string, ok bool)

// HelloAuthReasonVerifier 是 HelloAuthVerifier 的加法版本：拒绝时把理由交回 spv2。
//
// 返回 (peer, nil) = 通过（peer 为空也按拒绝处理，理由用默认文案）；返回 reason != nil =
// 拒绝。除 code 和 message 外，只有 Details["reason"] 中的非空字符串会公开给对端。
// 该值应为固定的原因标识，不包含凭据或内部诊断信息。错误回执不承诺重试，连接随即关闭。
//
// **说多少由服务自己决定**：默认文案对「名册里还没有该身份的公钥」与「签名不匹配」一视
// 同仁，调用方无从判断该等一等还是该查密钥；但把名册信息无条件写进回执，等于给攻击者一个
// 探测「这个名字有没有登记」的通道。所以骨架只用它给**一种**可操作理由（名册里还没有公钥，
// 名册广播是异步的、稍后重试即可），签名不匹配仍用默认笼统文案。
type HelloAuthReasonVerifier func(req HelloRequest) (peer string, reason *Error)

// WithHelloAuth 启用服务端连接认证。
//
// 未配置时 hello 不校验 auth，行为与旧实现完全一致（老客户端照常连）。
// 配置后：hello 必须带合法 auth，验签失败回 permission_denied 并关闭连接。
func WithHelloAuth(v HelloAuthVerifier) ServerOption {
	return func(o *ServerOptions) { o.HelloAuth = v }
}

// WithHelloAuthReason 启用带理由的服务端连接认证（与 WithHelloAuth 二选一；同时配置时以它
// 为准）。判定口径与 WithHelloAuth 完全一致，区别只在拒绝时能把理由带回给客户端。
func WithHelloAuthReason(v HelloAuthReasonVerifier) ServerOption {
	return func(o *ServerOptions) { o.HelloAuthReason = v }
}

// WithHelloAuthClock 注入 hello 认证使用的「当前时间」（ts 窗口与 nonce 窗口共用；默认 time.Now）。
//
// 生产不配置；测试用它把 ±300 秒与 10 分钟窗口钉在确定的时间点上。
func WithHelloAuthClock(now func() time.Time) ServerOption {
	return func(o *ServerOptions) { o.HelloAuthClock = now }
}

// helloNow 返回 hello 认证使用的当前时间。
func (s *Server) helloNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// authenticateHello 做与名册无关的认证检查，然后把请求交给 verifier 验签。
//
// 所有失败都回 permission_denied（同一个错误码）：调用方要知道的是「这条连接没拿到身份」。
// 消息里写明是字段缺失、时序超窗还是验签不过，方便排障（时钟偏差是真实运维问题），
// 但不写「这个名字有没有登记」这类名册信息——那不该从错误消息里被探测出来；唯一例外是
// verifier 用 WithHelloAuthReason 显式交回的理由（见该类型的说明）。
func (s *Server) authenticateHello(req HelloRequest) (string, error) {
	a := req.Auth
	if a == nil {
		return "", ErrCode(CodePermissionDenied, "hello.auth 缺失：本服务要求连接认证", false, nil)
	}
	if a.Name == "" || a.TS == "" || a.Nonce == "" || a.Sig == "" {
		return "", ErrCode(CodePermissionDenied, "hello.auth 不完整：name/ts/nonce/sig 都必填", false, nil)
	}
	ts, err := strconv.ParseInt(a.TS, 10, 64)
	if err != nil {
		return "", ErrCode(CodePermissionDenied, "hello.auth.ts 必须是 Unix 秒的十进制 ASCII: "+a.TS, false, nil)
	}
	skew := s.helloNow().Sub(time.Unix(ts, 0))
	if skew > HelloAuthMaxSkew || skew < -HelloAuthMaxSkew {
		return "", ErrCode(CodePermissionDenied, "hello.auth.ts 与本地时间偏差超过 "+HelloAuthMaxSkew.String(), false, nil)
	}
	if s.nonces.replay(a.Nonce) {
		return "", ErrCode(CodePermissionDenied, "hello.auth.nonce 在 "+HelloAuthNonceTTL.String()+" 内已经出现过", false, nil)
	}
	// 带理由的 verifier 优先：它可以给「名册里还没有公钥」这类可操作理由，其它拒绝不给理由，
	// 退回下面那句默认文案（口径与 HelloAuthVerifier 一致，fail closed）。
	if s.opts.HelloAuthReason != nil {
		peer, reason := s.opts.HelloAuthReason(req)
		if reason != nil {
			return "", reason
		}
		if peer == "" {
			return "", ErrCode(CodePermissionDenied, "hello.auth 验签失败", false, nil)
		}
		return peer, nil
	}
	peer, ok := s.opts.HelloAuth(req)
	if !ok || peer == "" {
		return "", ErrCode(CodePermissionDenied, "hello.auth 验签失败", false, nil)
	}
	return peer, nil
}

// helloNonceCache 是 nonce 的有界去重窗口：窗口（HelloAuthNonceTTL）内出现过的 nonce 一律拒。
//
// 认领口径：收到就先占位，再验签。占位发生在验签之前，是为了不给「同一份 auth 换一次
// 验签机会」的余地；代价是一次被拒的握手也会消耗掉自己的 nonce，这对一次性随机 nonce 没有影响。
type helloNonceCache struct {
	mu   sync.Mutex
	now  func() time.Time
	seen map[string]time.Time // nonce → 首次出现的时间
}

func newHelloNonceCache(now func() time.Time) *helloNonceCache {
	if now == nil {
		now = time.Now
	}
	return &helloNonceCache{now: now, seen: map[string]time.Time{}}
}

// replay 判断 nonce 是否在窗口内出现过；没出现过就登记占位并返回 false。
func (c *helloNonceCache) replay(nonce string) bool {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	// 先清掉窗口外的条目：过期条目不能再挡住新 nonce，缓存也不会只增不减。
	for k, at := range c.seen {
		if now.Sub(at) >= HelloAuthNonceTTL {
			delete(c.seen, k)
		}
	}
	if at, ok := c.seen[nonce]; ok && now.Sub(at) < HelloAuthNonceTTL {
		return true
	}
	if len(c.seen) >= helloNonceCap {
		// 满了：丢掉最旧的一条再登记。宁可让一条极旧的 nonce 提前失效，
		// 也不让缓存无界增长（重放窗口仍由 TTL 与 ts ±300 秒共同限定）。
		oldestKey, oldestAt := "", time.Time{}
		for k, at := range c.seen {
			if oldestKey == "" || at.Before(oldestAt) {
				oldestKey, oldestAt = k, at
			}
		}
		delete(c.seen, oldestKey)
	}
	c.seen[nonce] = now
	return false
}
