package server

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

func judgmentSuggestionFixture() *protocol.LocalJudgmentView {
	return &protocol.LocalJudgmentView{
		JudgmentID:  "session.judgment:f04-wait-expired",
		Work:        "w-step",
		CallID:      "call-original",
		Kind:        protocol.LocalJudgmentKindWaitExpired,
		Producer:    "session",
		PolicyKey:   "call.exec_timeout_ms",
		PolicyValue: "60000",
		Basis: []protocol.LocalJudgmentBasis{
			{
				Category: "local_policy",
				Summary:  "等待策略到期",
				Ref:      "call.exec_timeout_ms",
				At:       "2026-12-19T12:00:00Z",
			},
			{
				Category: "unknown_attempt",
				Summary:  "尚无工具终态回执；这是 session 的判断，不是工具终态",
				Ref:      "call-original",
				At:       "2026-12-19T12:00:00Z",
			},
			{
				Category: "session_assessment",
				Summary:  "执行真相未知，保持 calls 原状态",
				Ref:      "calls:call-original",
				At:       "2026-12-19T12:00:01Z",
			},
		},
		Uncertainty:       "execution_outcome_unknown",
		RecommendedAction: "等待并查证，必要时上报人工；不要自动重放有副作用的操作。",
		RevisesID:         "session.judgment:prior",
		CreatedAt:         "2026-12-19T12:00:01Z",
	}
}

func setStepOpenJudgment(env *stepEnv, view *protocol.LocalJudgmentView) {
	open := stepReasonOpen()
	open.Judgment = view
	env.sess.mu.Lock()
	env.sess.openResp = open
	env.sess.mu.Unlock()
}

func l4Suggestions(messages []llm.Message) []llm.Message {
	var out []llm.Message
	for _, m := range messages {
		if m.Role == "system" && strings.HasPrefix(strings.TrimSpace(m.Content), judgmentSuggestionMarker) {
			out = append(out, m)
		}
	}
	return out
}

func assertL4Suggestion(t *testing.T, msg llm.Message, view *protocol.LocalJudgmentView) {
	t.Helper()
	if msg.Role != "system" || msg.ToolCallID != "" || len(msg.ToolCalls) != 0 {
		t.Fatalf("L4 建议必须是独立 system 文本块，不能带工具调用或 tool_call_id: %+v", msg)
	}
	for _, want := range []string{
		judgmentSuggestionMarker,
		"这是 session 的本地判断",
		"不是工具终态或工具报告",
		"不是执行失败或结果不会再送达的证明",
		view.JudgmentID,
		view.Work,
		view.CallID,
		view.Kind,
		view.Producer,
		view.PolicyKey,
		view.PolicyValue,
		view.RevisesID,
		view.CreatedAt,
		view.Uncertainty,
		view.RecommendedAction,
		"依据来源（basis）",
		"不要自动重试或重放有副作用的操作",
		"正常回复、等待查证或请求人工",
	} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("L4 建议块缺少 %q:\n%s", want, msg.Content)
		}
	}
	for _, item := range view.Basis {
		for _, want := range []string{item.Category, item.Summary, item.Ref, item.At} {
			if want != "" && !strings.Contains(msg.Content, want) {
				t.Fatalf("L4 建议块缺少依据项 %q:\n%s", want, msg.Content)
			}
		}
	}
}

func assertNoForgedUserOrToolMessages(t *testing.T, messages []llm.Message) {
	t.Helper()
	users := 0
	for _, m := range messages {
		if m.Role == "tool" || m.ToolCallID != "" {
			t.Fatalf("判断不得伪造 tool 消息/tool_result: %+v", m)
		}
		if m.Role == "user" {
			users++
			if m.Content != "跑个命令" {
				t.Fatalf("判断不得伪造 user 消息: %+v", m)
			}
		}
	}
	if users != 1 {
		t.Fatalf("上下文应只有原基座的一条 user 消息，实际 %d 条: %+v", users, messages)
	}
}

