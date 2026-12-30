package spv2

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/vmihailenco/msgpack/v5"
)

// Handler 处理一次 call/event。call 必须通过 Call.Reply / ReplyError / SendStream 回应。
type Handler func(ctx context.Context, call *Call) error

// 丢弃原因（sump_dropped_total 的 reason 标签）：一类事件一个取值，全部低基数、可枚举。
const (
	dropUndecodable  = "undecodable"     // 反序列化失败：连帧头都拿不到，无法归属
	dropInvalidFrame = "invalid_frame"   // 帧校验失败：版本 / 必填字段 / 目标不是本服务
	dropMaxBody      = "max_body"        // body 超过服务卡上限
	dropMaxHeader    = "max_header"      // 帧头超过上限
	dropNoDispatcher = "unhandled_frame" // 校验通过但没有分发分支（如 reply/stream 帧打到服务端）
	dropNoHello      = "no_hello"        // 连接首帧不是 hello（spec §5.1 握手未完成）
)

// ServerOptions 是服务端选项。
type ServerOptions struct {
	MaxMessageBytes int64
	ActionTimeout   time.Duration
	WriteTimeout    time.Duration
	MaxInflight     int
	Metrics         *Registry
	Idempotency     *IdempotencyCache
	Logger          *log.Logger // 丢弃与 panic 的落点；默认 log.Default()
	HealthChecks    []HealthChecker
	// HealthTimeout 是 health method 与 /readyz 执行探针的总上限（默认 5s）。
	// 探针必须尊重 ctx；超时尚未返回的探针按 fail 计，健康端点不跟着挂住。
	HealthTimeout time.Duration
	// MaxStreams 是单连接同时打开的流上限（spec §3.5 默认 32）；<=0 时取卡片 max_stream。
	MaxStreams int
	// MaxStreamBuffer 是单流累计发送字节上限（spec §3.5 默认 1 MiB）。
	MaxStreamBuffer int64
	// MaxHeader 是帧头上限（spec §3.5 默认 16 KiB）；<=0 时取卡片 max_header。
	MaxHeader int64
	// MetricsExtra 在本地指标快照后追加外部聚合指标（如门面汇总内部服务）。
	// 只读；失败/超时由实现自己处理，不能阻塞 metrics 响应。
	MetricsExtra func(context.Context) []Metric
	// HelloAuth 启用连接认证：hello 带 auth 时必须通过它，通过后连接身份 = 它返回的 peer。
	// nil（默认）表示不校验 auth，行为与旧实现完全一致。
	HelloAuth HelloAuthVerifier
	// HelloAuthReason 是 HelloAuth 的加法版本：拒绝时可以交回理由（见 HelloAuthReasonVerifier）。
	// 两者同时配置时以 HelloAuthReason 为准；都不配置时行为与旧实现一致。
	HelloAuthReason HelloAuthReasonVerifier
	// HelloAuthClock 是 hello 认证用的「当前时间」（ts 窗口与 nonce 窗口共用；nil = time.Now）。
	HelloAuthClock func() time.Time
}

// ServerOption 修改 ServerOptions。
type ServerOption func(*ServerOptions)

func WithMaxMessageBytes(n int64) ServerOption {
	return func(o *ServerOptions) { o.MaxMessageBytes = n }
}
func WithActionTimeout(d time.Duration) ServerOption {
	return func(o *ServerOptions) { o.ActionTimeout = d }
}

// WithWriteTimeout 限制一次 WebSocket 写入，包含注册回执之后的事件推送。
// 未设置或非正值时采用 5 秒，与客户端默认值相同。
func WithWriteTimeout(d time.Duration) ServerOption {
	return func(o *ServerOptions) { o.WriteTimeout = d }
}

// WithMaxInflight 设置普通并发预算。握手、控制和补报另有少量专用名额。
func WithMaxInflight(n int) ServerOption {
	return func(o *ServerOptions) { o.MaxInflight = n }
}
func WithMetrics(r *Registry) ServerOption {
	return func(o *ServerOptions) { o.Metrics = r }
}

// WithIdempotency 启用幂等缓存。
func WithIdempotency(c *IdempotencyCache) ServerOption {
	return func(o *ServerOptions) { o.Idempotency = c }
}

// WithLogger 指定日志落点：丢弃帧与处理方 panic 必须留下痕迹，不能静默。
func WithLogger(l *log.Logger) ServerOption {
	return func(o *ServerOptions) { o.Logger = l }
}

// WithHealthChecks 注入依赖探针；health method 与 /readyz 使用同一组探针。
func WithHealthChecks(checkers ...HealthChecker) ServerOption {
	return func(o *ServerOptions) { o.HealthChecks = append(o.HealthChecks, checkers...) }
}

// WithHealthTimeout 指定健康探针的总执行上限（<=0 表示沿用调用方 ctx 的 deadline）。
func WithHealthTimeout(d time.Duration) ServerOption {
	return func(o *ServerOptions) { o.HealthTimeout = d }
}

// WithMaxStreams 覆盖单连接同时打开的流上限（默认取卡片 max_stream，缺省 32）。
func WithMaxStreams(n int) ServerOption {
	return func(o *ServerOptions) { o.MaxStreams = n }
}

// WithMaxStreamBuffer 覆盖单流累计发送字节上限（默认 1 MiB）。
func WithMaxStreamBuffer(n int64) ServerOption {
	return func(o *ServerOptions) { o.MaxStreamBuffer = n }
}

