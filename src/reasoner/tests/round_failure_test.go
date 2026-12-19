package tests

// 「这一步没跑起来」的可见性：LLM 调用失败 → 说明送到入口、work 置 stalled、
// 失败原文落账、门户能按 retry（wake{kind:retry}）重跑（M2 S2-2 无状态单步 stepFail；
// 旧 notifyRoundFailure + 内存 lastError 已随黑板删除）。

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/reasoner/server"
	"github.com/NouSart/sump/spv2"
)

// failLLM 每次调用都失败，并记下调用次数（用来验证 retry 真的把轮次重跑了一遍）。
type failLLM struct {
	calls atomic.Int64
	err   error
}

func (f *failLLM) Chat(context.Context, llm.ChatRequest) (llm.ChatResult, error) {
	f.calls.Add(1)
	return llm.ChatResult{}, f.err
}

// startEnvWithLLM 起一套最小环境（中心 / boss / 记忆 / reasoner），LLM 客户端由调用方给。
func startEnvWithLLM(t *testing.T, sc *stubCenter, client llm.Client) (*server.Server, *stubBoss, *stubMemory) {
	t.Helper()
	boss := startStubBoss(t, sc)
	mem := startStubMemory(t, sc)
	s := server.New(strictConfig(t, server.Config{
		Name:              "reasoner",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Session:           "session",
		LLM:               client,
	}), log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	mem.setReasonerURL(s.WsURL())
	return s, boss, mem
}

// callAction 以 name 的身份向 reasoner 发一个原生 call，返回回执。
func callAction(t *testing.T, c *spv2.Client, ctx context.Context, name, action string, in any) outcome {
	t.Helper()
	return callFrom(t, c, name, "w-test", action, in, ctx)
}

func TestRoundFailureNotifiesBossAndKeepsTask(t *testing.T) {
	sc := startStubCenter(t)
	// M2 S2-2：retry 来源校验改账本事实（work 的 entry/owner），不再硬编码门户名。
	// 本用例入口是 stub-boss（message 的 from），故以 stub-boss 身份重试。
	fake := &failLLM{err: errors.New("LLM 连接被重置")}
	s, boss, mem := startEnvWithLLM(t, sc, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := dialAs(t, ctx, s.WsURL(), "reasoner", "stub-boss")

	sendFrom(t, s, "stub-boss", map[string]any{"text": "现在几点了"})

	var failure protocol.DeliverPayload
	select {
	case failure = <-boss.delivered:
	case <-time.After(10 * time.Second):
		t.Fatal("超时：LLM 失败后 boss 没收到任何说明（用户会以为任务还在跑）")
	}
	if !strings.Contains(failure.Text, "本轮推理失败") || !strings.Contains(failure.Text, "LLM 连接被重置") {
		t.Fatalf("失败说明应带上原因，实际: %q", failure.Text)
	}
	if !strings.Contains(failure.Text, "重试") {
		t.Fatalf("失败说明应告诉用户怎么继续，实际: %q", failure.Text)
	}
	if failure.ConversationID == "" {
		t.Fatalf("失败说明必须带会话号（门户据此重试）: %+v", failure)
	}

	// 任务没被关：reasoner 仍认这个会话有进行中的任务，且记着失败原因——retry 才会受理。
	// 轮次收尾（running=false）存在极短的窗口，重试撞上属正常，故按次轮询。
	deadline := time.Now().Add(10 * time.Second)
	var lastErr string
	retried := false
	for time.Now().Before(deadline) {
		rp := callAction(t, c, ctx, "stub-boss", "retry", payloads.RetryPayload{ConversationID: failure.ConversationID})
		if !rp.OK {
			lastErr = rp.Error
			time.Sleep(50 * time.Millisecond)
			continue
		}
		var rr payloads.RetryResult
		if err := protocol.DecodeRaw(rp.Data, &rr); err != nil {
			t.Fatal(err)
		}
		if !rr.Retried || rr.ConversationID != failure.ConversationID {
			t.Fatalf("重试回执不符: %+v", rr)
		}
		retried = true
		break
	}
	if !retried {
		t.Fatalf("失败后任务应保留并可重试，实际一直被拒: %s", lastErr)
	}

	// 重试真的又跑了一轮，而不只是翻了个标志位。
	deadline = time.Now().Add(5 * time.Second)
	for fake.calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := fake.calls.Load(); got < 2 {
		t.Fatalf("重试后应再跑一轮，LLM 调用次数 = %d", got)
	}

	// S3 核验：上一轮失败原文经带 claim_id 围栏的 step_commit(failed) 提交（session 同一
	// 事务落 reasoning + meta.step_failed 并置 work stalled），不再由 reasoner 裸 store 代写；
	// retry 的受理与触发都来自账本事实——不是内存里的 lastError（已随黑板删除）。
	// 注：组装规则把 kind=reasoning 排除在模型上下文外（session/assemble），失败原文
	// 供账本回查与门户展示，不回灌模型——这是既有组装语义，本用例只钉住落账事实。
	hasFailureCommit := false
	for _, c := range mem.StepCommits() {
		if c.Outcome.Failed != nil && strings.Contains(c.Outcome.Failed.Text, "（本轮推理失败）") &&
			strings.Contains(c.Outcome.Failed.Text, "LLM 连接被重置") {
			hasFailureCommit = true
			if c.ClaimID == "" {
				t.Fatalf("失败收口必须原样带回 claim_id: %+v", c)
			}
		}
	}
	if !hasFailureCommit {
		t.Fatalf("失败原文应经 step_commit(failed) 提交: %+v", mem.StepCommits())
	}
	hasFailureRecord := false
	for _, sp := range mem.AllRecords() {
		if sp.Kind == "reasoning" && strings.Contains(sp.Content, "（本轮推理失败）") &&
			strings.Contains(sp.Content, "LLM 连接被重置") && strings.Contains(sp.Meta, "step_failed") {
			hasFailureRecord = true
		}
	}
	if !hasFailureRecord {
		t.Fatalf("失败原文应按 failed 落账（kind=reasoning + step_failed）: %+v", mem.AllRecords())
	}
}
