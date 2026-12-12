package server

// 黑板与轮次（异步工具模型的核心）：
//   - 任务窗口内，每个会话在进程内保留“最新消息链 + 未完成工具表”（唯一副本）；
//   - 工具调用 = 派发 + 即时受理回执（占住 API 的 tool_calls 配对位），执行在后台；
//   - 结果以 [工具结果] 消息注入黑板，并按通知模式唤醒下一轮；
//   - 收尾门禁：仍有工具在跑、或模型看过的快照已过期 → 拒绝收尾（暂存它的答复，等下一轮）；
//   - 窗口 = 任务在跑期：交付 / 被取代即释放（不落盘、不跨重启——见 docs/concepts/agent-loop.md）。
//
// 轮次衔接走 boardKick（进程内推进；上下文在黑板里；原自跳链实现已删除，见 8c403ad）。
//
// 状态机（taskState 四态 + 水位；除 closed 的读取外均由本文件维护，st.mu 保护）：
//   - gen     消息链变化水位：派发回执 / 结果入账 / 拒绝收尾各自 +1；
//   - seen    已交给某轮 LLM 的水位：轮开始时对齐 gen；gen != seen ⇒ 存在“未处理的进展”，必须最终被一轮消化；
//   - running 每会话同时至多一轮 LLM（boardKick 互斥，防重入）；
//   - closed  已交付（boardClose）/ 被取代（boardOpen）：此后一切写入与唤醒直接丢弃。
//
// 唤醒契约（保证 gen != seen 终被消化；开轮统一经 boardKick）：
//   - 结果入账：each 模式每条都踢；batch 模式把 seen 推进到 gen（暂不踢），最后一条才踢；
//   - 拒绝收尾：仍有工具在跑时 seen = gen（“停车”），等结果入账来踢——避免空转烧 LLM；
//   - 轮末兜底：一轮结束时若 gen != seen（期间有新进展），boardKick 补一轮。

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

