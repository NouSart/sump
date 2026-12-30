package tests

// stubMemory 是记忆侧替身（完全启动链）：同一份状态按两个服务名注册——
// session（账本：work_open / context / store / lease / A2A…）与
// experience（inject / note / publish_session）。context → 只回基座（不拼记忆块）；
// experience.inject → 回四节固定记忆，记忆块由 reasoner 自己拼进基座；
// store → 记录（供断言）。全部走原生 /spv2。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/service/authtest"
	"github.com/NouSart/sump/spv2"
)

// metaCallID 从消息 meta JSON 里取 call_id（工具调用/结果配对用）。
func metaCallID(meta string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		return ""
	}
	s, _ := m["call_id"].(string)
	return s
}

// metaStrings 从消息 meta JSON 里取字符串数组字段（如 images）。
func metaStrings(meta, key string) []string {
	var m map[string]any
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		return nil
	}
	arr, _ := m[key].([]any)
	var out []string
	for _, v := range arr {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

type stubMemory struct {
	srv *spv2.Server
	url string

	mu          sync.Mutex
	name        string // 服务名（默认 session；服务名热改测试用别的名字）
	recalls     int    // 收到的 recall 次数
	reasonerURL string // resume 的投递目标（reasoner 启动后设置）
	stores      []protocol.StorePayload
	// workOpens / contexts 是收到的 work_open 与 context 请求（断言任务名与触发源）。
	workOpens map[string]protocol.WorkOpenPayload
	contexts  []protocol.ContextRequest

	task             *protocol.Task // 非空时随 context 带回（模拟"记忆已经确定了当前任务"）
	finished         []protocol.TaskFinishPayload
	renamed          []protocol.TaskRenamePayload
	triggerCompletes []protocol.TriggerCompletePayload
	notes            []protocol.NotePayload // 复盘写回的经验（交付后由 reasoner 异步发来）
	// publishes 是复盘发布到共享经验库的任务摘要（另一个库、另一条路）。
	publishes []protocol.PublishSessionPayload
	// works 记录每次入站调用的帧头 work（SPv2 的链路 id / trace）：
	// 「trace 原样沿链」只有在对端留下记录之后才是可断言的事实。
	works map[string][]string
	// contextOverride 非空时 context 直接回这组消息（测试消息链形状用）。
	contextOverride []protocol.LLMMessage
	// A2A 队列替身：message_post/claim/ack。
	a2aQueue    map[string][]protocol.A2AMessage
	a2aClaimed  map[string]string // message id → work id
	a2aClaimErr error             // 非 nil 时 message_claim 直接失败（测 claim 失败指标）
	a2aPostErr  error             // 非 nil 时 message_post 直接失败（测入队失败可见）
	// lease 账本替身：reasoner 每次真执行远端工具前都要扣一次 tool_calls。
	leaseCharges []spv2.Charge
	workStatuses []string
	leaseErr     string // 非空时 lease_charge 一律回这个错误（验证"扣不到租约就不执行工具"）
	// R-030 调用账本：call_open 收到的载荷与 call_open 失败注入。
	callOpens   []protocol.CallOpenPayload
	callOpenErr string
	// store / context 的失败注入（非空时一律回 internal 错误）：
	// 入口硬门的三处失败点里，这两处要「session 在名册但调用报错」才能走到。
	storeErr   string
	contextErr string
	// storeNoItem 让 store 回一个不带 item_id 的"成功"回执：
	// 入口据此判定 trigger.item 无法确定（同样是"任务没开起来"）。
	storeNoItem bool
	// experience.inject 替身：收到的请求、故意拖长的时延（测超时降级）、失败注入。
	injects     []payloads.InjectPayload
	injectDelay time.Duration
	injectErr   string

	// M2 S2-2 无状态单步账本方法替身：step_open / step_commit / wake / report_result / work_get。
	stepOpens    []protocol.StepOpenRequest
	stepCommits  []protocol.StepCommitRequest
	wakes        []protocol.WakePayload
	syncReports  []protocol.AsyncResultPayload
	stepOpenResp *protocol.StepOpenResponse // 非空时 step_open 直接回它（覆盖默认 reason 回执）
	stepOpenErr  string                     // 非空时 step_open 回该错误码（如 conflict）
	workEntry    string                     // work_get 回执里的入口（默认 stub-boss）
	callModelID  map[string]string          // 账本 call_id → 模型侧调用 id（工具结果配对用）
	// materialized 是 step_commit / report_result 落账的消息（仅供 step_open 组装上下文），
	// 与 reasoner 主动发来的 store（m.stores，供断言）分开，避免污染 store 断言。
	materialized []protocol.StorePayload
	workStatus   map[string]string // work → 最新状态（终态闸门用）
}

// isTerminalWork 判断 work 是否已终态（done/cancelled/failed）。
func (m *stubMemory) isTerminalWork(work string) bool {
	switch m.workStatus[work] {
	case "done", "cancelled", "failed":
		return true
	}
	return false
}

// StepOpens 返回收到的 step_open 请求快照。
func (m *stubMemory) StepOpens() []protocol.StepOpenRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.StepOpenRequest(nil), m.stepOpens...)
}

// StepCommits 返回收到的 step_commit 请求快照。
func (m *stubMemory) StepCommits() []protocol.StepCommitRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.StepCommitRequest(nil), m.stepCommits...)
}

