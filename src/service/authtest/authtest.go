// Package authtest 提供「严格鉴权（strict）起栈」的可复用测试助手。
//
// 为什么需要它：strict 下调用方身份来自 hello 验签得到的连接身份（见 auth.go 的 Caller），
// 帧里的 from.id 必须等于它；设置中心的 strict 注册要求出示该名字的注册令牌与验签公钥
// （见 settings-center server/hello_auth.go）。所以测试不能再「裸拨号 + 在帧里自称 from」，
// 必须先登记名字、用引导材料生成令牌、再用这个名字的私钥签名连接。
//
// 它只依赖标准库、spv2 与 protocol（自己起骨架服务的测试可以拿 KeyFor 的种子去用），
// 不 import testing/tests 里的端到端助手：那份助手属于跨服务测试模块，而 testing/evals、
// testing/approval-integration 与各模块自己的测试都应该各用这一份。
//
// 使用顺序是**强制**的，尤其第 2 步必须全部在第 4 步之前：
//
//	h, err := authtest.New(t.TempDir())               // 1. 准备数据目录（bootstrap/ 与 keys/）
//	h.Enroll("settings-center")                       // 2. 先登记**全部**名字（服务 + 测试客户端身份）
//	h.Enroll("timer")
//	h.Enroll("probe")
//	h.Bootstrap(centerBinary)                         // 3. 生成引导材料（只此一次）
//	startProc(h.CenterArgs() + "-addr" / "-settings") // 4. 起设置中心，等它就绪
//	h.AttachCenter(centerURL)                         // 5. 记下中心地址（登记与读名册都要用它）
//	startProc(h.Args("timer") + "-addr" / "-center")  // 6. 起各服务（服务自己用同一份密钥注册）
//	c, err := h.DialAs(ctx, "probe", timerURL)        // 7. 以登记身份连接
//	token, err := h.AdminToken("probe")               // 8. 改设置前签一条管理令牌（填进帧头 cap）
//
// **所有 Enroll 必须在 Bootstrap 之前完成**：引导清单（<dir>/bootstrap/enrollment.json）
// 只在 Bootstrap 时生成一次，设置中心启动后不会再读；Bootstrap 之后再 Enroll 返回错误。
// DialAs 也不会临时补身份——它只用 Enroll 时已经生成好的密钥文件（<dir>/keys/<名字>.key）。
//
// 调用顺序写错时 Args / CenterArgs 会 panic（签名不返回错误，而「半套参数」比明确失败
// 更难查）；Enroll / Bootstrap / AttachCenter / DialAs / KeyFor 返回错误。
//
// 助手只做「登记身份 + 以身份连接」这两件事，不重试任何业务调用：业务调用的
// permission_denied 一律原样交给用例断言。唯一的等待是**握手**，而且只等一种理由：
// 名册广播是异步的，对端在它的名册里还没有这个身份的公钥时合法地 fail-closed 拒握手；
// DialUntilKnown 把这个可观察前置条件等一等（其它拒绝，包括签名不对，立即返回）。
// 红队 / 拒绝路径的用例不要用它，用 DialOnce（见两个函数的说明）。
package authtest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service" // 只取导出的拒绝文本常量做单一来源匹配
	"github.com/NouSart/sump/spv2"
)

const (
	// CallerPlaceholderAddr 是「纯调用方身份」在名册里的占位地址：只用于让名字连同公钥
	// 进名册（strict 下每条连接身份都要有名册公钥），它不提供可达的 /spv2。
	// 需要被投递结果的替身应当自己带注册令牌登记真实地址，而不是用这个占位地址。
	CallerPlaceholderAddr = "ws://127.0.0.1:1/spv2"

	// observerName 是助手自己的只读观察者名字：只连设置中心读名册，不登记、不参与业务链路。
	// 设置中心没有持久名册，未登记名字的 hello 只拿到「待验证身份」；读名册只要求非匿名。
	observerName = "authtest-observer"

	// helloNonceBytes 是 hello.auth.nonce 的随机字节数（协议规定 16 字节随机数的 base64url）。
	helloNonceBytes = 16

	// callTimeout 是助手自己发起的控制面调用（登记 / 读名册）的上限。
	callTimeout = 10 * time.Second

	// handshakeWait 是 DialAs 等待对端名册出现该身份的上限（名册广播是异步的）：
	// 握手错误在客户端是粘住的，所以每次重试都换一条新连接。
	handshakeWait = 15 * time.Second

	// rosterLookupWait 是 DialAs 等「目标地址出现在名册里」的上限：服务刚起、还没注册完
	// 时名册里查不到地址，等不到就只做懒握手（可能是一个本进程内、未登记的替身地址）。
	rosterLookupWait = 5 * time.Second

	// heartbeatInterval 是纯调用方身份的心跳间隔：它们没有服务骨架，不心跳会在
	// 约 2 × 15 秒后被中心判离线（名册里的公钥随之消失，后续握手会被拒）。
	heartbeatInterval = 5 * time.Second

	// dialUntilKnownWait 是 DialUntilKnown 等「对端名册包含该身份」的默认总期限（只是上限）：
	// 名册广播通常几十毫秒内就到；调用方应当用 DialUntilKnownCtx 传比用例整体超时更短的期限。
	dialUntilKnownWait = 10 * time.Second

	// dialUntilKnownBackoff 是 DialUntilKnown 每次重试之间的退避（要短，别把时间花在等上）。
	dialUntilKnownBackoff = 25 * time.Millisecond
)

