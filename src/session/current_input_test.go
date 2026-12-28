package session

import (
	"fmt"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// 关闭历史只能移除其他对话。当前用户输入和本轮工具配对仍是单步的必需输入。
func TestCurrentInputWithoutHistory(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "current-input"
	item := seedReconcileWork(t, env, work)
	task, err := env.st.TaskIDOfWork(t.Context(), work)
	if err != nil {
		t.Fatal(err)
	}
	insertContextBaseMessage(t, env.st, work, task, "user", "user", "无关消息", "", 2)
	if err := env.srv.ApplySetting("context.history_limit", "0"); err != nil {
		t.Fatal(err)
	}
	if env.srv.currentHistoryLimit() != 0 {
		t.Fatal("未应用历史设置")
	}

	first, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil || first.Context == nil {
		t.Fatalf("单步打开失败: %v", err)
	}
	checkCurrent := func(phase string, messages []protocol.LLMMessage) {
		t.Helper()
		if !hasMessage(messages, "user", "触发") || hasMessage(messages, "user", "无关消息") {
			t.Errorf("%s时应保留当前输入并排除无关消息", phase)
		}
	}
	checkCurrent("首次调用", first.Context.Messages)

	out := reconcileStepCommitCalls(t, env, work, "user", item, first.ClaimID, []protocol.LLMToolCall{
		{ID: "one", Name: "timer__sleep", Arguments: "{}", Wake: store.CallWakeBatch},
	})
	report := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}
	p := doneReport("current-result", 1)
	p.Text = "当前工具结果"
	receipt, err := doReport(t, report, work, out.Calls[0].CallID, spv2.ServiceRef("timer"), p)
	if err != nil {
		t.Fatal(err)
	}
	second, err := reconcileStepOpen(t, env, work, "report", receipt.ItemID)
	if err != nil || second.Context == nil {
		t.Fatalf("补报单步打开失败: %v", err)
	}
	checkCurrent("收到补报", second.Context.Messages)
	if !hasMessage(second.Context.Messages, "tool", p.Text) {
		t.Error("补报与本轮调用的配对缺失")
	}
}

func TestContextKeepsTriggerWithoutOtherHistory(t *testing.T) {
	for _, kind := range []string{"user", "retry", "continue"} {
		t.Run(kind, func(t *testing.T) {
			const work = "base-current-input"
			s, st, task := newContextBaseTestServer(t, work)
			s.historyLimit = 0
			insertContextBaseMessage(t, st, work, task, "user", "user", "旧输入", "", 1)
			item := insertContextBaseMessage(t, st, work, task, "user", "user", "当前输入", "", 2)
			insertContextBaseMessage(t, st, work, task, "user", "user", "稍后排队的输入", "", 3)
			resp, err := callContextBase(t, s, protocol.ContextRequest{Work: work,
				Trigger: protocol.Trigger{Kind: kind, Item: item}, Schema: contextBaseSchema})
			if err != nil {
				t.Fatal(err)
			}
			if len(resp.Messages) != 2 || !hasMessage(resp.Messages, "user", "当前输入") {
				t.Fatalf("关闭历史时应保留系统和当前消息，得到 %d 条", len(resp.Messages))
			}
			// 单步设置与普通历史查询的零值语义不同，后者仍需返回默认窗口。
			rows, err := st.RecentMessagesByWork(t.Context(), work, 0)
			if err != nil || len(rows) != 3 {
				t.Fatalf("工作历史 = %d, err=%v", len(rows), err)
			}
			rows, err = st.RecentMessagesByTask(t.Context(), task, 0)
			if err != nil || len(rows) != 3 {
				t.Fatalf("任务历史 = %d, err=%v", len(rows), err)
			}
		})
	}
}

func TestMultipleStepsKeepOriginatingInput(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "input-chain"
	item := seedReconcileWork(t, env, work)
	if err := env.srv.ApplySetting("context.history_limit", "0"); err != nil {
		t.Fatal(err)
	}
	if err := env.st.Renew(t.Context(), work, spv2.Lease{MaxToolCalls: 4}); err != nil {
		t.Fatal(err)
	}
	kind := "user"
	report := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}
	for i := 0; i <= 3; i++ {
		open, err := reconcileStepOpen(t, env, work, kind, item)
		if err != nil || open.Context == nil {
			t.Fatalf("第 %d 步未获取上下文: %v", i, err)
		}
		msgs := open.Context.Messages
		if !hasMessage(msgs, "user", "触发") {
			t.Errorf("第 %d 步丢失原始用户输入", i)
		}
		if i > 0 && (len(msgs) != 4 || !hasMessage(msgs, "tool", fmt.Sprintf("结果%d", i))) {
			t.Errorf("第 %d 步应只带系统、当前问题和最后一轮工具配对，实际 %d 条", i, len(msgs))
		}
		if i == 3 {
			break
		}
		out := reconcileStepCommitCalls(t, env, work, kind, item, open.ClaimID, []protocol.LLMToolCall{
			{ID: fmt.Sprint(i), Name: "timer__sleep", Arguments: "{}", Wake: store.CallWakeBatch},
		})
		p := doneReport(fmt.Sprintf("done-%d", i), 1)
		p.ItemID = fmt.Sprintf("remote-%d", i)
		p.Text = fmt.Sprintf("结果%d", i+1)
		ack, err := doReport(t, report, work, out.Calls[0].CallID, spv2.ServiceRef("timer"), p)
		if err != nil {
			t.Fatal(err)
		}
		item, kind = ack.ItemID, "report"
	}
}

