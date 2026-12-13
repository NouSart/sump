package session

// S4 缺口修复（异步收尾后 work 经 running 到 done）的包内测试：
//   - 推理阶段认领把非终态（waiting）work 置回 running；
//   - 静默 final 与交付收口把 work 置 done；非静默 final 在交付收口前保持 running；
//   - 收尾从 waiting 出发先回 running 再 done（迁移表不允许 waiting→done 直达）；
//   - 每一步状态迁移都走迁移表的合法路径（用 spv2.CanTransition 断言）；
//   - 收尾幂等：work 已终态不再更新、任务已结束不再写。
//
// 与 step_phases_test.go 同一套助手（newContextBaseTestServer / callStepOpen /
// callStepCommit / callTriggerComplete）；只新增断言，不放宽既有行为。

import (
	"context"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// workStatusOf 读 work 当前状态与关闭时间（收尾断言用）。
func workStatusOf(t *testing.T, st *store.Store, work string) (status, closedAt string) {
	t.Helper()
	w, err := st.GetWork(context.Background(), work)
	if err != nil {
		t.Fatalf("读 work %s 失败: %v", work, err)
	}
	return w.Status, w.ClosedAt
}

// assertLegalTransition 断言一次状态迁移在迁移表里合法（收尾不得靠放宽规则成立）。
func assertLegalTransition(t *testing.T, from, to string) {
	t.Helper()
	if !spv2.CanTransition(from, to) {
		t.Fatalf("状态迁移 %s → %s 不在合法迁移表里（不得改表放宽）", from, to)
	}
}

// TestStepOpenReasonClaimSetsRunning 推理阶段认领把 waiting 的 work 置回 running。
func TestStepOpenReasonClaimSetsRunning(t *testing.T) {
	const workID = "w-finish-claim"
	s, st, taskID := newContextBaseTestServer(t, workID)
	ctx := context.Background()
	// 有在途异步调用时 work 记 waiting（reasoner stepCalls 的语义）；这里直接置 waiting。
	if err := st.UpdateStatus(ctx, workID, spv2.WorkWaiting); err != nil {
		t.Fatalf("置 waiting 失败: %v", err)
	}
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	open, err := callStepOpen(t, s, protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}})
	if err != nil || !open.Claimed || open.Phase != "reason" {
		t.Fatalf("推理阶段认领应成功: %+v err=%v", open, err)
	}
	status, _ := workStatusOf(t, st, workID)
	if status != spv2.WorkRunning {
		t.Fatalf("推理阶段认领应把 waiting 置回 running，实际 %q", status)
	}
	assertLegalTransition(t, spv2.WorkWaiting, spv2.WorkRunning)
}

// TestStepCommitSilentFinalSetsWorkDone 静默 final 收尾后 work 为 done（经合法迁移）。
func TestStepCommitSilentFinalSetsWorkDone(t *testing.T) {
	const workID = "w-finish-silent"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{
			Text: "群里不该插话", Silent: true, Judgement: &protocol.StepJudgement{Status: "done"},
		}},
	}); err != nil {
		t.Fatalf("静默 final 提交失败: %v", err)
	}
	status, closedAt := workStatusOf(t, st, workID)
	if status != spv2.WorkDone || closedAt == "" {
		t.Fatalf("静默收尾后 work 应 done 且带关闭时间: status=%q closed_at=%q", status, closedAt)
	}
	assertLegalTransition(t, spv2.WorkRunning, spv2.WorkDone)
	// 幂等：再收一次不改关闭时间（已终态不再更新）。
	s.workFinishDone(context.Background(), workID)
	if _, again := workStatusOf(t, st, workID); again != closedAt {
		t.Fatalf("重复收尾不得改写关闭时间: %q → %q", closedAt, again)
	}
}

