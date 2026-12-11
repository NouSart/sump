package session

// work 归属授权原语（S-001 §9；R-011 §2.2 红队修复；R-023 P4）。
//
// 两个判定覆盖 v2 入口：
//   - authorizeTargetWork：载荷里指定了目标 work 的入口（store v2 / context_base /
//     trigger_complete / call_open）。普通调用方必须「帧头 work == 载荷 work」且身份属于
//     目标 work（agent / owner / entry）；owner / runtime 保留跨 work 通道，但 owner 必须
//     精确匹配 works.owner.id，不能只凭 authority 字段跨 work。
//   - authorizeCallOp：按目标 call 的 work 归属判定（call_control / call_status）。目标 call
//     的 work 行缺失时没有可核对的归属，fail-closed。
//
// 匿名（from.id 为空）一律 permission_denied，且先于 authority 分支：runtime 也不能借
// 空身份跨 work。拒绝文案只描述「不匹配 / 无权」，不回显目标 work 的 owner / agent /
// entry，避免把错误信息变成归属探测接口。

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// caller 是一次原生调用的帧头归属：帧头 work 与 from 身份。
// handler 从 *spv2.Call 取（callerOf），测试可直接构造；授权只看它与载荷 work。
type caller struct {
	work string
	from spv2.Ref
}

// callerOf 把帧头元信息收成授权输入（不做任何校验或补全）。
func callerOf(call *spv2.Call) caller {
	return caller{work: call.WorkID(), from: call.Frame.From}
}

// anonymous 表示帧头身份为空；所有 v2 入口都必须拒绝，不能按 authority 放行。
func (c caller) anonymous() bool {
	return strings.TrimSpace(c.from.ID) == ""
}

// authDenied 构造统一的 permission_denied；reason 不得包含目标 work 的归属字段。
func authDenied(op, reason string) error {
	return spv2.ErrCode(spv2.CodePermissionDenied, op+": "+reason, false, nil)
}

// authorizeTargetWork 校验调用方能否操作载荷里指定的目标 work。
//
// 分支顺序是契约的一部分：
//  1. 载荷 work 为空 → invalid_argument（没有归属的读写不能靠猜）；
//  2. 匿名 from.id 为空 → permission_denied（先于查库与 authority：匿名不能探测 work 是否存在）；
//  3. 目标 work 不存在 → not_found（不含归属信息）；
//  4. runtime → 放行（运行期管控需要跨 work）；
//  5. owner → from.id 必须与 works.owner.id 精确相等；
//  6. 普通服务 → 帧头 work 必须等于目标 work，且身份属于该 work
//     （agent / owner / entry，口径与 authorizeWork 相同）。
func (s *Server) authorizeTargetWork(ctx context.Context, targetWork, callerWork, op string, from spv2.Ref) (spv2.Work, error) {
	targetWork = strings.TrimSpace(targetWork)
	if targetWork == "" {
		return spv2.Work{}, spv2.ErrCode(spv2.CodeInvalidArgument, op+": work 必填", false, nil)
	}
	fromID := strings.TrimSpace(from.ID)
	if fromID == "" {
		return spv2.Work{}, authDenied(op, "调用方身份为空，拒绝操作")
	}
	w, err := s.cfg.Store.GetWork(ctx, targetWork)
	if err != nil {
		// 目标 work 查不到翻成 not_found；其它存储错误按协议错误码透出。
		return spv2.Work{}, mapCallError(err)
	}

	switch from.Authority {
	case spv2.AuthorityRuntime:
		return w, nil
	case spv2.AuthorityOwner:
		if fromID == strings.TrimSpace(w.Owner.ID) {
			return w, nil
		}
		return spv2.Work{}, authDenied(op, "owner 与目标 work 不匹配")
	}

	if strings.TrimSpace(callerWork) != strings.TrimSpace(w.ID) {
		return spv2.Work{}, authDenied(op, "调用方 work 与目标 work 不一致")
	}
	if err := authorizeWork(w, from); err != nil {
		return spv2.Work{}, authDenied(op, "无权操作目标 work")
	}
	return w, nil
}

