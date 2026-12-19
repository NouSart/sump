// Package server 是 shell 服务的核心：把命令执行动作注册到服务骨架
// （注册 / 心跳 / 名册 / 断线自愈 / 告别见 service 包）。
//
// 形状（代理商：代客执行，自己不设判断）：
//
//	run 受理（立即回执，带回 item 句柄）
//	  → 审批（接缝，见 approval.go；未通过即补报 rejected 结束，不执行）
//	  → 执行（立刻跑；只有"同时在跑已达上限"时才拒绝）
//	  → report_result 补报（approved / rejected / done / failed / cancelled；结果可能晚于调用方收尾）
//
// 这里**没有队列、没有调度、没有顺序承诺**。并行还是串行是调用方的决定：一次派发几条就是
// 几条并行，要串行就等上一条的补报再发下一条。旧版有个"并发 8 + FIFO 队列"，它让互不相干
// 的命令互相阻塞、等多久还不可预期——队列是执行器越界替调用方做的决定，已删。
// 现在唯一的"闸"是防爆熔断：同时在跑超过 max_running 就明确拒绝，绝不返回"已排队"。
//
// 执行不在受理路径上：调用方拿到回执即走人，后续每条进展各自一跳送达。
package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/shell/payloads"
	shellstore "github.com/NouSart/sump/shell/store"
	"github.com/NouSart/sump/spv2"
)

// 默认值（引导值；可被设置中心的覆盖值改写）。
const (
	defaultTimeout      = 5 * time.Minute
	defaultMaxOutput    = 256 << 10        // 单流输出上限 256KiB
	defaultMaxRunning   = 64               // 同时在跑的命令上限（熔断，不是调度策略）
	defaultApprovalWait = 60 * time.Second // 第二层要等用户裁决；必须与 approval 的 -review-ttl 默认值一致
	maxPendingApprovals = 1024
	// defaultIdempotencyTTL 是 run 在名片上声明的派发幂等保留时长：一次派发及其回执
	// 在 1 小时内保持可重放。重放本身由服务骨架的 SPv2 幂等缓存执行（见 service 的
	// spv2_bridge.go）；同一值也交给骨架当缓存保留时长，声明与实现不会对不上。
	defaultIdempotencyTTL = time.Hour
)

var serviceNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// Config 是 shell 服务的启动配置（引导只靠它：自己的名字/地址 + 设置中心地址）。
type Config struct {
	Name              string        // 服务名（注册用）
	Listen            string        // 监听地址 host:port
	Center            string        // 设置中心 WS 地址
	HeartbeatInterval time.Duration // 心跳间隔（默认 15s）
	Root              string        // 工作目录根（默认 = 进程当前目录；命令的 work_dir 必须落在其内）
	Shell             string        // 命令解释器（默认自动探测：bash → pwsh → cmd / sh）
	Timeout           time.Duration // 单条命令执行超时（默认 5 分钟）
	MaxOutputBytes    int64         // 单流输出上限（默认 256KiB）
	MaxRunning        int           // 同时在跑的命令上限（默认 64；超了明确拒绝，不排队）
	ApprovalService   string        // 审批服务名（默认空 = 未接入，一律未通过）
	ApprovalTimeout   time.Duration // 等审批超时（默认 1 分钟；超时按未通过处理）
	Approver          Approver      // 裁决实现（默认 nil = fail-closed，见 approval.go）
	// EnrollFile / KeyFile / AuthMode 是连接认证的启动参数，原样交给骨架：
	// 注册令牌文件（空 = 不带令牌；指定了但读不到 → 启动失败）、
	// 签名密钥文件（空 = data/keys/<服务名>.key；"-" = 只放内存）、
	// 入站认证口径 strict / off（空 = 骨架默认 strict；off 仅供本地调试）。
	EnrollFile, KeyFile, AuthMode string
	DBPath                        string // shell 自有库路径（空 = data/shell.db；仅 Windows 使用）
}

