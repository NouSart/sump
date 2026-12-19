package server

// resume 切换到无状态单步（M2 S2-2）的端到端测试：真 reasoner 实例 + 真 WS。
// 一帧 resume（来源=会话服务）→ step_open 认领 → 调一次模型 → step_commit 落账
// → 派发 / 交付；处理完不保留任何会话内存状态。鉴权口径保持 M1（只认会话服务）。
// 旧 M1 黑板衔接实现（resumeReportLegacy）已删除（M2 S2-3）。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

// fireResumeStep 以 from 的身份向 reasoner 发一帧 resume（帧头 work = 载荷 Work）。
func fireResumeStep(t *testing.T, s *Server, from string, p protocol.ResumePayload) (map[string]any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := dialAs(t, ctx, s.WsURL(), "reasoner", from)
	call, err := spv2.NewCall(p.Work, spv2.ServiceRef(from), spv2.ServiceRef("reasoner"), "resume", p)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Call(ctx, call)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := protocol.DecodeRaw(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

// TestResumeStepGoesStateless：resume（kind=report）只回受理回执，后台走无状态路径——
// step_open → 模型 → step_commit(calls) → 异步派发；零黑板 / 零代写补报。
func TestResumeStepGoesStateless(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.fake.Replies = []llm.Message{{
		Role:      "assistant",
		ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work:    "w-step",
		Trigger: protocol.Trigger{Kind: "report", Item: "msg-1"},
		Report:  &protocol.ResumeReport{SourceService: "worker", RemoteItemID: "job-1", CallID: "call-1", Phase: "done", Text: "命令执行完成", Final: true},
	})
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("resume 应立即受理（accepted）: out=%v err=%v", out, err)
	}
	waitFor(t, "后台单步提交 calls 并派发", func() bool {
		snap := env.sess.snapshot()
		return len(snap.commits) == 1 && len(env.worker.framesSnapshot()) == 1
	})
	snap := env.sess.snapshot()
	if len(snap.opens) != 1 || snap.opens[0].Trigger.Kind != "report" || snap.opens[0].Trigger.Item != "msg-1" {
		t.Fatalf("resume 应经 step_open 认领（trigger 原样）: %+v", snap.opens)
	}
	if len(snap.commits) != 1 || snap.commits[0].Outcome.Calls == nil {
		t.Fatalf("应 step_commit(calls): %+v", snap.commits)
	}
	if len(env.worker.framesSnapshot()) != 1 {
		t.Fatal("异步工具应被派发一次")
	}
	// M1 的 report 摘要不再注入黑板：上下文由 step_open 组装，reasoner 零代写补报。
	if len(snap.reports) != 0 {
		t.Fatalf("异步调用不由 reasoner 补报: %+v", snap.reports)
	}
	if n := env.fake.CallCount(); n != 1 {
		t.Fatalf("单步只调一次模型: %d", n)
	}
	assertNoStepState(t, env.s)
}

// TestResumeStepFinalDelivers：resume → 模型最终答复 + 判定 → step_commit(final) → 入口 deliver。
func TestResumeStepFinalDelivers(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: "最终答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
	}}
	out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work: "w-step", Trigger: protocol.Trigger{Kind: "report", Item: "msg-1"},
	})
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("resume 应立即受理（accepted）: out=%v err=%v", out, err)
	}
	waitFor(t, "后台单步交付", func() bool {
		delivers, _ := env.portal.snapshot()
		return len(delivers) == 1
	})
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 || delivers[0].Payload.Text != "最终答复" {
		t.Fatalf("入口应收到一份交付: %+v", delivers)
	}
	waitFor(t, "final 落账", func() bool {
		snap := env.sess.snapshot()
		return len(snap.commits) == 1 && snap.commits[0].Outcome.Final != nil
	})
	assertNoStepState(t, env.s)
}

// TestResumeStepAcceptsNonReportKinds：user / retry / reflect 等触发都经同一条无状态路径
// （不再像 M1 那样只认 kind=report）。
func TestResumeStepAcceptsNonReportKinds(t *testing.T) {
	for _, kind := range []string{"user", "retry", "reflect", "reminder", "continue"} {
		t.Run(kind, func(t *testing.T) {
			env := startStepEnv(t, stepEnvOpts{})
			env.fake.Replies = []llm.Message{{
				Role: "assistant", Content: "答复",
				ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
			}}
			out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
				Work: "w-step", Trigger: protocol.Trigger{Kind: kind, Item: "msg-1"},
			})
			if err != nil || out["status"] != "accepted" {
				t.Fatalf("kind=%s 应立即受理（accepted）: out=%v err=%v", kind, out, err)
			}
			waitFor(t, "kind="+kind+" 后台单步落账", func() bool {
				snap := env.sess.snapshot()
				return len(snap.opens) == 1 && len(snap.commits) == 1 && snap.commits[0].Outcome.Final != nil
			})
			snap := env.sess.snapshot()
			if len(snap.opens) != 1 || snap.opens[0].Trigger.Kind != kind {
				t.Fatalf("step_open 应原样带触发 kind=%s: %+v", kind, snap.opens)
			}
			assertNoStepState(t, env.s)
		})
	}
}

