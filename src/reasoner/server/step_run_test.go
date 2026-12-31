package server

// stepRun（无状态单步处理器）的行为测试：真 reasoner 实例 + 真 WS 替身。
//
// 替身沿用 tests/memory_stub_test.go 的记忆服务桩形状，扩展出 step_open / step_commit /
// wake / trigger_complete / report_result / work_get 等单步账本方法。测试放在本包
// （而不是 tests 包）：「处理完后 Server 上不存在任何会话表项」要用同包断言。
//
// 覆盖：正常一步（异步派发帧头 + 零内存状态）、同步工具执行与补报（含失败）、
// 最终文本（交付幂等键 / 静默 / 缺判定停车）、deliver / redispatch 阶段不调模型、
// 未认领与围栏冲突零副作用、experience 缺席降级、模型失败 stalled 不重试、
// 实况唯一责任点（声明 progress 才推；异步结果不由 reasoner 推 tool_result）。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/spv2"
)

// ---------- 设置中心替身（最小：register / roster 广播 / report / heartbeat） ----------

type stepCenter struct {
	mu    sync.Mutex
	cards map[string]protocol.ServiceCard
	rev   int64
	conns map[string]*spv2.Call
	url   string
}

func startStepCenter(t *testing.T) *stepCenter {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1",
		Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "list_settings", Shape: spv2.ShapeCall},
			{Name: "report", Shape: spv2.ShapeCall},
			{Name: "report_setting", Shape: spv2.ShapeCall},
			{Name: "heartbeat", Shape: spv2.ShapeEvent},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &stepCenter{cards: map[string]protocol.ServiceCard{}, conns: map[string]*spv2.Call{}}
	srv.Handle("register", func(_ context.Context, call *spv2.Call) error {
		var reg protocol.RegisterPayload
		if err := call.Frame.DecodeBody(&reg); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		c.mu.Lock()
		c.cards[reg.Name] = reg.Card()
		c.conns[reg.Name] = call
		roster := c.rosterLocked()
		targets := make([]*spv2.Call, 0, len(c.conns))
		for _, conn := range c.conns {
			targets = append(targets, conn)
		}
		c.mu.Unlock()
		if err := call.Reply(roster); err != nil {
			return err
		}
		for _, conn := range targets {
			_ = conn.SendEvent("roster", roster)
		}
		return nil
	})
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.ReplyError(spv2.CodeNotFound, "unknown action: list_settings", false, nil)
	})
	srv.Handle("report", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"status": "ok"})
	})
	srv.Handle("report_setting", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"status": "ok"})
	})
	srv.Handle("heartbeat", func(context.Context, *spv2.Call) error { return nil })
	http := httptest.NewServer(srv.Handler())
	t.Cleanup(http.Close)
	c.url = "ws" + strings.TrimPrefix(http.URL, "http") + "/spv2"
	t.Cleanup(registerAuthCenter(c))
	return c
}

// enrollIdentity 把测试身份的验签公钥放进名册：已有名片保留地址与 method，只补公钥
// （strict 下被测 reasoner 要用它验该身份的 hello）。登记后广播一次名册。
func (c *stepCenter) enrollIdentity(name, pubkey string) {
	c.mu.Lock()
	card, ok := c.cards[name]
	if !ok {
		card = protocol.ServiceCard{Name: name, Addr: "ws://127.0.0.1:1/spv2", Description: name + " 测试身份"}
	}
	card.Pubkey = pubkey
	c.cards[name] = card
	roster := c.rosterLocked()
	conns := make([]*spv2.Call, 0, len(c.conns))
	for _, conn := range c.conns {
		conns = append(conns, conn)
	}
	c.mu.Unlock()
	for _, conn := range conns {
		_ = conn.SendEvent("roster", roster)
	}
}

func (c *stepCenter) rosterLocked() protocol.RosterPayload {
	services := make([]protocol.ServiceCard, 0, len(c.cards))
	for _, card := range c.cards {
		services = append(services, card)
	}
	// 在锁内给本次发布编号。解锁后并发发送，旧广播可能晚于新名册到达。
	c.rev++
	return protocol.RosterPayload{Services: services, Revision: c.rev}
}

// register 把一个替身端点注册进中心。
func (c *stepCenter) register(t *testing.T, name, addr string, methods []spv2.Method) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := spv2.Dial(ctx, c.url)
	if err != nil {
		t.Fatalf("%s 注册拨号失败: %v", name, err)
	}
	defer conn.Close()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{Name: name, Addr: addr, Description: name + " 测试替身", Methods: methods, Pubkey: testPubkey(name)})
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	if err := conn.CallDecode(ctx, call, &roster); err != nil {
		t.Fatalf("%s 注册失败: %v", name, err)
	}
}