// Server 是 shell 服务实例（服务骨架 + 执行名额）。
type Server struct {
	*service.Service

	cfg    Config
	logger *log.Logger

	setMu           sync.Mutex // 运行时可设项锁（设置下发 / 拉取即时生效）
	root            string     // 工作目录根（绝对路径、已解析链接）
	shell           string     // 命令解释器（空 = 自动探测）
	timeout         time.Duration
	maxOutput       int64
	maxRunning      int // 同时在跑的上限（熔断，不是调度策略）
	approvalService string
	approvalWait    time.Duration

	runMu            sync.Mutex // 名额锁：running 只在此锁下读写
	running          int
	pendingApprovals chan struct{}

	// 控制面账本（owner_status）：受理句柄 → 执行维 + 取消句柄。只记账，不参与调度——
	// shell 仍然没有队列。终态记保留窗口见 owner_control.go；取消句柄见 job_control.go。
	trackMu    sync.Mutex
	tracked    map[string]trackedJob
	trackOrder []string
	cancelWait time.Duration // 取消后等执行路径收尾的上限（默认 cancelSettleTimeout）

	shellInstanceID string
	dbPath          string
	platformOnce    sync.Once
	platformErr     error
	plat            platformState
	store           *shellstore.Store
}

// job 是一条已受理的命令：审批 → 执行，全程带着补报所需的信息。
type job struct {
	item          string   // 受理句柄（补报原样带回）
	callID        string   // 帧头 call_id（调用账本标识；空 = 非账本调用）
	reportTo      spv2.Ref // 补报目标：帧头 report_to，未设置时是受理时的调用方 from
	ledgerCall    bool     // 帧头带 report_to（走账本）：受理后先补一条 accepted，补报带 report_id/report_seq
	trace         string   // 链路 id（原样沿用）
	command       string
	workDir       string
	plan          *protocol.ExecutionPlan
	environment   []string
	approval      *protocol.CommandApprovalResult
	approvedUntil time.Time
	progressReady chan struct{} // 先完成 approved 的投递尝试，再允许执行结果发出。
	progressOnce  sync.Once
	terminalOnce  sync.Once   // 终态只写一次（补报阶段 panic 的兜底不得改写已确认的终态）
	ctl           *jobControl // 取消句柄（受理时登记；白盒测试直接构造的 job 为 nil）

	// 补报序号：同一 call_id 内单调（accepted 占 1，之后从 2 起）。report 可能被
	// process、panic 兜底与取消路径分别调用，所以用锁而不是「调用顺序」保证单调。
	reportMu  sync.Mutex
	reportSeq int
}

// nextReportSeq 取本调用的下一个补报序号（从 1 起单调递增）。
func (j *job) nextReportSeq() int {
	j.reportMu.Lock()
	defer j.reportMu.Unlock()
	j.reportSeq++
	return j.reportSeq
}

func (j *job) finishProgress() {
	if j.progressReady != nil {
		j.progressOnce.Do(func() { close(j.progressReady) })
	}
}

