package server

// 用户停手（user_hold）：入口服务把"用户在界面上暂停/停止了任务"这件事告诉推理侧。
//
// M2 S2-2 起停手落到账本：对 paused_items 逐个 call_control{op:cancel}，并把 work 状态
// 推进到 cancelled；后续单步由账本状态驱动（cancelled 的 work 不再被唤醒派发）。
// M2 S2-3 删除了内存停手表（holdState / heldFor / releaseHold / 附注攒批等）——
// 停手不再是进程内状态，跨请求不留任何会话项。
//
// 边界：这个动作**不是模型工具**（method 上 tool=false，进名册也只给控制面看）——
// 它是入口服务用的控制面。它随 method 声明出现在名册里，是「零暗门」的预期结果。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// userHold 承接入口服务的“用户停手”（M2 S2-2 改语义为「停手落到账本」）。
//
// 保留 method（协议只增不改；下线属破坏性变更），但不再维护内存停手表：停手经会话服务
// 落到账本——对 paused_items 逐个 call_control{op:cancel}，并把 work 状态推进到 cancelled。
// 后续单步由账本状态驱动（cancelled 的 work 不再被唤醒派发）。hold=none 表示解除停手，
// 只回受理（账本侧的恢复由 work_renew / 新消息承担）。本 method 无生产调用方（门户暂停/继续
// 目前是前端本地状态），这里只保证协议侧停手可落账。
func (s *Server) userHold(ctx context.Context, body []byte) (any, error) {
	var p protocol.UserHoldPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := strings.TrimSpace(p.ConversationID)
	if cid == "" {
		return nil, errors.New("user_hold: conversation_id 必填")
	}
	level := strings.ToLower(strings.TrimSpace(p.Hold))
	switch level {
	case "", protocol.UserHoldNone:
		level = protocol.UserHoldNone
	case protocol.UserHoldSecondary, protocol.UserHoldPrimary:
	default:
		return nil, errors.New("user_hold: hold 只能是 none / secondary / primary")
	}
	if level == protocol.UserHoldNone {
		return map[string]any{"status": "accepted", "level": level}, nil
	}

	// 解析目标 work（按会话经 work_latest）。
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	data, err := s.Call(cctx, s.sessionName(), "work_latest", map[string]any{"conversation_id": cid}, cid)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("user_hold: 解析会话 %s 的 work 失败: %w", cid, err)
	}
	var res struct {
		Work string `msgpack:"work"`
	}
	if err := protocol.DecodeRaw(data, &res); err != nil {
		return nil, fmt.Errorf("user_hold: work_latest 回执无法解码: %w", err)
	}
	if res.Work == "" {
		return nil, errors.New("user_hold: 这个会话没有可停手的 work")
	}
	work := res.Work

	// 逐个取消被停手的调用（paused_items 是账本 call_id）；单个失败不阻断其余。
	for _, id := range p.PausedItems {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		ictx, icancel := context.WithTimeout(ctx, 10*time.Second)
		_, cerr := s.Call(ictx, s.sessionName(), "call_control", protocol.CallControlPayload{
			ID: id, ControlID: spv2.NewID(), Op: protocol.OwnerOpCancel,
		}, work)
		icancel()
		if cerr != nil {
			s.logger.Printf("user_hold: 取消调用 %s 失败（继续其余）: work=%s: %v", id, work, cerr)
		}
	}
	// work 状态推进到 cancelled（停手落到账本）。
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	defer wcancel()
	if _, err := s.Call(wctx, s.sessionName(), "work_update", map[string]any{
		"work": work, "status": "cancelled",
	}, work); err != nil {
		return nil, fmt.Errorf("user_hold: work 状态更新失败: %w", err)
	}
	s.logger.Printf("会话 %s：用户停手落账 level=%s，取消调用 %d 个，work=%s cancelled", cid, level, len(p.PausedItems), work)
	return map[string]any{"status": "accepted", "level": level}, nil
}

// renderNotes 把附注拼成前缀块（首行必须写明"这不是用户现在说的话"）。
// 入口消息随带的附注在 humanMessage 里渲染一次；不再有进程内攒批。
func renderNotes(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("（系统提示：以下是你在上次回复之后、用户在界面上直接做的操作，不是用户现在说的话。\n")
	b.WriteString("这些操作都是用户主动发起的——不是失败，也不是系统异常，不要试图“修复”它们。）\n")
	for _, n := range notes {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		b.WriteString("- ")
		b.WriteString(n)
		b.WriteString("\n")
	}
	return b.String()
}