// Harness 是一次严格模式起栈的全部引导材料、密钥与登记连接。
// 并发使用是安全的（内部加锁）；用完后调用 Close 释放连接与心跳。
type Harness struct {
	dir string // 数据目录：<dir>/bootstrap 放引导材料，<dir>/keys 放签名密钥

	mu           sync.Mutex
	names        []string          // 已登记名字（保持首次出现顺序）
	enrolled     map[string]bool   // 已登记名字集合
	seeds        map[string][]byte // 名字 → Ed25519 种子（与服务共用同一份密钥文件）
	bootstrapped bool

	centerURL    string
	observer     *spv2.Client
	observerSeed []byte

	registered map[string]*spv2.Client // 已登记的纯调用方身份 → 保持注册 / 心跳的连接
	hbDone     chan struct{}
	closed     bool

	rosterMu sync.Mutex // 串行化观察者连接上的名册读取
}

// New 在给定数据目录下准备引导材料目录与密钥目录（只建目录，不生成令牌）。
//
// dir 是**数据目录**：引导材料落在 <dir>/bootstrap/（由 Bootstrap 生成），
// 签名密钥落在 <dir>/keys/（Enroll 时生成）。
func New(dir string) (*Harness, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("authtest: New 需要数据目录")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("authtest: 解析数据目录 %q 失败: %w", dir, err)
	}
	if err := os.MkdirAll(filepath.Join(abs, "keys"), 0o700); err != nil {
		return nil, fmt.Errorf("authtest: 创建密钥目录 %s 失败: %w", filepath.Join(abs, "keys"), err)
	}
	// 观察者只用一把内存里的密钥（它从不登记，所以不需要令牌文件）。
	observerSeed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(observerSeed); err != nil {
		return nil, fmt.Errorf("authtest: 生成观察者签名密钥失败: %w", err)
	}
	return &Harness{
		dir:          abs,
		enrolled:     map[string]bool{},
		seeds:        map[string][]byte{},
		observerSeed: observerSeed,
		registered:   map[string]*spv2.Client{},
	}, nil
}

// Enroll 登记一个名字（累积、去重）：生成它的签名密钥文件并记住名字，
// Bootstrap 时据此为它生成注册令牌。
//
// 必须在 Bootstrap 之前完成全部登记（之后再登记直接返回错误）：引导清单只生成一次，
// 设置中心启动后不会再读它，晚登记的名字不会有令牌文件。
func (h *Harness) Enroll(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("authtest: Enroll 不接受空名字")
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return fmt.Errorf("authtest: 名字 %q 会当成文件名用，不接受路径分隔符", name)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("authtest: Harness 已关闭")
	}
	if h.bootstrapped {
		return fmt.Errorf("authtest: Enroll(%q) 发生在 Bootstrap 之后：引导清单只生成一次，全部登记必须在此之前完成", name)
	}
	if h.enrolled[name] {
		return nil // 重复登记是同一件事
	}
	seed, err := h.loadOrCreateSeedLocked(name)
	if err != nil {
		return err
	}
	h.enrolled[name] = true
	h.seeds[name] = seed
	h.names = append(h.names, name)
	return nil
}