func runJudgmentStep(t *testing.T, s *Server, item string) (map[string]any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return s.stepRun(ctx, "w-step", protocol.Trigger{Kind: protocol.TriggerKindJudgment, Item: item})
}

// F14（reasoner 消费侧）：step_open 顶层只读投影经协议编码/解码进入模型上下文，
// 成为独立 L4 system 建议块；不混入 tool_results、不伪造 user/tool 消息，模型正常收尾。
func TestF14JudgmentProjectionInjectedAsIndependentL4Suggestion(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	view := judgmentSuggestionFixture()
	setStepOpenJudgment(env, view)
	const finalText = "已看到 session 的判断：执行结果未知，我会等待查证并请人工核实。"
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: finalText,
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done","title":"核实执行未知"}`)},
	}}

	out, err := runJudgmentStep(t, env.s, view.JudgmentID)
	if err != nil || out["status"] != "final" {
		t.Fatalf("带判断投影的普通推断应正常 final: out=%v err=%v", out, err)
	}
	snap := env.sess.snapshot()
	if len(snap.opens) != 1 || snap.opens[0].Trigger.Kind != protocol.TriggerKindJudgment || snap.opens[0].Trigger.Item != view.JudgmentID {
		t.Fatalf("判断触发应走通用 step_open: %+v", snap.opens)
	}
	if len(snap.commits) != 1 || snap.commits[0].ClaimID != "claim-1" || snap.commits[0].Outcome.Final == nil {
		t.Fatalf("应经原 step_commit(final) 收口: %+v", snap.commits)
	}
	if len(snap.reports) != 0 {
		t.Fatalf("判断消费不得产生 report_result: %+v", snap.reports)
	}
	for _, sp := range snap.stores {
		if sp.Kind == "tool_result" || sp.Role == "tool" {
			t.Fatalf("判断不得落成工具报告: %+v", sp)
		}
	}
	if len(env.worker.framesSnapshot()) != 0 || len(env.files.framesSnapshot()) != 0 {
		t.Fatal("判断消费不得自动触发任何工具")
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 || delivers[0].Payload.Text != finalText {
		t.Fatalf("模型正常答复应原样交付: %+v", delivers)
	}

	req := env.fake.LastRequest()
	if req == nil || env.fake.CallCount() != 1 {
		t.Fatalf("应只调用模型一次: req=%v calls=%d", req, env.fake.CallCount())
	}
	l4 := l4Suggestions(req.Messages)
	if len(l4) != 1 {
		t.Fatalf("模型上下文应恰有一个独立 L4 建议块: %+v", req.Messages)
	}
	assertL4Suggestion(t, l4[0], view)
	assertNoForgedUserOrToolMessages(t, req.Messages)
	assertNoStepState(t, env.s)
}

