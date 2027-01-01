package tests

// 第三步里程碑二 S4：无状态网络跳转循环的五条端到端验收（出口标准第 6 条）。
// 全部真进程起栈（settings-center + session/experience + reasoner + 假 LLM + 假门户，
// shell 用例再加 shell + 假审批），零外网。每条用例各自起栈、各自清理，等待都有上限，
// 失败信息带「卡在哪一步 + 最后观测到的状态」。
//
// 五条验收：
//  1. TestS4RestartResumesInflight：命令执行期间结束 reasoner，工具直报的终态仍入账；
//     同名重启 reasoner 后，session 对账唤醒它续跑收尾，门户收到答复。
//  2. TestS4CrossInstanceRelay：第一步后让第二个 reasoner 实例以同名接管名册，
//     第二步（收尾）由它完成——用两个实例各自的假 LLM 端点计数证明（实例 1 只有第一步）。
//  3. TestS4DuplicateWakeExecutesOnce：重复唤醒（模型调用中重复 resume → conflict；
//     命令执行期间重复 resume → skipped）下，外部副作用命令恰好执行一次、一条终态、一份答复。
//  4. TestS4ExactlyOneDelivery：假门户收到第一条 deliver 后立刻结束 reasoner（触发停在
//     completing），重启后对账以 deliver 阶段唤醒重发同一 deliver_id，门户按幂等键去重——
//     处理器只被有效执行一次，交付收口。
//  5. TestS4ExecTimeoutClosesTask：受理后永不补报的假工具，执行期限调小后对账生成可见
//     timeout 终态并唤醒收尾，门户收到答复，账本到达超时终态。
//
// 时序说明：reasoner 用 -tool-notify batch（攒批唤醒，与 infer_e2e 同口径），一次工具
// 完成只唤醒一步，避免 accepted/approved 各自唤醒带来的停车/催办噪声，时序确定。
// 对账周期 / 执行期限 / 交付重发等待经设置中心覆盖值下发（settings.json 预置，注册即对齐）；
// 覆盖值生效以 settings 事件（cause=register）确认。周期对账的首轮间隔在进程启动时读取，
// 与覆盖值下发存在先后竞态（生产实现如此，测试不改它）：首轮最坏沿用默认 30s，故对账相关
// 的等待上限放到 45s 覆盖该最坏情形，保证连跑不抖。
//
// 严格模式（第四步 B）：中心与全部 Go 服务按助手的登记参数启动（注册令牌 + 独立签名密钥 +
// 严格入站）；假门户 / 假审批 / 假工具 / 观察者用 h.RegisterStub 以严格口径登记；测试客户端
// （发消息 e2e-boss、发账本唤醒 session）一律用 h.DialAs 以登记身份连接。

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
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
)

// ---------- 起栈替身 ----------

// s4Enroll 登记本文件起栈要用的全部名字（设置中心 / session / experience / 假审批 /
// 假门户 / 观察者），再补上用例自己的名字（shell / reasoner / 假工具）。
// 必须在 h.Bootstrap 之前调用。
func s4Enroll(h *authHarness, extra ...string) {
	h.Enroll(append([]string{
		"settings-center", "session", "experience", "e2e-approval", "e2e-boss", "e2e-observer",
	}, extra...)...)
}

// s4StrictCenter 起严格模式的 settings-center（-auth-mode strict + 引导密钥），并把 session
// 的设置覆盖值预置进 settings.json（注册即对齐）。overrides 为空时不落覆盖值。
func s4StrictCenter(t *testing.T, h *authHarness, overrides map[string]string) string {
	t.Helper()
	bin := h.CenterBinary(t)
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	if len(overrides) > 0 {
		raw, err := json.Marshal(map[string]any{"version": 1, "overrides": map[string]any{"session": overrides}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(settingsPath, raw, 0o644); err != nil {
			t.Fatalf("写 settings.json 失败: %v", err)
		}
	}
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port), "-settings", settingsPath)...)
	waitWSReady(t, url, 60*time.Second)
	h.AttachCenter(t, url)
	return url
}