// Wakes 返回收到的 wake 请求快照。
func (m *stubMemory) Wakes() []protocol.WakePayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.WakePayload(nil), m.wakes...)
}

// SyncReports 返回收到的 report_result（同步调用补报）载荷快照。
func (m *stubMemory) SyncReports() []protocol.AsyncResultPayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.AsyncResultPayload(nil), m.syncReports...)
}

// setStepOpenResp 覆盖 step_open 回执（nil = 默认 reason 回执）。
func (m *stubMemory) setStepOpenResp(resp *protocol.StepOpenResponse) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stepOpenResp = resp
}

// defaultStepOpenResp 是默认 step_open 回执：认领成功、phase=reason、带基座上下文。
// 上下文从该 work 已落库的消息组装（模拟真实 session 的活组装）：user/assistant 渲染为
// 对话消息，tool_call 渲染为 assistant 工具调用，tool_result 渲染为 tool 消息。
func (m *stubMemory) defaultStepOpenResp(work string, trigger protocol.Trigger) protocol.StepOpenResponse {
	m.mu.Lock()
	// work 未登记（work_open）时不认领：模拟真实 step_open 对不存在 work 的拒绝，
	// 避免 A2A 唤醒抢在 work_open 之前领走消息。终态 work  likewise 拒绝（幂等唤醒）。
	if _, registered := m.workOpens[work]; !registered {
		m.mu.Unlock()
		return protocol.StepOpenResponse{Claimed: false, CompletedAck: true, Phase: "step"}
	}
	if m.isTerminalWork(work) {
		m.mu.Unlock()
		return protocol.StepOpenResponse{Claimed: false, CompletedAck: true, Phase: "step"}
	}
	task := m.task
	entry := m.workEntry
	override := append([]protocol.LLMMessage(nil), m.contextOverride...)
	stores := append([]protocol.StorePayload(nil), m.stores...)
	stores = append(stores, m.materialized...)
	// 模拟 session ClaimA2AForStep：认领时原子领取该 work 的 A2A 消息进上下文。
	var a2a []protocol.A2AMessage
	if q := m.a2aQueue[work]; len(q) > 0 {
		a2a = append(a2a, q...)
		m.a2aQueue[work] = nil
		for _, msg := range q {
			m.a2aClaimed[msg.ID] = work
		}
	}
	m.mu.Unlock()
	if entry == "" {
		entry = "stub-boss"
	}
	resp := protocol.StepOpenResponse{
		Claimed: true, ClaimID: "claim-" + work, LeaseUntil: "2099-01-01T00:00:00Z",
		Phase: "reason", Scope: "task",
		Context: &protocol.ContextResponse{
			Schema: "context/2", TriggerState: "running",
			Work: protocol.WorkView{ID: work, Status: "running", Agent: "reasoner", Entry: entry},
		},
	}
	if task != nil && task.ID != "" {
		resp.Context.Task = *task
	}
	// contextOverride 非空时直接用它作基座（消息链形状测试用），与 context 方法同口径。
	if len(override) > 0 {
		resp.Context.Messages = override
		return resp
	}
	if task != nil && task.ID != "" {
		resp.Context.Messages = append(resp.Context.Messages, protocol.LLMMessage{
			Role: "system", Content: fmt.Sprintf("当前任务：《%s》（id=%s）。", task.Name, task.ID),
		})
	}
	for _, sp := range stores {
		if sp.Work != work {
			continue
		}
		switch sp.Kind {
		case "tool_call":
			cid := metaCallID(sp.Meta)
			name := sp.Content
			if i := strings.Index(name, " "); i >= 0 {
				name = name[:i]
			}
			resp.Context.Messages = append(resp.Context.Messages, protocol.LLMMessage{
				Role:      "assistant",
				ToolCalls: []protocol.LLMToolCall{{ID: cid, Name: name, Arguments: "{}"}},
			})
		case "tool_result":
			resp.Context.Messages = append(resp.Context.Messages, protocol.LLMMessage{Role: "tool", Content: sp.Content, ToolCallID: metaCallID(sp.Meta)})
		case "reasoning":
			// 思考不回灌（与真实组装一致）。
		default:
			role := sp.Role
			if role != "user" && role != "assistant" {
				role = "user"
			}
			lm := protocol.LLMMessage{Role: role, Content: sp.Content}
			if role == "user" {
				lm.ImageIDs = metaStrings(sp.Meta, "images")
			}
			resp.Context.Messages = append(resp.Context.Messages, lm)
		}
	}
	// A2A 消息按用户输入注入（与 session a2aStepRecords 同口径）。
	for _, msg := range a2a {
		label := msg.From.Kind + ":" + msg.From.ID
		resp.Context.Messages = append(resp.Context.Messages, protocol.LLMMessage{
			Role: "user", Content: "（A2A · " + label + "）" + msg.Body,
		})
	}
	if len(resp.Context.Messages) == 0 {
		resp.Context.Messages = []protocol.LLMMessage{{Role: "user", Content: "（空上下文）"}}
	}
	return resp
}

// CallOpens 返回收到的 call_open 请求快照（按到达顺序）。
func (m *stubMemory) CallOpens() []protocol.CallOpenPayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.CallOpenPayload(nil), m.callOpens...)
}

