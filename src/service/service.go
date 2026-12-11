// Package service 是 SUMP v2 的服务骨架（Go 便捷库，非服务）：
// 注册 / 心跳 / 名册 / 断线自愈（重连 + 重新注册）/ 优雅下线（bye）/ SPv2 服务端 / 跳转调用。
// 协议本身见 protocol 包；非 Go 服务只需遵循 docs/concepts/protocol.md，不必使用本库。
package service

import (
	"context"
	"fmt"
	"log"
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
	Name   string // 服务名（注册用）
	Title  string // 中文短名（面板导航用，如「审批」）
	Listen string // 监听地址 host:port
	Center string // 设置中心 WS 地址
	// Standalone 为真时只启动 /spv2 服务端，不连接设置中心、不注册名册。
	// 供只被同域门面调用的内部服务（如 memory 域的 session/experience）使用。
	Standalone bool
	// Peers 是静态对端地址（服务名 → ws://.../spv2），只在 Resolve 查不到名册时兜底。
	// 独立模式没有名册，内部依赖必须靠它解析。
	Peers map[string]string
	// NativeFilter 过滤对外暴露的 native method（nil = 全暴露）。
	// 用于同一实现按角色拆成多个进程时，只发布本域方法。
	NativeFilter func(name string) bool
	// SettingFilter 过滤本进程声明/接受的设置键（nil = 全部）。
	// 内部服务用它只暴露自己域的键，门面据此做冲突检查。
	SettingFilter     func(key string) bool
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
	PoolAcquireTimeout     time.Duration // 单连接与每目标都满时等待空位的上限（默认 2s）
	PoolDialAttempts       int           // 一次调用最多尝试几条连接（默认 2 = 首次 + 1 次重拨）
	// RosterWaitTimeout 是「名册刚变化」窗口的长度（默认 1.5s，受调用 ctx 约束）：
	// 「注册回执先于 roster 广播」的瞬间，别的服务还没收到广播，立刻失败会让整条链停住；
	// 但名册长期没变时同一个名字就是真的不存在，等待只会白拖调用方。所以只有距最近一次
	// 名册加载/变化不足这个时长时才做有界等待（见 resolveWithinWindow）。Resolve 不等待。
	RosterWaitTimeout time.Duration
	// SecretFile 是秘密项（HandleSecret）的本地持久化文件路径。
	// 留空 = <name> 的默认路径（data/<name>-secret.json）；传 "-" 表示只放内存不落盘。
	SecretFile string
	// MetricsExtra 在 /metrics 与 metrics method 的本地快照后追加外部指标。
	MetricsExtra func(context.Context) []spv2.Metric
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
	appliedSecrets map[string]bool
	announceSeq    int64      // 设置回传（AnnounceSetting）的单调序号（settingsMu 保护）
	applyMu        sync.Mutex // 应用串行化：多个下发不并发进回调

	mu     sync.Mutex
	roster map[string]protocol.ServiceCard
	// rosterWake 在每次名册替换时关闭并换新：等名册的调用方据此立刻重试 Resolve，
	// 而不是轮询（见 resolveWithinWindow）。
	rosterWake chan struct{}
	// rosterLoadedAt 是最近一次名册加载/变化的时间（New 时置为启动时刻）：名册未命中的
	// 有界等待只在这个时间点之后的 RosterWaitTimeout 内生效（见 resolveWithinWindow）。
	rosterLoadedAt time.Time
	// rosterPullAt 是上次异步拉名册的时间（全局限速，见 requestRosterRefresh）。
	rosterPullAt time.Time
	peerOverride map[string]string // SetPeer 注入的地址（优先于 Config.Peers）
	selfURL      string
	centerNative *spv2.Client // 当前 SPv2 中心连接（nil = 未连接）
	spv2Srv      *spv2.Server // /spv2 服务端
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
	po, rosterWait := poolDefaults(cfg)
	cfg.PoolMaxPerTarget = po.maxPerTarget
	cfg.PoolMaxInflightPerConn = po.maxInflightPerConn
	cfg.PoolMaxIdlePerTarget = po.maxIdlePerTarget
	cfg.PoolIdleTimeout = po.idleTimeout
	cfg.PoolMaxTotal = po.maxTotal
	cfg.PoolAcquireTimeout = po.acquireTimeout
	cfg.PoolDialAttempts = po.dialAttempts
	cfg.RosterWaitTimeout = rosterWait
	s := &Service{
		cfg:            cfg,
		logger:         cfg.Logger,
		native:         map[string]NativeMethod{},
		settingIndex:   map[string]int{},
		settingValues:  map[string]string{},
		secrets:        map[string]string{},
		appliedSecrets: map[string]bool{},
		roster:         map[string]protocol.ServiceCard{},
		rosterWake:     make(chan struct{}),
		rosterLoadedAt: time.Now(), // 刚启动视为「名册刚载入」：第一个未命中调用仍可等一个窗口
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

// ProxyNative 替换已注册 native method 的处理器，保留其名片声明（schema / Tool）。
// 门面用它把本域方法原样透传给内部服务。未注册时返回 false。
func (s *Service) ProxyNative(name string, h NativeHandler) bool {
	m, ok := s.native[name]
	if !ok || h == nil {
		return false
	}
	m.Handler = h
	s.native[name] = m
	return true
}

// WsURL 返回自己的对外地址（Start 成功后有效）。
func (s *Service) WsURL() string { return s.selfURL }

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
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	s.started = true
	s.mu.Unlock()

	// 生命周期 ctx：与启动 ctx 解耦——启动 ctx 只约束"注册这一段"，取消它
	// 不该让已经在跑的服务停止收发；真正的退出由 Shutdown 取消。
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.lifeCtx, s.lifeCancel = lifeCtx, lifeCancel
	s.mu.Unlock()

	// 秘密项先落地：它们不在中心那边（中心没有值可下发），服务得自己带起来。
	s.loadSecrets()

	if err := s.buildSPv2(); err != nil {
		lifeCancel()
		return fmt.Errorf("构建 SPv2 服务卡失败: %w", err)
	}

	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		lifeCancel()
		return err
	}
	s.selfURL = "ws://" + ln.Addr().String() + "/spv2"

	// spv2.md §12.1：每个服务必须实现 health / metrics 与 HTTP /healthz /readyz /metrics。
	// Mux() 一次挂好这四个端点；/spv2 仍由同一个 handler 承担。
	s.httpSrv = &http.Server{Handler: s.spv2Srv.Mux()}
	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Printf("%s 服务端退出: %v", s.cfg.Name, err)
		}
	}()
	s.logger.Printf("%s 监听 %s", s.cfg.Name, s.selfURL)
	// 内部 WS 不做身份认证：信封里的 from 是发送方自称的字段，只在敏感动作上比对
	// （见 docs/concepts/protocol.md 的「信任边界」）。这条日志是部署前提的显式回声——
	// 把端口暴露到不可信网络之前，看到它的那个人应该先停一下。
	if addr := ln.Addr().String(); addr != "" {
		host, _, _ := net.SplitHostPort(addr)
		if host != "127.0.0.1" && host != "::1" && host != "localhost" {
			s.logger.Printf("%s 监听在非回环地址 %s：内部协议无身份认证，请确认仅可信内网可达", s.cfg.Name, host)
		}
	}

	if s.cfg.Standalone {
		s.logger.Printf("%s 独立模式：不连接设置中心（%s）", s.cfg.Name, s.selfURL)
		return nil
	}
	if err := s.connectAndRegister(ctx); err != nil {
		lifeCancel()
		_ = s.httpSrv.Close() // 注册失败即放弃启动：回收监听，不留“半个服务”
		return fmt.Errorf("注册失败: %w", err)
	}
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
	if s.httpSrv != nil {
		_ = s.httpSrv.Close()
	}
	s.waitBackground()
}