// New 创建实例并注册动作与设置项。
func New(cfg Config, logger *log.Logger) *Server {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = defaultMaxOutput
	}
	if cfg.MaxRunning <= 0 {
		cfg.MaxRunning = defaultMaxRunning
	}
	if cfg.ApprovalTimeout <= 0 {
		cfg.ApprovalTimeout = defaultApprovalWait
	}
	if cfg.Root == "" {
		wd, err := os.Getwd()
		if err != nil {
			wd = "."
		}
		cfg.Root = wd
	}
	if strings.TrimSpace(cfg.DBPath) == "" {
		cfg.DBPath = "data/shell.db"
	}
	if logger == nil {
		logger = log.Default()
	}
	root, err := resolveRoot(cfg.Root)
	if err != nil {
		logger.Printf("工作目录根不可用（沿用原值，命令会被拒）: %v", err)
		root = cfg.Root
	}

	s := &Server{
		cfg: cfg, logger: logger,
		root:             root,
		shell:            strings.TrimSpace(cfg.Shell),
		timeout:          cfg.Timeout,
		maxOutput:        cfg.MaxOutputBytes,
		maxRunning:       cfg.MaxRunning,
		approvalService:  cfg.ApprovalService,
		approvalWait:     cfg.ApprovalTimeout,
		pendingApprovals: make(chan struct{}, maxPendingApprovals),
		tracked:          map[string]trackedJob{},
		cancelWait:       cancelSettleTimeout,
		shellInstanceID:  protocol.NewID(),
		dbPath:           cfg.DBPath,
	}
	// 名片不在服务侧另写一份动作清单：骨架按已注册 method 出名册条目（Tool/LongRunning/
	// Batchable 取 method 标志；Input/Output 就是方法自己的 Schema）。迁移前的散文已搬进
	// run 的 Schema，见 tests/methods_contract_test.go 的迁移前清单。
	s.Service = service.New(service.Config{
		Name:              cfg.Name,
		Title:             "终端",
		Listen:            cfg.Listen,
		Center:            cfg.Center,
		HeartbeatInterval: cfg.HeartbeatInterval,
		EnrollFile:        cfg.EnrollFile,
		KeyFile:           cfg.KeyFile,
		AuthMode:          cfg.AuthMode,
		ActionTimeout:     15 * time.Second, // 受理/校验是短动作（执行不在请求路径上，不占这里的超时）
		Description:       "命令执行：受理即回执（审批后立刻执行），结果由 report_result 补报送达",
		Logger:            logger,
		// 幂等重放由骨架统一做（run 名片上声明了 idempotent:true）；保留时长与名片声明同值。
		IdempotencyTTL: defaultIdempotencyTTL,
	})
	// owner 侧控制面（R-029）：owner_status 能给出受理句柄的执行维；cancel 有真实
	// 终止路径（见 job_control.go）；pause / resume 回 not_supported（见 owner_control.go）。
	s.Service.SetOwnerControl(s)

	// 可设置项：预设 = 本服务的启动引导值（来源由服务自己决定，见 main.go 的 flag）。
	s.HandleSetting("exec.root", root, func(v string) error {
		p, err := resolveRoot(v)
		if err != nil {
			return err
		}
		s.setMu.Lock()
		s.root = p
		s.setMu.Unlock()
		return nil
	}, service.Label("命令在哪个目录里跑"),
		service.Hint("模型执行命令时的默认工作目录；只能在这个目录及其子目录里活动"),
		service.As("text"))
	s.HandleSetting("exec.shell", s.shell, func(v string) error {
		v = strings.TrimSpace(v)
		if v != "" {
			if _, err := lookShell(v); err != nil {
				return fmt.Errorf("不可用的解释器 %q: %v", v, err)
			}
		}
		s.setMu.Lock()
		s.shell = v
		s.setMu.Unlock()
		return nil
	}, service.Label("用哪个解释器"),
		service.Hint("留空 = 自动找系统自带的 PowerShell；一般不用改"),
		service.As("text"))
	s.HandleSetting("exec.timeout_ms", strconv.FormatInt(cfg.Timeout.Milliseconds(), 10), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1000 {
			return fmt.Errorf("需要 ≥1000 的整数（毫秒），收到 %q", v)
		}
		s.setMu.Lock()
		s.timeout = time.Duration(n) * time.Millisecond
		s.setMu.Unlock()
		return nil
	}, service.Label("单条命令超时"),
		service.Hint("超时会被强行结束，并把「超时」报给模型"),
		service.As("number"),
		service.Unit("ms"))
	s.HandleSetting("exec.max_output_kb", strconv.FormatInt(cfg.MaxOutputBytes>>10, 10), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("需要 ≥1 的整数（KB），收到 %q", v)
		}
		s.setMu.Lock()
		s.maxOutput = int64(n) << 10
		s.setMu.Unlock()
		return nil
	}, service.Label("命令输出上限"),
		service.Hint("超出部分会被截断，太大会把模型上下文撑爆"),
		service.As("number"),
		service.Unit("KB"))
	s.HandleSetting("exec.max_running", strconv.Itoa(cfg.MaxRunning), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("需要 ≥1 的整数，收到 %q", v)
		}
		s.setMu.Lock()
		s.maxRunning = n
		s.setMu.Unlock()
		return nil
	}, service.Label("最多同时跑几条命令"),
		service.Hint("超过就明确拒绝（不排队等）；要串行请等上一条的结果再发下一条"),
		service.As("number"),
		service.Unit("count"))
	s.HandleSetting("approval.service", cfg.ApprovalService, func(v string) error {
		v = strings.TrimSpace(v)
		if v != "" && !serviceNamePattern.MatchString(v) {
			return errors.New("审批服务名无效")
		}
		s.setMu.Lock()
		s.approvalService = v
		s.setMu.Unlock()
		return nil
	}, service.Label("审批服务名"),
		service.Hint("白名单外的命令交给哪个服务裁决；不填就没得裁决，一律拒绝"),
		service.As("service"))
	s.HandleSetting("approval.timeout_ms", strconv.FormatInt(cfg.ApprovalTimeout.Milliseconds(), 10), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1000 {
			return fmt.Errorf("需要 ≥1000 的整数（毫秒），收到 %q", v)
		}
		s.setMu.Lock()
		s.approvalWait = time.Duration(n) * time.Millisecond
		s.setMu.Unlock()
		return nil
	}, service.Label("等你审批的最长时间"),
		service.Hint("白名单外的命令挂起这么久还没人裁决，就按拒绝处理"),
		service.As("number"),
		service.Unit("ms"))

	// 原生 SPv2.1 method：同一业务实体（s.run），body 直接是 ShellRunPayload，
	// 元数据取自帧（work = 链路 id，from.id = 调用方/结果归属）。
	// 这是 method 的唯一声明：名册条目的 methods 就是它（契约测试见 tests/methods_contract_test.go）。
	s.HandleNative(spv2.Method{
		Name: "run", Tool: true, LongRunning: true,
		// 派发幂等：同一调用方用同一 idempotency_key 重复派发时只执行一次命令、回同一份受理回执。
		// 重放由服务骨架的 SPv2 幂等缓存统一执行（service 的 spv2_bridge.go 接
		// spv2.WithIdempotency），shell 不再自己维护一份；保留时长见 defaultIdempotencyTTL，
		// 同时通过 service.Config.IdempotencyTTL 交给骨架，声明与实现同值。
		Idempotent:       true,
		IdempotencyTTLMS: defaultIdempotencyTTL.Milliseconds(),
		Description:      "命令执行：受理即回执（审批后立刻执行），结果由 report_result 补报送达",
		Input: map[string]any{
			"type":        "object",
			"description": "{command: 要执行的命令行（交给服务的 shell 解释）; work_dir?: 工作目录（须在服务根目录内，可省略）}",
			"properties": map[string]any{
				"command":  map[string]any{"type": "string", "description": "要执行的命令行（交给服务的 shell 解释）"},
				"work_dir": map[string]any{"type": "string", "description": "工作目录（须在服务根目录内，可省略）"},
			},
			"required": []any{"command"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "受理回执 {item_id, phase}；执行结果稍后由 report_result 补报送达（可能在你收尾之后才到）。并行还是串行由你决定：一次派发几条就并行几条，要串行就等上一条的结果再发",
			"properties": map[string]any{
				"item_id": map[string]any{"type": "string", "description": "受理句柄（补报原样带回）"},
				"phase":   map[string]any{"type": "string", "description": "阶段：queued"},
			},
			"required": []any{"item_id", "phase"},
		},
	}, s.nativeRun)
	return s
}