// setCallOpenError 让后续 call_open 回 internal 错误（空串 = 恢复正常）。
func (m *stubMemory) setCallOpenError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callOpenErr = msg
}

// setWorkEntry 设定 work_get 回执里的入口（空串 = 默认 stub-boss）。
// message 的来源判定按账本事实「work.entry == 发送方身份」核对，用例用它把发送方
// 登记成入口（等价于 work_open 的 boss = 发送方）。
func (m *stubMemory) setWorkEntry(entry string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workEntry = entry
}

// Injects 返回收到的 experience.inject 请求快照（按到达顺序）。
func (m *stubMemory) Injects() []payloads.InjectPayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]payloads.InjectPayload(nil), m.injects...)
}

// setStoreError 让后续 store 一律回 internal 错误（空串 = 恢复正常）。
func (m *stubMemory) setStoreError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storeErr = msg
}

// setContextError 让后续 context 一律回 internal 错误（空串 = 恢复正常）。
func (m *stubMemory) setContextError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.contextErr = msg
}

// setStoreNoItem 让 store 回"成功但没有 item_id"（入口据此判定本轮不能启动）。
func (m *stubMemory) setStoreNoItem(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storeNoItem = on
}

// setInjectDelay 让 experience.inject 的回执拖后（测 reasoner 的 experience 超时降级）。
func (m *stubMemory) setInjectDelay(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.injectDelay = d
}

// setInjectError 让 experience.inject 一律失败（空串 = 恢复正常）。
func (m *stubMemory) setInjectError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.injectErr = msg
}

// LeaseCharges 返回按到达顺序的租约扣减快照。
func (m *stubMemory) LeaseCharges() []spv2.Charge {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]spv2.Charge(nil), m.leaseCharges...)
}

// WorkStatuses 返回按到达顺序的 work_update 状态快照。
func (m *stubMemory) WorkStatuses() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.workStatuses...)
}

// setLeaseError 让后续 lease_charge 失败（空串 = 恢复正常）。
func (m *stubMemory) setLeaseError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaseErr = msg
}

// noteWork 记下这帧的 work。各 handler 第一件事就做它，确保测试观察到结果时记录已就位。
func (m *stubMemory) noteWork(method, work string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.works == nil {
		m.works = map[string][]string{}
	}
	m.works[method] = append(m.works[method], work)
}

// Works 返回某 method 收到的帧头 work 快照（按到达顺序；没有则空）。
func (m *stubMemory) Works(method string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.works[method]...)
}

// stubSessionMethods 是 session 替身暴露的账本类 method。
func stubSessionMethods() []spv2.Method {
	return []spv2.Method{
		{Name: "work_open", Shape: spv2.ShapeCall},
		{Name: "call_open", Shape: spv2.ShapeCall},
		{Name: "context", Shape: spv2.ShapeCall},
		{Name: "trigger_complete", Shape: spv2.ShapeCall},
		{Name: "store", Shape: spv2.ShapeCall},
		{Name: "task_finish", Shape: spv2.ShapeCall},
		{Name: "task_rename", Shape: spv2.ShapeCall},
		{Name: "lease_charge", Shape: spv2.ShapeCall},
		{Name: "lease_release", Shape: spv2.ShapeCall},
		{Name: "work_update", Shape: spv2.ShapeCall},
		{Name: "message_post", Shape: spv2.ShapeCall},
		{Name: "message_claim", Shape: spv2.ShapeCall},
		{Name: "message_ack", Shape: spv2.ShapeCall},
		// M2 S2-2 无状态单步账本方法。
		{Name: "step_open", Shape: spv2.ShapeCall},
		{Name: "step_commit", Shape: spv2.ShapeCall},
		{Name: "wake", Shape: spv2.ShapeCall},
		{Name: "report_result", Shape: spv2.ShapeCall},
		{Name: "work_get", Shape: spv2.ShapeCall},
		{Name: "work_latest", Shape: spv2.ShapeCall},
	}
}

// stubExperienceMethods 是 experience 替身暴露的经验类 method。
func stubExperienceMethods() []spv2.Method {
	return []spv2.Method{
		{Name: "inject", Shape: spv2.ShapeCall},
		{Name: "note", Shape: spv2.ShapeCall},
		{Name: "publish_session", Shape: spv2.ShapeCall},
	}
}

// newStubMemoryState 建一份空替身状态（两个端点共享同一份，断言仍看同一个对象）。
func newStubMemoryState() *stubMemory {
	return &stubMemory{works: map[string][]string{}, workOpens: map[string]protocol.WorkOpenPayload{}, a2aQueue: map[string][]protocol.A2AMessage{}, a2aClaimed: map[string]string{}, callModelID: map[string]string{}, workStatus: map[string]string{}}
}

// startStubMemory 起记忆侧替身：同一份状态分别以 "session" 与 "experience" 注册进中心。
func startStubMemory(t *testing.T, center *stubCenter) *stubMemory {
	t.Helper()
	m := newStubMemoryState()
	es := newStubEndpoint(t, "session", stubSessionMethods()...)
	wireStubMemory(es, m)
	registerStub(t, center, protocol.RegisterPayload{
		Name: "session", Addr: es.URL(), Description: "session 测试替身",
		Methods: es.srv.Card().Methods,
	})
	ee := newStubEndpoint(t, "experience", stubExperienceMethods()...)
	wireStubMemory(ee, m)
	registerStub(t, center, protocol.RegisterPayload{
		Name: "experience", Addr: ee.URL(), Description: "experience 测试替身",
		Methods: ee.srv.Card().Methods,
	})
	m.srv, m.url, m.name = es.srv, es.URL(), "session"
	return m
}

