package server

// timer 服务的核心：受理「N 毫秒后唤醒我」，到点把一条补报跳回调用方。
//
// 边界（与 shell 同一套「受理即回执」协议，见 method 的 long_running 标志）：
//   - 受理回执立即返回（带 item 句柄），到点前**不占调用方的任何等待位**：调用方的收尾
//     不被一条计时扣住，期内的其它工具照常派发、照常回来（这就是「不阻塞」的落点）；
//   - 到点由本服务发 report_result 补报回调用方：调用方任务还在跑就注入并唤醒，已收尾
//     就以补报开一轮（结果不丢）；
//   - 补报目标由受理帧头决定（第三步 M1）：帧头带 report_to 就发它并在帧头回传 call_id，
//     否则回退发原调用方——工具不认识任何账本服务的名字，每次补报只发一个目标；
//   - 计时不动消息循环：每条计时一个 time.Timer + 回调，绝不在处理函数里 Sleep 或等待
//     ——长计时与短计时互不影响，服务随时可服务其它请求。
//
// 计时只在内存里：进程重启即丢，调用方的在途记账由它自己的兜底（reasoner 侧 24h 过期）清理。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
	"github.com/NouSart/sump/timer/payloads"
)

// Config 是 timer 的启动配置（引导只靠它：自己的名字/地址 + 设置中心地址 + 两条护栏 + 门户）。
type Config struct {
	Name              string        // 服务名（注册用）
	Listen            string        // 监听地址 host:port
	Center            string        // 设置中心 WS 地址
	HeartbeatInterval time.Duration // 心跳间隔（默认 15s）
	MaxDuration       time.Duration // 单次计时上限（默认 1h；天花板 23h，见 maxCeiling）
	MaxPending        int           // 在计时器上限（默认 64；满即拒，不排队）
	Portal            string        // 门户服务名（留空 = 不推门户，不展示倒计时）
	// EnrollFile / KeyFile / AuthMode 是连接认证的启动参数，原样交给骨架：
	// 注册令牌文件（空 = 不带令牌；指定了但读不到 → 启动失败）、
	// 签名密钥文件（空 = data/keys/<服务名>.key；"-" = 只放内存）、
	// 入站认证口径 strict / off（空 = 骨架默认 strict；off 仅供本地调试）。
	EnrollFile, KeyFile, AuthMode string
}

// minDuration 是单次计时的下限：比它更短没有意义（模型一次往返都远超它），也顺手挡住忙等刷计时。
const minDuration = 100 * time.Millisecond

// defaultIdempotencyTTL 是 sleep 在名片上声明的派发幂等保留时长：一次派发及其受理回执
// 在这么久内可按同一幂等键重放（骨架的 SPv2 重放缓存负责，声明与实现同值）。
const defaultIdempotencyTTL = time.Hour

// maxCeiling 是单次计时的**天花板**（设置项也调不过它）：23 小时。
// 上限不是 timer 自己想要的，而是调用方的记账寿命决定的——reasoner 的受理登记只活
// asyncJobTTL = 24h，超过就清，补报到了也会被忽略（调用方永远醒不来）。
// 留 1 小时余量：贴着 24h 设，只会造出"看着能设、其实白设"的旋钮。
const maxCeiling = 23 * time.Hour

// maxNoteRunes 是 note（到点补报里原样带回的那句话）的长度上限，超出截断——
// 它会进调用方的模型上下文，长度得有个头。
const maxNoteRunes = 200

// Server 是 timer 服务实例（服务骨架 + 在计时器表）。
type Server struct {
	*service.Service

	cfg        Config
	logger     *log.Logger
	signReport reportSigner

	setMu       sync.Mutex
	maxDuration time.Duration
	maxPending  int
	portal      string // 门户服务名（timer.portal 热改；空 = 不推）

	mu      sync.Mutex
	pending map[string]*timing // item → 在计时器
	seq     int64              // 计时表的状态版本（每次受理/到点/撤销都 ++；快照与 list 都带它）
	pushed  map[string]bool    // 上一轮推过门户的 caller（本轮没有的要补一条空快照）
}

// portalName 返回当前门户服务名（空 = 不推快照）。
func (s *Server) portalName() string {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.portal
}

// setPortalName 更新门户服务名（设置下发 / 拉取调用）。
func (s *Server) setPortalName(v string) {
	s.setMu.Lock()
	s.portal = v
	s.setMu.Unlock()
}