const (
	waitToolName = "wait"                 // 内置工具名（不来自名册）
	waitCap      = 5 * time.Minute        // wait 的阻塞上限（安全阀；工具超时另计）
	waitPoll     = 100 * time.Millisecond // wait 轮询间隔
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
	stream     *streamSink           // 非 nil = 这个任务在给调用方做 token 级流式答复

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
	sink := st.stream
	pending := len(st.pending)
	st.mu.Unlock()
	if sink != nil {
		sink.close()
	}
	// §17.2 指鹿为马：done 前必须没有在飞工具；否则只能 waiting，不能把"没干完"标成完成。
	// 在飞工具既包括同步在跑的（st.pending），也包括已受理、尚未终态的异步调用（asyncJobs）——
	// 后者的结果还要经 session 的 resume 补报回来；提前标 done 会让 session 关闭通知闸门，
	// 模型永远等不到执行结果（第三步 M1 出口回归）。
	asyncInflight := s.hasInflightAsync(st.cid)
	if pending > 0 || asyncInflight {
		s.logger.Printf("会话 %s：仍有在飞工具（同步 %d 个 / 异步在途=%v），work 记 waiting（不能 done）", st.cid, pending, asyncInflight)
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

// boardKick 若有未处理的进展且当前没有轮在跑，开一轮（防轮次重入、防丢唤醒）。
func (s *Server) boardKick(st *taskState) {
	// 用户停手期间不开新轮次：消息先入账，等用户下一条消息或次级兜底再继续。
	if s.heldFor(st.cid) {
		s.logger.Printf("会话 %s：用户停手中，暂不开新轮次", st.cid)
		return
	}
	st.mu.Lock()
	if st.closed || st.running || st.gen == st.seen {
		st.mu.Unlock()
		return
	}
	st.running = true
	st.mu.Unlock()
	go func() {
		s.boardRound(st)
		st.mu.Lock()
		more := !st.closed && st.gen != st.seen
		st.running = false
		st.mu.Unlock()
		if more {
			s.boardKick(st)
		}
	}()
}

// ---------- 轮次 ----------

// boardRound 跑一轮：LLM（用黑板快照）→ 决策（派发 / 收尾 / 拒绝收尾）。
func (s *Server) boardRound(st *taskState) {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	snapshot := make([]llm.Message, len(st.messages))
	copy(snapshot, st.messages)
	st.seen = st.gen
	gen0 := st.gen
	st.mu.Unlock()

	client := s.llmClient()
	if client == nil {
		s.logger.Printf("会话 %s：LLM 未配置，任务停住（等下一次事件）", st.cid)
		return
	}
	req := llm.ChatRequest{
		Messages: snapshot,
		Tools:    s.rosterTools(),
		Images:   s.resolveImages(context.Background(), st.trace, snapshot),
	}
	var resp llm.Message
	var usage llm.Usage
	var err error
	st.mu.Lock()
	sink := st.stream
	st.mu.Unlock()
	if sink != nil {
		resp, usage, err = s.chatLLMStreamWithUsage(context.Background(), req, func(delta string) {
			sink.push(delta)
		})
	} else {
		resp, usage, err = s.chatLLMWithUsage(context.Background(), req)
	}
	if err != nil {
		s.logger.Printf("会话 %s：LLM 调用失败: %v（任务保留，可在门户重试）", st.cid, err)
		st.mu.Lock()
		st.lastError = err.Error()
		st.mu.Unlock()
		// LLM 失败不是终态：work 记 waiting，门户重试时同一 work 还能继续。
		s.updateWorkStatus(st.trace, "waiting")
		s.notifyRoundFailure(st, err)
		return
	}
	// spec §6.4：LLM usage 计入 token 租约；扣不到就中止本轮（不许先花后记账地静默放行）。
	if err := s.chargeTokenLease(context.Background(), st.trace, usage); err != nil {
		s.logger.Printf("会话 %s：%v（本轮中止）", st.cid, err)
		st.mu.Lock()
		st.lastError = err.Error()
		st.mu.Unlock()
		s.updateWorkStatus(st.trace, "stalled")
		s.notifyRoundFailure(st, err)
		return
	}

	// 思考先落库再派发：seq 保证「想了什么 → 跑了什么」的先后（给人看的历史）。
	if _, err := s.record(st.cid, st.boss, st.trace, st.taskID, kindReasoning, "assistant", resp.Reasoning, nil); err != nil {
		s.logger.Printf("会话 %s：思考轨迹落库失败（不阻塞推理）: %v", st.cid, err)
	}

	switch {
	case len(resp.ToolCalls) > 0:
		s.dispatchToolCalls(st, resp)
	case strings.TrimSpace(resp.Content) != "":
		s.tryClose(st, gen0, resp.Content)
	default:
		s.logger.Printf("会话 %s：LLM 返回为空（既无 tool_calls 也无内容）", st.cid)
	}
}

// dispatchToolCalls 处理一轮里的工具调用：助手消息与受理回执即刻入账（占住配对位），
// 执行转入后台；wait / task_status 是内置工具，不跳任何服务。
func (s *Server) dispatchToolCalls(st *taskState, resp llm.Message) {
	// task_status 先算：它要读改写黑板状态（自己会加锁），不能放在持锁段里做（不可重入）。
	judgements := make([]llm.Message, 0, 1)
	for _, call := range resp.ToolCalls {
		if call.Function.Name != taskStatusToolName {
			continue
		}
		judgements = append(judgements, llm.Message{Role: "tool", ToolCallID: call.ID, Content: s.applyTaskStatus(st, call)})
	}

	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.messages = append(st.messages, llm.Message{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls})
	st.gen++
	// 又要派工具 = 又有了新进展：之前的判定作废，交付前必须重新判定。
	for _, call := range resp.ToolCalls {
		if call.Function.Name != waitToolName && call.Function.Name != taskStatusToolName {
			st.judged = false
			st.judgedDone = false
			st.judgedSilent = false
			break
		}
	}
	acks := make([]llm.Message, 0, len(resp.ToolCalls))
	dispatched := 0
	for _, call := range resp.ToolCalls {
		if call.Function.Name == waitToolName || call.Function.Name == taskStatusToolName {
			continue
		}
		st.pending[call.ID] = pendingJob{name: call.Function.Name}
		acks = append(acks, llm.Message{Role: "tool", ToolCallID: call.ID, Content: ackText(call)})
		dispatched++
	}
	st.messages = append(st.messages, acks...)
	st.messages = append(st.messages, judgements...)
	st.gen += int64(len(acks) + len(judgements))
	cid, boss, trace, taskID := st.cid, st.boss, st.trace, st.taskID
	st.mu.Unlock()

	// 命令先落库再执行：即使执行超时/进程崩了，"跑过什么"也该留在记忆里。
	for _, call := range resp.ToolCalls {
		if call.Function.Name == waitToolName || call.Function.Name == taskStatusToolName {
			continue
		}
		text, meta := toolCallTrace(call)
		if _, err := s.record(cid, boss, trace, taskID, kindToolCall, "assistant", text, meta); err != nil {
			s.logger.Printf("会话 %s：工具调用轨迹落库失败（不阻塞执行）: %v", cid, err)
		}
	}

	for _, call := range resp.ToolCalls {
		if call.Function.Name == waitToolName || call.Function.Name == taskStatusToolName {
			continue
		}
		go s.runToolJob(st, call)
	}
	if dispatched > 0 {
		s.logger.Printf("会话 %s：派发 %d 个工具（单会话并发上限 %d）", st.cid, dispatched, s.toolConcurrency())
	}

	var waits []llm.Message
	for _, call := range resp.ToolCalls {
		if call.Function.Name != waitToolName {
			continue
		}
		waits = append(waits, llm.Message{Role: "tool", ToolCallID: call.ID, Content: s.waitPending(st)})
	}
	if len(waits) > 0 {
		st.mu.Lock()
		if !st.closed {
			st.messages = append(st.messages, waits...)
			st.gen += int64(len(waits))
		}
		st.mu.Unlock()
	}
}

// waitPending 阻塞等待本任务的工具全部结束（上限 waitCap）。
// 异步受理（Method.LongRunning）不在等待之列——受理已完成，但它尚未回报：如实披露，不假装“都完成了”。
func (s *Server) waitPending(st *taskState) string {
	deadline := time.Now().Add(waitCap)
	for {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return "任务已被取代或结束"
		}
		n := len(st.pending)
		names := pendingNames(st.pending)
		st.mu.Unlock()
		if n == 0 {
			text := "全部工具任务已完成；结果已作为 [工具结果] 消息写入对话。"
			if async := s.outstandingAsync(st.cid); len(async) > 0 {
				text += fmt.Sprintf("另有 %d 个已受理的异步任务尚未回报（%s）：受理只表示已排队，其结果的到达方式是以 [后续补报] 开头的消息——在那之前不要断言执行结果。",
					len(async), strings.Join(async, ", "))
			}
			return text
		}
		if time.Now().After(deadline) {
			return fmt.Sprintf("等待超时：仍有 %d 个工具任务在运行（%s）；结果到达后会再次唤醒你。", n, names)
		}
		time.Sleep(waitPoll)
	}
}

// runToolJob 后台执行一次工具调用：会话级并发上限 + 单次工具超时；完成后结果入账。
func (s *Server) runToolJob(st *taskState, call llm.ToolCall) {
	ctx, cancel := context.WithTimeout(context.Background(), s.toolTimeout())
	defer cancel()

	// 用户停手期间不派发新工具：工具被"扣下"而不是执行——用户按暂停不是为了让 agent 继续干活。
	if s.heldFor(st.cid) {
		s.logger.Printf("会话 %s：用户停手中，工具 %s 不派发", st.cid, call.Function.Name)
		s.boardResult(st, call, "错误: 用户已暂停当前任务，本次未执行（等用户下一条消息）")
		return
	}

	if sem := s.toolSem(st.cid); sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			s.boardResult(st, call, "错误: 等待并发额度超时")
			return
		}
	}
	content, err := s.runToolCall(ctx, st, call)
	if err != nil {
		s.logger.Printf("工具 %s 失败: %v", call.Function.Name, err)
		content = "错误: " + err.Error()
	} else {
		s.logger.Printf("工具 %s 完成: %.120s", call.Function.Name, content)
	}
	s.boardResult(st, call, content)
}

