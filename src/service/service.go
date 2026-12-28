// Package service 是 SUMP v2 的服务骨架（Go 便捷库，非服务）：
// 注册 / 心跳 / 名册 / 断线自愈（重连 + 重新注册）/ 优雅下线（bye）/ SPv2 服务端 / 跳转调用。
// 协议本身见 protocol 包；非 Go 服务只需遵循 docs/concepts/protocol.md，不必使用本库。
package service

import (
	"context"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// Config 是服务启动配置（引导只靠它：自己的名字/地址 + 设置中心地址）。
type Config struct {
	Name              string        // 服务名（注册用）
	Title             string        // 中文短名（面板导航用，如「审批」）
	Listen            string        // 监听地址 host:port
	Center            string        // 设置中心 WS 地址
	HeartbeatInterval time.Duration // 心跳间隔（默认 15s；随名片声明，中心据此判定离线）
	ActionTimeout     time.Duration // 单次动作处理超时（默认 30s）
	Description       string        // 名片：功能简介
	Logger            *log.Logger   // 日志（默认 log.Default）
	// MaxMessageBytes 限制接收的单条 SPv2 消息（含帧）：入站 call/event/补报、
	// 出站 Call/Fire 的响应，以及中心注册/名册事件。正数生效；零或负数用默认 1 MiB 上限。
	// 限额在读取/解码前执行，超限关闭该连接；不限制发送方向。
	MaxMessageBytes int64
	// 以下出站连接池参数都是可选的：零值取默认，正数生效。
	//
	// 连接池按目标地址复用 SPv2 连接（hello 只做一次，并发调用共用同一条），只有
	// 「帧可证明未发出」的失败才自动重拨。
	PoolMaxPerTarget       int           // 每目标最多连接数（默认 4）
	PoolMaxInflightPerConn int           // 单条连接最多同时承担几个调用（默认 32）
	PoolMaxIdlePerTarget   int           // 每目标最多空闲保留数（默认 2）
	PoolIdleTimeout        time.Duration // 空闲连接保留时长，到期关闭（默认 60s）
	PoolMaxTotal           int           // 全进程出站连接上限（默认 64）
	PoolAcquireTimeout     time.Duration // 单目标或全局名额用尽时等待空位的上限（默认 2s）
	PoolDialAttempts       int           // 一次调用最多尝试几条连接（默认 2 = 首次 + 1 次重拨）
	// IdempotencyTTL 是 SPv2 幂等重放缓存的保留时长（默认 1h；<=0 用默认）。
	// 只对名片上声明 idempotent:true 且帧带 idempotency_key 的 call 生效：
	// 同一调用方用同一键重发时回原回执，处理器不再执行（见 spv2_bridge.go 的 buildSPv2）。
	IdempotencyTTL time.Duration
	// SecretFile 是秘密项（HandleSecret）的本地持久化文件路径。
	// 留空 = <name> 的默认路径（data/<name>-secret.json）；传 "-" 表示只放内存不落盘。
	SecretFile string
	// EnrollFile 是注册令牌文件路径（引导生成的 data/bootstrap/<服务名>.token）。
	// 非空时注册载荷带 enroll_token（鉴权严格时中心据此校验）；
	// 留空 = 不带令牌（strict 下注册会被拒，只有 off 调试模式还能注册）；
	// 指定了但读不到 / 为空 → 启动失败。
	EnrollFile string
	// KeyFile 是本服务的 Ed25519 私钥种子文件路径（32 字节种子的无填充 base64url）。
	// 空 = data/keys/<服务名>.key；文件不存在时启动生成，存在时读取；"-" 表示只放内存。
	// 公钥随 register 载荷上报（RegisterPayload.Pubkey），私钥用于给出站 hello 签名。
	KeyFile string
	// AuthMode 是入站连接认证口径：strict / off；空 = DefaultAuthMode（strict）。
	// off：不验签，from 是发送方自称（仅供本地调试，启动日志会打警告）；
	// strict：hello 必须验签，帧的 from.id 必须等于连接身份。
	AuthMode string
	// MetricsExtra 在 /metrics 与 metrics method 的本地快照后追加外部指标。
	MetricsExtra func(context.Context) []spv2.Metric
	// Capabilities 是随注册名片公开的能力标签（字符串数组；例如门户 / qq 声明 "portal"）。
	// 空 = 不声明（线上不出现该键）。名册卡片是唯一来源，见 protocol.ServiceCard.Capabilities。
	Capabilities []string
}

// Service 是服务实例：一条到设置中心的连接（注册 / 心跳 / 名册）+ 一个 SPv2 服务端。
type Service struct {
	cfg    Config
	logger *log.Logger

	native map[string]NativeMethod

	// methods 是 hello 卡上的完整 method 列表（buildSPv2 生成并校验过体积）。
	// 注册名片原样复用这一份，不另外维护第二份列表；Start 之后只读。
	methods []spv2.Method

	// ownerControl 是 owner 侧对账 / 控制面的实现（SetOwnerControl 注入；Start 前只写，
	// 之后只读）。nil = 两个 method 不注册（见 owner_control.go）。
	ownerControl OwnerControl

	settingsMu    sync.Mutex        // 设置声明与生效值
	settings      []settingEntry    // 已声明的设置项（按声明顺序）
	settingIndex  map[string]int    // 键 → settings 下标
	settingValues map[string]string // 最近一次成功应用的生效值（初始 = 预设）
	secrets       map[string]string // 秘密项的值（不进设置中心；由本服务持久化）
	// appliedSecrets 记录骨架是否成功应用过某个秘密项：落盘失败时只有这里为真才回滚。
	// 启动参数可能在骨架之外直接应用过值（如 reasoner 的 -llm-key），骨架不知道它，
	// 贸然回滚会把一个能用的值清掉。
	appliedSecrets  map[string]bool
	announceSeq     int64      // 设置回传（AnnounceSetting）的单调序号（settingsMu 保护）
	settingSeq      uint64     // 拉取发起、直接写入成功共用的本地顺序（settingsMu 保护）
	secretFileMu    sync.Mutex // 不同秘密项共用一个文件，只串行化读改写
	orderedSettings bool       // 只有内置 configure 处理器参与设置顺序协商

	mu                  sync.Mutex
	roster              map[string]protocol.ServiceCard
	centerSeq           uint64 // 到设置中心连接的代号（每拨一次号 +1，见 beginCenterConnection）
	rosterRev           int64  // 当前连接上已应用的名册版本（见 applyRoster）
	selfURL             string
	centerNative        *spv2.Client  // 当前 SPv2 中心连接（nil = 未连接）
	settingEvents       *centerEvents // 主动拉取和设置通知共用核对任务
	settingRegistration string        // 只与当前注册连接配对，不能用作身份凭据
	registering         chan struct{} // 另一条连接上的下发可能赶在本地装好注册回执前到达
	spv2Srv             *spv2.Server  // /spv2 服务端
	// pool 是出站连接池（Call/CallWithRef 的一跳从这里借连接）。
	pool       *connPool
	closed     bool            // Shutdown 后为真（阻止继续重连）
	started    bool            // Start 后为真（阻止再声明设置项）
	regs       int64           // 注册成功次数（日志用）
	lifeCtx    context.Context // Start 创建、Shutdown 取消；后台循环据此退出
	lifeCancel context.CancelFunc
	bg         sync.WaitGroup // 生命周期后台循环（只含可取消、可快速退出的）

	repMu       sync.Mutex     // 错误上报退避锁
	repThrottle reportThrottle // 错误上报防刷（见 report.go）

	// writeSecretsHook 仅供测试：非 nil 时替代 writeSecrets，用来稳定复现落盘失败。
	// 必须在 Start 前设置；运行期只读。
	writeSecretsHook func(map[string]string) error

	// 连接认证的签名密钥（Start 或首次用到时加载；加载成功后只读）。
	keyMu    sync.Mutex
	keySeed  []byte // Ed25519 私钥种子（32 字节）
	keyPub   string // 公钥（32 字节，无填充 base64url）
	keyReady bool   // keySeed / keyPub 是否已加载

	// capClock 是能力令牌 exp 判定用的「当前时间」；nil = time.Now。
	// 只供测试注入（见 capability.go 的 capabilityNow），生产不设置。
	capClock func() time.Time

	httpSrv      *http.Server
	healthChecks []spv2.HealthChecker // 依赖探针（AddHealthCheck 注入；Start 前）
}

// New 创建服务实例（尚未启动）。
func New(cfg Config) *Service {
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.ActionTimeout <= 0 {
		cfg.ActionTimeout = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	if cfg.SecretFile == "" {
		cfg.SecretFile = filepath.Join("data", cfg.Name+"-secret.json")
	}
	if cfg.IdempotencyTTL <= 0 {
		cfg.IdempotencyTTL = defaultIdempotencyTTL
	}
	if cfg.AuthMode == "" {
		cfg.AuthMode = DefaultAuthMode
	}
	po := poolDefaults(cfg)
	cfg.PoolMaxPerTarget = po.maxPerTarget
	cfg.PoolMaxInflightPerConn = po.maxInflightPerConn
	cfg.PoolMaxIdlePerTarget = po.maxIdlePerTarget
	cfg.PoolIdleTimeout = po.idleTimeout
	cfg.PoolMaxTotal = po.maxTotal
	cfg.PoolAcquireTimeout = po.acquireTimeout
	cfg.PoolDialAttempts = po.dialAttempts
	s := &Service{
		cfg:            cfg,
		logger:         cfg.Logger,
		native:         map[string]NativeMethod{},
		settingIndex:   map[string]int{},
		settingValues:  map[string]string{},
		secrets:        map[string]string{},
		appliedSecrets: map[string]bool{},
		roster:         map[string]protocol.ServiceCard{},
		rosterRev:      noRosterRevision,
	}
	s.pool = newConnPool(po, s.dialPeer, s.spv2Metrics)
	return s
}

// AddHealthCheck 注入依赖探针（必须在 Start 之前；Start 之后忽略并记日志）。
// 骨架自带的 center 探针始终排在第一位；注入的探针按注入顺序追加。
func (s *Service) AddHealthCheck(c spv2.HealthChecker) {
	if c == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		s.logger.Printf("%s: 忽略 Start 之后注入的健康探针", s.cfg.Name)
		return
	}
	s.healthChecks = append(s.healthChecks, c)
}

// centerHealthCheck 是骨架自带的依赖探针：设置中心连接是否在线。
// 未注册/连接断开时 /readyz 必须返回 fail（就绪语义不能恒 ok）。
func (s *Service) centerHealthCheck(context.Context) spv2.HealthCheck {
	s.mu.Lock()
	connected := s.centerNative != nil && !s.closed
	s.mu.Unlock()
	if connected {
		return spv2.HealthCheck{Name: "center", Status: spv2.StatusOK}
	}
	return spv2.HealthCheck{Name: "center", Status: spv2.HealthFail}
}

// NativeHandler 是原生 SPv2.1 method：直接读 call.Frame.Body，自己 Reply/ReplyError。
type NativeHandler func(ctx context.Context, call *spv2.Call) error

// NativeMethod 把一个原生 handler 与其服务卡声明绑在一起。
type NativeMethod struct {
	Method  spv2.Method
	Handler NativeHandler
}

// HandleNative 注册原生 SPv2.1 method。
func (s *Service) HandleNative(m spv2.Method, h NativeHandler) {
	if m.Name == "" || h == nil {
		s.logger.Printf("忽略非法原生 method 注册: name=%q", m.Name)
		return
	}
	if m.Version == 0 {
		m.Version = 1
	}
	if m.Shape == "" {
		m.Shape = spv2.ShapeCall
	}
	if m.Input == nil {
		m.Input = genericSchema()
	}
	if m.Output == nil {
		m.Output = genericSchema()
	}
	s.native[m.Name] = NativeMethod{Method: m, Handler: h}
}

// WsURL 返回自己的对外地址（Start 成功后有效）。
func (s *Service) WsURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selfURL
}