// timing 是一条在计时器（受理后、到点前）。
//
// 补报路由（第三步 M1）：目标由受理帧头决定——帧头带 report_to 就发它，否则发原调用方
// （service.ReportTarget）；call_id 原样回传到补报帧头，账本据此把补报配回那次调用。
type timing struct {
	item     string
	caller   string   // 受理时的调用方（门户快照按它分组；非账本调用的补报目标也是它）
	reportTo spv2.Ref // 补报目标：帧头 report_to，未设置时是受理时的调用方 from
	callID   string   // 帧头 call_id（调用账本标识；空 = 非账本调用）
	ledger   bool     // 帧头带 report_to（走账本）：受理后先补 accepted，补报带 report_id/report_seq
	trace    string   // 链路 id（原样沿用）
	ms       int64
	note     string
	fireAt   time.Time
	timer    *time.Timer

	// 补报序号：同一 call_id 内单调（accepted 占 1，之后从 2 起）。到点回调与撤销
	// 可能并发调用 report，所以用锁而不是「调用顺序」保证单调。
	reportMu  sync.Mutex
	reportSeq int
}

// nextReportSeq 取本调用的下一个补报序号（从 1 起单调递增）。
func (t *timing) nextReportSeq() int {
	t.reportMu.Lock()
	defer t.reportMu.Unlock()
	t.reportSeq++
	return t.reportSeq
}

