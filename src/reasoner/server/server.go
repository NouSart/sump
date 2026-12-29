package server

// reasoner 服务的核心：把单步推理相关动作注册到服务骨架（注册 / 心跳 /
// 名册 / 断线自愈 / 告别见 service 包）。生产路径是无状态单步 stepRun
// （step_run.go）：每次账本唤醒认领一步、调一次模型、落账派发 / 交付即释放
// 全部上下文；后续步骤由会话服务的唤醒驱动，服务不驻留循环、不持有会话状态。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// Config 是 reasoner 的启动配置（引导只靠它：自己的名字/地址 + 设置中心地址）。
type Config struct {
	Name              string        // 服务名（注册用）
	Listen            string        // 监听地址 host:port
	Center            string        // 设置中心 WS 地址
	HeartbeatInterval time.Duration // 心跳间隔（默认 15s）
	Session           string        // 会话服务名（默认 session——对话历史、工作、任务、调用账本）
	Experience        string        // 经验服务名（默认 experience——长期记忆、经验网、共享目录）
	Images            string        // 图片服务名（默认 images——推理前取图内联）
	LLM               llm.Client    // 初始 LLM 客户端（测试注入 Fake 用；启动 Key 非空时由服务按 LLMBase/LLMKey/LLMModel 重建）
	LLMBase           string        // LLM API 地址（llm.base 的启动值）
	LLMModel          string        // LLM 模型名（llm.model 的启动值）
	LLMKey            string        // LLM API Key 的启动值（-llm-key / 环境变量；空 = 未配置）
	ToolConcurrency   int           // 单步内工具并发上限（默认 10；负值 = 不限制）
	ToolTimeout       time.Duration // 单个工具调用的执行超时（默认 60s）
	ExperienceTimeout time.Duration // 单次 experience 注入的超时（默认 2s；长期记忆是软依赖，超时只降级）
	NotifyMode        string        // 工具结果通知模式："each"（逐条唤醒，默认）/ "batch"（攒批唤醒）；设置中心 tool.notify_mode 覆盖此项
	Reflect           bool          // 交付后是否复盘写经验（零值关闭；main.go 打开。测试默认不打开：复盘会多花一次模型调用）
	Share             bool          // 复盘时是否把任务摘要发布到共享经验库（零值关闭；main.go 默认打开）
	SecretFile        string        // 秘密项（llm.key）的本地持久化路径（空 = data/<name>-secret.json；"-" = 不落盘）
	// EnrollFile / KeyFile / AuthMode 是连接认证的启动参数，原样交给骨架：
	// 注册令牌文件（空 = 不带令牌；指定了但读不到 → 启动失败）、
	// 签名密钥文件（空 = data/keys/<服务名>.key；"-" = 只放内存）、
	// 入站认证口径 strict / off（空 = 骨架默认 strict；off 仅供本地调试）。
	EnrollFile, KeyFile, AuthMode string
}