// F04：judgment 经现有 resume 受理与通用 step_run→step_open 推进；模型看到 L4 建议后
// 正常回复/等待/请求人工，不会因判断自动重放原副作用工具，也不产生工具报告。
func TestF04JudgmentResumeGenericAndNoAutoReplay(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	view := judgmentSuggestionFixture()
	setStepOpenJudgment(env, view)
	const replyText = "执行结果尚未确定，我会等待核实并请求人工确认。"
	env.fake.Replies = []llm.Message{{
		Role: "assistant", Content: replyText,
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"continue","title":"等待核实"}`)},
	}}

	out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work:    "w-step",
		Trigger: protocol.Trigger{Kind: protocol.TriggerKindJudgment, Item: view.JudgmentID},
	})
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("resume(judgment) 应只回异步受理 accepted: out=%v err=%v", out, err)
	}
	waitFor(t, "judgment 后台步落账、交付并收口", func() bool {
		snap := env.sess.snapshot()
		delivers, _ := env.portal.snapshot()
		return len(snap.opens) == 1 && len(snap.commits) == 1 && snap.commits[0].Outcome.Final != nil &&
			len(delivers) == 1 && len(snap.completes) == 1
	})
	snap := env.sess.snapshot()
	if len(snap.completes) != 1 {
		t.Fatalf("judgment 步应只由 final 收口一次: %+v", snap.completes)
	}
	if snap.opens[0].Trigger.Kind != protocol.TriggerKindJudgment || snap.opens[0].Trigger.Item != view.JudgmentID {
		t.Fatalf("step_open 应原样带 judgment 触发（item=judgment_id）: %+v", snap.opens)
	}
	c := snap.commits[0]
	if c.ClaimID != "claim-1" || c.Outcome.Final == nil || c.Outcome.Calls != nil || c.Outcome.Parked != nil || c.Outcome.Failed != nil {
		t.Fatalf("应仅提交原 final outcome: %+v", c)
	}
	if c.Outcome.Final.Judgement == nil || c.Outcome.Final.Judgement.Status != "continue" {
		t.Fatalf("模型自己的任务判定应照常提交: %+v", c.Outcome.Final)
	}
	if len(snap.reports) != 0 || len(snap.controls) != 0 {
		t.Fatalf("judgment 步不得补报工具结果或控制工具: reports=%+v controls=%+v", snap.reports, snap.controls)
	}
	if len(env.worker.framesSnapshot()) != 0 || len(env.files.framesSnapshot()) != 0 {
		t.Fatalf("T5：judgment 不得自动重放副作用工具: worker=%d files=%d", len(env.worker.framesSnapshot()), len(env.files.framesSnapshot()))
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 || delivers[0].Payload.Text != replyText {
		t.Fatalf("模型正常回复应交付一次: %+v", delivers)
	}
	req := env.fake.LastRequest()
	if req == nil || env.fake.CallCount() != 1 {
		t.Fatalf("resume(judgment) 应只调一次模型: req=%v calls=%d", req, env.fake.CallCount())
	}
	l4 := l4Suggestions(req.Messages)
	if len(l4) != 1 {
		t.Fatalf("模型上下文应恰有一个独立 L4 建议块: %+v", req.Messages)
	}
	assertL4Suggestion(t, l4[0], view)
	assertNoForgedUserOrToolMessages(t, req.Messages)
	assertNoStepState(t, env.s)
}

// F04：judgment 没有绕过 resume 的原有来源/形状校验，拒绝时零副作用。
func TestF04JudgmentResumeKeepsExistingGate(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	if _, err := fireResumeStep(t, env.s, "portal", protocol.ResumePayload{
		Work:    "w-step",
		Trigger: protocol.Trigger{Kind: protocol.TriggerKindJudgment, Item: "session.judgment:forged"},
	}); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("非 session 发来的 judgment 应被拒绝，得到 %v", err)
	}
	if _, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work:    "w-step",
		Trigger: protocol.Trigger{Kind: protocol.TriggerKindJudgment, Item: " "},
	}); !spv2.IsCode(err, spv2.CodeInvalidArgument) {
		t.Fatalf("judgment 缺 item 应被拒绝，得到 %v", err)
	}
	if env.fake.CallCount() != 0 {
		t.Fatalf("被拒绝的 judgment resume 不应调模型: %d", env.fake.CallCount())
	}
	snap := env.sess.snapshot()
	if len(snap.opens)+len(snap.commits) != 0 {
		t.Fatalf("被拒绝的 judgment resume 应零副作用: opens=%+v commits=%+v", snap.opens, snap.commits)
	}
	assertNoStepState(t, env.s)
}

// F13（reasoner 消费侧）：原工具仍在途（尚未收到工具报告）时，judgment 仍走通用路径
// 注入 L4 建议；模型选择等待/人工，原工具不因判断被自动重放或伪造终态。
func TestF13JudgmentConsumedWhileOriginalToolInFlight(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{})
	const replyText = "执行结果尚未确定，我会等待核实并请求人工确认。"
	env.fake.Replies = []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{stepToolCall("worker__run", `{"command":"echo original-once"}`)}},
		{
			Role: "assistant", Content: replyText,
			ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"continue","title":"等待核实"}`)},
		},
	}

	out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work: "w-step", Trigger: protocol.Trigger{Kind: "user", Item: "msg-1"},
	})
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("首个 user resume 应 accepted: out=%v err=%v", out, err)
	}
	waitFor(t, "原工具受理即在途", func() bool {
		snap := env.sess.snapshot()
		return len(snap.opens) == 1 && len(snap.commits) == 1 && snap.commits[0].Outcome.Calls != nil && len(env.worker.framesSnapshot()) == 1
	})
	if snap := env.sess.snapshot(); len(snap.reports) != 0 {
		t.Fatalf("原工具尚未补报终态: %+v", snap.reports)
	}

	view := judgmentSuggestionFixture()
	setStepOpenJudgment(env, view)
	out, err = fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work:    "w-step",
		Trigger: protocol.Trigger{Kind: protocol.TriggerKindJudgment, Item: view.JudgmentID},
	})
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("在途时的 judgment resume 应 accepted: out=%v err=%v", out, err)
	}
	waitFor(t, "judgment 步在途消费、交付并收口", func() bool {
		snap := env.sess.snapshot()
		delivers, _ := env.portal.snapshot()
		return len(snap.opens) == 2 && len(snap.commits) == 2 && snap.commits[1].Outcome.Final != nil &&
			len(delivers) == 1 && len(snap.completes) == 1
	})
	snap := env.sess.snapshot()
	if snap.opens[1].Trigger.Kind != protocol.TriggerKindJudgment || snap.opens[1].Trigger.Item != view.JudgmentID {
		t.Fatalf("第二步应经通用 step_open 认领 judgment: %+v", snap.opens[1])
	}
	if snap.commits[0].Outcome.Calls == nil || snap.commits[1].Outcome.Final == nil {
		t.Fatalf("两步应分别是原 calls 与 judgment 触发的 final: %+v", snap.commits)
	}
	if len(env.worker.framesSnapshot()) != 1 || len(env.files.framesSnapshot()) != 0 {
		t.Fatalf("原工具在途时 judgment 不得自动重放或另起工具: worker=%d files=%d", len(env.worker.framesSnapshot()), len(env.files.framesSnapshot()))
	}
	if len(snap.reports) != 0 || len(snap.controls) != 0 {
		t.Fatalf("judgment 不得替在途工具补报/控制: reports=%+v controls=%+v", snap.reports, snap.controls)
	}
	if len(snap.completes) != 1 {
		t.Fatalf("只应由 final 收口一次: %+v", snap.completes)
	}
	reqs := env.fake.RequestsSnapshot()
	if len(reqs) != 2 {
		t.Fatalf("应恰两次模型调用（原步 + judgment 步）: %d", len(reqs))
	}
	if len(l4Suggestions(reqs[0].Messages)) != 0 {
		t.Fatalf("原 user 步不应有判断建议: %+v", reqs[0].Messages)
	}
	l4 := l4Suggestions(reqs[1].Messages)
	if len(l4) != 1 {
		t.Fatalf("judgment 步应恰有一个独立 L4 建议块: %+v", reqs[1].Messages)
	}
	assertL4Suggestion(t, l4[0], view)
	assertNoForgedUserOrToolMessages(t, reqs[1].Messages)
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 || delivers[0].Payload.Text != replyText {
		t.Fatalf("在途判断步只交付模型的正常答复: %+v", delivers)
	}
	assertNoStepState(t, env.s)
}

