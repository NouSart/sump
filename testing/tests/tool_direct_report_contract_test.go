package tests

// 第三步 M1-6 契约测试（出口标准第 4、5 条 + 「report_to 为空回退 frame.from」）：
// 全部真进程起栈（settings-center + session/experience + shell，部分用例再加
// reasoner + 假 LLM + 假门户），审批由测试内的假审批服务放行（shell 默认 FailClosed，
// 不放行就不会有真执行）。四条契约：
//
//  1. TestM1DuplicateDispatchExecutesOnce：同一 idempotency_key 的重复派发只执行一次
//     （临时文件恰好一行）、两次回执相同、账本只有一条终态。
//  2. TestM1ReasonerRestartKeepsInflightResult：命令执行中杀掉 reasoner，工具直报
//     session 的补报仍全部入账（accepted/approved/done 三条、calls 到 done、会话记录
//     有工具结果消息）——补报不经过 reasoner，不存在「内存表找不到任务被静默丢弃」。
//  3. TestM1NoReportToFallsBackToCaller：帧头不带 report_to 时补报回原调用方
//     （frontend 网页终端直调 shell 的场景），不发 accepted、不带账本标识，
//     session 账本里完全没有这次调用。
//  4. TestM1DirectReportChainConsistency：门户发消息 → reasoner → shell → session
//     入账 → resume → reasoner 续跑交付；恰好一份最终答复，账本回执条数等于工具
//     实际发出的补报条数（shell 发 accepted + approved + done 三条），无代写重复。
//
// 断言读会话库用只读连接（openLedgerDB，见 call_ledger_e2e_test.go 的理由），
// 不参与写入；call_status 另走一次线上读接口交叉核对。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// ---------- 起栈与替身 ----------

