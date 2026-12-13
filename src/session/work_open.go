package session

// work_open（R-026 P2c）：reasoner 建链前的唯一 work / task 登记入口。
//
// 旧 context 顺带做 EnsureTask + ensureContextWork；P2 切换后 context 只按 work 组装，
// 登记挪到这里，语义保持：
//   - work 归属：owner = 部署默认人，agent = 帧头 from，entry = boss（入口服务；空则 from），
//     goal = 任务名；状态 running（建链即开跑）；
//   - 给了 conversation_id / task_name 就解析或新建当前任务，并把 work 挂到它（works.task）；
//   - 幂等：同一 work 重复调用不重建；已挂到别的任务时由 LinkWorkTask 回 conflict。
//
// 授权（第四步 B4）：work 还不存在，不能走 authorizeTargetWork；任何**非匿名**身份都可以
// 登记 work（R4），但必须 agent/service 身份、且帧头 work 等于载荷 work（不能替别人的 trace
// 登记）。帧里的 authority 不参与判定；work 建好之后的读写由 authorizeTargetWork 按归属判定。

import (
	"context"
	"errors"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// workOpenMethod 是 work_open 的服务卡声明。
func workOpenMethod() spv2.Method {
	return spv2.Method{
		Name:        "work_open",
		Description: "登记 work 并解析/创建它所属的任务，返回 task_id（幂等；建链前调用）",
		Input: withDesc(objectSchema(map[string]any{
			"work":            stringSchema(),
			"conversation_id": stringSchema(),
			"task_name":       stringSchema(),
			"boss":            stringSchema(),
		}, "work"), "{work, conversation_id?, task_name?, boss?}（登记 work 并解析/创建所属任务；幂等）"),
		Output: withDesc(objectSchema(map[string]any{
			"task_id": stringSchema(),
		}, "task_id"), "{task_id}（不暴露给模型）"),
		Tool: false,
	}
}

// nativeWorkOpen 是 work_open 的原生入口。
func (s *Server) nativeWorkOpen(ctx context.Context, call *spv2.Call) error {
	out, err := s.workOpen(ctx, call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyWorkError(call, err)
	}
	return call.Reply(out)
}

// workOpen 是 work_open 的共享实现（handler 只做转发）。
func (s *Server) workOpen(ctx context.Context, body []byte, c caller) (any, error) {
	var req protocol.WorkOpenPayload
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return nil, v2Error(spv2.CodeInvalidArgument, "work_open body 无效: %v", err)
	}
	work := strings.TrimSpace(req.Work)
	if work == "" {
		return nil, v2Error(spv2.CodeInvalidArgument, "work_open: work 必填")
	}
	if c.anonymous() {
		return nil, authDenied("work_open", "调用方身份为空，拒绝登记 work")
	}
	from := c.from
	if from.Kind != "agent" && from.Kind != "service" {
		return nil, v2Error(spv2.CodePermissionDenied,
			"work_open: from.kind 必须是 agent/service")
	}
	if strings.TrimSpace(c.work) != work {
		return nil, authDenied("work_open", "帧头 work 与载荷 work 不一致")
	}

	conversation := strings.TrimSpace(req.ConversationID)
	taskName := protocol.ClampTaskName(req.TaskName)
	taskID := ""
	if conversation != "" || taskName != "" {
		if conversation == "" {
			conversation = "default"
		}
		if taskName == "" {
			taskName = "未命名任务"
		}
		// 第四步 D3-1b：把新 work 登记进别人的会话属于跨会话写入（要求 session.write）。
		// 判定在 EnsureTask / EnsureWork 之前：被拒的登记不留任务、不留 work。
		if err := s.authorizeWorkOpenConversation(ctx, conversation, c, strings.TrimSpace(req.Boss)); err != nil {
			return nil, err
		}
		task, err := s.cfg.Store.EnsureTask(conversation, taskName)
		if err != nil {
			return nil, v2Error(spv2.CodeInternal, "work_open: 任务解析失败: %v", err)
		}
		taskID = task.ID
	}

	entry := strings.TrimSpace(req.Boss)
	if entry == "" {
		entry = from.ID
	}
	if _, err := s.cfg.Store.EnsureWork(ctx, spv2.Work{
		ID:     work,
		Root:   work,
		Class:  spv2.ClassRequest,
		Owner:  spv2.HumanRef("owner"),
		Agent:  spv2.AgentRef(from.ID),
		Entry:  spv2.ServiceRef(entry),
		Goal:   taskName,
		Status: spv2.WorkRunning,
	}); err != nil {
		return nil, err
	}
	// 第四步 D3-2：把入口帧头的令牌原样存进 work。reasoner 是无状态单步，触发后续
	// 步骤的唤醒里没有令牌，只能从账本带回；没有令牌的调用不覆盖已有值（见 store）。
	if err := s.cfg.Store.SetWorkCapToken(ctx, work, c.token); err != nil {
		return nil, mapCallError(err)
	}
	if taskID != "" {
		if err := s.cfg.Store.LinkWorkTask(ctx, work, taskID); err != nil {
			return nil, mapCallError(err)
		}
	} else {
		// 没带任务信息：回既有归属（可能是空串）。work 刚 Ensure 过，这里只可能是读库错误。
		existing, err := s.cfg.Store.TaskIDOfWork(ctx, work)
		if err != nil {
			return nil, mapCallError(err)
		}
		taskID = existing
	}
	return protocol.WorkOpenResult{TaskID: taskID}, nil
}

// authorizeWorkOpenConversation 判定调用方能否把新 work 登记到该会话（第四步 D3-1b）。
//
// work 还不存在，走不了 authorizeTargetWork；判据换成「该会话算不算调用方自己的」：
//  1. 会话行还不存在 → 冷启动，调用方新建它（与 conversation_open 的 R4 同口径）；
//  2. 会话还没有 entry（只有任务、没人认领）→ 谁来登记都不算跨会话；
//  3. 会话的 entry 就是调用方 → 自己的会话；
//  4. 本次要登记的 entry（boss）与会话的 entry 一致 → 替该入口登记 work
//     （reasoner 替门户登记的正常链路：boss = 会话入口）；
//  5. 调用方已是该会话里某个 work 的 agent / owner / entry → 它本来就参与这个会话。
//
// 其余（往别人的会话里塞 work）要求 session.write 能力；没有就 permission_denied，零副作用。
func (s *Server) authorizeWorkOpenConversation(ctx context.Context, conversation string, c caller, boss string) error {
	conv, err := s.cfg.Store.ConversationByID(conversation)
	if errors.Is(err, store.ErrConversationNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	entry := strings.TrimSpace(conv.Entry)
	id := c.identity()
	if entry == "" || entry == id || (boss != "" && boss == entry) {
		return nil
	}
	member, err := s.cfg.Store.WorkMemberOfConversation(ctx, conversation, id)
	if err != nil {
		return err
	}
	if member {
		return nil
	}
	if c.crossSession(protocol.CapSessionWrite) {
		return nil
	}
	return authDenied("work_open", "无权把 work 登记到该会话（入口不匹配）")
}