// Metrics 返回本服务 SPv2 服务端的指标注册表（Start 之前为 nil）。
// 服务自己的域指标（LLM / 工具 / 审批等）从这里记，才会出现在 /metrics 里。
func (s *Service) Metrics() *spv2.Registry { return s.spv2Metrics() }

// Roster 返回当前名册快照（按服务名排序）。
func (s *Service) Roster() []protocol.ServiceCard {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]protocol.ServiceCard, 0, len(s.roster))
	for _, c := range s.roster {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Start 启动 SPv2 服务端并**同步**接入设置中心（首次注册失败即返回错误——
// 引导配置错误要立刻可见）；之后由后台循环负责断线自愈（重连 + 重新注册）。
// 启动失败可重试。并发启动、重复启动和 Shutdown 后再启动均返回错误。
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return spv2.ErrConnClosed
	}
	if s.lifeCtx != nil && s.lifeCtx.Err() == nil {
		s.mu.Unlock()
		return fmt.Errorf("服务正在启动或已经启动")
	}
	// 生命周期 ctx：与启动 ctx 解耦——启动 ctx 只约束"注册这一段"，取消它
	// 不该让已经在跑的服务停止收发；真正的退出由 Shutdown 取消。
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	s.started = true
	s.lifeCtx, s.lifeCancel = lifeCtx, lifeCancel
	s.mu.Unlock()

	// 秘密项先落地：它们不在中心那边（中心没有值可下发），服务得自己带起来。
	s.loadSecrets()

	// 连接认证：先定死模式、再加载签名密钥。注册要带公钥、出站 hello 要签名，
	// 两者都依赖这把密钥——密钥文件坏了必须在启动时暴露，不能等到第一次拨号。
	if err := s.validateAuthMode(); err != nil {
		lifeCancel()
		return err
	}
	if err := s.ensureSigningKey(); err != nil {
		lifeCancel()
		return fmt.Errorf("加载签名密钥失败: %w", err)
	}
	s.logAuthMode()

	if err := s.buildSPv2(); err != nil {
		lifeCancel()
		return fmt.Errorf("构建 SPv2 服务卡失败: %w", err)
	}

	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		lifeCancel()
		return err
	}
	// spv2.md §12.1：每个服务必须实现 health / metrics 与 HTTP /healthz /readyz /metrics。
	// Mux() 一次挂好这四个端点；/spv2 仍由同一个 handler 承担。
	// 中心在写出 register 回执后即可从另一条连接下发 configure。
	// 首份名册尚未装好时只接收 HTTP 探针，避免拿空名册校验抢先到达的握手。
	// 这道门只在首次启动期间生效。后续断线仍靠本地名册通信。
	ready := make(chan struct{})
	mux := s.spv2Srv.Mux()
	httpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/spv2" {
			select {
			case <-ready:
			case <-lifeCtx.Done():
				http.Error(w, "服务已停止", http.StatusServiceUnavailable)
				return
			case <-r.Context().Done():
				return
			}
		}
		mux.ServeHTTP(w, r)
	})}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		lifeCancel()
		return spv2.ErrConnClosed
	}
	s.selfURL = "ws://" + ln.Addr().String() + "/spv2"
	s.httpSrv = httpSrv
	s.mu.Unlock()
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Printf("%s 服务端退出: %v", s.cfg.Name, err)
		}
	}()
	s.logger.Printf("%s 监听 %s", s.cfg.Name, s.selfURL)
	// 连接认证默认 strict（入站 hello 验签，帧的 from.id 必须等于连接身份，见 auth.go）；
	// 但主机与内核仍是信任边界：绑定非回环地址时下面这条日志会显式回声一次——
	// 把端口暴露到不可信网络之前，看到它的那个人应该先停一下（威胁模型见 docs/concepts/protocol.md §10.4）。
	if addr := ln.Addr().String(); addr != "" {
		host, _, _ := net.SplitHostPort(addr)
		if host != "127.0.0.1" && host != "::1" && host != "localhost" {
			s.logger.Printf("%s 监听在非回环地址 %s：连接认证默认 strict，但主机与内核仍是信任边界，请确认仅可信内网可达", s.cfg.Name, host)
		}
	}

	// 第一条注册连接在回执到达前尚未发布至 centerNative，也须能被 Shutdown 取消。
	registerCtx, cancelRegister := context.WithCancel(ctx)
	stop := context.AfterFunc(lifeCtx, cancelRegister)
	err = s.connectAndRegister(registerCtx)
	stop()
	cancelRegister()
	if err != nil {
		s.closeInbound()
		lifeCancel()
		return fmt.Errorf("注册失败: %w", err)
	}
	close(ready)
	s.goBackground(func() { s.watchCenter(lifeCtx) })
	return nil
}

