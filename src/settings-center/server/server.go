// Package server 是设置中心的 WS 服务端：接受连接、分发消息。
package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/bootstrap"
	"github.com/NouSart/sump/settings-center/hub"
	"github.com/NouSart/sump/spv2"
)

// 注册鉴权的两种模式。
const (
	// AuthModeOff 不校验注册令牌（仅供本地调试；启动日志会打警告）。
	AuthModeOff = "off"
	// AuthModeStrict 要求 register 出示该名字的注册令牌（哈希常量时间比对），
	// 并把 pubkey 写入名册条目；缺失或错误一律 permission_denied、零副作用。
	AuthModeStrict = "strict"
	// DefaultAuthMode 是注册鉴权的默认口径：strict。off 只能显式指定。
	DefaultAuthMode = AuthModeStrict
)

// 设置中心自身的设置项（一切皆服务：中心也声明并应用自己的设置；本地应用，不经网络）。
const (
	selfServiceName            = "settings-center"
	settingSweepMS             = "sweep_ms"              // 离线扫描间隔（毫秒）
	settingHeartbeatFallbackMS = "heartbeat_fallback_ms" // 未声明心跳的服务判离线时的兜底间隔（毫秒）
)

// Config 是设置中心的启动配置。
type Config struct {
	Addr         string        // 监听地址（host:port；":0" 可随机端口）
	SettingsPath string        // 设置覆盖值文件路径（空 = 不落盘）
	Heartbeat    time.Duration // 心跳间隔预期（默认 15s；服务未声明心跳时用于离线判定）
	Sweep        time.Duration // 离线扫描间隔（默认 5s）
	// AuthMode 是注册鉴权模式：strict / off；空 = DefaultAuthMode（strict）。
	AuthMode string
	// EnrollmentPath 是「服务名 → 令牌哈希 + 门户标记」清单（引导生成的 data/bootstrap/enrollment.json）。
	// strict 模式必需且必须可读；off 模式尽量读（读不到时只影响声明 portal 标签的注册）。
	EnrollmentPath string
	// KeyFile 是设置中心自己的 Ed25519 私钥种子文件（32 字节种子的无填充 base64url）。
	// 空 = data/keys/settings-center.key；"-" = 只放内存；不存在则生成，存在则读取。
	// 内容不是 32 字节种子 → 启动失败（绝不静默重写，避免悄悄换身份）。
	KeyFile string

	// OnReport 是错误上报的消费挂点（可选）：每收到一条 report 调用一次。
	// nil = 只记日志；未来前端 / 落盘 / 富日志由此接入。
	OnReport func(from string, r protocol.ReportPayload)
}

// 同一计时项的核对和生效串行进行，扫描循环只需读取当前值。
type localInterval struct {
	atomic.Int64
	mu sync.Mutex
}

// Server 是设置中心服务实例。
type Server struct {
	cfg      Config
	hub      *hub.Hub
	settings *hub.Settings
	httpSrv  *http.Server
	spv2Srv  *spv2.Server
	ln       net.Listener
	logger   *log.Logger

	// authMode / enrollment 是注册鉴权口径（Start 时定死，运行期只读）：
	// enrollment 是「服务名 → 令牌哈希 + 门户标记」；strict 模式下注册据此校验令牌，
	// portal 标签准入（两种模式都校验，见 native.go 的 checkPortalTag）也据此判定。
	authMode   string
	enrollment bootstrap.Manifest
	// keyMu / keySeed / keyPub / keyReady 是设置中心自己的签名密钥（Start 时加载，
	// 之后只读）。出站连接的 hello 用它签名；自己的名册条目公开对应的公钥。
	keyMu    sync.Mutex
	keySeed  []byte
	keyPub   string
	keyReady bool
	// pendingHello 是 strict 模式下尚未与公钥绑定的 hello.auth：
	// 设置中心没有持久名册，某个名字第一次出现时还不知道它的公钥，
	// 真正的验签发生在 register（用载荷里的 pubkey）——见 hello_auth.go。
	pendingMu    sync.Mutex
	pendingHello map[string][]pendingHelloAuth

	sweepMS      localInterval // 离线扫描间隔（毫秒）
	hbFallbackMS localInterval // 心跳判定兜底（毫秒；可被设置覆盖）

	lifeCtx   context.Context // 离线扫描和中心主动发起的配置连接共用服务器生命周期
	cancel    context.CancelFunc
	stopOnce  sync.Once
	stopErr   error
	sweepWake chan struct{} // 扫描间隔变更时唤醒扫描循环（立即按新间隔重排）
}

