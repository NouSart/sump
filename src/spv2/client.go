package spv2

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// ErrConnClosed 表示连接关闭。用 errors.Is 判断，写失败时错误链还包含底层原因。
var ErrConnClosed = errors.New("spv2: connection closed")

// ClientOptions 是客户端选项。
type ClientOptions struct {
	MaxMessageBytes int64
	WriteTimeout    time.Duration
	OnEvent         func(Frame)
	// Metrics 用于接收侧记账（spec §10：流 seq 缺口记 sump_stream_gap_total）。
	Metrics *Registry
	// HelloAuth 在握手发 hello 之前生成 auth（nil = 不带 auth，与旧实现一致）。
	HelloAuth HelloAuthSigner
}

// ClientOption 修改 ClientOptions。
type ClientOption func(*ClientOptions)

// WithClientMaxMessageBytes 设置接收上限。
func WithClientMaxMessageBytes(n int64) ClientOption {
	return func(o *ClientOptions) { o.MaxMessageBytes = n }
}

// WithClientWriteTimeout 设置写超时。
func WithClientWriteTimeout(d time.Duration) ClientOption {
	return func(o *ClientOptions) { o.WriteTimeout = d }
}

// WithOnEvent 接收事件和匹配 Send(call) 的响应。回调在读循环中执行，不能等待本连接的下一帧。
func WithOnEvent(fn func(Frame)) ClientOption {
	return func(o *ClientOptions) { o.OnEvent = fn }
}

// WithClientMetrics 让客户端把接收侧异常（流 seq 缺口/重复）记进指标。
func WithClientMetrics(r *Registry) ClientOption {
	return func(o *ClientOptions) { o.Metrics = r }
}

// WithHelloAuthSigner 让客户端在握手发 hello 之前用 signer 生成 auth。
//
// 服务端侧的同名选项是 WithHelloAuth（用 verifier 验签）：同一个包里不能再有第二个
// WithHelloAuth，客户端这个带 Signer 后缀，语义与参数类型都不同，不会误用。
// 未配置时 hello 不带 auth，行为与旧实现一致。
func WithHelloAuthSigner(s HelloAuthSigner) ClientOption {
	return func(o *ClientOptions) { o.HelloAuth = s }
}

// Client 是一条 SPv2.1 WS 连接。
type Client struct {
	conn         *websocket.Conn
	writing      chan struct{}
	writeTimeout time.Duration

	pendingMu sync.Mutex
	pending   map[string]*pendingReply
	streams   map[string]*incomingStream
	sent      map[string]*replyRoute // Send 不等待回执，但其编号在终态前仍被占用。
	abandoned map[string]replyRoute  // 已写出但不再等待的调用，只保留终态匹配信息。

	// §5.1：连接的第一帧必须是 hello。客户端在第一次真正收发前自动完成握手，
	// 目标取该帧的 to（调用方本来就知道要访问哪个服务）。
	hsMu      sync.Mutex
	hsDone    chan struct{}
	handshook bool
	hsErr     error
	hsReply   Frame // 随 hsDone 一次发布。保留编码后的服务卡，避免调用方共享可写的 schema。

	metrics *Registry
	onEvent func(Frame)
	// helloAuth 生成握手 hello 的 auth（nil = 不带认证）。
	helloAuth HelloAuthSigner
	closed    chan struct{}
	once      sync.Once
}