// m1Bash 找 Git Bash（shell 用例的真子进程解释器）；找不到就跳过而不是红。
func m1Bash(t *testing.T) string {
	t.Helper()
	for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files (x86)\Git\bin\bash.exe`} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if exe, err := exec.LookPath("bash"); err == nil {
		return exe
	}
	t.Skip("需要 Git Bash（先把 C:\\Program Files\\Git\\bin 放到 PATH 最前）")
	return ""
}

// m1Enroll 登记严格模式起栈要用的名字（设置中心 / session / experience / shell / 假审批），
// 再补上用例自己的名字（假门户 / 老板 / 调用方身份）。必须在 Bootstrap 之前调用。
func m1Enroll(h *authHarness, extra ...string) {
	h.Enroll(append([]string{"settings-center", "session", "experience", "shell", "e2e-approval"}, extra...)...)
}

// m1Center 起 settings-center（-settings "" 不落盘到仓库 data/）。
// 这是关闭认证的过渡模式，供本文件之外还没迁移的用例使用；本文件的用例用 m1StrictCenter。
func m1Center(t *testing.T) string {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/settings-center")
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin, "-addr", fmt.Sprintf("127.0.0.1:%d", port), "-settings", "")
	waitWSReady(t, url, 60*time.Second)
	return url
}

// m1Register 把替身注册进真中心（关闭认证的过渡模式；连接保持到测试结束，
// 中心据此维持在线状态）。
func m1Register(t *testing.T, centerURL, name, addr, desc string, methods []spv2.Method) {
	t.Helper()
	c := dialSPV2(t, centerURL)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{Name: name, Addr: addr, Description: desc, Methods: methods})
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		t.Fatalf("替身 %s 注册失败: %v", name, err)
	}
}

// m1ApprovalStub 构造假审批替身：对任何执行计划回 allow（契约字段齐全，过 shell 的
// ValidateFor 校验）。shell 默认 FailClosed，没有它命令不会真执行。
// 返回替身与其 httptest 地址，登记方式由调用方决定（off / strict）。
func m1ApprovalStub(t *testing.T) (*spv2.Server, *httptest.Server) {
	t.Helper()
	srv := newStubServer(t, "e2e-approval", "M1 契约测试假审批", spv2.Method{Name: protocol.ApprovalAction, Shape: spv2.ShapeCall})
	srv.Handle(protocol.ApprovalAction, func(_ context.Context, call *spv2.Call) error {
		var req protocol.CommandApprovalRequest
		if err := call.Frame.DecodeBody(&req); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		return call.Reply(protocol.CommandApprovalResult{
			Version: protocol.ApprovalVersion, ItemID: req.ItemID,
			DecisionID: protocol.NewID(), Decision: protocol.DecisionAllow,
			PlanDigest: req.Plan.Digest(), PolicyVersion: "m1-contract-test",
			ReasonCode: "RULE_ALLOW", ValidForMS: 30000,
			Feedback: protocol.ModelFeedback{Summary: "契约测试放行"},
		})
	})
	return srv, serveStub(t, srv)
}

// m1Approval 起假审批服务（关闭认证的过渡模式，供未迁移用例使用）。
func m1Approval(t *testing.T, centerURL string) {
	t.Helper()
	_, hs := m1ApprovalStub(t)
	m1Register(t, centerURL, "e2e-approval", wsURL(hs), "M1 契约测试假审批",
		[]spv2.Method{{Name: protocol.ApprovalAction, Shape: spv2.ShapeCall}})
}

// m1StartShell 起 shell（钉住 bash 解释器、接假审批），返回 WS URL。
// 这是关闭认证的过渡模式，供本文件之外还没迁移的用例使用。
func m1StartShell(t *testing.T, centerURL, root, bash string) string {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/shell")
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-root", root,
		"-shell", bash,
		"-approval", "e2e-approval",
		"-db", filepath.Join(t.TempDir(), "shell.db"),
	)
	waitWSReady(t, url, 60*time.Second)
	return url
}

// ---------- 严格模式变体（本文件已迁移的用例用） ----------

// m1StrictCenter 起严格模式的 settings-center（-auth-mode strict + 引导密钥），返回 WS 地址。
func m1StrictCenter(t *testing.T, h *authHarness) string {
	t.Helper()
	bin := h.CenterBinary(t)
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port), "-settings", "")...)
	waitWSReady(t, url, 60*time.Second)
	h.AttachCenter(t, url)
	return url
}

// m1StrictApproval 起假审批并以严格口径登记（签名 hello + 注册令牌 + 公钥）。
func m1StrictApproval(t *testing.T, h *authHarness) {
	t.Helper()
	srv, hs := m1ApprovalStub(t)
	h.RegisterStub(t, srv, wsURL(hs))
}

// m1StrictStartShell 起严格模式的 shell（-enroll / -key / -auth-mode strict）。
func m1StrictStartShell(t *testing.T, h *authHarness, centerURL, root, bash string) string {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/shell")
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin, append(h.Args("shell"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-root", root,
		"-shell", bash,
		"-approval", "e2e-approval",
		"-db", filepath.Join(t.TempDir(), "shell.db"),
	)...)
	waitWSReady(t, url, 60*time.Second)
	return url
}

// m1LLM 是 OpenAI 兼容假模型（M2 S2-3 无状态单步剧本）：第 1 步调 shell__run 执行
// 给定命令；accepted / approved 补报唤醒的后续步回空响应（parked，零副作用——
// 相当于「暂时无事可做，等下一次唤醒」）；看到终态工具结果（shell 的「命令执行完成」
// 文案）后，判定与最终答复同条给出（task_status=done + 固定文本）交付。
// 没有 wait——异步工具的结果在后续步骤送达，不在进程内等待。
type m1LLM struct {
	mu    sync.Mutex
	calls int
	srv   *httptest.Server
}

func m1StartLLM(t *testing.T, command string) *m1LLM {
	t.Helper()
	l := &m1LLM{}
	args, err := json.Marshal(map[string]any{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	l.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		hasDone := false
		msgs, _ := req["messages"].([]any)
		for _, m := range msgs {
			mm, _ := m.(map[string]any)
			if s, _ := mm["content"].(string); strings.Contains(s, "命令执行完成") {
				hasDone = true
			}
		}
		l.mu.Lock()
		l.calls++
		n := l.calls
		l.mu.Unlock()

		toolCall := func(id, name, arguments string) map[string]any {
			return map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": name, "arguments": arguments},
			}}}
		}
		var msg map[string]any
		switch {
		case n == 1:
			msg = toolCall("call_shell", "shell__run", string(args))
		case hasDone:
			// 判定 + 最终答复合一（无状态单步：只给判定会被停车）。
			msg = map[string]any{"role": "assistant", "content": "M1 最终答复", "tool_calls": []any{map[string]any{
				"id": "call_judge", "type": "function",
				"function": map[string]any{"name": "task_status", "arguments": `{"status":"done"}`},
			}}}
		default:
			// 结果未送达：空响应停车，等下一次账本唤醒（不派工具、不交付）。
			msg = map[string]any{"role": "assistant", "content": ""}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(l.srv.Close)
	return l
}

func (l *m1LLM) URL() string { return l.srv.URL }

// m1StartReasoner 起 reasoner（接假 LLM，不复盘、秘密不落盘），返回 URL 与进程句柄。
// 这是关闭认证的过渡模式，供本文件之外还没迁移的用例使用。
func m1StartReasoner(t *testing.T, centerURL, llmURL string) (string, *exec.Cmd) {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/reasoner")
	port := freePort(t)
	url := spv2URL(port)
	cmd := startProc(t, bin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-llm-base", llmURL,
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-secret-file", "-",
		"-reflect=false",
	)
	waitWSReady(t, url, 60*time.Second)
	return url, cmd
}

// m1StrictStartReasoner 起严格模式的 reasoner（-enroll / -key / -auth-mode strict）。
func m1StrictStartReasoner(t *testing.T, h *authHarness, centerURL, llmURL string) (string, *exec.Cmd) {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/reasoner")
	port := freePort(t)
	url := spv2URL(port)
	cmd := startProc(t, bin, append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-llm-base", llmURL,
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-secret-file", "-",
		"-reflect=false",
	)...)
	waitWSReady(t, url, 60*time.Second)
	return url, cmd
}

// m1Report 是假门户收到的一条补报（载荷 + 帧头 call_id）。
type m1Report struct {
	payload protocol.AsyncResultPayload
	callID  string
}

// m1Portal 是假门户替身：注册 report_result，收到的补报存进通道。
type m1Portal struct {
	reports chan m1Report
}

// m1PortalStub 构造假门户替身（注册 report_result 并收集补报）。
func m1PortalStub(t *testing.T, name string) (*m1Portal, *spv2.Server, *httptest.Server) {
	t.Helper()
	p := &m1Portal{reports: make(chan m1Report, 16)}
	srv := newStubServer(t, name, "M1 契约测试假门户", spv2.Method{Name: "report_result", Shape: spv2.ShapeCall})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		var pl protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&pl); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		select {
		case p.reports <- m1Report{payload: pl, callID: call.Frame.CallID}:
		default:
		}
		return call.Reply(map[string]string{"status": "accepted"})
	})
	return p, srv, serveStub(t, srv)
}

// m1StartPortal 起假门户（关闭认证的过渡模式，供未迁移用例使用）。
func m1StartPortal(t *testing.T, centerURL, name string) *m1Portal {
	t.Helper()
	p, _, hs := m1PortalStub(t, name)
	m1Register(t, centerURL, name, wsURL(hs), "M1 契约测试假门户",
		[]spv2.Method{{Name: "report_result", Shape: spv2.ShapeCall}})
	return p
}

// m1StrictStartPortal 起假门户并以严格口径登记（签名 hello + 注册令牌 + 公钥）。
func m1StrictStartPortal(t *testing.T, h *authHarness, name string) *m1Portal {
	t.Helper()
	p, srv, hs := m1PortalStub(t, name)
	h.RegisterStub(t, srv, wsURL(hs))
	return p
}

// waitPhase 等一条指定阶段的补报；超时失败信息带上已收到的阶段，能看出卡在哪。
func (p *m1Portal) waitPhase(t *testing.T, phase string, timeout time.Duration) m1Report {
	t.Helper()
	deadline := time.After(timeout)
	var seen []string
	for {
		select {
		case r := <-p.reports:
			seen = append(seen, r.payload.Phase)
			if r.payload.Phase == phase {
				return r
			}
		case <-deadline:
			t.Fatalf("假门户等待 phase=%s 的补报超时（已收到 %v）", phase, seen)
		}
	}
}

// assertQuiet 断言观察窗口内一条补报都不该再到。
func (p *m1Portal) assertQuiet(t *testing.T, window time.Duration) {
	t.Helper()
	deadline := time.After(window)
	for {
		select {
		case r := <-p.reports:
			t.Fatalf("观察窗口内不该再收到补报，却收到 phase=%s item=%s", r.payload.Phase, r.payload.ItemID)
		case <-deadline:
			return
		}
	}
}

// ---------- 账本读取与派发 ----------

// m1OpenCall 走正规流程拿真实 call_id：work_open 登记 work（调用方即 agent/entry），
// 再 call_open 开一条 shell.run 的调用账本。严格模式下调用方是登记过的连接身份。
// token 是入口（from）签发的能力令牌：work_open 把它落到 works.cap_token，
// 随后派发帧带同一枚，shell 经账本（cap_verify）裁定能力（第四步 D 收口）。
func m1OpenCall(t *testing.T, h *authHarness, sessURL, work, from, token string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := h.DialAs(t, from, sessURL)
	var opened protocol.WorkOpenResult
	rp := callWorkFromCap(t, c, work, from, "session", "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: "conv-" + work, TaskName: "M1 契约测试",
	}, ctx, token)
	if !rp.OK {
		t.Fatalf("work_open 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &opened); err != nil || opened.TaskID == "" {
		t.Fatalf("work_open 回执不符: %+v err=%v", opened, err)
	}
	var call protocol.CallOpenResult
	rp = callWorkFrom(t, c, work, from, "session", "call_open", protocol.CallOpenPayload{
		Work: work, Service: "shell", Action: "run", Mode: "once", Pausable: true,
	}, ctx)
	if !rp.OK {
		t.Fatalf("call_open 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &call); err != nil || call.CallID == "" {
		t.Fatalf("call_open 回执不符: %+v err=%v", call, err)
	}
	return call.CallID
}

// m1RunFrame 构造一帧 shell.run 派发：call_id / report_to / idempotency_key 由用例决定。
func m1RunFrame(t *testing.T, work, from, callID string, reportTo *spv2.Ref, command, token string) spv2.Frame {
	t.Helper()
	f, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("shell"), "run",
		protocol.ShellRunPayload{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	f.CallID = callID
	f.ReportTo = reportTo
	f.Cap = token
	if callID != "" {
		f.IdempotencyKey = callID
	}
	if err := f.Validate(); err != nil {
		t.Fatalf("构造的派发帧不合法: %v", err)
	}
	return f
}

// m1Dispatch 发一帧 run 并解出受理回执。
func m1Dispatch(t *testing.T, c *spv2.Client, f spv2.Frame) protocol.ShellRunResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		t.Fatalf("run 未被受理: %v", err)
	}
	var res protocol.ShellRunResult
	if err := protocol.DecodeRaw(resp.Body, &res); err != nil {
		t.Fatalf("受理回执解析失败: %v", err)
	}
	if res.ItemID == "" || res.Phase != "queued" {
		t.Fatalf("受理回执不符: %+v", res)
	}
	return res
}

// m1CallRow 是 calls 行的只读投影。
type m1CallRow struct {
	ID, Remote, Observe, Exec, Phase, Reason string
}

// m1WaitCall 轮询 calls 行直到 phase 到达指定值；超时失败信息带最后观测到的状态。
func m1WaitCall(t *testing.T, db *sql.DB, work, wantPhase string, timeout time.Duration) m1CallRow {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（还没有 calls 行）"
	for time.Now().Before(deadline) {
		var r m1CallRow
		err := db.QueryRow(
			`SELECT id, COALESCE(remote_item_id, ''), observe_state, exec_state,
			        COALESCE(phase, ''), COALESCE(reason, '')
			   FROM calls WHERE work = ? AND service = 'shell' ORDER BY created_at DESC LIMIT 1`, work,
		).Scan(&r.ID, &r.Remote, &r.Observe, &r.Exec, &r.Phase, &r.Reason)
		if err == nil {
			last = fmt.Sprintf("%+v", r)
			if r.Phase == wantPhase {
				return r
			}
		} else if err != sql.ErrNoRows {
			t.Fatalf("读 calls 行失败: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 work=%s 的 calls 行 phase=%s 超时（最后观测: %s）", work, wantPhase, last)
	return m1CallRow{}
}

// m1WaitReceiptPhase 轮询 report_receipts 直到该 work 出现指定阶段的补报，返回 call_id。
// 用它而不是 calls.phase 等「命令开始执行」：approved 是非终态进展，按账本状态机
// 只推进 exec=running，不写 calls.phase（phase 只由终态报告写入）。
func m1WaitReceiptPhase(t *testing.T, db *sql.DB, work, phase string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var callID string
		err := db.QueryRow(
			`SELECT call_id FROM report_receipts
			   WHERE work = ? AND source_service = 'shell' AND phase = ? LIMIT 1`, work, phase,
		).Scan(&callID)
		if err == nil {
			return callID
		}
		if err != sql.ErrNoRows {
			t.Fatalf("读 report_receipts 失败: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 work=%s 的 phase=%s 补报入账超时（report_receipts 里始终没有这一条）", work, phase)
	return ""
}

// m1Receipt 是 report_receipts 行的只读投影。
type m1Receipt struct {
	Seq      int64
	Phase    string
	Final    int
	ReportID string
}

// m1Receipts 取一个 call 的全部补报回执（按 seq 排序）。
func m1Receipts(t *testing.T, db *sql.DB, callID string) []m1Receipt {
	t.Helper()
	rows, err := db.Query(
		`SELECT report_seq, phase, final, report_id FROM report_receipts
		   WHERE call_id = ? ORDER BY report_seq`, callID)
	if err != nil {
		t.Fatalf("读 report_receipts 失败: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []m1Receipt
	for rows.Next() {
		var r m1Receipt
		if err := rows.Scan(&r.Seq, &r.Phase, &r.Final, &r.ReportID); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// m1AssertReceiptChain 断言补报链恰好是给定阶段序列：seq 从 1 单调、只有最后一条
// 是终态、report_id 非空且各不相同（一条补报一个标识，重放不另起新条）。
func m1AssertReceiptChain(t *testing.T, got []m1Receipt, wantPhases ...string) {
	t.Helper()
	if len(got) != len(wantPhases) {
		t.Fatalf("补报回执应恰好 %d 条（%v），实际 %d 条: %+v", len(wantPhases), wantPhases, len(got), got)
	}
	seenID := map[string]bool{}
	for i, r := range got {
		if r.Phase != wantPhases[i] {
			t.Fatalf("第 %d 条补报 phase = %q, want %q（全部: %+v）", i+1, r.Phase, wantPhases[i], got)
		}
		if r.Seq != int64(i+1) {
			t.Fatalf("第 %d 条补报 report_seq = %d, want %d（seq 应从 1 单调）", i+1, r.Seq, i+1)
		}
		wantFinal := 0
		if i == len(got)-1 {
			wantFinal = 1
		}
		if r.Final != wantFinal {
			t.Fatalf("第 %d 条补报 final = %d, want %d（只有终态那条为 1）", i+1, r.Final, wantFinal)
		}
		if r.ReportID == "" || seenID[r.ReportID] {
			t.Fatalf("第 %d 条补报 report_id 为空或重复: %+v", i+1, got)
		}
		seenID[r.ReportID] = true
	}
}

// m1ToolMessages 取该 work 下指向指定 call 的工具结果消息（meta 带 call_id）。
func m1ToolMessages(t *testing.T, db *sql.DB, work, callID string) []string {
	t.Helper()
	rows, err := db.Query(
		`SELECT content FROM messages WHERE work_id = ? AND kind = 'tool_result'
		   AND meta LIKE ? ORDER BY id`, work, `%call_id":"`+callID+`%`)
	if err != nil {
		t.Fatalf("读 messages 失败: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// m1Count 数一张表里属于该 work 的行数。
func m1Count(t *testing.T, db *sql.DB, query, work string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, work).Scan(&n); err != nil {
		t.Fatalf("计数失败（%s）: %v", query, err)
	}
	return n
}

// m1CountLines 数文件里有几行（读不到算 0：命令还没跑完）。
func m1CountLines(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

// ---------- 用例 ----------

// TestM1DuplicateDispatchExecutesOnce：同一幂等键的两帧 run（内容相同、新帧 id）
// 只执行一次——两次回执相同、副作用文件恰好一行、账本只有一条终态。
func TestM1DuplicateDispatchExecutesOnce(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	m1Enroll(h, "e2e-contract")
	h.Bootstrap(t)
	centerURL := m1StrictCenter(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	sessURL, _ := startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	m1StrictApproval(t, h)
	shellURL := m1StrictStartShell(t, h, centerURL, dir, bash)

	h.WaitRosterHas(t, "shell", 60*time.Second)
	h.WaitRosterHas(t, "session", 10*time.Second)

	const work = "w-m1-idem"
	contractTok := h.OwnerCap(t, "e2e-contract")
	callID := m1OpenCall(t, h, sessURL, work, "e2e-contract", contractTok)
	marker := filepath.Join(dir, "runs.txt")
	command := fmt.Sprintf("printf 'x\\n' >> '%s'", filepath.ToSlash(marker))
	reportTo := spv2.ServiceRef("session")

	caller := h.DialAs(t, "e2e-contract", shellURL)
	first := m1Dispatch(t, caller, m1RunFrame(t, work, "e2e-contract", callID, &reportTo, command, contractTok))
	// 重试帧：新帧、新帧 id，同样的幂等键与内容（真实重试就是这样）。
	second := m1Dispatch(t, caller, m1RunFrame(t, work, "e2e-contract", callID, &reportTo, command, contractTok))
	if second != first {
		t.Fatalf("同一幂等键的重复派发应拿回同一份受理回执: first=%+v second=%+v", first, second)
	}

	db := openLedgerDB(t, dbFile)
	row := m1WaitCall(t, db, work, "done", 30*time.Second)
	if row.ID != callID {
		t.Fatalf("账本 call_id 不符: %q != call_open 分配的 %q", row.ID, callID)
	}
	if row.Remote != first.ItemID {
		t.Fatalf("remote_item_id 未回填受理句柄: %q != %q", row.Remote, first.ItemID)
	}
	if row.Exec != "done" || row.Observe != "closed" || row.Reason != "" {
		t.Fatalf("终态不符: %+v", row)
	}

	// 给「重复帧又起了一个任务」留出落地窗口，再数副作用与回执。
	time.Sleep(800 * time.Millisecond)
	if n := m1CountLines(marker); n != 1 {
		t.Fatalf("同一幂等键重复派发后命令执行了 %d 次（应恰好 1 次）", n)
	}
	m1AssertReceiptChain(t, m1Receipts(t, db, callID), "accepted", "approved", "done")
	if n := m1Count(t, db, `SELECT COUNT(*) FROM calls WHERE work = ?`, work); n != 1 {
		t.Fatalf("该 work 应只有 1 条调用账本，实际 %d", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND final = 1`, work); n != 1 {
		t.Fatalf("该 work 应只有 1 条终态补报，实际 %d", n)
	}

	// 线上读接口交叉核对：call_status 以 work 归属身份查询，终态一致。
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var status protocol.CallStatusResult
	rp := callWorkFrom(t, h.DialAs(t, "e2e-contract", sessURL), work, "e2e-contract", "session", "call_status",
		protocol.CallStatusPayload{IDs: []string{callID}}, ctx)
	if !rp.OK {
		t.Fatalf("call_status 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Items) != 1 || status.Items[0].ID != callID ||
		status.Items[0].Phase != "done" || status.Items[0].Exec != "done" {
		t.Fatalf("call_status 终态不符: %+v", status)
	}
}

// TestM1ReasonerRestartKeepsInflightResult：命令仍在执行时结束 reasoner 进程，
// 工具直报 session 的补报仍全部入账落盘——补报根本不经过 reasoner，
// 不存在旧实现「内存表找不到任务回 ignored」的静默丢弃。
func TestM1ReasonerRestartKeepsInflightResult(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	m1Enroll(h, "reasoner", "e2e-boss")
	h.Bootstrap(t)
	centerURL := m1StrictCenter(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	_, _ = startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	m1StrictApproval(t, h)
	m1StrictStartShell(t, h, centerURL, dir, bash)

	boss := startE2EBoss(t)
	boss.registerStrict(t, h)

	// sleep 4 留出「执行中杀 reasoner」的窗口；echo 留下可在会话记录里核对的标记。
	llm := m1StartLLM(t, "sleep 4 && echo m1-restart-ok")
	reasonerURL, rsCmd := m1StrictStartReasoner(t, h, centerURL, llm.URL())

	h.WaitRosterHas(t, "reasoner", 60*time.Second)
	h.WaitRosterHas(t, "session", 10*time.Second)
	h.WaitRosterHas(t, "experience", 10*time.Second)
	h.WaitRosterHas(t, "shell", 10*time.Second)
	h.WaitRosterHas(t, "e2e-boss", 10*time.Second)

	const work = "w-m1-restart"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	msg, err := spv2.NewCall(work, spv2.ServiceRef("e2e-boss"), spv2.ServiceRef("reasoner"), "message",
		protocol.MessagePayload{
			Text: "跑一条慢命令，验证重启不丢结果", Conversation: "m1-restart-conv",
			Sender: &protocol.Sender{Channel: "private", ID: "e2e-boss", Owner: true},
		})
	if err != nil {
		t.Fatal(err)
	}
	// 假门户随帧带自己签发的主人令牌（第四步 D：reasoner 原样转发、会话落账、工具经账本裁定）。
	msg.Cap = h.OwnerCap(t, "e2e-boss")
	if _, err := h.DialAs(t, "e2e-boss", reasonerURL).Call(ctx, msg); err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}

	db := openLedgerDB(t, dbFile)
	// approved 补报在审批通过后、命令启动前发出；它入账即说明命令即将/正在执行
	// （approved 不写 calls.phase，等的是 report_receipts 里的那一条）。
	callID := m1WaitReceiptPhase(t, db, work, "approved", 60*time.Second)

	// 命令仍在执行（sleep 4）：结束 reasoner 进程并确认退出。
	if err := rsCmd.Process.Kill(); err != nil {
		t.Fatalf("杀 reasoner 失败: %v", err)
	}
	if _, err := rsCmd.Process.Wait(); err != nil {
		t.Fatalf("等 reasoner 退出失败: %v", err)
	}

	// reasoner 已死，终态仍必须到账本：done 补报直发 session，不经过 reasoner。
	done := m1WaitCall(t, db, work, "done", 30*time.Second)
	if done.ID != callID {
		t.Fatalf("终态落在了另一条 call 上: %q != %q", done.ID, callID)
	}
	if done.Exec != "done" || done.Observe != "closed" || done.Reason != "" {
		t.Fatalf("终态不符: %+v", done)
	}
	if done.Remote == "" {
		t.Fatal("remote_item_id 未回填（受理句柄丢失）")
	}

	// 三条补报一条不少（accepted/approved/done）：没有任何一条被静默丢弃。
	m1AssertReceiptChain(t, m1Receipts(t, db, callID), "accepted", "approved", "done")

	// 会话记录里存在对应的工具结果消息，终态正文带命令输出标记。
	msgs := m1ToolMessages(t, db, work, callID)
	if len(msgs) != 3 {
		t.Fatalf("该 call 应有 3 条工具结果消息（每条补报一条），实际 %d: %v", len(msgs), msgs)
	}
	foundMarker := false
	for _, m := range msgs {
		if strings.Contains(m, "m1-restart-ok") && strings.Contains(m, "命令执行完成") {
			foundMarker = true
		}
	}
	if !foundMarker {
		t.Fatalf("终态工具结果消息应含命令输出标记与完成文案: %v", msgs)
	}
}

// TestM1NoReportToFallsBackToCaller：帧头不带 report_to 的直调（frontend 网页终端
// 场景）——补报回原调用方，不发 accepted、不带账本标识，session 账本零记录。
func TestM1NoReportToFallsBackToCaller(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	m1Enroll(h, "e2e-portal")
	h.Bootstrap(t)
	centerURL := m1StrictCenter(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	_, _ = startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	m1StrictApproval(t, h)
	shellURL := m1StrictStartShell(t, h, centerURL, dir, bash)
	portal := m1StrictStartPortal(t, h, "e2e-portal")

	h.WaitRosterHas(t, "shell", 60*time.Second)
	h.WaitRosterHas(t, "session", 10*time.Second)
	h.WaitRosterHas(t, "e2e-portal", 10*time.Second)

	const work = "w-m1-fallback"
	// 假门户以自己登记的身份直调 shell：不带 report_to、不带 call_id（旧调用方形状）。
	// 这是不带 work 的账本分支：shell 只认调用方自己签发的能力令牌（第四步 D）。
	res := m1Dispatch(t, h.DialAs(t, "e2e-portal", shellURL),
		m1RunFrame(t, work, "e2e-portal", "", nil, "echo m1-fallback-ok", h.Cap(t, "e2e-portal", protocol.CapShell)))

	approved := portal.waitPhase(t, "approved", 30*time.Second)
	if approved.payload.ItemID != res.ItemID || approved.payload.Final {
		t.Fatalf("approved 补报不符: %+v（受理句柄 %s）", approved.payload, res.ItemID)
	}
	done := portal.waitPhase(t, "done", 30*time.Second)
	if done.payload.ItemID != res.ItemID || !done.payload.Final {
		t.Fatalf("终态补报不符: %+v（受理句柄 %s）", done.payload, res.ItemID)
	}
	if !strings.Contains(done.payload.Text, "m1-fallback-ok") {
		t.Fatalf("终态补报应含命令输出: %q", done.payload.Text)
	}
	// 旧调用方不期望 accepted，也不带账本标识（实现以 report_to 为闸门）。
	if done.payload.ReportID != "" || done.payload.ReportSeq != 0 || done.callID != "" {
		t.Fatalf("非账本调用的补报不该带账本标识: %+v call_id=%q", done.payload, done.callID)
	}
	portal.assertQuiet(t, 400*time.Millisecond)

	// 这次调用没有走账本：session 库里完全没有它的痕迹。
	db := openLedgerDB(t, dbFile)
	if n := m1Count(t, db, `SELECT COUNT(*) FROM calls WHERE work = ?`, work); n != 0 {
		t.Fatalf("非账本调用不该有 calls 行，实际 %d", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 0 {
		t.Fatalf("非账本调用不该有 report_receipts 行，实际 %d", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM messages WHERE work_id = ?`, work); n != 0 {
		t.Fatalf("非账本调用不该有会话消息，实际 %d", n)
	}
}

// TestM1DirectReportChainConsistency：门户发消息 → reasoner → shell → session 入账
// → resume → reasoner 续跑交付。恰好一份最终答复；账本回执条数等于工具实际发出的
// 补报条数（shell 发 accepted + approved + done 三条），没有 reasoner 代写的重复。
func TestM1DirectReportChainConsistency(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	m1Enroll(h, "reasoner", "e2e-boss")
	h.Bootstrap(t)
	centerURL := m1StrictCenter(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	_, _ = startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	m1StrictApproval(t, h)
	m1StrictStartShell(t, h, centerURL, dir, bash)

	boss := startE2EBoss(t)
	boss.registerStrict(t, h)

	llm := m1StartLLM(t, "echo m1-chain-ok")
	reasonerURL, _ := m1StrictStartReasoner(t, h, centerURL, llm.URL())

	h.WaitRosterHas(t, "reasoner", 60*time.Second)
	h.WaitRosterHas(t, "session", 10*time.Second)
	h.WaitRosterHas(t, "experience", 10*time.Second)
	h.WaitRosterHas(t, "shell", 10*time.Second)
	h.WaitRosterHas(t, "e2e-boss", 10*time.Second)

	const work = "w-m1-chain"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	msg, err := spv2.NewCall(work, spv2.ServiceRef("e2e-boss"), spv2.ServiceRef("reasoner"), "message",
		protocol.MessagePayload{
			Text: "跑一条命令，验证直报链路", Conversation: "m1-chain-conv",
			Sender: &protocol.Sender{Channel: "private", ID: "e2e-boss", Owner: true},
		})
	if err != nil {
		t.Fatal(err)
	}
	// 假门户随帧带自己签发的主人令牌（第四步 D：reasoner 原样转发、会话落账、工具经账本裁定）。
	msg.Cap = h.OwnerCap(t, "e2e-boss")
	if _, err := h.DialAs(t, "e2e-boss", reasonerURL).Call(ctx, msg); err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}

	select {
	case text := <-boss.delivered:
		if text != "M1 最终答复" {
			t.Fatalf("交付文本不符: %q", text)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("超时：门户未收到 deliver（链路卡在 reasoner 续跑或交付）")
	}

	db := openLedgerDB(t, dbFile)
	row := m1WaitCall(t, db, work, "done", 20*time.Second)
	if row.Exec != "done" || row.Observe != "closed" || row.Remote == "" {
		t.Fatalf("终态不符: %+v", row)
	}
	// 回执条数 = 工具实际发出的补报条数：shell 发 accepted/approved/done 三条，
	// 一条不多（reasoner 不代写）、一条不少（直报不丢）。
	m1AssertReceiptChain(t, m1Receipts(t, db, row.ID), "accepted", "approved", "done")
	if n := m1Count(t, db, `SELECT COUNT(*) FROM calls WHERE work = ?`, work); n != 1 {
		t.Fatalf("该 work 应只有 1 条调用账本（task_status 是内置工具，不开账），实际 %d", n)
	}
	msgs := m1ToolMessages(t, db, work, row.ID)
	if len(msgs) != 3 {
		t.Fatalf("该 call 的工具结果消息应恰好 3 条（每条补报一条，无代写重复），实际 %d: %v", len(msgs), msgs)
	}
	foundMarker := false
	for _, m := range msgs {
		if strings.Contains(m, "m1-chain-ok") {
			foundMarker = true
		}
	}
	if !foundMarker {
		t.Fatalf("工具结果消息应含命令输出标记: %v", msgs)
	}

	// 恰好一份最终答复：观察窗口内不该有第二次 deliver。
	select {
	case text := <-boss.delivered:
		t.Fatalf("门户收到了第二份最终答复: %q", text)
	case <-time.After(1500 * time.Millisecond):
	}
}