// Server 是 reasoner 服务实例（服务骨架 + 推理配置）。
type Server struct {
	*service.Service

	cfg    Config
	logger *log.Logger

	// 测试注入（生产不设置）：租约扣减 / work 状态推进的同包断言用。
	a2a *a2aHooks // A2A 最小闭环的测试注入点（生产 nil）

	leaseChargeHook func(context.Context, string) error
	tokenChargeHook func(ctx context.Context, trace string, tokens int) error
	workStatusHook  func(trace, status string)

	setMu   sync.Mutex    // 运行时可设项锁（设置下发 / 拉取即时生效）
	notify  string        // 工具结果通知模式（each / batch）
	conc    int           // 单步内工具并发上限（-1 = 不限制）
	timeout time.Duration // 单个工具调用的执行超时
	expTime time.Duration // 单次 experience 注入的超时（长期记忆是软依赖）
	reflect bool          // 交付后是否复盘写经验（reflect.on）
	share   bool          // 复盘摘要是否进共享经验库（share.on）

	stepMu     sync.Mutex      // 后台单步生命周期锁（关闭闸门 + 并发计数 + WaitGroup 计数）
	stepClosed bool            // 已开始关闭：不再受理新的后台单步
	stepActive int             // 在途后台单步数
	stepLimit  int             // 后台单步并发上限（New 默认 defaultStepConcurrency；饱和时回受理回执但不新起单步，触发仍在账本由对账重派）
	stepCtx    context.Context // 后台单步的生命周期 ctx（New 创建，Shutdown 取消；不受请求超时约束）
	stepCancel context.CancelFunc
	stepWG     sync.WaitGroup // 在途后台单步（Shutdown 有上限地等待其退出）

	liveMu     sync.RWMutex // 可热改运行配置快照锁（LLM 客户端 / 服务名）
	llm        llm.Client   // 当前 LLM 客户端（llm.base/model/key 任一变化即重建；Key 为空 = nil）
	llmBase    string       // 当前 LLM API 地址（重建用）
	llmModel   string       // 当前 LLM 模型名（重建用）
	llmKey     string       // 当前 LLM API Key（重建用；空 = 无 Key）
	session    string       // 当前会话服务名
	experience string       // 当前经验服务名
	images     string       // 当前图片服务名
}

const (
	// defaultStepConcurrency 是后台单步并发上限：饱和时受理回执照常、不新起单步并记指标，
	// 触发已持久化由对账重派，不无限堆 goroutine。
	defaultStepConcurrency = 64
	// stepCommitMargin 是每次后台尝试给自己留的提交余量：预算取 step_open 的 lease_until
	// 减这段余量，到点取消本步后续调用（提交本身另有 claim_id/租约围栏）。
	stepCommitMargin = 15 * time.Second
	// stepSaturatedMetric 统计后台单步并发饱和、未启动的次数（低基数）。
	stepSaturatedMetric = "sump_reasoner_step_saturated_total"
)