// ---------- 到设置中心的连接：注册 / 心跳 / 断线自愈 ----------

func (s *Service) setRoster(r protocol.RosterPayload) {
	s.replaceRoster(r, true)
}

// applyRosterPull 应用主动拉取到的名册（requestRosterRefresh 的回执）：与广播一样替换名册、
// 叫醒等名册的调用方，但只在内容确实变化时推进「名册刚变化」的窗口（见 replaceRoster）。
func (s *Service) applyRosterPull(r protocol.RosterPayload) {
	s.replaceRoster(r, false)
}

// replaceRoster 安装新名册。名册总是整份替换（名片里的 methods 也会更新）；只有当
// 「名字 → 地址」真的变了才叫醒等名册的调用方、清池内连接、推进窗口。重复收到同一份
// 快照是常态（最终一致），按名字集合判断「变化」是为了不被主动拉取反复重开窗口——
// 否则「窗口外立即报错」会重新变回「每个调用都等满上限」。
// bump=true 用于启动/重连的注册回执与 roster 广播：它们都算「名册刚加载或刚变化」，
// 即使内容没变也推进窗口；主动拉取传 false，只有名册真的变了才推进。
func (s *Service) replaceRoster(r protocol.RosterPayload, bump bool) {
	addrs := make(map[string]bool, len(r.Services))
	cards := make(map[string]protocol.ServiceCard, len(r.Services))
	for _, c := range r.Services {
		cards[c.Name] = c
		if c.Addr != "" {
			// 池按 /spv2 地址分键，名册里存的是服务根地址：先归一化再比对。
			addrs[spv2Addr(c.Addr)] = true
		}
	}
	now := time.Now()
	s.mu.Lock()
	changed := len(s.roster) != len(cards)
	if !changed {
		for name, card := range s.roster {
			if next, ok := cards[name]; !ok || next.Addr != card.Addr {
				changed = true
				break
			}
		}
	}
	s.roster = cards
	if changed || bump {
		s.rosterLoadedAt = now
	}
	if !changed {
		s.mu.Unlock()
		return
	}
	wake := s.rosterWake
	s.rosterWake = make(chan struct{})
	s.mu.Unlock()

	// 先叫醒等名册的调用方（R-027 窗口），再按新名册清掉"消失/换地址"目标的旧连接。
	if wake != nil {
		close(wake)
	}
	s.pool.rosterChanged(addrs)
}