// Bootstrap 用设置中心二进制执行一次 `-bootstrap -data <dir> -services <全部已登记名字>`，
// 生成注册令牌清单与各名字的令牌文件（不联网、不启动任何服务）。
//
// 只允许执行一次：引导材料生成之后新增的名字不会有令牌，所以再执行返回错误。
// 引导命令失败时允许重试（此时仍可 Enroll 新名字）。
func (h *Harness) Bootstrap(centerBinary string) error {
	centerBinary = strings.TrimSpace(centerBinary)
	if centerBinary == "" {
		return errors.New("authtest: Bootstrap 需要设置中心二进制路径（其 -bootstrap 模式）")
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("authtest: Harness 已关闭")
	}
	if h.bootstrapped {
		h.mu.Unlock()
		return errors.New("authtest: Bootstrap 已执行过：引导材料只生成一次，新增名字必须在它之前 Enroll")
	}
	// 先把门关上，避免引导进行中又有 Enroll 混进来；失败时再打开，允许修正重试。
	h.bootstrapped = true
	names := append([]string(nil), h.names...)
	dataDir := h.dir
	h.mu.Unlock()

	args := []string{"-bootstrap", "-data", dataDir}
	if len(names) > 0 {
		// 测试身份演的就是入口（门户 / 网页终端 / qq）：DialAs 登记的名片声明 portal 标签，
		// 而设置中心的注册准入要求该名字在引导清单里登记为门户——所以把全部已登记名字
		// 都标成门户。非门户自签被拒的口径由各模块测试钉住，这里不重复构造。
		args = append(args, "-services", strings.Join(names, ","), "-portal", strings.Join(names, ","))
	}
	out, err := exec.Command(centerBinary, args...).CombinedOutput()
	if err != nil {
		h.mu.Lock()
		h.bootstrapped = false
		h.mu.Unlock()
		return fmt.Errorf("authtest: 生成引导材料失败（%s %s）: %w\n%s",
			centerBinary, strings.Join(args, " "), err, out)
	}
	for _, name := range names {
		path := h.tokenFile(name)
		if _, statErr := os.Stat(path); statErr != nil {
			return fmt.Errorf("authtest: 引导后缺少 %q 的注册令牌文件 %s: %w", name, path, statErr)
		}
	}
	return nil
}

// Args 返回某个服务的严格模式启动参数：`-enroll <令牌文件> -key <密钥文件> -auth-mode strict`。
// 调用方把自己的其余参数（-name / -addr / -center …）拼在后面即可。
//
// name 必须已经在 Bootstrap 之前 Enroll（否则 panic：调用顺序写错时，半套参数只会变成
// 更难查的启动失败）。
func (h *Harness) Args(name string) []string {
	name = strings.TrimSpace(name)
	h.mu.Lock()
	ok := h.enrolled[name]
	bootstrapped := h.bootstrapped
	h.mu.Unlock()
	if !ok {
		panic(fmt.Sprintf("authtest: Args(%q)：名字没有登记，先 Enroll（且必须在 Bootstrap 之前）", name))
	}
	if !bootstrapped {
		panic(fmt.Sprintf("authtest: Args(%q)：Bootstrap 还没执行，strict 启动要读注册令牌", name))
	}
	return []string{
		"-enroll", h.tokenFile(name),
		"-key", h.keyFile(name),
		"-auth-mode", "strict",
	}
}

// CenterArgs 返回设置中心的严格模式启动参数：注册鉴权严格 + 中心自己的密钥 +
// 数据目录（决定它去读哪个 enrollment.json）。调用方拼上 -addr（与 -settings / -hb）。
//
// Bootstrap 之前调用会 panic（理由同 Args）。
func (h *Harness) CenterArgs() []string {
	h.mu.Lock()
	bootstrapped := h.bootstrapped
	h.mu.Unlock()
	if !bootstrapped {
		panic("authtest: CenterArgs：Bootstrap 还没执行，strict 中心要读注册令牌清单")
	}
	return []string{
		"-auth-mode", "strict",
		"-key", h.centerKeyFile(),
		"-data", h.dir,
	}
}

// AttachCenter 记下设置中心地址并建立只读观察者连接（登记纯调用方身份与读名册都走它）。
//
// 必须在设置中心就绪之后、DialAs 之前调用；中心重启后要重新 Attach（旧连接已随旧中心断开）。
func (h *Harness) AttachCenter(centerURL string) error {
	centerURL = strings.TrimSpace(centerURL)
	if centerURL == "" {
		return errors.New("authtest: AttachCenter 需要设置中心地址")
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("authtest: Harness 已关闭")
	}
	old := h.observer
	h.observer = nil
	h.centerURL = centerURL
	seed := append([]byte(nil), h.observerSeed...)
	h.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}

	// 观察者身份用内存密钥签名 hello：中心对名册外的名字只记「待验证」，不拒绝连接，
	// 读名册又只要求非匿名，所以这条只读连接不需要令牌、也不进名册。
	c, err := spv2.Dial(context.Background(), centerURL, spv2.WithHelloAuthSigner(signerFor(observerName, seed)))
	if err != nil {
		return fmt.Errorf("authtest: 观察者以 %q 身份连接设置中心 %s 失败: %w", observerName, centerURL, err)
	}
	h.mu.Lock()
	h.observer = c
	h.mu.Unlock()
	// 立刻读一次名册：地址写错或中心没就绪要在这里暴露，而不是等到第一次 DialAs。
	if _, err := h.rosterCall(context.Background()); err != nil {
		h.mu.Lock()
		h.observer = nil
		h.centerURL = ""
		h.mu.Unlock()
		_ = c.Close()
		return fmt.Errorf("authtest: 观察者读取名册失败（设置中心 %s 未就绪？）: %w", centerURL, err)
	}
	return nil
}