// stepEndpoint 起一个最小 SPv2 服务端（Actor = 自己的名字）。
func stepEndpoint(t *testing.T, name string, methods ...spv2.Method) (*spv2.Server, string) {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "stub/1", Methods: methods, Limits: spv2.Limits{MaxBody: 4 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	http := httptest.NewServer(srv.Handler())
	t.Cleanup(http.Close)
	return srv, "ws" + strings.TrimPrefix(http.URL, "http") + "/spv2"
}

// ---------- 会话服务替身（单步账本方法） ----------

type stepSyncReport struct {
	Payload protocol.AsyncResultPayload
	CallID  string
	From    spv2.Ref
	Work    string
}

// stepHistoryEntry 是 history 替身回执里的一条消息（role/kind/content/meta）。
type stepHistoryEntry struct {
	Role    string
	Kind    string
	Content string
	Meta    string
}

// stepSessionFrame 是替身收到的一帧的帧头摘要（方法名 + 能力令牌），
// 用来断言「账本类调用不带 cap」「派发帧原样带上 cap」（第四步 D3-2）。
// 令牌是凭据：这里只在测试进程内比较，不打印到任何持久化材料。
type stepSessionFrame struct {
	Method string
	Cap    string
}

type stepSessionStub struct {
	mu             sync.Mutex
	openResp       protocol.StepOpenResponse
	openErrCode    string // "conflict" → step_open 回 conflict
	commitErrCode  string // "conflict" → step_commit 回 conflict
	toolLimit      bool
	remaining      any
	queryWork      string
	omitBalance    bool
	prepaid        map[string]bool // 恢复前已扣过的工具调用
	permitReply    func(string) (string, string)
	commitOverride *protocol.StepCommitResponse
	entry          string             // work_get 回执里的入口
	owner          string             // work_get 回执里的归属方（空 = 同 entry）
	latestWork     string             // work_latest 回执的 work（空 = w-step）
	latestItem     string             // work_latest 回执的 item（空 = msg-1）
	workStatus     string             // work_get 回执里 work 的状态（空 = running）
	taskStatus     string             // task_list 回执里目标任务的状态（空 = active）
	historyEntries []stepHistoryEntry // history 回执（空 = 无消息）

	opens     []protocol.StepOpenRequest
	commits   []protocol.StepCommitRequest
	stores    []protocol.StorePayload
	completes []protocol.TriggerCompletePayload
	wakes     []protocol.WakePayload
	reports   []stepSyncReport
	charges   []spv2.Charge
	statuses  []string
	finished  []protocol.TaskFinishPayload
	renamed   []protocol.TaskRenamePayload
	controls  []protocol.CallControlPayload
	workGets  int
	taskLists int
	histories int
	frames    []stepSessionFrame
}

// stepSessionSnap 是替身收到的请求快照（不含锁，可安全按值传递）。
type stepSessionSnap struct {
	opens     []protocol.StepOpenRequest
	commits   []protocol.StepCommitRequest
	stores    []protocol.StorePayload
	completes []protocol.TriggerCompletePayload
	wakes     []protocol.WakePayload
	reports   []stepSyncReport
	charges   []spv2.Charge
	statuses  []string
	finished  []protocol.TaskFinishPayload
	renamed   []protocol.TaskRenamePayload
	controls  []protocol.CallControlPayload
	workGets  int
	taskLists int
	histories int
	frames    []stepSessionFrame
}

func (m *stepSessionStub) snapshot() stepSessionSnap {
	m.mu.Lock()
	defer m.mu.Unlock()
	return stepSessionSnap{
		opens:     append([]protocol.StepOpenRequest(nil), m.opens...),
		commits:   append([]protocol.StepCommitRequest(nil), m.commits...),
		stores:    append([]protocol.StorePayload(nil), m.stores...),
		completes: append([]protocol.TriggerCompletePayload(nil), m.completes...),
		wakes:     append([]protocol.WakePayload(nil), m.wakes...),
		reports:   append([]stepSyncReport(nil), m.reports...),
		charges:   append([]spv2.Charge(nil), m.charges...),
		statuses:  append([]string(nil), m.statuses...),
		finished:  append([]protocol.TaskFinishPayload(nil), m.finished...),
		renamed:   append([]protocol.TaskRenamePayload(nil), m.renamed...),
		controls:  append([]protocol.CallControlPayload(nil), m.controls...),
		workGets:  m.workGets,
		taskLists: m.taskLists,
		histories: m.histories,
		frames:    append([]stepSessionFrame(nil), m.frames...),
	}
}

// noteFrame 记下这一次调用的方法名与帧头能力令牌（调用方不持锁）。
func (m *stepSessionStub) noteFrame(method string, call *spv2.Call) {
	m.mu.Lock()
	m.frames = append(m.frames, stepSessionFrame{Method: method, Cap: call.Frame.Cap})
	m.mu.Unlock()
}

// capsOf 取替身收到的某个方法的全部帧头令牌（按到达顺序）。
func capsOf(frames []stepSessionFrame, method string) []string {
	var out []string
	for _, f := range frames {
		if f.Method == method {
			out = append(out, f.Cap)
		}
	}
	return out
}

func startStepSession(t *testing.T, c *stepCenter, name, entry string) *stepSessionStub {
	t.Helper()
	m := &stepSessionStub{openResp: stepReasonOpen(), entry: entry, remaining: spv2.Remaining{ToolCalls: 49}}
	methods := []spv2.Method{
		{Name: "step_open", Shape: spv2.ShapeCall},
		{Name: "step_commit", Shape: spv2.ShapeCall},
		{Name: "store", Shape: spv2.ShapeCall},
		{Name: "trigger_complete", Shape: spv2.ShapeCall},
		{Name: "wake", Shape: spv2.ShapeCall},
		{Name: "report_result", Shape: spv2.ShapeCall},
		{Name: "lease_charge", Shape: spv2.ShapeCall},
		{Name: "work_update", Shape: spv2.ShapeCall},
		{Name: "work_get", Shape: spv2.ShapeCall},
		{Name: "work_latest", Shape: spv2.ShapeCall},
		{Name: "call_control", Shape: spv2.ShapeCall},
		{Name: "task_finish", Shape: spv2.ShapeCall},
		{Name: "task_rename", Shape: spv2.ShapeCall},
		{Name: "task_list", Shape: spv2.ShapeCall},
		{Name: "history", Shape: spv2.ShapeCall},
	}
	srv, url := stepEndpoint(t, name, methods...)
	srv.Handle("step_open", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("step_open", call)
		var req protocol.StepOpenRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		m.opens = append(m.opens, req)
		resp, errCode := m.openResp, m.openErrCode
		m.mu.Unlock()
		if errCode != "" {
			return call.ReplyError(errCode, "认领冲突（测试注入）", false, nil)
		}
		return call.Reply(resp)
	})
	srv.Handle("step_commit", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("step_commit", call)
		var req protocol.StepCommitRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		m.commits = append(m.commits, req)
		override, errCode := m.commitOverride, m.commitErrCode
		toolLimit := m.toolLimit
		m.mu.Unlock()
		if toolLimit && req.Outcome.Calls != nil {
			return call.ReplyError(spv2.CodeResourceExhausted, "预算不足", true, map[string]any{"tool_calls": 0})
		}
		if errCode != "" {
			return call.ReplyError(errCode, "提交失败（测试注入）", spv2.RetryableByCode(errCode), nil)
		}
		if override != nil {
			return call.Reply(*override)
		}
		// 默认回执与真实 session 同形：calls 逐个开账（state=new）；final 非静默带交付意图。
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
				Payload:   protocol.DeliverPayload{Text: f.Text, ConversationID: "c1", TaskID: "task-1"},
			}
		}
		return call.Reply(resp)
	})
	srv.Handle("store", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("store", call)
		var p protocol.StorePayload
		_ = call.Frame.DecodeBody(&p)
		m.mu.Lock()
		m.stores = append(m.stores, p)
		n := len(m.stores)
		m.mu.Unlock()
		return call.Reply(protocol.StoreResult{ItemID: fmt.Sprintf("item-%d", n), Seq: int64(n)})
	})
	srv.Handle("trigger_complete", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("trigger_complete", call)
		var p protocol.TriggerCompletePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		m.completes = append(m.completes, p)
		m.mu.Unlock()
		return call.Reply(protocol.TriggerCompleteResult{Completed: true})
	})
	srv.Handle("wake", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("wake", call)
		var p protocol.WakePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		m.wakes = append(m.wakes, p)
		m.mu.Unlock()
		return call.Reply(protocol.WakeResult{Pending: true})
	})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("report_result", call)
		var p protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		m.reports = append(m.reports, stepSyncReport{Payload: p, CallID: call.Frame.CallID, From: call.Frame.From, Work: call.Frame.Work})
		n := len(m.reports)
		m.mu.Unlock()
		return call.Reply(map[string]any{
			"status": "recorded", "item_id": fmt.Sprintf("rmsg-%d", n), "seq": int64(100 + n), "ledgered": true,
		})
	})
	srv.Handle("lease_charge", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("lease_charge", call)
		var req struct {
			Work    string      `msgpack:"work"`
			Delta   spv2.Charge `msgpack:"delta"`
			ClaimID string      `msgpack:"claim_id"`
		}
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		if req.ClaimID == "" || !m.prepaid[call.Frame.CallID] {
			m.charges = append(m.charges, req.Delta)
		}
		permitReply := m.permitReply
		balance := m.remaining
		if m.omitBalance {
			balance = nil
		}
		m.mu.Unlock()
		id := call.Frame.CallID
		if id != "" && permitReply != nil {
			var code string
			id, code = permitReply(id)
			if code != "" {
				return call.ReplyError(code, "测试许可响应", false, nil)
			}
		}
		return call.Reply(map[string]any{"remaining": balance, "call_id": id})
	})
	srv.Handle("work_update", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("work_update", call)
		var req struct {
			Work   string `msgpack:"work"`
			Status string `msgpack:"status"`
		}
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		m.statuses = append(m.statuses, req.Status)
		m.mu.Unlock()
		return call.Reply(map[string]any{"status": req.Status})
	})
	srv.Handle("work_get", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("work_get", call)
		var req struct {
			Work string `msgpack:"work"`
		}
		_ = call.Frame.DecodeBody(&req)
		m.mu.Lock()
		m.workGets++
		balance := m.remaining
		if m.queryWork != "" {
			req.Work = m.queryWork
		}
		entry, owner, status := m.entry, m.owner, m.workStatus
		m.mu.Unlock()
		if owner == "" {
			owner = entry
		}
		if status == "" {
			status = spv2.WorkRunning
		}
		return call.Reply(map[string]any{
			"work": spv2.Work{
				ID: req.Work, Root: req.Work, Class: spv2.ClassRequest, Status: status,
				Owner: spv2.ServiceRef(owner), Agent: spv2.AgentRef("reasoner"), Entry: spv2.ServiceRef(entry),
			},
			"remaining": balance,
		})
	})
	srv.Handle("work_latest", func(_ context.Context, call *spv2.Call) error {
		m.mu.Lock()
		work, item := m.latestWork, m.latestItem
		m.mu.Unlock()
		if work == "" {
			work = "w-step"
		}
		if item == "" {
			item = "msg-1"
		}
		return call.Reply(map[string]any{"work": work, "item": item})
	})
	srv.Handle("call_control", func(_ context.Context, call *spv2.Call) error {
		var p protocol.CallControlPayload
		_ = call.Frame.DecodeBody(&p)
		m.mu.Lock()
		m.controls = append(m.controls, p)
		m.mu.Unlock()
		return call.Reply(protocol.CallControlResult{ID: p.ID, ControlID: p.ControlID, Observe: "closed", Exec: "cancelled"})
	})
	srv.Handle("task_finish", func(_ context.Context, call *spv2.Call) error {
		var p protocol.TaskFinishPayload
		_ = call.Frame.DecodeBody(&p)
		m.mu.Lock()
		m.finished = append(m.finished, p)
		m.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	srv.Handle("task_rename", func(_ context.Context, call *spv2.Call) error {
		var p protocol.TaskRenamePayload
		_ = call.Frame.DecodeBody(&p)
		m.mu.Lock()
		m.renamed = append(m.renamed, p)
		m.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	srv.Handle("task_list", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("task_list", call)
		m.mu.Lock()
		m.taskLists++
		status := m.taskStatus
		m.mu.Unlock()
		if status == "" {
			status = "active"
		}
		return call.Reply(map[string]any{
			"tasks": []protocol.Task{{ID: "task-1", ConversationID: "c1", Name: "测试任务", Status: status}},
		})
	})
	srv.Handle("history", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("history", call)
		m.mu.Lock()
		m.histories++
		entries := append([]stepHistoryEntry(nil), m.historyEntries...)
		m.mu.Unlock()
		msgs := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			msgs = append(msgs, map[string]any{"role": e.Role, "kind": e.Kind, "content": e.Content, "meta": e.Meta})
		}
		return call.Reply(map[string]any{"conversation_id": "c1", "messages": msgs})
	})
	c.register(t, name, url, srv.Card().Methods)
	return m
}

