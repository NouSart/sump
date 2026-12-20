package store

// 单步认领与提交（M2 S1a）的 store 层测试：围栏、重放、交付意图、催办计数与老库迁移。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

// newStepStore 开一个新库并登记 work / task / 会话，返回触发条目 id。
func newStepStore(t *testing.T, workID string) (*Store, string, string, string) {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if _, err := st.EnsureWork(ctx, spv2.Work{
		ID: workID, Root: workID, Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("owner"), Agent: spv2.AgentRef("reasoner"),
		Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
	}); err != nil {
		t.Fatal(err)
	}
	task, err := st.OpenTask("conv-"+workID, "单步任务")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.LinkWorkTask(ctx, workID, task.ID); err != nil {
		t.Fatal(err)
	}
	res, err := st.DB().Exec(
		`INSERT INTO messages(conversation_id, role, content, kind, meta, seq, task_id, work_id, visibility, created_at)
		 VALUES(?, 'user', '触发', 'user', '', 1, ?, ?, 'work', ?)`,
		"conv-"+workID, task.ID, workID, time.Now().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return st, task.ID, "conv-" + workID, fmt.Sprintf("%d", id)
}

func stepCommitInput(work, item, claim, conv, task string, now time.Time) StepCommitInput {
	return StepCommitInput{
		Work: work, TriggerKind: "user", TriggerItem: item, ClaimID: claim,
		ConversationID: conv, TaskID: task, Now: now,
	}
}

func TestBatchChecksBudgetBeforeOpeningCalls(t *testing.T) {
	const work = "batch-limit"
	ctx, now := t.Context(), time.Now()
	st, task, conv, item := newStepStore(t, work)
	if err := st.Renew(ctx, work, spv2.Lease{MaxToolCalls: 1}); err != nil {
		t.Fatal(err)
	}
	claim, err := st.ClaimTrigger(ctx, work, "user", item, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, task, now)
	in.OutcomeKind, in.Reasoning, in.Text = "calls", "本轮分析", "调用两个工具"
	in.Calls = []StepCallInput{
		{Service: "timer", Action: "sleep", Name: "timer__sleep", Arguments: "{}"},
		{Service: "reader", Action: "read", Name: "reader__read", Arguments: "{}", Sync: true},
	}
	if _, err := st.CommitStepAtomic(ctx, in); !spv2.IsCode(err, spv2.CodeResourceExhausted) {
		t.Fatalf("剩余 1 次时整批 2 次调用应被拒绝，得到 %v", err)
	}
	for query, want := range map[string]int{
		"SELECT count(*) FROM messages":                             1,
		"SELECT count(*) FROM calls":                                0,
		"SELECT count(*) FROM step_calls":                           0,
		"SELECT tools_left FROM works":                              1,
		"SELECT count(*) FROM trigger_states WHERE state='running'": 1,
	} {
		var got int
		if err := st.DB().QueryRowContext(ctx, query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s 返回 %d，期望 %d，错误 %v", query, got, want, err)
		}
	}
	if err := st.Renew(ctx, work, spv2.Lease{MaxToolCalls: 2}); err != nil {
		t.Fatal(err)
	}
	ok, err := st.CommitStepAtomic(ctx, in)
	if err != nil || len(ok.Calls) != 2 || ok.Replayed {
		t.Fatalf("额度恰好够用时应开两次调用: %+v %v", ok, err)
	}
	if rem, err := st.Charge(ctx, work, spv2.Charge{ToolCalls: 2}); err != nil || rem.ToolCalls != 0 {
		t.Fatalf("预检不得代替执行前扣减: %+v %v", rem, err)
	}
	again, err := st.CommitStepAtomic(ctx, in)
	if err != nil || !again.Replayed || len(again.Calls) != 2 {
		t.Fatalf("零余额时仍应能查询既有提交: %+v %v", again, err)
	}
	for i, c := range again.Calls {
		if c.State != "exists" || c.CallID != ok.Calls[i].CallID {
			t.Fatalf("第 %d 个调用重放回执不符", i)
		}
	}
}

// forceClaimTrigger 直接把某触发写成「running + 持有 claim + 活租约」（绕过 ClaimTrigger
// 的 work 级互斥）：只给提交期纵深围栏的测试构造「并发认领已越权发生 / 旧行已持 claim」
// 的既成事实；正常认领路径仍走 ClaimTrigger。
func forceClaimTrigger(t *testing.T, st *Store, work, kind, item, claimID string, until, now time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.EnsureTriggerPending(ctx, work, kind, item, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(
		`UPDATE trigger_states SET state = ?, claim_id = ?, lease_until = ?, updated_at = ?
		 WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		TriggerStateRunning, claimID, until.UTC().Format(time.RFC3339Nano), now.UTC().Format(time.RFC3339Nano), work, kind, item); err != nil {
		t.Fatalf("forceClaimTrigger(%s/%s/%s): %v", work, kind, item, err)
	}
}

// TestClaimTriggerFence 认领成功；租约内第二个认领者被拒；过期后可重新认领；
// completed 只回 ACK；completing 认领后仍保持 completing。
func TestClaimTriggerFence(t *testing.T) {
	const work = "w-claim"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	first, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil || first.ClaimID == "" || first.State != TriggerStateRunning {
		t.Fatalf("首次认领应成功: %+v err=%v", first, err)
	}
	if !first.LeaseUntil.Equal(now.Add(3 * time.Minute)) {
		t.Fatalf("租约应为 now+3m: %v", first.LeaseUntil)
	}
	// 租约内第二个认领者：conflict，且不改既有认领。
	if _, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now.Add(time.Minute)); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("租约内重复认领应 ErrTriggerConflict，实际: %v", err)
	}
	claim, lease, err := st.TriggerLease(ctx, work, "user", item)
	if err != nil || claim != first.ClaimID || lease == "" {
		t.Fatalf("被拒的认领不得改写围栏: claim=%q lease=%q err=%v", claim, lease, err)
	}
	// 租约过期后：重新认领拿到新 claim_id。
	second, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now.Add(4*time.Minute))
	if err != nil || second.ClaimID == "" || second.ClaimID == first.ClaimID {
		t.Fatalf("过期后应可重新认领且换 claim_id: %+v err=%v", second, err)
	}
	// completed：只回 ACK。
	if err := st.SetTriggerState(ctx, work, "user", item, TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	ack, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now.Add(5*time.Minute))
	if err != nil || !ack.CompletedAck || ack.ClaimID != "" {
		t.Fatalf("completed 应只回 ACK: %+v err=%v", ack, err)
	}
	// completing：认领后状态保持 completing（交付还没被入口确认）。
	if err := st.SetTriggerState(ctx, work, "user", item, TriggerStateCompleting, ""); err != nil {
		t.Fatal(err)
	}
	c, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now.Add(6*time.Minute))
	if err != nil || c.State != TriggerStateCompleting || c.ClaimID == "" {
		t.Fatalf("completing 认领后应保持 completing: %+v err=%v", c, err)
	}
}

// 服务入口鉴权后到开始事务之间，取消可能已经提交。用两次独立事务固定先后顺序。
func TestStepRejectsClosedWorkInTransaction(t *testing.T) {
	for _, phase := range []string{"pending", "claim", "commit"} {
		t.Run(phase, func(t *testing.T) {
			const work = "closed-step"
			st, task, conv, item := newStepStore(t, work)
			ctx, now := context.Background(), time.Now()
			var claim TriggerClaim
			if phase == "commit" {
				var err error
				claim, err = st.ClaimTrigger(ctx, work, "user", item, time.Minute, now)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := st.UpdateStatus(ctx, work, spv2.WorkCancelled); err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "pending":
				if _, err := st.EnsureTriggerPending(ctx, work, "user", item, now); !errors.Is(err, ErrTriggerConflict) {
					t.Fatalf("取消已入账，不能再登记触发: %v", err)
				}
			case "claim":
				if _, err := st.ClaimTrigger(ctx, work, "user", item, time.Minute, now); !errors.Is(err, ErrTriggerConflict) {
					t.Fatalf("取消已入账，不能再认领: %v", err)
				}
			case "commit":
				in := stepCommitInput(work, item, claim.ClaimID, conv, task, now.Add(time.Second))
				in.OutcomeKind, in.Reasoning = "calls", "过期的推理"
				in.Calls = []StepCallInput{{Service: "timer", Action: "sleep", Name: "timer__sleep", Arguments: "{}"}}
				if _, err := st.CommitStepAtomic(ctx, in); !errors.Is(err, ErrTriggerConflict) {
					t.Fatalf("取消已入账，旧的认领不能再提交: %v", err)
				}
			}
			var messages, calls int
			if err := st.DB().QueryRow("SELECT (SELECT count(*) FROM messages), (SELECT count(*) FROM calls)").Scan(&messages, &calls); err != nil {
				t.Fatal(err)
			}
			if messages != 1 || calls != 0 {
				t.Fatalf("取消后有额外副作用: messages=%d calls=%d", messages, calls)
			}
		})
	}
}

// TestCommitStepFenceZeroSideEffects claim_id 不匹配 / 租约过期的提交被拒且零副作用。
func TestCommitStepFenceZeroSideEffects(t *testing.T) {
	const work = "w-fence"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}

	countRows := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := st.DB().QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	msgBefore := countRows(`SELECT COUNT(*) FROM messages`)

	for _, tc := range []struct {
		name  string
		claim string
		at    time.Time
	}{
		{"claim_id 不匹配", "claim-别人", now.Add(time.Second)},
		{"租约已过期", claim.ClaimID, now.Add(4 * time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := stepCommitInput(work, item, tc.claim, conv, task, tc.at)
			in.OutcomeKind = "calls"
			in.Calls = []StepCallInput{{Service: "shell", Action: "run", Name: "shell__run", Arguments: `{"command":"pwd"}`, Trace: "pwd"}}
			if _, err := st.CommitStepAtomic(ctx, in); !errors.Is(err, ErrTriggerConflict) {
				t.Fatalf("应 ErrTriggerConflict，实际: %v", err)
			}
			if n := countRows(`SELECT COUNT(*) FROM messages`); n != msgBefore {
				t.Fatalf("被拒提交不得写消息: %d → %d", msgBefore, n)
			}
			if n := countRows(`SELECT COUNT(*) FROM calls`); n != 0 {
				t.Fatalf("被拒提交不得开账: %d", n)
			}
			if n := countRows(`SELECT COUNT(*) FROM step_calls`); n != 0 {
				t.Fatalf("被拒提交不得写去重键: %d", n)
			}
			state, _, err := st.GetTriggerState(ctx, work, "user", item)
			if err != nil || state != TriggerStateRunning {
				t.Fatalf("被拒提交不得改触发状态: %q err=%v", state, err)
			}
		})
	}
}

// TestCommitStepCallsAndReplay calls 落账齐全；同触发同 claim 重放返回 exists 且不重复开账。
func TestCommitStepCallsAndReplay(t *testing.T) {
	const work = "w-calls"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, task, now.Add(time.Second))
	in.OutcomeKind = "calls"
	in.Text = "先看看目录"
	in.Reasoning = "想了一下"
	in.Calls = []StepCallInput{
		{Service: "shell", Action: "run", Name: "shell__run", Arguments: `{"command":"pwd"}`, Trace: "pwd"},
		{Service: "files", Action: "read", Name: "files__read", Arguments: `{"id":"f1"}`, Trace: "files__read {\"id\":\"f1\"}"},
	}
	out, err := st.CommitStepAtomic(ctx, in)
	if err != nil {
		t.Fatalf("calls 提交失败: %v", err)
	}
	if len(out.Calls) != 2 || out.Calls[0].State != "new" || out.Calls[1].State != "new" ||
		out.Calls[0].CallID == "" || out.Calls[0].CallID == out.Calls[1].CallID {
		t.Fatalf("开账回执不对: %+v", out.Calls)
	}
	// assistant 文本、reasoning、两条工具轨迹都在；calls 行与去重键齐全。
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='assistant' AND content='先看看目录'`, work).Scan(&n); err != nil || n != 1 {
		t.Fatalf("assistant 消息缺失: n=%d err=%v", n, err)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='reasoning'`, work).Scan(&n); err != nil || n != 1 {
		t.Fatalf("reasoning 消息缺失: n=%d err=%v", n, err)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_call'`, work).Scan(&n); err != nil || n != 2 {
		t.Fatalf("工具轨迹应 2 条: n=%d err=%v", n, err)
	}
	// 轨迹 meta 与 reasoner 现有形状一致：tool / call_id / arguments。
	var meta string
	if err := st.DB().QueryRow(`SELECT meta FROM messages WHERE work_id=? AND kind='tool_call' ORDER BY seq LIMIT 1`, work).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		t.Fatalf("轨迹 meta 不是 JSON: %q", meta)
	}
	if m["tool"] != "shell__run" || m["call_id"] != out.Calls[0].CallID || !strings.Contains(fmt.Sprint(m["arguments"]), "pwd") {
		t.Fatalf("轨迹 meta 形状不对: %v", m)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM calls WHERE work=?`, work).Scan(&n); err != nil || n != 2 {
		t.Fatalf("calls 行应 2 条: n=%d err=%v", n, err)
	}
	// 触发 completed、认领已释放（lease 清空、claim 保留）。
	state, _, err := st.GetTriggerState(ctx, work, "user", item)
	if err != nil || state != TriggerStateCompleted {
		t.Fatalf("calls 提交后触发应 completed: %q err=%v", state, err)
	}
	claimID, lease, err := st.TriggerLease(ctx, work, "user", item)
	if err != nil || claimID != claim.ClaimID || lease != "" {
		t.Fatalf("提交后应释放租约并保留 claim: claim=%q lease=%q err=%v", claimID, lease, err)
	}

	// 重放：同触发同 claim 再来一次 → exists，不重复开账、不重复写消息。
	msgBefore := 0
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&msgBefore); err != nil {
		t.Fatal(err)
	}
	replay, err := st.CommitStepAtomic(ctx, in)
	if err != nil {
		t.Fatalf("同 claim 重放应成功: %v", err)
	}
	if !replay.Replayed || len(replay.Calls) != 2 {
		t.Fatalf("重放回执不对: %+v", replay)
	}
	for i, c := range replay.Calls {
		if c.State != "exists" || c.CallID != out.Calls[i].CallID {
			t.Fatalf("重放应返回既有 call_id（exists）: %+v vs %+v", c, out.Calls[i])
		}
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM calls`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("重放不得重复开账: %d", n)
	}
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil || n != msgBefore {
		t.Fatalf("重放不得重复写消息: %d → %d", msgBefore, n)
	}
	// 换 claim 的重放：conflict。
	bad := in
	bad.ClaimID = "claim-别人"
	if _, err := st.CommitStepAtomic(ctx, bad); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("换 claim 重放应 conflict: %v", err)
	}
	// 已按 calls 落账却改口 final：conflict。
	changed := in
	changed.OutcomeKind = "final"
	changed.Calls = nil
	changed.Text = "改口"
	changed.DeliverPayload = []byte("x")
	if _, err := st.CommitStepAtomic(ctx, changed); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("重放改口应 conflict: %v", err)
	}
}