// boardResult 结果入账：清 pending、追加 [工具结果] 消息，并按通知模式决定是否唤醒。
// batch 模式在还有工具在跑时只入账不唤醒（唤醒攒到最后一个结果）。
func (s *Server) boardResult(st *taskState, call llm.ToolCall, content string) {
	mode := s.notifyMode()
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		s.logger.Printf("工具 %s 的结果到达，但任务已结束（丢弃）", call.Function.Name)
		return
	}
	if _, ok := st.pending[call.ID]; !ok {
		st.mu.Unlock()
		s.logger.Printf("工具 %s 的结果不属于当前任务（丢弃）", call.Function.Name)
		return
	}
	job := st.pending[call.ID]
	delete(st.pending, call.ID)
	st.messages = append(st.messages, llm.Message{Role: "user", Content: resultText(call, content)})
	st.gen++
	remaining := len(st.pending)
	if mode == "batch" && remaining > 0 {
		st.seen = st.gen // 攒批：非最后一条不唤醒
	}
	cid, boss, trace, taskID := st.cid, st.boss, st.trace, st.taskID
	st.mu.Unlock()
	if !job.async {
		if _, err := s.record(cid, boss, trace, taskID, kindToolResult, "tool", content,
			map[string]any{"tool": call.Function.Name, "call_id": call.ID}); err != nil {
			s.logger.Printf("会话 %s：工具结果落库失败（不阻塞下一轮）: %v", cid, err)
		}
	}
	s.logger.Printf("会话 %s：工具 %s 结果入账（还剩 %d 个在跑）", st.cid, call.Function.Name, remaining)
	s.boardKick(st)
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

// ackText 是受理回执（tool 消息）：占住该 tool_call 的配对位。
func ackText(call llm.ToolCall) string {
	return fmt.Sprintf("已受理：%s 正在执行（job=%s）；结果稍后作为 [工具结果] 消息送达（可用 %s 工具等待）。",
		call.Function.Name, call.ID, waitToolName)
}

// resultText 是注入黑板的工具结果（role=user：外部世界的回报，不是 assistant 发言）。
func resultText(call llm.ToolCall, content string) string {
	return fmt.Sprintf("[工具结果] %s（job=%s）：\n%s", call.Function.Name, call.ID, content)
}

// refuseNotice 是拒绝收尾时注入的提示。
func refuseNotice(pending int, names string) string {
	if pending > 0 {
		return fmt.Sprintf("【系统】尚有 %d 个工具任务在运行（%s）。现在不能收尾；结果到齐后你会被再次唤醒（也可调用 %s 立即等待）。",
			pending, names, waitToolName)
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