// WithMaxHeader 覆盖帧头上限（默认取卡片 max_header，缺省 16 KiB）。
func WithMaxHeader(n int64) ServerOption {
	return func(o *ServerOptions) { o.MaxHeader = n }
}

// WithMetricsExtra 追加外部聚合指标（门面用）。
func WithMetricsExtra(f func(context.Context) []Metric) ServerOption {
	return func(o *ServerOptions) { o.MetricsExtra = f }
}

// Server 是一个 SPv2.1 服务端。
type Server struct {
	card     Card
	handlers map[string]Handler
	opts     ServerOptions
	metrics  *Registry
	idem     *IdempotencyCache
	logger   *log.Logger
	sem      chan struct{}
	reserve  callReserve
	upgrader websocket.Upgrader
	started  time.Time
	// HTTP Server.Close 不会回收已升级的连接。nil 表示已停止接入。
	connMu    sync.Mutex
	conns     map[*conn]struct{}
	closeOnce sync.Once
	closeErr  error
	// now 是 hello 认证用的当前时间（WithHelloAuthClock 注入；nil 时取 time.Now）。
	now func() time.Time
	// nonces 是 hello.auth.nonce 的有界去重窗口（整个服务端共享：重放不分连接）。
	nonces *helloNonceCache
}

// NewServer 创建服务端。
func NewServer(card Card, opts ...ServerOption) (*Server, error) {
	if err := card.Validate(); err != nil {
		return nil, err
	}
	o := ServerOptions{MaxMessageBytes: 4 << 20, ActionTimeout: 30 * time.Second, MaxInflight: defaultMaxInflight, HealthTimeout: 5 * time.Second, MaxStreamBuffer: 1 << 20}
	for _, opt := range opts {
		opt(&o)
	}
	if o.MaxInflight < 0 {
		return nil, fmt.Errorf("MaxInflight 不能为负数")
	}
	for i, checker := range o.HealthChecks {
		if checker == nil {
			return nil, fmt.Errorf("health 探针 %d 为 nil", i)
		}
	}
	if o.Metrics == nil {
		o.Metrics = NewRegistry()
	}
	if o.Logger == nil {
		o.Logger = log.Default()
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 5 * time.Second
	}
	if o.MaxStreams <= 0 {
		if card.Limits.MaxStream > 0 {
			o.MaxStreams = card.Limits.MaxStream
		} else {
			o.MaxStreams = 32
		}
	}
	if o.MaxStreamBuffer <= 0 {
		o.MaxStreamBuffer = 1 << 20
	}
	if o.MaxHeader <= 0 {
		if card.Limits.MaxHeader > 0 {
			o.MaxHeader = card.Limits.MaxHeader
		} else {
			o.MaxHeader = 16 << 10
		}
	}
	if card.Limits.MaxHeader <= 0 {
		card.Limits.MaxHeader = o.MaxHeader
	}
	if o.HelloAuthClock == nil {
		o.HelloAuthClock = time.Now
	}
	s := &Server{
		conns: make(map[*conn]struct{}),
		card:  card, handlers: map[string]Handler{}, opts: o, metrics: o.Metrics, idem: o.Idempotency,
		logger: o.Logger,
		sem:    make(chan struct{}, o.MaxInflight), started: time.Now(),
		reserve:  newCallReserve(o.MaxInflight),
		upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
		now:      o.HelloAuthClock, nonces: newHelloNonceCache(o.HelloAuthClock),
	}
	s.Handle("hello", s.handleHello)
	s.Handle("health", s.handleHealth)
	s.Handle("metrics", s.handleMetrics)
	return s, nil
}

// Card 返回服务卡。
func (s *Server) Card() Card { return s.card }

// Metrics 返回指标注册表。
func (s *Server) Metrics() *Registry { return s.metrics }

// Handle 注册 method。
func (s *Server) Handle(name string, h Handler) { s.handlers[name] = h }

// Handler 返回 HTTP handler（挂到 /spv2）。
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serveWS) }

// Close 停止接入并关闭所有入站 WebSocket，包括还未完成 hello 的连接。
// 调用方仍负责关闭自己的 HTTP 监听。已经交给业务的请求不因断线而回滚。
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.connMu.Lock()
		active := s.conns
		s.conns = nil
		s.connMu.Unlock()
		for c := range active {
			if err := c.Close(); err != nil && s.closeErr == nil {
				s.closeErr = err
			}
		}
	})
	return s.closeErr
}

