// 此包只用于联调；生产服务之间仍只通过协议访问。
//
// 严格鉴权（第四步 B）：夹具起栈时先用 authtest 在临时目录登记**全部**身份并生成引导
// 材料，设置中心、session、shell、approval、reasoner 与测试里的门户 / 内存 / 入口替身
// 都以 strict 启动；测试客户端用登记身份连接（DialAs 或同身份的骨架替身）。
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

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/approval/analysis"
	"github.com/NouSart/sump/approval/engine"
	"github.com/NouSart/sump/approval/policy"
	approval "github.com/NouSart/sump/approval/server"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	reasoner "github.com/NouSart/sump/reasoner/server"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/service/authtest"
	"github.com/NouSart/sump/settings-center/bootstrap"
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
	// h 是严格鉴权的引导材料与登记连接（startStrictCenter 建好，用例结束时关闭）。
	h *authtest.Harness
}

// strictIdentityNames 是本模块起栈与测试替身用到的全部身份。
//
// authtest 的硬约束是「全部 Enroll 必须在 Bootstrap 之前完成」，所以这里一次登记齐：
// 设置中心自己、各服务，以及测试里充当门户 / 内存 / 观察者 / 调用方的替身。
var strictIdentityNames = []string{
	"settings-center", "session", "shell", "approval", "reasoner",
	"portal", "memory", "observer", "tester", "late-observer", "user-service-stub",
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
	f.startStrictCenter(t, func(from string, r protocol.ReportPayload) { f.reports <- report{from, r} })
	return f
}

// startStrictCenter 起一套严格模式设置中心：先在本次测试的临时目录登记全部身份、生成
// 引导材料（一次 -bootstrap），再以 strict 起中心并接上观察者。
//
// 之后各服务用 f.auth 给出的 `-enroll / -key / -auth-mode strict` 三件参数注册自己，
// 测试客户端用 DialAs（或同身份的骨架替身）连接——不再有裸拨号 + 帧里自称 from。
func (f *fixture) startStrictCenter(t *testing.T, onReport func(string, protocol.ReportPayload)) {
	t.Helper()
	h, err := authtest.New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("准备严格鉴权引导目录失败: %v", err)
	}
	for _, name := range strictIdentityNames {
		if err := h.Enroll(name); err != nil {
			_ = h.Close()
			t.Fatalf("Enroll(%q) 失败: %v", name, err)
		}
	}
	if err := h.Bootstrap(centerBinaryPath); err != nil {
		_ = h.Close()
		t.Fatalf("生成引导材料失败: %v", err)
	}
	// 中心是进程内起的，参数从助手给的那一组里取（-data 决定读哪份引导清单，-key 是中心密钥）。
	centerArgs := h.CenterArgs()
	dataDir, err := flagValue(centerArgs, "-data")
	if err != nil {
		_ = h.Close()
		t.Fatal(err)
	}
	keyFile, err := flagValue(centerArgs, "-key")
	if err != nil {
		_ = h.Close()
		t.Fatal(err)
	}
	c, err := center.Start(center.Config{
		Addr:           "127.0.0.1:0",
		AuthMode:       center.AuthModeStrict,
		EnrollmentPath: bootstrap.ManifestPath(dataDir),
		KeyFile:        keyFile,
		OnReport:       onReport,
	}, f.logger)
	if err != nil {
		_ = h.Close()
		t.Fatalf("起严格模式设置中心失败: %v", err)
	}
	t.Cleanup(func() { _ = c.Shutdown() })
	f.h = h
	f.center = "ws://" + c.Addr() + "/spv2"
	if err := h.AttachCenter(f.center); err != nil {
		t.Fatalf("观察者接入严格中心失败: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
}

// flagValue 从 `-flag value` 形式的参数串里取值（authtest 的 CenterArgs / Args 都是这种形状）。
func flagValue(args []string, name string) (string, error) {
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] == name {
			return args[i+1], nil
		}
	}
	return "", fmt.Errorf("参数里没有 %s: %v", name, args)
}