// goBackground 启动一个生命周期后台循环；Shutdown 开始后不再接受新任务。
// 循环必须监听 lifeCtx 并在取消后尽快退出（不等待网络超时）。
func (s *Service) goBackground(fn func()) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.bg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.bg.Done()
		fn()
	}()
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// waitBackground 等待后台循环退出；只用于"已经取消并断开连接"之后，且必须有上限。
func (s *Service) waitBackground() {
	done := make(chan struct{})
	go func() {
		s.bg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.logger.Printf("%s 关闭等待超时：仍有后台循环未退出", s.cfg.Name)
	}
}

// Shutdown 尽力告别（bye，中心立即摘除名册）并关闭服务端与中心连接。
// 顺序：先取消/断开让阻塞的读写立刻失败，再等后台循环退出（有上限），绝不持锁等待。
func (s *Service) Shutdown() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.waitBackground()
		return
	}
	s.closed = true
	n := s.centerNative
	s.centerNative = nil
	s.settingEvents, s.settingRegistration = nil, ""
	cancel := s.lifeCancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	// 出站连接池：立刻关闭全部池内连接（不让空闲连接带着 goroutine 活到进程结束）。
	if s.pool != nil {
		s.pool.closeAll()
	}
	if n != nil {
		if ev, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef(s.cfg.Name), spv2.ServiceRef("settings-center"), "heartbeat",
			protocol.HeartbeatPayload{Status: "bye"}); err == nil {
			sent := make(chan struct{})
			go func() {
				_ = n.Send(ev)
				close(sent)
			}()
			select {
			case <-sent:
			case <-time.After(time.Second):
			}
		}
		_ = n.Close()
	}
	s.closeInbound()
	s.waitBackground()
}

