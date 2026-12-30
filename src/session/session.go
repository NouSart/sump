// Package session 是会话私有数据的权威服务：对话记录、任务、work 账本与
// A2A 队列、上下文原材料、整理池。
//
// 边界：只碰会话私有库（memory/store）。共享经验（长期记忆 / 经验网 / 会话目录）
// 不在这里——那是 experience 域的事，本包不 import 它的任何实现；两个域之间
// 只有 SPv2 协议。上下文组装只发生在 context：纯函数 assemble 只吃会话库快照，
// 不注入共享记忆（记忆四节仍由 experience 提供，由 facade 在快照之上现注入）。
package session

import (
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/session/store"
)

// Config 是 session 服务的启动配置。
type Config struct {
	Name              string        // 服务名（注册用，默认 session）
	Listen            string        // 监听地址 host:port
	Center            string        // 设置中心 WS 地址（同伴一律取自名册）
	Store             *store.Store  // 会话库（私有：messages / tasks / conversations / work）
	HistoryLimit      int           // context 返回的最近记录条数（默认 12）
	DBPath            string        // 会话库路径（只读项展示用：换它要重启）
	HeartbeatInterval time.Duration // 心跳间隔（默认 15s）
	Logger            *log.Logger   // 日志（New 的 logger 为空时用它；再空则 log.Default）
	// OwnerClient 是执行服务的可注入口（可选，默认 nil）。
	// nil 时 pause / resume 回 unavailable、call_status 不判 orphaned、cancel 走本地语义；
	// 生产实现由 main.go 的 session 角色在 Start 前用 SetOwnerClient 注入
	// （NewSPv2OwnerClient），不用 Config 传——客户端要拿本服务骨架做出站一跳。
	OwnerClient OwnerClient
	// EnrollFile / KeyFile / AuthMode 是连接认证的启动参数，原样交给骨架：
	// 注册令牌文件（空 = 不带令牌；指定了但读不到 → 启动失败）、
	// 签名密钥文件（空 = data/keys/<服务名>.key；"-" = 只放内存）、
	// 入站认证口径 strict / off（空 = 骨架默认 strict；off 仅供本地调试）。
	EnrollFile, KeyFile, AuthMode string
}

// 本域默认值。
const (
	defaultName         = "session" // 服务名
	defaultHistoryLimit = 12        // context 带的最近消息条数
)

// Server 是 session 服务实例（服务骨架 + 会话库）。
type Server struct {
	*service.Service

	cfg    Config
	logger *log.Logger

	setMu               sync.Mutex // 运行时可设项（设置下发即时生效）
	historyLimit        int        // context 返回的最近消息条数
	stepLeaseMS         int        // step_open 认领租约时长（毫秒；M2 S1a）
	reconcileIntervalMS int        // 账本对账周期（毫秒；M2 S1c-2）
	callAcceptTimeoutMS int        // 调用开账后的受理期限（毫秒；M2 S1c-2）
	callExecTimeoutMS   int        // 无期限字段调用的执行期限兜底（毫秒；M2 S1c-2）
	deliverRetryMS      int        // completing 交付的重发等待（毫秒；M2 S1c-2）

	// nowFn 是账本对账的可注入时钟（nil = time.Now）；测试用它推进「当前时间」。
	nowFn func() time.Time

	ownerMu     sync.RWMutex // ownerClient 的注入/读取（Start 前后都可能问）
	ownerClient OwnerClient  // 执行服务客户端（可空：nil 有明确语义，见 owner_client.go）

	reconcileMu     sync.Mutex                     // 周期对账的 owner 离线退避（reconcile.go）
	reconcileOwners map[string]ownerReconcileState // owner service → 连续失败次数与下次可问时间
}

