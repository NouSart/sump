package server

// 黑板残余（M2 S2-3 删除进行中）：旧轮次循环（boardKick / boardRound / 工具派发 /
// wait 轮询）已删除——生产路径是无状态单步 stepRun（step_run.go），唤醒由 session
// 账本驱动。本文件只剩旧收尾门禁（tryClose，随下一组删除）与 retry / 入口失败通知。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/spv2"
)

// pendingJob 是一个已受理、正在执行的工具调用。
type pendingJob struct {
	name string
	// async：这个工具是异步受理的（回执只是「已排队」，真正的输出靠后续补报）。
	// 这类工具的回执不记进轨迹——它没有信息量，真输出到达时再记一条。
	async bool
}

// taskState 是黑板里的一个会话任务（窗口 = 任务在跑期）。
type taskState struct {
	followUpOf *taskState // 补报轮的原任务；用于保持同 trace 下不同任务实例的边界。
	mu         sync.Mutex
	cid        string
	boss       string
	trace      string
	messages   []llm.Message         // 最新完整历史（唯一副本；任务内各轮都基于它）
	pending    map[string]pendingJob // call_id → 正在执行的工具
	gen        int64                 // 消息链变化水位（每次变化 +1）
	seen       int64                 // 已安排给“下一轮”的水位（gen != seen = 有未处理的进展）
	running    bool                  // 是否有一轮 LLM 在跑（每会话同时至多一轮）
	closed     bool                  // 已交付 / 被取代：残留事件一律丢弃
	finishing  bool                  // 正在把最终答复交付给 boss：此时注入的补报会被丢掉，按已收尾处理
	lastError  string                // 上一轮 LLM 失败的原文（清空即可重试；空 = 没有待重试的失败）

	taskID      string           // 这次工作所属的任务（work_open 登记时确定）
	taskName    string           // 任务名（历史列表的标题）
	trigger     protocol.Trigger // 本轮 context 的触发源（收尾时交给 trigger_complete）
	judged      bool             // 本轮是否已用 task_status 判定过完成与否
	judgedDone  bool             // 判定结果：true = 任务完成
	judgedTitle string           // 判定时顺带修正的任务名（空 = 不改）
	// judgedSilent：这一轮的答复不发出去（群里判断不该插话）。与 judgedDone 无关，
	// 每次判定重设；派发新工具时和 judged 一起作废（新进展要重新决定说不说）。
	judgedSilent bool
	judgeAsks    int // 已经为"必须先判定"催过几次（上限 2，防死循环）
}

// ---------- 黑板操作 ----------

// boardOpen 开启任务；同一会话已有进行中任务时，后者取代前者（旧任务的结果将被丢弃）。
func (s *Server) boardOpen(cid, boss, trace, taskID, taskName string, messages []llm.Message) *taskState {
	st := &taskState{
		cid: cid, boss: boss, trace: trace,
		taskID: taskID, taskName: taskName,
		messages: messages, pending: map[string]pendingJob{}, gen: 1,
	}
	s.boardMu.Lock()
	old := s.board[cid]
	s.board[cid] = st
	s.boardMu.Unlock()
	if old != nil {
		old.mu.Lock()
		old.closed = true
		old.mu.Unlock()
		s.updateWorkStatus(old.trace, "cancelled")
		s.logger.Printf("会话 %s：新任务取代进行中的旧任务（旧任务的在跑结果将被丢弃）", cid)
	}
	s.logger.Printf("会话 %s：任务开启（%d 条消息，boss=%q）", cid, len(messages), boss)
	// 新任务取代旧任务：旧 work 以 cancelled 收尾（新 work 由 recall 登记时置 running）。
	return st
}

// boardGet 取会话的进行中任务（无则 nil）。
func (s *Server) boardGet(cid string) *taskState {
	s.boardMu.Lock()
	defer s.boardMu.Unlock()
	return s.board[cid]
}