// startStubMemoryNamed 起一个自定义服务名的记忆替身（服务名热改测试用）：
// 单名注册全部 method（账本与经验都打向它）。
func startStubMemoryNamed(t *testing.T, center *stubCenter, name string) *stubMemory {
	t.Helper()
	m := newStubMemoryState()
	e := newStubEndpoint(t, name, append(stubSessionMethods(), stubExperienceMethods()...)...)
	wireStubMemory(e, m)
	registerStub(t, center, protocol.RegisterPayload{
		Name: name, Addr: e.URL(), Description: "记忆测试替身",
		Methods: e.srv.Card().Methods,
	})
	m.srv, m.url, m.name = e.srv, e.URL(), name
	return m
}

// startStubMemorySessionOnly 只注册 session（不注册 experience）：体验「名册里没有经验服务」
// 时 reasoner 的软降级（跳过记忆、本轮照常推理）。
func startStubMemorySessionOnly(t *testing.T, center *stubCenter) *stubMemory {
	t.Helper()
	m := newStubMemoryState()
	es := newStubEndpoint(t, "session", stubSessionMethods()...)
	wireStubMemory(es, m)
	registerStub(t, center, protocol.RegisterPayload{
		Name: "session", Addr: es.URL(), Description: "session 测试替身",
		Methods: es.srv.Card().Methods,
	})
	m.srv, m.url, m.name = es.srv, es.URL(), "session"
	return m
}