// Start 启动设置中心（非阻塞）。
func Start(cfg Config, logger *log.Logger) (*Server, error) {
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = 15 * time.Second
	}
	if cfg.Sweep <= 0 {
		cfg.Sweep = 5 * time.Second
	}
	if cfg.Sweep.Milliseconds() == 0 || cfg.Heartbeat.Milliseconds() == 0 || cfg.Heartbeat.Milliseconds() > hub.MaxHeartbeatMS {
		return nil, errors.New("扫描及心跳间隔至少为 1ms，三个心跳周期不能超过 time.Duration 上限")
	}
	switch cfg.AuthMode {
	case "":
		cfg.AuthMode = DefaultAuthMode
	case AuthModeOff, AuthModeStrict:
	default:
		return nil, fmt.Errorf("未知注册鉴权模式 %q（只接受 strict / off）", cfg.AuthMode)
	}
	if cfg.EnrollmentPath == "" {
		cfg.EnrollmentPath = filepath.Join("data", "bootstrap", "enrollment.json")
	}
	var enrollment bootstrap.Manifest
	manifest, manifestErr := bootstrap.LoadManifest(cfg.EnrollmentPath)
	if cfg.AuthMode == AuthModeStrict {
		if manifestErr != nil {
			return nil, fmt.Errorf("strict 模式读取注册令牌清单失败（先跑 -bootstrap 生成 %s）: %w", cfg.EnrollmentPath, manifestErr)
		}
		enrollment = manifest
		logger.Printf("注册鉴权: strict（清单 %s，%d 个服务名，%d 个门户）", cfg.EnrollmentPath, len(manifest), countPortals(manifest))
	} else {
		logger.Printf("警告: 注册鉴权 off（仅供本地调试）——register 不校验注册令牌，不可对外暴露；部署请用默认的 -auth-mode strict")
		// 门户标签准入与鉴权模式无关：off 模式也读清单，只是读不到时只影响「声明 portal 的注册」
		// （一律拒绝），不影响既有的一键本地调试路径（其它注册照常放行）。
		switch {
		case manifestErr == nil:
			enrollment = manifest
			logger.Printf("门户标签准入: 按清单 %s 校验（%d 个门户）", cfg.EnrollmentPath, countPortals(manifest))
		case errors.Is(manifestErr, os.ErrNotExist):
			logger.Printf("警告: 找不到引导清单 %s——声明 portal 标签的注册一律拒绝（先跑 -bootstrap -portal <门户名>）", cfg.EnrollmentPath)
		default:
			logger.Printf("警告: 引导清单 %s 读不出来（%v）——声明 portal 标签的注册一律拒绝", cfg.EnrollmentPath, manifestErr)
		}
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	h := hub.New(logger)
	st, err := hub.NewSettings(cfg.SettingsPath, logger)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	s := &Server{cfg: cfg, hub: h, settings: st, ln: ln, logger: logger, sweepWake: make(chan struct{}, 1),
		authMode: cfg.AuthMode, enrollment: enrollment, pendingHello: map[string][]pendingHelloAuth{}}
	// 自己的签名密钥：加载失败就启动失败（strict 下各服务要用它的公钥验中心的 hello；
	// off 下中心出站也要签名——静默换成无密钥启动等于到用的时候才炸）。
	if err := s.ensureSigningKey(); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("加载设置中心签名密钥失败（密钥文件 %s）: %w", s.keyFileName(), err)
	}
	// 中心自己的名片也照引导清单的「门户」标记声明能力标签：清单是门户资格的唯一来源
	//（与 checkPortalTag 对其它服务的准入同一口径）。清单没把中心登记为门户时，
	// 中心的密钥只能签 hello / 部署凭据，签出来的 admin 令牌不被 set_setting 认。
	selfCaps := []string(nil)
	if entry, ok := s.enrollment[selfServiceName]; ok && entry.Portal {
		selfCaps = []string{protocol.CapPortal}
	}
	h.PutSelf(protocol.ServiceCard{
		Name:        selfServiceName,
		Title:       "设置中心",
		Addr:        "ws://" + ln.Addr().String() + "/spv2",
		Description: "服务注册 · 全局信息 · 设置与调度",
		Methods:     selfMethods(), // 与 hello 卡同一份声明，不维护第二份
		// 中心自己的验签公钥：各服务 strict 时用名册里的这一项验中心的 hello 签名
		//（中心主动连接下发设置走的就是这条路）。同一密钥文件 → 重启后公钥不变。
		Pubkey:       s.keyPub,
		Capabilities: selfCaps,
	})
	// 中心自身也是服务：声明自己的可设置项（预设 = 本次启动的引导值）。
	// 后两项是只读项：启动参数带起来的（换它要重启），进面板只为看得见。
	initial, err := st.DeclareLocal(selfServiceName, []protocol.Setting{
		{
			Key: settingSweepMS, Default: strconv.FormatInt(cfg.Sweep.Milliseconds(), 10),
			Label: "多久扫一遍谁掉线了", Hint: "按这个间隔检查一遍名册，超过时限没心跳的服务判为离线",
			Kind: "number", Unit: "ms",
		},
		{
			Key: settingHeartbeatFallbackMS, Default: strconv.FormatInt(cfg.Heartbeat.Milliseconds(), 10),
			Label: "等多久没动静算掉线", Hint: "服务自己没声明心跳间隔时，用这个时长兜底",
			Kind: "number", Unit: "ms",
		},
		{Key: "addr", Default: cfg.Addr, Label: "监听地址", ReadOnly: true},
		{Key: "settings", Default: cfg.SettingsPath, Label: "设置清单", ReadOnly: true},
	})
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	s.sweepMS.Store(cfg.Sweep.Milliseconds())
	s.hbFallbackMS.Store(cfg.Heartbeat.Milliseconds())
	// 先保留有效的引导值，再核对持久化的覆盖。启动时也要报告实际周期。
	for _, item := range initial {
		s.applyOrPush(selfServiceName, item, "startup")
	}
	native, err := newNativeServer(s)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	s.spv2Srv = native
	mux := http.NewServeMux()
	mux.Handle("/spv2", s.spv2Srv.Handler())
	s.httpSrv = &http.Server{Handler: mux}
	s.lifeCtx, s.cancel = context.WithCancel(context.Background())
	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Printf("服务退出: %v", err)
		}
	}()
	go s.sweepLoop()
	logger.Printf("settings-center 监听 ws://%s/spv2", ln.Addr())
	return s, nil
}