// 已升级的 WebSocket 由 SPv2 负责，单独关闭 HTTP 监听不会让已连接的对端断线。
func (s *Service) closeInbound() {
	s.mu.Lock()
	httpSrv, native := s.httpSrv, s.spv2Srv
	s.mu.Unlock()
	if httpSrv != nil {
		_ = httpSrv.Close()
	}
	if native != nil {
		_ = native.Close()
	}
}

// ---------- 到设置中心的连接：注册 / 心跳 / 断线自愈 ----------

// noRosterRevision 是「这条连接上还没有应用过名册」的版本哨兵：任何真实版本都比它新
// （设置中心的 revision 从 0 起算，名册每次变化 +1）。
const noRosterRevision int64 = math.MinInt64

// beginCenterConnection 开启一代新的设置中心连接：名册的 revision 只在同一个中心进程
// （同一条连接）内可比——设置中心重启后会从 0 重新计数，跨连接比较会把新名册当成旧的。
// 每拨一次号就换一代并清空版本基线：新连接上的第一份快照（register 回执或 roster 事件）
// 照常应用，旧连接迟到的快照按代号丢弃。
func (s *Service) beginCenterConnection() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.centerSeq++
	s.rosterRev = noRosterRevision
	return s.centerSeq
}

// applyRoster 按版本单调应用一份设置中心的名册快照——register 回执与 roster 事件共用
// 这一个入口。已应用的名册版本只增不减：
//   - revision 更旧的快照一律丢弃；
//   - 同版本的快照只接受「不减少名册内容」的重播。设置中心每次名册变化都递增 revision，
//     同版本重播本该是同一份快照（重复应用幂等）；但仓库里的测试替身中心普遍用固定
//     revision 重播最新快照来收敛名册，一律丢弃会把它们打死——那不是真中心的形态；
//   - 同版本却会让某个已登记的服务消失的快照丢弃——这才是「旧数据盖掉新数据」的实际伤害。
//
// 丢弃时记一条日志，说明丢弃的是哪个版本、当前是哪个版本。
//
// 为什么必须比较版本：同一条到设置中心的连接上，调用的回执与 roster 事件由不同的
// goroutine 写出，到达顺序没有保证——回执携带的是它被处理那一刻的快照，可能比稍后
// 已收到的广播更旧。整份替换会把刚登记的身份（连公钥）从名册里抹掉，之后的下一次
// 名册事件之前都恢复不了（CI 里表现为 reasoner 握手被拒）。
//
// 这里只做「不拿旧数据覆盖新数据」：不等待、不重试，未知目标仍然立即报错。
// 返回是否真的应用了（false = 丢弃，原因已记日志）。
func (s *Service) applyRoster(seq uint64, r protocol.RosterPayload) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	if seq != s.centerSeq {
		cur := s.centerSeq
		s.mu.Unlock()
		s.logger.Printf("%s 丢弃名册快照：rev %d 来自旧的中心连接（第 %d 代，当前第 %d 代）",
			s.cfg.Name, r.Revision, seq, cur)
		return false
	}
	if r.Revision < s.rosterRev {
		cur := s.rosterRev
		s.mu.Unlock()
		s.logger.Printf("%s 丢弃名册快照：rev %d 比已应用 rev %d 旧", s.cfg.Name, r.Revision, cur)
		return false
	}
	if r.Revision == s.rosterRev {
		if missing := missingServiceLocked(s.roster, r); missing != "" {
			cur := s.rosterRev
			s.mu.Unlock()
			s.logger.Printf("%s 丢弃名册快照：rev %d 与已应用版本相同却缺少 %q（名册不会因旧快照变少）",
				s.cfg.Name, cur, missing)
			return false
		}
	}
	toClose := s.replaceRosterLocked(r)
	s.mu.Unlock()
	s.pool.closeStale(toClose)
	return true
}