// ---------- 会话 / 任务归属鉴权（入口隔离 + work 绑定） ----------
//
// 「带 work」的判定以 works 账本为准，而不是帧头有没有字符串：SPv2 帧校验强制 work 非空，
// 门户（frontend / qq）发的是未登记的随机 trace id。因此：
//   - 帧头 work 已登记（reasoner 执行任务）：身份必须属于该 work（authorizeWork 口径），
//     且载荷 conversation_id / task_id 必须与该 work 绑定的任务一致；
//   - 帧头 work 未登记（门户 trace）：按会话 entry 归属隔离（from.ID == conversations.entry）。
//     随机 trace id 不带来任何额外权限——entry 校验照常执行。
//
// 匿名一律拒绝；owner / runtime 保留跨入口通道（与 authorizeWork / authorizeTargetWork 同口径）。

// callerWorkRow 解析帧头 work 对应的已登记 work 行。未登记（门户 trace）时 ok=false；
// 读库失败原样报错（fail-closed，不退化成门户路径）。
func (s *Server) callerWorkRow(ctx context.Context, c caller) (spv2.Work, bool, error) {
	work := strings.TrimSpace(c.work)
	if work == "" {
		return spv2.Work{}, false, nil
	}
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		if spv2.IsCode(err, spv2.CodeNotFound) || errors.Is(err, store.ErrWorkNotFound) {
			return spv2.Work{}, false, nil
		}
		return spv2.Work{}, false, mapCallError(err)
	}
	return w, true, nil
}

// authorizeConversationEntry 按会话的 entry 归属判定：owner/runtime 放行；普通调用方必须
// from.ID == conversations.entry。匿名一律拒绝。
// 会话行不存在时按会话号入口前缀核对（migrate 保证存量消息 / 任务必有会话行，缺行即无数据：
// 读回空、写以调用方为 entry 建行）；无前缀的冷启动 id 放行。
func (s *Server) authorizeConversationEntry(ctx context.Context, conversationID, op string, from spv2.Ref) error {
	fromID := strings.TrimSpace(from.ID)
	if fromID == "" {
		return authDenied(op, "调用方身份为空，拒绝操作")
	}
	switch from.Authority {
	case spv2.AuthorityRuntime:
		return nil
	case spv2.AuthorityOwner:
		return nil
	}
	c, err := s.cfg.Store.ConversationByID(conversationID)
	if errors.Is(err, store.ErrConversationNotFound) {
		if prefix := entryOf(conversationID); prefix != "" && prefix != fromID {
			return authDenied(op, "无权操作该会话（入口不匹配）")
		}
		return nil
	}
	if err != nil {
		return err
	}
	entry := strings.TrimSpace(c.Entry)
	if entry == "" {
		// 无 entry 的会话（旧数据或入口前缀无法解析）：只允许 owner/runtime
		return authDenied(op, "会话归属不可核对，拒绝操作")
	}
	if fromID != entry {
		return authDenied(op, "无权操作该会话（入口不匹配）")
	}
	return nil
}

// authorizeConversationAccess 是会话读 / 管理接口的统一归属判定（口径见本节注释）。
// 授权发生在任何读写之前：越权请求不产生行、不改状态。
func (s *Server) authorizeConversationAccess(ctx context.Context, conversationID, op string, c caller) error {
	if c.anonymous() {
		return authDenied(op, "调用方身份为空，拒绝操作")
	}
	switch c.from.Authority {
	case spv2.AuthorityRuntime, spv2.AuthorityOwner:
		return nil
	}
	w, ok, err := s.callerWorkRow(ctx, c)
	if err != nil {
		return err
	}
	if ok {
		if err := authorizeWork(w, c.from); err != nil {
			return authDenied(op, "无权操作该会话（调用方不属于该 work）")
		}
		return s.checkConversationMatchesWork(ctx, conversationID, w, op)
	}
	return s.authorizeConversationEntry(ctx, conversationID, op, c.from)
}

// authorizeHistory 判定调用方可否读取指定会话的历史：先过会话归属，再核对任务过滤条件——
// 带已登记 work 的调用方只能读该 work 绑定的任务（payload.task_id 不一致时拒绝）。
// 门户路径的 task_id 不构成越权：History 查询同时按 conversation_id 过滤，跨会话 id 带不出记录。
func (s *Server) authorizeHistory(ctx context.Context, conversationID, taskID string, c caller, op string) error {
	if err := s.authorizeConversationAccess(ctx, conversationID, op, c); err != nil {
		return err
	}
	if taskID == "" {
		return nil
	}
	switch c.from.Authority {
	case spv2.AuthorityRuntime, spv2.AuthorityOwner:
		return nil
	}
	w, ok, err := s.callerWorkRow(ctx, c)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	bound, err := s.cfg.Store.TaskIDOfWork(ctx, w.ID)
	if err != nil || bound == "" || bound != taskID {
		return authDenied(op, "任务与 work 绑定不匹配")
	}
	return nil
}

