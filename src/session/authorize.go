package session

// 授权原语（第四步 B4）：判定只看「连接身份 + 账本事实」。
//
// 身份来自骨架的 service.Caller(call)：严格模式下是 hello 验签得到的连接身份，
// 关闭模式下是发送方自称的 from.id（只会出现在本机调试）。帧里自带的 authority
// 字段在任何判定中都不再被读取——任何本机进程都能自称 runtime / owner。
//
// 覆盖的判定：
//   - authorizeWork：身份必须是该 work 的 agent / owner / entry 三者之一；
//   - authorizeTargetWork：载荷指定了目标 work 的入口（store v2 / context /
//     trigger_complete / call_open / wake / transcript / step_*）；
//   - authorizeCallOp：按目标 call 的 work 归属判定（call_control / call_status）；
//   - authorizeConversationAccess / authorizeHistory / authorizeTaskAccess：
//     会话 / 任务域的读写（会话的 entry，或该会话里某个 work 的 agent / owner / entry）；
//   - authorizeMessageAckNack：按消息所属 work 的归属判定；
//   - authorizeInternal / authorizeSettingsSchema：内部面（服务身份 + 名册）。
//
// 匿名（身份为空）一律 permission_denied，且先于任何查库与状态推进：拒绝路径零副作用。
// 拒绝文案只描述「不匹配 / 无权」，不回显目标 work 的 owner / agent / entry，
// 避免把错误信息变成归属探测接口。

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// caller 是一次原生调用的授权输入。
//   - work：帧头 work（用于归属核对与记录，不构成权限）；
//   - from：帧头归属（只作记录：from.kind 说明代谁发言）；
//   - id：连接身份（service.Caller 给的身份）：判定的唯一依据；
//   - claims：入站帧验签通过的能力令牌（没带令牌时为 nil）。只用于**跨会话**访问
//     （第四步 D3-1b）：自己入口的会话与自身 work 仍按身份与账本事实放行。
//   - issuerPortal：令牌签发者在名册上的名片是否声明了 portal 标签（callerOf 构造时按名册
//     判定一次）。跨会话能力只认门户签发的令牌——普通服务自签的令牌不构成能力
//     （第四步 E1 加固，与执行类服务「直调」的口径一致）。
//   - token：入站帧 cap 的**原文**（验签通过才有值）。不参与任何判定，只用于落账与
//     逐跳透传（第四步 D3-2）：work_open / 用户消息入账时原样存进 works.cap_token，
//     step_open / work_get 的回执再带回给需要转发的调用方。
type caller struct {
	work           string
	from           spv2.Ref
	id             string
	claims         *protocol.CapabilityClaims
	issuerPortal   bool
	idempotencyKey string // 单步操作的幂等键，仅参与账本认领校验
	token          string
}

// callerOf 把帧头元信息与连接身份收成授权输入（不做任何校验或补全）。
// 身份只从这里取：handler 不自己读 from.authority。
func (s *Server) callerOf(call *spv2.Call) caller {
	c := caller{work: call.WorkID(), from: call.Frame.From, idempotencyKey: call.Frame.IdempotencyKey}
	if s != nil && s.Service != nil {
		sc := s.Caller(call)
		c.id = sc.ID
		c.claims = sc.Claims
		c.token = sc.Token
		if sc.Claims != nil {
			// 签发者的标签按名册判定一次：授权路径（crossSession）直接消费这个结论，
			// 不再各自翻名册，避免两处口径漂移。
			c.issuerPortal = s.issuerIsPortal(sc.Claims.Iss)
		}
	}
	return c
}

// identity 返回调用方身份（连接身份；关闭认证时是 from.id）。
func (c caller) identity() string { return strings.TrimSpace(c.id) }

// anonymous 表示身份为空：所有入口都必须拒绝。
func (c caller) anonymous() bool { return c.identity() == "" }

// crossSession 判断这次调用能否凭能力令牌**跨会话**访问（第四步 D3-1b，E1 加固）。
//
// 口径：跨会话时没有「该 work 的入口」可对照，service.CapsFor 的签发者口径在这里不适用；
// 但签发者仍然要核对——令牌的 iss 必须是名册里名片声明了 portal 标签的服务
// （与执行类服务「直调」的口径一致，见 service.RequireCap）：只有门户 / qq 这类入口
// 可以替自己的主体签发令牌，普通服务自签的令牌不构成跨会话能力。
// 「签发者在名册里、验签通过」由骨架完成，这里读 callerOf 按名册算好的 issuerPortal。
//
// guest 令牌永远不具备跨会话能力：它的 caps 为空，而且 protocol.GuestLegal 把
// session.read / session.write 列为 guest 禁止能力（含这两项的 guest 令牌整条被判非法）。
func (c caller) crossSession(cap string) bool {
	return c.claims != nil && c.claims.Has(cap) && c.issuerPortal
}