// sweepLoop 周期扫描心跳超时：判离线则摘除名册并广播。
// 间隔取当前生效值；sweep_ms 变更时被唤醒，立即按新间隔重排（不等旧档位走完）。
func (s *Server) sweepLoop() {
	for {
		timer := time.NewTimer(time.Duration(s.sweepMS.Load()) * time.Millisecond)
		select {
		case <-s.lifeCtx.Done():
			timer.Stop()
			return
		case <-s.sweepWake:
			timer.Stop()
		case <-timer.C:
			fallback := time.Duration(s.hbFallbackMS.Load()) * time.Millisecond
			if roster, changed := s.hub.Sweep(time.Now(), fallback); changed {
				s.hub.Broadcast(roster)
			}
		}
	}
}

// Addr 返回实际监听地址（host:port）。
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Shutdown 关闭服务。
func (s *Server) Shutdown() error {
	s.stopOnce.Do(func() {
		s.cancel()
		s.hub.Stop()
		s.stopErr = errors.Join(s.httpSrv.Close(), s.spv2Srv.Close())
	})
	return s.stopErr
}

// applyOrPush 落地一次设置变更：设置中心自身 → 本地应用并广播结果；
// 其余服务 → 异步逐键下发（不阻塞调用方，结果与失败以 settings 事件回传）。
func (s *Server) applyOrPush(service string, item hub.Push, cause string) {
	if service != selfServiceName {
		go s.pushSettings(service, []hub.Push{item}, cause)
		return
	}
	res, current := s.applyLocal(item)
	if !current {
		return
	}
	if !res.OK {
		s.logger.Printf("设置应用失败（本地）: %s.%s: %s", service, item.Key, res.Error)
	} else if cause != "startup" || item.Overridden {
		s.logger.Printf("设置生效（本地）: %s.%s = %q", service, item.Key, item.Value)
	}
	if cause != "startup" {
		s.broadcastSettings(protocol.SettingsEventPayload{Cause: cause, Service: service, Results: []protocol.SettingResult{res}})
	}
}

func (s *Server) applyLocal(item hub.Push) (protocol.SettingResult, bool) {
	interval := &s.sweepMS
	if item.Key == settingHeartbeatFallbackMS {
		interval = &s.hbFallbackMS
	}
	interval.mu.Lock()
	defer interval.mu.Unlock()
	if !s.settings.BeginPush(selfServiceName, &item) {
		return protocol.SettingResult{}, false
	}
	res := protocol.SettingResult{Key: item.Key, Value: item.Value, Revision: item.Revision}
	err := s.applySelfSetting(item.SettingView)
	res.OK = err == nil
	if err != nil {
		res.Error = err.Error()
	}
	res.State = item.Outcome(res.OK)
	actual := strconv.FormatInt(interval.Load(), 10)
	return res, s.settings.FinishLocal(selfServiceName, item, res.OK, actual)
}