// Start 启动服务骨架；设置同步由骨架负责（注册后全量下发 + 拉取兜底）。
func (s *Server) Start(ctx context.Context) error {
	if err := s.ensurePlatform(); err != nil {
		return err
	}
	return s.Service.Start(ctx)
}

func (s *Server) Shutdown() {
	s.Service.Shutdown()
	if s.store != nil {
		_ = s.store.Close()
	}
}

// RunningCount 返回正在执行的命令数（退出时记日志用）。
func (s *Server) RunningCount() int {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.running
}

// ---------- 受理 ----------

// acceptRequest 是一次 run 受理里与补报相关的入站元数据（全部取自帧头与帧 body）。
type acceptRequest struct {
	reportTo spv2.Ref // 补报目标：帧头 report_to 优先，否则是原调用方 from（见 service.ReportTarget）
	callID   string   // 帧头 call_id（调用账本标识）
	ledger   bool     // 帧头带 report_to（走账本）：受理后补一条 accepted，补报带 report_id/report_seq
	trace    string   // 链路 id（帧头 work）
	body     []byte   // run 的 body（ShellRunPayload）
}

// nativeRun 是 run 的原生入口：body 直接就是 ShellRunPayload，元数据取自帧
// （from.id = 调用方、work = 链路 id、call_id / report_to = 账本帧头）。
// 帧没有 boss 字段：结果归属按 from 记（与 timer 的约定一致）。
// 帧头幂等键的去重由服务骨架的 SPv2 幂等缓存完成（run 声明 idempotent:true）：
// 同键的重复帧到不了这里，直接拿回原受理回执。
//
// 协议入口的能力检查（第四步 D）：run 会在宿主上真的执行命令，调用方必须持有
// `shell` 能力。拒绝发生在受理之前——不占执行名额、不进控制面账本、不触发审批、
// 不发任何补报（零副作用）。补报与控制面（owner_status / owner_control、report_result
// 的受理方）仍按既有的身份规则，不要求能力：它们是受理方与调用方账本之间的回执。
func (s *Server) nativeRun(_ context.Context, call *spv2.Call) error {
	if err := s.RequireCap(call, protocol.CapShell); err != nil {
		return err
	}
	res, err := s.run(acceptRequest{
		reportTo: service.ReportTarget(call),
		callID:   call.Frame.CallID,
		ledger:   hasReportTo(call.Frame),
		trace:    call.Frame.Work,
		body:     call.Frame.Body,
	})
	if err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return call.Reply(res)
}