// wireStubMemory 把全部替身 handler 挂到一个端点上（名片只暴露该端点声明的 method）。
func wireStubMemory(e *stubEndpoint, m *stubMemory) {
	e.handle("work_open", func(_ context.Context, call *spv2.Call) error {
		var p protocol.WorkOpenPayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("work_open", call.Frame.Work)
		m.mu.Lock()
		m.workOpens[p.Work] = p
		task := m.task
		m.mu.Unlock()
		out := protocol.WorkOpenResult{}
		if task != nil {
			out.TaskID = task.ID
		}
		return call.Reply(out)
	})
	e.handle("call_open", func(_ context.Context, call *spv2.Call) error {
		var p protocol.CallOpenPayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("call_open", call.Frame.Work)
		m.mu.Lock()
		m.callOpens = append(m.callOpens, p)
		n := len(m.callOpens)
		errMsg := m.callOpenErr
		m.mu.Unlock()
		if errMsg != "" {
			return call.ReplyError(spv2.CodeInternal, errMsg, false, nil)
		}
		return call.Reply(protocol.CallOpenResult{CallID: fmt.Sprintf("call-%d", n)})
	})
	e.handle("trigger_complete", func(_ context.Context, call *spv2.Call) error {
		var p protocol.TriggerCompletePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("trigger_complete", call.Frame.Work)
		m.mu.Lock()
		m.triggerCompletes = append(m.triggerCompletes, p)
		// 模拟 session AckA2AForTrigger：收口时确认本次领取的 A2A 消息。
		for id, w := range m.a2aClaimed {
			if w == call.Frame.Work {
				delete(m.a2aClaimed, id)
			}
		}
		m.mu.Unlock()
		return call.Reply(protocol.TriggerCompleteResult{Completed: true})
	})
	e.handle("store", func(_ context.Context, call *spv2.Call) error {
		var p protocol.StorePayload
		_ = call.Frame.DecodeBody(&p)
		m.noteWork("store", call.Frame.Work)
		m.mu.Lock()
		m.stores = append(m.stores, p)
		n := len(m.stores)
		errMsg := m.storeErr
		noItem := m.storeNoItem
		m.mu.Unlock()
		if errMsg != "" {
			return call.ReplyError(spv2.CodeInternal, errMsg, false, nil)
		}
		if noItem {
			return call.Reply(protocol.StoreResult{Seq: int64(n)})
		}
		itemID := fmt.Sprintf("item-%d", n)
		// M2 S2-2：模拟真实 session 的 store(wake:true)——kind=user 且 wake 时落库后
		// 创建 user 触发并异步唤醒 agent（resume）。异步发：避免与 reasoner 等 store 回执互锁。
		if p.Wake && (p.Kind == "user" || (p.Kind == "" && p.Role == "user")) {
			m.notifyResume(call.Frame.Work, "user", itemID)
		}
		return call.Reply(protocol.StoreResult{ItemID: itemID, Seq: int64(n)})
	})
	e.handle("context", func(_ context.Context, call *spv2.Call) error {
		var req protocol.ContextRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("context", call.Frame.Work)
		m.mu.Lock()
		if m.contextErr != "" {
			errMsg := m.contextErr
			m.mu.Unlock()
			return call.ReplyError(spv2.CodeInternal, errMsg, false, nil)
		}
		m.recalls++
		m.contexts = append(m.contexts, req)
		task := m.task
		override := append([]protocol.LLMMessage(nil), m.contextOverride...)
		var user *protocol.StorePayload
		for i := len(m.stores) - 1; i >= 0; i-- {
			if m.stores[i].Work == req.Work && m.stores[i].Role == "user" {
				sp := m.stores[i]
				user = &sp
				break
			}
		}
		m.mu.Unlock()

		resp := protocol.ContextResponse{
			Schema:       "context/2",
			SnapshotID:   "snap-" + req.Work + "-" + req.Trigger.Item,
			ExpiresAt:    "2099-01-01T00:00:00Z",
			AssembledAt:  "2026-01-01T00:00:00Z",
			TriggerState: "assembled",
			Work:         protocol.WorkView{ID: req.Work, Status: "running", Agent: "reasoner"},
		}
		if task != nil && task.ID != "" {
			resp.Task = *task
		}
		// 与真实 session 一样：只回基座（任务提示 system + 历史），不拼记忆块——
		// 记忆块由 reasoner 本地拼装（它随后调 experience.inject 拿四节）。
		if len(override) > 0 {
			resp.Messages = override
			return call.Reply(resp)
		}
		if task != nil && task.ID != "" {
			resp.Messages = append(resp.Messages, protocol.LLMMessage{
				Role: "system",
				Content: fmt.Sprintf("当前任务：《%s》（id=%s）。你的所有动作都属于这个任务；换任务时上下文会重新开始。",
					task.Name, task.ID),
			})
		}
		if user != nil {
			resp.Messages = append(resp.Messages, protocol.LLMMessage{Role: "user", Content: user.Content})
		}
		return call.Reply(resp)
	})
	// inject：experience 负责的四节记忆（固定内容，位置由 reasoner 决定）。
	// injectDelay / injectErr 用于「超时 / 出错只降级」的行为测试。
	e.handle("inject", func(_ context.Context, call *spv2.Call) error {
		var p payloads.InjectPayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("inject", call.Frame.Work)
		m.mu.Lock()
		m.injects = append(m.injects, p)
		delay, errMsg := m.injectDelay, m.injectErr
		m.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if errMsg != "" {
			return call.ReplyError(spv2.CodeInternal, errMsg, true, nil)
		}
		return call.Reply(payloads.InjectResult{
			Core:       []string{"固定核心记忆"},
			Relevant:   []string{"固定相关记忆"},
			Experience: []string{"exp-1 固定经验线头"},
			Others:     []string{"别的会话在拼上下文"},
		})
	})
	e.handle("message_post", func(_ context.Context, call *spv2.Call) error {
		var req struct {
			Work string `msgpack:"work"`
			Body string `msgpack:"body"`
		}
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("message_post", call.Frame.Work)
		m.mu.Lock()
		postErr := m.a2aPostErr
		m.mu.Unlock()
		if postErr != nil {
			return call.ReplyError(spv2.CodeInternal, postErr.Error(), false, nil)
		}
		msg := protocol.A2AMessage{ID: "a2a-" + call.Frame.ID, WorkID: req.Work, From: protocol.ActorRef{Kind: "agent", ID: call.Frame.From.ID}, Body: req.Body}
		m.mu.Lock()
		m.a2aQueue[req.Work] = append(m.a2aQueue[req.Work], msg)
		bodyRef := int64(len(m.a2aQueue[req.Work])) // 替身用队列长度模拟正文落库 id（wake 的 trigger.item）
		m.mu.Unlock()
		return call.Reply(map[string]any{"message": map[string]any{
			"id": msg.ID, "work_id": req.Work, "body_ref": bodyRef, "body": req.Body,
		}})
	})
	e.handle("message_claim", func(_ context.Context, call *spv2.Call) error {
		var req struct {
			Work string `msgpack:"work"`
		}
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("message_claim", call.Frame.Work)
		m.mu.Lock()
		claimErr := m.a2aClaimErr
		m.mu.Unlock()
		if claimErr != nil {
			return call.ReplyError(spv2.CodeInternal, claimErr.Error(), true, nil)
		}
		m.mu.Lock()
		queue := m.a2aQueue[req.Work]
		if len(queue) == 0 {
			m.mu.Unlock()
			return call.ReplyError(spv2.CodeNotFound, "没有可领取的消息", false, nil)
		}
		msg := queue[0]
		m.a2aQueue[req.Work] = queue[1:]
		m.a2aClaimed[msg.ID] = req.Work
		m.mu.Unlock()
		return call.Reply(map[string]any{"message": msg})
	})
	e.handle("message_ack", func(_ context.Context, call *spv2.Call) error {
		var req struct {
			ID string `msgpack:"id"`
		}
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		delete(m.a2aClaimed, req.ID)
		m.mu.Unlock()
		return call.Reply(map[string]any{"acked": true})
	})
	e.handle("lease_charge", func(_ context.Context, call *spv2.Call) error {
		var req struct {
			Work  string      `msgpack:"work"`
			Delta spv2.Charge `msgpack:"delta"`
		}
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("lease_charge", call.Frame.Work)
		m.mu.Lock()
		m.leaseCharges = append(m.leaseCharges, req.Delta)
		errMsg := m.leaseErr
		m.mu.Unlock()
		if errMsg != "" {
			return call.ReplyError(spv2.CodeResourceExhausted, errMsg, true, nil)
		}
		return call.Reply(map[string]any{"remaining": spv2.Remaining{ToolCalls: 49}, "call_id": call.Frame.CallID})
	})
	e.handle("lease_release", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"released": true})
	})
	e.handle("work_update", func(_ context.Context, call *spv2.Call) error {
		var req struct {
			Work   string `msgpack:"work"`
			Status string `msgpack:"status"`
		}
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("work_update", call.Frame.Work)
		m.mu.Lock()
		m.workStatuses = append(m.workStatuses, req.Status)
		m.workStatus[call.Frame.Work] = req.Status
		m.mu.Unlock()
		return call.Reply(map[string]any{"status": req.Status})
	})
	e.handle("task_finish", func(_ context.Context, call *spv2.Call) error {
		var p protocol.TaskFinishPayload
		_ = call.Frame.DecodeBody(&p)
		m.noteWork("task_finish", call.Frame.Work)
		m.mu.Lock()
		m.finished = append(m.finished, p)
		m.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	e.handle("task_rename", func(_ context.Context, call *spv2.Call) error {
		var p protocol.TaskRenamePayload
		_ = call.Frame.DecodeBody(&p)
		m.noteWork("task_rename", call.Frame.Work)
		m.mu.Lock()
		m.renamed = append(m.renamed, p)
		m.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	e.handle("note", func(_ context.Context, call *spv2.Call) error {
		var p protocol.NotePayload
		_ = call.Frame.DecodeBody(&p)
		m.noteWork("note", call.Frame.Work)
		m.mu.Lock()
		m.notes = append(m.notes, p)
		m.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	e.handle("publish_session", func(_ context.Context, call *spv2.Call) error {
		var p protocol.PublishSessionPayload
		_ = call.Frame.DecodeBody(&p)
		m.noteWork("publish_session", call.Frame.Work)
		m.mu.Lock()
		m.publishes = append(m.publishes, p)
		m.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})

	// ---------- M2 S2-2 无状态单步账本方法 ----------
	e.handle("step_open", func(_ context.Context, call *spv2.Call) error {
		var req protocol.StepOpenRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("step_open", call.Frame.Work)
		m.mu.Lock()
		m.stepOpens = append(m.stepOpens, req)
		override, errCode := m.stepOpenResp, m.stepOpenErr
		m.mu.Unlock()
		if errCode != "" {
			return call.ReplyError(errCode, "认领冲突（测试注入）", false, nil)
		}
		if override != nil {
			return call.Reply(*override)
		}
		return call.Reply(m.defaultStepOpenResp(req.Work, req.Trigger))
	})
	e.handle("step_commit", func(_ context.Context, call *spv2.Call) error {
		var req protocol.StepCommitRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("step_commit", call.Frame.Work)
		m.mu.Lock()
		m.stepCommits = append(m.stepCommits, req)
		// 模拟真实 session 落账：assistant 文本 + 工具调用轨迹进 messages，供后续 step_open 组装。
		// 会话号取该 work 登记时的 conversation（work_open），与真实交付载荷一致。
		cid, taskID := "default", "task-1"
		if m.task != nil {
			taskID = m.task.ID
			cid = m.task.ConversationID
		}
		if wo, ok := m.workOpens[req.Work]; ok && wo.ConversationID != "" {
			cid = wo.ConversationID
		}
		if cid == "" {
			cid = "default"
		}
		appendStore := func(role, kind, content, meta string) {
			m.materialized = append(m.materialized, protocol.StorePayload{
				ConversationID: cid, Work: req.Work, TaskID: taskID, Role: role, Kind: kind, Content: content, Meta: meta,
			})
		}
		if oc := req.Outcome.Calls; oc != nil {
			if oc.Text != "" {
				appendStore("assistant", "assistant", oc.Text, "")
			}
			for i := range oc.ToolCalls {
				ledgerID := fmt.Sprintf("call-%d", i+1)
				m.callModelID[ledgerID] = oc.ToolCalls[i].ID
				appendStore("assistant", "tool_call", oc.ToolCalls[i].Name+" "+oc.ToolCalls[i].Arguments,
					fmt.Sprintf(`{"tool":%q,"call_id":%q}`, oc.ToolCalls[i].Name, oc.ToolCalls[i].ID))
			}
		}
		if f := req.Outcome.Final; f != nil {
			if f.Silent {
				appendStore("assistant", "reasoning", f.Text, `{"silent":true}`)
			} else {
				appendStore("assistant", "assistant", f.Text, "")
			}
		}
		if p := req.Outcome.Parked; p != nil && p.Text != "" {
			appendStore("assistant", "reasoning", p.Text, `{"parked_reason":"`+p.Reason+`"}`)
		}
		if f := req.Outcome.Failed; f != nil {
			appendStore("assistant", "reasoning", f.Text, `{"step_failed":true}`)
		}
		m.mu.Unlock()
		resp := protocol.StepCommitResponse{}
		if req.Outcome.Calls != nil {
			for i := range req.Outcome.Calls.ToolCalls {
				resp.Calls = append(resp.Calls, protocol.CallCommitItem{
					Index: i, CallID: fmt.Sprintf("call-%d", i+1), State: "new",
				})
			}
		}
		if f := req.Outcome.Final; f != nil && !f.Silent {
			resp.Deliver = &protocol.DeliveryIntent{
				DeliverID: "dlv-" + req.Work,
				Payload:   protocol.DeliverPayload{Text: f.Text, ConversationID: cid, TaskID: taskID},
			}
		}
		return call.Reply(resp)
	})
	e.handle("wake", func(_ context.Context, call *spv2.Call) error {
		var p protocol.WakePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("wake", call.Frame.Work)
		m.mu.Lock()
		m.wakes = append(m.wakes, p)
		_, registered := m.workOpens[p.Work]
		m.mu.Unlock()
		// 模拟真实 session：wake 持久化触发后尽力通知 agent（resume）。
		// work 未登记时不通知（与 step_open 的拒绝一致，避免 A2A 唤醒抢跑）。
		if registered {
			m.notifyResume(p.Work, p.Trigger.Kind, p.Trigger.Item)
		}
		return call.Reply(protocol.WakeResult{Pending: true})
	})
	e.handle("work_latest", func(_ context.Context, call *spv2.Call) error {
		var req struct {
			ConversationID string `msgpack:"conversation_id"`
		}
		_ = call.Frame.DecodeBody(&req)
		m.mu.Lock()
		work, item := "", ""
		for w, wo := range m.workOpens {
			if wo.ConversationID == req.ConversationID {
				work = w
			}
		}
		if work != "" {
			for i := len(m.stores) - 1; i >= 0; i-- {
				if m.stores[i].Work == work {
					item = m.stores[i].ClientItemID
					break
				}
			}
			if item == "" {
				item = "msg-1"
			}
		}
		m.mu.Unlock()
		if work == "" {
			return call.ReplyError(spv2.CodeNotFound, "work_latest: 会话没有登记过 work", false, nil)
		}
		return call.Reply(map[string]any{"work": work, "item": item})
	})
	e.handle("report_result", func(_ context.Context, call *spv2.Call) error {
		var p protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.noteWork("report_result", call.Frame.Work)
		m.mu.Lock()
		m.syncReports = append(m.syncReports, p)
		n := len(m.syncReports)
		modelID := m.callModelID[call.Frame.CallID]
		cid, taskID := "default", "task-1"
		if m.task != nil {
			taskID = m.task.ID
			cid = m.task.ConversationID
		}
		if wo, ok := m.workOpens[call.Frame.Work]; ok && wo.ConversationID != "" {
			cid = wo.ConversationID
		}
		if cid == "" {
			cid = "default"
		}
		// 工具结果落 messages（kind=tool_result），供后续 step_open 组装回灌。
		m.materialized = append(m.materialized, protocol.StorePayload{
			ConversationID: cid, Work: call.Frame.Work, TaskID: taskID, Role: "tool", Kind: "tool_result",
			Content: p.Text, Meta: fmt.Sprintf(`{"call_id":%q,"phase":%q}`, modelID, p.Phase),
		})
		terminal := m.isTerminalWork(call.Frame.Work)
		m.mu.Unlock()
		itemID := fmt.Sprintf("rmsg-%d", n)
		// 模拟真实 session：终态补报入账后按 each 策略唤醒 agent；work 已终态只入账不唤醒。
		if p.Final && !terminal {
			m.notifyResume(call.Frame.Work, "report", itemID)
		}
		return call.Reply(map[string]any{
			"status": "recorded", "item_id": itemID, "seq": int64(100 + n), "ledgered": true,
		})
	})
	e.handle("work_get", func(_ context.Context, call *spv2.Call) error {
		var req struct {
			Work string `msgpack:"work"`
		}
		_ = call.Frame.DecodeBody(&req)
		m.noteWork("work_get", call.Frame.Work)
		m.mu.Lock()
		entry := m.workEntry
		m.mu.Unlock()
		if entry == "" {
			entry = "stub-boss"
		}
		return call.Reply(map[string]any{
			"work": spv2.Work{
				ID: req.Work, Root: req.Work, Class: spv2.ClassRequest, Status: spv2.WorkRunning,
				Owner: spv2.ServiceRef(entry), Agent: spv2.AgentRef("reasoner"), Entry: spv2.ServiceRef(entry),
			},
			"remaining": spv2.Remaining{ToolCalls: 49},
		})
	})
}

func (m *stubMemory) URL() string { return m.url }

func (m *stubMemory) setReasonerURL(u string) {
	m.mu.Lock()
	m.reasonerURL = u
	m.mu.Unlock()
}

// notifyResume 模拟真实 session 的唤醒：异步向 reasoner 发一帧 resume（best-effort）。
// 异步发送避免与「reasoner 正在等本替身的回执」互锁；失败只忽略（对账兜底语义）。
func (m *stubMemory) notifyResume(work, kind, item string) {
	m.mu.Lock()
	url := m.reasonerURL
	name := m.name
	m.mu.Unlock()
	if url == "" {
		return
	}
	if name == "" {
		name = "session"
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// 严格模式下 reasoner 验 hello：以本替身的服务名签名（名册里注册的公钥与之一致）。
		// 名册广播是异步的，所以经共享助手等「对端名册里出现该身份」再发帧：等不到就放弃
		// 这一帧（best-effort，对账兜底语义不变），而不是发一条注定被 fail-closed 拒的连接。
		c, err := authtest.DialUntilKnownCtx(ctx, func() (*spv2.Client, error) {
			c, err := spv2.Dial(ctx, url, spv2.WithHelloAuthSigner(testSigner(name)))
			if err != nil {
				return nil, err
			}
			hctx, hcancel := context.WithTimeout(ctx, 5*time.Second)
			defer hcancel()
			if _, herr := c.Hello(hctx, spv2.ServiceRef(name), spv2.ServiceRef("reasoner")); herr != nil {
				_ = c.Close()
				return nil, herr
			}
			return c, nil
		})
		if err != nil {
			return
		}
		defer c.Close()
		// 来源用本替身的服务名（热改会话名后须与 reasoner 的 sessionName 一致）。
		call, err := spv2.NewCall(work, spv2.ServiceRef(name), spv2.ServiceRef("reasoner"), "resume",
			protocol.ResumePayload{Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}, Phase: "reason"})
		if err != nil {
			return
		}
		_, _ = c.Call(ctx, call)
	}()
}

// setContextOverride 让 context 直接回这组消息（nil = 走默认注入逻辑）。
func (m *stubMemory) setContextOverride(msgs []protocol.LLMMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.contextOverride = append([]protocol.LLMMessage(nil), msgs...)
}

// setTask 设置随 context 带回的任务（nil = 没有当前任务）。
func (m *stubMemory) setTask(t *protocol.Task) {
	m.mu.Lock()
	m.task = t
	m.mu.Unlock()
}

// Finished 返回收到的 task_finish（任务完结）。
func (m *stubMemory) Finished() []protocol.TaskFinishPayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.TaskFinishPayload, len(m.finished))
	copy(out, m.finished)
	return out
}

// Renamed 返回收到的 task_rename（任务改名）。
func (m *stubMemory) Renamed() []protocol.TaskRenamePayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.TaskRenamePayload, len(m.renamed))
	copy(out, m.renamed)
	return out
}