func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	s.connMu.Lock()
	stopped := s.conns == nil
	s.connMu.Unlock()
	if stopped {
		http.Error(w, "service stopped", http.StatusServiceUnavailable)
		return
	}
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &conn{ws: ws, writeTimeout: s.opts.WriteTimeout, done: make(chan struct{})}
	// 升级本身不能持锁。若此时刚好关停，不再启动读循环。
	s.connMu.Lock()
	if s.conns == nil {
		s.connMu.Unlock()
		_ = c.Close()
		return
	}
	s.conns[c] = struct{}{}
	s.connMu.Unlock()
	defer func() {
		_ = c.Close()
		s.connMu.Lock()
		delete(s.conns, c)
		s.connMu.Unlock()
	}()
	if s.opts.MaxMessageBytes > 0 {
		ws.SetReadLimit(s.opts.MaxMessageBytes)
	}
	for {
		_, data, err := ws.ReadMessage()
		if err != nil || c.closed.Load() {
			return
		}
		f, err := Unmarshal(data)
		if err != nil {
			// 解不开就不知道帧头（work / id / type 全没有），既无法回复也无法继续解析这条流；
			// 结束连接是让调用方立刻拿到 ErrConnClosed 的唯一办法。但"结束"不等于"不留痕迹"：
			// 丢弃必须计数 + 落日志，否则这条链路上谁也看不出帧被吃掉了。
			s.countDropped(Frame{}, dropUndecodable, err.Error())
			return
		}
		f.normalizeOptional()
		if err := f.Validate(); err != nil {
			if f.V == "" || f.ID == "" || f.Type == "" || f.Work == "" ||
				!validFromKind(f.From.Kind) || f.From.ID == "" || f.To.Kind == "" || f.To.ID == "" {
				s.countDropped(f, dropInvalidFrame, err.Error())
				return
			}
			s.reject(c, f, dropInvalidFrame, codeOf(err), err.Error(), retryableOf(err), detailsOf(err))
			continue
		}
		s.dispatch(c, f)
	}
}

func (s *Server) dispatch(c *conn, f Frame) {
	if err := ValidateTo(f, s.card.Actor); err != nil {
		s.reject(c, f, dropInvalidFrame, codeOf(err), err.Error(), retryableOf(err), detailsOf(err))
		return
	}
	if max := s.card.Limits.MaxBody; max > 0 && int64(len(f.Body)) > max {
		s.reject(c, f, dropMaxBody, CodeResourceExhausted, "body 超过 max_body", true, nil)
		return
	}
	// spec §3.5 max_header：帧头（不含 body）超限同样拒绝，不能等解完大 body 才说。
	if max := s.opts.MaxHeader; max > 0 {
		headerOnly := f
		headerOnly.Body = nil
		if raw, err := Marshal(headerOnly); err == nil && int64(len(raw)) > max {
			s.reject(c, f, dropMaxHeader, CodeResourceExhausted, "header 超过 max_header", false, nil)
			return
		}
	}
	// spec §5.1：连接后第一帧必须是 call method=hello；在此之前其它帧一律拒绝，
	// 不能默认信任一个没握手的对端（也不静默丢弃：call 要回错误，其它帧计数+日志）。
	if !c.helloOK() && !(f.Type == TypeCall && f.Method == "hello") {
		s.reject(c, f, dropNoHello, CodeInvalidArgument, "连接首帧必须是 hello", false, nil)
		return
	}
	// spec §10：流的取消是 call method=cancel 带 stream（可选 work）。
	// 这里只拦"带 stream 的 cancel"这一种传输层取消；服务自己的 cancel（work 取消）照常进 handler。
	if f.Type == TypeCall && f.Method == "cancel" {
		var req struct {
			Stream string `msgpack:"stream,omitempty"`
		}
		_ = f.DecodeBody(&req)
		if req.Stream != "" {
			n, cancelErr := c.cancelStream(f.Work, req.Stream)
			if cancelErr != nil {
				s.countError(cancelErr.Code)
				_ = c.send(NewErrorReply(f, s.card.Actor, cancelErr.Code, cancelErr.Message, false, nil))
				return
			}
			reply, err := NewReply(f, s.card.Actor, map[string]any{"cancelled": n})
			if err != nil {
				return
			}
			s.metrics.Counter("sump_stream_cancelled_total", "Stream cancellations", map[string]string{"outcome": "transport"}, float64(n))
			_ = c.send(reply)
			return
		}
	}
	switch f.Type {
	case TypeCall:
		s.observeRequestBytes(f.Method, len(f.Body))
		if notDesignedMethods[f.Method] {
			reply := NewErrorReply(f, s.card.Actor, CodeNotSupported, f.Method+" 在 v2.1 未设计", false, nil)
			s.countError(CodeNotSupported)
			s.observeResponseBytes(f.Method, len(reply.Body))
			_ = c.send(reply)
			return
		}
		h, ok := s.handlers[f.Method]
		if !ok {
			// 未知 method 的 call 必须回错误 reply（spec §8），这一帧有归属、有回执，不是丢弃。
			reply := NewErrorReply(f, s.card.Actor, CodeNotFound, "unknown method: "+f.Method, false, nil)
			s.countError(CodeNotFound)
			s.observeResponseBytes(f.Method, len(reply.Body))
			_ = c.send(reply)
			return
		}
		slot, borrowed := s.acquireCall(c, f.Method)
		if slot == nil {
			reply := NewErrorReply(f, s.card.Actor, CodeResourceExhausted, "server inflight limit", true, nil)
			s.countError(CodeResourceExhausted)
			s.observeResponseBytes(f.Method, len(reply.Body))
			_ = c.send(reply)
			return
		}
		run := func() {
			defer func() {
				<-slot
				if borrowed {
					<-s.reserve.borrow
				}
				c.inflight.Add(-1)
			}()
			s.runCall(c, f, h)
		}
		// 本连接的首个业务帧不能和自己的握手争最后一个名额。
		if f.Method == "hello" {
			run()
			return
		}
		go run()
	case TypeEvent:
		s.observeRequestBytes(f.Method, len(f.Body))
		h, ok := s.handlers[f.Method]
		if !ok {
			s.metrics.Counter("sump_unknown_event_total", "Unknown events", map[string]string{"method": s.methodLabel(f.Method)}, 1)
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), s.opts.ActionTimeout)
			defer cancel()
			call := &Call{Frame: f, srv: s, conn: c, peer: c.peerID()}
			s.invoke(ctx, call, h)
		}()
	default:
		// 校验通过但这里没有分支可走（服务端不该收到 reply/stream 帧）：过去静默 return。
		s.countDropped(f, dropNoDispatcher, "")
	}
}