// auth 返回名字的严格启动参数（注册令牌 + 签名密钥 + strict）。
// 名字必须在 Bootstrap 之前登记过（authtest 的 Args 对未登记 / 未引导的名字直接 panic）。
func (f *fixture) auth(t *testing.T, name string) (enrollFile, keyFile, authMode string) {
	t.Helper()
	args := f.h.Args(name)
	if v, err := flagValue(args, "-enroll"); err == nil {
		enrollFile = v
	}
	if v, err := flagValue(args, "-key"); err == nil {
		keyFile = v
	}
	if v, err := flagValue(args, "-auth-mode"); err == nil {
		authMode = v
	}
	if enrollFile == "" || keyFile == "" || authMode != "strict" {
		t.Fatalf("%s 的严格启动参数不全: %v", name, args)
	}
	return enrollFile, keyFile, authMode
}

// dialAs 用登记身份连一个服务的 /spv2（测试客户端不再裸拨号 + 在帧里自称 from）。
func (f *fixture) dialAs(t *testing.T, name, url string) *spv2.Client {
	t.Helper()
	c, err := f.h.DialAs(f.ctx, name, url)
	if err != nil {
		t.Fatalf("以 %q 身份连接 %s 失败: %v", name, url, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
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
	enrollFile, keyFile, authMode := f.auth(t, "approval")
	a, err := approval.New(approval.Config{Name: "approval", Listen: "127.0.0.1:0", Center: f.center, Engine: e,
		PolicyJSON: policy.DefaultJSON, Logger: f.logger,
		EnrollFile: enrollFile, KeyFile: keyFile, AuthMode: authMode})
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
	enrollFile, keyFile, authMode := f.auth(t, "approval")
	a, err := approval.New(approval.Config{Name: "approval", Listen: "127.0.0.1:0", Center: f.center, Engine: e,
		PolicyJSON: policy.DefaultJSON, Logger: f.logger, Portal: "portal", ReviewTTL: 8 * time.Second, MaxPending: 4,
		EnrollFile: enrollFile, KeyFile: keyFile, AuthMode: authMode})
	if err != nil {
		t.Fatal(err)
	}
	f.start(t, a.Service)
	return a
}

// pendingApprovalMethod 是门户接收待审推送的 method（approval 用 Fire 推它）。
func pendingApprovalMethod() spv2.Method {
	return spv2.Method{Name: protocol.ApprovalPendingAction, Shape: spv2.ShapeCall}
}

// reportResultMethod 是 shell 异步补报的 method。
func reportResultMethod() spv2.Method {
	return spv2.Method{Name: "report_result", Shape: spv2.ShapeCall}
}

// callWithCap 发起一次**带能力令牌**的调用：执行类入口（shell.run）与裁决（approval.decide）
// 从第四步 D 起要求相应能力，令牌由调用方身份自己签发（替身客户端扮演门户）。
func (f *fixture) callWithCap(c *service.Service, to, action string, payload any, trace, token string) (msgpack.RawMessage, error) {
	return c.CallWithHeader(f.ctx, to, action, payload, trace, service.CallHeader{Cap: token})
}

// capToken 用已登记身份 issuer 的密钥签一枚带指定能力的能力令牌（10 分钟）。
func (f *fixture) capToken(t *testing.T, issuer string, caps ...string) string {
	t.Helper()
	token, err := authtest.Token(f.h, issuer, protocol.RoleOwner, caps...)
	if err != nil {
		t.Fatalf("签发 %q 的能力令牌失败: %v", issuer, err)
	}
	return token
}

// startDecisions 起门户的裁决循环：收到待审项后按 decide 回调调用 approval_decide。
//
// 裁决必须由**门户身份**发出：approval 只接受门户发来的裁决；strict 下这个身份就是
// hello 验签得到的连接身份。生产里门户同时也是该 work 的入口，所以夹具让同一个替身
// 既发起命令 / 消息（work 入口），又收待审、发裁决——不引入第三个身份。
// 第四步 D：裁决在协议入口要求 approve 能力，令牌由 p 自己的身份签发（approveTok）。
func (f *fixture) startDecisions(t *testing.T, p *service.Service, pending <-chan protocol.PendingApproval, approveTok string, decide func(protocol.PendingApproval) (string, string)) {
	t.Helper()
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
				_, err := p.CallWithHeader(ctx, "approval", protocol.ApprovalDecideAction,
					protocol.ApprovalDecision{ItemID: item.ItemID, Decision: decision, Note: note}, "",
					service.CallHeader{Cap: approveTok})
				cancel()
				if err != nil {
					t.Logf("门户裁决送达失败: %v", err)
				}
			}
		}
	}()
}