// New 创建实例并注册动作。
func New(cfg Config, logger *log.Logger) *Server {
	if cfg.Session == "" {
		cfg.Session = "session"
	}
	if cfg.Experience == "" {
		cfg.Experience = "experience"
	}
	if cfg.Images == "" {
		cfg.Images = "images"
	}
	if cfg.ToolConcurrency == 0 {
		cfg.ToolConcurrency = 10
	}
	if cfg.ToolTimeout <= 0 {
		cfg.ToolTimeout = 60 * time.Second
	}
	if cfg.ExperienceTimeout <= 0 {
		cfg.ExperienceTimeout = 2 * time.Second
	}
	if cfg.NotifyMode == "" {
		cfg.NotifyMode = "each"
	}
	stepCtx, stepCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg: cfg, logger: logger,
		notify:  cfg.NotifyMode,
		conc:    cfg.ToolConcurrency,
		timeout: cfg.ToolTimeout,
		expTime: cfg.ExperienceTimeout,
		reflect: cfg.Reflect,
		share:   cfg.Share,

		stepCtx:    stepCtx,
		stepCancel: stepCancel,
		stepLimit:  defaultStepConcurrency,

		llm:        cfg.LLM,
		session:    cfg.Session,
		experience: cfg.Experience,
		images:     cfg.Images,
		llmBase:    cfg.LLMBase,
		llmModel:   cfg.LLMModel,
	}
	s.Service = service.New(service.Config{
		Name:              cfg.Name,
		Title:             "对话",
		Listen:            cfg.Listen,
		Center:            cfg.Center,
		HeartbeatInterval: cfg.HeartbeatInterval,
		EnrollFile:        cfg.EnrollFile,
		KeyFile:           cfg.KeyFile,
		AuthMode:          cfg.AuthMode,
		SecretFile:        cfg.SecretFile,
		Description:       "LLM 无状态单步推理：账本唤醒后经 step_open 从会话服务组装上下文，调一次模型，step_commit 落账并派发 / 交付",
		// 名片不在这里手写：注册时由骨架把已注册的 native method 原样带进名册。
		// method 是唯一声明：动作名、tool / long_running / batchable 与 input/output
		// 都取自 src/reasoner/server/native.go 的 spv2.Method。
		Logger: logger,
	})
	// 可设置项：预设 = 本服务的启动引导值（来源由服务自己决定，见 main.go 的 flag）。
	s.HandleSetting("tool.notify_mode", cfg.NotifyMode, func(v string) error {
		if v != "each" && v != "batch" {
			return fmt.Errorf("不接受值 %q（可选 each / batch）", v)
		}
		s.setNotifyMode(v)
		return nil
	}, service.Label("工具调用的提示方式"),
		service.Hint("工具跑完要不要马上告诉你"),
		service.As("enum", "each", "batch"))
	s.HandleSetting("tool.concurrency", strconv.Itoa(cfg.ToolConcurrency), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || (n != -1 && n < 1) {
			return fmt.Errorf("需要 -1 或 ≥1 的整数，收到 %q", v)
		}
		s.setToolConcurrency(n)
		return nil
	}, service.Label("同时跑几个工具"),
		service.Hint("每一步可同时派发的工具数，异步工具受理后释放名额。填 -1 表示不限"),
		service.As("number"),
		service.Unit("count"))
	s.HandleSetting("tool.timeout_ms", strconv.FormatInt(cfg.ToolTimeout.Milliseconds(), 10), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1000 {
			return fmt.Errorf("需要 ≥1000 的整数（毫秒），收到 %q", v)
		}
		s.setToolTimeout(time.Duration(n) * time.Millisecond)
		return nil
	}, service.Label("单次工具调用超时"),
		service.Hint("超过期限停止等待本次回执。工具可能已执行，重试前请核实结果"),
		service.As("number"),
		service.Unit("ms"))
	// experience.timeout_ms：长期记忆是软依赖，超时就跳过这次的记忆（本轮照常推理）。
	s.HandleSetting("experience.timeout_ms", strconv.FormatInt(cfg.ExperienceTimeout.Milliseconds(), 10), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("需要 ≥1 的整数（毫秒），收到 %q", v)
		}
		s.setExperienceTimeout(time.Duration(n) * time.Millisecond)
		return nil
	}, service.Label("取长期记忆的超时"),
		service.Hint("到点还没回来就跳过这次的记忆，本轮照常推理"),
		service.As("number"),
		service.Unit("ms"))
	s.HandleSetting("reflect.on", strconv.FormatBool(cfg.Reflect), func(v string) error {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("需要 true / false，收到 %q", v)
		}
		s.setReflectOn(b)
		return nil
	}, service.Label("交付后复盘写经验"),
		service.Hint("关掉之后每次交付不再多花一次模型调用；已经写进经验网的不会删"),
		service.As("bool"))
	s.HandleSetting("share.on", strconv.FormatBool(cfg.Share), func(v string) error {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("需要 true / false，收到 %q", v)
		}
		s.setShareOn(b)
		return nil
	}, service.Label("把任务摘要放进共享经验库"),
		service.Hint("别的会话只能看到一句话摘要（在做什么、做到哪了），看不到对话原文；关掉就只写经验"),
		service.As("bool"))
	// 推理侧可热改项：LLM 三件套 + 会话 / 经验 / 图片服务名（预设 = main.go 的启动 flag）。
	s.HandleSetting("llm.base", cfg.LLMBase, func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("不接受空地址")
		}
		s.setLLMBase(v)
		return nil
	}, service.Label("模型接口地址"),
		service.Hint("OpenAI 兼容的 base URL，例如 https://api.deepseek.com"),
		service.As("text"))
	s.HandleSetting("llm.model", cfg.LLMModel, func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("不接受空模型名")
		}
		s.setLLMModel(v)
		return nil
	}, service.Label("用哪个模型"),
		service.Hint("模型名要和上面的接口匹配，例如 deepseek-flash"),
		service.As("text"))
	s.HandleSetting("session", cfg.Session, func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("不接受空服务名")
		}
		s.setSessionName(v)
		return nil
	}, service.Label("会话服务名"),
		service.Hint("对话历史、任务与调用账本交给哪个服务"),
		service.As("service"))
	s.HandleSetting("experience", cfg.Experience, func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("不接受空服务名")
		}
		s.setExperienceName(v)
		return nil
	}, service.Label("经验服务名"),
		service.Hint("长期经验与共享目录交给哪个服务"),
		service.As("service"))
	s.HandleSetting("images", cfg.Images, func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("不接受空服务名")
		}
		s.setImagesName(v)
		return nil
	}, service.Label("图片服务名"),
		service.Hint("需要看图时交给哪个服务"),
		service.As("service"))
	// 秘密项：值不进中心（面板提交那一次由中心转发过来），由本服务自己落盘 / 加载（Config.SecretFile）。
	s.HandleSecretWithCommit("llm.key", nil, s.setLLMKey,
		service.Label("模型 API Key"),
		service.Hint("只在你自己这边保存，中心不落盘也不回显；换 key 直接覆盖"))
	if cfg.LLMKey != "" {
		// 启动参数先作为运行时初值使用，不因面板首次保存失败而被替换。
		// 秘密文件里若有值，Start 加载时会覆盖（文件才是面板提交的最新状态）。
		s.setLLMKey(cfg.LLMKey)
	}
	// 只读项：启动参数带起来的，进面板可见但不可改（改它需要重启）。
	s.HandleReadOnly("name", cfg.Name)
	s.HandleReadOnly("addr", cfg.Listen)
	s.HandleReadOnly("center", cfg.Center)
	// 原生 SPv2.1 method：/spv2 直接解 Frame.Body，元信息取自帧头（见 native.go）。
	s.registerNativeMethods()
	return s
}