// missingServiceLocked 返回当前名册里有、但快照里没有的第一个服务名（调用方持 s.mu）：
// 同版本快照只允许增补/更新，不允许把服务删掉。
func missingServiceLocked(current map[string]protocol.ServiceCard, r protocol.RosterPayload) string {
	next := make(map[string]bool, len(r.Services))
	for _, c := range r.Services {
		next[c.Name] = true
	}
	for name := range current {
		if !next[name] {
			return name
		}
	}
	return ""
}

// storeRoster 无条件整份替换名册（只给包内测试直接装名册用）。
// 生产路径（register 回执、roster 事件）必须走 applyRoster 的版本闸门，不要调这个。
func (s *Service) storeRoster(r protocol.RosterPayload) {
	s.mu.Lock()
	toClose := s.replaceRosterLocked(r)
	s.mu.Unlock()
	s.pool.closeStale(toClose)
}

// 名册按服务名比对，连接池按规范化地址复用。快照可能合并了下线和再注册，
// 同一地址被另一服务接管或登记的公钥改变时，不能再借出原来握手的连接。
func (s *Service) replaceRosterLocked(r protocol.RosterPayload) []*poolConn {
	next := make(map[string]protocol.ServiceCard, len(r.Services))
	for _, c := range r.Services {
		next[c.Name] = c
	}
	var retire []string
	for name, old := range s.roster {
		if old.Addr == "" {
			continue
		}
		c, present := next[name]
		if !present || c.Pubkey != old.Pubkey || spv2Addr(c.Addr) != spv2Addr(old.Addr) {
			retire = append(retire, spv2Addr(old.Addr))
		}
	}
	s.rosterRev = r.Revision
	s.roster = next
	return s.pool.retire(retire)
}