// boardClose 交付完成：关闭任务并从黑板移除。
func (s *Server) boardClose(st *taskState) {
	st.mu.Lock()
	st.closed = true
	pending := len(st.pending)
	st.mu.Unlock()
	// §17.2 指鹿为马：done 前必须没有在飞工具；否则只能 waiting，不能把"没干完"标成完成。
	// 异步在途的判定已随 asyncJobs 删除——无状态单步里由 stepCalls 在有异步派发时记 waiting。
	if pending > 0 {
		s.logger.Printf("会话 %s：仍有在飞工具（同步 %d 个），work 记 waiting（不能 done）", st.cid, pending)
		s.updateWorkStatus(st.trace, "waiting")
	} else {
		s.updateWorkStatus(st.trace, "done")
	}
	s.boardMu.Lock()
	if s.board[st.cid] == st {
		delete(s.board, st.cid)
	}
	s.boardMu.Unlock()
}

// completeTrigger 在模型输出与后续动作安全落库后标记本轮触发完成（S-001 §3.1.1）。
// trigger 与建链时一致（用户消息 store 回执的 item_id）；失败只记日志，不把"没完成"
// 伪装成完成——重取 context 仍会走 assembled，而不是 completed。
func (s *Server) completeTrigger(st *taskState) {
	st.mu.Lock()
	trigger, trace := st.trigger, st.trace
	st.mu.Unlock()
	if trigger.Kind == "" || trigger.Item == "" {
		return // 补报轮 / 无 context 触发：没有可收口的一轮
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.Call(ctx, s.sessionName(), "trigger_complete",
		protocol.TriggerCompletePayload{Work: trace, Trigger: trigger}, trace); err != nil {
		s.logger.Printf("会话 %s：trigger_complete(%s/%s) 失败: %v", st.cid, trigger.Kind, trigger.Item, err)
	}
}

// tryClose 收尾判定：仍有工具在跑、或本轮的快照已过期（期间有新消息）→ 拒绝收尾。
func (s *Server) tryClose(st *taskState, gen0 int64, text string) {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	pending := len(st.pending)
	names := pendingNames(st.pending)
	stale := st.gen != gen0
	if pending > 0 || stale {
		st.messages = append(st.messages,
			llm.Message{Role: "assistant", Content: text},
			llm.Message{Role: "user", Content: refuseNotice(pending, names)},
		)
		st.gen += 2
		if pending > 0 {
			st.seen = st.gen // 停车：结果入账时再唤醒（避免反复烧 LLM 轮次）
		}
		st.mu.Unlock()
		s.logger.Printf("会话 %s：拒绝收尾（在跑 %d 个工具，快照过期=%v）", st.cid, pending, stale)
		return
	}

	// 收尾门禁：出结果必须先判定任务完成情况（task_status）。
	// 没判定就催一轮（最多催两次）——两次都不判按"未完成"记账，照常交付（不制造死循环）。
	// 只有"有任务"时才设门禁：任务由 session 服务在 recall 时保证，拿不到任务就没有判定对象。
	if st.taskID != "" && !st.judged {
		if st.judgeAsks < 2 {
			st.judgeAsks++
			st.messages = append(st.messages,
				llm.Message{Role: "assistant", Content: text},
				llm.Message{Role: "user", Content: taskJudgeReminder},
			)
			st.gen += 2
			st.mu.Unlock()
			s.logger.Printf("会话 %s：拒绝收尾（还没判定任务是否完成，第 %d 次提醒）", st.cid, st.judgeAsks)
			return
		}
		s.logger.Printf("会话 %s：两次催促仍未判定任务，按未完成处理并交付", st.cid)
	}
	silent := st.judgedSilent
	st.mu.Unlock()

	// 静默收尾：判定说了这一轮不必发出去（群里不该插话 / 没什么可说）。
	// 不进 deliver、不跑复盘（复盘只在交付之后），但**文字要留在记录里**——门户里能看见"这一轮它想过什么"，
	// 人才能判断静默得对不对。kind 用 reasoning（过程轨迹）而不是 assistant：它没有对任何人说过这句话。
	if silent {
		st.mu.Lock()
		replaced := st.closed
		st.mu.Unlock()
		if replaced {
			s.logger.Printf("会话 %s：任务已被新消息取代，静默收尾也不再记录", st.cid)
			return
		}
		// 静默也走到了收尾：判定在这里才落库（done → 完结；否则只改名）。
		s.commitJudgement(st, st.trace)
		if _, err := s.record(st.cid, st.boss, st.trace, st.taskID, kindReasoning,
			"assistant", "（静默：这一轮没有对任何人发出去）\n"+text, nil); err != nil {
			s.logger.Printf("会话 %s：静默文本落库失败，本轮 trigger 不标记完成: %v", st.cid, err)
		} else {
			s.completeTrigger(st)
		}
		s.boardClose(st)
		s.logger.Printf("会话 %s：静默收尾（判定为不必发送）", st.cid)
		return
	}

	// 交付前复查：放行到真正交付之间，任务可能已被同会话新消息取代（boardOpen 置 closed）——
	// 取代后旧答复不再交付。
	st.mu.Lock()
	replaced := st.closed
	st.mu.Unlock()
	if replaced {
		s.logger.Printf("会话 %s：任务已被新消息取代，答复不再交付", st.cid)
		return
	}

	// 交付在途时不再接受补报注入：这一轮马上就要结束，注入进来的消息既不会开新轮次
	// （boardKick 看到 running），收尾后 gen 检查也认为没有未处理进展——结果是静默丢掉。
	// 置 finishing 让 deliverFollowUp 提前把任务按「已收尾」处理，改走开补报轮。
	st.mu.Lock()
	st.finishing = true
	st.mu.Unlock()

	if err := s.deliverToBoss(st, text); err != nil {
		st.mu.Lock()
		st.finishing = false
		st.mu.Unlock()
		s.logger.Printf("会话 %s：交付 boss(%s) 失败: %v（按“送达后不重试”原则停住，等下一次事件）", st.cid, st.boss, err)
		return
	}

	// 交付在途被取代：答复已送达（无法撤回），仍写入记忆保持历史一致；“任务完成”日志让位。
	st.mu.Lock()
	replaced = st.closed
	st.mu.Unlock()

	// assistant 输出同步落库：拿到回执才说明"模型输出已安全落库"，之后才能标记 trigger 完成。
	// 落库失败时不调 trigger_complete（本轮仍未收口，重取 context 会走 assembled 而不是 completed），
	// 错误在日志里可见；答复已经送达，不能撤回。
	if _, err := s.record(st.cid, st.boss, st.trace, st.taskID, "assistant", "assistant", text, nil); err != nil {
		s.logger.Printf("会话 %s：assistant 落库失败，本轮 trigger 不标记完成: %v", st.cid, err)
	} else {
		s.completeTrigger(st)
	}
	// 答复已经送达：这一轮的判定在这里落库（done → 完结；否则只改名）。
	// 交付失败时不会走到这里——任务保持进行中，下一次事件/重试再说。
	s.commitJudgement(st, st.trace)
	s.boardClose(st)
	if replaced {
		s.logger.Printf("会话 %s：交付完成（在途已被新任务取代；答复已送达并记入记忆）", st.cid)
	} else {
		s.logger.Printf("会话 %s：任务完成，已交付 boss(%s)", st.cid, st.boss)
	}
	// 复盘在交付之后、在后台：老板已经拿到答复，这里成败都不影响他（见 reflect.go）。
	// 被取代的任务不记——“这次干到一半被打断”不是可复用的经验，是噪音。
	if !replaced {
		s.reflectOnTask(st, text)
	}
}

// notifyRoundFailure 把「这一轮没跑起来」告诉 boss，并且**不关任务**。
//
// 不复用 deliverToBoss：那条路径是最终答复的收尾（写记忆 + boardClose），而这里两件事
// 都不该发生 —— 任务要留着，等用户点「重试」或直接发新消息。
// 送达失败只记日志：这是兜底通知，通知本身失败不该让服务崩。
func (s *Server) notifyRoundFailure(st *taskState, cause error) {
	st.mu.Lock()
	boss, cid, taskID, trace := st.boss, st.cid, st.taskID, st.trace
	st.mu.Unlock()
	if boss == "" || boss == "self" {
		return
	}
	text := fmt.Sprintf("⚠️ 本轮推理失败：%v\n任务还开着（没有关闭）：可以点「重试」再跑一次，或直接发新消息。", cause)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.CallWithRef(ctx, s.deliverRef(), boss, "deliver", protocol.DeliverPayload{Text: text, ConversationID: cid, TaskID: taskID}, trace); err != nil {
		s.logger.Printf("会话 %s：失败说明没能送达 boss(%s): %v", cid, boss, err)
	}
}

// notifyEntryFailure 是「入口连任务都没开起来」时的失败通知（session 不在名册 / 记账失败 /
// 拿不到上下文基座）。与 notifyRoundFailure 的分工：
//
//   - notifyRoundFailure：任务**已经开着**，这一轮 LLM 没跑起来 —— 任务保留，门户可以按 retry 重跑；
//   - notifyEntryFailure：任务**从未开启**（没有 taskState、没有 task_id、没有可重试的对象）——
//     入口已经当场明确失败，这里只把「没有交付、原因是什么」直达结果归属方。
//
// 参数直接给（boss / trace / cid / 原因）：这条路径发生时尚无黑板状态可读。
// 送达失败只记日志：兜底通知本身失败，不该改变返回给调用方的错误回执。
func (s *Server) notifyEntryFailure(boss, trace, cid string, cause error) {
	if boss == "" || boss == "self" {
		return
	}
	text := fmt.Sprintf("⚠️ 本轮推理失败（未能开始）：会话服务（session）不可用：%v。请稍后重试。", cause)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.CallWithRef(ctx, s.deliverRef(), boss, "deliver",
		protocol.DeliverPayload{Text: text, ConversationID: cid}, trace); err != nil {
		s.logger.Printf("会话 %s：入口失败说明没能送达 boss(%s): %v", cid, boss, err)
		return
	}
	s.logger.Printf("会话 %s：入口失败（%v），已把原因告知 boss(%s)", cid, cause, boss)
}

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

// deliverToBoss 把最终结果直达结果归属方（短响应；Call 内部只对“拨号失败”安全重试）。
// 送不出去时返回错误，由上层记录日志并按“送达后不重试”原则停住。
func (s *Server) deliverToBoss(st *taskState, text string) error {
	if st.boss == "" {
		return errors.New("无 boss，结果无法交付")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := s.CallWithRef(ctx, s.deliverRef(), st.boss, "deliver", protocol.DeliverPayload{Text: text, ConversationID: st.cid, TaskID: st.taskID}, st.trace); err != nil {
		return fmt.Errorf("交付 boss(%s) 失败: %w", st.boss, err)
	}
	return nil
}

// ---------- 文案与辅助 ----------

// refuseNotice 是拒绝收尾时注入的提示。
func refuseNotice(pending int, names string) string {
	if pending > 0 {
		return fmt.Sprintf("【系统】尚有 %d 个工具任务在运行（%s）。现在不能收尾；结果到齐后你会被再次唤醒。",
			pending, names)
	}
	return "【系统】你的上下文已过期（等待期间有新消息到达）。请基于最新消息重新给出最终答复。"
}

// pendingNames 格式化在跑的工具（名 + job；排序保证可读性）。
func pendingNames(pending map[string]pendingJob) string {
	names := make([]string, 0, len(pending))
	for id, job := range pending {
		names = append(names, job.name+"(job="+id+")")
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