func (s *Server) completeSetting(service string, item hub.Push, r *protocol.SettingResult) {
	r.State = item.Outcome(r.OK)
	if r.State == protocol.SettingUnconfirmed && !item.Unconfirmed {
		r.Error = "未能直接下发，服务可能已主动拉取，执行结果待核实"
	}
	if !s.settings.FinishPush(service, item, r.OK) {
		if item.Registration == "" && (r.OK || item.Unconfirmed) {
			s.logger.Printf("configure 旧请求可能已生效，顺序待核实 service=%q key=%q", service, r.Key)
		}
		r.Key = "" // 旧结果不参与本批事件
	}
}

// pushSettings 逐键下发 configure，仅对尚未发送的项重试连接。
func (s *Server) pushSettings(service string, items []hub.Push, cause string) {
	results := make([]protocol.SettingResult, len(items))
	for i, it := range items {
		results[i] = protocol.SettingResult{Key: it.Key, Registration: it.Registration, Revision: it.Revision}
	}
	remaining := make([]int, 0, len(items))
	for i := range items {
		remaining = append(remaining, i)
	}

	var lastErr error
	const attempts = 3
	for attempt := 0; attempt < attempts && len(remaining) > 0; attempt++ {
		if attempt > 0 {
			wait := 500 * time.Millisecond
			if attempt == 2 {
				wait = 2 * time.Second
			}
			select {
			case <-s.lifeCtx.Done():
				return
			case <-time.After(wait):
			}
		}
		if s.lifeCtx.Err() != nil {
			return
		}
		var card protocol.ServiceCard
		var ok bool
		if attempt == attempts-1 {
			card, ok = s.hub.LookupForPush(service, items, remaining, cause)
		} else {
			card, ok = s.hub.Lookup(service)
		}
		if !ok {
			lastErr = errors.New("服务不在名册（可能已离线）")
			continue
		}
		remaining, lastErr = s.pushAttemptSPv2(service, card, items, remaining, results)
	}
	if s.lifeCtx.Err() != nil {
		return
	}
	deliverErr := "未送达"
	if lastErr != nil {
		deliverErr = "未送达: " + lastErr.Error()
	}
	for _, i := range remaining {
		results[i].Error = deliverErr
	}

	current := results[:0]
	for i, item := range items {
		r := results[i]
		if r.State == "" {
			s.completeSetting(service, item, &r)
		}
		if r.Key == "" || !s.settings.Current(service, item) {
			continue
		}
		if item.Secret {
			if r.OK {
				s.logger.Printf("configure 已推送: %s.%s（秘密，不回显）", service, r.Key)
			} else {
				// 服务的错误文本可能包含原始输入。事件和日志都只保留处理结果。
				r.Error = "秘密项未确认生效，请核对目标服务的设置状态"
				s.logger.Printf("configure 推送未确认: %s.%s（秘密）", service, r.Key)
			}
		} else if r.OK {
			s.logger.Printf("configure 已推送: %s.%s = %q", service, r.Key, r.Value)
		} else if r.State == protocol.SettingUnconfirmed {
			s.logger.Printf("configure 推送未确认: %s.%s", service, r.Key)
		} else {
			s.logger.Printf("configure 推送未生效: %s.%s: %s", service, r.Key, r.Error)
		}
		current = append(current, r)
	}
	s.broadcastSettings(protocol.SettingsEventPayload{Cause: cause, Service: service, Results: current})
}

// broadcastSettings 广播设置事件。面板据此刷新，目标服务可核对结果未知的那一项。
func (s *Server) broadcastSettings(p protocol.SettingsEventPayload) {
	s.hub.BroadcastEvent(protocol.TypeSettings, p)
}

// applySelfSetting 应用设置中心自身的设置项（本地生效，不经网络）。
func (s *Server) applySelfSetting(v protocol.SettingView) error {
	value, minMS := v.Value, int64(100)
	if !v.Overridden {
		// 重置只信任本次启动已校验的引导值，不放宽手动覆盖的下限。
		value, minMS = v.Default, 1
	}
	maxMS := int64(math.MaxInt64) / int64(time.Millisecond)
	switch v.Key {
	case settingSweepMS:
	case settingHeartbeatFallbackMS:
		maxMS = hub.MaxHeartbeatMS
	default:
		return fmt.Errorf("未声明的设置项 %q", v.Key)
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < minMS || n > maxMS {
		return fmt.Errorf("需要 ≥%d 且 ≤%d 的整数（毫秒）", minMS, maxMS)
	}
	if v.Key == settingHeartbeatFallbackMS {
		s.hbFallbackMS.Store(n)
	} else if s.sweepMS.Swap(n) != n {
		select { // 唤醒扫描循环：立即按新间隔重排
		case s.sweepWake <- struct{}{}:
		default:
		}
	}
	return nil
}
