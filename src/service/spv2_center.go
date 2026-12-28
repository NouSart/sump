package service

// SPv2.1 原生控制面客户端：register / heartbeat / roster / settings 走 /spv2。

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// enrollToken 读取注册令牌文件（-enroll 指定的路径）：
// 空路径 = 不带令牌；指定了但读不到或内容为空 → 返回错误（不静默降级成"无令牌注册"）。
func (s *Service) enrollToken() (string, error) {
	if s.cfg.EnrollFile == "" {
		return "", nil
	}
	raw, err := os.ReadFile(s.cfg.EnrollFile)
	if err != nil {
		return "", fmt.Errorf("读注册令牌文件 %s 失败: %w", s.cfg.EnrollFile, err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("注册令牌文件 %s 为空", s.cfg.EnrollFile)
	}
	return token, nil
}

// connectAndRegister 建立一条中心连接、注册并启动心跳。
func (s *Service) connectAndRegister(ctx context.Context) error {
	enrollToken, err := s.enrollToken()
	if err != nil {
		return err
	}
	target := spv2Addr(s.cfg.Center)
	events := &centerEvents{s: s, seq: s.beginCenterConnection()}
	c, err := spv2.Dial(ctx, target,
		spv2.WithClientMaxMessageBytes(s.maxMessageBytes()),
		spv2.WithOnEvent(events.receive),
		// 到设置中心也是骨架发起的连接：hello 带本服务签名（strict 中心据此绑定名字）。
		spv2.WithHelloAuthSigner(s.signHello),
	)
	if err != nil {
		return err
	}
	s.mu.Lock()
	ready := make(chan struct{})
	s.registering = ready
	defer func() {
		s.mu.Lock()
		if s.registering == ready {
			s.registering = nil
		}
		close(ready)
		s.mu.Unlock()
	}()
	methods := append([]spv2.Method(nil), s.methods...)
	s.mu.Unlock()
	reg := protocol.RegisterPayload{
		Name:         s.cfg.Name,
		Addr:         s.selfURL,
		Title:        s.cfg.Title,
		Description:  s.cfg.Description,
		Methods:      methods,
		Settings:     s.declarations(),
		SettingOrder: s.orderedSettings,
		HeartbeatMS:  s.cfg.HeartbeatInterval.Milliseconds(),
		EnrollToken:  enrollToken,
		// 公钥随注册上报：设置中心写进名册（ServiceCard.Pubkey），
		// 其它服务据此验本服务的 hello 签名。
		Pubkey: s.PublicKey(),
		// 能力标签随注册公开（第四步 D）：名册卡片是唯一来源，
		// 例如门户 / qq 声明 "portal"（可以替自己的主体签发能力令牌）。
		Capabilities: append([]string(nil), s.cfg.Capabilities...),
	}
	frame, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(s.cfg.Name), spv2.ServiceRef("settings-center"), "register", reg)
	if err != nil {
		_ = c.Close()
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	resp, err := c.Call(rctx, frame)
	cancel()
	if err != nil {
		_ = c.Close()
		return fmt.Errorf("spv2 register: %w", err)
	}
	roster, err := decodeRoster(resp)
	if err != nil {
		_ = c.Close()
		return fmt.Errorf("spv2 register: %w", err)
	}

	// 先安装注册快照，再向就绪探针发布中心连接。
	applied := events.activate(roster)
	s.mu.Lock()
	if s.closed || events.seq != s.centerSeq {
		s.mu.Unlock()
		_ = c.Close()
		return fmt.Errorf("服务已关闭或注册连接已被替换")
	}
	s.centerNative = c
	s.settingRegistration = roster.SettingRegistration
	s.settingEvents = events
	s.regs++
	regs := s.regs
	s.mu.Unlock()
	s.recordCenterConnected(regs)
	switch {
	case regs == 1 && applied:
		s.logger.Printf("%s 已接入设置中心（名册 %d 个服务, rev %d）", s.cfg.Name, len(roster.Services), roster.Revision)
	case regs == 1:
		s.logger.Printf("%s 已接入设置中心（注册回执 rev %d 比已收到的名册旧，沿用较新的快照）", s.cfg.Name, roster.Revision)
	case applied:
		s.logger.Printf("%s 已重新接入设置中心（第 %d 次注册）", s.cfg.Name, regs)
	default:
		s.logger.Printf("%s 已重新接入设置中心（第 %d 次注册；回执 rev %d 比已收到的名册旧，沿用较新的快照）", s.cfg.Name, regs, roster.Revision)
	}

	loopCtx := ctx
	s.mu.Lock()
	if s.lifeCtx != nil {
		loopCtx = s.lifeCtx
	}
	s.mu.Unlock()
	s.goBackground(func() { s.refreshSettings(loopCtx, c.Done()) })
	s.goBackground(func() { s.heartbeatLoop(loopCtx, c) })
	return nil
}

// watchCenter 监视中心连接：断开后重连并重新注册（指数退避，上限 30s）。
func (s *Service) watchCenter(ctx context.Context) {
	const maxBackoff = 30 * time.Second
	backoff := time.Second
	for {
		s.mu.Lock()
		closed := s.closed
		n := s.centerNative
		s.mu.Unlock()
		if closed || ctx.Err() != nil {
			return
		}

		if n == nil {
			if err := s.connectAndRegister(ctx); err != nil {
				if ctx.Err() != nil || s.isClosed() {
					return
				}
				s.logger.Printf("%s 重连设置中心失败: %v（%v 后重试）", s.cfg.Name, err, backoff)
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return
				}
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
				continue
			}
			backoff = time.Second
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-n.Done():
			// 连接断开：清空后快速重连（首试 1s，不做长退避）。
			// Shutdown 也会关连接；先看 closed，避免"关闭后还打一行重连日志再等 1s"。
			s.mu.Lock()
			if s.centerNative == n {
				s.centerNative = nil
				s.settingEvents, s.settingRegistration = nil, ""
			}
			closed := s.closed
			s.mu.Unlock()
			s.recordCenterDisconnected()
			if closed {
				return
			}
			s.logger.Printf("%s 与设置中心连接断开，1s 后重连", s.cfg.Name)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
		}
	}
}