// reject 是「入站帧没通过检查」的唯一处理口径：先按同一事件记账，
// 再对 call 补一帧错误 reply——补回执只为不让调用方空等，不改变事件的归类。
// 校验失败对 call / event / 其它帧一视同仁：一个事件，一个指标，一个 reason。
func (s *Server) reject(c *conn, f Frame, reason, code, msg string, retryable bool, details map[string]any) {
	s.countDropped(f, reason, msg)
	if f.Type == TypeCall {
		s.countError(code)
		reply := NewErrorReply(f, s.card.Actor, code, msg, retryable, details)
		s.observeResponseBytes(f.Method, len(reply.Body))
		_ = c.send(reply)
	}
}

// countDropped 累加 sump_dropped_total 并留一条日志（指标是聚合，日志是单条）。
// detail 只放原因性的短文本；不打 body 全文，也不把原始字节写进标签。
func (s *Server) countDropped(f Frame, reason, detail string) {
	// 先落日志再计数：测试与排障都以可见痕迹为准（反过来的顺序会产生
	// 「指标已到、日志未到」的竞态窗口，见 server_isolation_test.go）。
	msg := fmt.Sprintf("丢弃入站帧 reason=%s type=%q method=%q work=%q id=%q", reason, f.Type, f.Method, f.Work, f.ID)
	if detail != "" {
		msg += "：" + detail
	}
	s.logger.Printf("%s", msg)
	s.metrics.Counter("sump_dropped_total", "Dropped frames", map[string]string{"reason": reason}, 1)
}

// countPanic 累加 sump_panics_total 并把 panic 值与栈写进日志。
// 栈只进日志：指标标签必须低基数，错误信息也不该把内部细节带上线。
func (s *Server) countPanic(f Frame, r any) {
	s.metrics.Counter("sump_panics_total", "Recovered handler panics", map[string]string{"method": s.methodLabel(f.Method)}, 1)
	s.logger.Printf("处理方 panic 已隔离 method=%q work=%q id=%q: %v\n%s", f.Method, f.Work, f.ID, r, debug.Stack())
}

// 传输域最小指标（spec §12.3）：请求/响应字节与错误码。标签只放低基数的 method/code。
func (s *Server) observeRequestBytes(method string, n int) {
	s.metrics.Observe("sump_request_bytes", "Request body bytes", "bytes", map[string]string{"method": s.methodLabel(method)}, float64(n))
}

func (s *Server) observeResponseBytes(method string, n int) {
	s.metrics.Observe("sump_response_bytes", "Response body bytes", "bytes", map[string]string{"method": s.methodLabel(method)}, float64(n))
}

func (s *Server) countError(code string) {
	s.metrics.Counter("sump_errors_total", "Error replies", map[string]string{"code": code}, 1)
}

// methodLabel 把对端可控的 method 字符串收敛到卡片声明过的名字；
// 未声明的统一记 "other"，避免未知 method 把指标序列打爆（spec §12.2 低基数）。
func (s *Server) methodLabel(method string) string {
	if _, ok := s.card.Method(method); ok {
		return method
	}
	// 运行时注册的 handler 也是有限集合（代码里写死的），可以保留；只有对端随便起的
	// 未知名字才收敛到 other，避免指标序列被打爆。
	if _, ok := s.handlers[method]; ok {
		return method
	}
	return "other"
}

// 生成错误文本和编码错误详情也可能调用业务代码，沿用处理器的超时和 panic 隔离。
func (s *Server) invoke(ctx context.Context, call *Call, h Handler) {
	defer func() {
		if r := recover(); r != nil {
			s.countPanic(call.Frame, r)
			if call.Frame.Type == TypeCall && ctx.Err() == nil && !call.Replied() {
				_ = call.ReplyError(CodeInternal, fmt.Sprintf("处理方 %s 发生 panic，已隔离", call.Frame.Method), true, nil)
			}
		}
	}()
	err := h(ctx, call)
	if call.Frame.Type == TypeEvent {
		if err != nil {
			s.metrics.Counter("sump_event_errors_total", "Event handler errors", map[string]string{"method": s.methodLabel(call.Frame.Method)}, 1)
			s.countError(codeOf(err))
		}
		return
	}
	if ctx.Err() != nil || call.Replied() {
		return
	}
	if err != nil {
		_ = call.ReplyError(codeOf(err), err.Error(), retryableOf(err), detailsOf(err))
	} else {
		_ = call.ReplyError(CodeInternal, "handler did not reply", true, nil)
	}
}