// issuerIsPortal 判断签发者是否是名册里名片声明了 portal 标签的服务。
//
// 名册是唯一来源（本服务不维护第二份名单）；名册里没有这个服务、或名片没声明该标签，
// 都返回 false（没有标签就没有那份授权）。裸构造的 Server（包内单测没有服务骨架）同样
// 返回 false：要测能力路径的用例显式把 caller.issuerPortal 置真，而不是绕过判定。
func (s *Server) issuerIsPortal(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || s == nil || s.Service == nil {
		return false
	}
	for _, card := range s.Roster() {
		if card.Name != name {
			continue
		}
		for _, got := range card.Capabilities {
			if got == protocol.CapPortal {
				return true
			}
		}
		return false
	}
	return false
}

// authDenied 构造统一的 permission_denied；reason 不得包含目标 work 的归属字段。
func authDenied(op, reason string) error {
	return spv2.ErrCode(spv2.CodePermissionDenied, op+": "+reason, false, nil)
}

// workMember 判断身份是否属于该 work（agent / owner / entry 三者之一）。
func workMember(w spv2.Work, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	return id == strings.TrimSpace(w.Agent.ID) ||
		id == strings.TrimSpace(w.Owner.ID) ||
		id == strings.TrimSpace(w.Entry.ID)
}

// authorizeWork 是 work 域的最小判定：身份是该 work 的 agent / owner / entry 之一。
// 匿名与陌生身份一律拒绝；不读帧里的 authority。
func authorizeWork(w spv2.Work, id string) error {
	if workMember(w, id) {
		return nil
	}
	return spv2.ErrCode(spv2.CodePermissionDenied, "无权控制 work "+w.ID, false, nil)
}

// authorizeTargetWork 校验调用方能否操作载荷里指定的目标 work。
//
// 分支顺序是契约的一部分：
//  1. 载荷 work 为空 → invalid_argument（没有归属的读写不能靠猜）；
//  2. 匿名 → permission_denied（先于查库：匿名不能探测 work 是否存在）；
//  3. 目标 work 不存在 → not_found（不含归属信息）；
//  4. 身份不属于该 work（agent / owner / entry）：**跨会话**访问——带够 cap
//     （session.read / session.write）的能力令牌放行，否则 permission_denied；
//  5. 帧头 work 非空且与目标 work 不一致 → permission_denied（防声东击西：同一 agent
//     服务多个 work 时，不能拿甲 work 的帧头去写乙 work）。work 的 owner 例外：
//     它按账本事实拥有该 work，可以从自己的入口跨 work 处置。
//
// 第 4 条的能力路径不核对帧头 work：门户 / owner 令牌发的是未登记的 trace id，
// 拿它去对照目标 work 只会把「有能力的跨会话访问」误判成越权。
func (s *Server) authorizeTargetWork(ctx context.Context, targetWork string, c caller, op, cap string) (spv2.Work, error) {
	targetWork = strings.TrimSpace(targetWork)
	if targetWork == "" {
		return spv2.Work{}, spv2.ErrCode(spv2.CodeInvalidArgument, op+": work 必填", false, nil)
	}
	if c.anonymous() {
		return spv2.Work{}, authDenied(op, "调用方身份为空，拒绝操作")
	}
	w, err := s.cfg.Store.GetWork(ctx, targetWork)
	if err != nil {
		// 目标 work 查不到翻成 not_found；其它存储错误按协议错误码透出。
		return spv2.Work{}, mapCallError(err)
	}
	if !workMember(w, c.identity()) {
		if c.crossSession(cap) {
			return w, nil
		}
		return spv2.Work{}, authDenied(op, "无权操作目标 work")
	}
	if cw := strings.TrimSpace(c.work); cw != "" && cw != strings.TrimSpace(w.ID) && c.identity() != strings.TrimSpace(w.Owner.ID) {
		return spv2.Work{}, authDenied(op, "调用方 work 与目标 work 不一致")
	}
	return w, nil
}

// ---------- 会话 / 任务归属鉴权（入口隔离 + work 绑定） ----------
//
// 「带 work」的判定以 works 账本为准，而不是帧头有没有字符串：SPv2 帧校验强制 work 非空，
// 门户（frontend / qq）发的是未登记的随机 trace id。因此：
//   - 帧头 work 已登记（reasoner 执行任务）：身份必须属于该 work，且载荷 conversation_id /
//     task_id 必须与该 work 绑定的任务一致；
//   - 帧头 work 未登记（门户 trace）：按会话归属隔离——身份是该会话的 entry，或该会话里
//     某个 work 的 agent / owner / entry。随机 trace id 不带来任何额外权限。
//
// 匿名一律拒绝；不再有「owner / runtime 可看全部」的旁路。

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