// New 创建实例并注册动作。
func New(cfg Config, logger *log.Logger) *Server {
	if cfg.MaxDuration <= 0 {
		cfg.MaxDuration = time.Hour
	}
	if cfg.MaxPending <= 0 {
		cfg.MaxPending = 64
	}
	s := &Server{
		cfg:        cfg,
		logger:     logger,
		signReport: defaultReportSigner,

		maxDuration: cfg.MaxDuration,
		maxPending:  cfg.MaxPending,
		portal:      cfg.Portal,

		pending: map[string]*timing{},
		pushed:  map[string]bool{},
	}
	if s.maxDuration > maxCeiling {
		s.maxDuration = maxCeiling
	}
	// 名片不在服务侧另写一份动作清单：骨架按已注册 method 出名册条目（Tool/LongRunning/
	// Batchable 取 method 标志；Input/Output 就是方法自己的 Schema）。迁移前的散文已搬进
	// 对应 Schema，见 tests/methods_contract_test.go 的迁移前清单。
	s.Service = service.New(service.Config{
		Name:              cfg.Name,
		Title:             "定时",
		Listen:            cfg.Listen,
		Center:            cfg.Center,
		HeartbeatInterval: cfg.HeartbeatInterval,
		EnrollFile:        cfg.EnrollFile,
		KeyFile:           cfg.KeyFile,
		AuthMode:          cfg.AuthMode,
		Description:       "计时器：受理「N 毫秒后唤醒我」，到点把补报跳回调用方（受理即回执，全程不阻塞）",
		Logger:            logger,
		// 幂等重放由骨架统一做（sleep 名片上声明了 idempotent:true）；保留时长与名片声明同值。
		IdempotencyTTL: defaultIdempotencyTTL,
	})
	// 可设置项：预设 = 本服务的启动引导值（来源见 main.go 的 flag）。
	s.HandleSetting("max_ms", strconv.FormatInt(cfg.MaxDuration.Milliseconds(), 10), func(v string) error {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < minDuration.Milliseconds() {
			return fmt.Errorf("需要 ≥%d 的整数（毫秒），收到 %q", minDuration.Milliseconds(), v)
		}
		if n > maxCeiling.Milliseconds() {
			return fmt.Errorf("不接受 %dms：天花板 %s（调用方的受理登记只活 24h，再长补报会被忽略）", n, maxCeiling)
		}
		s.setMaxDuration(time.Duration(n) * time.Millisecond)
		return nil
	}, service.Label("单次定时上限"),
		service.Hint("最多能定多久，超过这个值会被直接拒绝"),
		service.As("number"),
		service.Unit("ms"))
	s.HandleSetting("max_pending", strconv.Itoa(cfg.MaxPending), func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("需要 ≥1 的整数，收到 %q", v)
		}
		s.setMaxPending(n)
		return nil
	}, service.Label("同时挂起的定时上限"),
		service.Hint("最多同时有多少个等唤醒的定时，满了新请求会被拒绝"),
		service.As("number"),
		service.Unit("count"))
	// 三条 method 是唯一声明：名册条目的 methods 就取这里（Tool/LongRunning/Batchable
	// 取标志，Input/Output 就是方法自己的 Schema）。sleep 是「受理即回执」的长任务；
	// cancel 是同步回执；list 只给门户，不作为 LLM 工具暴露。
	s.HandleNative(spv2.Method{
		Name: "sleep", Tool: true, LongRunning: true,
		// 派发幂等：同一调用方用同一 idempotency_key 重复派发时只受理一条计时、回同一份受理回执
		// （重放由骨架的 SPv2 幂等缓存保证，保留时长见 defaultIdempotencyTTL）。
		Idempotent:       true,
		IdempotencyTTLMS: defaultIdempotencyTTL.Milliseconds(),
		Description:      "计时器：N 毫秒后唤醒调用方",
		Input: map[string]any{
			"type":        "object",
			"description": "{ms, note?}——ms 是时长（毫秒）；note 是到点补报里原样带回来的一句话（给你自己看的备注）",
			"properties": map[string]any{
				"ms":   map[string]any{"type": "integer"},
				"note": map[string]any{"type": "string"},
			},
			"required": []any{"ms"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "受理回执 {item_id, phase, fire_at}；到点后由 report_result 补报送达（可能在你收尾之后才到）",
			"properties": map[string]any{
				"item_id": map[string]any{"type": "string"},
				"phase":   map[string]any{"type": "string"},
				"fire_at": map[string]any{"type": "string"},
			},
			"required": []any{"item_id", "phase", "fire_at"},
		},
	}, s.nativeSleep)
	s.HandleNative(spv2.Method{
		Name: "cancel", Tool: true,
		Description: "撤销尚未到点的计时",
		Input: map[string]any{
			"type":        "object",
			"description": "{item_id}——sleep 受理回执里给出的句柄",
			"properties":  map[string]any{"item_id": map[string]any{"type": "string"}},
			"required":    []any{"item_id"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "{item_id, status}——canceled（已撤销，补报已发出）/ unknown（没有这个句柄或已到点）",
			"properties": map[string]any{
				"item_id": map[string]any{"type": "string"},
				"status":  map[string]any{"type": "string"},
			},
			"required": []any{"item_id", "status"},
		},
	}, s.nativeCancel)
	s.HandleNative(spv2.Method{
		Name:        "list",
		Description: "列出当前在计时器（门户冷启动用）",
		Input: map[string]any{
			"type":        "object",
			"description": "{}",
		},
		Output: map[string]any{
			"type":        "object",
			"description": "{seq, timers:[{item_id, caller, ms, fire_at, note}]}——seq 单调递增，用来丢弃乱序的旧快照",
			"properties": map[string]any{
				"seq": map[string]any{"type": "integer"},
				"timers": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"item_id": map[string]any{"type": "string"},
							"caller":  map[string]any{"type": "string"},
							"ms":      map[string]any{"type": "integer"},
							"fire_at": map[string]any{"type": "string"},
							"note":    map[string]any{"type": "string"},
						},
					},
				},
			},
			"required": []any{"seq", "timers"},
		},
	}, s.nativeList)
	// owner 侧控制面（R-029）：owner_status 回报在计时器；cancel 复用撤销路径；
	// pause / resume 没有概念，回 not_supported（见 owner_control.go）。
	s.Service.SetOwnerControl(s)
	// 门户服务名：热改（空 = 不推快照；改名后下一次状态变化就推给新门户）。
	s.HandleSetting("portal", cfg.Portal, func(v string) error {
		s.setPortalName(strings.TrimSpace(v))
		return nil
	}, service.Label("把状态推给哪个门户"),
		service.Hint("定时到点/新增/撤销时把快照推给这个服务；关掉就不推"),
		service.As("optional-service"))
	// 只读项：启动参数带起来的（换它要重启）。
	s.HandleReadOnly("name", cfg.Name)
	s.HandleReadOnly("addr", cfg.Listen)
	s.HandleReadOnly("center", cfg.Center)
	return s
}

// Start 启动服务骨架；设置同步由骨架负责（注册后全量下发 + 拉取兜底）。
func (s *Server) Start(ctx context.Context) error {
	return s.Service.Start(ctx)
}