// TestCommitStepFinalAndSilent final 建唯一 deliver_id 的交付意图并置 completing；
// 静默收尾直接 completed、不建交付意图；重放返回同一 deliver_id。
func TestCommitStepFinalAndSilent(t *testing.T) {
	const work = "w-final"
	st, task, conv, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()
	claim, err := st.ClaimTrigger(ctx, work, "user", item, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, item, claim.ClaimID, conv, task, now.Add(time.Second))
	in.OutcomeKind = "final"
	in.Text = "最终答复"
	in.DeliverPayload = []byte("payload-bytes")
	in.Judgement = &StepJudgementInput{Status: "done", Title: "答复"}
	out, err := st.CommitStepAtomic(ctx, in)
	if err != nil {
		t.Fatalf("final 提交失败: %v", err)
	}
	wantID := DeliveryIDFor(work, "user", item)
	if out.DeliverID != wantID {
		t.Fatalf("deliver_id 应由 (work, trigger) 确定: %q vs %q", out.DeliverID, wantID)
	}
	state, _, err := st.GetTriggerState(ctx, work, "user", item)
	if err != nil || state != TriggerStateCompleting {
		t.Fatalf("final 后触发应 completing: %q err=%v", state, err)
	}
	row, err := st.GetDelivery(ctx, work, "user", item)
	if err != nil || row.DeliverID != wantID || string(row.Payload) != "payload-bytes" || row.State != "pending" {
		t.Fatalf("交付意图行不对: %+v err=%v", row, err)
	}
	// 重放：同一 deliver_id，不重复建行。
	replay, err := st.CommitStepAtomic(ctx, in)
	if err != nil || !replay.Replayed || replay.DeliverID != wantID {
		t.Fatalf("final 重放应回原 deliver_id: %+v err=%v", replay, err)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM deliveries`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("交付意图应唯一: %d", n)
	}

	// 静默收尾（独立 work；上面 work 已有待确认交付，被 work 级互斥占住）：直接 completed、
	// 不建交付意图、work→done 与触发收口同一事务。
	const silentWork = "w-final-silent"
	sst, stask, sconv, sitem := newStepStore(t, silentWork)
	sclaim, err := sst.ClaimTrigger(ctx, silentWork, "user", sitem, 3*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	silent := stepCommitInput(silentWork, sitem, sclaim.ClaimID, sconv, stask, now.Add(time.Second))
	silent.OutcomeKind = "final"
	silent.Text = "这一轮不说出去"
	silent.Silent = true
	sout, err := sst.CommitStepAtomic(ctx, silent)
	if err != nil || sout.DeliverID != "" {
		t.Fatalf("静默收尾不应建交付意图: %+v err=%v", sout, err)
	}
	if state, _, err := sst.GetTriggerState(ctx, silentWork, "user", sitem); err != nil || state != TriggerStateCompleted {
		t.Fatalf("静默收尾应直接 completed: %q err=%v", state, err)
	}
	var sn int
	if err := sst.DB().QueryRow(`SELECT COUNT(*) FROM deliveries`).Scan(&sn); err != nil || sn != 0 {
		t.Fatalf("静默不得建交付意图: %d err=%v", sn, err)
	}
	if w, err := sst.GetWork(ctx, silentWork); err != nil || w.Status != spv2.WorkDone {
		t.Fatalf("静默收尾应在同一事务把 work 置 done: %q err=%v", w.Status, err)
	}
	// 静默文本落 reasoning（它没有对任何人说过这句话）。
	if err := sst.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='reasoning' AND content='这一轮不说出去'`, silentWork).Scan(&sn); err != nil || sn != 1 {
		t.Fatalf("静默文本应落 reasoning: %d err=%v", sn, err)
	}
}

