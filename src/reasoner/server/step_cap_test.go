package server

// 能力令牌的逐跳转发（第四步 D3-2）的包内测试：真 reasoner 实例 + 真 WS 替身。
//
// reasoner 是无状态单步——触发这一步的唤醒帧里没有令牌，令牌由会话账本保存、随
// step_open 的回执带回（回执的 cap）。要证的三件事：
//   - 派发工具调用（异步 / 同步 / 补派发）的帧头 cap 与回执里的令牌**逐字节相同**；
//   - 回执没有令牌时，派发帧头不带 cap（不放行「无令牌也带个空串」这类伪转发）；
//   - 以 agent 身份执行的账本操作（step_commit / store / trigger_complete / work_get /
//     lease_* …）以及交付给入口的 deliver 都**不带**令牌：这些调用按身份授权，
//     令牌不该扩散。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
)

// testForwardedCap 是测试里的令牌原文（形状与真实令牌一致：base64url(payload).base64url(sig)）。
const testForwardedCap = "eyJ2IjoxLCJpc3MiOiJmcm9udGVuZCJ9.c2lnLWZvcndhcmQ"

// setStepOpenCap 让 step_open 替身的回执带上（或不带）令牌。
func setStepOpenCap(t *testing.T, env *stepEnv, token string) {
	t.Helper()
	env.sess.mu.Lock()
	env.sess.openResp.Cap = token
	env.sess.mu.Unlock()
}

// assertLedgerCallsWithoutCap 断言替身收到的每一帧账本调用都不带令牌。
func assertLedgerCallsWithoutCap(t *testing.T, frames []stepSessionFrame) {
	t.Helper()
	if len(frames) == 0 {
		t.Fatal("替身没有收到任何账本调用，断言没有依据")
	}
	for _, f := range frames {
		if f.Cap != "" {
			t.Fatalf("账本类调用 %s 不得带能力令牌（以 agent 身份授权），实际带了 %q", f.Method, f.Cap)
		}
	}
}

// TestStepForwardCapToAsyncTool 异步派发：工具帧头的 cap 逐字节等于 step_open 回执里的令牌；
// 同一过程中的账本调用都不带 cap。
func TestStepForwardCapToAsyncTool(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	setStepOpenCap(t, env, testForwardedCap)
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Reasoning: "先跑个命令",
		ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	frames := env.worker.framesSnapshot()
	if len(frames) != 1 {
		t.Fatalf("异步工具应被派发一次: %d", len(frames))
	}
	if got := frames[0].Cap; got != testForwardedCap {
		t.Fatalf("派发帧头 cap = %q，期望与 step_open 回执逐字节相同（%q）", got, testForwardedCap)
	}
	snap := env.sess.snapshot()
	assertLedgerCallsWithoutCap(t, snap.frames)
	if len(capsOf(snap.frames, "step_commit")) != 1 || len(capsOf(snap.frames, "store")) == 0 {
		t.Fatalf("本步应既有 step_commit 也有 store 调用: %+v", snap.frames)
	}
}

// TestStepForwardCapToSyncTool 同步工具：派发帧头带令牌，随后的 report_result（agent 身份
// 补报账本）不带；账本类调用整体都不带。
func TestStepForwardCapToSyncTool(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	setStepOpenCap(t, env, testForwardedCap)
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("files__save", `{"path":"a.txt","content":"x"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	frames := env.files.framesSnapshot()
	if len(frames) != 1 {
		t.Fatalf("同步工具应在本步内执行一次: %d", len(frames))
	}
	if got := frames[0].Cap; got != testForwardedCap {
		t.Fatalf("同步工具帧头 cap = %q，期望 %q", got, testForwardedCap)
	}
	snap := env.sess.snapshot()
	if len(snap.reports) != 1 {
		t.Fatalf("同步结果应经 report_result 入账一次: %+v", snap.reports)
	}
	if got := capsOf(snap.frames, "report_result"); len(got) != 1 || got[0] != "" {
		t.Fatalf("report_result 是 agent 身份补报，不带令牌，实际 %v", got)
	}
	assertLedgerCallsWithoutCap(t, snap.frames)
}

// TestStepForwardCapToRedispatch 补派发阶段没有新的认领，令牌同样取自 step_open 回执：
// 异步重发与同步补执行的帧头都带同一枚令牌，收口调用不带。
func TestStepForwardCapToRedispatch(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	asyncInput, err := protocol.EncodePayload(protocol.ShellRunPayload{Command: "echo again"})
	if err != nil {
		t.Fatal(err)
	}
	syncInput, err := protocol.EncodePayload(map[string]any{"path": "a.txt", "content": "x"})
	if err != nil {
		t.Fatal(err)
	}
	env.sess.mu.Lock()
	env.sess.openResp = protocol.StepOpenResponse{
		Claimed: true, ClaimID: "claim-cap", Phase: "redispatch",
		Context: stepReasonOpen().Context,
		Cap:     testForwardedCap,
		Redispatch: []protocol.RedispatchItem{
			{CallID: "call-a", Service: "worker", Action: "run", Input: asyncInput},
			{CallID: "call-b", Service: "files", Action: "save", Input: syncInput, Sync: true},
		},
	}
	env.sess.mu.Unlock()

	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("redispatch 阶段应补派发: out=%v err=%v", out, err)
	}
	for name, stub := range map[string]*stepToolStub{"异步": env.worker, "同步": env.files} {
		frames := stub.framesSnapshot()
		if len(frames) != 1 {
			t.Fatalf("%s补派发应重发一帧: %d", name, len(frames))
		}
		if got := frames[0].Cap; got != testForwardedCap {
			t.Fatalf("%s补派发的帧头 cap = %q，期望 %q", name, got, testForwardedCap)
		}
	}
	snap := env.sess.snapshot()
	if len(snap.completes) != 1 {
		t.Fatalf("补派发后应 trigger_complete: %+v", snap.completes)
	}
	assertLedgerCallsWithoutCap(t, snap.frames)
}

// TestStepWithoutCapDoesNotForward 回执没有令牌（该 work 没有保存过）：派发帧头不带 cap，
// 而不是带一个空串或别的什么。
func TestStepWithoutCapDoesNotForward(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	setStepOpenCap(t, env, "")
	env.fake.Replies = []llm.Message{{
		Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo hi"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "calls" {
		t.Fatalf("单步应提交 calls: out=%v err=%v", out, err)
	}
	frames := env.worker.framesSnapshot()
	if len(frames) != 1 {
		t.Fatalf("异步工具应被派发一次: %d", len(frames))
	}
	if got := frames[0].Cap; got != "" {
		t.Fatalf("回执没有令牌时派发帧头不该带 cap，实际 %q", got)
	}
}

// TestStepDeliverDoesNotForwardCap 交付给入口的 deliver 是 agent 对本 work 入口的动作
// （按账本归属与 from=agent+runtime 授权），不把用户的令牌扩散给入口。
func TestStepDeliverDoesNotForwardCap(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{reflect: false})
	setStepOpenCap(t, env, testForwardedCap)
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: "最终答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done","title":"收尾"}`)},
	}}
	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "final" {
		t.Fatalf("单步应提交 final: out=%v err=%v", out, err)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 {
		t.Fatalf("入口应收到一份交付: %d", len(delivers))
	}
	if got := delivers[0].Cap; got != "" {
		t.Fatalf("交付给入口不该转发用户令牌（按 agent 身份授权），实际带了 %q", got)
	}
	snap := env.sess.snapshot()
	assertLedgerCallsWithoutCap(t, snap.frames)
}