// ---------- 出站：跳转调用 ----------

// Call 访问目标服务：发一跳并等响应。to 支持 "self" 与服务名（查名册）。
// 连接按目标地址从池里借（复用，hello 只做一次）。
// 名册里查不到目标就立即返回「未知目标服务」：骨架不做隐式等待，降级还是重试由上层决定。
// 结果归属由帧头 from 逐跳自定（骨架在 spv2_bridge 里填本服务名），不是调用方的参数。
// 送达后的失败不重试——可能已被处理，重试需要幂等键（待定）。
func (s *Service) Call(ctx context.Context, to, action string, payload any, trace string) (msgpack.RawMessage, error) {
	return s.CallWithRef(ctx, spv2.ServiceRef(s.cfg.Name), to, action, payload, trace)
}

// CallWithRef 与 Call 相同，但帧头 from 由调用方给（spec §6.5 的 deliver/cancel/renew 需要
// from=agent + authority=runtime；普通跳转仍用 Call，from=本服务）。
func (s *Service) CallWithRef(ctx context.Context, from spv2.Ref, to, action string, payload any, trace string) (msgpack.RawMessage, error) {
	return s.CallWithRefHeader(ctx, from, to, action, payload, trace, CallHeader{})
}

// Fire 后台发起一跳（发出即完；完成与否仅记日志）。
// 失败时向设置中心上报一条（kind=fire）——链路跳转未送达属于值得集中可见的错误。
func (s *Service) Fire(to, action string, payload any, trace string) {
	s.mu.Lock()
	base := s.lifeCtx
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return // 关闭后不再发起新跳转（避免测试结束后还在打日志）
	}
	if base == nil {
		base = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(base, 60*time.Second)
		defer cancel()
		if _, err := s.Call(ctx, to, action, payload, trace); err != nil {
			if ctx.Err() != nil || s.isClosed() {
				return // 关闭导致的中断不是"未送达"，也不该在 Shutdown 之后写日志
			}
			s.logger.Printf("跳转 %s(%s) 未确认送达: %v", to, action, err)
			if to != "settings-center" {
				s.Report("fire", fmt.Sprintf("跳转 %s(%s) 未送达: %v", to, action, err))
			}
		}
	}()
}