func (s *Server) runCall(c *conn, f Frame, h Handler) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), s.opts.ActionTimeout)
	defer cancel()
	var entry *idemEntry
	// 身份属于连接，不能用其他连接的成功回执代替本次握手。
	if s.idem != nil && f.Method != "hello" && f.IdempotencyKey != "" {
		if m, ok := s.card.Method(f.Method); ok && m.Idempotent {
			var leader bool
			for {
				entry, leader = s.idem.begin(idemKeyOf(f))
				if leader {
					defer s.idem.finish(entry, Frame{})
					break
				}
				select {
				case <-entry.ready:
					if entry.frame.Type == TypeReply {
						s.sendCached(c, f, entry.frame, start)
						return
					}
				case <-ctx.Done():
					_ = c.send(NewErrorReply(f, s.card.Actor, CodeDeadlineExceeded, "幂等请求仍在处理中", true, nil))
					return
				}
			}
		}
	}
	call := &Call{Frame: f, srv: s, conn: c, peer: c.peerID(), ctx: ctx, cancel: cancel, entry: entry}
	s.metrics.AddGauge("sump_inflight_requests", "In-flight requests", map[string]string{"method": s.methodLabel(f.Method)}, 1)
	// panic 也走这条错误路径：invoke 把它转成 internal，调用方拿到回执而不是空等到超时。
	// handler 在独立 goroutine 里跑，到期先回 deadline_exceeded（spec §9.3「到点必须回
	// deadline_exceeded；不得挂住」）。handler 之后才返回的结果按 late result 丢弃：
	// Call.Reply / ReplyError / SendStream 已回应过一律拒绝。
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.invoke(ctx, call, h)
	}()
	var handshakeClosed <-chan struct{}
	if f.Method == "hello" {
		handshakeClosed = c.done
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-handshakeClosed:
		cancel()
	}
	// 处理函数返回和取消可能同时发生。普通回执在发布前复查上下文，
	// 剩下的调用由传输层给出唯一终态，异步 Send 的调用者也能释放请求号。
	switch ctx.Err() {
	case context.Canceled:
		msg := "流式调用已取消"
		if f.Method == "hello" {
			msg = "握手连接已关闭"
		}
		_ = call.replyErrorNow(CodeCancelled, msg, false, nil)
	case context.DeadlineExceeded:
		_ = call.replyErrorNow(CodeDeadlineExceeded, "处理方超过 action timeout，未在期限内返回", true, map[string]any{
			"method": f.Method, "timeout_ms": s.opts.ActionTimeout.Milliseconds(),
		})
	}
	s.metrics.AddGauge("sump_inflight_requests", "In-flight requests", map[string]string{"method": s.methodLabel(f.Method)}, -1)
	code := StatusOK
	if call.lastError != nil {
		code = call.lastError.Code
	}
	s.metrics.Counter("sump_requests_total", "Total requests", map[string]string{"method": s.methodLabel(f.Method), "code": code}, 1)
	s.metrics.Observe("sump_request_duration_seconds", "Request latency", "s", map[string]string{"method": s.methodLabel(f.Method)}, time.Since(start).Seconds())
}

// sendCached 重放幂等缓存里的 reply（只重写关联字段，不改结果）。
func (s *Server) sendCached(c *conn, req Frame, cached Frame, start time.Time) {
	cached.ID = NewID()
	cached.Work = req.Work
	cached.ReplyTo = req.ID
	cached.To = req.From
	code := StatusOK
	if cached.Status == StatusError {
		code = StatusError
		if cached.Error != nil && cached.Error.Code != "" {
			code = cached.Error.Code
		}
	}
	if code != StatusOK {
		s.countError(code)
	}
	s.observeResponseBytes(req.Method, len(cached.Body))
	_ = c.send(cached)
	s.metrics.Counter("sump_requests_total", "Total requests", map[string]string{"method": s.methodLabel(req.Method), "code": code}, 1)
	s.metrics.Observe("sump_request_duration_seconds", "Request latency", "s", map[string]string{"method": s.methodLabel(req.Method)}, time.Since(start).Seconds())
}

func codeOf(err error) string {
	if e, ok := err.(*Error); ok && e.Code != "" {
		return e.Code
	}
	// spec §8：调用方取消是 cancelled，不是 internal；handler 自己返回 ctx 超时同理。
	switch {
	case errors.Is(err, context.Canceled):
		return CodeCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return CodeDeadlineExceeded
	}
	return CodeInternal
}

func retryableOf(err error) bool {
	if e, ok := err.(*Error); ok {
		return e.Retryable
	}
	return RetryableByCode(codeOf(err))
}
func detailsOf(err error) map[string]any {
	if e, ok := err.(*Error); ok {
		return e.Details
	}
	return nil
}

type conn struct {
	ws           *websocket.Conn
	inflight     atomic.Int64
	writeMu      sync.Mutex // 只串行化写入。关闭连接必须能打断阻塞的写入。
	writeTimeout time.Duration
	closed       atomic.Bool
	done         chan struct{}
	mu           sync.Mutex
	helloDone    bool
	// peer 是本连接的连接身份：hello 认证通过后由服务端填入，未经认证为空串。
	// 它只在这里存一份真值：Call 上的只是构造时的拷贝，处理器改自己的拷贝也改不了它。
	peer    string
	streams map[streamKey]*outStream
}

type streamKey struct {
	work, replyTo, id string
}

type outStream struct {
	bytes   int64
	lastSeq int64
	cancel  context.CancelFunc
}