// Stores 返回已收到的 store 请求快照（reasoner 主动发来的；不含 step_commit 落账）。
func (m *stubMemory) Stores() []protocol.StorePayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.StorePayload, len(m.stores))
	copy(out, m.stores)
	return out
}

// AllRecords 返回 reasoner store + step_commit/report_result 落账的全部消息记录
// （静默文本等由 step_commit 落账，断言「文字留在记录里」时要看这份）。
func (m *stubMemory) AllRecords() []protocol.StorePayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.StorePayload, 0, len(m.stores)+len(m.materialized))
	out = append(out, m.stores...)
	out = append(out, m.materialized...)
	return out
}

// Recalls 返回已收到的 recall 次数。
func (m *stubMemory) Recalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recalls
}

// RecallContexts 返回 context 请求对应的 work_open 投影（断言任务名 / 会话 / boss 已托管）。
func (m *stubMemory) RecallContexts() []protocol.TaskContext {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.TaskContext, 0, len(m.contexts))
	for _, req := range m.contexts {
		wo := m.workOpens[req.Work]
		out = append(out, protocol.TaskContext{
			ConversationID: wo.ConversationID,
			TaskName:       wo.TaskName,
			Boss:           wo.Boss,
		})
	}
	return out
}

// WorkOpens 返回收到的 work_open 请求（按 work 取最新；断言任务名 / boss）。
func (m *stubMemory) WorkOpens() map[string]protocol.WorkOpenPayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]protocol.WorkOpenPayload, len(m.workOpens))
	for k, v := range m.workOpens {
		out[k] = v
	}
	return out
}

