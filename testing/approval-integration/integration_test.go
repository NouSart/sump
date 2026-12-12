// 此包只用于联调；生产服务之间仍只通过协议访问。
package integration_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/approval/analysis"
	"github.com/NouSart/sump/approval/engine"
	"github.com/NouSart/sump/approval/policy"
	approval "github.com/NouSart/sump/approval/server"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	reasoner "github.com/NouSart/sump/reasoner/server"
	"github.com/NouSart/sump/service"
	center "github.com/NouSart/sump/settings-center/server"
	shell "github.com/NouSart/sump/shell/server"
	"github.com/NouSart/sump/spv2"
)

type report struct {
	from    string
	payload protocol.ReportPayload
}
type fixture struct {
	ctx       context.Context
	center    string
	exe, root string
	logger    *log.Logger
	reports   chan report
}

func setup(t *testing.T) *fixture {
	t.Helper()
	exe, err := analysis.FindPowerShell()
	if err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	f := &fixture{ctx: ctx, exe: exe, root: t.TempDir(), logger: log.New(io.Discard, "", 0), reports: make(chan report, 100)}
	c, err := center.Start(center.Config{Addr: "127.0.0.1:0", OnReport: func(from string, r protocol.ReportPayload) { f.reports <- report{from, r} }}, f.logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown() })
	f.center = "ws://" + c.Addr() + "/spv2"
	return f
}
func (f *fixture) start(t *testing.T, s *service.Service) {
	t.Helper()
	if err := s.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
}
func (f *fixture) approval(t *testing.T, parser analysis.Parser) *approval.Server {
	t.Helper()
	e, err := engine.New(parser, policy.DefaultJSON)
	if err != nil {
		t.Fatal(err)
	}
	a, err := approval.New(approval.Config{Name: "approval", Listen: "127.0.0.1:0", Center: f.center, Engine: e, PolicyJSON: policy.DefaultJSON, Logger: f.logger})
	if err != nil {
		t.Fatal(err)
	}
	f.start(t, a.Service)
	return a
}

// reviewApproval 起一个开着第二层的 approval：门户叫 portal，挂起时长 8 秒（与 shell 的等待对齐）。
func (f *fixture) reviewApproval(t *testing.T, parser analysis.Parser) *approval.Server {
	t.Helper()
	e, err := engine.New(parser, policy.DefaultJSON)
	if err != nil {
		t.Fatal(err)
	}
	a, err := approval.New(approval.Config{Name: "approval", Listen: "127.0.0.1:0", Center: f.center, Engine: e,
		PolicyJSON: policy.DefaultJSON, Logger: f.logger, Portal: "portal", ReviewTTL: 8 * time.Second, MaxPending: 4})
	if err != nil {
		t.Fatal(err)
	}
	f.start(t, a.Service)
	return a
}