// New 创建实例并注册动作（对外 / 内部 method 都进名片，只有对外 method 可能作为模型工具）。
func New(cfg Config, logger *log.Logger) *Server {
	if cfg.Name == "" {
		cfg.Name = defaultName
	}
	if cfg.HistoryLimit <= 0 {
		cfg.HistoryLimit = defaultHistoryLimit
	}
	if logger == nil {
		logger = cfg.Logger
	}
	if logger == nil {
		logger = log.Default()
	}
	s := &Server{cfg: cfg, logger: logger, historyLimit: cfg.HistoryLimit, stepLeaseMS: defaultStepLeaseMS, ownerClient: cfg.OwnerClient}
	s.Service = service.New(service.Config{
		Name:              cfg.Name,
		Title:             "会话",
		Listen:            cfg.Listen,
		Center:            cfg.Center,
		HeartbeatInterval: cfg.HeartbeatInterval,
		EnrollFile:        cfg.EnrollFile,
		KeyFile:           cfg.KeyFile,
		AuthMode:          cfg.AuthMode,
		Description:       "会话服务：对话记录、任务、work 账本与上下文原材料（会话私有数据；不组装记忆）",
		Logger:            logger,
	})
	// 可设置项：只声明本域——历史条数可调；库路径是库身份（运行中换库不做）。
	s.HandleSetting("context.history_limit", strconv.Itoa(cfg.HistoryLimit), func(v string) error {
		n, err := parseNonNeg(v)
		if err != nil {
			return err
		}
		s.setMu.Lock()
		s.historyLimit = n
		s.setMu.Unlock()
		return nil
	}, service.Label("每次带上多少条旧对话"),
		service.Hint("每轮带入的最近对话条数。填 0 只保留当前输入和本轮工具配对。"),
		service.As("number"),
		service.Unit("count"))
	s.HandleSetting("step.lease_ms", strconv.Itoa(defaultStepLeaseMS), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("需要 >0 的整数（毫秒），收到 %q", v)
		}
		s.setMu.Lock()
		s.stepLeaseMS = n
		s.setMu.Unlock()
		return nil
	}, service.Label("单步认领租约时长"),
		service.Hint("step_open 认领后的租约时长（毫秒）；须不小于模型调用超时加余量，过期后可重新认领"),
		service.As("number"),
		service.Unit("ms"))
	s.HandleSetting("reconcile.interval_ms", strconv.Itoa(defaultReconcileIntervalMS), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("需要 >0 的整数（毫秒），收到 %q", v)
		}
		s.setMu.Lock()
		s.reconcileIntervalMS = n
		s.setMu.Unlock()
		return nil
	}, service.Label("账本对账周期"),
		service.Hint("周期扫库对账的间隔（毫秒）；启动时先扫一遍，之后按本间隔逐轮"),
		service.As("number"),
		service.Unit("ms"))
	s.HandleSetting("call.accept_timeout_ms", strconv.Itoa(defaultCallAcceptTimeoutMS), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("需要 >0 的整数（毫秒），收到 %q", v)
		}
		s.setMu.Lock()
		s.callAcceptTimeoutMS = n
		s.setMu.Unlock()
		return nil
	}, service.Label("调用受理期限"),
		service.Hint("开账后等待受理的期限（毫秒）。超时后逐项核对，无法安全补发时记录结果待核实"),
		service.As("number"),
		service.Unit("ms"))
	s.HandleSetting("call.exec_timeout_ms", strconv.Itoa(defaultCallExecTimeoutMS), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("需要 >0 的整数（毫秒），收到 %q", v)
		}
		s.setMu.Lock()
		s.callExecTimeoutMS = n
		s.setMu.Unlock()
		return nil
	}, service.Label("调用执行期限兜底"),
		service.Hint("已受理调用未声明 exec_deadline_ms 时的等待期限（毫秒）。到期仍无最终回报时记录待核实，工具可能仍在执行"),
		service.As("number"),
		service.Unit("ms"))
	s.HandleSetting("deliver.retry_ms", strconv.Itoa(defaultDeliverRetryMS), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("需要 >0 的整数（毫秒），收到 %q", v)
		}
		s.setMu.Lock()
		s.deliverRetryMS = n
		s.setMu.Unlock()
		return nil
	}, service.Label("交付重发等待"),
		service.Hint("交付落账后等待入口确认的时长（毫秒）；超过仍未收口的对账会以 deliver 阶段唤醒 agent 重发同一 deliver_id"),
		service.As("number"),
		service.Unit("ms"))
	s.HandleReadOnly("db", cfg.DBPath)
	// 全部动作的 SPv2.1 原生入口（/spv2 直接解 body）。
	s.registerNative()
	return s
}

// parseNonNeg 解析非负整数（设置项校验）。
func parseNonNeg(v string) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("需要 ≥0 的整数，收到 %q", v)
	}
	return n, nil
}

// SetOwnerClient 注入执行服务客户端（生产实现见 owner_client_spv2.go）。
// 可在 Start 前后调用；控制与对账都通过 owner() 取当前值。
func (s *Server) SetOwnerClient(c OwnerClient) {
	s.ownerMu.Lock()
	s.ownerClient = c
	s.ownerMu.Unlock()
}

// owner 返回当前注入的 owner 客户端（nil = 未接 owner，调用点按 nil 的诚实语义处理）。
func (s *Server) owner() OwnerClient {
	s.ownerMu.RLock()
	defer s.ownerMu.RUnlock()
	return s.ownerClient
}

// currentHistoryLimit 返回当前生效的最近消息条数（锁内读）。
func (s *Server) currentHistoryLimit() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.historyLimit
}

// currentStepLeaseMS 返回当前生效的单步认领租约时长（锁内读；
// 裸构造的 Server 未设值时用默认，租约没有「0 = 无限」的语义）。
func (s *Server) currentStepLeaseMS() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.stepLeaseMS <= 0 {
		return defaultStepLeaseMS
	}
	return s.stepLeaseMS
}

// currentReconcileIntervalMS 返回当前生效的对账周期（锁内读；裸构造未设值用默认）。
func (s *Server) currentReconcileIntervalMS() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.reconcileIntervalMS <= 0 {
		return defaultReconcileIntervalMS
	}
	return s.reconcileIntervalMS
}

// currentCallAcceptTimeoutMS 返回当前生效的调用受理期限（锁内读；裸构造未设值用默认）。
func (s *Server) currentCallAcceptTimeoutMS() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.callAcceptTimeoutMS <= 0 {
		return defaultCallAcceptTimeoutMS
	}
	return s.callAcceptTimeoutMS
}

// currentCallExecTimeoutMS 返回当前生效的执行期限兜底（锁内读；裸构造未设值用默认）。
func (s *Server) currentCallExecTimeoutMS() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.callExecTimeoutMS <= 0 {
		return defaultCallExecTimeoutMS
	}
	return s.callExecTimeoutMS
}

// currentDeliverRetryMS 返回当前生效的交付重发等待（锁内读；裸构造未设值用默认）。
func (s *Server) currentDeliverRetryMS() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.deliverRetryMS <= 0 {
		return defaultDeliverRetryMS
	}
	return s.deliverRetryMS
}

// now 是对账用的「当前时间」（nowFn 可注入，测试用它推进时间）。
func (s *Server) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}