func (f *fixture) shell(t *testing.T, approvalName string) *shell.Server {
	t.Helper()
	enrollFile, keyFile, authMode := f.auth(t, "shell")
	s := shell.New(shell.Config{Name: "shell", Listen: "127.0.0.1:0", Center: f.center, Root: f.root, Shell: f.exe,
		ApprovalService: approvalName, ApprovalTimeout: 8 * time.Second,
		EnrollFile: enrollFile, KeyFile: keyFile, AuthMode: authMode}, f.logger)
	f.start(t, s.Service)
	return s
}

// client 创建一个尚未启动的进程内替身服务（严格身份；handlers 由调用方在 Start 前挂）。
func (f *fixture) client(t *testing.T, name string) *service.Service {
	t.Helper()
	return f.clientWith(t, name, nil)
}

// clientWith 同 client，但允许在 Start 之前挂 handlers（骨架的 method 清单在 Start 时定死）。
//
// 替身客户端扮演的是**入口**（门户 / 网页终端）：名片声明 portal 能力标签，它自签的
// 能力令牌才构成能力（第四步 D 收紧：普通服务自签的令牌不算能力，见 service.RequireCap）。
func (f *fixture) clientWith(t *testing.T, name string, add func(*service.Service)) *service.Service {
	t.Helper()
	enrollFile, keyFile, authMode := f.auth(t, name)
	s := service.New(service.Config{Name: name, Listen: "127.0.0.1:0", Center: f.center, Logger: f.logger,
		EnrollFile: enrollFile, KeyFile: keyFile, AuthMode: authMode,
		Capabilities: []string{protocol.CapPortal}})
	if add != nil {
		add(s)
	}
	return s
}

