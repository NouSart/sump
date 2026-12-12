package server

// retry：入口对「上一轮失败、任务还开着」的 work 再跑一轮（M2 S2-2 账本事实版）。
// M2 S2-3 从 board.go 迁出（黑板删除后 retry 与黑板无关）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/spv2"
)

// retry 让入口对「上一轮失败、任务还开着」的 work 再跑一轮（M2 S2-2 账本事实版）。
//
// 来源校验改为账本事实：调用方必须是该 work 的入口（work_get 的 entry）或归属方（owner），
// 不再硬编码门户名。目标 work 由账本解析——载荷显式带 work 时直接用，否则经会话服务
// work_latest 按 conversation_id 解析。通过后向会话服务发 wake{kind:retry} 并返回；
// 上一轮失败原文已在 stalled 时落账，由被唤醒的单步从上下文读取，这里不读内存 lastError。
func (s *Server) retry(ctx context.Context, from string, body []byte) (any, error) {
	var p payloads.RetryPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, fmt.Errorf("retry: 载荷无效: %w", err)
	}
	cid := strings.TrimSpace(p.ConversationID)
	work := strings.TrimSpace(p.Work)
	item := ""
	if work == "" {
		if cid == "" {
			return nil, errors.New("retry: conversation_id 必填")
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		data, err := s.Call(cctx, s.sessionName(), "work_latest", map[string]any{"conversation_id": cid}, cid)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("retry: 解析会话 %s 的 work 失败: %w", cid, err)
		}
		var res struct {
			Work string `msgpack:"work"`
			Item string `msgpack:"item"`
		}
		if err := protocol.DecodeRaw(data, &res); err != nil {
			return nil, fmt.Errorf("retry: work_latest 回执无法解码: %w", err)
		}
		work, item = res.Work, res.Item
	}
	if work == "" {
		return nil, errors.New("retry: 这个会话没有可重试的 work")
	}
	// 账本事实鉴权：work_get 取 entry/owner，调用方须是其一（身份取自帧头，不信载荷自报）。
	w, err := s.retryWork(ctx, work)
	if err != nil {
		return nil, err
	}
	if from != w.Entry.ID && from != w.Owner.ID {
		return nil, &permissionError{msg: fmt.Sprintf("retry: 只有该 work 的入口（%s）或归属方（%s）可以触发重试，收到来自 %q 的请求", w.Entry.ID, w.Owner.ID, from)}
	}
	if item == "" {
		// 显式 work 未带触发条目：取该 work 最近一条消息（经 work_latest 同口径）。
		item, err = s.retryItem(ctx, work, cid)
		if err != nil {
			return nil, err
		}
	}
	if item == "" {
		return nil, errors.New("retry: 该 work 没有已落账的消息，无法构造重试触发")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := s.Call(cctx, s.sessionName(), "wake", protocol.WakePayload{
		Work: work, Trigger: protocol.Trigger{Kind: "retry", Item: item},
	}, work); err != nil {
		return nil, fmt.Errorf("retry: 唤醒失败: %w", err)
	}
	return payloads.RetryResult{Retried: true, ConversationID: cid}, nil
}

// retryWork 经 work_get 取 work 行（鉴权用 entry/owner）。
func (s *Server) retryWork(ctx context.Context, work string) (spv2.Work, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := s.Call(cctx, s.sessionName(), "work_get", map[string]any{"work": work}, work)
	if err != nil {
		return spv2.Work{}, fmt.Errorf("retry: work_get 失败: %w", err)
	}
	var res struct {
		Work spv2.Work `msgpack:"work"`
	}
	if err := protocol.DecodeRaw(data, &res); err != nil {
		return spv2.Work{}, fmt.Errorf("retry: work_get 回执无法解码: %w", err)
	}
	return res.Work, nil
}

// retryItem 取该 work 最近一条消息 id 作重试触发条目（显式 work 未带 item 时用）。
func (s *Server) retryItem(ctx context.Context, work, cid string) (string, error) {
	if cid == "" {
		return "", nil
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := s.Call(cctx, s.sessionName(), "work_latest", map[string]any{"conversation_id": cid}, cid)
	if err != nil {
		return "", fmt.Errorf("retry: 取触发条目失败: %w", err)
	}
	var res struct {
		Work string `msgpack:"work"`
		Item string `msgpack:"item"`
	}
	if err := protocol.DecodeRaw(data, &res); err != nil {
		return "", fmt.Errorf("retry: work_latest 回执无法解码: %w", err)
	}
	if res.Work != work {
		return "", nil
	}
	return res.Item, nil
}