// Dial 建立连接。
func Dial(ctx context.Context, url string, opts ...ClientOption) (*Client, error) {
	o := ClientOptions{MaxMessageBytes: 4 << 20, WriteTimeout: 5 * time.Second}
	for _, opt := range opts {
		opt(&o)
	}
	d := *websocket.DefaultDialer
	d.HandshakeTimeout = 5 * time.Second
	conn, err := dialWebSocket(ctx, d, url)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// spec §8：目标不可达是 unavailable（retryable=true），不是裸网络错误。
		return nil, ErrCode(CodeUnavailable, "连接 "+url+" 失败: "+err.Error(), true, nil)
	}
	if o.MaxMessageBytes > 0 {
		conn.SetReadLimit(o.MaxMessageBytes)
	}
	c := &Client{
		conn: conn, writeTimeout: o.WriteTimeout, writing: make(chan struct{}, 1),
		pending: map[string]*pendingReply{}, streams: map[string]*incomingStream{},
		metrics: o.Metrics,
		onEvent: o.OnEvent, helloAuth: o.HelloAuth, closed: make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// Gorilla 建立 TCP 连接后用截止时间等升级响应。提前取消也要能打断这段读写。
// 只在拨号期间监听调用方的 ctx，交给连接池之后，原调用结束不能关闭共享连接。
func dialWebSocket(ctx context.Context, d websocket.Dialer, url string) (*websocket.Conn, error) {
	type dialFunc func(context.Context, string, string) (net.Conn, error)
	var stop func() bool
	watch := func(dial dialFunc) dialFunc {
		return func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(dialCtx, network, addr)
			if err == nil {
				stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
			}
			return conn, err
		}
	}
	if d.NetDialContext == nil {
		d.NetDialContext = (&net.Dialer{}).DialContext
		if legacy := d.NetDial; legacy != nil {
			d.NetDialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
				return legacy(network, addr)
			}
		}
	}
	d.NetDialContext = watch(d.NetDialContext)
	if d.NetDialTLSContext != nil {
		d.NetDialTLSContext = watch(d.NetDialTLSContext)
	}
	conn, _, err := d.DialContext(ctx, url, nil)
	if stop != nil {
		stop()
	}
	if conn != nil && ctx.Err() != nil {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	return conn, err
}

// Close 关闭连接。
func (c *Client) Close() error {
	c.once.Do(func() {
		close(c.closed)
		_ = c.conn.Close()
		c.pendingMu.Lock()
		for id := range c.streams {
			c.closeStreamLocked(id)
		}
		c.sent = nil
		c.abandoned = nil
		c.pendingMu.Unlock()
	})
	return nil
}

// Done 返回关闭信号。
func (c *Client) Done() <-chan struct{} { return c.closed }

// Handshook 报告本连接是否已完成 §5.1 首帧握手（只读）。
//
// 它存在的唯一理由是让复用连接的调用方能区分两种失败：
// 握手未完成时，业务帧**不可能**写出去过（帧只在握手成功后发送），
// 因而换一条连接重发是安全的；握手已完成时，帧可能已经送达对端，
// 再发就可能造成重复执行。hsErr 是粘住的，handshook 一旦为真不会回退。
func (c *Client) Handshook() bool {
	c.hsMu.Lock()
	defer c.hsMu.Unlock()
	return c.handshook
}

func (c *Client) writeFrame(ctx context.Context, f Frame) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := Marshal(f)
	if err != nil {
		return err
	}
	select {
	case c.writing <- struct{}{}:
		defer func() { <-c.writing }()
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return ErrConnClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.writeTimeout > 0 {
		if err := c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout)); err != nil {
			_ = c.Close()
			return err
		}
	}
	if err := c.conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		// 写入失败后 WebSocket 不再可写。先通知连接池，再把本次失败的原因交还调用方。
		_ = c.Close()
		// 关闭状态供连接池判断。保留原始错误，便于区分主动关闭、连接重置和管道断开。
		if connGone(err) {
			return fmt.Errorf("%w: %w", ErrConnClosed, err)
		}
		return err
	}
	return nil
}

// Send 没有调用方的截止时间。对端不回终态时也必须限制登记数量。
const maxPendingSends = 1024

func (c *Client) occupiedLocked(id string) bool {
	_, abandoned := c.abandoned[id]
	return abandoned || c.pending[id] != nil || c.streams[id] != nil || c.sent[id] != nil
}

// 每个等待者在写入前预留一个位置，避免同时取消时不得不提前淘汰尚无终态的编号。
// Send 单独计数，取消流的控制请求可再用一个位置。
const maxPendingReplies = 1024

func (c *Client) checkRequestLocked(f Frame) error {
	select {
	case <-c.closed:
		return ErrConnClosed
	default:
	}
	if c.occupiedLocked(f.ID) {
		return ErrCode(CodeConflict, "该请求编号仍在等待回复", false, nil)
	}
	limit := maxPendingReplies
	if f.Method == "cancel" {
		limit++
	}
	if len(c.pending)+len(c.streams)+len(c.abandoned) >= limit {
		return ErrCode(CodeResourceExhausted, "本连接未收到终态的请求已达上限", true, nil)
	}
	return nil
}