// s4WaitSettingApplied 等设置中心把某服务某键下发成功（settings 事件里该键 OK）。
// 覆盖值「中心已存」不等于「服务已生效」，这里认的是服务侧生效回执。
func s4WaitSettingApplied(t *testing.T, rec *settingsRecorder, service, key string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		evs := append([]protocol.SettingsEventPayload(nil), rec.events...)
		rec.mu.Unlock()
		for _, ev := range evs {
			if ev.Service != service {
				continue
			}
			for _, r := range ev.Results {
				if r.Key == key && r.OK {
					return
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 %s.%s 下发生效超时（服务侧未确认应用该覆盖值）", service, key)
}

// s4StrictObserver 以严格口径注册「设置热链观察者」，返回它的签名连接与事件记录器：
// 签名 hello + 注册令牌 + 公钥（中心只把 settings 事件广播给**已注册连接**，所以要登记的
// 正是这条连接），每 5 秒心跳保活（中心按 15s 兜底、2× 判离线）。
//
// 名字取 e2e-observer：callJump 的 from 就是它，strict 下帧的 from.id 必须等于连接身份。
func s4StrictObserver(t *testing.T, h *authHarness) (*spv2.Client, *settingsRecorder) {
	t.Helper()
	const name = "e2e-observer"
	rec := &settingsRecorder{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, h.centerURL,
		spv2.WithHelloAuthSigner(h.signer(t, name)),
		spv2.WithOnEvent(rec.onEvent),
	)
	if err != nil {
		t.Fatalf("观察者以 %q 身份连接设置中心失败: %v", name, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{
			Name: name, Addr: authCallerPlaceholderAddr, Description: "设置热链观察者",
			EnrollToken: h.token(t, name), Pubkey: h.pubkey(t, name),
		})
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		t.Fatalf("观察者 %s 注册失败: %v", name, err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				ev, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"),
					"heartbeat", protocol.HeartbeatPayload{Status: "ok"})
				if err != nil {
					continue
				}
				_ = c.Send(ev)
			}
		}
	}()
	return c, rec
}

// s4StartReasoner 起严格模式的 reasoner（接假 LLM、不复盘、秘密不落盘、攒批唤醒），
// 返回 URL 与进程句柄。logPath 非空时把该实例的 stdout/stderr 单独落盘
// （跨实例接力用例用来区分两个进程）。
func s4StartReasoner(t *testing.T, h *authHarness, centerURL, llmURL, logPath string) (string, *exec.Cmd) {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/reasoner")
	port := freePort(t)
	url := spv2URL(port)
	args := append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-llm-base", llmURL,
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-secret-file", "-",
		"-reflect=false",
		"-tool-notify", "batch",
	)
	cmd := exec.Command(bin, args...)
	if logPath != "" {
		f, err := os.Create(logPath)
		if err != nil {
			t.Fatalf("建实例日志文件失败: %v", err)
		}
		cmd.Stdout = f
		cmd.Stderr = f
		t.Cleanup(func() { _ = f.Close() })
	} else {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stdout
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	waitWSReady(t, url, 60*time.Second)
	return url, cmd
}

// s4LLM 是上下文驱动的 OpenAI 兼容假模型（无状态单步剧本，不依赖进程序号）：
//   - 上下文还没有任何工具活动 → 派发首个工具（toolName/args）；
//   - 看到终态标记（doneMarker）且本轮还没答过 → 判定 done + 最终答复（finalText）合一交付；
//   - 看到终态标记但已答过 → 静默收尾（不重复交付）；
//   - 工具已派发但终态未到 → 空响应停车（等下一次账本唤醒）。
//
// gate=true 时首个请求先通知 arrived、再等 release 才回应——用来在「模型调用进行中」
// 精确插入重复唤醒（验证认领围栏 conflict）。
type s4LLM struct {
	mu       sync.Mutex
	calls    int
	requests []map[string]any
	srv      *httptest.Server

	toolName   string
	toolArgs   string
	doneMarker string
	finalText  string

	arrived     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

// releaseGate 放行首个模型调用（幂等）；测试清理也会调它，保证任何失败路径下
// 被 gate 停住的 handler 都能返回，httptest.Server.Close 不会挂在活跃连接上。
func (l *s4LLM) releaseGate() {
	if l.release != nil {
		l.releaseOnce.Do(func() { close(l.release) })
	}
}

func s4StartLLM(t *testing.T, toolName, toolArgs, doneMarker, finalText string, gate bool) *s4LLM {
	t.Helper()
	l := &s4LLM{toolName: toolName, toolArgs: toolArgs, doneMarker: doneMarker, finalText: finalText}
	if gate {
		l.arrived = make(chan struct{}, 1)
		l.release = make(chan struct{})
	}
	l.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		l.mu.Lock()
		l.calls++
		n := l.calls
		l.requests = append(l.requests, req)
		l.mu.Unlock()

		if n == 1 && l.release != nil {
			select {
			case l.arrived <- struct{}{}:
			default:
			}
			select {
			case <-l.release:
			case <-time.After(60 * time.Second): // 兜底：即便清理没放行，handler 也绝不永久挂住
			}
		}

		dispatched, hasDone, answered := false, false, false
		msgs, _ := req["messages"].([]any)
		for _, raw := range msgs {
			m, _ := raw.(map[string]any)
			role, _ := m["role"].(string)
			content, _ := m["content"].(string)
			if role == "tool" {
				dispatched = true
			}
			if tcs, ok := m["tool_calls"].([]any); ok && len(tcs) > 0 {
				dispatched = true
			}
			if strings.Contains(content, l.doneMarker) {
				hasDone = true
			}
			if role == "assistant" && content == l.finalText {
				answered = true
			}
		}

		toolCall := func(id, name, arguments string) map[string]any {
			return map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": name, "arguments": arguments},
			}}}
		}
		judge := func(silent bool) map[string]any {
			args := `{"status":"done"}`
			if silent {
				args = `{"status":"done","silent":true}`
			}
			return map[string]any{"id": "call_judge", "type": "function",
				"function": map[string]any{"name": "task_status", "arguments": args}}
		}
		var msg map[string]any
		switch {
		case hasDone && answered:
			msg = map[string]any{"role": "assistant", "tool_calls": []any{judge(true)}}
		case hasDone:
			msg = map[string]any{"role": "assistant", "content": l.finalText, "tool_calls": []any{judge(false)}}
		case !dispatched:
			msg = toolCall("call_first", l.toolName, l.toolArgs)
		default:
			msg = map[string]any{"role": "assistant", "content": ""}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(l.srv.Close)
	if gate {
		// 清理按 LIFO：先放行 gate 再关服务器，handler 才能返回、Close 才不挂。
		t.Cleanup(l.releaseGate)
	}
	return l
}

// s4StartFailAfterToolLLM：第一次模型请求返回工具调用；之后的模型请求返回 HTTP 500，
// 用于验收「永不回报工具的 wait_expired 判断步骤模型失败 → 触发 completed、work stalled、
// 等待人工 retry、不自动唤醒」（#142 Q2 + R8/R9 边界）。
func s4StartFailAfterToolLLM(t *testing.T, toolName, toolArgs string) *s4LLM {
	t.Helper()
	l := &s4LLM{toolName: toolName, toolArgs: toolArgs}
	l.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		l.mu.Lock()
		l.calls++
		n := l.calls
		l.requests = append(l.requests, req)
		l.mu.Unlock()
		if n > 1 {
			http.Error(w, "model unavailable during judgment step", http.StatusInternalServerError)
			return
		}
		msg := map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
			"id": "call_first", "type": "function",
			"function": map[string]any{"name": toolName, "arguments": toolArgs},
		}}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(l.srv.Close)
	return l
}

func (l *s4LLM) URL() string { return l.srv.URL }

func (l *s4LLM) Calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// s4Portal 是假门户替身：deliver 声明幂等（stubDeliverMethod），处理器计数 + 落通道。
// armKill 后，收到第一条 deliver 时先结束指定进程再回执——制造「交付已送达、收口前崩溃」窗口。
type s4Portal struct {
	delivered    chan string
	mu           sync.Mutex
	handlerCalls int
	deliverID    string
	deliverWork  string
	killCmd      *exec.Cmd
}

func (p *s4Portal) armKill(cmd *exec.Cmd) {
	p.mu.Lock()
	p.killCmd = cmd
	p.mu.Unlock()
}

func (p *s4Portal) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.handlerCalls
}

func s4StartPortal(t *testing.T, h *authHarness) *s4Portal {
	t.Helper()
	p := &s4Portal{delivered: make(chan string, 8)}
	srv := newStubServer(t, "e2e-boss", "S4 假门户", stubDeliverMethod())
	srv.Handle("deliver", func(_ context.Context, call *spv2.Call) error {
		var pl protocol.DeliverPayload
		if err := call.Frame.DecodeBody(&pl); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		p.mu.Lock()
		p.handlerCalls++
		p.deliverID, p.deliverWork = call.Frame.IdempotencyKey, call.Frame.Work
		first := p.handlerCalls == 1
		kc := p.killCmd
		p.mu.Unlock()
		select {
		case p.delivered <- pl.Text:
		default:
		}
		if first && kc != nil {
			// 先结束 reasoner 再回执：回执送不到 → 触发停在 completing（收口前崩溃窗口）。
			_ = kc.Process.Kill()
			_, _ = kc.Process.Wait()
		}
		return call.Reply(map[string]any{"ok": true})
	})
	hs := serveStub(t, srv)
	// 严格口径登记：签名 hello + 注册令牌 + 公钥（登记连接保持并心跳，对账最坏 30s 的用例
	// 必须保活，否则门户会被判离线、交付解析不到地址）。
	h.RegisterStub(t, srv, wsURL(hs))
	return p
}