// hasReportTo 判断这次入站调用是否走账本：帧头带 report_to（补报目标非空）。
// 补报目标为空 = 旧调用方（如网页终端直调），既不回 accepted 也不带补报标识。
func hasReportTo(f spv2.Frame) bool {
	return f.ReportTo != nil && strings.TrimSpace(f.ReportTo.ID) != ""
}

// run 受理一条命令：立即回执（不等审批、不等执行，后续由 report_result 补报）。
// 这是业务实体：唯一的入口（nativeRun）只调它，不另写一遍。
//
// 同步拒绝的只有两类：请求本身不合法（命令为空 / 工作目录越界），以及**同时在跑的命令已达上限**。
// 后者是熔断不是调度：满了就明确告诉你"这次没执行"，绝不返回"已排队"这种要你干等的回执。
//
// 并行还是串行由调用方决定（一次派发几条）。服务不维护窗口、不排队、不做顺序承诺——
// 那是调度，属于调用方；执行器只负责执行。要串行就等上一条的补报再发下一条。
func (s *Server) run(req acceptRequest) (protocol.ShellRunResult, error) {
	if len(req.body) > 64<<10 {
		return protocol.ShellRunResult{}, errors.New("run: 请求超过 64 KiB")
	}
	var p protocol.ShellRunPayload
	if err := protocol.DecodeRaw(req.body, &p); err != nil {
		return protocol.ShellRunResult{}, err
	}
	if strings.TrimSpace(p.Command) == "" {
		return protocol.ShellRunResult{}, errors.New("run: command 必填")
	}
	if len(p.Command) > 16<<10 {
		return protocol.ShellRunResult{}, errors.New("run: 命令超过 16 KiB")
	}
	dir, err := s.resolveWorkDir(p.WorkDir)
	if err != nil {
		return protocol.ShellRunResult{}, err
	}
	// 先占名额（同步）：占不到就当场拒绝，不留"等别人跑完"的悬念。
	if err := s.acquire(); err != nil {
		return protocol.ShellRunResult{}, err
	}
	select {
	case s.pendingApprovals <- struct{}{}:
	default:
		s.release()
		return protocol.ShellRunResult{}, errors.New("run: 同时待审批的命令太多，请稍后重试")
	}
	item := protocol.NewID()
	j := &job{
		item:          item,
		callID:        req.callID,
		reportTo:      req.reportTo,
		ledgerCall:    req.ledger,
		trace:         req.trace,
		command:       p.Command,
		workDir:       dir,
		progressReady: make(chan struct{}),
		ctl:           newJobControl(),
	}
	s.logger.Printf("受理命令 %s（补报 → %s，call_id=%q，命令 %d 字节）", j.item, j.reportTo.ID, j.callID, len(j.command))
	// 受理与挂取消句柄在同一把锁内完成：控制面不会看到「受理了但没有句柄」的中间态。
	s.trackWith(j.item, protocol.OwnerExecCreated, j.ctl)
	go s.process(j)
	return protocol.ShellRunResult{ItemID: j.item, Phase: "queued"}, nil
}