// startPortal 起一个假门户：收 approval_pending，按 decide 回调裁决。
func (f *fixture) startPortal(t *testing.T, decide func(item protocol.PendingApproval) (string, string)) *service.Service {
	t.Helper()
	p := service.New(service.Config{Name: "portal", Listen: "127.0.0.1:0", Center: f.center, Logger: f.logger})
	pending := make(chan protocol.PendingApproval, 8)
	p.HandleNative(spv2.Method{Name: protocol.ApprovalPendingAction, Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		var item protocol.PendingApproval
		if err := call.Frame.DecodeBody(&item); err != nil {
			return err
		}
		pending <- item
		return call.Reply(map[string]string{"status": "accepted"})
	})
	f.start(t, p)
	go func() {
		for {
			select {
			case <-f.ctx.Done():
				return
			case item := <-pending:
				decision, note := decide(item)
				if decision == "" {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, err := p.Call(ctx, "approval", protocol.ApprovalDecideAction,
					protocol.ApprovalDecision{ItemID: item.ItemID, Decision: decision, Note: note}, "")
				cancel()
				if err != nil {
					t.Logf("门户裁决送达失败: %v", err)
				}
			}
		}
	}()
	return p
}

func (f *fixture) shell(t *testing.T, approvalName string) {
	t.Helper()
	s := shell.New(shell.Config{Name: "shell", Listen: "127.0.0.1:0", Center: f.center, Root: f.root, Shell: f.exe, ApprovalService: approvalName, ApprovalTimeout: 8 * time.Second}, f.logger)
	f.start(t, s.Service)
}
func (f *fixture) client(t *testing.T, name string) *service.Service {
	t.Helper()
	s := service.New(service.Config{Name: name, Listen: "127.0.0.1:0", Center: f.center, Logger: f.logger})
	return s
}

// waitResolve 等 svc **自己的名册**能解析 to。
// 注册回执只说明中心收下了服务；roster 广播随后才逐连接推送、由各服务异步落本地名册，
// 所以“别的服务看得见 X”不蕴含“我要用的服务看得见 X”，等错对象会撞上“未知目标服务”。
func waitResolve(t *testing.T, svc *service.Service, to string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, err := svc.Resolve(to); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s 的名册等不到 %s（当前 %v）", svc.WsURL(), to, svc.Roster())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---------- session（reasoner 的硬依赖）起栈 ----------

// session 起真 session 服务：私有会话库放测试临时目录（文件名保持 memory.db）。
// memory 门面删除后 reasoner 直接依赖 session（work_open / store / context / 租约），
// 名册里没有它时链入口会直接失败；所以起完要**等它出现在设置中心的名册里**再继续。
// 本模块不 import session 的包：只按线协议与本机进程联调（与 testing/tests 同一种写法）。
func (f *fixture) session(t *testing.T) {
	t.Helper()
	bin := buildSessionBinary(t)
	port := freePort(t)
	cmd := exec.Command(bin,
		"-name", "session",
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", f.center,
		"-db", filepath.Join(t.TempDir(), "memory.db"),
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	waitRosterHas(t, f.center, "session", 60*time.Second)
}

// buildSessionBinary 在仓库根构建 session 二进制（走 go.work），产物放测试临时目录。
func buildSessionBinary(t *testing.T) string {
	t.Helper()
	name := "session"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", bin, "github.com/NouSart/sump/session/cmd/session")
	cmd.Dir = repoRoot(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建 session 失败: %v\n%s", err, out)
	}
	return bin
}

// repoRoot 返回仓库根（本模块位于 testing/approval-integration）。
func repoRoot(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// freePort 探测一个空闲端口（先占再放，供子进程使用）。
// 进程内记住已发出的端口：探测后关掉监听器，操作系统可能把同一个端口再发一次，
// 两个服务抢一个端口时表现为"名册里永远等不到某个服务"。
var (
	portMu    sync.Mutex
	portTaken = map[int]bool{}
)

func freePort(t *testing.T) int {
	t.Helper()
	portMu.Lock()
	defer portMu.Unlock()
	for attempt := 0; attempt < 100; attempt++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		if !portTaken[port] {
			portTaken[port] = true
			return port
		}
	}
	t.Fatal("连续 100 次都拿到已发过的端口")
	return 0
}

// waitRosterHas 轮询设置中心的名册，直到包含指定服务（观察者身份接入，不依赖任何服务内部状态）。
func waitRosterHas(t *testing.T, centerURL, name string, timeout time.Duration) {
	t.Helper()
	c, err := spv2.Dial(context.Background(), centerURL)
	if err != nil {
		t.Fatalf("连接设置中心失败: %v", err)
	}
	defer c.Close()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if roster, err := fetchRoster(c); err == nil {
			for _, svc := range roster.Services {
				if svc.Name == name {
					return
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待名册出现 %s 超时", name)
}

// fetchRoster 向设置中心要一次名册。
func fetchRoster(c *spv2.Client) (protocol.RosterPayload, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	frame, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("approval-integration-observer"), spv2.ServiceRef("settings-center"), "roster", nil)
	if err != nil {
		return protocol.RosterPayload{}, err
	}
	resp, err := c.Call(ctx, frame)
	if err != nil {
		return protocol.RosterPayload{}, err
	}
	var roster protocol.RosterPayload
	err = protocol.DecodeRaw(resp.Body, &roster)
	return roster, err
}

func (f *fixture) req(command string) protocol.CommandApprovalRequest {
	return protocol.CommandApprovalRequest{Version: 1, ItemID: protocol.NewID(), Plan: protocol.ExecutionPlan{Version: 1, Command: command, WorkDir: f.root, ShellPath: f.exe, Args: protocol.PowerShellArgs(), Dialect: "powershell", Platform: runtime.GOOS, Profile: protocol.PowerShellProfile, TimeoutMS: 5000, MaxOutputBytes: 4096}}
}

func TestTerminalApprovalAndFeedback(t *testing.T) {
	f := setup(t)
	f.approval(t, analysis.PowerShell{Executable: f.exe})
	f.shell(t, "approval")
	events := make(chan protocol.AsyncResultPayload, 16)
	c := f.client(t, "observer")
	c.HandleNative(spv2.Method{Name: "report_result", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		var r protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&r); err != nil {
			return err
		}
		events <- r
		return call.Reply(map[string]string{"status": "accepted"})
	})
	f.start(t, c)
	marker := filepath.Join(f.root, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ command, decision, phase string }{
		{"Write-Output 'integration-ok'", "allow", "done"},
		{"Remove-Item '" + strings.ReplaceAll(marker, "'", "''") + "'", "deny", "rejected"},
		{"Get-Date; Get-Location", "review", "rejected"},
	} {
		t.Run(tc.decision, func(t *testing.T) {
			start := time.Now()
			raw, err := c.Call(f.ctx, "shell", "run", protocol.ShellRunPayload{Command: tc.command}, "trace-check")
			if err != nil {
				t.Fatal(err)
			}
			var ack protocol.ShellRunResult
			if err := protocol.DecodeRaw(raw, &ack); err != nil {
				t.Fatal(err)
			}
			t.Logf("queued ack: %s", time.Since(start))
			phases := []string{}
			for {
				select {
				case r := <-events:
					if r.ItemID != ack.ItemID {
						t.Fatalf("item mismatch: %+v", r)
					}
					var data shellEventDataMini
					if err := protocol.DecodeRaw(r.Data, &data); err != nil {
						t.Fatal(err)
					}
					if data.Approval == nil || data.Approval.Decision != tc.decision || data.Approval.PlanDigest == "" {
						t.Fatalf("missing decision feedback: %+v", data)
					}
					phases = append(phases, r.Phase)
					if r.Final {
						if r.Phase != tc.phase {
							t.Fatalf("phase %s", r.Phase)
						}
						if tc.decision == "allow" && (strings.Join(phases, ",") != "approved,done" || !strings.Contains(data.Stdout, "integration-ok")) {
							t.Fatalf("wrong order/output: %v %+v", phases, data)
						}
						if tc.decision != "allow" && data.Stdout != "" {
							t.Fatal("rejected command ran")
						}
						t.Logf("final feedback: %s", time.Since(start))
						return
					}
				case <-f.ctx.Done():
					t.Fatal("feedback timeout")
				}
			}
		})
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("denied deletion happened: %v", err)
	}
	select {
	case r := <-f.reports:
		t.Fatalf("business outcome incorrectly reported as service fault: %+v", r)
	default:
	}
}

type brokenParser struct{ path string }

func (p brokenParser) RuntimePath() string { return p.path }
func (p brokenParser) Parse(context.Context, string) (analysis.Facts, error) {
	return analysis.Facts{}, errors.New("simulated component failure")
}

func TestParserFaultReportedToRealCenter(t *testing.T) {
	f := setup(t)
	f.approval(t, brokenParser{f.exe})
	c := f.client(t, "tester")
	f.start(t, c)
	if _, err := c.Call(f.ctx, "approval", protocol.ApprovalAction, f.req("Get-Date"), "trace"); err == nil {
		t.Fatal("component failure approved")
	}
	for {
		select {
		case r := <-f.reports:
			if r.from == "approval" && r.payload.Kind == "approval_parser" {
				return
			}
		case <-f.ctx.Done():
			t.Fatal("own fault not reported")
		}
	}
}

func TestMissingApprovalFailsClosedAndEarlyFeedbackRetries(t *testing.T) {
	f := setup(t)
	f.shell(t, "")
	c := f.client(t, "late-observer")
	got := make(chan protocol.AsyncResultPayload, 1)
	calls := 0
	c.HandleNative(spv2.Method{Name: "report_result", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		calls++
		if calls == 1 {
			return call.Reply(map[string]string{"status": "ignored"})
		}
		var r protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&r); err != nil {
			return err
		}
		got <- r
		return call.Reply(map[string]string{"status": "accepted"})
	})
	f.start(t, c)
	if _, err := c.Call(f.ctx, "shell", "run", protocol.ShellRunPayload{Command: "Write-Output should-not-run"}, "trace"); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if r.Phase != "rejected" || !r.Final {
			t.Fatalf("not fail closed: %+v", r)
		}
	case <-f.ctx.Done():
		t.Fatal("early result lost")
	}
}

// recordingLLM emits one tool request, then observes actual reasoner input.
// No API calls or tokens are used by this fixture.
type recordingLLM struct {
	mu       sync.Mutex
	sent     bool
	observed chan string
}

func (f *recordingLLM) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hasDone := false
	for _, m := range req.Messages {
		// 无状态单步：审批/执行反馈以工具结果消息回灌（approved 报告含「审批通过」，
		// done 报告含「命令执行完成」）；不再用旧 relay 的「phase=done」前缀。
		if strings.Contains(m.Content, "审批通过") || strings.Contains(m.Content, "命令执行完成") {
			select {
			case f.observed <- m.Content:
			default:
			}
		}
		if strings.Contains(m.Content, "命令执行完成") {
			hasDone = true
		}
	}
	if !f.sent {
		f.sent = true
		// Write-Output 经第一层审批放行：模型先收到 approved 反馈，执行后收到 done 反馈。
		return llm.ChatResult{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "command-1", Type: "function", Function: llm.FunctionCall{Name: "shell__run", Arguments: `{"command":"Write-Output llm-integration-ok"}`}}}}}, nil
	}
	if !hasDone {
		// 执行结果未到：停车等下一次唤醒（不在 approved 阶段提前交付）。
		return llm.ChatResult{Message: llm.Message{Role: "assistant"}}, nil
	}
	// 无状态单步：判定+最终答复合一即交付。
	return llm.ChatResult{Message: llm.Message{Role: "assistant", Content: "已收到命令处理反馈。", ToolCalls: []llm.ToolCall{{ID: "judge", Type: "function", Function: llm.FunctionCall{Name: "task_status", Arguments: `{"status":"done"}`}}}}}, nil
}