// DialAs 以 name 的身份连接某个 /spv2 地址，返回可用于收发帧的客户端。
//
// name 必须已经在 Bootstrap 之前 Enroll（DialAs 只用 Enroll 时生成的密钥文件，不临时补身份）。
// 名册里还没有这个名字时，助手把它作为「纯调用方身份」登记进设置中心（占位地址
// CallerPlaceholderAddr，不可投递）：strict 下对端要用名册公钥验它的 hello。
// 若该名字稍后由真服务自己注册，名册里的地址会被真服务覆盖。
//
// 握手是主动做的（对端的名册广播可能还没到）：只重试握手，不重试任何业务调用。
// 名册里找不到 addr 对应的服务名时只返回一条懒握手的连接（首次收发才握手）。
func (h *Harness) DialAs(ctx context.Context, name, addr string) (*spv2.Client, error) {
	name = strings.TrimSpace(name)
	addr = strings.TrimSpace(addr)
	if ctx == nil {
		ctx = context.Background()
	}
	if addr == "" {
		return nil, errors.New("authtest: DialAs 需要目标地址")
	}

	h.mu.Lock()
	enrolled := h.enrolled[name]
	bootstrapped := h.bootstrapped
	centerURL := h.centerURL
	closed := h.closed
	seed, haveSeed := h.seeds[name]
	h.mu.Unlock()
	if closed {
		return nil, errors.New("authtest: Harness 已关闭")
	}
	if !enrolled || !haveSeed {
		return nil, fmt.Errorf("authtest: 身份 %q 没有登记：先 Enroll（且必须在 Bootstrap 之前）；DialAs 只使用 Enroll 时生成的密钥文件", name)
	}
	if !bootstrapped {
		return nil, fmt.Errorf("authtest: DialAs(%q) 之前要先 Bootstrap：登记纯调用方身份要用引导生成的注册令牌", name)
	}
	if centerURL == "" {
		return nil, fmt.Errorf("authtest: DialAs(%q) 之前要先 AttachCenter：登记身份与读名册都在设置中心那边", name)
	}

	roster, err := h.rosterCall(ctx)
	if err != nil {
		return nil, err
	}
	if !rosterHasCard(roster, name) {
		if err := h.registerCaller(ctx, name, seed); err != nil {
			return nil, err
		}
	}

	target := h.resolveTarget(ctx, name, addr)
	deadline := time.Now().Add(handshakeWait)
	for {
		c, err := spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(signerFor(name, seed)))
		if err != nil {
			return nil, fmt.Errorf("authtest: 以 %q 身份连接 %s 失败: %w", name, addr, err)
		}
		if target == "" {
			// 名册里找不到这个地址对应的服务（例如只在本进程监听、未登记的地址）：懒握手。
			return c, nil
		}
		hctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		_, herr := c.Hello(hctx, spv2.ServiceRef(name), spv2.ServiceRef(target))
		cancel()
		if herr == nil {
			return c, nil
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("authtest: 以 %q 身份连接 %s（目标 %q）握手失败: %w", name, addr, target, herr)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// DialUntilKnown 反复拨号，直到对端的**可观察前置条件**成立：它的名册里已经有这个连接身份
// 的公钥（于是 hello 验得过）。
//
// 它**只改变「何时发起握手」**：帧、身份、密钥、名册内容一概不动，安全判定始终由被测服务
// 做出——骨架对每一次握手照旧 fail-closed（名册里没有公钥就拒，绝不「先放进来再补」，见
// service.verifyHelloAuth）。这里只是不让测试抢在名册广播到达之前拨号；它不能、也不会让一个
// 真正坏掉的鉴权变绿。
//
// **只重试一种情况**：拒绝回执里的理由是「对方名册里还没有本身份的公钥」（匹配骨架导出的
// service.ErrPeerKeyNotInRosterText）。签名不匹配、时间窗 / nonce 被拒、未知目标服务、连接
// 被拒、超时，以及握手成功之后的任何业务错误，一律立即返回、不重试——签名错误必须当场失败，
// 不能因为重试而变成「延迟后的失败」。
//
// 何时用它、何时不要用：
//   - 用它：**本测试自己刚登记了该身份**之后，要以这个身份连被测服务（名册广播是异步的）；
//   - 不要用它：红队 / 拒绝路径用例（那里的拒绝就是预期结果），或「身份是否已登记」本身
//     就是被测语义的场合——那些直接 spv2.Dial + Hello，或用本包的 DialOnce。
//
// 为什么不让假中心「同步广播完再返回」：注册回执与名册事件走的是**两条不同的连接**，广播
// 返回只说明中心那头写完了，不说明对端已经应用；在中心侧做同步只会给人「已经就绪」的确定
// 错觉，而真实部署里这条链本来就是异步的。等对端的实际行为（握手成功）才是可观察的前置条件。
//
// 期限：默认 dialUntilKnownWait（10 秒）；调用方应当用 DialUntilKnownCtx 传一个比用例整体
// 超时更短的期限，给断言与清理留时间。到期时返回**最后一次的原始错误**（%w 保留，errors.As
// 取得到 *spv2.Error，code / message 一字不改），并附上尝试次数、耗时与一句可操作的提示。
func DialUntilKnown(dial func() (*spv2.Client, error)) (*spv2.Client, error) {
	return DialUntilKnownCtx(context.Background(), dial)
}

// DialUntilKnownCtx 是带 ctx 的 DialUntilKnown：ctx 取消或到期时立刻返回，同样带上最后一次
// 原始错误、尝试次数与耗时（errors.Is 仍能取到 ctx 的错误）。
func DialUntilKnownCtx(ctx context.Context, dial func() (*spv2.Client, error)) (*spv2.Client, error) {
	if dial == nil {
		return nil, errors.New("authtest: DialUntilKnown 需要 dial 函数")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	started := time.Now()
	deadline := started.Add(dialUntilKnownWait)
	attempts := 0
	for {
		attempts++
		c, err := dial()
		if err == nil && c != nil {
			return c, nil
		}
		if err == nil {
			err = errors.New("authtest: DialUntilKnown 的 dial 返回了空连接且没有错误")
		}
		if c != nil {
			_ = c.Close()
		}
		if !rosterNotReady(err) {
			// 不是「名册里还没有这个身份」：等下去也不会自己好（签名不对、超窗、nonce 重放、
			// 地址不通…），原样交回给调用方。
			return nil, err
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return nil, fmt.Errorf("authtest: 等对端名册就绪失败（期限 %s 用完，试了 %d 次，耗时 %s）："+
				"最后一次错误: %w；提示: 该身份是否在 Bootstrap 之前 Enroll、拨号前是否已经登记进对端名册？（名册广播是异步的）",
				dialUntilKnownWait, attempts, time.Since(started).Round(time.Millisecond), err)
		}
		wait := dialUntilKnownBackoff
		if remain < wait {
			wait = remain
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("authtest: 等对端名册就绪被取消（试了 %d 次，耗时 %s）：最后一次错误: %w；"+
				"提示: 该身份是否在 Bootstrap 之前 Enroll、拨号前是否已经登记进对端名册？: %w",
				attempts, time.Since(started).Round(time.Millisecond), err, ctx.Err())
		case <-time.After(wait):
		}
	}
}

// DialOnce 是「不做任何等待」的原始拨号入口：调一次 dial，成功返回连接，失败原样返回。
//
// 何时用它、何时不要用：
//   - 用它：红队 / 拒绝路径用例——「名册里还没有这个身份」「签名不对」这类拒绝本身就是被测的
//     预期结果，重试会把明确的拒绝变成延迟后的失败（边界原话：拒绝路径不得使用等待入口）；
//   - 不要用它：本测试刚登记身份、只是要一条能用的连接时，用 DialUntilKnown（见它的说明）。
func DialOnce(dial func() (*spv2.Client, error)) (*spv2.Client, error) {
	if dial == nil {
		return nil, errors.New("authtest: DialOnce 需要 dial 函数")
	}
	c, err := dial()
	if err != nil {
		if c != nil {
			_ = c.Close()
		}
		return nil, err
	}
	if c == nil {
		return nil, errors.New("authtest: DialOnce 的 dial 返回了空连接且没有错误")
	}
	return c, nil
}

// rosterNotReady 判断一次失败是不是「对端名册里还没有这个身份的公钥」——DialUntilKnown 唯一
// 会重试的情况。
//
// 骨架对这一种拒绝把理由带进了**线上回执**（service.verifyHelloAuth 用 WithHelloAuthReason
// 交回 service.ErrPeerKeyNotInRosterText 那段文本）；签名不匹配、hello.auth 缺失 / 不完整、
// 时钟偏差、nonce 重放用的是别的文案，所以它们不会被重试——红队用例借这个入口也不会把
// 「签名不对」拖成延迟后的失败。
//
// 常量是单一来源：改口径时改 service.ErrPeerKeyNotInRosterText，日志、回执与这里跟着走。
// 助手自己的验收用例拿真骨架的拒绝回执钉住「回执原文含这个常量」——常量与骨架漂移会让它红，
// 而不是让重试静默失效。
func rosterNotReady(err error) bool {
	var e *spv2.Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Code == spv2.CodePermissionDenied && strings.Contains(e.Message, service.ErrPeerKeyNotInRosterText)
}

// KeyFor 返回某个已登记名字的 Ed25519 种子（32 字节，副本）：给需要自己签名、
// 或自己起一个服务骨架的测试用（骨架的 -key 就指向同一份密钥文件）。
func (h *Harness) KeyFor(name string) ([]byte, error) {
	name = strings.TrimSpace(name)
	h.mu.Lock()
	seed, ok := h.seeds[name]
	h.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("authtest: 身份 %q 没有登记：先 Enroll（且必须在 Bootstrap 之前）", name)
	}
	return append([]byte(nil), seed...), nil
}

// Token 用已登记名字 issuer 的签名密钥签一条带指定能力的能力令牌（10 分钟）。
//
// 第四步 D 收口后执行类服务（shell / batch / mcp / files 写 / approval）在协议入口要求
// 相应能力；以测试客户端身份**直调**这些方法的用例必须带一枚这样的令牌（放进帧头 cap）。
//
// issuer 必须已经 Enroll（公钥得先在名册里，接收方据此验签），并且在名册上的名片声明
// portal 能力标签——「只有门户可以替自己的主体签发令牌」是第四步 D 收紧的口径；
// 本助手的纯调用方身份登记时已带 portal（测试客户端演的就是门户 / 网页终端）。
// role 取 protocol.RoleOwner / RoleGuest；guest 令牌不得带高危能力（见 GuestLegal）。
func Token(h *Harness, issuer, role string, caps ...string) (string, error) {
	issuer = strings.TrimSpace(issuer)
	if role == "" {
		role = protocol.RoleOwner
	}
	seed, err := h.KeyFor(issuer)
	if err != nil {
		return "", err
	}
	sub := "owner:authtest"
	if role == protocol.RoleGuest {
		sub = "guest:authtest"
	}
	claims := protocol.CapabilityClaims{
		V: 1, Iss: issuer, Sub: sub, Role: role,
		Caps: caps, Exp: time.Now().Add(10 * time.Minute).Unix(),
		Jti: "jti-cap-" + spv2.NewID(),
	}
	token, err := protocol.SignCapability(seed, claims)
	if err != nil {
		return "", fmt.Errorf("authtest: 用 %q 的密钥签发能力令牌失败: %w", issuer, err)
	}
	return token, nil
}

// AdminToken 用已登记名字 issuer 的签名密钥签一条**含 admin 能力的 owner 令牌**。
//
// 为什么需要它：第四步 C 起 set_setting / reset_setting 与各服务的 configure 只接受
// 「持 admin 能力的调用方」或「设置中心自己的连接身份」；测试以普通身份发这些调用时
// 必须带上这样一条令牌（发帧前放进帧头 cap）。
//
// issuer 必须已经 Enroll（Bootstrap 之前）——它的公钥得先在名册里，接收方据此验签；
// 同时它还得真的进过对方的名册（DialAs 登记过，或本身就是已注册的服务）。
// 令牌有效期 10 分钟，够一次用例用。
func (h *Harness) AdminToken(issuer string) (string, error) {
	issuer = strings.TrimSpace(issuer)
	h.mu.Lock()
	seed, ok := h.seeds[issuer]
	h.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("authtest: 身份 %q 没有登记：先 Enroll（且必须在 Bootstrap 之前）", issuer)
	}
	claims := protocol.CapabilityClaims{
		V: 1, Iss: issuer, Sub: "owner:authtest", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapAdmin},
		Exp:  time.Now().Add(10 * time.Minute).Unix(),
		Jti:  "jti-admin-" + spv2.NewID(),
	}
	token, err := protocol.SignCapability(seed, claims)
	if err != nil {
		return "", fmt.Errorf("authtest: 用 %q 的密钥签发管理令牌失败: %w", issuer, err)
	}
	return token, nil
}