// stepReasonOpen 是默认 step_open 回执：认领成功、phase=reason、带基座上下文。
func stepReasonOpen() protocol.StepOpenResponse {
	return protocol.StepOpenResponse{
		Claimed: true, ClaimID: "claim-1", LeaseUntil: "2099-01-01T00:00:00Z",
		Phase: "reason", Scope: "task",
		Context: &protocol.ContextResponse{
			Schema: "context/2",
			Messages: []protocol.LLMMessage{
				{Role: "system", Content: "当前任务：《测试任务》（id=task-1）。"},
				{Role: "user", Content: "跑个命令"},
			},
			Task: protocol.Task{ID: "task-1", Name: "测试任务", ConversationID: "c1", Status: "active"},
			Work: protocol.WorkView{ID: "w-step", Task: "task-1", Status: "running", Agent: "reasoner", Entry: "portal"},
		},
	}
}

// ---------- 入口替身（deliver / progress） ----------

type stepDeliverRec struct {
	Payload protocol.DeliverPayload
	IdemKey string
	From    spv2.Ref
	Cap     string
}

type stepPortalStub struct {
	mu       sync.Mutex
	delivers []stepDeliverRec
	progress []payloads.ProgressPayload
}

func (p *stepPortalStub) snapshot() ([]stepDeliverRec, []payloads.ProgressPayload) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]stepDeliverRec(nil), p.delivers...), append([]payloads.ProgressPayload(nil), p.progress...)
}