// TriggerCompletes 返回收到的 trigger_complete 请求。
func (m *stubMemory) TriggerCompletes() []protocol.TriggerCompletePayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.TriggerCompletePayload(nil), m.triggerCompletes...)
}

// Notes 返回已收到的 note（复盘写回的经验）快照。
func (m *stubMemory) Notes() []protocol.NotePayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.NotePayload, len(m.notes))
	copy(out, m.notes)
	return out
}

// Publishes 返回已收到的 publish_session（共享库的会话摘要）快照。
func (m *stubMemory) Publishes() []protocol.PublishSessionPayload {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]protocol.PublishSessionPayload, len(m.publishes))
	copy(out, m.publishes)
	return out
}

// fireResume 把组装好的上下文发给 reasoner（from=session → 触发完全启动）。
// work 沿用 recall 的 trace，整条链仍是同一个工作号。

// A2AQueueLen 返回某 work 上尚未领取的消息数。
func (m *stubMemory) A2AQueueLen(work string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.a2aQueue[work])
}

// A2AClaimedCount 返回已 claim 未 ack 的消息数。
func (m *stubMemory) A2AClaimedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.a2aClaimed)
}

// SetA2AClaimError 让 message_claim 直接回 internal 错误（测 claim 失败指标/降级可见性）。
func (m *stubMemory) SetA2AClaimError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.a2aClaimErr = err
}

// SetA2APostError 让 message_post 直接回 internal 错误（测入队失败可见，不假成功）。
func (m *stubMemory) SetA2APostError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.a2aPostErr = err
}

// seedWork 直接登记一个 work（测试装配用：直接 fire resume 的用例不经 work_open）。
func (m *stubMemory) seedWork(work, cid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workOpens[work] = protocol.WorkOpenPayload{Work: work, ConversationID: cid, Boss: "stub-boss"}
}