// maxDurationValue 返回当前的单次计时上限。
func (s *Server) maxDurationValue() time.Duration {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.maxDuration <= 0 {
		return time.Hour
	}
	return s.maxDuration
}

func (s *Server) setMaxDuration(d time.Duration) {
	s.setMu.Lock()
	s.maxDuration = d
	s.setMu.Unlock()
}

// maxPendingValue 返回当前的在计时器上限。
func (s *Server) maxPendingValue() int {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if s.maxPending < 1 {
		return 64
	}
	return s.maxPending
}

func (s *Server) setMaxPending(n int) {
	s.setMu.Lock()
	s.maxPending = n
	s.setMu.Unlock()
}

// PendingCount 返回在计时器条数（退出日志用）。
func (s *Server) PendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// StopAll 停掉所有在计时器（退出前调用：不再触发到点补报）。
func (s *Server) StopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for item, t := range s.pending {
		t.timer.Stop()
		delete(s.pending, item)
	}
}

// ---------- 动作 ----------

// sleepRequest 是一次 sleep 受理里与补报相关的入站元数据（取自帧头与帧 body）。
type sleepRequest struct {
	caller   string   // 受理时的调用方（帧头 from；门户快照与旧调用方的补报都用它）
	reportTo spv2.Ref // 补报目标：帧头 report_to 优先，否则回退原调用方（service.ReportTarget）
	callID   string   // 帧头 call_id（调用账本标识）
	ledger   bool     // 帧头带 report_to（走账本）：受理后补一条 accepted，补报带 report_id/report_seq
	trace    string   // 链路 id（帧头 work）
	body     []byte   // sleep 的 body（TimerSleepPayload）
}

// nativeSleep 受理一次计时：立即回执，到点由 report_result 补报（处理函数里不等待）。
//
// 走账本的调用（帧头带 report_to）受理后立刻补一条 accepted，其余补报一律发往
// report_to 并在帧头回传 call_id；没有 report_to 的旧调用方不期望 accepted，也不发。
func (s *Server) nativeSleep(_ context.Context, call *spv2.Call) error {
	req := sleepRequest{
		caller:   call.Frame.From.ID,
		reportTo: service.ReportTarget(call),
		callID:   call.Frame.CallID,
		ledger:   hasReportTo(call.Frame),
		trace:    call.Frame.Work,
		body:     call.Frame.Body,
	}
	out, t, err := s.sleep(req)
	if err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	if err := call.Reply(out); err != nil {
		return err
	}
	// 受理回执先出，accepted 紧随其后（不把回执扣在补报往返上）；到点/撤销都在它之后。
	if t.ledger {
		s.report(t, "accepted", acceptedText(t), false)
	}
	return nil
}

// hasReportTo 判断这次入站调用是否走账本：帧头带 report_to（补报目标非空）。
// 补报目标为空 = 旧调用方（如网页终端直调），既不回 accepted 也不带补报标识。
func hasReportTo(f spv2.Frame) bool {
	return f.ReportTo != nil && strings.TrimSpace(f.ReportTo.ID) != ""
}

func (s *Server) sleep(req sleepRequest) (any, *timing, error) {
	var rq protocol.TimerSleepPayload
	if err := protocol.DecodeRaw(req.body, &rq); err != nil {
		return nil, nil, err
	}
	if rq.MS < minDuration.Milliseconds() {
		return nil, nil, fmt.Errorf("不接受时长 %dms：至少 %dms", rq.MS, minDuration.Milliseconds())
	}
	if maxMS := s.maxDurationValue().Milliseconds(); rq.MS > maxMS {
		return nil, nil, fmt.Errorf("不接受时长 %dms：上限 %dms（设置项 max_ms 可调）", rq.MS, maxMS)
	}
	note, clipped := clipRunes(rq.Note, maxNoteRunes)

	t := &timing{
		item:     protocol.NewID(),
		caller:   req.caller,
		reportTo: req.reportTo,
		callID:   req.callID,
		ledger:   req.ledger,
		trace:    req.trace,
		ms:       rq.MS,
		note:     note,
		fireAt:   time.Now().Add(time.Duration(rq.MS) * time.Millisecond),
	}
	// 计时先起、再登记：撤销路径只要在表里看得见它，就一定能 Stop 到它。
	t.timer = time.AfterFunc(time.Duration(rq.MS)*time.Millisecond, func() { s.fire(t.item) })

	s.mu.Lock()
	full := len(s.pending) >= s.maxPendingValue()
	if !full {
		s.pending[t.item] = t
		s.seq++
	}
	s.mu.Unlock()
	if full {
		t.timer.Stop()
		return nil, nil, fmt.Errorf("在计时器已满（%d 条），不排队：稍后再试或先 cancel 掉不用的", s.maxPendingValue())
	}

	s.logger.Printf("受理计时 %s（来自 %s，补报 → %s，call_id=%q）：%dms 后到点%s",
		t.item, t.caller, t.reportTo.ID, t.callID, rq.MS, tripped(clipped))
	s.pushPortalState(t.trace)
	return protocol.TimerSleepResult{
		ItemID: t.item,
		Phase:  "queued",
		FireAt: t.fireAt.Format(time.RFC3339),
	}, t, nil
}