// authorizeConversationEntry 按会话归属判定：身份是该会话的 entry，或该会话里某个 work
// 的 agent / owner / entry。匿名一律拒绝。
// 会话行不存在时按会话号入口前缀核对（migrate 保证存量消息 / 任务必有会话行，缺行即无数据：
// 读回空、写以调用方为 entry 建行）；无前缀的冷启动 id 放行（R4：创建者可以是非匿名身份）。
//
// 返回 cross=true 表示这次放行来自跨会话能力令牌（cap），而不是归属事实。
func (s *Server) authorizeConversationEntry(ctx context.Context, conversationID, op string, c caller, cap string) (bool, error) {
	id := c.identity()
	if id == "" {
		return false, authDenied(op, "调用方身份为空，拒绝操作")
	}
	conv, err := s.cfg.Store.ConversationByID(conversationID)
	if errors.Is(err, store.ErrConversationNotFound) {
		if prefix := entryOf(conversationID); prefix != "" && prefix != id {
			if c.crossSession(cap) {
				return true, nil
			}
			return false, authDenied(op, "无权操作该会话（入口不匹配）")
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if entry := strings.TrimSpace(conv.Entry); entry != "" && entry == id {
		return false, nil
	}
	member, err := s.cfg.Store.WorkMemberOfConversation(ctx, conversationID, id)
	if err != nil {
		return false, err
	}
	if member {
		return false, nil
	}
	if c.crossSession(cap) {
		return true, nil
	}
	return false, authDenied(op, "无权操作该会话（入口不匹配）")
}

// authorizeConversationAccess 是会话读 / 管理接口的统一归属判定（口径见本节注释）。
// 授权发生在任何读写之前：越权请求不产生行、不改状态。
//
// cap 只对**跨会话**访问生效（第四步 D3-1b）：自己作为入口的会话、自己参与的 work
// 仍按身份与账本事实放行；既不是入口也不是该会话里任何 work 成员的调用方，要读要求
// session.read、要写 / 管理要求 session.write（见 caller.crossSession）。
func (s *Server) authorizeConversationAccess(ctx context.Context, conversationID, op string, c caller, cap string) error {
	_, err := s.authorizeConversationAccessCross(ctx, conversationID, op, c, cap)
	return err
}

// authorizeConversationAccessCross 同 authorizeConversationAccess，并回告这次放行是否
// 来自跨会话能力令牌：调用方据此跳过「任务与 work 绑定」这类只在归属路径才有意义的收紧。
func (s *Server) authorizeConversationAccessCross(ctx context.Context, conversationID, op string, c caller, cap string) (bool, error) {
	if c.anonymous() {
		return false, authDenied(op, "调用方身份为空，拒绝操作")
	}
	w, ok, err := s.callerWorkRow(ctx, c)
	if err != nil {
		return false, err
	}
	if ok {
		if workMember(w, c.identity()) {
			if err := s.checkConversationMatchesWork(ctx, conversationID, w, op); err == nil {
				return false, nil
			} else if c.crossSession(cap) {
				// 自己的 work 与该会话没有绑定：按跨会话处理，能力说了算。
				return true, nil
			} else {
				return false, err
			}
		}
		if c.crossSession(cap) {
			return true, nil
		}
		return false, authDenied(op, "无权操作该会话（调用方不属于该 work）")
	}
	return s.authorizeConversationEntry(ctx, conversationID, op, c, cap)
}

// authorizeHistory 判定调用方可否读取指定会话的历史：先过会话归属，再核对任务过滤条件——
// 带已登记 work 的调用方只能读该 work 绑定的任务（payload.task_id 不一致时拒绝）。
// 门户路径的 task_id 不构成越权：History 查询同时按 conversation_id 过滤，跨会话 id 带不出记录。
// 跨会话能力路径没有 work 绑定可核对，不再套用任务过滤的收紧。
func (s *Server) authorizeHistory(ctx context.Context, conversationID, taskID string, c caller, op, cap string) error {
	cross, err := s.authorizeConversationAccessCross(ctx, conversationID, op, c, cap)
	if err != nil {
		return err
	}
	if taskID == "" || cross {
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
//   - 匿名拒绝；
//   - 帧头 work 已登记：身份属于该 work，且 task_id 就是该 work 绑定的任务；
//   - 门户 trace：按任务所属会话的归属判定（会话 entry 或该会话某 work 的成员）。
//
// 跨会话能力路径（第四步 D3-1b）：身份既不是任务所属会话的入口、也不是其中任何 work
// 的成员时，带够 cap 的令牌放行；没有 work 绑定可核对，不再套用任务绑定收紧。
//
// 任务不存在回 not_found（与 authorizeTargetWork 对 ghost work 的口径一致）。
func (s *Server) authorizeTaskAccess(ctx context.Context, taskID, op string, c caller, cap string) (protocol.Task, error) {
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
	w, ok, err := s.callerWorkRow(ctx, c)
	if err != nil {
		return protocol.Task{}, err
	}
	if ok {
		if workMember(w, c.identity()) {
			bound, err := s.cfg.Store.TaskIDOfWork(ctx, w.ID)
			if err == nil && bound != "" && bound == taskID {
				return t, nil
			}
			if c.crossSession(cap) {
				return t, nil
			}
			return protocol.Task{}, authDenied(op, "任务与 work 绑定不匹配")
		}
		if c.crossSession(cap) {
			return t, nil
		}
		return protocol.Task{}, authDenied(op, "无权操作该任务（调用方不属于该 work）")
	}
	if _, err := s.authorizeConversationAccessCross(ctx, t.ConversationID, op, c, cap); err != nil {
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
	if err := authorizeWork(w, c.identity()); err != nil {
		return authDenied(op, "无权操作该消息（调用方不是消息所属 work 的 agent / owner / 入口）")
	}
	if cw := strings.TrimSpace(c.work); cw != "" && cw != msg.WorkID && c.identity() != strings.TrimSpace(w.Owner.ID) {
		return authDenied(op, "调用方 work 与消息所属 work 不一致")
	}
	return nil
}

// authorizeInternal 判定调用方可否使用内部数据面（staged_* / work_sweep）。
// 匿名拒绝；只有 service / system 身份（名册里的已知服务）可用。
// 名册为空（未接设置中心，或单测裸 Server）时没有名册可核对，
// 只要求非匿名的服务身份——生产部署必须接设置中心，名册闸门随之生效。
func (s *Server) authorizeInternal(op, kind, id string) error {
	if strings.TrimSpace(id) == "" {
		return authDenied(op, "调用方身份为空，拒绝操作")
	}
	if kind != "service" && kind != "system" {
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
		if card.Name == strings.TrimSpace(id) {
			return nil
		}
	}
	return authDenied(op, "调用方不是名册中的已知服务")
}

// authorizeSettingsSchema 判定调用方可否读设置声明（settings_schema）。
// 匿名拒绝；其余要求非匿名的服务身份。
// 不做严格名册闸门：门面自检发生在门面注册进名册之前（src/memory/facade 的 Start），
// 严格闸门会挡死门面启动；本 method 只回设置声明，不含会话数据。门面退役后可收紧。
func (s *Server) authorizeSettingsSchema(op, kind, id string) error {
	if strings.TrimSpace(id) == "" {
		return authDenied(op, "调用方身份为空，拒绝操作")
	}
	if kind != "service" && kind != "system" {
		return authDenied(op, "settings_schema 只对服务调用方开放")
	}
	return nil
}

// authorizeCallOp 判定调用方可否控制 / 查询目标 call（S-001 §9；R-011 §2.2；第四步 B4）。
//
// 红队问题：同一个 agent 服务同时服务多个 work 时，仅按 works.agent.id 比对会允许
// w-alice 的 agent 拿 w-bob 的 call_id 取消别人的调用。因此：
//   - 身份必须属于目标 call 的 work（agent / owner / entry，与 authorizeWork 同口径）；
//   - 帧头带 work 时必须与该 work 一致（work 的 owner 例外：按账本事实拥有该 work，
//     可以从自己的入口跨 work 处置自己的调用）；
//   - 匿名 / work 行缺失 / 其它一律 permission_denied（错误文案不泄漏目标参数与归属）。
//
// 跨会话能力路径（第四步 D3-1b）：身份不属于该 work 时，带够 cap 的令牌放行
// （调用账本也是会话域的读 / 写；签发者在骨架验签时已按名册核对）。
func (s *Server) authorizeCallOp(ctx context.Context, row store.CallRow, c caller, op, cap string) error {
	if c.anonymous() {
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
	if !workMember(w, c.identity()) {
		if c.crossSession(cap) {
			return nil
		}
		return authDenied(op, "无权操作该 work 的调用（调用方不是该 work 的 agent / owner / 入口）")
	}
	if cw := strings.TrimSpace(c.work); cw != "" && cw != strings.TrimSpace(w.ID) && c.identity() != strings.TrimSpace(w.Owner.ID) {
		return authDenied(op, "调用方 work 与目标调用不一致，拒绝跨 work 操作")
	}
	return nil
}