// acquire 占一个执行名额；已满则明确拒绝（不排队）。
func (s *Server) acquire() error {
	max := s.maxRunningNow()
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.running >= max {
		return fmt.Errorf("run: 同时在跑 %d 条（上限 %d），本次未执行；等前面的补报回来再发，或调高 exec.max_running", s.running, max)
	}
	s.running++
	return nil
}

// release 归还执行名额。
func (s *Server) release() {
	s.runMu.Lock()
	if s.running > 0 {
		s.running--
	}
	s.runMu.Unlock()
}

// process 走完一条命令的全程：审批 → 执行 → 补报；结束时归还名额。
func (s *Server) process(j *job) {
	defer func() { <-s.pendingApprovals }()
	released := false
	defer func() {
		if !released { // panic 路径兜底；正常路径在执行结束时已归还
			s.release()
		}
	}()
	defer func() {
		// 不能因进展投递异常把终态反馈永久挂住。
		defer j.finishProgress()
		if r := recover(); r != nil {
			s.Report("shell_internal", "审批或进展处理发生内部异常；item="+j.item)
			s.markTerminal(j, protocol.OwnerExecFailed)
			s.report(j, "rejected", fmt.Sprintf("未执行：审批处理发生内部异常\n$ %s", j.command),
				payloads.ShellEventData{Command: j.command, WorkDir: j.workDir, Error: "internal error"})
		}
	}()
	// 走账本的调用（帧头带 report_to）：受理后先补一条 accepted，账本据此把这次调用
	// 推进为「已受理」并回填句柄。没有 report_to 的旧调用方不期望这条，也不发。
	if j.ledgerCall {
		s.report(j, "accepted", fmt.Sprintf("已受理，等待审批\n$ %s", j.command),
			payloads.ShellEventData{Command: j.command, WorkDir: j.workDir})
	}
	svc := s.approvalServiceNow()
	// 审批也用命令的生命周期 ctx：取消要能中断等待裁决，而不是等满 approvalWait。
	actx, cancel := context.WithTimeout(j.lifecycleCtx(), s.approvalWaitNow())
	verr := s.approveJob(actx, j, svc)
	cancel()
	if j.cancelRequested() {
		// 取消发生在审批阶段：命令没有启动，这是能确认的「已停止」。
		s.markTerminal(j, protocol.OwnerExecCancelled)
		s.report(j, "cancelled", fmt.Sprintf("命令已被取消（未执行）\n$ %s", j.command),
			payloads.ShellEventData{Command: j.command, WorkDir: j.workDir, Error: "已取消，未执行"})
		return
	}
	if verr != nil {
		s.logger.Printf("命令 %s 未通过审批: %v", j.item, verr)
		s.markTerminal(j, protocol.OwnerExecFailed)
		s.report(j, "rejected", fmt.Sprintf("未执行：审批未通过——%v\n$ %s", verr, j.command),
			payloads.ShellEventData{Command: j.command, WorkDir: j.workDir, Error: verr.Error()})
		return
	}
	s.report(j, "approved", fmt.Sprintf("审批通过，开始执行\n$ %s", j.command),
		payloads.ShellEventData{Command: j.command, WorkDir: j.workDir})
	// approved 已经投递过（尝试过），放行终态补报的投递；否则 reportAfterProgress 会等自己。
	j.finishProgress()
	// 审批通过后、启动前被取消：不启动命令（取消不该先跑一条再杀）。
	if j.cancelRequested() {
		s.markTerminal(j, protocol.OwnerExecCancelled)
		s.report(j, "cancelled", fmt.Sprintf("命令已被取消（未执行）\n$ %s", j.command),
			payloads.ShellEventData{Command: j.command, WorkDir: j.workDir, Error: "已取消，未执行"})
		return
	}
	// 执行完立刻让出名额：补报可能慢（网络）或暂未被认领，不能让它占着名额。
	s.track(j.item, protocol.OwnerExecRunning)
	out := s.executeAndCollect(j)
	s.release()
	released = true
	s.markTerminal(j, out.exec)
	s.reportAfterProgress(j, out.phase, out.text, out.data)
}