// Start 启动服务骨架；设置同步由骨架负责（注册后全量下发 + 拉取兜底）。
func (s *Server) Start(ctx context.Context) error {
	return s.Service.Start(ctx)
}

// Shutdown 先取消在途的后台单步，再关闭服务骨架，并在有上限的时间内等它们退出。
func (s *Server) Shutdown() {
	s.stepMu.Lock()
	s.stepClosed = true
	s.stepMu.Unlock()
	s.stepCancel()
	s.Service.Shutdown()
	done := make(chan struct{})
	go func() {
		s.stepWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.logger.Printf("关闭等待超时：仍有后台单步未退出")
	}
}

// runStepBackground 在后台执行完整一步（受理回执已先行返回，结局以账本为准）。
// ctx 取服务生命周期（Shutdown 取消），与触发它的 resume 请求超时解耦；关闭闸门、
// 并发上限与 WaitGroup 计数在同一把锁下：关闭开始后不再启动；并发饱和时不新起单步
// （受理回执照常、计饱和指标，触发仍在账本由对账重派），不无限堆 goroutine。
func (s *Server) runStepBackground(work string, trigger protocol.Trigger) {
	s.stepMu.Lock()
	if s.stepClosed {
		s.stepMu.Unlock()
		return
	}
	limit := s.stepLimit
	if limit <= 0 {
		limit = defaultStepConcurrency
	}
	if s.stepActive >= limit {
		s.stepMu.Unlock()
		s.logger.Printf("resume: 后台单步并发饱和（上限 %d），本次不启动（work=%s trigger=%s/%s；触发已持久化，由对账重派）", limit, work, trigger.Kind, trigger.Item)
		if reg := s.metricsRegistry(); reg != nil {
			reg.Counter(stepSaturatedMetric, "reasoner 后台单步并发饱和、未启动的次数（触发已持久化，由对账重派）", nil, 1)
		}
		return
	}
	s.stepActive++
	s.stepWG.Add(1)
	s.stepMu.Unlock()
	go func() {
		defer s.stepWG.Done()
		defer func() {
			s.stepMu.Lock()
			s.stepActive--
			s.stepMu.Unlock()
		}()
		// 后台单步脱离了 SPv2 handler 的 panic 隔离：在这里自己兜住，一次单步炸掉不能掀翻整个服务；
		// 认领的租约留给 session 对账过期后重开。
		defer func() {
			if r := recover(); r != nil {
				s.logger.Printf("resume: 后台单步 panic 已隔离（work=%s trigger=%s/%s）: %v", work, trigger.Kind, trigger.Item, r)
			}
		}()
		if _, err := s.stepRun(s.stepCtx, work, trigger); err != nil {
			s.logger.Printf("resume: 后台单步失败（work=%s trigger=%s/%s）: %v", work, trigger.Kind, trigger.Item, err)
		}
	}()
}

