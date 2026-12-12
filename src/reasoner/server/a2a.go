package server

// reasoner 侧 A2A 最小闭环（spec §6.8）：agent 消息带目标 work 时经 session 队列入队，
// 该 work 下一次开任务时 claim/ack 取回并注入上下文——跨 work 消息不丢、也不假成功。

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/spv2"
)

// a2aHooks 是同包测试注入点（生产为 nil）。
type a2aHooks struct {
	post  func(ctx context.Context, work, text, trace string) (int64, error)
	claim func(ctx context.Context, work string) (payloads.A2AClaimResult, error)
	ack   func(ctx context.Context, id string) error
}

// postA2AMessage 把 agent 消息入队到目标 work，返回正文落库的 messages.id（body_ref）。
// body_ref 可作为 wake{kind:message} 的 trigger.item（会话服务把 A2A 正文行的 work_id
// 记为目标 work，见 session/store/a2a.go）；0 表示拿不到（测试注入或回执无该字段）。
func (s *Server) postA2AMessage(ctx context.Context, work, text, trace string) (int64, error) {
	if work == "" {
		return 0, fmt.Errorf("A2A 消息缺少目标 work")
	}
	if s.a2a != nil && s.a2a.post != nil {
		return s.a2a.post(ctx, work, text, trace)
	}
	raw, err := s.Call(ctx, s.sessionName(), "message_post", map[string]any{
		"work":   work,
		"to":     map[string]any{"kind": "agent", "id": s.cfg.Name},
		"method": "message",
		"body":   text,
	}, trace)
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

// claimA2AMessages 领取目标 work 上排队给本 agent 的消息，并逐条 ack。
// 队列空（not_found）是正常终止；其它错误上抛，由调用方记录。
func (s *Server) claimA2AMessages(ctx context.Context, work string) ([]llm.Message, error) {
	if work == "" {
		return nil, nil
	}
	var out []llm.Message
	for i := 0; i < 32; i += 1 {
		var res payloads.A2AClaimResult
		if s.a2a != nil && s.a2a.claim != nil {
			r, err := s.a2a.claim(ctx, work)
			if err != nil {
				if spv2.IsCode(err, spv2.CodeNotFound) {
					break
				}
				return out, err
			}
			res = r
		} else {
			raw, err := s.Call(ctx, s.sessionName(), "message_claim", map[string]any{"work": work}, work)
			if err != nil {
				if spv2.IsCode(err, spv2.CodeNotFound) {
					break
				}
				return out, err
			}
			if err := protocol.DecodeRaw(raw, &res); err != nil {
				return out, err
			}
		}
		if res.Message.ID == "" {
			break
		}
		label := res.Message.From.Kind + ":" + res.Message.From.ID
		out = append(out, llm.Message{Role: "user", Content: "（A2A · " + label + "）" + res.Message.Body})
		if s.a2a != nil && s.a2a.ack != nil {
			if err := s.a2a.ack(ctx, res.Message.ID); err != nil {
				return out, err
			}
		} else if _, err := s.Call(ctx, s.sessionName(), "message_ack", map[string]any{"id": res.Message.ID}, work); err != nil {
			return out, err
		}
	}
	return out, nil
}
