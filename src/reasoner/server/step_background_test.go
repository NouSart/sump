package server

// 后台单步的硬化测试：并发上限（饱和不新起、触发留给对账）、尝试预算绑定认领租约
// 余量（到点取消、不迟到写账本）。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
)

// blockingLLM 每次 Chat 通知 count 并等 release（或 ctx 取消），随后回最终答复 + 判定。
type blockingLLM struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
}

func (b *blockingLLM) Chat(ctx context.Context, _ llm.ChatRequest) (llm.ChatResult, error) {
	b.mu.Lock()
	b.calls++
	n := b.calls
	b.mu.Unlock()
	if n == 1 {
		select {
		case b.entered <- struct{}{}:
		default:
		}
	}
	select {
	case <-ctx.Done():
		return llm.ChatResult{}, ctx.Err()
	case <-b.release:
	}
	return llm.ChatResult{Message: llm.Message{
		Role: "assistant", Content: "后台答复",
		ToolCalls: []llm.ToolCall{stepToolCall("task_status", `{"status":"done"}`)},
	}}, nil
}

func (b *blockingLLM) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

// TestResumeSaturationBounded：后台单步并发已达上限时，后续 resume 仍回受理 accepted
// 但不新起 goroutine（不再调模型）、计饱和指标；正在跑的那一步不受影响，腾出名额后
// 后续 resume 正常启动（饱和丢的由账本/对账重派）。
func TestResumeSaturationBounded(t *testing.T) {
	model := &blockingLLM{entered: make(chan struct{}, 1), release: make(chan struct{})}
	env := startStepEnv(t, stepEnvOpts{client: model})
	env.s.stepMu.Lock()
	env.s.stepLimit = 1
	env.s.stepMu.Unlock()
	resume := protocol.ResumePayload{Work: "w-step", Trigger: protocol.Trigger{Kind: "user", Item: "msg-1"}}

	out, err := fireResumeStep(t, env.s, "session", resume)
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("第一帧 resume 应受理 accepted: out=%v err=%v", out, err)
	}
	select {
	case <-model.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("首个后台单步没有开始调用模型")
	}
	out, err = fireResumeStep(t, env.s, "session", resume)
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("饱和时 resume 仍应回受理回执 accepted（触发已持久化由对账重派）: out=%v err=%v", out, err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := model.count(); n != 1 {
		t.Fatalf("并发饱和时不得再起后台单步（不应再调模型）: calls=%d（应 1）", n)
	}
	saturated := 0.0
	if reg := env.s.metricsRegistry(); reg != nil {
		for _, m := range reg.Snapshot() {
			if m.Name == stepSaturatedMetric {
				saturated += m.Value
			}
		}
	}
	if saturated < 1 {
		t.Fatalf("饱和应记指标 %s: got %v", stepSaturatedMetric, saturated)
	}

	close(model.release)
	waitFor(t, "首个后台单步完成交付并释放并发名额", func() bool {
		delivers, _ := env.portal.snapshot()
		return len(delivers) == 1 && activeStepCount(env.s) == 0
	})
	out, err = fireResumeStep(t, env.s, "session", resume)
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("名额腾出后 resume 应受理 accepted: out=%v err=%v", out, err)
	}
	waitFor(t, "腾出名额后第二个后台单步启动并调用模型", func() bool { return model.count() == 2 })
	waitFor(t, "第二个后台单步完成交付", func() bool {
		delivers, _ := env.portal.snapshot()
		return len(delivers) == 2
	})
	assertNoStepState(t, env.s)
}

// TestLeaseBudgetBoundsAttempt：leaseBudget 取 lease_until 减提交余量；租约过短时只留
// 剩余的一半；空 / 非法 lease_until 不加额外期限。
func TestLeaseBudgetBoundsAttempt(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	ctx, cancel := leaseBudget(context.Background(), now.Add(180*time.Second).Format(time.RFC3339Nano), now)
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok || !dl.Equal(now.Add(180*time.Second-stepCommitMargin)) {
		t.Fatalf("默认租约的尝试预算应为 lease_until 减提交余量: deadline=%v ok=%v", dl, ok)
	}
	ctx2, cancel2 := leaseBudget(context.Background(), now.Add(10*time.Second).Format(time.RFC3339Nano), now)
	defer cancel2()
	dl2, ok := ctx2.Deadline()
	if !ok || !dl2.Equal(now.Add(5*time.Second)) {
		t.Fatalf("短租约应只留剩余的一半作余量: deadline=%v ok=%v", dl2, ok)
	}
	for _, bad := range []string{"", "不是时间"} {
		ctx3, cancel3 := leaseBudget(context.Background(), bad, now)
		if _, has := ctx3.Deadline(); has {
			t.Fatalf("lease_until=%q 不应加额外期限", bad)
		}
		cancel3()
	}
}

// budgetLLM 阻塞到 ctx 结束并回报 ctx.Err()，用来验证尝试预算到点取消。
type budgetLLM struct {
	once    sync.Once
	done    chan error
	entered chan struct{}
}

func (b *budgetLLM) Chat(ctx context.Context, _ llm.ChatRequest) (llm.ChatResult, error) {
	b.once.Do(func() { close(b.entered) })
	<-ctx.Done()
	b.done <- ctx.Err()
	return llm.ChatResult{}, ctx.Err()
}

// TestResumeAttemptBudgetStopsAtLeaseMargin：step_open 回的租约只有 2s 时，后台尝试的
// 预算 = 租约余量（约 1s），到点取消模型调用；取消后的失败收口（同一 attempt ctx 已过期）
// 不会把迟到结果写进账本（不提交、不交付、不写失败原文）。
func TestResumeAttemptBudgetStopsAtLeaseMargin(t *testing.T) {
	model := &budgetLLM{done: make(chan error, 1), entered: make(chan struct{})}
	env := startStepEnv(t, stepEnvOpts{client: model})
	env.sess.mu.Lock()
	env.sess.openResp.LeaseUntil = time.Now().Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	env.sess.mu.Unlock()

	out, err := fireResumeStep(t, env.s, "session", protocol.ResumePayload{
		Work: "w-step", Trigger: protocol.Trigger{Kind: "user", Item: "msg-1"},
	})
	if err != nil || out["status"] != "accepted" {
		t.Fatalf("resume 应受理 accepted: out=%v err=%v", out, err)
	}
	select {
	case <-model.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("后台单步没有开始调用模型")
	}
	select {
	case err := <-model.done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("模型调用应在尝试预算到点时以 DeadlineExceeded 取消，实际: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("尝试预算没有在租约余量处取消模型调用")
	}
	waitFor(t, "预算到点后的后台单步已退出", func() bool { return activeStepCount(env.s) == 0 })
	snap := env.sess.snapshot()
	if len(snap.commits) != 0 || len(snap.statuses) != 0 {
		t.Fatalf("预算到点后的迟到失败不得写账本: commits=%+v statuses=%v", snap.commits, snap.statuses)
	}
	if delivers, _ := env.portal.snapshot(); len(delivers) != 0 {
		t.Fatalf("预算到点后不得交付: %+v", delivers)
	}
	for _, sp := range snap.stores {
		if sp.Kind == "reasoning" {
			t.Fatalf("预算到点后不得裸写失败原文: %+v", sp)
		}
	}
	assertNoStepState(t, env.s)
}