// stubDeliverMethod 是测试入口的 deliver 声明（M2 边界 2）：与真实入口一致声明
// 幂等 + 保留 1 小时，reasoner 以同一 deliver_id 重发时由骨架重放原回执。
func stubDeliverMethod() spv2.Method {
	return spv2.Method{
		Name: "deliver", Shape: spv2.ShapeCall,
		Idempotent: true, IdempotencyTTLMS: time.Hour.Milliseconds(),
	}
}

func TestRealReasonerReceivesApprovalAndExecutionFeedback(t *testing.T) {
	f := setup(t)
	f.approval(t, analysis.PowerShell{Executable: f.exe})
	f.shell(t, "approval")
	memory := f.client(t, "memory")
	// R-026 P2：reasoner 建链先 work_open，store 走 v2（Work + ClientItemID），deliver 后 trigger_complete。
	memory.HandleNative(spv2.Method{Name: "work_open", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"task_id": "task-approval"})
	})
	memory.HandleNative(spv2.Method{Name: "store", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"item_id": "m-approval", "seq": 1})
	})
	memory.HandleNative(spv2.Method{Name: "trigger_complete", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]bool{"completed": true})
	})
	// spec §7.2：reasoner 现在同步要 context；替身返回固定上下文与 task（resume 回调已删）。
	memory.HandleNative(spv2.Method{Name: "context", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{
			"messages": []protocol.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "运行示例命令"}},
			"work":     map[string]any{"id": call.Frame.Work, "status": "running"},
			"task":     &protocol.Task{ID: "task-approval", Name: "审批链"},
		})
	})
	// spec §6.4：reasoner 执行远端工具前要先扣租约；替身必须应答，否则审批链第一跳就断。
	memory.HandleNative(spv2.Method{Name: "lease_charge", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"remaining": spv2.Remaining{ToolCalls: 49}})
	})
	memory.HandleNative(spv2.Method{Name: "work_update", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]bool{"updated": true})
	})
	f.start(t, memory)
	delivered := make(chan struct{}, 32)
	boss := f.client(t, "user-service-stub")
	boss.HandleNative(stubDeliverMethod(), func(_ context.Context, call *spv2.Call) error {
		select {
		case delivered <- struct{}{}:
		default:
		}
		return call.Reply(map[string]bool{"ok": true})
	})
	f.start(t, boss)
	// reasoner 要 work_open / store / context，session 必须在它启动前就进名册。
	f.session(t)
	fake := &recordingLLM{observed: make(chan string, 64)}
	r := reasoner.New(reasoner.Config{Name: "reasoner", Listen: "127.0.0.1:0", Center: f.center, LLM: fake}, f.logger)
	f.start(t, r.Service)
	// 注册回执与名册广播异步：要等**发起方 boss** 自己看到 reasoner，而不是等 memory 看到。
	// 等 memory 只证明中心收下了注册；boss 可能还没收到 roster 广播（CI 上就撞过这个窗口）。
	waitResolve(t, boss, "reasoner")
	// 入口发起 message；reasoner 同步向 memory 要 context 后开黑板（resume 已删）。
	if _, err := boss.Call(f.ctx, "reasoner", "message", protocol.MessagePayload{Text: "运行示例命令", Conversation: "approval-fixture", Sender: &protocol.Sender{Channel: "private", Owner: true}}, "trace-llm"); err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}
	approved, done := false, false
	for !approved || !done {
		select {
		case text := <-fake.observed:
			// 无状态单步：approved 报告含「审批通过」，done 报告含「命令执行完成」。
			approved = approved || strings.Contains(text, "审批通过")
			done = done || strings.Contains(text, "命令执行完成")
		case <-f.ctx.Done():
			t.Fatalf("model feedback missing: approved=%v done=%v", approved, done)
		}
	}
	select {
	case <-delivered:
	case <-f.ctx.Done():
		t.Fatal("user delivery missing")
	}
}