// WaitRoster 轮询名册直到出现 name（strict 观察者口径）；超时返回错误。
// 起服务后等它注册完再 DialAs 时用它（DialAs 只等地址出现在名册里一小会儿）。
func (h *Harness) WaitRoster(ctx context.Context, name string, timeout time.Duration) error {
	name = strings.TrimSpace(name)
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(timeout)
	for {
		roster, err := h.rosterCall(ctx)
		if err == nil && rosterHasCard(roster, name) {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("authtest: 等待名册出现 %q 超时（最后一次读名册失败: %v）", name, err)
			}
			return fmt.Errorf("authtest: 等待名册出现 %q 超时", name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Close 关闭观察者与已登记的纯调用方连接，并停止心跳（可重复调用）。
func (h *Harness) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	done := h.hbDone
	h.hbDone = nil
	observer := h.observer
	h.observer = nil
	conns := make([]*spv2.Client, 0, len(h.registered))
	for _, c := range h.registered {
		conns = append(conns, c)
	}
	h.registered = map[string]*spv2.Client{}
	h.mu.Unlock()

	if done != nil {
		close(done)
	}
	if observer != nil {
		_ = observer.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	return nil
}

// ---------- 内部：路径与密钥 ----------

// tokenFile 返回名字的注册令牌文件路径（引导材料生成后存在）。
func (h *Harness) tokenFile(name string) string {
	return filepath.Join(h.dir, "bootstrap", name+".token")
}

// keyFile 返回名字的签名密钥文件路径（Enroll 时生成）。
func (h *Harness) keyFile(name string) string {
	return filepath.Join(h.dir, "keys", name+".key")
}

// centerKeyFile 返回设置中心自己的签名密钥文件路径（中心启动时自己生成）。
func (h *Harness) centerKeyFile() string {
	return filepath.Join(h.dir, "keys", "settings-center.key")
}

// loadOrCreateSeedLocked 读取或生成名字的 Ed25519 种子（调用方持锁）。
// 文件布局与骨架一致：无填充 base64url 的 32 字节种子；服务启动时读写同一份文件，
// 所以身份一致。文件存在但内容不合法时报错，绝不静默重新生成（那等于悄悄换身份）。
func (h *Harness) loadOrCreateSeedLocked(name string) ([]byte, error) {
	path := h.keyFile(name)
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		seed, derr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if derr != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("authtest: 签名密钥文件 %s 不是 32 字节种子的无填充 base64url: %v", path, derr)
		}
		return seed, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("authtest: 读取签名密钥文件 %s 失败: %w", path, err)
	}

	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("authtest: 生成 %q 的签名密钥失败: %w", name, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("authtest: 创建签名密钥目录 %s 失败: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(base64.RawURLEncoding.EncodeToString(seed)), 0o600); err != nil {
		return nil, fmt.Errorf("authtest: 写签名密钥文件 %s 失败: %w", path, err)
	}
	return seed, nil
}

// token 读取名字的注册令牌明文（引导生成）。
func (h *Harness) token(name string) (string, error) {
	raw, err := os.ReadFile(h.tokenFile(name))
	if err != nil {
		return "", fmt.Errorf("authtest: 读取 %q 的注册令牌文件失败（Bootstrap 之前登记过它吗？）: %w", name, err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("authtest: %q 的注册令牌文件 %s 为空", name, h.tokenFile(name))
	}
	return token, nil
}

// signerFor 返回用 seed 签 hello.auth 的 signer；nonce 每次握手现生成（16 字节）。
// 它同时守住「连接身份 = from.id」：actor 与 name 不一致时握手失败，
// 绝不降级成无认证 hello。
func signerFor(name string, seed []byte) spv2.HelloAuthSigner {
	return func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("身份 %q 的连接声明的 actor 是 %q：strict 下 from.id 必须等于连接身份", name, req.Actor.ID)
		}
		nonceRaw := make([]byte, helloNonceBytes)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig := spv2.SignHello(seed, name, nonce, ts)
		if sig == "" {
			return nil, fmt.Errorf("hello 签名失败：%q 的签名密钥种子不是 %d 字节", name, ed25519.SeedSize)
		}
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}, nil
	}
}