// trackStream 执行服务端发送侧的流契约：seq 从 1 递增、并发流不超上限、
// 单流累计字节不超上限。终态由 finishLocked 统一释放。
func (c *conn) trackStream(f Frame, call *Call, maxStreams int, maxBuffer int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return ErrConnClosed
	}
	if err := call.inactive(); err != nil {
		return err
	}
	if c.streams == nil {
		c.streams = map[streamKey]*outStream{}
	}
	key := streamKey{f.Work, f.ReplyTo, f.Stream.ID}
	seq := f.Stream.Seq
	st := c.streams[key]
	if st == nil {
		if seq != 1 {
			return ErrCode(CodeInvalidArgument, "stream.seq 必须从 1 开始", false, nil)
		}
		if maxStreams > 0 && len(c.streams) >= maxStreams {
			return ErrCode(CodeResourceExhausted, "同时打开的流超过 max_stream", true, map[string]any{"max_stream": maxStreams})
		}
		st = &outStream{cancel: call.cancel}
	} else if seq != st.lastSeq+1 {
		return ErrCode(CodeInvalidArgument, "stream.seq 必须逐 1 递增", false, map[string]any{"last_seq": st.lastSeq, "seq": seq})
	}
	// 拒绝的分块不推进序号，也不应释放先前已交付分块占用的名额。
	size := int64(len(f.Body))
	if maxBuffer > 0 && size > maxBuffer-st.bytes {
		return ErrCode(CodeResourceExhausted, "流超过 max_stream_buffer", true, map[string]any{"max_stream_buffer": maxBuffer})
	}
	st.lastSeq = seq
	st.bytes += size
	c.streams[key] = st
	return nil
}

// cancel 只指明工作和流编号。同一工作有多个同名流时无法唯一定位。
func (c *conn) cancelStream(work, streamID string) (int, *Error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var match streamKey
	for key := range c.streams {
		if key.work == work && key.id == streamID {
			if match.replyTo != "" {
				return 0, ErrCode(CodeConflict, "该工作有多条同名流，无法确定取消目标", false, nil)
			}
			match = key
		}
	}
	if match.replyTo == "" {
		return 0, nil
	}
	// 一次调用的多个流共享一个上下文和终态。持锁摘除，避免旧处理函数
	// 在取消后用 seq=1 重新登记。不要在连接锁内获取 Call.mu。
	if cancel := c.streams[match].cancel; cancel != nil {
		cancel()
	}
	c.finishStreamsLocked(work, match.replyTo)
	return 1, nil
}

func (c *conn) finishStreamsLocked(work, replyTo string) {
	for key := range c.streams {
		if key.work == work && key.replyTo == replyTo {
			delete(c.streams, key)
		}
	}
}

func (c *conn) send(f Frame) error {
	if err := f.Validate(); err != nil {
		_ = c.Close()
		return err
	}
	data, err := Marshal(f)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return ErrConnClosed
	}
	if err := c.ws.SetWriteDeadline(time.Now().Add(c.writeTimeout)); err != nil {
		_ = c.Close()
		return err
	}
	if err := c.ws.WriteMessage(websocket.BinaryMessage, data); err != nil {
		_ = c.Close()
		return err
	}
	return nil
}

func (c *conn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	if c.done != nil {
		close(c.done)
	}
	// 只通知已经开始输出的流。普通业务调用可能已经产生副作用，
	// 仍按原有的处理期限完成。closed 阻止新流加入摘下的登记表。
	c.mu.Lock()
	streams := c.streams
	c.streams = nil
	c.mu.Unlock()
	for _, st := range streams {
		if st.cancel != nil {
			st.cancel()
		}
	}
	return c.ws.Close()
}

// markHello 记录本连接已经完成 §5.1 握手。
func (c *conn) markHello(peer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return
	}
	c.peer = peer
	c.helloDone = true
}

func (c *conn) helloOK() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.helloDone
}

// peerID 返回本连接的连接身份；未经认证时为空串。
func (c *conn) peerID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peer
}

// Call 是一次入站调用。
type Call struct {
	Frame  Frame
	srv    *Server
	conn   *conn
	ctx    context.Context // 仅 call 场景有值；event 没有回执，不参与 deadline 判定
	cancel context.CancelFunc
	// peer 是本次调用所在连接的连接身份（构造时由服务端从 conn 拷入；未经认证为空串）。
	peer string

	mu        sync.Mutex
	replied   bool
	streaming bool
	lastError *Error
	entry     *idemEntry
}

func (c *Call) inactive() error {
	if c.ctx == nil {
		return nil
	}
	switch c.ctx.Err() {
	case context.Canceled:
		return ErrCode(CodeCancelled, "调用已取消", false, nil)
	case context.DeadlineExceeded:
		return ErrCode(CodeDeadlineExceeded, "调用已超过 action timeout", true, nil)
	}
	return nil
}

// Replied 是否已经回应。
func (c *Call) Replied() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.replied
}

// 与取消在同一把连接锁下决定流的终态。编码可能耗时，发布前须复查。
func (c *Call) finishLocked(result *Error, force bool) error {
	if c.replied {
		return ErrCode(CodeConflict, "call already replied", false, nil)
	}
	if c.streaming {
		c.conn.mu.Lock()
		defer c.conn.mu.Unlock()
	}
	if !force {
		if err := c.inactive(); err != nil {
			return err
		}
	}
	c.replied, c.lastError = true, result
	if c.streaming {
		c.conn.finishStreamsLocked(c.Frame.Work, c.Frame.ID)
	}
	return nil
}