func (c *Client) abandonLocked(id string, route replyRoute) {
	select {
	case <-c.closed:
		return
	default:
	}
	if c.abandoned == nil {
		c.abandoned = make(map[string]replyRoute)
	}
	c.abandoned[id] = route
}

func (c *Client) reserveSend(id string, route *replyRoute) error {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	select {
	case <-c.closed:
		return ErrConnClosed
	default:
	}
	if c.occupiedLocked(id) {
		return ErrCode(CodeConflict, "该请求编号仍在等待回复", false, nil)
	}
	if len(c.sent) >= maxPendingSends {
		return ErrCode(CodeResourceExhausted, "未结束的 Send 调用已达上限", true, nil)
	}
	if c.sent == nil {
		c.sent = make(map[string]*replyRoute)
	}
	c.sent[id] = route
	return nil
}

// Send 发送一帧（事件/不等待回复的 call）。首帧前自动完成 §5.1 握手。
func (c *Client) Send(f Frame) error {
	if f.Type != TypeEvent && f.Type != TypeCall {
		return ErrCode(CodeInvalidArgument, "Send 只接受 event 或 call", false, nil)
	}
	ctx := context.Background()
	if err := c.prepare(ctx, &f); err != nil {
		return err
	}
	if f.Type == TypeEvent {
		return c.writeFrame(ctx, f)
	}
	route := c.routeFor(f)
	if err := c.reserveSend(f.ID, &route); err != nil {
		return err
	}
	if err := c.writeFrame(ctx, f); err != nil {
		c.pendingMu.Lock()
		if c.sent[f.ID] == &route {
			delete(c.sent, f.ID)
		}
		c.pendingMu.Unlock()
		return err
	}
	return nil
}

func (c *Client) prepare(ctx context.Context, f *Frame) error {
	f.Normalize()
	if err := f.Validate(); err != nil {
		return err
	}
	return c.ensureHandshake(ctx, f.From, f.To)
}

// Call 发送 call 并等待 reply。首帧前自动完成 §5.1 握手。
func (c *Client) Call(ctx context.Context, f Frame) (Frame, error) {
	if f.Type != TypeCall {
		return Frame{}, ErrCode(CodeInvalidArgument, "Call 只接受 call", false, nil)
	}
	if err := c.prepare(ctx, &f); err != nil {
		return Frame{}, err
	}
	return c.callRaw(ctx, f)
}

type pendingReply struct {
	replyRoute
	hello        bool
	terminalSeen bool
	ch           chan callResult
}

type callResult struct {
	frame Frame
	err   error
}

// reply_to 用来找候选调用。工作编号和收发地址也须匹配，authority 不是地址。
type replyRoute struct {
	work, peer string
	caller     Ref
}

func (c *Client) routeFor(f Frame) replyRoute {
	peer := f.To.ID
	if f.To.Kind != "service" {
		// work 和 agent 是逻辑目标，回执应来自已握手的实际服务。
		peer = c.hsReply.From.ID
	}
	return replyRoute{work: f.Work, caller: f.From, peer: peer}
}

func (r replyRoute) matches(f Frame) bool {
	if f.Work != r.work || f.To.Kind != r.caller.Kind || f.To.ID != r.caller.ID {
		return false
	}
	return f.From.Kind == "service" && f.From.ID == r.peer
}

// callRaw 是 Call 的发送/等待半段（不含握手），握手自己也用它。
func (c *Client) callRaw(ctx context.Context, f Frame) (Frame, error) {
	id := f.ID
	ch := make(chan callResult, 1)
	c.pendingMu.Lock()
	if err := c.checkRequestLocked(f); err != nil {
		c.pendingMu.Unlock()
		return Frame{}, err
	}
	p := &pendingReply{replyRoute: c.routeFor(f), hello: f.Method == "hello", ch: ch}
	c.pending[id] = p
	c.pendingMu.Unlock()
	abandoned := false
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		// 取消和终态可能同时到达。读循环在同一把锁内标记已到达的终态。
		if abandoned && !p.terminalSeen {
			c.abandonLocked(id, p.replyRoute)
		}
		c.pendingMu.Unlock()
	}()
	if err := c.writeFrame(ctx, f); err != nil {
		return Frame{}, err
	}
	select {
	case result := <-ch:
		return result.frame, result.err
	case <-ctx.Done():
		abandoned = true
		return Frame{}, ctx.Err()
	case <-c.closed:
		// 读循环可能在投递终态后紧接着读到关闭帧。
		select {
		case result := <-ch:
			return result.frame, result.err
		default:
		}
		return Frame{}, ErrConnClosed
	}
}