// waitResolve 等 svc **自己的名册**能解析 to。
// 注册回执只说明中心收下了服务；roster 广播随后才逐连接推送、由各服务异步落本地名册，
// 所以“别的服务看得见 X”不蕴含“我要用的服务看得见 X”，等错对象会撞上“未知目标服务”。
//
// strict 下这条等待还有第二个用途：对端要用名册里调用方的公钥验 hello。调用前先等
// **目标服务**看得见调用方（`waitResolve(t, target, caller)`），否则会撞上广播窗口：
// 合法身份也会被拒（「名册里没有 … 的公钥」），那不是权限问题，是测试接法没等对对象。
func waitResolve(t *testing.T, svc *service.Service, to string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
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
//
// 严格模式：注册令牌与签名密钥来自 f.auth（authtest 的 Args），起完等它注册进名册
// （比只看端口在听更强——strict 下注册成功才说明令牌与公钥都过了）。
// 本模块不 import session 的包：只按线协议与本机进程联调（与 testing/tests 同一种写法）。
func (f *fixture) session(t *testing.T) {
	t.Helper()
	port := freePort(t)
	args := append(f.h.Args("session"),
		"-name", "session",
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", f.center,
		"-db", filepath.Join(t.TempDir(), "memory.db"),
	)
	cmd := exec.Command(sessionBinaryPath, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	if err := f.h.WaitRoster(f.ctx, "session", 60*time.Second); err != nil {
		t.Fatalf("等待会话服务以严格模式注册失败: %v", err)
	}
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

func (f *fixture) req(command string) protocol.CommandApprovalRequest {
	return protocol.CommandApprovalRequest{Version: 1, ItemID: protocol.NewID(), Plan: protocol.ExecutionPlan{Version: 1, Command: command, WorkDir: f.root, ShellPath: f.exe, Args: protocol.PowerShellArgs(), Dialect: "powershell", Platform: runtime.GOOS, Profile: protocol.PowerShellProfile, TimeoutMS: 5000, MaxOutputBytes: 4096}}
}

func TestTerminalApprovalAndFeedback(t *testing.T) {
	f := setup(t)
	a := f.approval(t, analysis.PowerShell{Executable: f.exe})
	sh := f.shell(t, "approval")
	events := make(chan protocol.AsyncResultPayload, 16)
	c := f.client(t, "observer")
	c.HandleNative(reportResultMethod(), func(_ context.Context, call *spv2.Call) error {
		var r protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&r); err != nil {
			return err
		}
		events <- r
		return call.Reply(map[string]string{"status": "accepted"})
	})
	f.start(t, c)
	// strict 下目标服务要能在自己的名册里找到调用方（用它登记的公钥验 hello）：
	// 调用前先等两端都看见对方，否则撞上 roster 广播窗口会表现为「合法身份被拒」。
	waitResolve(t, sh.Service, "observer") // 调用方 observer 的 hello 要过 shell 的验签
	waitResolve(t, sh.Service, "approval") // shell 要解析 approval
	waitResolve(t, a.Service, "shell")     // approval 要解析 shell（审批请求的来源）
	waitResolve(t, c, "shell")             // shell 的补报要回到 observer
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
			raw, err := f.callWithCap(c, "shell", "run", protocol.ShellRunPayload{Command: tc.command}, "trace-check",
				f.capToken(t, "observer", protocol.CapShell))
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
	a := f.approval(t, brokenParser{f.exe})
	// 测试客户端用登记身份连接（DialAs），不再裸拨号后在帧里自称 tester。
	cl := f.dialAs(t, "tester", a.WsURL())
	call, err := spv2.NewCall("trace", spv2.ServiceRef("tester"), spv2.ServiceRef("approval"), protocol.ApprovalAction, f.req("Get-Date"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Call(f.ctx, call); err == nil {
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
	sh := f.shell(t, "")
	c := f.client(t, "late-observer")
	got := make(chan protocol.AsyncResultPayload, 1)
	calls := 0
	c.HandleNative(reportResultMethod(), func(_ context.Context, call *spv2.Call) error {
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
	waitResolve(t, sh.Service, "late-observer")
	waitResolve(t, c, "shell")
	if _, err := f.callWithCap(c, "shell", "run", protocol.ShellRunPayload{Command: "Write-Output should-not-run"}, "trace",
		f.capToken(t, "late-observer", protocol.CapShell)); err != nil {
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
	a := f.approval(t, analysis.PowerShell{Executable: f.exe})
	sh := f.shell(t, "approval")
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
	enrollFile, keyFile, authMode := f.auth(t, "reasoner")
	r := reasoner.New(reasoner.Config{Name: "reasoner", Listen: "127.0.0.1:0", Center: f.center, LLM: fake,
		EnrollFile: enrollFile, KeyFile: keyFile, AuthMode: authMode}, f.logger)
	f.start(t, r.Service)
	// 注册回执与名册广播异步：要等**发起方 boss** 自己看到 reasoner，而不是等 memory 看到。
	// 等 memory 只证明中心收下了注册；boss 可能还没收到 roster 广播（CI 上就撞过这个窗口）。
	waitResolve(t, boss, "reasoner")
	// strict 下目标服务要用名册公钥验调用方的 hello：每个方向都要等对端看见调用方。
	waitResolve(t, r.Service, "user-service-stub") // boss 的 message hello 要过 reasoner 验签
	waitResolve(t, r.Service, "memory")            // reasoner 解析 memory
	waitResolve(t, memory, "reasoner")             // memory 验 reasoner 的 hello
	waitResolve(t, r.Service, "shell")             // reasoner 解析 shell
	waitResolve(t, sh.Service, "reasoner")         // shell 验 reasoner 的 hello（工具调用）
	waitResolve(t, sh.Service, "approval")         // shell 解析 approval
	waitResolve(t, a.Service, "shell")             // approval 验 shell 的 hello
	// 入口发起 message；reasoner 同步向 memory 要 context 后开黑板（resume 已删）。
	// 第四步 D：门户随帧带自己签发的主人令牌（reasoner 原样转发给会话落账）。
	if _, err := boss.CallWithHeader(f.ctx, "reasoner", "message",
		protocol.MessagePayload{Text: "运行示例命令", Conversation: "approval-fixture", Sender: &protocol.Sender{Channel: "private", Owner: true}},
		"trace-llm", service.CallHeader{Cap: f.capToken(t, "user-service-stub", protocol.CapShell, protocol.CapApprove)}); err != nil {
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
			sh := f.shell(t, "approval")
			events := make(chan protocol.AsyncResultPayload, 16)
			seen := make(chan protocol.PendingApproval, 1)
			pending := make(chan protocol.PendingApproval, 8)
			// 同一个替身既发起命令（work 的入口）、又收待审并裁决——生产里门户就是入口，
			// 裁决权按账本事实绑在入口身份上，不另起一个「portal」身份。
			c := f.clientWith(t, "portal", func(s *service.Service) {
				s.HandleNative(reportResultMethod(), func(_ context.Context, call *spv2.Call) error {
					var r protocol.AsyncResultPayload
					if err := call.Frame.DecodeBody(&r); err != nil {
						return err
					}
					events <- r
					return call.Reply(map[string]string{"status": "accepted"})
				})
				s.HandleNative(pendingApprovalMethod(), func(_ context.Context, call *spv2.Call) error {
					var item protocol.PendingApproval
					if err := call.Frame.DecodeBody(&item); err != nil {
						return err
					}
					pending <- item
					return call.Reply(map[string]string{"status": "accepted"})
				})
			})
			f.start(t, c)
			// 第四步 D：shell.run 要 shell 能力、裁决要 approve 能力，令牌都由门户自己的身份签发。
			portalShellTok := f.capToken(t, "portal", protocol.CapShell)
			f.startDecisions(t, c, pending, f.capToken(t, "portal", protocol.CapApprove),
				func(item protocol.PendingApproval) (string, string) {
					select {
					case seen <- item:
					default:
					}
					return tc.decision, "集成测试"
				})
			// 挂起与否由 **approval 自己的名册** 决定：必须等它看到门户，
			// 等观察者 c 的名册只能证明广播推进到 c，不能证明推进到 approval。
			waitResolve(t, a.Service, "portal")
			// strict 下各跳的调用方身份都要先在对端名册里：门户 → shell、shell → approval、
			// approval → 门户（补报/裁决各方向）。
			waitResolve(t, sh.Service, "portal")
			waitResolve(t, sh.Service, "approval")
			waitResolve(t, a.Service, "shell")
			waitResolve(t, c, "shell")
			waitResolve(t, c, "approval")

			// Get-Process 不在白名单 → 第一层 review → 第二层挂起等门户。
			raw, err := f.callWithCap(c, "shell", "run", protocol.ShellRunPayload{Command: "Get-Process"}, "trace-review", portalShellTok)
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
	sh := f.shell(t, "approval")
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
	pendingSeen := make(chan protocol.PendingApproval, 1)
	pending := make(chan protocol.PendingApproval, 8)
	// 同一个替身既发起 message（work 的入口）、收最终交付，又收待审并裁决。
	// 生产里门户就是入口：裁决权按账本事实绑在入口身份上，不另起一个「portal」身份。
	boss := f.clientWith(t, "portal", func(s *service.Service) {
		s.HandleNative(stubDeliverMethod(), func(_ context.Context, call *spv2.Call) error {
			select {
			case delivered <- struct{}{}:
			default:
			}
			return call.Reply(map[string]bool{"ok": true})
		})
		s.HandleNative(pendingApprovalMethod(), func(_ context.Context, call *spv2.Call) error {
			var item protocol.PendingApproval
			if err := call.Frame.DecodeBody(&item); err != nil {
				return err
			}
			pending <- item
			return call.Reply(map[string]string{"status": "accepted"})
		})
	})
	f.start(t, boss)
	f.startDecisions(t, boss, pending, f.capToken(t, "portal", protocol.CapApprove),
		func(item protocol.PendingApproval) (string, string) {
			select {
			case pendingSeen <- item:
			default:
			}
			return protocol.DecisionAllow, "集成测试自动批准"
		})
	// approval 只有在**自己的名册**里看到门户时才挂起；否则会按“无人裁决”直接 review。
	waitResolve(t, a.Service, "portal")
	// strict 下目标服务要用名册公钥验调用方的 hello：每个方向都要先等对端看见调用方。
	waitResolve(t, a.Service, "shell")     // approval 验 shell 的 hello
	waitResolve(t, sh.Service, "approval") // shell 解析 approval
	waitResolve(t, sh.Service, "portal")   // shell 验门户的 hello（第二层用例复用同一接法）
	waitResolve(t, boss, "shell")          // shell 的补报要回到门户
	waitResolve(t, boss, "approval")       // 门户裁决要能解析 approval

	// reasoner 要 work_open / store / context，session 必须在它启动前就进名册。
	f.session(t)
	fake := &reviewLLM{observed: make(chan string, 64)}
	enrollFile, keyFile, authMode := f.auth(t, "reasoner")
	r := reasoner.New(reasoner.Config{Name: "reasoner", Listen: "127.0.0.1:0", Center: f.center, LLM: fake,
		EnrollFile: enrollFile, KeyFile: keyFile, AuthMode: authMode}, f.logger)
	f.start(t, r.Service)
	// 注册回执与名册广播异步：必须等**发起方 boss** 自己看到 reasoner。
	waitResolve(t, boss, "reasoner")
	waitResolve(t, r.Service, "portal")    // 门户的 message hello 要过 reasoner 验签
	waitResolve(t, r.Service, "memory")    // reasoner 解析 memory
	waitResolve(t, memory, "reasoner")     // memory 验 reasoner 的 hello
	waitResolve(t, r.Service, "shell")     // reasoner 解析 shell
	waitResolve(t, sh.Service, "reasoner") // shell 验 reasoner 的工具调用 hello
	waitResolve(t, r.Service, "session")   // reasoner 解析 session（会话服务的名册另半边由广播保证）
	// 入口发起 message；reasoner 同步向 memory 要 context 后开黑板（resume 已删）。
	// 第四步 D：门户随帧带自己签发的主人令牌——reasoner 转发给会话落账，
	// 工具调用再经账本（cap_verify）裁定。
	if _, err := boss.CallWithHeader(f.ctx, "reasoner", "message",
		protocol.MessagePayload{Text: "看看现在有哪些进程", Conversation: "llm-review", Sender: &protocol.Sender{Channel: "private", Owner: true}},
		"trace-llm-review", service.CallHeader{Cap: f.capToken(t, "portal", protocol.CapShell, protocol.CapApprove)}); err != nil {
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