// TestResumeStepRejectsNonSession：来源不是会话服务一律 permission_denied，零副作用。
func TestResumeStepRejectsNonSession(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	for _, from := range []string{"worker", "intruder", "portal"} {
		_, err := fireResumeStep(t, env.s, from, protocol.ResumePayload{
			Work: "w-step", Trigger: protocol.Trigger{Kind: "report", Item: "msg-1"},
		})
		if !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("来源 %q 应回 permission_denied，得到 %v", from, err)
		}
	}
	if n := env.fake.CallCount(); n != 0 {
		t.Fatalf("被拒绝的 resume 不应触发模型: %d", n)
	}
	snap := env.sess.snapshot()
	if len(snap.opens)+len(snap.commits) != 0 {
		t.Fatalf("被拒绝的 resume 零副作用: %+v", snap)
	}
	assertNoStepState(t, env.s)
}

// TestResumeStepWorkMismatch：帧头 work 与载荷不一致 → 明确报错，零副作用。
func TestResumeStepWorkMismatch(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := dialAs(t, ctx, env.s.WsURL(), "reasoner", "session")
	call, err := spv2.NewCall("other-work", spv2.ServiceRef("session"), spv2.ServiceRef("reasoner"), "resume",
		protocol.ResumePayload{Work: "w-step", Trigger: protocol.Trigger{Kind: "report", Item: "msg-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(ctx, call); err == nil {
		t.Fatal("帧头 work 与载荷不一致应报错")
	}
	if n := env.fake.CallCount(); n != 0 {
		t.Fatalf("形状错误不应触发模型: %d", n)
	}
	assertNoStepState(t, env.s)
}

// TestResumeStepSyncRedispatchExecutes：补派发阶段 sync=true 的调用在本步内执行并用
// report_result 入账（与首次派发同步工具一致），而不是重发派发帧。
func TestResumeStepSyncRedispatchExecutes(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	input, err := protocol.EncodePayload(map[string]any{"path": "a.txt", "content": "x"})
	if err != nil {
		t.Fatal(err)
	}
	env.sess.mu.Lock()
	env.sess.openResp = protocol.StepOpenResponse{
		Claimed: true, ClaimID: "claim-r", Phase: "redispatch",
		Context: stepReasonOpen().Context,
		Redispatch: []protocol.RedispatchItem{
			{CallID: "call-sync", Service: "files", Action: "save", Input: input, Sync: true},
		},
	}
	env.sess.mu.Unlock()
	out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work: "w-step", Trigger: protocol.Trigger{Kind: "report", Item: "msg-1"},
	})
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("resume 应立即受理（accepted）: out=%v err=%v", out, err)
	}
	waitFor(t, "后台补派发执行并补报、收口", func() bool {
		snap := env.sess.snapshot()
		return len(env.files.framesSnapshot()) == 1 && len(snap.reports) == 1 && len(snap.completes) == 1
	})
	// 同步工具在本步内被执行（files 替身收到一帧），且经 report_result 入账。
	if len(env.files.framesSnapshot()) != 1 {
		t.Fatalf("sync 调用应在本步内执行: %d", len(env.files.framesSnapshot()))
	}
	snap := env.sess.snapshot()
	if len(snap.reports) != 1 {
		t.Fatalf("sync 调用应经 report_result 入账一次: %+v", snap.reports)
	}
	r := snap.reports[0]
	if r.CallID != "call-sync" || r.From.ID != "reasoner" || !r.Payload.Final || r.Payload.Phase != "done" {
		t.Fatalf("sync 补报不符: %+v", r)
	}
	if len(snap.completes) != 1 {
		t.Fatalf("补派发后应 trigger_complete: %+v", snap.completes)
	}
	if n := env.fake.CallCount(); n != 0 {
		t.Fatalf("补派发不调用模型: %d", n)
	}
	assertNoStepState(t, env.s)
}

// TestResumeStepAsyncRedispatchResends：补派发阶段 sync=false 的调用仍重发派发帧
// （原 call_id / 原 input），不本步执行、不补报。
func TestResumeStepAsyncRedispatchResends(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	input, err := protocol.EncodePayload(protocol.ShellRunPayload{Command: "echo again"})
	if err != nil {
		t.Fatal(err)
	}
	env.sess.mu.Lock()
	env.sess.openResp = protocol.StepOpenResponse{
		Claimed: true, ClaimID: "claim-r", Phase: "redispatch",
		Context: stepReasonOpen().Context,
		Redispatch: []protocol.RedispatchItem{
			{CallID: "call-async", Service: "worker", Action: "run", Input: input},
		},
	}
	env.sess.mu.Unlock()
	out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work: "w-step", Trigger: protocol.Trigger{Kind: "report", Item: "msg-1"},
	})
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("resume 应立即受理（accepted）: out=%v err=%v", out, err)
	}
	waitFor(t, "后台补派发重发帧并收口", func() bool {
		snap := env.sess.snapshot()
		return len(env.worker.framesSnapshot()) == 1 && len(snap.completes) == 1
	})
	frames := env.worker.framesSnapshot()
	if len(frames) != 1 || frames[0].CallID != "call-async" || frames[0].IdempotencyKey != "call-async" {
		t.Fatalf("async 补派发帧头应与首次派发相同: %+v", frames)
	}
	var run protocol.ShellRunPayload
	if err := frames[0].DecodeBody(&run); err != nil || run.Command != "echo again" {
		t.Fatalf("补派发必须用原 input: %+v err=%v", run, err)
	}
	snap := env.sess.snapshot()
	if len(snap.reports) != 0 {
		t.Fatalf("async 补派发不由 reasoner 补报: %+v", snap.reports)
	}
	if strings.Contains(strings.Join(snap.statuses, ","), "waiting") {
		t.Fatalf("补派发不推进 work 状态: %v", snap.statuses)
	}
	assertNoStepState(t, env.s)
}