// ---------- 出站：跳转调用 ----------

// Call 访问目标服务：发一跳并等响应。to 支持 "self" 与服务名（查名册）。
// 连接按目标地址从池里借（复用，hello 只做一次）；名册未命中时只在「名册刚变化」的
// 时间窗内做有界等待（R-027），窗口外立即报错并异步拉一次名册（见 resolveWithinWindow）。
// 结果归属由帧头 from 逐跳自定（骨架在 spv2_bridge 里填本服务名），不是调用方的参数。
// 送达后的失败不重试——可能已被处理，重试需要幂等键（待定）。
func (s *Service) Call(ctx context.Context, to, action string, payload any, trace string) (msgpack.RawMessage, error) {
	return s.CallWithRef(ctx, spv2.ServiceRef(s.cfg.Name), to, action, payload, trace)
}

// CallWithRef 与 Call 相同，但帧头 from 由调用方给（spec §6.5 的 deliver/cancel/renew 需要
// from=agent + authority=runtime；普通跳转仍用 Call，from=本服务）。
func (s *Service) CallWithRef(ctx context.Context, from spv2.Ref, to, action string, payload any, trace string) (msgpack.RawMessage, error) {
	name, addr, err := s.resolveWithinWindow(ctx, to)
	if err != nil {
		return nil, err
	}
	raw, err := encodeInput(payload)
	if err != nil {
		return nil, err
	}
	return s.callSPv2From(ctx, from, name, addr, action, raw, trace)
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

// SetPeer 热更新一个静态对端地址（名册不可见时优先于 Config.Peers）。
// 供独立服务在启动后接入后上线的依赖；名册可见时仍以名册为准。
func (s *Service) SetPeer(name, addr string) {
	if name == "" || addr == "" {
		return
	}
	s.mu.Lock()
	if s.peerOverride == nil {
		s.peerOverride = map[string]string{}
	}
	s.peerOverride[name] = addr
	s.mu.Unlock()
}

// Resolve 解析跳转目标：支持 "self" 与服务名（查名册/静态对端）。
// 它自己**从不等待**：解析不到就立刻返回"未知目标服务"。有界等待在调用侧
// （resolveWithinWindow），这样查询名册的地方不会被拖住。
func (s *Service) Resolve(to string) (name, addr string, err error) {
	if to == "self" {
		return s.cfg.Name, s.selfURL, nil
	}
	s.mu.Lock()
	card, ok := s.roster[to]
	override := s.peerOverride[to]
	s.mu.Unlock()
	if ok {
		return card.Name, card.Addr, nil
	}
	if override != "" {
		return to, override, nil
	}
	if addr, ok := s.cfg.Peers[to]; ok {
		return to, addr, nil
	}
	return "", "", fmt.Errorf("未知目标服务: %s", to)
}

// resolveWithinWindow 与 Resolve 相同，但"未知目标服务"时只在名册窗口内有界等待（R-027）：
// 名册是每进程一份的最终一致快照，注册回执先于 roster 广播；窗口期（距最近一次名册
// 加载/变化不足 RosterWaitTimeout）内立刻失败会让整条链停住，所以等到名册出现该名字
// （名册一变即被叫醒）。窗口外名册长期没变：这个名字就是真的不存在，立即回同一个错误
// （恢复连接池工作包之前的语义），并异步拉一次最新名册，让「对端刚注册、广播丢了」自愈。
func (s *Service) resolveWithinWindow(ctx context.Context, to string) (name, addr string, err error) {
	name, addr, err = s.Resolve(to)
	if err == nil {
		return name, addr, nil
	}
	deadline, inWindow := s.rosterWindowDeadline()
	if !inWindow {
		s.requestRosterRefresh()
		return "", "", err
	}
	for {
		s.mu.Lock()
		wake := s.rosterWake
		s.mu.Unlock()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", "", err
		}
		timer := time.NewTimer(remaining)
		select {
		case <-wake: // 名册换了：重试 Resolve
			timer.Stop()
		case <-timer.C:
			return "", "", err
		case <-ctx.Done():
			timer.Stop()
			return "", "", ctx.Err()
		}
		if name, addr, err = s.Resolve(to); err == nil {
			return name, addr, nil
		}
	}
}

// rosterWindowDeadline 返回当前名册窗口的截止时间（最近一次名册加载/变化 + RosterWaitTimeout）；
// 窗口已关闭或从未开启时 inWindow=false。
func (s *Service) rosterWindowDeadline() (deadline time.Time, inWindow bool) {
	s.mu.Lock()
	loaded := s.rosterLoadedAt
	s.mu.Unlock()
	if loaded.IsZero() {
		return time.Time{}, false
	}
	deadline = loaded.Add(s.cfg.RosterWaitTimeout)
	return deadline, time.Now().Before(deadline)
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