// s4StartVoidTool 起「受理后永不补报」的假工具：long_running 方法，收到调用只回受理回执，
// 并按帧头 report_to 直报一条 accepted（让账本推进到 running），之后什么都不做。
// 严格模式下补报用 e2e-voidtool 的登记身份签名（名册解析与补报连接都在测试主 goroutine 里建好）。
func s4StartVoidTool(t *testing.T, h *authHarness) {
	t.Helper()
	m := spv2.Method{
		Name: "run", Shape: spv2.ShapeCall, Tool: true, LongRunning: true,
		Idempotent: true, IdempotencyTTLMS: 3600000,
		Input: map[string]any{"type": "object", "properties": map[string]any{
			"note": map[string]any{"type": "string"},
		}},
	}
	srv := newStubServer(t, "e2e-voidtool", "受理后永不补报的假工具", m)
	hs := serveStub(t, srv)
	h.RegisterStub(t, srv, wsURL(hs))
	centerClient := h.DialAs(t, "e2e-voidtool", h.centerURL)
	signer := h.signer(t, "e2e-voidtool")
	seed := h.keySeed(t, "e2e-voidtool")
	srv.Handle("run", func(_ context.Context, call *spv2.Call) error {
		itemID := "void-" + spv2.NewID()
		if call.Frame.ReportTo != nil && call.Frame.CallID != "" {
			rt, work, cid := call.Frame.ReportTo.ID, call.Frame.Work, call.Frame.CallID
			go func() {
				if err := s4ReportAccepted(t, centerClient, signer, seed, rt, work, cid, itemID); err != nil {
					t.Errorf("假工具直报 accepted 失败: %v", err)
				}
			}()
		}
		return call.Reply(map[string]any{"item_id": itemID, "phase": "queued"})
	})
}

// s4ReportAccepted 按帧头 report_to 经名册解析地址，以 e2e-voidtool 真身份 + 有效签名
// 直报一条 accepted（之后永不补报）。名册解析走已登记的 e2e-voidtool 连接；补报连接用
// 同一身份的签名器新建，payload 用同一私钥按 PA-01 摘要口径签名（strict 硬拒缺签）。
func s4ReportAccepted(t *testing.T, centerClient *spv2.Client, signer spv2.HelloAuthSigner, seed []byte, reportTo, work, callID, itemID string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	addr, err := s4ResolveAddr(ctx, centerClient, reportTo)
	if err != nil {
		return err
	}
	c, err := spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(signer))
	if err != nil {
		return err
	}
	defer c.Close()
	p := protocol.AsyncResultPayload{ItemID: itemID, Phase: "accepted", Text: "已受理（永不补报）",
		ReportID: spv2.NewID(), ReportSeq: 1}
	envlp, err := reportsig.Sign(reportsig.RawFields{
		Work: work, CallID: callID, SourceService: "e2e-voidtool", ReportID: p.ReportID,
		ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID, RawPhase: p.Phase, Final: p.Final, Text: p.Text,
	}, reportsig.RoleOwnerTool, seed)
	if err != nil {
		return err
	}
	p.SigAlg, p.SignerKeyFP, p.Sig = envlp.SigAlg, envlp.SignerKeyFP, append([]byte(nil), envlp.Sig...)
	f, err := spv2.NewCall(work, spv2.ServiceRef("e2e-voidtool"), spv2.ServiceRef(reportTo), "report_result", p)
	if err != nil {
		return err
	}
	f.CallID = callID
	if err := f.Validate(); err != nil {
		return err
	}
	_, err = c.Call(ctx, f)
	return err
}

// s4ResolveAddr 经设置中心名册把服务名解析成地址（工具按帧头 report_to 路由补报用）。
func s4ResolveAddr(ctx context.Context, c *spv2.Client, name string) (string, error) {
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("e2e-voidtool"), spv2.ServiceRef("settings-center"), "roster", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.Call(ctx, f)
	if err != nil {
		return "", err
	}
	var r protocol.RosterPayload
	if err := protocol.DecodeRaw(resp.Body, &r); err != nil {
		return "", err
	}
	for _, s := range r.Services {
		if s.Name == name {
			return s.Addr, nil
		}
	}
	return "", fmt.Errorf("名册里没有 %s", name)
}

// ---------- 消息 / 唤醒 / 等待 ----------

// s4SendMessage 以门户（e2e-boss）登记身份发起一轮对话（from 即结果归属方；帧头 work 即 work id）。
// 第四步 D：门户随帧带自己签发的主人令牌——reasoner 把它原样转发给会话落账，
// 后续步骤的 step_open 回执再带回，工具调用由账本裁定（cap_verify）。
func s4SendMessage(t *testing.T, h *authHarness, reasonerURL, work, conv, text string) (id, replyTo string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f, err := spv2.NewCall(work, spv2.ServiceRef("e2e-boss"), spv2.ServiceRef("reasoner"), "message",
		protocol.MessagePayload{Text: text, Conversation: conv,
			Sender: &protocol.Sender{Channel: "private", ID: "e2e-boss", Owner: true}})
	if err != nil {
		t.Fatal(err)
	}
	f.Cap = h.OwnerCap(t, "e2e-boss")
	reply, err := h.DialAs(t, "e2e-boss", reasonerURL).Call(ctx, f)
	if err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}
	if reply.Work != work || f.ID == "" || reply.ReplyTo != f.ID {
		t.Fatalf("message 回执错配: work=%s/%s id=%s reply_to=%s", work, reply.Work, f.ID, reply.ReplyTo)
	}
	return f.ID, reply.ReplyTo
}

// s4SendMessageAsync 异步发起一轮对话，回执误差经通道返回。
// 用途：message 的 store(wake:true) 会同步唤醒 reasoner 跑第一步（模型调用在唤醒内），
// 要把首个模型调用停住并在「租约持有中」插入重复唤醒，就不能让发消息阻塞测试主流程。
// 连接由调用方在测试主 goroutine 里用 h.DialAs 建好（h.DialAs 失败要能直接判失败）。
func s4SendMessageAsync(t *testing.T, c *spv2.Client, work, conv, text, token string) <-chan error {
	t.Helper()
	ch := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		f, err := spv2.NewCall(work, spv2.ServiceRef("e2e-boss"), spv2.ServiceRef("reasoner"), "message",
			protocol.MessagePayload{Text: text, Conversation: conv,
				Sender: &protocol.Sender{Channel: "private", ID: "e2e-boss", Owner: true}})
		if err != nil {
			ch <- err
			return
		}
		f.Cap = token
		_, err = c.Call(ctx, f)
		ch <- err
	}()
	return ch
}