// checkConversationMatchesWork 校验会话是否与 work 绑定（通过 task）。
func (s *Server) checkConversationMatchesWork(ctx context.Context, conversationID string, w spv2.Work, op string) error {
	taskID, err := s.cfg.Store.TaskIDOfWork(ctx, w.ID)
	if err != nil {
		return authDenied(op, "work 无关联任务，拒绝访问会话")
	}
	if taskID == "" {
		return authDenied(op, "work 无关联任务，拒绝访问会话")
	}
	task, err := s.cfg.Store.TaskByID(taskID)
	if err != nil {
		return authDenied(op, "work 关联任务不存在，拒绝访问会话")
	}
	if task.ConversationID != conversationID {
		return authDenied(op, "会话与 work 绑定不匹配")
	}
	return nil
}

// authorizeTaskAccess 判定调用方可否读 / 管理指定任务，并把任务行交回调用方（避免二次读库）。
//   - 匿名拒绝；owner/runtime 放行；
//   - 帧头 work 已登记：身份属于该 work，且 task_id 就是该 work 绑定的任务；
//   - 门户 trace：按任务所属会话的 entry 归属判定。
//
// 任务不存在回 not_found（与 authorizeTargetWork 对 ghost work 的口径一致）。
func (s *Server) authorizeTaskAccess(ctx context.Context, taskID, op string, c caller) (protocol.Task, error) {
	if c.anonymous() {
		return protocol.Task{}, authDenied(op, "调用方身份为空，拒绝操作")
	}
	t, err := s.cfg.Store.TaskByID(taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.Task{}, spv2.ErrCode(spv2.CodeNotFound, op+": 任务 "+taskID+" 不存在", false, nil)
	}
	if err != nil {
		return protocol.Task{}, err
	}
	switch c.from.Authority {
	case spv2.AuthorityRuntime, spv2.AuthorityOwner:
		return t, nil
	}
	w, ok, err := s.callerWorkRow(ctx, c)
	if err != nil {
		return protocol.Task{}, err
	}
	if ok {
		if err := authorizeWork(w, c.from); err != nil {
			return protocol.Task{}, authDenied(op, "无权操作该任务（调用方不属于该 work）")
		}
		bound, err := s.cfg.Store.TaskIDOfWork(ctx, w.ID)
		if err != nil || bound == "" || bound != taskID {
			return protocol.Task{}, authDenied(op, "任务与 work 绑定不匹配")
		}
		return t, nil
	}
	if err := s.authorizeConversationEntry(ctx, t.ConversationID, op, c.from); err != nil {
		return protocol.Task{}, err
	}
	return t, nil
}

// authorizeMessageAckNack 判定调用方可否 ack/nack 一条 A2A 消息。
// 取消息所属 work，走 authorizeWork 校验；帧头带 work 时必须与消息的 work 一致
// （同一 agent 服务多 work 时不能拿甲 work 的帧头处置乙 work 的消息，R-011 同口径）。
func (s *Server) authorizeMessageAckNack(ctx context.Context, msgID, op string, c caller) error {
	if c.anonymous() {
		return authDenied(op, "调用方身份为空，拒绝操作")
	}
	msg, err := s.cfg.Store.GetWorkMessage(ctx, msgID)
	if err != nil {
		return mapCallError(err)
	}
	w, err := s.cfg.Store.GetWork(ctx, msg.WorkID)
	if err != nil {
		return mapCallError(err)
	}
	switch c.from.Authority {
	case spv2.AuthorityRuntime, spv2.AuthorityOwner:
		return nil
	}
	if err := authorizeWork(w, c.from); err != nil {
		return authDenied(op, "无权操作该消息（调用方不是消息所属 work 的 agent / 入口）")
	}
	if cw := strings.TrimSpace(c.work); cw != "" && cw != msg.WorkID {
		return authDenied(op, "调用方 work 与消息所属 work 不一致")
	}
	return nil
}