// toolTimeout 返回单个工具调用的执行超时（当前生效值）。
func (s *Server) toolTimeout() time.Duration {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.timeout <= 0 {
		return 60 * time.Second
	}
	return s.timeout
}

// setToolTimeout 更新单个工具调用的执行超时（设置下发 / 拉取调用）。
func (s *Server) setToolTimeout(d time.Duration) {
	s.setMu.Lock()
	s.timeout = d
	s.setMu.Unlock()
}

// experienceTimeout 返回单次 experience 注入的超时（当前生效值）。
func (s *Server) experienceTimeout() time.Duration {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.expTime <= 0 {
		return 2 * time.Second
	}
	return s.expTime
}

// setExperienceTimeout 更新单次 experience 注入的超时（设置下发 / 拉取调用）。
func (s *Server) setExperienceTimeout(d time.Duration) {
	s.setMu.Lock()
	s.expTime = d
	s.setMu.Unlock()
}

// toolConcurrency 返回单步内工具并发上限（-1 = 不限制）。
func (s *Server) toolConcurrency() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.conc
}

// setToolConcurrency 更新单步内工具并发上限（下一步即用新值）。
func (s *Server) setToolConcurrency(n int) {
	s.setMu.Lock()
	s.conc = n
	s.setMu.Unlock()
}

// notifyMode 返回工具结果通知模式："each"（逐条唤醒，默认）或 "batch"（攒批唤醒）。
func (s *Server) notifyMode() string {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.notify == "batch" {
		return "batch"
	}
	return "each"
}

// setNotifyMode 设置通知模式（设置下发 / 拉取调用）。
func (s *Server) setNotifyMode(v string) {
	s.setMu.Lock()
	s.notify = v
	s.setMu.Unlock()
}

// reflectOn 返回"交付后要不要复盘写经验"。
func (s *Server) reflectOn() bool {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.reflect
}

// setReflectOn 开关复盘（设置下发 / 拉取调用）。
func (s *Server) setReflectOn(v bool) {
	s.setMu.Lock()
	s.reflect = v
	s.setMu.Unlock()
}

// shareOn 返回"交付后要不要把任务摘要放进共享经验库"。
func (s *Server) shareOn() bool {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.share
}

// setShareOn 开关共享摘要（设置下发 / 拉取调用）。
func (s *Server) setShareOn(v bool) {
	s.setMu.Lock()
	s.share = v
	s.setMu.Unlock()
}

// ---------- 可热改运行配置（LLM / 会话 / 经验 / 图片） ----------
// cfg 里的 Session / Experience / Images / LLM 只作启动初值；运行期一律走这里的快照读写。

// rebuildLLMLocked 用快照里的 base/key/model 重建 LLM 客户端（Key 为空 = 置 nil，轮次停住）。
// 调用方需持有 liveMu 写锁。
func (s *Server) rebuildLLMLocked() {
	if s.llmKey == "" {
		s.llm = nil
		return
	}
	s.llm = llm.NewDeepSeekClient(s.llmBase, s.llmKey, s.llmModel)
}