// TestUserReviewSecondLayer 是第二层的真进程全链：白名单外的命令挂起 → 门户收到待审 → 用户批准 → shell 执行并补报 done。
// 另一个用例验证用户拒绝 → rejected（命令不执行）。
func TestUserReviewSecondLayer(t *testing.T) {
	for _, tc := range []struct {
		name, decision, wantPhase, wantOutcome string
	}{
		{"批准", "allow", "done", "退出码 0"},
		{"拒绝", "deny", "rejected", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			a := f.reviewApproval(t, analysis.PowerShell{Executable: f.exe})
			f.shell(t, "approval")
			events := make(chan protocol.AsyncResultPayload, 16)
			c := f.client(t, "observer")
			c.HandleNative(spv2.Method{Name: "report_result", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
				var r protocol.AsyncResultPayload
				if err := call.Frame.DecodeBody(&r); err != nil {
					return err
				}
				events <- r
				return call.Reply(map[string]string{"status": "accepted"})
			})
			f.start(t, c)

			seen := make(chan protocol.PendingApproval, 1)
			// 先起门户（approval 只有在名册里看到门户时才挂起）。
			f.startPortal(t, func(item protocol.PendingApproval) (string, string) {
				select {
				case seen <- item:
				default:
				}
				return tc.decision, "集成测试"
			})
			// 挂起与否由 **approval 自己的名册** 决定：必须等它看到门户，
			// 等观察者 c 的名册只能证明广播推进到 c，不能证明推进到 approval。
			waitResolve(t, a.Service, "portal")

			// Get-Process 不在白名单 → 第一层 review → 第二层挂起等门户。
			raw, err := c.Call(f.ctx, "shell", "run", protocol.ShellRunPayload{Command: "Get-Process"}, "trace-review")
			if err != nil {
				t.Fatal(err)
			}
			var ack protocol.ShellRunResult
			if err := protocol.DecodeRaw(raw, &ack); err != nil {
				t.Fatal(err)
			}

			var item protocol.PendingApproval
			select {
			case item = <-seen:
			case <-f.ctx.Done():
				t.Fatal("门户没收到待审命令")
			}
			if item.Command != "Get-Process" {
				t.Fatalf("待审命令原文不对: %+v", item)
			}
			if item.ReasonCode != "NO_MATCHING_RULE" {
				t.Fatalf("第一层理由码应是 NO_MATCHING_RULE: %+v", item)
			}
			if item.RequestedBy != "shell" {
				t.Fatalf("待审项应记录发起方 shell: %+v", item)
			}
			if item.ExpiresMS <= item.CreatedMS {
				t.Fatalf("待审项缺 TTL: %+v", item)
			}

			phases := []string{}
			var last protocol.AsyncResultPayload
			for {
				select {
				case r := <-events:
					if r.ItemID != ack.ItemID {
						continue
					}
					phases = append(phases, r.Phase)
					last = r
					if r.Final {
						if r.Phase != tc.wantPhase {
							t.Fatalf("最终阶段应为 %s，实际 %v（%s）", tc.wantPhase, phases, r.Text)
						}
						if tc.wantOutcome != "" && !strings.Contains(r.Text, tc.wantOutcome) {
							t.Fatalf("执行输出没回来: %s", r.Text)
						}
						if tc.decision == "deny" && !strings.Contains(r.Text, "USER_DENIED") && !strings.Contains(r.Text, "拒绝") {
							t.Fatalf("拒绝理由应可见: %s", r.Text)
						}
						return
					}
				case <-f.ctx.Done():
					t.Fatalf("用户裁决没走通完整链: phases=%v last=%+v", phases, last)
				}
			}
		})
	}
}