// 旧三 outcome（calls/final/parked）在带判断投影时仍按原逻辑提交；failed 仍只走
// 带围栏的 step_commit(failed)，不误投影为本地判断、工具调用或工具报告。
func TestJudgmentProjectionKeepsOutcomesAndFailedIsNotToolReport(t *testing.T) {
	cases := []struct {
		name       string
		failModel  bool
		reply      llm.Message
		wantStatus string
	}{
		{
			name: "calls",
			reply: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
				stepToolCall("worker__run", `{"command":"echo model-requested"}`),
			}},
			wantStatus: "calls",
		},
		{
			name: "final",
			reply: llm.Message{Role: "assistant", Content: "已给出结论",
				ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done","title":"结论已给"}`)}},
			wantStatus: "final",
		},
		{
			name:       "parked",
			reply:      llm.Message{Role: "assistant", Content: "先说明当前进展，尚未收尾。"},
			wantStatus: "parked",
		},
		{
			name:       "failed",
			failModel:  true,
			wantStatus: "stalled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := stepEnvOpts{}
			var bad *stepFailLLM
			if tc.failModel {
				bad = &stepFailLLM{}
				opts.client = bad
			}
			env := startStepEnv(t, opts)
			view := judgmentSuggestionFixture()
			setStepOpenJudgment(env, view)
			if !tc.failModel {
				env.fake.Replies = []llm.Message{tc.reply}
			}

			out, err := runJudgmentStep(t, env.s, view.JudgmentID)
			if err != nil || out["status"] != tc.wantStatus {
				t.Fatalf("outcome 回归: out=%v err=%v want=%s", out, err, tc.wantStatus)
			}
			snap := env.sess.snapshot()
			if len(snap.commits) != 1 {
				t.Fatalf("应恰提交一次: %+v", snap.commits)
			}
			c := snap.commits[0]
			if c.ClaimID != "claim-1" {
				t.Fatalf("应原样带 claim_id: %+v", c)
			}
			delivers, _ := env.portal.snapshot()
			switch tc.name {
			case "calls":
				if c.Outcome.Calls == nil || len(c.Outcome.Calls.ToolCalls) != 1 || c.Outcome.Final != nil || c.Outcome.Parked != nil || c.Outcome.Failed != nil {
					t.Fatalf("calls 应为唯一 outcome: %+v", c.Outcome)
				}
				if len(env.worker.framesSnapshot()) != 1 || len(delivers) != 0 {
					t.Fatalf("模型正常请求的工具应派发一次且无交付: worker=%d delivers=%d", len(env.worker.framesSnapshot()), len(delivers))
				}
			case "final":
				if c.Outcome.Final == nil || c.Outcome.Calls != nil || c.Outcome.Parked != nil || c.Outcome.Failed != nil || c.Outcome.Final.Silent {
					t.Fatalf("final 应为唯一 outcome: %+v", c.Outcome)
				}
				if len(delivers) != 1 || delivers[0].Payload.Text != tc.reply.Content {
					t.Fatalf("final 应交付一次: %+v", delivers)
				}
			case "parked":
				if c.Outcome.Parked == nil || c.Outcome.Parked.Reason != "missing_judgement" || c.Outcome.Calls != nil || c.Outcome.Final != nil || c.Outcome.Failed != nil {
					t.Fatalf("parked 应为唯一 outcome: %+v", c.Outcome)
				}
				if len(delivers) != 0 {
					t.Fatalf("parked 不交付: %+v", delivers)
				}
			case "failed":
				if c.Outcome.Failed == nil || !strings.Contains(c.Outcome.Failed.Text, "本轮推理失败") || !strings.Contains(c.Outcome.Failed.Text, "模型接口炸了") ||
					c.Outcome.Calls != nil || c.Outcome.Final != nil || c.Outcome.Parked != nil {
					t.Fatalf("模型失败应仅提交带原文的 Failed: %+v", c.Outcome)
				}
				if bad.count() != 1 {
					t.Fatalf("failed 不自动重试: %d", bad.count())
				}
				if hasStatus(snap.statuses, "stalled") {
					t.Fatalf("failed 不得回退到裸 work_update(stalled): %v", snap.statuses)
				}
				if len(delivers) != 1 || !strings.Contains(delivers[0].Payload.Text, "本轮推理失败") {
					t.Fatalf("failed 只发送模型失败说明: %+v", delivers)
				}
			}
			if len(snap.reports) != 0 || len(snap.controls) != 0 {
				t.Fatalf("判断/失败均不得产生工具补报或控制: reports=%+v controls=%+v", snap.reports, snap.controls)
			}
			if len(env.files.framesSnapshot()) != 0 {
				t.Fatal("不得派发无关同步工具")
			}
			if tc.name != "calls" && len(env.worker.framesSnapshot()) != 0 {
				t.Fatal("不得自动派发异步工具")
			}
			for _, sp := range snap.stores {
				if sp.Kind == "tool_result" || sp.Role == "tool" || (tc.name == "failed" && strings.Contains(sp.Content, "模型接口炸了")) {
					t.Fatalf("不得误投影为工具报告/裸 store 失败: %+v", sp)
				}
			}
			if !tc.failModel {
				if env.fake.CallCount() != 1 {
					t.Fatalf("应只调用模型一次: %d", env.fake.CallCount())
				}
				req := env.fake.LastRequest()
				if req == nil || len(l4Suggestions(req.Messages)) != 1 {
					t.Fatalf("旧 outcome 流程仍应只注入一个独立 L4 建议块: %+v", req)
				}
				assertNoForgedUserOrToolMessages(t, req.Messages)
			}
			assertNoStepState(t, env.s)
		})
	}
}