// Resolve 解析跳转目标：支持 "self" 与服务名（查名册）。
// 名册里没有就立刻返回"未知目标服务"——骨架从不等待名册（Call/CallWithRef 直接回这个错误）。
func (s *Service) Resolve(to string) (name, addr string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resolveLocked(to)
}

// 地址与连接代次在同一份名册下读取。锁顺序固定为服务、连接池。
func (s *Service) resolveTarget(to string) (string, poolTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", poolTarget{}, spv2.ErrCode(spv2.CodeUnavailable, "服务已关闭，不再发起调用", false, nil)
	}
	name, addr, err := s.resolveLocked(to)
	if err != nil {
		return "", poolTarget{}, err
	}
	return name, s.pool.target(spv2Addr(addr)), nil
}

func (s *Service) resolveLocked(to string) (name, addr string, err error) {
	if to == "self" {
		return s.cfg.Name, s.selfURL, nil
	}
	card, ok := s.roster[to]
	if ok {
		return card.Name, card.Addr, nil
	}
	return "", "", fmt.Errorf("未知目标服务: %s", to)
}

// encodeInput 把任意载荷编码为 msgpack；已是 RawMessage 的原样透传。
func encodeInput(payload any) (msgpack.RawMessage, error) {
	if payload == nil {
		return nil, nil
	}
	if raw, ok := payload.(msgpack.RawMessage); ok {
		return raw, nil
	}
	return protocol.EncodePayload(payload)
}