// markTerminal 写终态、摘掉取消句柄，然后放行等待取消确认的一方。
// 顺序不能反：控制面在 done 关闭后按账本回答，账本必须先有终态。
// 只认第一次：补报阶段 panic 的兜底不得把已确认的终态（例如 cancelled）改写成 failed。
func (s *Server) markTerminal(j *job, exec string) {
	j.terminalOnce.Do(func() {
		s.track(j.item, exec)
		j.ctl.finish()
	})
}

// execOutcome 是一条命令执行后的完整结论：补报阶段、账本执行维（两者通常一致，
// 只有「取消未确认」例外：账本记 unknown，补报按失败说清原因）。
type execOutcome struct {
	phase string // 补报阶段：done / failed / cancelled
	exec  string // 账本执行维：protocol.OwnerExec*
	text  string
	data  payloads.ShellEventData
}

func (s *Server) executeAndCollect(j *job) execOutcome {
	if err := j.validateBeforeExecution(); err != nil {
		return execOutcome{phase: "rejected", exec: protocol.OwnerExecFailed, text: err.Error(),
			data: payloads.ShellEventData{Command: j.command, WorkDir: j.workDir, Error: err.Error()}}
	}
	start := time.Now()
	limit := s.maxOutputNow() // 每次执行只读一次上限：截断与补报文案共用，杜绝两次读数不一致
	if j.plan != nil {
		limit = j.plan.MaxOutputBytes
	}
	res, err := s.runCommand(j, limit)
	res.DurationMS = time.Since(start).Milliseconds()
	// 取消的结论优先于「执行报错」：进程若已收回，err 可能只是等待管道收尾的噪声；
	// 没收回则必须是 unknown，不能落成 failed 或 done。
	confirmed, unconfirmed := j.ctl.cancelState()
	switch {
	case confirmed:
		return execOutcome{phase: "cancelled", exec: protocol.OwnerExecCancelled, text: renderCancelled(j, res, limit), data: res}
	case unconfirmed:
		if res.Error == "" {
			res.Error = "取消后未能确认进程已终止（进程可能仍在运行）"
		}
		return execOutcome{phase: "failed", exec: protocol.OwnerExecUnknown, text: renderCancelUnconfirmed(j, res, limit), data: res}
	case err != nil:
		if res.Error == "" {
			res.Error = err.Error()
		}
		return execOutcome{phase: "failed", exec: protocol.OwnerExecFailed,
			text: fmt.Sprintf("未能执行：%v\n$ %s", err, j.command), data: res}
	default:
		return execOutcome{phase: "done", exec: protocol.OwnerExecDone, text: renderDone(j, res, limit), data: res}
	}
}

// 只门控终态的投递顺序，实际命令无需等待 approved 的网络往返。
func (s *Server) reportAfterProgress(j *job, phase, text string, data payloads.ShellEventData) {
	if j.progressReady != nil {
		<-j.progressReady
	}
	s.report(j, phase, text, data)
}

// ---------- 补报 ----------