// 旧响应没有新字段（或投影为空）时退化为原流程：不从 trigger.kind/item 伪造 L4 建议。
func TestJudgmentWithoutProjectionFallsBackToExistingFlow(t *testing.T) {
	for _, tc := range []struct {
		name string
		view *protocol.LocalJudgmentView
	}{
		{name: "old-response-field-absent", view: nil},
		{name: "empty-projection", view: &protocol.LocalJudgmentView{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := startStepEnv(t, stepEnvOpts{})
			setStepOpenJudgment(env, tc.view)
			const item = "session.judgment:old-session-without-projection"
			const replyText = "按既有流程处理"
			env.fake.Replies = []llm.Message{{
				Role: "assistant", Content: replyText,
				ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done","title":"既有流程"}`)},
			}}

			out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
				Work:    "w-step",
				Trigger: protocol.Trigger{Kind: protocol.TriggerKindJudgment, Item: item},
			})
			if err != nil || out["status"] != "accepted" {
				t.Fatalf("旧响应下 resume 应照常 accepted: out=%v err=%v", out, err)
			}
			waitFor(t, "旧响应后台步仍正常 final 并收口", func() bool {
				snap := env.sess.snapshot()
				delivers, _ := env.portal.snapshot()
				return len(snap.opens) == 1 && len(snap.commits) == 1 && snap.commits[0].Outcome.Final != nil &&
					len(delivers) == 1 && len(snap.completes) == 1
			})
			snap := env.sess.snapshot()
			if len(snap.completes) != 1 {
				t.Fatalf("旧响应退化流程应只由 final 收口一次: %+v", snap.completes)
			}
			if snap.opens[0].Trigger.Kind != protocol.TriggerKindJudgment || snap.opens[0].Trigger.Item != item {
				t.Fatalf("仍应走通用 step_open: %+v", snap.opens)
			}
			if len(snap.reports) != 0 || len(env.worker.framesSnapshot()) != 0 || len(env.files.framesSnapshot()) != 0 {
				t.Fatal("旧响应退化流程不应产生工具补报或自动工具")
			}
			req := env.fake.LastRequest()
			if req == nil || len(l4Suggestions(req.Messages)) != 0 {
				t.Fatalf("无投影不应注入 L4 建议块: %+v", req)
			}
			for _, m := range req.Messages {
				if strings.Contains(m.Content, judgmentSuggestionMarker) || strings.Contains(m.Content, item) {
					t.Fatalf("不得仅凭 trigger.kind/item 硬编判断事实: %+v", m)
				}
			}
			assertNoForgedUserOrToolMessages(t, req.Messages)
			assertNoStepState(t, env.s)
		})
	}
}

