package server

// 用户停手（user_hold）：入口服务把"用户在界面上暂停/停止了任务"这件事立刻告诉推理侧。
//
// 三档语义（见 batch/README.md 的「停手三级」）：
//   - primary  ：全部操作且碰到非常驻任务 → 停手，只等用户下一条消息；
//   - secondary：单个/部分操作且碰到非常驻任务 → 停手，用户不说话时等其他非常驻任务
//     全部结束后兜底唤醒；
//   - none     ：只碰到常驻任务 → 不停手，附注随下一次汇报带出去。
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
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

// maxPendingNotes 是随消息一起送出的附注上限（超出保留最新的）。
const maxPendingNotes = 20

// holdState 是一个会话的停手状态。
type holdState struct {
	level  string          // none | secondary | primary
	paused map[string]bool // 被用户暂停/停止的异步句柄（不再算"可执行"）
	notes  []string        // 攒着等下一次投递的附注
}

// holdFor 返回某会话的停手状态（懒创建）。
func (s *Server) holdFor(cid string) *holdState {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	h, ok := s.holds[cid]
	if !ok {
		h = &holdState{level: protocol.UserHoldNone, paused: map[string]bool{}}
		s.holds[cid] = h
	}
	return h
}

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

// hasExecutableAsync 判断某会话还有没有"可执行"的异步任务（非暂停、非常驻）。
func (s *Server) hasExecutableAsync(cid string) bool {
	h := s.holdFor(cid)
	s.holdMu.Lock()
	paused := make(map[string]bool, len(h.paused))
	for k, v := range h.paused {
		paused[k] = v
	}
	s.holdMu.Unlock()

	s.asyncMu.Lock()
	defer s.asyncMu.Unlock()
	for key, j := range s.asyncJobs {
		if j.cid != cid || paused[key.item] {
			continue
		}
		if j.kind == protocol.BatchKindResident {
			continue // 常驻任务不算可执行：等它等于永远等不到
		}
		return true
	}
	// Before its receipt arrives, a dispatched call has an unknown kind/item_id.
	// Do not release secondary hold while that call could still be executable.
	for j := range s.asyncPending {
		if j.cid == cid {
			return true
		}
	}
	return false
}

// heldFor 判断某会话当前是否处于停手状态（停手期间不派发新工具、不开新轮次）。
func (s *Server) heldFor(cid string) bool {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	h := s.holds[cid]
	return h != nil && h.level != protocol.UserHoldNone && h.level != ""
}

// takeNotes 取走某会话攒着的附注（取走即清空）。
func (s *Server) takeNotes(cid string) []string {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	h := s.holds[cid]
	if h == nil || len(h.notes) == 0 {
		return nil
	}
	out := h.notes
	h.notes = nil
	return out
}

// releaseHold 解除停手并把附注作为一次唤醒送出去（次级兜底用）。
func (s *Server) releaseHold(cid, why string) {
	s.holdMu.Lock()
	h := s.holds[cid]
	// A newer primary hold must not be undone by a late secondary completion.
	if h == nil || h.level == protocol.UserHoldPrimary {
		s.holdMu.Unlock()
		return
	}
	h.level = protocol.UserHoldNone
	notes := h.notes
	h.notes = nil
	s.holdMu.Unlock()
	if len(notes) > 0 {
		s.wakeWithNotes(cid, why, notes)
	} else if st := s.boardGet(cid); st != nil {
		// Final output can already be queued even when the control event has no notes.
		s.boardKick(st)
	}
}

// clearHold 用户下一条消息到达时解除停手（附注由消息本身带走）。
func (s *Server) clearHold(cid string) {
	s.holdMu.Lock()
	if h := s.holds[cid]; h != nil {
		h.level = protocol.UserHoldNone
		h.paused = map[string]bool{}
	}
	s.holdMu.Unlock()
}

// noteAsyncDone 每个异步任务终结时调用：次级停手的兜底在这里触发。
func (s *Server) noteAsyncDone(cid string) {
	if !s.secondaryHeld(cid) {
		return
	}
	if s.hasExecutableAsync(cid) {
		return
	}
	s.releaseHold(cid, "其他非常驻任务已全部结束")
}

// secondaryHeld 判断是否处于次级停手。
func (s *Server) secondaryHeld(cid string) bool {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	h := s.holds[cid]
	return h != nil && h.level == protocol.UserHoldSecondary
}

// renderNotes 把附注拼成前缀块（首行必须写明"这不是用户现在说的话"）。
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

// mergedNotes 合并入口服务直接带来的附注与推理侧攒着的附注。
func (s *Server) mergedNotes(cid string, fromMessage []string) []string {
	out := append([]string(nil), fromMessage...)
	out = append(out, s.takeNotes(cid)...)
	if len(out) > maxPendingNotes {
		out = out[len(out)-maxPendingNotes:]
	}
	return out
}

// wakeWithNotes 用一批附注唤醒某个会话（次级兜底的唤醒，不是用户消息）。
func (s *Server) wakeWithNotes(cid, why string, notes []string) {
	text := renderNotes(notes) + "\n（" + why + "。你现在可以决定下一步：继续、恢复、还是问用户。）"

	meta, ok := s.lastAsyncMeta(cid)
	// 与补报轮相同：检查和发布共用黑板锁，不能在间隙覆盖用户的新任务。
	s.boardMu.Lock()
	st := s.board[cid]
	if st != nil {
		st.mu.Lock()
		if !st.closed {
			st.messages = append(st.messages, llm.Message{Role: "user", Content: text})
			st.gen++
			st.mu.Unlock()
			s.boardMu.Unlock()
			s.boardKick(st)
			s.logger.Printf("会话 %s：次级兜底唤醒（%s），注入 %d 条附注", cid, why, len(notes))
			return
		}
		st.mu.Unlock()
	}
	if !ok {
		s.boardMu.Unlock()
		s.logger.Printf("会话 %s：次级兜底唤醒时找不到可用的任务元信息，附注暂存", cid)
		s.holdMu.Lock()
		if h := s.holds[cid]; h != nil {
			h.notes = append(notes, h.notes...)
		}
		s.holdMu.Unlock()
		return
	}
	st = &taskState{
		followUpOf: meta.origin,
		cid:        cid, boss: meta.boss, trace: meta.trace, taskID: meta.taskID, taskName: meta.taskName,
		pending: map[string]pendingJob{}, gen: 1,
		messages: []llm.Message{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: text},
		},
	}
	s.board[cid] = st
	s.boardMu.Unlock()
	s.boardKick(st)
	s.logger.Printf("会话 %s：次级兜底唤醒（%s，新开一轮）", cid, why)

}

// lastAsyncMeta 从该会话最近的异步受理里取交付所需的信息。
func (s *Server) lastAsyncMeta(cid string) (*asyncJob, bool) {
	s.asyncMu.Lock()
	defer s.asyncMu.Unlock()
	var best *asyncJob
	found := false
	for _, j := range s.asyncJobs {
		if j.cid != cid {
			continue
		}
		if !found || j.at.After(best.at) {
			best, found = j, true
		}
	}
	return best, found
}
