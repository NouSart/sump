package service

// SPv2.1 服务端与出站调用：服务卡由已注册的原生 method 生成，
// 入站/出站都只走 /spv2。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// defaultIdempotencyTTL 是骨架幂等重放缓存的保留时长（Config.IdempotencyTTL 可覆盖）。
// 重放门控在 SPv2 服务端（src/spv2/server.go runCall）：只有名片上声明 idempotent:true、
// 且帧带 idempotency_key 的 call 才命中，命中回原回执、处理器不再执行。
const defaultIdempotencyTTL = time.Hour

func genericSchema() map[string]any {
	return map[string]any{"type": "object"}
}

// buildSPv2 根据已注册的原生 method 与服务声明生成 SPv2 服务端。
func (s *Service) buildSPv2() error {
	// configure 是骨架保留的设置下发方法；原生 /spv2 直接解 body。
	if _, ok := s.native["configure"]; !ok {
		s.orderedSettings = s.cfg.AuthMode == AuthModeStrict
		s.native["configure"] = NativeMethod{
			Method: spv2.Method{
				Name: "configure", Shape: spv2.ShapeCall, Version: 1,
				Input: configureSchema(), Output: configureResultSchema(),
				Description: "应用设置中心下发的单个设置项",
			},
			Handler: s.nativeConfigure,
		}
	}
	nativeNames := make([]string, 0, len(s.native))
	for name := range s.native {
		nativeNames = append(nativeNames, name)
	}
	sort.Strings(nativeNames)
	methods := make([]spv2.Method, 0, len(nativeNames)+3)
	seen := map[string]bool{}
	for _, name := range nativeNames {
		m := s.native[name].Method
		if m.TimeoutMS == 0 {
			m.TimeoutMS = s.cfg.ActionTimeout.Milliseconds()
		}
		methods = append(methods, m)
		seen[name] = true
	}
	for _, name := range []string{"hello", "health", "metrics"} {
		if seen[name] {
			continue
		}
		methods = append(methods, spv2.Method{
			Name: name, Shape: spv2.ShapeCall, Version: 1,
			TimeoutMS: s.cfg.ActionTimeout.Milliseconds(),
			Input:     genericSchema(), Output: genericSchema(),
		})
	}
	// 启动前预检：与设置中心 register 时同一套口径（单 method ≤16KiB、整卡 ≤256KiB）。
	// 超限直接启动失败并指明是哪个 method 超了多少，不能等到注册时才被中心拒绝。
	if err := protocol.ValidateMethodsSize(methods); err != nil {
		return fmt.Errorf("服务卡 methods 超出注册上限: %w", err)
	}
	s.mu.Lock()
	s.methods = methods
	s.mu.Unlock()
	maxBody := s.maxMessageBytes()
	card := spv2.Card{
		Protocol:      spv2.ProtocolVersion,
		Name:          s.cfg.Name,
		Actor:         spv2.ServiceRef(s.cfg.Name),
		Version:       "spv2-native/0.1",
		Description:   s.cfg.Description,
		Capabilities:  []string{"msgpack", "json"},
		Methods:       methods,
		Limits:        spv2.Limits{MaxBody: maxBody},
		Observability: spv2.Observability{Health: true, Metrics: true, Format: "spv2.metrics.v1"},
	}
	// 骨架的日志必须接到 SPv2 服务端：丢弃帧与处理方 panic 要落在这个服务自己的日志里，
	// 而不是默认的 process stderr（见 src/spv2/server.go 的 countDropped / countPanic）。
	// 依赖探针：center 由骨架保证，其余由服务在 Start 前 AddHealthCheck 注入。
	s.mu.Lock()
	extraChecks := append([]spv2.HealthChecker(nil), s.healthChecks...)
	s.mu.Unlock()
	checks := append([]spv2.HealthChecker{s.centerHealthCheck}, extraChecks...)
	opts := []spv2.ServerOption{
		spv2.WithMaxMessageBytes(maxBody),
		spv2.WithLogger(s.logger),
		spv2.WithHealthChecks(checks...),
		// 幂等重放由骨架统一启用：声明了 idempotent:true 的 method 自动受益，
		// 服务不再各自维护一份重放缓存。容量不另设上限（条目按 TTL 过期）。
		spv2.WithIdempotency(spv2.NewIdempotencyCache(s.cfg.IdempotencyTTL)),
	}
	if s.cfg.MetricsExtra != nil {
		opts = append(opts, spv2.WithMetricsExtra(s.cfg.MetricsExtra))
	}
	// 入站连接认证：strict（默认）时 hello 必须验签，通过后连接身份 = 名册里该名字。
	// off（仅供本地调试，启动日志会打警告）不配置 verifier，行为与接入认证之前一致。
	if s.cfg.AuthMode == AuthModeStrict {
		opts = append(opts, spv2.WithHelloAuthReason(s.verifyHelloAuth))
	}
	srv, err := spv2.NewServer(card, opts...)
	if err != nil {
		return err
	}
	// 每个入站 method 都经同一层守卫：strict 下 from.id 必须等于连接身份，
	// 不一致时 call 回 permission_denied、event 丢弃并记日志，处理器不执行。
	for _, name := range nativeNames {
		srv.Handle(name, s.guardHandler(name, spv2.Handler(s.native[name].Handler)))
	}
	s.mu.Lock()
	s.spv2Srv = srv
	s.mu.Unlock()
	return nil
}