// TestDeliveryCloseSetsWorkDone 非静默 final 在交付收口前保持 running，收口后 done。
func TestDeliveryCloseSetsWorkDone(t *testing.T) {
	const workID = "w-finish-delivery"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	req := protocol.StepOpenRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item}}
	open, err := callStepOpen(t, s, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callStepCommit(t, s, protocol.StepCommitRequest{
		Work: workID, Trigger: req.Trigger, ClaimID: open.ClaimID,
		Outcome: protocol.StepOutcome{Final: &protocol.StepFinal{
			Text: "最终答复", Judgement: &protocol.StepJudgement{Status: "done"},
		}},
	}); err != nil {
		t.Fatalf("final 提交失败: %v", err)
	}
	// 交付未被入口确认前 work 保持 running（对账才能以 deliver 阶段唤醒重发）。
	if status, _ := workStatusOf(t, st, workID); status != spv2.WorkRunning {
		t.Fatalf("交付收口前 work 应保持 running，实际 %q", status)
	}
	if _, err := callTriggerComplete(t, s, protocol.TriggerCompletePayload{Work: workID, Trigger: req.Trigger}); err != nil {
		t.Fatalf("交付收口失败: %v", err)
	}
	status, closedAt := workStatusOf(t, st, workID)
	if status != spv2.WorkDone || closedAt == "" {
		t.Fatalf("交付收口后 work 应 done: status=%q closed_at=%q", status, closedAt)
	}
	assertLegalTransition(t, spv2.WorkRunning, spv2.WorkDone)
	// 幂等：重复收口不改关闭时间。
	if _, err := callTriggerComplete(t, s, protocol.TriggerCompletePayload{Work: workID, Trigger: req.Trigger}); err != nil {
		t.Fatalf("重复收口应幂等成功: %v", err)
	}
	if _, again := workStatusOf(t, st, workID); again != closedAt {
		t.Fatalf("重复收口不得改写关闭时间: %q → %q", closedAt, again)
	}
}

// TestWorkFinishDoneFromWaitingBridgesRunning 收尾从 waiting 出发先回 running 再 done：
// 迁移表不允许 waiting→done 直达，收尾必须经 running 桥接（不改表放宽）。
func TestWorkFinishDoneFromWaitingBridgesRunning(t *testing.T) {
	const workID = "w-finish-bridge"
	s, st, _ := newContextBaseTestServer(t, workID)
	ctx := context.Background()
	if err := st.UpdateStatus(ctx, workID, spv2.WorkWaiting); err != nil {
		t.Fatal(err)
	}
	// 钉住「不改迁移表」：waiting→done 仍非法，waiting→running、running→done 合法。
	if spv2.CanTransition(spv2.WorkWaiting, spv2.WorkDone) {
		t.Fatal("迁移表被放宽了：waiting→done 不应合法")
	}
	assertLegalTransition(t, spv2.WorkWaiting, spv2.WorkRunning)
	assertLegalTransition(t, spv2.WorkRunning, spv2.WorkDone)
	s.workFinishDone(ctx, workID)
	if status, _ := workStatusOf(t, st, workID); status != spv2.WorkDone {
		t.Fatalf("waiting 经 running 桥接后应 done，实际 %q", status)
	}
}

// TestFinishTaskIdempotent 任务已结束就不再写：重复 FinishTask 不改名、不刷活跃时间。
func TestFinishTaskIdempotent(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/memory.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	task, err := st.OpenTask("conv-finish", "任务")
	if err != nil {
		t.Fatal(err)
	}
	done, err := st.FinishTask(task.ID, "完成名")
	if err != nil || done.Status != store.TaskDone || done.Name != "完成名" {
		t.Fatalf("首次完结不符: %+v err=%v", done, err)
	}
	// 重复完结（带不同名字）：已结束不再写，名字与活跃时间都不变。
	again, err := st.FinishTask(task.ID, "另一个名字")
	if err != nil {
		t.Fatalf("重复完结应幂等成功: %v", err)
	}
	if again.Name != "完成名" || again.Status != store.TaskDone || again.UpdatedAt != done.UpdatedAt {
		t.Fatalf("重复完结不得改写已结束任务: %+v（原 %+v）", again, done)
	}
}