// nativeCancel 撤销一次已受理、尚未到点的计时；撤销即发一条 final 补报，
// 免得调用方那边的在途记账一直挂着（它靠 final 释放）。
func (s *Server) nativeCancel(_ context.Context, call *spv2.Call) error {
	out, err := s.cancel(call.Frame.Body)
	if err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return call.Reply(out)
}

func (s *Server) cancel(body []byte) (any, error) {
	var req protocol.TimerCancelPayload
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return nil, err
	}
	return s.cancelTiming(req.ItemID)
}

// cancelTiming 撤销一条在计时器（cancel method 与 owner_control 共用这一条路径）。
// 撤销即发一条 final 补报（发往受理帧头决定的补报目标），免得调用方那边的在途记账一直挂着
// （它靠 final 释放）。
// 不在表里时回 status=unknown——已到点 / 已撤销 / 从没存在过，如实说，不假装成功。
func (s *Server) cancelTiming(itemID string) (any, error) {
	if itemID == "" {
		return nil, errors.New("cancel: item_id 必填")
	}

	s.mu.Lock()
	t, ok := s.pending[itemID]
	if ok {
		delete(s.pending, itemID)
		s.seq++
	}
	s.mu.Unlock()

	if !ok {
		return protocol.TimerCancelResult{ItemID: itemID, Status: "unknown"}, nil
	}
	t.timer.Stop()
	s.report(t, "canceled", fmt.Sprintf("计时已撤销：原本还会在 %s 后到点，调用方无须再等。", durationText(t.ms)), true)
	s.pushPortalState(t.trace)
	s.logger.Printf("撤销计时 %s（来自 %s）", t.item, t.caller)
	return protocol.TimerCancelResult{ItemID: itemID, Status: "canceled"}, nil
}

// fire 到点：摘登记（摘不到 = 已被撤销）后发补报。在计时回调里跑，不碰消息循环。
func (s *Server) fire(item string) {
	s.mu.Lock()
	t, ok := s.pending[item]
	if ok {
		delete(s.pending, item)
		s.seq++
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	s.report(t, "done", wakeText(t), true)
	s.pushPortalState(t.trace)
	s.logger.Printf("到点 %s（来自 %s，%dms）", t.item, t.caller, t.ms)
}

// nativeList 回报当前在计时器（门户冷启动时拉一次；之后的变动由 pushPortalState 主动推）。
func (s *Server) nativeList(_ context.Context, call *spv2.Call) error {
	out, err := s.list()
	if err != nil {
		return call.ReplyError(spv2.CodeInternal, err.Error(), false, nil)
	}
	return call.Reply(out)
}

func (s *Server) list() (any, error) {
	s.mu.Lock()
	items := make([]payloads.TimerItem, 0, len(s.pending))
	for _, t := range s.pending {
		items = append(items, timerItem(t))
	}
	seq := s.seq
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].FireAt < items[j].FireAt })
	return payloads.TimerListResult{Seq: seq, Timers: items}, nil
}