// heartbeatLoop 向中心发心跳；写失败即关闭连接（触发自愈）。
// 同时每秒刷新 sump_heartbeat_age_seconds（spec §12.3 连接域指标）。
func (s *Service) heartbeatLoop(ctx context.Context, c *spv2.Client) {
	t := time.NewTicker(s.cfg.HeartbeatInterval)
	defer t.Stop()
	age := time.NewTicker(time.Second)
	defer age.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.Done():
			return
		case <-age.C:
			if m := s.spv2Metrics(); m != nil {
				m.Gauge("sump_heartbeat_age_seconds", "Seconds since last successful heartbeat", nil, time.Since(last).Seconds())
			}
		case <-t.C:
			ev, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef(s.cfg.Name), spv2.ServiceRef("settings-center"), "heartbeat",
				protocol.HeartbeatPayload{Status: "ok"})
			if err != nil {
				continue
			}
			if err := c.Send(ev); err != nil {
				return
			}
			last = time.Now()
			if m := s.spv2Metrics(); m != nil {
				m.Gauge("sump_heartbeat_age_seconds", "Seconds since last successful heartbeat", nil, 0)
			}
		}
	}
}

// spv2Metrics 返回本服务 SPv2 服务端的指标注册表（构建前为 nil）。
func (s *Service) spv2Metrics() *spv2.Registry {
	s.mu.Lock()
	srv := s.spv2Srv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Metrics()
}

func (s *Service) recordCenterConnected(regs int64) {
	m := s.spv2Metrics()
	if m == nil {
		return
	}
	m.Gauge("sump_connection_state", "Settings-center connection state (1=connected)", nil, 1)
	m.Gauge("sump_heartbeat_age_seconds", "Seconds since last successful heartbeat", nil, 0)
	delta := 0.0
	if regs > 1 {
		delta = 1
	}
	// 首次注册也建序列（0）：最小指标集契约要求名字可被发现，而不是等第一次重连。
	m.Counter("sump_reconnects_total", "Settings-center reconnects", nil, delta)
}