// Reply 发送成功响应。
func (c *Call) Reply(body any) error {
	return c.reply(body, nil)
}

func (c *Call) reply(body any, helloPeer *string) error {
	if err := c.inactive(); err != nil {
		return err
	}
	f, err := NewReply(c.Frame, c.srv.card.Actor, body)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if err := c.finishLocked(nil, false); err != nil {
		c.mu.Unlock()
		return err
	}
	// 只有赢得终态的握手才能确认连接身份，迟到的认证结果无效。
	if helloPeer != nil && c.conn != nil {
		c.conn.markHello(*helloPeer)
	}
	// 超时清理也会释放在途登记，因此公布结果须先于解锁。
	if c.entry != nil && !c.streaming {
		c.srv.idem.finish(c.entry, f)
	}
	c.mu.Unlock()
	c.srv.observeResponseBytes(c.Frame.Method, len(f.Body))
	return c.conn.send(f)
}

// ReplyError 发送失败响应。deadline 后的 handler 错误也属于 late result。
func (c *Call) ReplyError(code, msg string, retryable bool, details map[string]any) error {
	return c.replyError(code, msg, retryable, details, false)
}

// replyErrorNow 允许服务器在上下文结束后发送取消或超时终态。
func (c *Call) replyErrorNow(code, msg string, retryable bool, details map[string]any) error {
	return c.replyError(code, msg, retryable, details, true)
}

// 在持锁和提交终态前复制错误。RawMessage 固定嵌套值的线格式，首发和
// 幂等重放都不再调用业务编码器。编码失败时仍有可发送的错误终态。
func snapshotError(e Error) (Error, error) {
	if len(e.Details) == 0 {
		e.Details = nil
		return e, nil
	}
	frozen := make(map[string]any, len(e.Details))
	for k, v := range e.Details {
		raw, err := msgpack.Marshal(v)
		if err != nil {
			return Error{Code: CodeInternal, Message: "错误详情编码失败", Retryable: RetryableByCode(CodeInternal)}, err
		}
		frozen[k] = msgpack.RawMessage(raw)
	}
	e.Details = frozen
	return e, nil
}

func (c *Call) replyError(code, msg string, retryable bool, details map[string]any, force bool) error {
	if !force {
		if err := c.inactive(); err != nil {
			return err
		}
	}
	result, encodeErr := snapshotError(Error{Code: code, Message: msg, Retryable: retryable, Details: details})
	f := NewErrorReply(c.Frame, c.srv.card.Actor, result.Code, result.Message, result.Retryable, result.Details)
	c.mu.Lock()
	if err := c.finishLocked(f.Error, force); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.entry != nil && !c.streaming {
		c.srv.idem.finish(c.entry, f)
	}
	c.mu.Unlock()
	c.srv.countError(result.Code)
	c.srv.observeResponseBytes(c.Frame.Method, len(f.Body))
	if err := c.conn.send(f); err != nil {
		return err
	}
	return encodeErr
}

// EventSender 供长期订阅使用。只持有连接和事件路由，不保留注册请求正文。
type EventSender struct {
	conn     *conn
	work     string
	from, to Ref
}

// EventSender 返回当前调用的事件发送端。回复调用后仍然有效，直到连接关闭。
func (c *Call) EventSender() *EventSender {
	if !c.HasLiveConn() {
		return nil
	}
	return &EventSender{conn: c.conn, work: c.Frame.Work, from: c.srv.card.Actor, to: c.Frame.From}
}

// SendEvent 向调用方发事件。事件不受原调用的 action timeout 约束。
func (c *Call) SendEvent(method string, body any) error {
	return c.EventSender().SendEvent(method, body)
}

// SendEvent 在订阅连接上按原调用的路由发送事件。
func (s *EventSender) SendEvent(method string, body any) error {
	if s == nil || s.conn == nil {
		return ErrConnClosed
	}
	f, err := NewEvent(s.work, s.from, s.to, method, body)
	if err != nil {
		return err
	}
	return s.conn.send(f)
}

// Close 关闭承载订阅的连接。
func (s *EventSender) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.Close()
}

// ConnectionDone 在底层连接关闭时关闭。同一连接上的调用共享这个信号。
// 它只区分本地连接的生命周期，服务身份仍由 Call.Peer 给出。
func (s *EventSender) ConnectionDone() <-chan struct{} {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.done
}

// SendStream 发送流式块；end=true 表示终态。
func (c *Call) SendStream(streamID string, seq int64, end bool, body any, status string) error {
	if err := c.inactive(); err != nil {
		return err
	}
	f, err := NewStreamFrame(c.Frame, c.srv.card.Actor, streamID, seq, end, body, status)
	if err != nil {
		return err
	}
	return c.sendStreamFrame(f)
}

// SendStreamError 发送错误终态的流式块。
func (c *Call) SendStreamError(streamID string, seq int64, e *Error) error {
	if err := c.inactive(); err != nil {
		return err
	}
	f, err := NewErrorStreamFrame(c.Frame, c.srv.card.Actor, streamID, seq, e)
	if err != nil {
		return err
	}
	result, encodeErr := snapshotError(*f.Error)
	f.Error = &result
	if err := c.sendStreamFrame(f); err != nil {
		return err
	}
	return encodeErr
}