// authorizeInternal 判定调用方可否使用内部数据面（staged_* / work_sweep）。
// 匿名拒绝；owner/runtime 放行；其余必须是名册里的已知服务。
// 名册为空（独立模式 / 未接设置中心，或单测裸 Server）时没有名册可核对，
// 只要求非匿名的服务身份——生产部署必须接设置中心，名册闸门随之生效。
func (s *Server) authorizeInternal(op string, from spv2.Ref) error {
	if strings.TrimSpace(from.ID) == "" {
		return authDenied(op, "调用方身份为空，拒绝操作")
	}
	switch from.Authority {
	case spv2.AuthorityRuntime, spv2.AuthorityOwner:
		return nil
	}
	if from.Kind != "service" && from.Kind != "system" {
		return authDenied(op, "内部面只对服务调用方开放")
	}
	if s.Service == nil {
		return nil
	}
	roster := s.Roster()
	if len(roster) == 0 {
		return nil
	}
	for _, card := range roster {
		if card.Name == strings.TrimSpace(from.ID) {
			return nil
		}
	}
	return authDenied(op, "调用方不是名册中的已知服务")
}

// authorizeSettingsSchema 判定调用方可否读设置声明（settings_schema）。
// 匿名拒绝；owner/runtime 放行；其余要求非匿名的服务身份。
// 不做严格名册闸门：门面自检发生在门面注册进名册之前（src/memory/facade 的 Start），
// 严格闸门会挡死门面启动；本 method 只回设置声明，不含会话数据。门面退役后可收紧。
func (s *Server) authorizeSettingsSchema(op string, from spv2.Ref) error {
	if strings.TrimSpace(from.ID) == "" {
		return authDenied(op, "调用方身份为空，拒绝操作")
	}
	switch from.Authority {
	case spv2.AuthorityRuntime, spv2.AuthorityOwner:
		return nil
	}
	if from.Kind != "service" && from.Kind != "system" {
		return authDenied(op, "settings_schema 只对服务调用方开放")
	}
	return nil
}

// authorizeCallOp 判定调用方可否控制 / 查询目标 call（S-001 §9；R-011 §2.2）。
//
// 红队问题：同一个 agent 服务同时服务多个 work 时，仅按 works.agent.id 比对会允许
// w-alice 的 agent 拿 w-bob 的 call_id 取消别人的调用。因此：
//   - 普通调用方（agent / 入口 / 服务）：调用方 work 必须等于目标 call 的 work，
//     且身份属于该 work（agent / owner / entry，与 authorizeWork 同口径）；
//   - 人类 owner 入口（from.Authority=owner 且 works.owner 与 from.id 匹配）：可跨 work
//     处置自己的调用（用户从自己的入口取消时，调用方 work 可能不是目标 work）；
//   - 运行期管控（runtime authority）：保留运维处置通道，可跨 work；
//   - 匿名 / work 行缺失 / 其它一律 permission_denied（错误文案不泄漏目标参数与归属）。
func (s *Server) authorizeCallOp(ctx context.Context, row store.CallRow, callerWork string, from spv2.Ref, op string) error {
	fromID := strings.TrimSpace(from.ID)
	if fromID == "" {
		return authDenied(op, "调用方身份为空，拒绝操作")
	}
	w, err := s.cfg.Store.GetWork(ctx, row.Work)
	if err != nil {
		if spv2.IsCode(err, spv2.CodeNotFound) || errors.Is(err, store.ErrWorkNotFound) {
			// work 行缺失：没有可核对的归属，fail-closed。
			return authDenied(op, "目标调用的 work 归属不可核对，拒绝操作")
		}
		return mapCallError(err)
	}
	switch from.Authority {
	case spv2.AuthorityRuntime:
		return nil
	case spv2.AuthorityOwner:
		// owner 权限必须精确对应 works.owner，不能凭 authority 字段跨 work。
		if fromID == strings.TrimSpace(w.Owner.ID) {
			return nil
		}
		return authDenied(op, "无权操作该调用（owner 与调用方不匹配）")
	}
	if strings.TrimSpace(callerWork) != strings.TrimSpace(w.ID) {
		return authDenied(op, "调用方 work 与目标调用不一致，拒绝跨 work 操作")
	}
	if err := authorizeWork(w, from); err != nil {
		return authDenied(op, "无权操作该 work 的调用（调用方不是该 work 的 agent / 入口）")
	}
	return nil
}