// CallDecode 发送 call，成功时把 body 解码到 dst。
func (c *Client) CallDecode(ctx context.Context, f Frame, dst any) error {
	resp, err := c.Call(ctx, f)
	if err != nil {
		return err
	}
	return resp.DecodeBody(dst)
}

// helloRequest 构造 hello 载荷；配了 signer 就把生成的 auth 填进去。
//
// signer 出错时返回错误、不发 hello：不能退化成「不带认证的 hello」——那会让一条配错
// 密钥的连接在要求认证的服务端变成「未认证」，错误被吞掉。空 auth 是同一类错误：配了
// signer 却没有认证载荷，说明调用方实现坏了，不能静默跳过。
func (c *Client) helloRequest(from Ref) (HelloRequest, error) {
	req := HelloRequest{
		Protocol:     ProtocolVersion,
		Actor:        from,
		Capabilities: []string{"msgpack", "json", "stream"},
	}
	if c.helloAuth == nil {
		return req, nil
	}
	auth, err := c.helloAuth(req)
	if err != nil {
		return HelloRequest{}, ErrCode(CodeInternal, "hello 认证签名失败: "+err.Error(), false, nil)
	}
	if auth == nil {
		return HelloRequest{}, ErrCode(CodeInternal, "hello 认证 signer 返回了空 auth", false, nil)
	}
	req.Auth = auth
	return req, nil
}

// ensureHandshake 在第一次收发前发一条 hello（spec §5.1），并校验服务卡。
// 目标服务名来自调用帧的 to：调用方本来就知道自己访问谁，不需要额外配置。
func (c *Client) ensureHandshake(ctx context.Context, from, to Ref) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.hsMu.Lock()
	if c.hsDone == nil {
		if to.Kind != "service" || to.ID == "" {
			c.hsMu.Unlock()
			return ErrCode(CodeInvalidArgument, "首次握手目标必须是具名服务", false, nil)
		}
		// 连接共享一次握手，任何一个等待者都可以独立取消。
		c.hsDone = make(chan struct{})
		go func() {
			err := c.handshake(from, to)
			c.hsMu.Lock()
			c.handshook, c.hsErr = err == nil, err
			close(c.hsDone)
			c.hsMu.Unlock()
		}()
	}
	done := c.hsDone
	c.hsMu.Unlock()
	select {
	case <-done:
		if c.hsErr != nil {
			return c.hsErr
		}
		if to.Kind == "service" && to.ID != c.hsReply.From.ID {
			return ErrCode(CodeInvalidArgument, "请求目标与已握手的服务不符", false, nil)
		}
		select {
		case <-c.closed:
			return ErrConnClosed
		default:
			return ctx.Err()
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		// 对端可能在发送 hello 错误后立即断开，优先保留握手给出的结论。
		select {
		case <-done:
			if c.hsErr != nil {
				return c.hsErr
			}
		default:
		}
		return ErrConnClosed
	}
}

func (c *Client) handshake(from, to Ref) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := c.helloRequest(from)
	if err != nil {
		return err
	}
	f, err := NewCall(NewID(), from, to, "hello", req)
	if err != nil {
		return err
	}
	resp, err := c.callRaw(ctx, f)
	if err != nil {
		return err
	}
	var hr HelloResponse
	if err := resp.DecodeBody(&hr); err != nil {
		return ErrCode(CodeInvalidArgument, "hello 回执不是服务卡: "+err.Error(), false, nil)
	}
	if err := hr.Card.Validate(); err != nil {
		return ErrCode(CodeInvalidArgument, "hello 服务卡无效: "+err.Error(), false, nil)
	}
	if hr.Card.Name != to.ID || hr.Card.Actor.ID != to.ID {
		return ErrCode(CodeInvalidArgument, "服务卡名称或身份与目标不符", false, nil)
	}
	c.hsReply = Frame{From: resp.From, To: resp.To, ContentType: resp.ContentType, Body: resp.Body}
	return nil
}