// pushPortalState 把当前在计时器按 boss 分组推给门户（一次变动一条快照）。
// 未接入门户（-portal 留空）时什么也不做。
//
// 两条不显眼但必要的事：
//   - 上一轮推过、这一轮已经没有的 boss 要补一条**空快照**——否则门户那边的倒计时会一直挂着
//     （门户只认快照，不去猜"它是不是到点了"）；
//   - 每条快照带单调递增的 seq——骨架的 Fire 各自成 goroutine，**到达顺序无保证**
//     （shell 的测试里就实测到过倒序到达），门户只认序号更大的。
func (s *Server) pushPortalState(trace string) {
	portal := s.portalName()
	if portal == "" {
		return
	}
	s.mu.Lock()
	groups := map[string][]payloads.TimerItem{}
	cur := map[string]bool{}
	for _, t := range s.pending {
		groups[t.caller] = append(groups[t.caller], timerItem(t))
		cur[t.caller] = true
	}
	prev := s.pushed
	s.pushed = cur
	seq := s.seq
	s.mu.Unlock()

	for boss, items := range groups {
		s.Fire(portal, "timer_state", payloads.TimerStatePayload{Boss: boss, Seq: seq, Timers: items}, trace)
	}
	for boss := range prev {
		if !cur[boss] {
			s.Fire(portal, "timer_state", payloads.TimerStatePayload{Boss: boss, Seq: seq}, trace)
		}
	}
}

// timerItem 把一条在计时器描述成对外形状。
func timerItem(t *timing) payloads.TimerItem {
	return payloads.TimerItem{
		ItemID: t.item,
		Caller: t.caller,
		MS:     t.ms,
		FireAt: t.fireAt.Format(time.RFC3339),
		Note:   t.note,
	}
}

// report 向补报目标发一条补报（受理回执已带走句柄，这里只送后续消息）。
//
// 目标与标识由受理帧头决定，不做双发：
//   - 走账本（帧头带 report_to）：发往 report_to，帧头回传 call_id，载荷带 report_id
//     （只生成一次、重试复用）与同一 call_id 内单调的 report_seq；
//   - 旧调用方（没有 report_to）：单一路径发回原调用方，不带账本标识——与改动前一致。
//
// 每次调用只发一个目标；源码里不出现任何账本服务的名字。
func (s *Server) report(t *timing, phase, text string, final bool) {
	if strings.TrimSpace(t.reportTo.ID) == "" {
		s.logger.Printf("计时 %s 无补报目标，补报丢弃（phase=%s）", t.item, phase)
		return
	}
	p := protocol.AsyncResultPayload{
		ItemID: t.item,
		Phase:  phase,
		Text:   text,
		Final:  final,
	}
	if !t.ledger {
		s.Fire(t.reportTo.ID, "report_result", p, t.trace)
		return
	}
	signed, err := s.prepareLedgerReport(t, p)
	if err != nil {
		s.logger.Printf("L2 缺口：计时 %s 的账本补报（phase=%s）未发送: %v", t.item, phase, err)
		return
	}
	s.logger.Printf("补报 %s（phase=%s, final=%v, seq=%d, report_id=%s）→ %s（call_id=%q）",
		t.item, phase, final, signed.reportSeq, signed.reportID, t.reportTo.ID, t.callID)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.deliverLedgerReport(ctx, signed); err != nil {
		// 补报失败只记缺口：计时本身的状态是权威的，不能因为账本暂时不可达就改口或重签重发。
		s.logger.Printf("L2 缺口：补报 %s（phase=%s, report_id=%s, seq=%d）未确认送达，不重发: %v",
			t.item, phase, signed.reportID, signed.reportSeq, err)
	}
}

// acceptedText 是受理补报的文案（账本据此把这次调用推进为「已受理」并回填句柄）。
func acceptedText(t *timing) string {
	text := fmt.Sprintf("已受理：%s 后到点。", durationText(t.ms))
	if t.note != "" {
		text += "\n你留的备注：" + t.note
	}
	return text
}

// wakeText 是到点补报注入调用方的那句话——调用方的模型看到的就是它。
func wakeText(t *timing) string {
	text := fmt.Sprintf("到点了：%s 的计时结束。", durationText(t.ms))
	if t.note != "" {
		text += "\n你当时留的备注：" + t.note
	}
	text += "\n（还要接着等就再设一次计时。）"
	return text
}

// durationText 把毫秒写成人读的时长（Go 自己的格式：500ms / 30s / 1h30m0s）。
func durationText(ms int64) string {
	return (time.Duration(ms) * time.Millisecond).String()
}

// clipRunes 按字符（不是字节）截断，避免把一个汉字切成半个。
func clipRunes(s string, max int) (string, bool) {
	r := []rune(s)
	if len(r) <= max {
		return s, false
	}
	return string(r[:max]) + "…", true
}

// tripped 在日志里标注 note 被截断了。
func tripped(clipped bool) string {
	if clipped {
		return "（note 超长已截断）"
	}
	return ""
}