func startStepPortal(t *testing.T, c *stepCenter, declaresProgress bool) *stepPortalStub {
	t.Helper()
	p := &stepPortalStub{}
	methods := []spv2.Method{{Name: "deliver", Shape: spv2.ShapeCall}}
	if declaresProgress {
		methods = append(methods, spv2.Method{Name: "progress", Shape: spv2.ShapeCall})
	}
	srv, url := stepEndpoint(t, "portal", methods...)
	srv.Handle("deliver", func(_ context.Context, call *spv2.Call) error {
		var dp protocol.DeliverPayload
		_ = call.Frame.DecodeBody(&dp)
		p.mu.Lock()
		p.delivers = append(p.delivers, stepDeliverRec{Payload: dp, IdemKey: call.Frame.IdempotencyKey, From: call.Frame.From, Cap: call.Frame.Cap})
		p.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	// progress handler 始终挂着：名片不声明时 reasoner 不该来打（来了会被记录，断言可见）。
	srv.Handle("progress", func(_ context.Context, call *spv2.Call) error {
		var pp payloads.ProgressPayload
		_ = call.Frame.DecodeBody(&pp)
		p.mu.Lock()
		p.progress = append(p.progress, pp)
		p.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	c.register(t, "portal", url, srv.Card().Methods)
	return p
}

// ---------- 工具替身 ----------

type stepToolStub struct {
	beforeReply func(context.Context, string)
	mu          sync.Mutex
	frames      []spv2.Frame
	errMsg      string
}

func (ts *stepToolStub) framesSnapshot() []spv2.Frame {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]spv2.Frame(nil), ts.frames...)
}

func (ts *stepToolStub) setError(msg string) {
	ts.mu.Lock()
	ts.errMsg = msg
	ts.mu.Unlock()
}

// startStepAsyncTool 是「受理即回执」的异步工具（long_running）。
func startStepAsyncTool(t *testing.T, c *stepCenter) *stepToolStub {
	t.Helper()
	ts := &stepToolStub{}
	srv, url := stepEndpoint(t, "worker", spv2.Method{
		Name: "run", Shape: spv2.ShapeCall, Tool: true, LongRunning: true, Idempotent: true, IdempotencyTTLMS: 3600000,
		Input: map[string]any{"type": "object", "description": "{command}"},
	})
	srv.Handle("run", func(ctx context.Context, call *spv2.Call) error {
		ts.mu.Lock()
		ts.frames = append(ts.frames, call.Frame)
		before := ts.beforeReply
		ts.mu.Unlock()
		if before != nil {
			before(ctx, call.Frame.CallID)
		}
		return call.Reply(map[string]any{"item_id": "job-1", "phase": "queued"})
	})
	c.register(t, "worker", url, srv.Card().Methods)
	return ts
}

// startStepSyncTool 是同步工具（未声明 long_running）。
func startStepSyncTool(t *testing.T, c *stepCenter) *stepToolStub {
	t.Helper()
	ts := &stepToolStub{}
	srv, url := stepEndpoint(t, "files", spv2.Method{
		Name: "save", Shape: spv2.ShapeCall, Tool: true,
		Input: map[string]any{"type": "object", "description": "{path, content}"},
	})
	srv.Handle("save", func(_ context.Context, call *spv2.Call) error {
		ts.mu.Lock()
		ts.frames = append(ts.frames, call.Frame)
		errMsg := ts.errMsg
		ts.mu.Unlock()
		if errMsg != "" {
			return call.ReplyError(spv2.CodeInternal, errMsg, false, nil)
		}
		return call.Reply(map[string]any{"ok": true, "path": "a.txt"})
	})
	c.register(t, "files", url, srv.Card().Methods)
	return ts
}

// ---------- 环境 ----------

type stepEnv struct {
	center *stepCenter
	s      *Server
	fake   *llm.Fake
	sess   *stepSessionStub
	portal *stepPortalStub
	worker *stepToolStub
	files  *stepToolStub
}

type stepEnvOpts struct {
	client       llm.Client // 非 nil 时替代 Fake（模型失败注入）
	sessionName  string     // 空 = session
	noExperience bool       // 不注册 experience（软依赖缺席）
	noProgress   bool       // 入口名片不声明 progress
	reflect      bool
}

func startStepEnv(t *testing.T, opts stepEnvOpts) *stepEnv {
	t.Helper()
	c := startStepCenter(t)
	sessionName := opts.sessionName
	if sessionName == "" {
		sessionName = "session"
	}
	env := &stepEnv{fake: &llm.Fake{}, center: c}
	env.sess = startStepSession(t, c, sessionName, "portal")
	env.portal = startStepPortal(t, c, !opts.noProgress)
	env.worker = startStepAsyncTool(t, c)
	env.files = startStepSyncTool(t, c)
	if !opts.noExperience {
		srv, url := stepEndpoint(t, "experience", spv2.Method{Name: "inject", Shape: spv2.ShapeCall})
		srv.Handle("inject", func(_ context.Context, call *spv2.Call) error {
			return call.Reply(payloads.InjectResult{Core: []string{"固定核心记忆"}})
		})
		c.register(t, "experience", url, srv.Card().Methods)
	}
	var client llm.Client = env.fake
	if opts.client != nil {
		client = opts.client
	}
	env.s = New(strictTestConfig(t, Config{
		Name: "reasoner", Listen: "127.0.0.1:0", Center: c.url,
		HeartbeatInterval: 100 * time.Millisecond, Session: sessionName,
		LLM: client, SecretFile: "-", Reflect: opts.reflect,
	}), log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	if err := env.s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.s.Shutdown)
	return env
}

// runStep 驱动一次单步（内部入口；resume 切换前测试直接打这里）。
func runStep(t *testing.T, s *Server) (map[string]any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return s.stepRun(ctx, "w-step", protocol.Trigger{Kind: "user", Item: "msg-1"})
}

// assertNoStepState 是结构门禁（M2 S2-3）：Server 上不得存在任何 map / channel /
// slice 字段——按会话索引的跨请求状态（黑板 / 异步登记 / 停手 / 会话信号量）已整体
// 删除，单步内需要的并发限制用随请求生灭的信号量。这比旧「处理完后各表为空」更强：
// 表本身不存在，黑板无法回潮。递归检查值类型结构体字段（cfg / 锁），指针与接口不深入
// （服务骨架的连接 / 名册基础设施不是会话状态）。
func assertNoStepState(t *testing.T, s *Server) {
	t.Helper()
	var walk func(typ reflect.Type, path string)
	walk = func(typ reflect.Type, path string) {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name := path + f.Name
			switch f.Type.Kind() {
			case reflect.Map, reflect.Chan, reflect.Slice:
				t.Fatalf("Server 存在跨请求状态字段 %s（%s）：无状态单步不得持有会话内存项", name, f.Type)
			case reflect.Struct:
				walk(f.Type, name+".")
			}
		}
	}
	walk(reflect.TypeOf(s).Elem(), "")
}

// waitFor 轮询等待条件成立（Fire 是异步的，状态推进 / 实况要有确定性锚点）。
func waitFor(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", msg)
}

func activeStepCount(s *Server) int {
	s.stepMu.Lock()
	defer s.stepMu.Unlock()
	return s.stepActive
}

func hasStatus(statuses []string, want string) bool {
	for _, st := range statuses {
		if st == want {
			return true
		}
	}
	return false
}

func progressKinds(list []payloads.ProgressPayload) map[string]int {
	out := map[string]int{}
	for _, p := range list {
		out[p.Kind]++
	}
	return out
}

func stepToolCall(name, args string) llm.ToolCall {
	return llm.ToolCall{ID: "tc-" + name, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args}}
}

// ---------- 用例 ----------