// TestCommitStepParkedReminders parked 落 reasoning；缺判定登记催办，同一 work 最多两次，
// 超过后按「继续」记账；带判定时不登记催办。
func TestCommitStepParkedReminders(t *testing.T) {
	const work = "w-parked"
	st, task, conv, _ := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	park := func(seq int64, judgement *StepJudgementInput) (StepCommitReceipt, string) {
		t.Helper()
		res, err := st.DB().Exec(
			`INSERT INTO messages(conversation_id, role, content, kind, meta, seq, task_id, work_id, visibility, created_at)
			 VALUES(?, 'user', ?, 'user', '', ?, ?, ?, 'work', ?)`,
			conv, fmt.Sprintf("触发%d", seq), seq, task, work, time.Now().Format(time.RFC3339Nano))
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		it := fmt.Sprintf("%d", id)
		claim, err := st.ClaimTrigger(ctx, work, "user", it, 3*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		in := stepCommitInput(work, it, claim.ClaimID, conv, task, now)
		in.OutcomeKind = "parked"
		in.Text = fmt.Sprintf("停车%d", seq)
		in.Reason = "等工具结果"
		in.Judgement = judgement
		out, err := st.CommitStepAtomic(ctx, in)
		if err != nil {
			t.Fatalf("parked 提交失败: %v", err)
		}
		state, _, err := st.GetTriggerState(ctx, work, "user", it)
		if err != nil || state != TriggerStateCompleted {
			t.Fatalf("parked 后触发应 completed: %q err=%v", state, err)
		}
		return out, it
	}

	countReminders := func() int {
		t.Helper()
		var n int
		if err := st.DB().QueryRow(`SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='reminder'`, work).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 前两次缺判定：各登记一条催办（pending，item 指向 parked 的 reasoning 消息）。
	out1, _ := park(10, nil)
	if out1.ReminderItem == "" || countReminders() != 1 {
		t.Fatalf("第一次 parked 应登记催办: %+v n=%d", out1, countReminders())
	}
	var state string
	if err := st.DB().QueryRow(`SELECT state FROM trigger_states WHERE work=? AND trigger_kind='reminder' AND trigger_item=?`, work, out1.ReminderItem).Scan(&state); err != nil || state != TriggerStatePending {
		t.Fatalf("催办触发应 pending: %q err=%v", state, err)
	}
	out2, _ := park(11, nil)
	if out2.ReminderItem == "" || countReminders() != 2 {
		t.Fatalf("第二次 parked 应再登记催办: %+v n=%d", out2, countReminders())
	}
	// 第三次缺判定：不再登记，按「继续」在 reasoning meta 里记账。
	out3, it3 := park(12, nil)
	if out3.ReminderItem != "" || countReminders() != 2 {
		t.Fatalf("第三次不应再催办: %+v n=%d", out3, countReminders())
	}
	var meta string
	if err := st.DB().QueryRow(`SELECT meta FROM messages WHERE work_id=? AND kind='reasoning' AND content='停车12'`, work).Scan(&meta); err != nil {
		t.Fatalf("第三次 parked 的 reasoning 缺失（item=%s）: %v", it3, err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		t.Fatal(err)
	}
	j, ok := m["judgement"].(map[string]any)
	if !ok || j["status"] != "continue" {
		t.Fatalf("超过两次应按继续记账: %v", m)
	}
	// 带判定：不登记催办，判定落 meta。
	out4, _ := park(13, &StepJudgementInput{Status: "continue", Title: "继续干"})
	if out4.ReminderItem != "" || countReminders() != 2 {
		t.Fatalf("带判定不应催办: %+v n=%d", out4, countReminders())
	}
	if err := st.DB().QueryRow(`SELECT meta FROM messages WHERE work_id=? AND kind='reasoning' AND content='停车13'`, work).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(meta, `"status":"continue"`) || !strings.Contains(meta, "继续干") {
		t.Fatalf("判定应落 meta: %s", meta)
	}
}

// TestTriggerStatesMigrationAddsClaimColumns 老库（trigger_states 无 claim 列、已有数据）：
// Open 幂等补列，存量行原样可用，认领照常工作。
func TestTriggerStatesMigrationAddsClaimColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{schema, workSchema, a2aSchema} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	// 旧形状的 trigger_states（没有 claim_id / lease_until），带一行存量数据。
	if _, err := db.Exec(`
		CREATE TABLE trigger_states (
		  work TEXT NOT NULL, trigger_kind TEXT NOT NULL, trigger_item TEXT NOT NULL,
		  state TEXT NOT NULL, snapshot_id TEXT, completed_at TEXT,
		  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
		  PRIMARY KEY (work, trigger_kind, trigger_item)
		);
		INSERT INTO trigger_states VALUES('w-old','user','1','completed',NULL,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("老库应幂等迁移: %v", err)
	}
	defer func() { _ = st.Close() }()
	have := columnNames(t, st.db, "trigger_states")
	if !have["claim_id"] || !have["lease_until"] {
		t.Fatalf("迁移后缺列: %v", have)
	}
	state, _, err := st.GetTriggerState(context.Background(), "w-old", "user", "1")
	if err != nil || state != TriggerStateCompleted {
		t.Fatalf("存量行应原样可用: %q err=%v", state, err)
	}
	claim, lease, err := st.TriggerLease(context.Background(), "w-old", "user", "1")
	if err != nil || claim != "" || lease != "" {
		t.Fatalf("存量行围栏应为空: %q %q err=%v", claim, lease, err)
	}
	// completed 的存量触发：只补 ACK。
	ack, err := st.ClaimTrigger(context.Background(), "w-old", "user", "1", time.Minute, time.Now())
	if err != nil || !ack.CompletedAck {
		t.Fatalf("存量 completed 应只回 ACK: %+v err=%v", ack, err)
	}
}
