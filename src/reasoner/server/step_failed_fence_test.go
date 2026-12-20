package server

// 迟到 stalled 的围栏回归（#142）：旧认领的模型调用仍在跑时，租约已失、触发已被新认领
// 重派（session 对旧 claim 的 step_commit 回 conflict）。随后模型失败进入 stepFail：
// 失败收口必须走带 claim_id 围栏的 step_commit(failed)，由 session 拒绝——不裸发
// work_update(stalled)、不向入口交付失败说明、不裸 store 失败原文，活 work 不被误拍。

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

// gatedFailLLM 是可放行的必失败模型替身：Chat 通知 entered 后等待 release（或 ctx 取消），
// 随后返回错误。用来在「旧认领的模型调用在途」期间模拟对账重派 / 新认领推进。
type gatedFailLLM struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (f *gatedFailLLM) Chat(ctx context.Context, _ llm.ChatRequest) (llm.ChatResult, error) {
	f.once.Do(func() { close(f.entered) })
	select {
	case <-ctx.Done():
		return llm.ChatResult{}, ctx.Err()
	case <-f.release:
	}
	return llm.ChatResult{}, errors.New("模型接口炸了（迟到）")
}

// TestLateStalledRejectedByClaimFence 迟到的模型失败经 claim_id 围栏被拒，零副作用。
func TestLateStalledRejectedByClaimFence(t *testing.T) {
	model := &gatedFailLLM{entered: make(chan struct{}), release: make(chan struct{})}
	env := startStepEnv(t, stepEnvOpts{client: model})
	env.sess.mu.Lock()
	env.sess.commitErrCode = spv2.CodeConflict
	env.sess.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := dialAs(t, ctx, env.s.WsURL(), "reasoner", "session")
	call, err := spv2.NewCall("w-step", spv2.ServiceRef("session"), spv2.ServiceRef("reasoner"), "resume",
		protocol.ResumePayload{Work: "w-step", Trigger: protocol.Trigger{Kind: "user", Item: "msg-1"}})
	if err != nil {
		t.Fatal(err)
	}
	type reply struct {
		out map[string]any
		err error
	}
	replies := make(chan reply, 1)
	go func() {
		resp, err := c.Call(ctx, call)
		if err != nil {
			replies <- reply{err: err}
			return
		}
		var out map[string]any
		if derr := protocol.DecodeRaw(resp.Body, &out); derr != nil {
			replies <- reply{err: derr}
			return
		}
		replies <- reply{out: out}
	}()

	select {
	case <-model.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("后台单步没有开始调用模型")
	}
	close(model.release)
	waitFor(t, "失败收口尝试到达 session 替身", func() bool {
		snap := env.sess.snapshot()
		return len(snap.commits) == 1 || hasStatus(snap.statuses, "stalled")
	})
	waitFor(t, "失败收口后后台单步已退出", func() bool { return activeStepCount(env.s) == 0 })
	snap := env.sess.snapshot()

	if hasStatus(snap.statuses, "stalled") {
		t.Fatalf("围栏拒绝后不得裸发 work_update(stalled) 误拍活 work: statuses=%v commits=%d", snap.statuses, len(snap.commits))
	}
	if delivers, _ := env.portal.snapshot(); len(delivers) != 0 {
		t.Fatalf("围栏拒绝后不得向入口交付失败说明: %+v", delivers)
	}
	for _, sp := range snap.stores {
		if strings.Contains(sp.Content, "本轮推理失败") || strings.Contains(sp.Meta, "step_failed") {
			t.Fatalf("围栏拒绝后不得以裸 store 写失败原文: %+v", sp)
		}
	}
	if len(snap.commits) != 1 {
		t.Fatalf("模型失败应经带围栏的 step_commit(failed) 收口一次: commits=%+v statuses=%v", snap.commits, snap.statuses)
	}
	commit := snap.commits[0]
	if commit.ClaimID != "claim-1" {
		t.Fatalf("失败收口必须原样带回旧认领的 claim_id: %+v", commit)
	}
	raw, err := protocol.EncodePayload(commit)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := protocol.DecodeRaw(raw, &wire); err != nil {
		t.Fatal(err)
	}
	outcome, _ := wire["outcome"].(map[string]any)
	failed, _ := outcome["failed"].(map[string]any)
	text, _ := failed["text"].(string)
	if !strings.Contains(text, "本轮推理失败") || !strings.Contains(text, "模型接口炸了（迟到）") {
		t.Fatalf("step_commit 应携带 failed.text 失败原文: %#v", outcome)
	}
	select {
	case r := <-replies:
		if r.err != nil {
			t.Fatalf("resume 应已受理: %v", r.err)
		}
		if r.out["status"] != "accepted" {
			t.Fatalf("resume 受理回执应为 accepted: %v", r.out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resume 未及时回受理回执")
	}
	assertNoStepState(t, env.s)
}