// slowStepLLM 是尾延迟模型替身：Chat 阻塞 delay，期间 ctx 被取消则立即返回 ctx.Err()
// （复现旧同步 resume 在 SPv2 默认 30s 动作时限下被取消、进入 stepFail 的路径）。
type slowStepLLM struct {
	delay   time.Duration
	entered chan struct{}
	once    sync.Once
}

func (f *slowStepLLM) Chat(ctx context.Context, _ llm.ChatRequest) (llm.ChatResult, error) {
	f.once.Do(func() { close(f.entered) })
	timer := time.NewTimer(f.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return llm.ChatResult{}, ctx.Err()
	case <-timer.C:
	}
	return llm.ChatResult{Message: llm.Message{
		Role:      "assistant",
		Content:   "慢模型最终答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
	}}, nil
}

// TestResumeSlowModelAcceptedPromptly：模型尾延迟超过 SPv2 默认 30s 动作时限时，resume 仍立即回
// accepted（不等模型、不被 10s/30s 请求超时打断）；后台单步用生命周期 ctx 跑到模型返回，
// 照常经 step_commit(final) 落账并交付，全程不出现迟到 stalled。
func TestResumeSlowModelAcceptedPromptly(t *testing.T) {
	slow := &slowStepLLM{delay: 31 * time.Second, entered: make(chan struct{})}
	env := startStepEnv(t, stepEnvOpts{client: slow})
	start := time.Now()
	out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work: "w-step", Trigger: protocol.Trigger{Kind: "user", Item: "msg-1"},
	})
	elapsed := time.Since(start)
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("慢模型下 resume 应立即回受理回执 accepted: out=%v err=%v（耗时 %s）", out, err, elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("resume 受理被慢模型阻塞: 耗时 %s（应远小于 10s/30s 请求超时）", elapsed)
	}
	select {
	case <-slow.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("后台单步没有开始调用模型")
	}
	deadline := time.Now().Add(40 * time.Second)
	for {
		delivers, _ := env.portal.snapshot()
		snap := env.sess.snapshot()
		if len(delivers) == 1 && len(snap.commits) == 1 && snap.commits[0].Outcome.Final != nil {
			if delivers[0].Payload.Text != "慢模型最终答复" {
				t.Fatalf("交付文本不符: %+v", delivers[0].Payload)
			}
			if hasStatus(snap.statuses, "stalled") {
				t.Fatalf("慢模型步不应被标 stalled: %v", snap.statuses)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("模型返回后后台单步未完成落账/交付: delivers=%d commits=%d statuses=%v",
				len(delivers), len(snap.commits), snap.statuses)
		}
		time.Sleep(50 * time.Millisecond)
	}
	assertNoStepState(t, env.s)
}

// panicLLM 是必 panic 的模型客户端替身：后台单步脱离 SPv2 handler 的 panic 隔离，
// 必须由后台执行器自己 recover，否则一次单步炸掉会掀翻整个服务进程。
type panicLLM struct {
	mu    sync.Mutex
	calls int
}

func (p *panicLLM) Chat(context.Context, llm.ChatRequest) (llm.ChatResult, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	panic("模型客户端炸了")
}

func (p *panicLLM) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// TestResumeBackgroundPanicIsolated：后台单步里的 panic 被隔离在这一次执行里，服务进程不崩、
// 仍继续受理后续 resume（第二帧照常进入后台单步；没有 recover 时测试进程直接崩）。
func TestResumeBackgroundPanicIsolated(t *testing.T) {
	bad := &panicLLM{}
	env := startStepEnv(t, stepEnvOpts{client: bad})
	resume := protocol.ResumePayload{Work: "w-step", Trigger: protocol.Trigger{Kind: "user", Item: "msg-1"}}
	out, err := fireResumeStep(t, env.s, "session", resume)
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("resume 应立即受理 accepted: out=%v err=%v", out, err)
	}
	waitFor(t, "首个后台单步进入会 panic 的模型调用", func() bool { return bad.count() == 1 })
	out, err = fireResumeStep(t, env.s, "session", resume)
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("panic 隔离后服务应继续受理 resume: out=%v err=%v", out, err)
	}
	waitFor(t, "第二个后台单步也进入模型调用", func() bool { return bad.count() == 2 })
	assertNoStepState(t, env.s)
}