// report 向补报目标（帧头决定的那个服务）补报一条进展，受理回执已带走 item 句柄。
// 非终态：accepted（刚受理）、approved（开始执行）；其余阶段都是终态。
func (s *Server) report(j *job, phase, text string, data payloads.ShellEventData) {
	if strings.TrimSpace(j.reportTo.ID) == "" {
		s.logger.Printf("命令 %s 无补报目标，补报丢弃（phase=%s）", j.item, phase)
		return
	}
	data.Approval = j.approval
	if j.approval != nil && (phase == "approved" || phase == "rejected") {
		text = fmt.Sprintf("[审批 %s / %s / 规则 %s] %s\n%s", j.approval.Decision, j.approval.ReasonCode, j.approval.PolicyVersion, j.approval.Feedback.Summary, text)
		if len(j.approval.Feedback.RuleIDs) > 0 {
			text += "\n命中规则：" + strings.Join(j.approval.Feedback.RuleIDs, ", ")
		}
		if len(j.approval.Feedback.Unknowns) > 0 {
			text += "\n未覆盖结构：" + strings.Join(j.approval.Feedback.Unknowns, ", ")
		}
	}
	p := protocol.AsyncResultPayload{ItemID: j.item, Phase: phase, Text: text, Final: isFinalPhase(phase)}
	if j.ledgerCall {
		// 直报账本：每条补报一个只生成一次、重试复用的 report_id，以及同一 call_id 内
		// 单调的 report_seq（accepted 占 1，之后从 2 起）。非账本调用不带这两个标识。
		p.ReportID = protocol.NewID()
		p.ReportSeq = j.nextReportSeq()
	}
	if raw, err := protocol.EncodePayload(data); err == nil {
		p.Data = raw
	} else {
		s.logger.Printf("补报载荷编码失败（结构化补充丢弃）: %v", err)
	}
	s.logger.Printf("补报 %s（phase=%s, final=%v, seq=%d）→ %s", j.item, phase, p.Final, p.ReportSeq, j.reportTo.ID)
	// 在当前后台 job 内顺序投递，避免 done 抢在 approved 之前抵达并终结模型记账。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.deliverReport(ctx, j, p); err != nil {
		s.logger.Printf("补报 %s 未确认送达: %v", j.item, err)
		s.Report("shell_feedback", "异步结果未确认送达；item="+j.item)
	}
}

// isFinalPhase 判断一条补报是不是终态：只有 accepted / approved 后面还有话要说。
func isFinalPhase(phase string) bool {
	return phase != "accepted" && phase != "approved"
}

// 受理回执与后台补报走不同连接，补报可能先到。只有明确 ignored
// （对端尚未登记 item）才短暂重试；网络状态不明时不重发，避免重复启动模型轮次。
// 补报只发往一个目标（帧头 report_to，未设置时是原调用方），绝不双发；
// 帧头回传 call_id（未走账本时为空，不上线），账本据此把补报配回那次调用。
func (s *Server) deliverReport(ctx context.Context, j *job, p protocol.AsyncResultPayload) error {
	delay := 50 * time.Millisecond
	hdr := service.CallHeader{CallID: j.callID}
	for {
		raw, err := s.CallWithHeader(ctx, j.reportTo.ID, "report_result", p, j.trace, hdr)
		if err != nil {
			return err
		}
		var receipt struct {
			Status string `msgpack:"status"`
		}
		if err := protocol.DecodeRaw(raw, &receipt); err != nil {
			return fmt.Errorf("反馈回执无效: %w", err)
		}
		if receipt.Status != "ignored" {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if delay < 400*time.Millisecond {
			delay *= 2
		}
	}
}

// ---------- 运行时取值（设置下发即时生效） ----------

func (s *Server) rootNow() string {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.root
}

func (s *Server) shellNow() string {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.shell
}

func (s *Server) timeoutNow() time.Duration {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.timeout
}

func (s *Server) maxOutputNow() int64 {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.maxOutput
}

func (s *Server) maxRunningNow() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.maxRunning
}

func (s *Server) approvalServiceNow() string {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.approvalService
}

func (s *Server) approvalWaitNow() time.Duration {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.approvalWait
}

// oneLine 把命令压成一行（日志用）。
func oneLine(cmd string) string {
	return strings.Join(strings.Fields(cmd), " ")
}

// resolveRoot 校验工作目录根：必须是存在的目录，返回解析链接后的绝对路径。
func resolveRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("工作目录根无效 %q: %v", dir, err)
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("工作目录根不存在或不是目录: %s", abs)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return abs, nil
}