// s4SendResume 以会话服务身份补发一帧 resume（模拟通知重复投递），返回本步可观察结局。
func s4SendResume(t *testing.T, rc *spv2.Client, work, kind, item string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	f, err := spv2.NewCall(work, spv2.ServiceRef("session"), spv2.ServiceRef("reasoner"), "resume",
		protocol.ResumePayload{Work: work, Trigger: protocol.Trigger{Kind: kind, Item: item}, Phase: "reason"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rc.Call(ctx, f)
	if err != nil {
		t.Fatalf("重复 resume 调用失败（work=%s trigger=%s/%s）: %v", work, kind, item, err)
	}
	var out struct {
		Status string `msgpack:"status"`
	}
	if err := protocol.DecodeRaw(resp.Body, &out); err != nil {
		t.Fatalf("重复 resume 回执无法解码: %v", err)
	}
	return out.Status
}

func s4WaitDeliver(t *testing.T, p *s4Portal, timeout time.Duration, what string) string {
	t.Helper()
	select {
	case txt := <-p.delivered:
		return txt
	case <-time.After(timeout):
		t.Fatalf("超时（%s）：门户未收到 deliver（%s）", timeout, what)
		return ""
	}
}

func s4AssertNoMoreDeliver(t *testing.T, p *s4Portal, window time.Duration) {
	t.Helper()
	select {
	case txt := <-p.delivered:
		t.Fatalf("门户收到了第二份最终答复: %q", txt)
	case <-time.After(window):
	}
}

// ---------- 账本只读断言 ----------

// s4WaitTaskDone 等该会话的任务收口为 done（task_finish 落 tasks.status）。
func s4WaitTaskDone(t *testing.T, db *sql.DB, conv string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（无 task 行）"
	for time.Now().Before(deadline) {
		var status string
		err := db.QueryRow(`SELECT status FROM tasks WHERE conversation_id = ? ORDER BY updated_at DESC LIMIT 1`, conv).Scan(&status)
		if err == nil {
			last = status
			if status == "done" {
				return
			}
		} else if err != sql.ErrNoRows {
			t.Fatalf("读 tasks 失败: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待会话=%s 任务收口 done 超时（最后观测: %s）", conv, last)
}

// s4WaitWorkDone 等该 work 收口为 done（works.status）。S4 缺口修复后，异步收尾经
// 「推理认领 waiting→running、final/交付收口 running→done」的合法迁移到达终态，
// 不再停在 waiting（见 spv2.CanTransition：waiting→done 仍非法，未改表放宽）。
func s4WaitWorkDone(t *testing.T, db *sql.DB, work string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（无 work 行）"
	for time.Now().Before(deadline) {
		var status string
		err := db.QueryRow(`SELECT status FROM works WHERE id = ?`, work).Scan(&status)
		if err == nil {
			last = status
			if status == "done" {
				return
			}
		} else if err != sql.ErrNoRows {
			t.Fatalf("读 works 失败: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 work=%s 收口 done 超时（最后观测: %s）", work, last)
}

func s4WaitDeliveryState(t *testing.T, db *sql.DB, work, want string, timeout time.Duration) (deliverID string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（无 deliveries 行）"
	for time.Now().Before(deadline) {
		var id, state string
		err := db.QueryRow(`SELECT deliver_id, state FROM deliveries WHERE work = ? LIMIT 1`, work).Scan(&id, &state)
		if err == nil {
			last = id + "/" + state
			if state == want {
				return id
			}
		} else if err != sql.ErrNoRows {
			t.Fatalf("读 deliveries 失败: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 work=%s 交付状态=%s 超时（最后观测: %s）", work, want, last)
	return ""
}

func s4TriggerState(t *testing.T, db *sql.DB, work, kind string) (state, item string) {
	t.Helper()
	err := db.QueryRow(
		`SELECT state, trigger_item FROM trigger_states WHERE work = ? AND trigger_kind = ? ORDER BY created_at DESC LIMIT 1`,
		work, kind).Scan(&state, &item)
	if err != nil {
		t.Fatalf("读 trigger_states（work=%s kind=%s）失败: %v", work, kind, err)
	}
	return state, item
}

// s4LedgerDigest 是某 work 在账本上的完整可观察快照：重复 resume 的受理回执只表示
// 「已收到」，是否真的没有第二次认领 / 落账，只由账本与模型调用计数说话。
type s4LedgerDigest struct {
	WorkStatus   string
	TriggerState string
	ClaimID      string
	LeaseUntil   string
	Redispatch   int
	Calls        int
	Reports      int
	Messages     int
	StepCalls    int
	Deliveries   int
	TriggerRows  int
}

// s4DigestLedger 读该 work 的账本快照（测试主 goroutine 直接读只读连接）。
func s4DigestLedger(t *testing.T, db *sql.DB, work string) s4LedgerDigest {
	t.Helper()
	var d s4LedgerDigest
	if err := db.QueryRow(`SELECT status FROM works WHERE id = ?`, work).Scan(&d.WorkStatus); err != nil {
		t.Fatalf("读 works 快照失败: %v", err)
	}
	if err := db.QueryRow(
		`SELECT state, claim_id, lease_until, redispatch_count FROM trigger_states WHERE work = ? AND trigger_kind = 'user' ORDER BY created_at DESC LIMIT 1`,
		work).Scan(&d.TriggerState, &d.ClaimID, &d.LeaseUntil, &d.Redispatch); err != nil {
		t.Fatalf("读 trigger_states 快照失败: %v", err)
	}
	d.Calls = m1Count(t, db, `SELECT COUNT(*) FROM calls WHERE work = ?`, work)
	d.Reports = m1Count(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work)
	d.Messages = m1Count(t, db, `SELECT COUNT(*) FROM messages WHERE work_id = ?`, work)
	d.StepCalls = m1Count(t, db, `SELECT COUNT(*) FROM step_calls WHERE work = ?`, work)
	d.Deliveries = m1Count(t, db, `SELECT COUNT(*) FROM deliveries WHERE work = ?`, work)
	d.TriggerRows = m1Count(t, db, `SELECT COUNT(*) FROM trigger_states WHERE work = ?`, work)
	return d
}

func s4WaitTriggerState(t *testing.T, db *sql.DB, work, kind, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（无触发行）"
	for time.Now().Before(deadline) {
		var state string
		err := db.QueryRow(
			`SELECT state FROM trigger_states WHERE work = ? AND trigger_kind = ? ORDER BY created_at DESC LIMIT 1`,
			work, kind).Scan(&state)
		if err == nil {
			last = state
			if state == want {
				return
			}
		} else if err != sql.ErrNoRows {
			t.Fatalf("读 trigger_states 失败: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 work=%s kind=%s 触发状态=%s 超时（最后观测: %s）", work, kind, want, last)
}

// s4WaitCallPhase 轮询 calls 行直到 phase 到达指定值（按 work 取，不限服务——
// m1WaitCall 钉死 service='shell'，假工具用例要用服务无关的版本）。
func s4WaitCallPhase(t *testing.T, db *sql.DB, work, wantPhase string, timeout time.Duration) m1CallRow {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（还没有 calls 行）"
	for time.Now().Before(deadline) {
		var r m1CallRow
		err := db.QueryRow(
			`SELECT id, COALESCE(remote_item_id, ''), observe_state, exec_state,
			        COALESCE(phase, ''), COALESCE(reason, '')
			   FROM calls WHERE work = ? ORDER BY created_at DESC LIMIT 1`, work,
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

// s4WaitReceiptPhase 轮询 report_receipts 直到该 work 出现指定阶段的补报（不限来源服务）。
func s4WaitReceiptPhase(t *testing.T, db *sql.DB, work, phase string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var callID string
		err := db.QueryRow(`SELECT call_id FROM report_receipts WHERE work = ? AND phase = ? LIMIT 1`, work, phase).Scan(&callID)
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

func s4WaitWorkStatus(t *testing.T, db *sql.DB, work, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（无 work 行）"
	for time.Now().Before(deadline) {
		var status string
		err := db.QueryRow(`SELECT status FROM works WHERE id = ?`, work).Scan(&status)
		if err == nil {
			last = status
			if status == want {
				return
			}
		} else if err != sql.ErrNoRows {
			t.Fatalf("读 works 状态失败: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 work=%s 状态=%s 超时（最后观测: %s）", work, want, last)
}

func s4WaitCallRunning(t *testing.T, db *sql.DB, work string, timeout time.Duration) m1CallRow {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（还没有 calls 行）"
	for time.Now().Before(deadline) {
		var r m1CallRow
		err := db.QueryRow(
			`SELECT id, COALESCE(remote_item_id, ''), observe_state, exec_state,
			        COALESCE(phase, ''), COALESCE(reason, '')
			   FROM calls WHERE work = ? ORDER BY created_at DESC LIMIT 1`, work,
		).Scan(&r.ID, &r.Remote, &r.Observe, &r.Exec, &r.Phase, &r.Reason)
		if err == nil {
			last = fmt.Sprintf("%+v", r)
			if r.Exec == "running" {
				return r
			}
		} else if err != sql.ErrNoRows {
			t.Fatalf("读 calls 行失败: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 work=%s 的 calls 行 exec=running 超时（最后观测: %s）", work, last)
	return m1CallRow{}
}

type s4JudgmentRow struct {
	id, kind, callID, basis, uncertainty, recommendedAction string
}

func s4WaitJudgment(t *testing.T, db *sql.DB, work, callID, kind string, timeout time.Duration) s4JudgmentRow {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "（无判断行）"
	for time.Now().Before(deadline) {
		var j s4JudgmentRow
		err := db.QueryRow(
			`SELECT judgment_id, kind, COALESCE(call_id, ''), basis_json, uncertainty, recommended_action
			   FROM local_judgments WHERE work = ? AND call_id = ? AND kind = ?
			  ORDER BY created_at DESC, rowid DESC LIMIT 1`, work, callID, kind,
		).Scan(&j.id, &j.kind, &j.callID, &j.basis, &j.uncertainty, &j.recommendedAction)
		if err == nil {
			return j
		}
		if err != sql.ErrNoRows {
			t.Fatalf("读 local_judgments 失败: %v", err)
		}
		last = "（无匹配判断行）"
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 work=%s call=%s 的 %s 判断超时: %s", work, callID, kind, last)
	return s4JudgmentRow{}
}

// ---------- 用例 ----------

// TestS4RestartResumesInflight：验收①——重启不丢在途结果并自动续跑收尾。
func TestS4RestartResumesInflight(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	s4Enroll(h, "shell", "reasoner")
	h.Bootstrap(t)
	centerURL := s4StrictCenter(t, h, map[string]string{"reconcile.interval_ms": "300"})
	obs, rec := s4StrictObserver(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	sessURL, _ := startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	s4WaitSettingApplied(t, rec, "session", "reconcile.interval_ms", 30*time.Second)
	_ = sessURL
	m1StrictApproval(t, h)
	m1StrictStartShell(t, h, centerURL, dir, bash)

	portal := s4StartPortal(t, h)
	llm := s4StartLLM(t, "shell__run", `{"command":"sleep 4 && echo s4-restart-ok"}`,
		"命令执行完成", "S4 重启续跑答复", false)
	reasonerURL, rsCmd := s4StartReasoner(t, h, centerURL, llm.URL(), "")

	waitRosterHas(t, obs, "reasoner", 60*time.Second)
	waitRosterHas(t, obs, "session", 10*time.Second)
	waitRosterHas(t, obs, "experience", 10*time.Second)
	waitRosterHas(t, obs, "shell", 10*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 10*time.Second)

	const work = "w-s4-restart"
	s4SendMessage(t, h, reasonerURL, work, "s4-restart-conv", "跑一条慢命令，验证重启续跑")

	db := openLedgerDB(t, dbFile)
	// approved 入账 = 命令即将/正在执行（sleep 4 留出杀进程窗口）。
	callID := m1WaitReceiptPhase(t, db, work, "approved", 60*time.Second)

	// 命令仍在执行：结束 reasoner 并确认退出。
	if err := rsCmd.Process.Kill(); err != nil {
		t.Fatalf("杀 reasoner 失败: %v", err)
	}
	if _, err := rsCmd.Process.Wait(); err != nil {
		t.Fatalf("等 reasoner 退出失败: %v", err)
	}

	// reasoner 已死，终态仍必须到账本（工具直报 session，不经过 reasoner）。
	done := m1WaitCall(t, db, work, "done", 30*time.Second)
	if done.ID != callID {
		t.Fatalf("终态落在另一条 call 上: %q != %q", done.ID, callID)
	}
	if done.Exec != "done" || done.Observe != "closed" {
		t.Fatalf("在途结果终态不符: %+v", done)
	}
	m1AssertReceiptChain(t, m1Receipts(t, db, callID), "accepted", "approved", "done")

	// 同名重启 reasoner（新端口、重新注册）→ 名册指向它。
	reasonerURL2, _ := s4StartReasoner(t, h, centerURL, llm.URL(), "")
	waitRosterAddr(t, obs, "reasoner", reasonerURL2, 60*time.Second)

	// 对账唤醒续跑收尾：门户收到答复（首轮对账最坏沿用默认 30s，上限放宽到 45s）。
	text := s4WaitDeliver(t, portal, 45*time.Second, "重启后对账唤醒续跑收尾")
	if text != "S4 重启续跑答复" {
		t.Fatalf("交付文本不符: %q", text)
	}
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)

	// 会话记录里有该命令的结果；work 收口为 done。
	msgs := m1ToolMessages(t, db, work, callID)
	found := false
	for _, m := range msgs {
		if strings.Contains(m, "s4-restart-ok") && strings.Contains(m, "命令执行完成") {
			found = true
		}
	}
	if !found {
		t.Fatalf("会话记录应含命令输出标记与完成文案: %v", msgs)
	}
	s4WaitTaskDone(t, db, "s4-restart-conv", 15*time.Second)
	s4WaitWorkDone(t, db, work, 15*time.Second)
	t.Logf("验收①通过：重启不丢在途结果，同名重启后对账唤醒续跑收尾（模型共 %d 次调用）", llm.Calls())
}

// TestS4CrossInstanceRelay：验收②——相邻两步由两个不同实例接力。
func TestS4CrossInstanceRelay(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	const probe = "e2e-relay-check"
	s4Enroll(h, "shell", "reasoner", probe)
	h.Bootstrap(t)
	centerURL := s4StrictCenter(t, h, nil)
	obs, _ := s4StrictObserver(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	sessionURL, _ := startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	m1StrictApproval(t, h)
	m1StrictStartShell(t, h, centerURL, dir, bash)

	portal := s4StartPortal(t, h)
	// 两个实例各接一个假 LLM 端点：哪个进程调了模型，由对应端点的计数钉死。
	// 命令只在名册接管后放行。相对路径由 shell 在本用例独有的根目录下解析。
	const relayArgs = `{"command":": > relay-started || exit 1; until [ -f relay-release ]; do [ $SECONDS -lt 180 ] && sleep 0.05 || exit 1; done; echo s4-relay-ok"}`
	llm1 := s4StartLLM(t, "shell__run", relayArgs, "命令执行完成", "S4 接力答复", false)
	reasonerURL1, cmd1 := s4StartReasoner(t, h, centerURL, llm1.URL(), filepath.Join(dir, "reasoner-1.log"))

	waitRosterHas(t, obs, "reasoner", 60*time.Second)
	waitRosterHas(t, obs, "session", 10*time.Second)
	waitRosterHas(t, obs, "experience", 10*time.Second)
	waitRosterHas(t, obs, "shell", 10*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 10*time.Second)

	const work = "w-s4-relay"
	release := filepath.Join(dir, "relay-release")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600) })
	s4SendMessage(t, h, reasonerURL1, work, "s4-relay-conv", "跑一条慢命令，验证跨实例接力")

	db := openLedgerDB(t, dbFile)
	callID := m1WaitReceiptPhase(t, db, work, "approved", 60*time.Second)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "relay-started")); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatalf("读取接力命令启动标记失败: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待接力命令启动超时，已收到的补报: %+v", m1Receipts(t, db, callID))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 第一步（派发）已由实例 1 完成。
	if n := llm1.Calls(); n != 1 {
		t.Fatalf("第一步后实例 1 的模型调用数 = %d, want 1", n)
	}

	// 命令执行期间启动实例 2，同名重新注册 → 名册指向它。
	llm2 := s4StartLLM(t, "shell__run", relayArgs, "命令执行完成", "S4 接力答复", false)
	reasonerURL2, cmd2 := s4StartReasoner(t, h, centerURL, llm2.URL(), filepath.Join(dir, "reasoner-2.log"))
	waitRosterAddr(t, obs, "reasoner", reasonerURL2, 60*time.Second)
	if cmd1.Process.Pid == cmd2.Process.Pid {
		t.Fatal("两个实例进程号相同，接力前提不成立")
	}
	// 中心名册先更新，session 异步接收。接管后才注册的新身份能握手，说明 session 已收到后续快照。
	if !h.DialAs(t, probe, sessionURL).Handshook() {
		t.Fatal("session 尚未确认接管后的名册")
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatalf("放行接力命令失败: %v", err)
	}

	// 命令完成 → 唤醒到达实例 2 → 第二步（收尾）由它完成 → 门户收到答复。
	text := s4WaitDeliver(t, portal, 45*time.Second, "命令完成后唤醒第二个实例收尾")
	if text != "S4 接力答复" {
		t.Fatalf("交付文本不符: %q", text)
	}
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)

	// 证据：实例 1 只处理了第一步（1 次模型调用），第二步的模型调用在实例 2 的端点上。
	if n := llm1.Calls(); n != 1 {
		t.Fatalf("实例 1 的模型调用数 = %d, want 1（第二步不该落在实例 1）", n)
	}
	if n := llm2.Calls(); n < 1 {
		t.Fatalf("实例 2 的模型调用数 = %d, want >=1（第二步应由实例 2 完成）", n)
	}
	row := m1WaitCall(t, db, work, "done", 20*time.Second)
	if row.ID != callID {
		t.Fatalf("终态 call 不符: %q != %q", row.ID, callID)
	}
	m1AssertReceiptChain(t, m1Receipts(t, db, callID), "accepted", "approved", "done")
	msgs := strings.Join(m1ToolMessages(t, db, work, callID), "\n")
	if !strings.Contains(msgs, "命令执行完成（退出码 0") || !strings.Contains(msgs, "[stdout]\ns4-relay-ok") {
		t.Fatalf("接力命令未正常放行: %s", msgs)
	}
	s4WaitTaskDone(t, db, "s4-relay-conv", 15*time.Second)
	s4WaitWorkDone(t, db, work, 15*time.Second)
	t.Logf("验收②通过：实例1(pid=%d)模型调用=%d，实例2(pid=%d)模型调用=%d，第二步由实例2完成",
		cmd1.Process.Pid, llm1.Calls(), cmd2.Process.Pid, llm2.Calls())
}

// TestS4DuplicateWakeExecutesOnce：验收③——重复唤醒下外部副作用命令恰好执行一次。
func TestS4DuplicateWakeExecutesOnce(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	s4Enroll(h, "shell", "reasoner")
	h.Bootstrap(t)
	centerURL := s4StrictCenter(t, h, nil)
	obs, _ := s4StrictObserver(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	m1StrictApproval(t, h)
	m1StrictStartShell(t, h, centerURL, dir, bash)

	portal := s4StartPortal(t, h)
	marker := filepath.Join(dir, "runs.txt")
	// sleep 5：给「命令执行中再发重复 resume → 等后台让位 → 账本零改动」留足观察窗，
	// 保证观察窗内命令尚未结束、终态补报不会先改变账本快照。
	command := fmt.Sprintf("sleep 5 && printf 'x\\n' >> '%s'", filepath.ToSlash(marker))
	args, _ := json.Marshal(map[string]any{"command": command})
	// gate：首个模型调用先停住，便于在「认领租约持有中」精确插入重复唤醒。
	llm := s4StartLLM(t, "shell__run", string(args), "命令执行完成", "S4 恰好一次答复", true)
	reasonerURL, _ := s4StartReasoner(t, h, centerURL, llm.URL(), "")

	waitRosterHas(t, obs, "reasoner", 60*time.Second)
	waitRosterHas(t, obs, "session", 10*time.Second)
	waitRosterHas(t, obs, "experience", 10*time.Second)
	waitRosterHas(t, obs, "shell", 10*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 10*time.Second)

	const work = "w-s4-once"
	db := openLedgerDB(t, dbFile)
	// 异步发消息：store(wake:true) 同步唤醒第一步，首个模型调用被 gate 停住（租约持有中）。
	msgDone := s4SendMessageAsync(t, h.DialAs(t, "e2e-boss", reasonerURL), work, "s4-once-conv", "跑一条命令，验证重复唤醒恰好一次", h.OwnerCap(t, "e2e-boss"))
	select {
	case <-llm.arrived:
	case <-time.After(30 * time.Second):
		t.Fatal("超时：首个模型调用未到达（第一步没开起来）")
	}
	_, userItem := s4TriggerState(t, db, work, "user")
	// resume 已改为「校验通过即回 accepted、完整一步在后台跑」：重复唤醒的围栏权威在账本
	// （后台 step_open 的认领围栏），不在回执。每次重复 resume 后都等后台那一步撞完围栏，
	// 再断言账本快照逐项未动、模型调用次数未增。
	rc := h.DialAs(t, "session", reasonerURL)
	beforeHeld := s4DigestLedger(t, db, work)

	// 重复唤醒①：模型调用进行中（租约持有）再发同一 (work, user 触发) 的 resume →
	// 受理 accepted；后台 step_open 因租约被占冲突让位，账本零改动、不再调模型。
	if status := s4SendResume(t, rc, work, "user", userItem); status != "accepted" {
		t.Fatalf("租约持有中的重复 resume 应回受理回执 accepted，实际 %q", status)
	}
	time.Sleep(1 * time.Second)
	if got := s4DigestLedger(t, db, work); got != beforeHeld {
		t.Fatalf("租约持有中的重复 resume 改动了账本:\n before=%+v\n  after=%+v", beforeHeld, got)
	}
	if n := llm.Calls(); n != 1 {
		t.Fatalf("租约持有中的重复 resume 不应再调模型: 调用次数=%d（应 1）", n)
	}
	// 放行首个模型调用 → 第一步派发命令；message 受理回执随之返回。
	llm.releaseGate()
	select {
	case err := <-msgDone:
		if err != nil {
			t.Fatalf("message 未被受理: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("超时：message 受理回执未返回")
	}

	// 命令执行期间（approved 入账）再发同一触发的 resume → 受理 accepted；后台 step_open
	// 见触发已 completed 只补 ACK 直接退出，账本零改动、不调模型、不派发。
	callID := m1WaitReceiptPhase(t, db, work, "approved", 60*time.Second)
	beforeDone := s4DigestLedger(t, db, work)
	if status := s4SendResume(t, rc, work, "user", userItem); status != "accepted" {
		t.Fatalf("已收口触发的重复 resume 应回受理回执 accepted，实际 %q", status)
	}
	time.Sleep(1 * time.Second)
	if got := s4DigestLedger(t, db, work); got != beforeDone {
		t.Fatalf("已完成触发的重复 resume 改动了账本:\n before=%+v\n  after=%+v", beforeDone, got)
	}
	if n := llm.Calls(); n != 1 {
		t.Fatalf("已完成触发的重复 resume 不应再调模型: 调用次数=%d（应 1）", n)
	}

	// 命令完成 → 收尾交付。
	text := s4WaitDeliver(t, portal, 45*time.Second, "命令完成后收尾交付")
	if text != "S4 恰好一次答复" {
		t.Fatalf("交付文本不符: %q", text)
	}
	// 给潜在的重复派发留落地窗口，再数副作用 / 终态 / 答复。
	time.Sleep(1 * time.Second)
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)
	if n := m1CountLines(marker); n != 1 {
		t.Fatalf("重复唤醒下命令执行了 %d 次（应恰好 1 次）", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM calls WHERE work = ?`, work); n != 1 {
		t.Fatalf("该 work 应只有 1 条调用账本，实际 %d", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND final = 1`, work); n != 1 {
		t.Fatalf("该 work 应只有 1 条终态补报，实际 %d", n)
	}
	m1AssertReceiptChain(t, m1Receipts(t, db, callID), "accepted", "approved", "done")
	if portal.calls() != 1 {
		t.Fatalf("门户处理器被有效执行 %d 次（应恰好 1 次）", portal.calls())
	}
	s4WaitTaskDone(t, db, "s4-once-conv", 15*time.Second)
	s4WaitWorkDone(t, db, work, 15*time.Second)
	t.Logf("验收③通过：重复唤醒（accepted，后台 step_open 围栏让位，账本零改动）下副作用恰好一次、一条终态、一份答复")
}

// TestS4ExactlyOneDelivery：验收④——门户恰好收到一份最终答复（交付已送达、收口前崩溃）。
func TestS4ExactlyOneDelivery(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	s4Enroll(h, "shell", "reasoner")
	h.Bootstrap(t)
	centerURL := s4StrictCenter(t, h, map[string]string{"reconcile.interval_ms": "300", "deliver.retry_ms": "1000"})
	obs, rec := s4StrictObserver(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	s4WaitSettingApplied(t, rec, "session", "reconcile.interval_ms", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "deliver.retry_ms", 30*time.Second)
	m1StrictApproval(t, h)
	m1StrictStartShell(t, h, centerURL, dir, bash)

	portal := s4StartPortal(t, h)
	llm := s4StartLLM(t, "shell__run", `{"command":"echo s4-once-ok"}`,
		"命令执行完成", "S4 恰好一份答复", false)
	reasonerURL, rsCmd := s4StartReasoner(t, h, centerURL, llm.URL(), "")
	// 门户收到第一条 deliver 后立刻结束 reasoner：触发停在 completing（收口前崩溃）。
	portal.armKill(rsCmd)

	waitRosterHas(t, obs, "reasoner", 60*time.Second)
	waitRosterHas(t, obs, "session", 10*time.Second)
	waitRosterHas(t, obs, "experience", 10*time.Second)
	waitRosterHas(t, obs, "shell", 10*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 10*time.Second)

	const work = "w-s4-deliver"
	s4SendMessage(t, h, reasonerURL, work, "s4-deliver-conv", "跑一条命令，验证恰好一份答复")

	// 第一条 deliver 到达（门户处理器执行了一次，并随即结束了 reasoner）。
	text := s4WaitDeliver(t, portal, 45*time.Second, "第一条 deliver（随后 reasoner 被结束）")
	if text != "S4 恰好一份答复" {
		t.Fatalf("交付文本不符: %q", text)
	}
	if portal.calls() != 1 {
		t.Fatalf("第一条 deliver 后门户处理器应恰好执行 1 次，实际 %d", portal.calls())
	}

	db := openLedgerDB(t, dbFile)
	// 触发停在 completing（交付已落账、还没收口）。
	s4WaitTriggerState(t, db, work, "report", "completing", 15*time.Second)

	// 同名重启 reasoner → 对账以 deliver 阶段唤醒重发同一 deliver_id → 门户按幂等键去重。
	reasonerURL2, _ := s4StartReasoner(t, h, centerURL, llm.URL(), "")
	waitRosterAddr(t, obs, "reasoner", reasonerURL2, 60*time.Second)

	// 交付收口（deliveries.state=sent、触发 completed）；首轮对账最坏 30s，上限 45s。
	deliverID := s4WaitDeliveryState(t, db, work, "sent", 45*time.Second)
	s4WaitTriggerState(t, db, work, "report", "completed", 15*time.Second)

	// 恰好一份：处理器只被有效执行一次，观察窗口内没有第二份答复。
	time.Sleep(1 * time.Second)
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)
	if portal.calls() != 1 {
		t.Fatalf("重发后门户处理器被有效执行 %d 次（幂等去重应让它停在 1 次）", portal.calls())
	}
	if deliverID == "" {
		t.Fatal("交付意图 id 为空")
	}
	// S4 缺口修复：重发路径同样收尾任务——任务完结 + work 经合法迁移到 done。
	s4WaitTaskDone(t, db, "s4-deliver-conv", 15*time.Second)
	s4WaitWorkDone(t, db, work, 15*time.Second)
	t.Logf("验收④通过：交付已送达收口前崩溃，重启重发同一 deliver_id=%s，门户处理器恰好执行 1 次", deliverID)
}

// TestS4ExecTimeoutClosesTask：验收⑤（批 B 去合成口径，§5.1/§7.3/R9）——工具永不回报时，
// 执行期限到期只写 wait_expired 本地判断并经 judgment 触发唤醒；不合成 timeout 工具终态、
// 不写 report_receipts 终态/工具回执、不改 calls.phase。judgment 步模型失败按 #142 Q2 围栏
// 落 completed + work stalled 等人工（R8/R9），stalled 后周期对账不自动唤醒、不重复追加判断、
// 不再调模型、不产生任何交付；真实工具结果链仍只有 accepted 一条。
func TestS4ExecTimeoutClosesTask(t *testing.T) {
	h := newAuthHarness(t)
	s4Enroll(h, "e2e-voidtool", "reasoner")
	h.Bootstrap(t)
	centerURL := s4StrictCenter(t, h, map[string]string{"reconcile.interval_ms": "300", "call.exec_timeout_ms": "2500"})
	obs, rec := s4StrictObserver(t, h)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	startStrictSessionStackAt(t, h, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	s4WaitSettingApplied(t, rec, "session", "reconcile.interval_ms", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "call.exec_timeout_ms", 30*time.Second)
	s4StartVoidTool(t, h)

	portal := s4StartPortal(t, h)
	llm := s4StartFailAfterToolLLM(t, "e2e-voidtool__run", `{"note":"永不回报"}`)
	reasonerURL, _ := s4StartReasoner(t, h, centerURL, llm.URL(), "")

	waitRosterHas(t, obs, "reasoner", 60*time.Second)
	waitRosterHas(t, obs, "session", 10*time.Second)
	waitRosterHas(t, obs, "experience", 10*time.Second)
	waitRosterHas(t, obs, "e2e-voidtool", 10*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 10*time.Second)

	const work = "w-s4-timeout"
	s4SendMessage(t, h, reasonerURL, work, "s4-timeout-conv", "派一个永不回报的工具，验证超时判断边界")

	db := openLedgerDB(t, dbFile)
	// 工具真身份 + 有效签只报 accepted，之后永不补报：calls 推进到 running。
	callID := s4WaitReceiptPhase(t, db, work, "accepted", 60*time.Second)
	if row := s4WaitCallRunning(t, db, work, 10*time.Second); row.ID != callID || row.Exec != "running" || row.Phase != "" || row.Observe == "closed" {
		t.Fatalf("受理后 calls 应停在 running 且无工具终态: %+v (callID=%s)", row, callID)
	}

	// 执行期限到期：等待到期只写 local_judgments，并同事务登记 judgment 触发。
	j := s4WaitJudgment(t, db, work, callID, "wait_expired", 45*time.Second)
	for _, want := range []string{`"category":"call_state"`, `"category":"unknown_attempt"`, `"category":"session_assessment"`, "不是工具终态"} {
		if !strings.Contains(j.basis, want) {
			t.Fatalf("wait_expired 判断依据缺 %s: %s", want, j.basis)
		}
	}
	if !strings.Contains(j.recommendedAction, "人工") || !strings.Contains(j.uncertainty, "unknown") {
		t.Fatalf("wait_expired 建议/不确定性不明确: uncertainty=%q action=%q", j.uncertainty, j.recommendedAction)
	}
	var judgmentTriggers int
	if err := db.QueryRow(`SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind = 'judgment' AND trigger_item = ?`, work, j.id).Scan(&judgmentTriggers); err != nil {
		t.Fatalf("统计 judgment 触发失败: %v", err)
	}
	if judgmentTriggers != 1 {
		t.Fatalf("judgment 触发应指向判断 ID 且同事务存在: %d", judgmentTriggers)
	}
	// 去合成：不写合成终态回执、不写 timeout/failed 的 calls 终态、不写合成工具消息。
	if n := m1Count(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND final = 1`, work); n != 0 {
		t.Fatalf("不得出现本地合成的终态补报: %d", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work = ?`, work); n != 1 {
		t.Fatalf("真实回执链应只有 accepted 一条: %d", n)
	}
	row := s4WaitCallRunning(t, db, work, 10*time.Second)
	if row.Exec == "failed" || row.Exec == "done" || row.Phase == "timeout" || row.Phase == "failed" || row.Observe == "closed" {
		t.Fatalf("本地判断不得把 calls 压成工具终态: %+v", row)
	}
	for _, m := range m1ToolMessages(t, db, work, callID) {
		if strings.Contains(m, "已按终态标败") || strings.Contains(m, "exec_timeout") {
			t.Fatalf("会话记录不得出现合成的 timeout 终态工具消息: %s", m)
		}
	}

	// judgment 触发经现有 resume 链唤醒；judgment 步模型失败 → 触发 completed、work stalled。
	s4WaitTriggerState(t, db, work, "judgment", "completed", 45*time.Second)
	s4WaitWorkStatus(t, db, work, "stalled", 15*time.Second)
	if n := m1Count(t, db, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("该 work 应只有一条 wait_expired 判断: %d", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM deliveries WHERE work = ?`, work); n != 0 {
		t.Fatalf("判断不是工具报告，不得产生交付: %d", n)
	}
	// reasoner 既有 stepFail 通知（#142 Q2）：门户只收到一条「本轮推理失败、任务还开着可重试」
	// 的失败说明，不是工具终态、不是交付意图、也不是模型终稿。
	notice := s4WaitDeliver(t, portal, 15*time.Second, "judgment 步模型失败说明")
	if !strings.Contains(notice, "本轮推理失败") || !strings.Contains(notice, "任务还开着") {
		t.Fatalf("门户应只收到模型失败说明而非终稿交付: %q", notice)
	}
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)

	// R8/R9 已接受边界：stalled 后多轮对账不自动唤醒、不重复追加判断、不调模型、不产出交付。
	callsAtStall := llm.Calls()
	if callsAtStall < 2 {
		t.Fatalf("应至少有一次派发模型调用与一次 judgment 步模型调用，实际 %d", callsAtStall)
	}
	time.Sleep(2 * time.Second)
	if got := llm.Calls(); got != callsAtStall {
		t.Fatalf("stalled 后对账不得自动唤醒模型: calls %d -> %d", callsAtStall, got)
	}
	s4WaitWorkStatus(t, db, work, "stalled", time.Second)
	if n := m1Count(t, db, `SELECT COUNT(*) FROM local_judgments WHERE work = ?`, work); n != 1 {
		t.Fatalf("stalled 后对账不得重复追加判断: %d", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM deliveries WHERE work = ?`, work); n != 0 {
		t.Fatalf("stalled 等待人工期间不得产生交付: %d", n)
	}
	if n := m1Count(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND final = 1`, work); n != 0 {
		t.Fatalf("不得补写合成终态回执: %d", n)
	}
	var taskStatus string
	if err := db.QueryRow(`SELECT status FROM tasks WHERE conversation_id = ? ORDER BY updated_at DESC LIMIT 1`, "s4-timeout-conv").Scan(&taskStatus); err != nil {
		t.Fatalf("读任务状态: %v", err)
	}
	if taskStatus == "done" {
		t.Fatalf("stalled 等人工期间任务不应被自动收口为 done")
	}
	t.Logf("验收⑤通过（去合成）：工具永不回报只产 wait_expired 判断并唤醒；judgment 步失败后 work stalled 等人工，无合成终态/无交付/无自动重试（模型共 %d 次调用，后 %d 次为失败口径）", callsAtStall, callsAtStall-1)
}