// TestStepRunAsyncDispatchAndStateless：正常一步（异步工具）——step_open → 模型 →
// step_commit(calls) → 派发帧带正确帧头；reasoner 零内存会话状态、零 tool_result 实况。
func TestStepRunAsyncDispatchAndStateless(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Reasoning: "先跑个命令",
		ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	if len(snap.opens) != 1 || snap.opens[0].Work != "w-step" || snap.opens[0].Trigger.Kind != "user" || snap.opens[0].Trigger.Item != "msg-1" {
		t.Fatalf("step_open 请求不符: %+v", snap.opens)
	}
	if len(snap.commits) != 1 || snap.commits[0].ClaimID != "claim-1" || snap.commits[0].Outcome.Calls == nil {
		t.Fatalf("step_commit 请求不符: %+v", snap.commits)
	}
	tc := snap.commits[0].Outcome.Calls.ToolCalls[0]
	if tc.Name != "worker__run" || tc.Wake != "each" || tc.Sync || len(tc.Input) == 0 {
		t.Fatalf("工具调用项不符（wake/sync/input）: %+v", tc)
	}
	frames := env.worker.framesSnapshot()
	if len(frames) != 1 {
		t.Fatalf("异步工具应被派发一次: %d", len(frames))
	}
	f := frames[0]
	if f.CallID != "call-1" || f.IdempotencyKey != "call-1" || f.ReportTo == nil || f.ReportTo.ID != "session" || f.Work != "w-step" {
		t.Fatalf("派发帧头不符: call_id=%q idem=%q report_to=%+v work=%q", f.CallID, f.IdempotencyKey, f.ReportTo, f.Work)
	}
	var run protocol.ShellRunPayload
	if err := f.DecodeBody(&run); err != nil || run.Command != "echo hi" {
		t.Fatalf("派发载荷未透传: %+v err=%v", run, err)
	}
	// 思考落账：确定性幂等键 (work, trigger, 序号)。
	foundReasoning := false
	for _, sp := range snap.stores {
		if sp.Kind == "reasoning" && sp.Content == "先跑个命令" {
			foundReasoning = true
			if sp.ClientItemID != "step:w-step:user:msg-1:0" {
				t.Fatalf("思考幂等键不符: %q", sp.ClientItemID)
			}
		}
		if sp.Kind == "tool_result" {
			t.Fatalf("异步调用不得由 reasoner 落 tool_result: %+v", sp)
		}
	}
	if !foundReasoning {
		t.Fatal("思考轨迹未落账")
	}
	if len(snap.reports) != 0 {
		t.Fatalf("异步调用不由 reasoner 补报: %+v", snap.reports)
	}
	if len(snap.charges) != 1 || snap.charges[0].ToolCalls != 1 {
		t.Fatalf("执行前应扣一次工具租约: %+v", snap.charges)
	}
	waitFor(t, "work 记 waiting", func() bool { return hasStatus(env.sess.snapshot().statuses, "waiting") })
	// 实况：reasoning 与 tool_call 经唯一责任点；异步结果不由 reasoner 推 tool_result。
	waitFor(t, "实况到达", func() bool {
		_, prog := env.portal.snapshot()
		k := progressKinds(prog)
		return k["reasoning"] >= 1 && k["tool_call"] >= 1
	})
	_, prog := env.portal.snapshot()
	if progressKinds(prog)["tool_result"] != 0 {
		t.Fatalf("异步工具结果不得由 reasoner 推实况: %+v", prog)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunSyncToolExecutesAndReports：同步工具在本步内执行，用同一个 report_result
// 入账（帧头带 call_id、来源 reasoner、final=true、report_seq=1）；tool_result 实况经唯一责任点。
func TestStepRunSyncToolExecutesAndReports(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("files__save", `{"path":"a.txt","content":"x"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	if tc := snap.commits[0].Outcome.Calls.ToolCalls[0]; !tc.Sync {
		t.Fatalf("名册未声明 long_running 的工具应标 sync: %+v", tc)
	}
	if len(env.files.framesSnapshot()) != 1 {
		t.Fatal("同步工具应在本步内被执行")
	}
	if len(snap.reports) != 1 {
		t.Fatalf("同步结果应经 report_result 入账一次: %+v", snap.reports)
	}
	r := snap.reports[0]
	if r.CallID != "call-1" || r.From.ID != "reasoner" || r.Work != "w-step" {
		t.Fatalf("补报帧头不符: %+v", r)
	}
	if !r.Payload.Final || r.Payload.Phase != "done" || r.Payload.ReportSeq != 1 || r.Payload.ReportID == "" {
		t.Fatalf("补报应为终态 done（report_id 一次、seq 从 1）: %+v", r.Payload)
	}
	if r.Payload.ItemID != "call-1" || !strings.Contains(r.Payload.Text, "a.txt") {
		t.Fatalf("补报句柄 / 文本不符: %+v", r.Payload)
	}
	// 全部同步：没有在途异步调用，不记 waiting。
	if hasStatus(snap.statuses, "waiting") {
		t.Fatalf("同步调用不应记 waiting: %v", snap.statuses)
	}
	waitFor(t, "tool_result 实况", func() bool {
		_, prog := env.portal.snapshot()
		return progressKinds(prog)["tool_result"] >= 1
	})
	assertNoStepState(t, env.s)
}

// TestStepRunSyncToolFailureReportsFailed：同步工具出错也要补报 failed（不让调用悬挂）。
func TestStepRunSyncToolFailureReportsFailed(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.files.setError("磁盘满了")
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("files__save", `{"path":"a.txt"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	if len(snap.reports) != 1 {
		t.Fatalf("出错也必须补报: %+v", snap.reports)
	}
	r := snap.reports[0]
	if !r.Payload.Final || r.Payload.Phase != "failed" || !strings.Contains(r.Payload.Text, "磁盘满了") {
		t.Fatalf("失败补报不符: %+v", r.Payload)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunFinalDeliversAndCloses：最终文本 + 判定 → step_commit(final) → 入口 deliver
// （幂等键 = deliver_id）→ trigger_complete → task_finish / work done。
// 复盘改为交付后同步执行（stepReflectNow，不再 wake）；本用例关闭复盘聚焦交付与收尾。
func TestStepRunFinalDeliversAndCloses(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{reflect: false})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: "最终答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done","title":"新标题"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "final" {
		t.Fatalf("单步应提交 final: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	f := snap.commits[0].Outcome.Final
	if f == nil || f.Text != "最终答复" || f.Judgement == nil || f.Judgement.Status != "done" || f.Silent {
		t.Fatalf("final 提交不符: %+v", snap.commits[0].Outcome)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 {
		t.Fatalf("入口应收到一份交付: %d", len(delivers))
	}
	d := delivers[0]
	if d.IdemKey != "dlv-w-step" || d.Payload.Text != "最终答复" {
		t.Fatalf("交付幂等键 / 文本不符: %+v", d)
	}
	if d.From.Kind != "agent" || d.From.Authority != spv2.AuthorityRuntime || d.From.ID != "reasoner" {
		t.Fatalf("交付帧头应为 agent+runtime: %+v", d.From)
	}
	if len(snap.completes) != 1 || snap.completes[0].Trigger.Item != "msg-1" {
		t.Fatalf("交付成功后应 trigger_complete: %+v", snap.completes)
	}
	waitFor(t, "任务收尾与 work done", func() bool {
		s := env.sess.snapshot()
		return len(s.finished) == 1 && s.finished[0].TaskID == "task-1" && s.finished[0].Name == "新标题" && hasStatus(s.statuses, "done")
	})
	if n := env.fake.CallCount(); n != 1 {
		t.Fatalf("单步只调一次模型: %d", n)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunFinalSilentSkipsDeliver：静默收尾不 deliver、不 trigger_complete、不复盘。
func TestStepRunFinalSilentSkipsDeliver(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{reflect: true})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: "群里不该插话",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done","silent":true}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "final" {
		t.Fatalf("静默也应提交 final: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	if f := snap.commits[0].Outcome.Final; f == nil || !f.Silent {
		t.Fatalf("final 应标 silent: %+v", snap.commits[0].Outcome)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 0 {
		t.Fatalf("静默收尾不交付: %+v", delivers)
	}
	if len(snap.completes) != 0 || len(snap.wakes) != 0 {
		t.Fatalf("静默由 session 直接收口，不 trigger_complete / 不复盘: completes=%+v wakes=%+v", snap.completes, snap.wakes)
	}
	waitFor(t, "静默也做任务收尾", func() bool {
		s := env.sess.snapshot()
		return len(s.finished) == 1 && hasStatus(s.statuses, "done")
	})
	assertNoStepState(t, env.s)
}

// TestStepRunParkedWithoutJudgement：缺判定 → step_commit(parked)，不交付。
func TestStepRunParkedWithoutJudgement(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.fake.Replies = []llm.Message{{Role: "assistant", Content: "阶段性结果"}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "parked" {
		t.Fatalf("缺判定应停车: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	p := snap.commits[0].Outcome.Parked
	if p == nil || p.Text != "阶段性结果" || p.Reason != "missing_judgement" {
		t.Fatalf("parked 提交不符: %+v", snap.commits[0].Outcome)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 0 {
		t.Fatalf("停车不交付: %+v", delivers)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunDeliverPhaseResends：phase=deliver 只重发交付并收口，不调用模型；
// 入口取 work_get 的 entry（回执不带上下文）。
func TestStepRunDeliverPhaseResends(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.openResp = protocol.StepOpenResponse{
		Claimed: true, ClaimID: "claim-2", Phase: "deliver",
		Deliver: &protocol.DeliveryIntent{
			DeliverID: "dlv-orig",
			Payload:   protocol.DeliverPayload{Text: "原答复", ConversationID: "c1", TaskID: "task-1"},
		},
	}
	env.sess.mu.Unlock()
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "final" {
		t.Fatalf("deliver 阶段应重发并收口: out=%v err=%v", out, err)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 || delivers[0].IdemKey != "dlv-orig" || delivers[0].Payload.Text != "原答复" {
		t.Fatalf("重发交付不符（同一 deliver_id）: %+v", delivers)
	}
	snap := env.sess.snapshot()
	if snap.workGets == 0 {
		t.Fatal("deliver 阶段应经 work_get 取入口")
	}
	if len(snap.completes) != 1 {
		t.Fatalf("重发成功后应 trigger_complete: %+v", snap.completes)
	}
	if n := env.fake.CallCount(); n != 0 {
		t.Fatalf("deliver 阶段不调用模型: %d", n)
	}
	if len(snap.commits) != 0 {
		t.Fatalf("deliver 阶段不做 step_commit: %+v", snap.commits)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunRedispatchResendsOriginal：phase=redispatch 按原 call_id / 原 input 重发
// 派发帧，不调用模型、不重复扣租约。
func TestStepRunRedispatchResendsOriginal(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	input, err := protocol.EncodePayload(protocol.ShellRunPayload{Command: "echo again"})
	if err != nil {
		t.Fatal(err)
	}
	env.sess.mu.Lock()
	env.sess.prepaid = map[string]bool{"call-9": true}
	env.sess.openResp = protocol.StepOpenResponse{
		Claimed: true, ClaimID: "claim-3", Phase: "redispatch",
		Context: stepReasonOpen().Context,
		Redispatch: []protocol.RedispatchItem{
			{CallID: "call-9", Service: "worker", Action: "run", Input: input, RetrySinceMS: time.Now().Add(-time.Second).UnixMilli(), RetryUntilMS: time.Now().Add(time.Minute).UnixMilli()},
		},
	}
	env.sess.mu.Unlock()
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("redispatch 阶段应补派发: out=%v err=%v", out, err)
	}
	frames := env.worker.framesSnapshot()
	if len(frames) != 1 {
		t.Fatalf("应重发一帧: %d", len(frames))
	}
	f := frames[0]
	if f.CallID != "call-9" || f.IdempotencyKey != "call-9" || f.ReportTo == nil || f.ReportTo.ID != "session" {
		t.Fatalf("补派发帧头必须与首次派发相同: %+v", f)
	}
	var run protocol.ShellRunPayload
	if err := f.DecodeBody(&run); err != nil || run.Command != "echo again" {
		t.Fatalf("补派发必须用原 input: %+v err=%v", run, err)
	}
	snap := env.sess.snapshot()
	if len(snap.completes) != 1 {
		t.Fatalf("补派发后应 trigger_complete: %+v", snap.completes)
	}
	if n := env.fake.CallCount(); n != 0 {
		t.Fatalf("redispatch 不调用模型: %d", n)
	}
	if len(snap.charges) != 0 {
		t.Fatalf("补派发不重复扣租约: %+v", snap.charges)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunNotClaimedNoop：Claimed=false（触发已完成或他人持有）→ 无任何动作。
func TestStepRunNotClaimedNoop(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.openResp = protocol.StepOpenResponse{Claimed: false, CompletedAck: true, Phase: "step"}
	env.sess.mu.Unlock()
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "skipped" {
		t.Fatalf("未认领应直接返回: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	if len(snap.commits)+len(snap.stores)+len(snap.completes)+len(snap.wakes)+len(snap.reports) != 0 {
		t.Fatalf("未认领不得有任何账本动作: %+v", snap)
	}
	if n := env.fake.CallCount(); n != 0 {
		t.Fatalf("未认领不调用模型: %d", n)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 0 {
		t.Fatalf("未认领不交付: %+v", delivers)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunClaimConflictSilent：认领冲突（conflict）→ 静默返回，零副作用。
func TestStepRunClaimConflictSilent(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.openErrCode = spv2.CodeConflict
	env.sess.mu.Unlock()
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "conflict" {
		t.Fatalf("认领冲突应静默让位: out=%v err=%v", out, err)
	}
	if n := env.fake.CallCount(); n != 0 {
		t.Fatalf("冲突不调用模型: %d", n)
	}
	snap := env.sess.snapshot()
	if len(snap.commits)+len(snap.stores) != 0 {
		t.Fatalf("冲突零副作用: %+v", snap)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunExperienceAbsentDegrades：experience 缺席照常完成一步，
// 上下文带「长期记忆本次不可用」标注。
func TestStepRunExperienceAbsentDegrades(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{noExperience: true})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: "最终答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "final" {
		t.Fatalf("experience 缺席不应阻断单步: out=%v err=%v", out, err)
	}
	last := env.fake.LastRequest()
	if last == nil {
		t.Fatal("模型应被调用")
	}
	found := false
	for _, m := range last.Messages {
		if strings.Contains(m.Content, MemoryDegradedNotice) {
			found = true
		}
	}
	if !found {
		t.Fatalf("上下文应带降级标注: %+v", last.Messages)
	}
	assertNoStepState(t, env.s)
}

// stepFailLLM 是必失败的模型客户端（Fake 不支持错误注入）。
type stepFailLLM struct {
	mu    sync.Mutex
	calls int
}

func (f *stepFailLLM) Chat(context.Context, llm.ChatRequest) (llm.ChatResult, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return llm.ChatResult{}, errors.New("模型接口炸了")
}

func (f *stepFailLLM) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestStepRunModelFailureStalls：模型失败 → 经带 claim_id 围栏的 step_commit(failed) 提交
// 失败原文（work 置 stalled、触发收口、失败原文落 reasoning 由 session 同事务完成）→
// 入口收到失败说明；不裸发 work_update(stalled)、不再裸 store 失败原文；不自动重试。
func TestStepRunModelFailureStalls(t *testing.T) {
	bad := &stepFailLLM{}
	env := startStepEnv(t, stepEnvOpts{client: bad})
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "stalled" {
		t.Fatalf("模型失败应记 stalled: out=%v err=%v", out, err)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 || !strings.Contains(delivers[0].Payload.Text, "本轮推理失败") || !strings.Contains(delivers[0].Payload.Text, "模型接口炸了") {
		t.Fatalf("入口应收到失败说明: %+v", delivers)
	}
	snap := env.sess.snapshot()
	if len(snap.commits) != 1 {
		t.Fatalf("模型失败应经 step_commit(failed) 收口一次: %+v", snap.commits)
	}
	c := snap.commits[0]
	if c.ClaimID != "claim-1" || c.Outcome.Failed == nil ||
		!strings.Contains(c.Outcome.Failed.Text, "本轮推理失败") || !strings.Contains(c.Outcome.Failed.Text, "模型接口炸了") {
		t.Fatalf("step_commit 应原样带回 claim_id 并提交 failed 失败原文: %+v", c)
	}
	if hasStatus(snap.statuses, "stalled") {
		t.Fatalf("失败收口不得裸发 work_update(stalled): %v", snap.statuses)
	}
	for _, sp := range snap.stores {
		if strings.Contains(sp.Content, "模型接口炸了") || strings.Contains(sp.Meta, "step_failed") {
			t.Fatalf("失败原文不得再经裸 store 落账（由 step_commit(failed) 单事务落）: %+v", sp)
		}
	}
	if n := bad.count(); n != 1 {
		t.Fatalf("不自动重试: 模型被调 %d 次", n)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunProgressRequiresDeclaration：入口名片未声明 progress → 三类实况都不推。
func TestStepRunProgressRequiresDeclaration(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{noProgress: true})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Reasoning: "想一下",
		ToolCalls: []llm.ToolCall{stepToolCall("files__save", `{"path":"a.txt"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应完成: out=%v err=%v", out, err)
	}
	// 同步补报已入账（确定性锚点）之后仍不得有任何实况。
	waitFor(t, "同步补报入账", func() bool { return len(env.sess.snapshot().reports) == 1 })
	_, prog := env.portal.snapshot()
	if len(prog) != 0 {
		t.Fatalf("未声明 progress 的入口不应收到实况: %+v", prog)
	}
	assertNoStepState(t, env.s)
}

func TestStepRunBatchPreflight(t *testing.T) {
	for _, tc := range []struct {
		name          string
		balance       any
		usage         int
		missingCharge bool
		wrongWork     string
		wantGets      int
		allow         bool
	}{
		{"insufficient", spv2.Remaining{ToolCalls: 1}, 0, false, "", 1, false},
		{"zero", spv2.Remaining{ToolCalls: 0}, 0, false, "", 1, false},
		{"exact", spv2.Remaining{ToolCalls: 2}, 0, false, "", 1, true},
		{"token_balance", spv2.Remaining{ToolCalls: 1}, 7, false, "", 0, false},
		{"token_exact", spv2.Remaining{ToolCalls: 2}, 7, false, "", 0, true},
		{"charge_no_balance", spv2.Remaining{ToolCalls: 1}, 7, true, "", 1, false},
		{"wrong_work", spv2.Remaining{ToolCalls: 2}, 0, false, "w-other", 1, false},
		{"missing_tools", map[string]any{"tokens": 8}, 0, false, "", 1, false},
		{"missing_balance", nil, 0, false, "", 1, false},
		{"invalid_balance", map[string]any{"tool_calls": -1}, 0, false, "", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := startStepEnv(t, stepEnvOpts{})
			env.sess.mu.Lock()
			env.sess.remaining = tc.balance
			env.sess.queryWork = tc.wrongWork
			env.sess.omitBalance = tc.missingCharge
			env.sess.mu.Unlock()
			first, second := stepToolCall("worker__run", `{}`), stepToolCall("worker__run", `{}`)
			second.ID += "-2"
			env.fake.Usage = llm.Usage{TotalTokens: tc.usage}
			env.fake.Replies = []llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{first, second}}}
			out, err := runStep(t, env.s)
			snap := env.sess.snapshot()
			if err != nil || len(snap.commits) != 1 || snap.workGets != tc.wantGets {
				t.Fatalf("提交 %d 次，读取余额 %d 次，预期 %d 次，错误 %v", len(snap.commits), snap.workGets, tc.wantGets, err)
			}
			var tools, tokens int
			for _, delta := range snap.charges {
				tools += delta.ToolCalls
				tokens += delta.Tokens
			}
			if tokens != tc.usage {
				t.Fatalf("应仅计本轮模型用量，实际 %d", tokens)
			}
			sent := len(env.worker.framesSnapshot())
			notices, _ := env.portal.snapshot()
			if tc.allow {
				if out["status"] != "calls" || snap.commits[0].Outcome.Calls == nil || tools != 2 || sent != 2 || len(notices) != 0 {
					t.Fatalf("余额恰好够，实际 %v 扣减 %d 派发 %d", out, tools, sent)
				}
				return
			}
			if out["status"] != "stalled" || snap.commits[0].Outcome.Failed == nil || snap.commits[0].ClaimID == "" ||
				tools != 0 || sent != 0 || len(notices) != 1 || !strings.Contains(notices[0].Payload.Text, "额度") {
				t.Fatalf("专属余额不足或不可核实时不能开账或派发，实际 %v 扣减 %d 派发 %d 通知 %d", out, tools, sent, len(notices))
			}
		})
	}
}

func TestStepRunBudgetLostClaim(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.remaining = spv2.Remaining{}
	env.sess.commitErrCode = spv2.CodeConflict
	env.sess.mu.Unlock()
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{}`)},
	}}
	out, err := runStep(t, env.s)
	snap := env.sess.snapshot()
	notices, _ := env.portal.snapshot()
	if err != nil || out["status"] != "conflict" || len(snap.commits) != 1 ||
		snap.commits[0].Outcome.Failed == nil || len(snap.charges) != 0 || len(snap.statuses) != 0 ||
		len(env.worker.framesSnapshot()) != 0 || len(notices) != 0 {
		t.Fatalf("认领过期后不得派发、更新工作或向入口发送失败说明: out=%v err=%v", out, err)
	}
}

func TestStepRunBatchExhausted(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.toolLimit = true
	env.sess.mu.Unlock()
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "stalled" {
		t.Fatalf("超出预算应明确暂停: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	if len(snap.commits) != 2 || snap.commits[0].Outcome.Calls == nil || snap.commits[1].Outcome.Failed == nil ||
		snap.commits[0].ClaimID == "" || snap.commits[0].ClaimID != snap.commits[1].ClaimID {
		t.Fatalf("应沿用本次认领提交失败: %+v", snap.commits)
	}
	if len(env.worker.framesSnapshot()) != 0 || len(snap.charges) != 0 || len(snap.statuses) != 0 {
		t.Fatal("预算不足不应派发、扣减工具额度或绕过认领单独更新状态")
	}
	notices, _ := env.portal.snapshot()
	if len(notices) != 1 || !strings.Contains(notices[0].Payload.Text, "额度") {
		t.Fatalf("入口应收到一次额度提示，实际通知数 %d", len(notices))
	}
	assertNoStepState(t, env.s)
}

func TestStepRunBackpressureIsNotToolBudget(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.commitErrCode = spv2.CodeResourceExhausted
	env.sess.mu.Unlock()
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	_, err := runStep(t, env.s)
	notices, _ := env.portal.snapshot()
	if !spv2.IsCode(err, spv2.CodeResourceExhausted) || len(env.sess.snapshot().commits) != 1 ||
		len(env.worker.framesSnapshot()) != 0 || len(notices) != 0 {
		t.Fatalf("传输层繁忙不应误判为工具额度耗尽，得到 %v", err)
	}
}

// TestStepRunCommitConflictNoDispatch：提交围栏冲突 → 静默返回，不派发任何调用。
func TestStepRunCommitConflictNoDispatch(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.commitErrCode = spv2.CodeConflict
	env.sess.mu.Unlock()
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "conflict" {
		t.Fatalf("提交冲突应静默让位: out=%v err=%v", out, err)
	}
	if len(env.worker.framesSnapshot()) != 0 {
		t.Fatal("围栏冲突不得派发")
	}
	assertNoStepState(t, env.s)
}

// TestStepRunReplayExistsNoDispatch：同触发重放（state=exists）不重复派发。
func TestStepRunReplayExistsNoDispatch(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.sess.mu.Lock()
	env.sess.commitOverride = &protocol.StepCommitResponse{
		Calls: []protocol.CallCommitItem{{Index: 0, CallID: "call-1", State: "exists"}},
	}
	env.sess.mu.Unlock()
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("重放应正常返回: out=%v err=%v", out, err)
	}
	if len(env.worker.framesSnapshot()) != 0 {
		t.Fatal("exists 的调用不得重复派发")
	}
	assertNoStepState(t, env.s)
}

// TestStepRunReminderInjectsJudgePrompt：催办触发（缺判定停车后 session 登记）把
// 「先判定」提醒注入本步上下文——判定催办在无状态流程里的等价位置（旧 tryClose
// 的 judgeAsks 催促已删除；催办上限由 session 的 reminder 计数承担）。
func TestStepRunReminderInjectsJudgePrompt(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: "补上判定的答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := env.s.stepRun(ctx, "w-step", protocol.Trigger{Kind: "reminder", Item: "msg-1"})
	if err != nil || out["status"] != "final" {
		t.Fatalf("催办步应完成: out=%v err=%v", out, err)
	}
	last := env.fake.LastRequest()
	if last == nil {
		t.Fatal("模型应被调用")
	}
	found := false
	for _, m := range last.Messages {
		if m.Role == "user" && strings.Contains(m.Content, "task_status") && strings.Contains(m.Content, "还没有调用") {
			found = true
		}
	}
	if !found {
		t.Fatalf("催办步应注入「先判定」提醒: %+v", last.Messages)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunJudgementOnlyParks：只有判定没有文本 → parked(judgement_only)，
// 不交付、不在原地烧模型（收尾门禁：判定不等于答复）。
func TestStepRunJudgementOnlyParks(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.fake.Replies = []llm.Message{{
		Role:      "assistant",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "parked" {
		t.Fatalf("只有判定应停车: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	p := snap.commits[0].Outcome.Parked
	if p == nil || p.Reason != "judgement_only" || p.Judgement == nil || p.Judgement.Status != "done" {
		t.Fatalf("parked 提交不符: %+v", snap.commits[0].Outcome)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 0 {
		t.Fatalf("停车不交付: %+v", delivers)
	}
	if n := env.fake.CallCount(); n != 1 {
		t.Fatalf("不在原地烧模型: %d", n)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunEmptyResponseParks：空响应（既无工具也无文本）→ parked(empty_response)，
// 不交付、不重调模型。
func TestStepRunEmptyResponseParks(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.fake.Replies = []llm.Message{{Role: "assistant"}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "parked" {
		t.Fatalf("空响应应停车: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	p := snap.commits[0].Outcome.Parked
	if p == nil || p.Reason != "empty_response" {
		t.Fatalf("parked 提交不符: %+v", snap.commits[0].Outcome)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 0 {
		t.Fatalf("停车不交付: %+v", delivers)
	}
	if n := env.fake.CallCount(); n != 1 {
		t.Fatalf("不在原地烧模型: %d", n)
	}
	assertNoStepState(t, env.s)
}

// TestStepRunUsesConfiguredSessionName：会话服务名取配置（不硬编码 "session"）：
// 自定义名字下整步照常完成，派发帧头 report_to 指向配置的名字。
func TestStepRunUsesConfiguredSessionName(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{sessionName: "ledger-x"})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("自定义会话服务名下应完成单步: out=%v err=%v", out, err)
	}
	frames := env.worker.framesSnapshot()
	if len(frames) != 1 || frames[0].ReportTo == nil || frames[0].ReportTo.ID != "ledger-x" {
		t.Fatalf("report_to 应取配置的会话服务名: %+v", frames)
	}
	assertNoStepState(t, env.s)
}