// dialPeer 建立一条到目标 /spv2 的新连接（连接池用）。
// 每条骨架发起的连接都装 hello 签名器：strict 对端据此认定本服务的连接身份。
func (s *Service) dialPeer(ctx context.Context, target string) (*spv2.Client, error) {
	return spv2.Dial(ctx, target,
		spv2.WithClientMaxMessageBytes(s.maxMessageBytes()),
		spv2.WithHelloAuthSigner(s.signHello),
	)
}

// callSPv2Framed 向目标发一跳：连接从池里借（同一目标地址复用），只有「帧可证明未发出」
// 的失败才自动重拨——拨号失败、hello 握手没完成；一旦握手完成，帧就可能已经送达对端，
// 之后的失败一律如实返回，绝不自动重发。名册同步的短暂等待计入原拨号次数上限。
func (s *Service) callSPv2Framed(ctx context.Context, from spv2.Ref, name string, route poolTarget, action string, raw msgpack.RawMessage, trace string, hdr CallHeader) (msgpack.RawMessage, error) {
	target := route.sub.addr
	work := trace
	if work == "" {
		work = spv2.NewID()
	}
	f, err := spv2.NewCall(work, from, spv2.ServiceRef(name), action, []byte(raw))
	if err != nil {
		return nil, err
	}
	if err := applyCallHeader(&f, hdr); err != nil {
		return nil, err
	}
	attempts := s.pool.opts.dialAttempts
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 1; ; attempt++ {
		pc, aerr := s.pool.acquire(ctx, route)
		if aerr != nil {
			// 拨号失败没有写出任何帧，可以安全重拨；等待空位超时/服务已关闭/ctx 结束则不重拨。
			if attempt < attempts && unsentFailure(aerr) {
				continue
			}
			return nil, aerr
		}
		resp, cerr := pc.client.Call(ctx, f)
		if cerr == nil {
			s.pool.release(pc)
			return msgpack.RawMessage(resp.Body), nil
		}
		if ctx.Err() != nil && errors.Is(cerr, ctx.Err()) {
			// 同一连接上可能还有其他调用在等握手。
			s.pool.release(pc)
			return nil, cerr
		}
		// 握手是否完成，决定这一帧有没有可能已经写出：
		//   握手未完成 ⇒ 业务帧从未发送 ⇒ 丢弃失败连接，再按错误原因决定能否重拨；
		//   握手已完成 ⇒ 帧可能已送达 ⇒ 如实报错，不重发。
		handshook := pc.client.Handshook()
		if !handshook {
			s.pool.discard(pc)
			if attempt == 1 && attempt < attempts && missingPeerKey(cerr) && from.ID == s.cfg.Name {
				if err := s.waitRosterHello(ctx, cerr); err != nil {
					return nil, err
				}
				continue
			}
			if attempt < attempts && unsentFailure(cerr) {
				continue
			}
			return nil, outboundFailure(target, action, false, cerr)
		}
		s.pool.release(pc)
		return nil, outboundFailure(target, action, true, cerr)
	}
}

