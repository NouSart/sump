package server

// reasoner 侧 A2A 最小闭环（spec §6.8）：agent 消息带目标 work 时经 session 队列入队
// 并 wake{kind:message} 唤醒目标 work；领取进上下文由 session 的 step_open
// （ClaimA2AForStep）完成——跨 work 消息不丢、也不假成功。

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
)

// a2aHooks 是同包测试注入点（生产为 nil）。
// M2 S2-3：claim/ack 注入点已随 claimA2AMessages 删除——A2A 领取移交 session 的
// step_open（ClaimA2AForStep），reasoner 不再在开任务时自行领取。
type a2aHooks struct {
	post func(ctx context.Context, work, text, trace string) (int64, error)
}

// postA2AMessage 把 agent 消息入队到目标 work，返回正文落库的 messages.id（body_ref）。
// body_ref 可作为 wake{kind:message} 的 trigger.item（会话服务把 A2A 正文行的 work_id
// 记为目标 work，见 session/store/a2a.go）；0 表示拿不到（测试注入或回执无该字段）。
//
// token 是调用方（发消息的 agent / 入口）的令牌原文，原样放在帧头 cap 上：这是替调用方
// 往会话里写的一条消息，与 work_open / store 同一口径（第四步 D3-2 收口）；空串不带。
// 随后的 wake 是 reasoner 自己的账本动作，不带令牌。
func (s *Server) postA2AMessage(ctx context.Context, work, text, trace, token string) (int64, error) {
	if work == "" {
		return 0, fmt.Errorf("A2A 消息缺少目标 work")
	}
	if s.a2a != nil && s.a2a.post != nil {
		return s.a2a.post(ctx, work, text, trace)
	}
	raw, err := s.CallWithHeader(ctx, s.sessionName(), "message_post", map[string]any{
		"work":   work,
		"to":     map[string]any{"kind": "agent", "id": s.cfg.Name},
		"method": "message",
		"body":   text,
	}, trace, service.CallHeader{Cap: token})
	if err != nil {
		return 0, fmt.Errorf("A2A 入队失败（不假装已送达）: %w", err)
	}
	var res struct {
		Message struct {
			BodyRef int64 `msgpack:"body_ref"`
		} `msgpack:"message"`
	}
	if err := protocol.DecodeRaw(raw, &res); err != nil {
		return 0, nil // 入队已成功；拿不到 body_ref 只影响唤醒提示，不假装失败
	}
	return res.Message.BodyRef, nil
}

// wakeA2A 入队后唤醒目标 work（M2 S2-2：原来只在开任务时领取、从不唤醒）。
// 经会话服务 wake{kind:message} 持久化触发并通知目标 agent；best-effort——入队已成功，
// 唤醒失败只记日志（会话服务对账会兜底推进闲置 work），不假装入队失败。
func (s *Server) wakeA2A(ctx context.Context, work string, bodyRef int64) {
	if bodyRef <= 0 {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := s.Call(cctx, s.sessionName(), "wake", protocol.WakePayload{
		Work:    work,
		Trigger: protocol.Trigger{Kind: "message", Item: strconv.FormatInt(bodyRef, 10)},
	}, work); err != nil {
		s.logger.Printf("A2A 唤醒失败（消息已入队，对账兜底）: work=%s: %v", work, err)
	}
}