// TestLLMReviewChain：**全流程**自动化证据（假 LLM，不打真实 API）：
// 模型决定调 shell__run（白名单外命令）→ shell 送审 → approval 挂起 → 门户收到待审并批准
// → shell 执行 → 结果作为工具结果注入回模型 → 最终答复直达 boss。
// 这条覆盖"LLM → shell → 审批 → 用户裁决 → 执行 → 回到 LLM"的完整闭环。
type reviewLLM struct {
	mu       sync.Mutex
	sent     bool
	observed chan string
}

func (f *reviewLLM) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hasDone := false
	for _, m := range req.Messages {
		// 无状态单步：approved 报告含「审批通过 / [审批 allow …]」，done 报告含「命令执行完成」+ 输出。
		if strings.Contains(m.Content, "审批通过") || strings.Contains(m.Content, "命令执行完成") || strings.Contains(m.Content, "[审批 deny") {
			select {
			case f.observed <- m.Content:
			default:
			}
		}
		if strings.Contains(m.Content, "命令执行完成") {
			hasDone = true
		}
	}
	if !f.sent {
		f.sent = true
		// Get-Process 不在白名单 → 必须走第二层。
		return llm.ChatResult{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "review-1", Type: "function", Function: llm.FunctionCall{Name: "shell__run", Arguments: `{"command":"Get-Process"}`}}}}}, nil
	}
	if !hasDone {
		// 执行结果未到：停车等下一次唤醒。
		return llm.ChatResult{Message: llm.Message{Role: "assistant"}}, nil
	}
	// 无状态单步：判定+最终答复合一即交付。
	return llm.ChatResult{Message: llm.Message{Role: "assistant", Content: "命令已由用户批准并执行完毕。", ToolCalls: []llm.ToolCall{{ID: "judge", Type: "function", Function: llm.FunctionCall{Name: "task_status", Arguments: `{"status":"done"}`}}}}}, nil
}