func missingPeerKey(err error) bool {
	var e *spv2.Error
	return errors.As(err, &e) && e != nil && e.Code == spv2.CodePermissionDenied &&
		!e.Retryable && e.Details["reason"] == reasonPeerKeyNotInRoster
}

// 只对自己已登记、对端尚未收到公钥的握手退避一次。等待时不占用连接名额。
func (s *Service) waitRosterHello(ctx context.Context, denied error) error {
	pub := s.PublicKey()
	s.mu.Lock()
	life, addr := s.lifeCtx, s.selfURL
	self := s.roster[s.cfg.Name]
	s.mu.Unlock()
	if life == nil || addr == "" || pub == "" || self.Pubkey != pub || self.Addr != addr {
		return denied
	}
	timer := time.NewTimer(25 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-life.Done():
		return spv2.ErrCode(spv2.CodeUnavailable, "服务已关闭，握手未重拨", false, nil)
	case <-timer.C:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	self = s.roster[s.cfg.Name]
	if s.closed || s.lifeCtx != life || self.Pubkey != pub || self.Addr != addr {
		return denied
	}
	return ctx.Err()
}

// unsentFailure 判断一次失败是否可以安全重试：错误必须来自"帧未写出"的那一段
// （拨号/握手），且不是调用方 ctx 结束或资源上限这类重试也没用的情况。
func unsentFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var coded *spv2.Error
	if !errors.As(err, &coded) {
		return true
	}
	if coded == nil || !coded.Retryable || !spv2.RetryableByCode(coded.Code) {
		return false
	}
	return coded.Code != spv2.CodeResourceExhausted && coded.Code != spv2.CodeDeadlineExceeded && coded.Code != spv2.CodeCancelled
}

// outboundFailure 把一跳失败的返回语义收敛到 spec §8：
// 对端回的 error reply（*spv2.Error）是业务结论，原样上抛；调用方自己的 ctx 结束也原样上抛；
// 其余（连接断开、连接关闭、写失败）说明这一跳的送达状态不可知，报 unavailable 且 retryable=true
// ——但骨架自己不会再发一次（重发可能让对端重复执行）。
func outboundFailure(target, action string, maybeDelivered bool, err error) error {
	var coded *spv2.Error
	if errors.As(err, &coded) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	fate := "帧已写出但未得到确认"
	if !maybeDelivered {
		fate = "连接在握手阶段失败"
	}
	e := spv2.ErrCode(spv2.CodeUnavailable,
		fmt.Sprintf("调用 %s(%s) 失败（%s）: %v", target, action, fate, err), true, nil)
	// 双包一层：errors.As 仍取得到上面这个 *spv2.Error（码与 retryable 可查），
	// errors.Is 仍认得底层原因（如 spv2.ErrConnClosed）——两者都是调用方可能依赖的事实。
	return fmt.Errorf("%w: %w", e, err)
}

func (s *Service) maxMessageBytes() int64 {
	if s.cfg.MaxMessageBytes > 0 {
		return s.cfg.MaxMessageBytes
	}
	return 1 << 20
}

func spv2Addr(addr string) string {
	if strings.HasSuffix(addr, "/spv2") {
		return addr
	}
	return strings.TrimSuffix(addr, "/") + "/spv2"
}