// pubkey 返回 seed 对应的公钥（32 字节、无填充 base64url）。
func pubkey(seed []byte) string {
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// ---------- 内部：登记与名册 ----------

// registerCaller 把 name 作为「纯调用方身份」登记进设置中心（占位地址 + 注册令牌 + 公钥），
// 并保持连接与心跳到 Close：名册里的公钥要在，对端才验得过它的 hello。
func (h *Harness) registerCaller(ctx context.Context, name string, seed []byte) error {
	h.mu.Lock()
	centerURL := h.centerURL
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return errors.New("authtest: Harness 已关闭")
	}
	if centerURL == "" {
		return fmt.Errorf("authtest: 登记 %q 之前要先 AttachCenter", name)
	}
	token, err := h.token(name)
	if err != nil {
		return err
	}
	c, err := spv2.Dial(ctx, centerURL, spv2.WithHelloAuthSigner(signerFor(name, seed)))
	if err != nil {
		return fmt.Errorf("authtest: 以 %q 身份连接设置中心 %s 失败: %w", name, centerURL, err)
	}
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{
			Name: name, Addr: CallerPlaceholderAddr, Description: "测试纯调用方身份（占位地址，不可投递）",
			EnrollToken: token, Pubkey: pubkey(seed),
			// 测试客户端扮演入口（门户 / 网页终端）：名片声明 portal，它自签的能力令牌
			// 才构成能力（第四步 D 收紧，见 service.RequireCap）。
			Capabilities: []string{protocol.CapPortal},
		})
	if err != nil {
		_ = c.Close()
		return fmt.Errorf("authtest: 构造 %q 的注册帧失败: %w", name, err)
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var roster protocol.RosterPayload
	if err := c.CallDecode(cctx, call, &roster); err != nil {
		_ = c.Close()
		return fmt.Errorf("authtest: 以 %q 身份登记纯调用方失败: %w", name, err)
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = c.Close()
		return errors.New("authtest: Harness 已关闭")
	}
	h.registered[name] = c
	h.mu.Unlock()
	h.startHeartbeats()
	return nil
}