func TestLLMReviewChain(t *testing.T) {
	f := setup(t)
	a := f.reviewApproval(t, analysis.PowerShell{Executable: f.exe})
	f.shell(t, "approval")
	memory := f.client(t, "memory")
	// R-026 P2：reasoner 建链先 work_open，store 走 v2（Work + ClientItemID），deliver 后 trigger_complete。
	memory.HandleNative(spv2.Method{Name: "work_open", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"task_id": "task-approval"})
	})
	memory.HandleNative(spv2.Method{Name: "store", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"item_id": "m-approval", "seq": 1})
	})
	memory.HandleNative(spv2.Method{Name: "trigger_complete", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]bool{"completed": true})
	})
	// spec §7.2：reasoner 现在同步要 context；替身返回固定上下文与 task（resume 回调已删）。
	memory.HandleNative(spv2.Method{Name: "context", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{
			"messages": []protocol.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "运行示例命令"}},
			"work":     map[string]any{"id": call.Frame.Work, "status": "running"},
			"task":     &protocol.Task{ID: "task-approval", Name: "审批链"},
		})
	})
	// spec §6.4：reasoner 执行远端工具前要先扣租约；替身必须应答，否则审批链第一跳就断。
	memory.HandleNative(spv2.Method{Name: "lease_charge", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"remaining": spv2.Remaining{ToolCalls: 49}})
	})
	memory.HandleNative(spv2.Method{Name: "work_update", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]bool{"updated": true})
	})
	f.start(t, memory)
	delivered := make(chan struct{}, 32)
	boss := f.client(t, "user-service-stub")
	boss.HandleNative(stubDeliverMethod(), func(_ context.Context, call *spv2.Call) error {
		select {
		case delivered <- struct{}{}:
		default:
		}
		return call.Reply(map[string]bool{"ok": true})
	})
	f.start(t, boss)

	pendingSeen := make(chan protocol.PendingApproval, 1)
	f.startPortal(t, func(item protocol.PendingApproval) (string, string) {
		select {
		case pendingSeen <- item:
		default:
		}
		return protocol.DecisionAllow, "集成测试自动批准"
	})
	// approval 只有在**自己的名册**里看到门户时才挂起；否则会按“无人裁决”直接 review。
	waitResolve(t, a.Service, "portal")

	// reasoner 要 work_open / store / context，session 必须在它启动前就进名册。
	f.session(t)
	fake := &reviewLLM{observed: make(chan string, 64)}
	r := reasoner.New(reasoner.Config{Name: "reasoner", Listen: "127.0.0.1:0", Center: f.center, LLM: fake}, f.logger)
	f.start(t, r.Service)
	// 注册回执与名册广播异步：必须等**发起方 boss** 自己看到 reasoner。
	waitResolve(t, boss, "reasoner")
	// 入口发起 message；reasoner 同步向 memory 要 context 后开黑板（resume 已删）。
	if _, err := boss.Call(f.ctx, "reasoner", "message", protocol.MessagePayload{Text: "看看现在有哪些进程", Conversation: "llm-review", Sender: &protocol.Sender{Channel: "private", Owner: true}}, "trace-llm-review"); err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}

	select {
	case item := <-pendingSeen:
		if item.Command != "Get-Process" {
			t.Fatalf("挂起的命令不对: %+v", item)
		}
		if item.RequestedBy != "shell" {
			t.Fatalf("发起方应为 shell: %+v", item)
		}
	case <-f.ctx.Done():
		t.Fatal("模型发起的命令没进第二层")
	}

	// 批准回执与执行结果是**两条**注入（approved → done），分别累计。
	approved, done := false, false
	for !approved || !done {
		select {
		case text := <-fake.observed:
			// 无状态单步：approved 报告含「审批通过」，done 报告含「命令执行完成」。
			approved = approved || strings.Contains(text, "审批通过")
			done = done || strings.Contains(text, "命令执行完成")
			if strings.Contains(text, "[审批 deny") {
				t.Fatalf("模型侧看到拒绝: %s", text)
			}
		case <-f.ctx.Done():
			t.Fatal("执行结果没回到模型")
		}
	}
	select {
	case <-delivered:
	case <-f.ctx.Done():
		t.Fatal("最终答复没送达 boss")
	}
}