func (s *Service) recordCenterDisconnected() {
	if m := s.spv2Metrics(); m != nil {
		m.Gauge("sump_connection_state", "Settings-center connection state (1=connected)", nil, 0)
	}
}

// register 回执和名册广播可以交错。注册成功之前，每条连接只暂存一份完整快照。
type centerEvents struct {
	s      *Service
	seq    uint64
	mu     sync.Mutex
	ready  bool
	early  *protocol.RosterPayload
	checks map[string]uint64 // 每条注册连接每键最多一个核对任务，只跟进最新版本
}

func (e *centerEvents) activate(reply protocol.RosterPayload) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.early; r != nil && (r.Revision > reply.Revision ||
		r.Revision == reply.Revision && !coversRoster(reply, *r)) {
		e.s.applyRoster(e.seq, *r)
	}
	e.early = nil
	e.ready = true
	return e.s.applyRoster(e.seq, reply)
}

// 同版本的完整重播可以增加服务，不能抹掉已经收到的名字。
func coversRoster(next, previous protocol.RosterPayload) bool {
	names := make(map[string]bool, len(next.Services))
	for _, card := range next.Services {
		names[card.Name] = true
	}
	for _, card := range previous.Services {
		if !names[card.Name] {
			return false
		}
	}
	return true
}

func (e *centerEvents) receive(f spv2.Frame) {
	s := e.s
	if f.Type != spv2.TypeEvent || f.From.Kind != "service" || f.From.ID != "settings-center" ||
		f.To.Kind != "service" || f.To.ID != s.cfg.Name {
		return
	}
	switch f.Method {
	case "roster":
		r, err := decodeRoster(f)
		if err != nil {
			s.logger.Printf("roster 解析失败: %v", err)
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if !e.ready {
			if e.early == nil || r.Revision > e.early.Revision ||
				r.Revision == e.early.Revision && coversRoster(r, *e.early) {
				e.early = &r
			}
			return
		}
		if s.applyRoster(e.seq, r) {
			s.logger.Printf("roster 更新: %d 个服务 (rev %d)", len(r.Services), r.Revision)
		}
	case "settings":
		// 不从事件应用值。中心未获回执时，只核对所属键的执行结果。
		var event protocol.SettingsEventPayload
		if f.DecodeBody(&event) == nil && event.Service == s.cfg.Name && event.Cause != "report_setting" {
			for _, r := range event.Results {
				if r.State == protocol.SettingUnconfirmed {
					e.checkSetting(r)
				}
			}
		}
	default:
		s.logger.Printf("未知事件: %s", f.Method)
	}
}

func decodeRoster(f spv2.Frame) (protocol.RosterPayload, error) {
	var r protocol.RosterPayload
	if f.ContentType != "" && f.ContentType != spv2.ContentTypeMsgPack {
		return r, fmt.Errorf("名册应使用 MessagePack")
	}
	var wire struct {
		Services     []protocol.ServiceCard `msgpack:"services"`
		Revision     *int64                 `msgpack:"revision"`
		Registration string                 `msgpack:"setting_registration"`
	}
	if err := f.DecodeBody(&wire); err != nil {
		return r, err
	}
	if wire.Revision == nil || *wire.Revision < 0 || wire.Services == nil {
		return r, fmt.Errorf("名册缺少有效的 revision 或 services")
	}
	seen := make(map[string]bool, len(wire.Services))
	for _, card := range wire.Services {
		if card.Name == "" || card.Addr == "" || seen[card.Name] {
			return r, fmt.Errorf("名册中有重名或缺少名称、地址的服务")
		}
		seen[card.Name] = true
	}
	return protocol.RosterPayload{Services: wire.Services, Revision: *wire.Revision, SettingRegistration: wire.Registration}, nil
}