// startHeartbeats 为已登记的纯调用方周期发心跳（只启动一次）。
func (h *Harness) startHeartbeats() {
	h.mu.Lock()
	if h.hbDone != nil || h.closed {
		h.mu.Unlock()
		return
	}
	done := make(chan struct{})
	h.hbDone = done
	h.mu.Unlock()
	go func() {
		tk := time.NewTicker(heartbeatInterval)
		defer tk.Stop()
		for {
			select {
			case <-done:
				return
			case <-tk.C:
				h.mu.Lock()
				conns := make(map[string]*spv2.Client, len(h.registered))
				for name, c := range h.registered {
					conns[name] = c
				}
				h.mu.Unlock()
				for name, c := range conns {
					event, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"),
						"heartbeat", protocol.HeartbeatPayload{Status: "ok"})
					if err != nil {
						continue
					}
					_ = c.Send(event)
				}
			}
		}
	}()
}

// rosterCall 用观察者身份拉一次名册（串行化：观察者连接是共享的）。
func (h *Harness) rosterCall(ctx context.Context) (protocol.RosterPayload, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	h.rosterMu.Lock()
	defer h.rosterMu.Unlock()
	h.mu.Lock()
	observer := h.observer
	h.mu.Unlock()
	if observer == nil {
		return protocol.RosterPayload{}, errors.New("authtest: 观察者连接还没建立（先 AttachCenter）")
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(observerName), spv2.ServiceRef("settings-center"), "roster", nil)
	if err != nil {
		return protocol.RosterPayload{}, fmt.Errorf("authtest: 构造 roster 调用失败: %w", err)
	}
	var roster protocol.RosterPayload
	if err := observer.CallDecode(cctx, call, &roster); err != nil {
		return protocol.RosterPayload{}, fmt.Errorf("authtest: 读取名册失败: %w", err)
	}
	return roster, nil
}

// resolveTarget 在名册里找 addr 对应的服务名（中心自身的地址对应 settings-center）。
// 服务刚起、还没注册完时最多等 rosterLookupWait；等不到返回空串（调用方只做懒握手）。
func (h *Harness) resolveTarget(ctx context.Context, self, addr string) string {
	h.mu.Lock()
	centerURL := h.centerURL
	h.mu.Unlock()
	if addr == centerURL {
		return "settings-center"
	}
	deadline := time.Now().Add(rosterLookupWait)
	for {
		roster, err := h.rosterCall(ctx)
		if err == nil {
			for _, card := range roster.Services {
				if card.Name != self && card.Addr == addr {
					return card.Name
				}
			}
		}
		if time.Now().After(deadline) {
			return ""
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// rosterHasCard 判断名册里有没有某个名字。
func rosterHasCard(roster protocol.RosterPayload, name string) bool {
	for _, card := range roster.Services {
		if card.Name == name {
			return true
		}
	}
	return false
}