func (c *Call) sendStreamFrame(f Frame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.replied {
		return ErrCode(CodeConflict, "call already replied", false, nil)
	}
	if err := c.conn.trackStream(f, c, c.srv.opts.MaxStreams, c.srv.opts.MaxStreamBuffer); err != nil {
		return err
	}
	c.streaming = true
	if f.Stream.End {
		if err := c.finishLocked(f.Error, false); err != nil {
			return err
		}
	}
	if f.Error != nil {
		c.srv.countError(f.Error.Code)
	}
	c.srv.observeResponseBytes(c.Frame.Method, len(f.Body))
	return c.conn.send(f)
}

// Close 关闭底层连接（设置中心等长连接管理用）。
func (c *Call) Close() error { return c.conn.Close() }

// WorkID 返回 work id。
func (c *Call) WorkID() string { return c.Frame.Work }

// Peer 返回本次调用所在连接的连接身份：hello 认证通过后 = verifier 返回的名字，
// 未经认证的连接为空串。
//
// 只读：这里是访问器而不是公开字段，处理器没有写入口——身份的真值在 conn 上，
// 处理器改不了，也就伪造不了「我是谁」。
func (c *Call) Peer() string { return c.peer }

// HasLiveConn 报告这次调用是否绑定在服务端的真实入站连接上。
// 它只说明调用来自真实连接，不是认证结论：off 连接同样为真，认证身份以 Peer 的验签结果为准。
func (c *Call) HasLiveConn() bool { return c != nil && c.conn != nil }

// HelloRequest 是 hello 载荷。
//
// Auth 是连接认证（可选）：未设置时线上不出现 auth 键，旧服务端照旧互通；
// 设置在 HelloAuth 里。hello 是 body 不是帧头，这里的加法不改变帧格式。
type HelloRequest struct {
	Protocol     string     `msgpack:"protocol" json:"protocol"`
	Actor        Ref        `msgpack:"actor" json:"actor"`
	Capabilities []string   `msgpack:"capabilities,omitempty" json:"capabilities,omitempty"`
	Auth         *HelloAuth `msgpack:"auth,omitempty" json:"auth,omitempty"`
}

type HelloResponse struct {
	Card Card `msgpack:"card" json:"card"`
}

type HealthCheck struct {
	Name      string `msgpack:"name" json:"name"`
	Status    string `msgpack:"status" json:"status"`
	LatencyMS int64  `msgpack:"latency_ms" json:"latency_ms"`
}

type HealthResponse struct {
	Status   string        `msgpack:"status" json:"status"`
	Version  string        `msgpack:"version" json:"version"`
	UptimeMS int64         `msgpack:"uptime_ms" json:"uptime_ms"`
	Checks   []HealthCheck `msgpack:"checks,omitempty" json:"checks,omitempty"`
}

type MetricsResponse struct {
	Service   string   `msgpack:"service" json:"service"`
	Version   string   `msgpack:"version" json:"version"`
	Timestamp string   `msgpack:"timestamp" json:"timestamp"`
	Metrics   []Metric `msgpack:"metrics" json:"metrics"`
}

func (s *Server) handleHello(_ context.Context, c *Call) error {
	if c.conn != nil && c.conn.helloOK() {
		return ErrCode(CodeInvalidArgument, "连接已完成握手，请使用新连接重新认证", false, nil)
	}
	var req HelloRequest
	if err := c.Frame.DecodeBody(&req); err != nil {
		return ErrCode(CodeInvalidArgument, "hello body 无效: "+err.Error(), false, nil)
	}
	if req.Protocol != "" && req.Protocol != ProtocolVersion {
		return ErrCode(CodeInvalidArgument, "protocol 不匹配: "+req.Protocol, false, nil)
	}
	var peer string
	// 连接认证（可选）：只在服务端配了 verifier 时生效，未配置时行为与旧实现完全一致。
	if s.opts.HelloAuth != nil || s.opts.HelloAuthReason != nil {
		var err error
		peer, err = s.authenticateHello(req)
		if err != nil {
			// 先回执再关闭连接：反过来回执写不出去，调用方只看到连接断了，看不出为什么。
			// 回 permission_denied 是「你这条连接没拿到身份」；不回成功卡，也不把它当握手完成。
			// 文案取自 authenticateHello 返回的错误（默认笼统，verifier 可以给更准确的理由）。
			var details map[string]any
			if reason, _ := detailsOf(err)["reason"].(string); reason != "" {
				details = map[string]any{"reason": reason}
			}
			if sendErr := c.ReplyError(codeOf(err), err.Error(), false, details); sendErr == nil && c.conn != nil {
				_ = c.conn.Close()
			}
			return nil // 已经回过错误回执，不能再让 runCall 补一帧
		}
	}
	return c.reply(HelloResponse{Card: s.card}, &peer)
}

func (s *Server) handleHealth(ctx context.Context, c *Call) error {
	checks, status := s.healthChecks(ctx)
	return c.Reply(HealthResponse{Status: status, Version: s.card.Version, UptimeMS: time.Since(s.started).Milliseconds(), Checks: checks})
}

func (s *Server) handleMetrics(ctx context.Context, c *Call) error {
	metrics := s.metrics.Snapshot()
	if s.opts.MetricsExtra != nil {
		metrics = append(metrics, s.opts.MetricsExtra(ctx)...)
	}
	return c.Reply(MetricsResponse{
		Service: s.card.Name, Version: s.card.Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339), Metrics: metrics,
	})
}