// llmClient 返回当前 LLM 客户端（nil = Key 未配置，轮次停住）。
func (s *Server) llmClient() llm.Client {
	s.liveMu.RLock()
	defer s.liveMu.RUnlock()
	return s.llm
}

// setLLMBase 更新 LLM API 地址并立即重建客户端。
func (s *Server) setLLMBase(v string) {
	s.liveMu.Lock()
	s.llmBase = v
	s.rebuildLLMLocked()
	s.liveMu.Unlock()
}

// setLLMModel 更新 LLM 模型名并立即重建客户端。
func (s *Server) setLLMModel(v string) {
	s.liveMu.Lock()
	s.llmModel = v
	s.rebuildLLMLocked()
	s.liveMu.Unlock()
}

// setLLMKey 更新 LLM API Key 并立即重建客户端（空值 = 清除，客户端置 nil）。
// 面板变更由保存后的 commit 回调进入；构造启动初值时也使用此函数。
func (s *Server) setLLMKey(v string) {
	s.liveMu.Lock()
	s.llmKey = v
	s.rebuildLLMLocked()
	s.liveMu.Unlock()
}

// deliverRef 是交付/取消/续租用的帧头：work.agent + authority=runtime（spec §6.5）。
func (s *Server) deliverRef() spv2.Ref {
	return spv2.AgentRef(s.cfg.Name).WithAuthority(spv2.AuthorityRuntime)
}

// sessionName 返回当前会话服务名（上下文基座与账本类调用用）。
func (s *Server) sessionName() string {
	s.liveMu.RLock()
	defer s.liveMu.RUnlock()
	return s.session
}

// setSessionName 更新会话服务名（后续调用走新名）。
func (s *Server) setSessionName(v string) {
	s.liveMu.Lock()
	s.session = v
	s.liveMu.Unlock()
}

// experienceName 返回当前经验服务名（复盘写经验 / 发布摘要用）。
func (s *Server) experienceName() string {
	s.liveMu.RLock()
	defer s.liveMu.RUnlock()
	return s.experience
}

// setExperienceName 更新经验服务名（后续调用走新名）。
func (s *Server) setExperienceName(v string) {
	s.liveMu.Lock()
	s.experience = v
	s.liveMu.Unlock()
}

// imagesName 返回当前图片服务名（取图前解析用）。
func (s *Server) imagesName() string {
	s.liveMu.RLock()
	defer s.liveMu.RUnlock()
	return s.images
}

// setImagesName 更新图片服务名（后续取图走新名）。
func (s *Server) setImagesName(v string) {
	s.liveMu.Lock()
	s.images = v
	s.liveMu.Unlock()
}

// ---------- 调试 / 测试动作 ----------

// echo 原样返回输入（原生入口调它）。
func (s *Server) echo(body []byte) (any, error) {
	var v any
	if err := protocol.DecodeRaw(body, &v); err != nil {
		return nil, err
	}
	return map[string]any{"who": s.cfg.Name, "echo": v}, nil
}

// DebugCallPayload 是 debug_call 的载荷：替调用方向目标服务发起一次跳转。
//
// 它对外是 method 的 input Schema（native.go 里同一份声明），所以解码结构体必须能被
// schema 一致性测试直接引用——不要退回匿名结构体。
type DebugCallPayload struct {
	To     string             `msgpack:"to"`
	Action string             `msgpack:"action"`
	Input  msgpack.RawMessage `msgpack:"input"`
}

// debugCall 代调用一次目标服务；trace 原样传给目标（原生取 Frame.Work）。
func (s *Server) debugCall(ctx context.Context, trace string, body []byte) (any, error) {
	var req DebugCallPayload
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return nil, err
	}
	if req.To == "" || req.Action == "" {
		return nil, errors.New("debug_call: to 与 action 必填")
	}
	data, err := s.Call(ctx, req.To, req.Action, req.Input, trace)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return map[string]any{}, nil
	}
	return data, nil
}
