package server

// 租约与 work 状态的生产接线（spec §6.4/§6.3）：
// - 每次真正执行远端工具前，向 session 的 lease_charge 扣一次 tool_calls；
// - 轮次边界把 work 状态推进（done/cancelled/waiting）。
// 扣不到租约就不执行工具：不做"先跑再说"的静默降级。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/service"
)

// leaseChargeHook 仅供同包测试注入（nil = 真调用）。
func (s *Server) chargeToolLease(ctx context.Context, trace, callID, claimID string) error {
	if s.leaseChargeHook != nil {
		return s.leaseChargeHook(ctx, trace)
	}
	if trace == "" || callID == "" {
		return errors.New("工具执行缺少 work 或 call_id，无法核对租约")
	}
	body := map[string]any{
		"work":  trace,
		"delta": map[string]any{"tool_calls": 1},
	}
	if claimID != "" {
		body["claim_id"] = claimID
	}
	raw, err := s.CallWithHeader(ctx, s.sessionName(), "lease_charge", body, trace, service.CallHeader{CallID: callID})
	if err != nil {
		return fmt.Errorf("工具租约扣减失败（不执行本次工具）: %w", err)
	}
	var reply struct {
		CallID string `msgpack:"call_id"`
	}
	if protocol.DecodeRaw(raw, &reply) != nil || reply.CallID != callID {
		return errMissingDispatchPermit
	}
	return nil
}

type leaseBalance struct {
	Work struct {
		ID string `msgpack:"id"`
	} `msgpack:"work"`
	Remaining struct {
		ToolCalls *int `msgpack:"tool_calls"`
	} `msgpack:"remaining"`
}

// 没有 usage 不扣 token。余额为零与缺少余额字段必须区分。
func (s *Server) chargeTokenLease(ctx context.Context, trace string, usage llm.Usage) (*int, error) {
	tokens := usage.TotalTokens
	if tokens == 0 {
		tokens = usage.PromptTokens + usage.CompletionTokens
	}
	if tokens <= 0 {
		return nil, nil
	}
	if trace == "" {
		return nil, errors.New("LLM 调用缺少 trace，无法扣 token 租约")
	}
	if s.tokenChargeHook != nil {
		return nil, s.tokenChargeHook(ctx, trace, tokens)
	}
	data, err := s.Call(ctx, s.sessionName(), "lease_charge", map[string]any{
		"work":  trace,
		"delta": map[string]any{"tokens": tokens},
	}, trace)
	if err != nil {
		return nil, fmt.Errorf("token 租约扣减失败（本轮中止）: %w", err)
	}
	var reply leaseBalance
	if protocol.DecodeRaw(data, &reply) != nil {
		return nil, nil
	}
	return reply.Remaining.ToolCalls, nil
}

// 快照只供预检。提交时由会话服务再次核对，每次实际派发前仍需扣减。
func (s *Server) toolBalance(ctx context.Context, work string, previous *int) (int, bool) {
	if previous != nil && *previous >= 0 {
		return *previous, true
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := s.Call(ctx, s.sessionName(), "work_get", map[string]any{"work": work}, work)
	var reply leaseBalance
	if err != nil || protocol.DecodeRaw(data, &reply) != nil || reply.Work.ID != work {
		return 0, false
	}
	left := reply.Remaining.ToolCalls
	if left == nil || *left < 0 {
		return 0, false
	}
	return *left, true
}

// 旧版会话服务仅返回余额，不能据此推断它已登记单次派发。
var errMissingDispatchPermit = errors.New("未取得匹配的工具派发许可，请核对会话服务版本")

// chargeBeforeTool 是"执行工具前必须先扣租约"的唯一入口；抽出来让同包测试能守住这条判断。
func (s *Server) chargeBeforeTool(ctx context.Context, trace, callID, claimID string) error {
	if err := s.chargeToolLease(ctx, trace, callID, claimID); err != nil {
		return err
	}
	return nil
}

// updateWorkStatus 在轮次边界推进 work 状态（waiting / done）；异步发出，失败会经 Fire
// 上报设置中心。模型失败→stalled 不走这里：它经带 claim_id 围栏的 step_commit(failed)
// 由 session 单事务落账（迟到失败被围栏拒绝，见 stepFail），不裸发 work_update。
func (s *Server) updateWorkStatus(trace, status string) {
	if s.workStatusHook != nil {
		s.workStatusHook(trace, status)
		return
	}
	if trace == "" {
		s.logger.Printf("work 状态推进缺少 trace（status=%s），跳过", status)
		return
	}
	s.Fire(s.sessionName(), "work_update", map[string]any{"work": trace, "status": status}, trace)
}