// 等待判断要能带回原问题。判断步继续调用工具时，下一轮也必须能沿开账关系找回它。
func TestJudgmentKeepsOriginWithoutHistory(t *testing.T) {
	env := startReconcileEnv(t)
	const work = "judgment-context"
	item := seedReconcileWork(t, env, work)
	if err := env.srv.ApplySetting("context.history_limit", "0"); err != nil {
		t.Fatal(err)
	}
	first, err := reconcileStepOpen(t, env, work, "user", item)
	if err != nil {
		t.Fatal(err)
	}
	open := reconcileStepCommitCalls(t, env, work, "user", item, first.ClaimID, []protocol.LLMToolCall{
		{ID: "one", Name: "timer__sleep", Arguments: "{}", Wake: store.CallWakeBatch},
	})
	id := open.Calls[0].CallID
	envReport := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}
	owner := spv2.ServiceRef("timer")
	if _, err := doReport(t, envReport, work, id, owner, acceptedReport("start", 1)); err != nil {
		t.Fatal(err)
	}
	env.srv.reconcileOverdueCalls(t.Context(), time.Now().Add(2*time.Hour), nil)
	notice := waitReconcileResume(t, env)
	if notice.Trigger.Kind != store.JudgmentTriggerKind || notice.Report != nil {
		t.Fatalf("等待到期应单独投影为判断: %+v", notice)
	}
	second, err := reconcileStepOpen(t, env, work, notice.Trigger.Kind, notice.Trigger.Item)
	if err != nil || second.Context == nil || second.Judgment == nil || second.Judgment.CallID != id ||
		!hasMessage(second.Context.Messages, "user", "触发") {
		t.Fatalf("判断步丢失用户输入或调用关联: %v", err)
	}
	next := reconcileStepCommitCalls(t, env, work, notice.Trigger.Kind, notice.Trigger.Item, second.ClaimID, []protocol.LLMToolCall{
		{ID: "two", Name: "timer__sleep", Arguments: "{}", Wake: store.CallWakeEach},
	})
	p := doneReport("second", 1)
	p.ItemID, p.Text = "owner-item-2", "第二个结果"
	receipt, err := doReport(t, envReport, work, next.Calls[0].CallID, owner, p)
	if err != nil {
		t.Fatal(err)
	}
	third, err := reconcileStepOpen(t, env, work, "report", receipt.ItemID)
	if err != nil || third.Context == nil {
		t.Fatalf("判断后的下一步未打开: %v", err)
	}
	if !hasMessage(third.Context.Messages, "user", "触发") {
		t.Error("判断后的下一步丢失原问题")
	}
	if !hasMessage(third.Context.Messages, "tool", p.Text) || third.Judgment != nil {
		t.Error("判断后的下一步应保留本批结果，不能重复投影旧判断")
	}
}

func TestCurrentInputSurvivesFullWindow(t *testing.T) {
	const work = "queued-input"
	s, st, task := newContextBaseTestServer(t, work)
	item := insertContextBaseMessage(t, st, work, task, "user", "user", "当前输入", "", 1)
	for i := 2; i <= 15; i++ {
		insertContextBaseMessage(t, st, work, task, "assistant", "assistant", fmt.Sprintf("后续消息%d", i), "", int64(i))
	}
	req := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil || open.Context == nil {
		t.Fatal("领取失败", err)
	}
	if !hasMessage(open.Context.Messages, "user", "当前输入") {
		t.Error("历史窗口挤出了本步输入")
	}
	if hasMessage(open.Context.Messages, "assistant", "后续消息2") {
		t.Error("超出窗口的普通历史仍然可见")
	}
}

func TestClaimedMessagesSurviveFullWindow(t *testing.T) {
	const work = "claimed-input"
	s, st, task := newContextBaseTestServer(t, work)
	s.historyLimit = 0
	item := insertContextBaseMessage(t, st, work, task, "user", "user", "当前输入", "", 1)
	postStepA2A(t, st, work, "other", "其他收件人")
	const n = 15
	for i := 0; i < n; i++ {
		postStepA2A(t, st, work, "reasoner", fmt.Sprintf("本轮消息[%d]", i))
	}
	req := protocol.StepOpenRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil || open.Context == nil {
		t.Fatal("领取失败", err)
	}
	claimed := stepA2ACount(t, st, work, "user", item)
	msgs := open.Context.Messages
	if claimed != n || len(msgs) != n+2 || !hasMessage(msgs, "user", "当前输入") || hasMessage(msgs, "user", "其他收件人") {
		t.Errorf("本轮领取 %d 条，含系统、用户输入应有 %d 条，实际 %d 条", claimed, n+2, len(msgs))
	}
	for i := 0; i < n; i++ {
		if !hasMessage(msgs, "user", fmt.Sprintf("本轮消息[%d]", i)) {
			t.Errorf("本轮领取的第 %d 条消息丢失", i)
		}
	}
}