// Hello 返回本连接握手时的服务卡快照。需要检查实时状态时使用 health。
func (c *Client) Hello(ctx context.Context, from, to Ref) (Card, error) {
	if to.Kind != "service" || to.ID == "" {
		return Card{}, ErrCode(CodeInvalidArgument, "握手目标必须是具名服务", false, nil)
	}
	f := Frame{From: from, To: to, Type: TypeCall}
	f.normalizeOptional()
	if err := f.validateRefs(); err != nil {
		return Card{}, err
	}
	if err := c.ensureHandshake(ctx, f.From, f.To); err != nil {
		return Card{}, err
	}
	if from.ID != c.hsReply.To.ID || from.Kind != c.hsReply.To.Kind {
		return Card{}, ErrCode(CodeInvalidArgument, "调用方与本连接握手时的来源不符", false, nil)
	}
	var resp HelloResponse
	if err := c.hsReply.DecodeBody(&resp); err != nil {
		return Card{}, err
	}
	return resp.Card, nil
}

func (c *Client) readLoop() {
	defer c.Close()
	ready := false
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		f, err := Unmarshal(data)
		if err != nil {
			return
		}
		f.normalizeOptional()
		if err := f.Validate(); err != nil {
			return
		}
		switch f.Type {
		case TypeReply, TypeStream:
			handled, hello := c.routeReply(f)
			if hello && !ready {
				// 投递回执并释放 pendingMu 后再等验卡，避免丢失紧接着到达的事件。
				<-c.hsDone
				ready = c.hsErr == nil
			}
			if handled {
				continue
			}
		case TypeEvent:
		default:
			continue
		}
		if ready && c.onEvent != nil {
			c.onEvent(f)
		}
	}
}

func terminalReply(f Frame) bool {
	return f.Type == TypeReply || (f.Type == TypeStream && f.Stream != nil && f.Stream.End)
}

func (c *Client) routeReply(f Frame) (handled, hello bool) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if p := c.pending[f.ReplyTo]; p != nil {
		var result callResult
		matches := p.matches(f)
		if matches && terminalReply(f) {
			p.terminalSeen = true
		}
		if f.Type != TypeReply || !matches {
			if !p.hello {
				return true, false
			}
			result.err = ErrCode(CodeInvalidArgument, "握手回执与请求不符", false, nil)
		} else {
			result.frame = f
			if f.Error != nil {
				result.err = f.Error
			}
		}
		select {
		case p.ch <- result:
		default:
		}
		return true, p.hello
	}
	if route, ok := c.abandoned[f.ReplyTo]; ok {
		if route.matches(f) && terminalReply(f) {
			delete(c.abandoned, f.ReplyTo)
		}
		return true, false
	}
	if route := c.sent[f.ReplyTo]; route != nil {
		if !route.matches(f) {
			return true, false
		}
		if terminalReply(f) {
			delete(c.sent, f.ReplyTo)
		}
		return false, false // Send 的响应继续交给 OnEvent。
	}
	stream := c.streams[f.ReplyTo]
	if stream == nil {
		// 调用已结束或未在本连接登记。迟到、重复的回复不属于订阅事件。
		return true, false
	}
	if stream.matches(f) {
		c.receiveStreamLocked(stream, f)
	}
	return true, false
}

// HTTPToWS 把 http:// 地址转为 ws://.../spv2（测试/示例用）。
func HTTPToWS(addr string) string {
	if len(addr) >= 7 && addr[:7] == "http://" {
		return "ws://" + addr[7:] + "/spv2"
	}
	if len(addr) >= 8 && addr[:8] == "https://" {
		return "wss://" + addr[8:] + "/spv2"
	}
	return addr
}

// connGone 判断写失败是否只是"对端/本端已关闭"，而不是值得上抛的网络故障。
func connGone(err error) bool {
	if err == nil {
		return false
	}
	var closeErr *websocket.CloseError
	return errors.Is(err, websocket.ErrCloseSent) ||
		errors.As(err, &closeErr) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) ||
		connGonePlatform(err)
}