// N5-15：旧 report_result 保持 ignored，旧判断 phase 只写入忽略日志，不触发任何执行。
func TestJudgmentLegacyReportResultPhaseOnlyLoggedAndIgnored(t *testing.T) {
	for _, phase := range []string{"local_judgment", "judgment", "wait_expired"} {
		t.Run(phase, func(t *testing.T) {
			var logs bytes.Buffer
			s := &Server{cfg: Config{Name: "reasoner"}, logger: log.New(&logs, "", 0)}
			body, err := protocol.EncodePayload(protocol.AsyncResultPayload{
				ItemID: "legacy-item", Phase: phase, Text: "legacy phase 不是工具终态", Final: true,
				ReportID: "legacy-report", ReportSeq: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			out, err := s.reportResult("worker", "reasoner", "w-step", body)
			if err != nil {
				t.Fatalf("旧 report_result 形状应可解码: %v", err)
			}
			got, ok := out.(map[string]any)
			if !ok || got["status"] != "ignored" || len(got) != 1 {
				t.Fatalf("旧 report_result 应仅回 ignored: %#v", out)
			}
			if gotLog := logs.String(); !strings.Contains(gotLog, "phase="+phase) || !strings.Contains(gotLog, "ignored") {
				t.Fatalf("旧 phase 应只出现在 ignored 日志中: %q", gotLog)
			}
		})
	}
}

// 新字段中出现未来字段/未知判断类别时仍按稳定解码消费为建议，不新增工具语义。
func TestJudgmentProjectionToleratesUnknownFieldsAndKinds(t *testing.T) {
	raw, err := protocol.EncodePayload(map[string]any{
		"claimed": true, "claim_id": "claim-future", "phase": "reason",
		"future_top_field": map[string]any{"version": 2},
		"judgment": map[string]any{
			"judgment_id":           "session.judgment:future-shape",
			"work":                  "w-step",
			"kind":                  "future_judgment_kind",
			"producer":              "session",
			"uncertainty":           "execution_outcome_unknown",
			"recommended_action":    "等待查证并请求人工",
			"future_judgment_field": map[string]any{"ignored": true},
			"basis": []any{map[string]any{
				"category": "future_basis_category", "summary": "未来类别仍保留来源标签",
				"ref": "future-ref", "future_basis_field": "ignored",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var open protocol.StepOpenResponse
	if err := protocol.DecodeRaw(raw, &open); err != nil {
		t.Fatalf("新字段未知字段应稳定解码: %v", err)
	}
	if !open.Claimed || open.ClaimID != "claim-future" || open.Judgment == nil {
		t.Fatalf("已知字段/投影应保真: %+v", open)
	}
	view := open.Judgment
	if view.JudgmentID != "session.judgment:future-shape" || view.Kind != "future_judgment_kind" ||
		len(view.Basis) != 1 || view.Basis[0].Category != "future_basis_category" {
		t.Fatalf("未知字段不应破坏已知投影字段: %+v", view)
	}
	text, ok := formatJudgmentSuggestion(view)
	if !ok || !strings.Contains(text, "future_judgment_kind") || !strings.Contains(text, "future_basis_category") {
		t.Fatalf("未知判断类别仍只作为来源文本呈现: ok=%v text=%q", ok, text)
	}
	if text, ok := formatJudgmentSuggestion(&protocol.LocalJudgmentView{}); ok || text != "" {
		t.Fatalf("全空投影不应生成空建议块: ok=%v text=%q", ok, text)
	}
}
