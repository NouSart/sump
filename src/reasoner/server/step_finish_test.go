package server

// S4 缺口修复（交付重发路径收尾任务）的包内测试：
//   - stepRedeliver 重发成功后执行与正常交付相同的收尾（task_finish + work done）；
//   - 收尾函数 stepFinishDelivery 重复执行无副作用（任务已结束不再写、work 已终态不再更新）。
//
// 与 step_run_test.go 同一套替身（stepSessionStub 扩展出 task_list / history，
// work_get / task_list 的状态可注入）；只新增断言，不放宽既有用例。

import (
	"context"
	"testing"

	"github.com/NouSart/sump/protocol"
)

// countStatus 数 work_update 里某状态出现的次数（幂等断言用）。
func countStatus(statuses []string, want string) int {
	n := 0
	for _, s := range statuses {
		if s == want {
			n++
		}
	}
	return n
}

// TestStepRedeliverFinishesTask 重发成功后收尾：task_finish（判定从账本 meta 读回）+
// work done + trigger_complete；不调用模型、不做 step_commit。
func TestStepRedeliverFinishesTask(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{reflect: false})
	env.sess.mu.Lock()
	env.sess.openResp = protocol.StepOpenResponse{
		Claimed: true, ClaimID: "claim-redeliver", Phase: "deliver",
		Deliver: &protocol.DeliveryIntent{
			DeliverID: "dlv-orig",
			Payload:   protocol.DeliverPayload{Text: "最终答复", ConversationID: "c1", TaskID: "task-1"},
		},
	}
	// 账本里的最终答复消息带判定 meta（step_commit(final) 落账的原文）：重发据此收尾。
	env.sess.historyEntries = []stepHistoryEntry{
		{Role: "user", Kind: "user", Content: "跑个命令"},
		{Role: "assistant", Kind: "assistant", Content: "最终答复", Meta: `{"judgement":{"status":"done","title":"重发标题"}}`},
	}
	env.sess.mu.Unlock()

	out, err := runStep(t, env.s)
	if err != nil || out["status"] != "final" {
		t.Fatalf("deliver 阶段应重发并收尾: out=%v err=%v", out, err)
	}
	delivers, _ := env.portal.snapshot()
	if len(delivers) != 1 || delivers[0].IdemKey != "dlv-orig" {
		t.Fatalf("应重发同一 deliver_id 一次: %+v", delivers)
	}
	snap := env.sess.snapshot()
	if len(snap.completes) != 1 {
		t.Fatalf("重发成功后应 trigger_complete: %+v", snap.completes)
	}
	if snap.histories < 1 || snap.taskLists < 1 {
		t.Fatalf("重发收尾应从账本读回判定/任务（history/task_list）: histories=%d taskLists=%d", snap.histories, snap.taskLists)
	}
	waitFor(t, "重发后任务收尾与 work done", func() bool {
		s := env.sess.snapshot()
		return len(s.finished) == 1 && s.finished[0].TaskID == "task-1" && s.finished[0].Name == "重发标题" && hasStatus(s.statuses, "done")
	})
	if n := env.fake.CallCount(); n != 0 {
		t.Fatalf("deliver 阶段不调用模型: %d", n)
	}
	if len(snap.commits) != 0 {
		t.Fatalf("deliver 阶段不做 step_commit: %+v", snap.commits)
	}
	assertNoStepState(t, env.s)
}

// TestStepFinishDeliveryIdempotent 收尾函数重复执行无副作用：任务已结束不再写、
// work 已终态不再更新（第二次收尾不产生第二条 task_finish / work_update）。
func TestStepFinishDeliveryIdempotent(t *testing.T) {
	env := startStepEnv(t, stepEnvOpts{reflect: false})
	base := stepReasonOpen().Context
	judgement := &protocol.StepJudgement{Status: "done", Title: "标题"}
	ctx := context.Background()

	env.s.stepFinishDelivery(ctx, "w-step", base, judgement, "最终答复")
	waitFor(t, "首次收尾落地", func() bool {
		s := env.sess.snapshot()
		return len(s.finished) == 1 && hasStatus(s.statuses, "done")
	})
	first := env.sess.snapshot()
	doneBefore := countStatus(first.statuses, "done")

	// 任务与 work 都已到终态：再收一次不得产生第二条记录。
	env.sess.mu.Lock()
	env.sess.taskStatus = "done"
	env.sess.workStatus = "done"
	env.sess.mu.Unlock()
	env.s.stepFinishDelivery(ctx, "w-step", base, judgement, "最终答复")

	after := env.sess.snapshot()
	if len(after.finished) != 1 {
		t.Fatalf("任务已结束，重复收尾不得再写 task_finish: %d", len(after.finished))
	}
	if len(after.renamed) != 0 {
		t.Fatalf("重复收尾不得改名: %+v", after.renamed)
	}
	if countStatus(after.statuses, "done") != doneBefore {
		t.Fatalf("work 已终态，重复收尾不得再发 work_update(done): %d → %d", doneBefore, countStatus(after.statuses, "done"))
	}
	assertNoStepState(t, env.s)
}
