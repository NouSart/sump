package store

// A2A 并入触发（M2 S1b）的 store 层测试：认领时原子领取并记录、可见性过滤沿用
// message_claim 规则、trigger_complete 的 ack、租约过期的回队与再次领取。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

// postA2A 入队一条 A2A 消息（to 指向收件人；message_post 要求 to 必填）。
func postA2A(t *testing.T, st *Store, work string, to spv2.Ref, body string) WorkMessage {
	t.Helper()
	m, err := st.PostWorkMessage(context.Background(), work, spv2.ServiceRef("peer"), to, "message", body)
	if err != nil {
		t.Fatalf("入队 A2A 消息失败: %v", err)
	}
	return m
}

func stepA2ACount(t *testing.T, st *Store, work, kind, item string) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM step_a2a WHERE work=? AND trigger_kind=? AND trigger_item=?`,
		work, kind, item).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestClaimA2AForStepRecordsClaim 认领时领取可领的消息并写领取记录；
// to 指向别人的消息领不到（可见性过滤与 message_claim 同一份规则）。
func TestClaimA2AForStepRecordsClaim(t *testing.T) {
	const work = "w-a2a-claim"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	m1 := postA2A(t, st, work, spv2.AgentRef("reasoner"), "给 agent 的第一条")
	m2 := postA2A(t, st, work, spv2.AgentRef("reasoner"), "给 agent 的第二条")
	postA2A(t, st, work, spv2.ServiceRef("other-agent"), "给别人的消息")

	got, err := st.ClaimA2AForStep(ctx, work, "user", item, "reasoner", 3*time.Minute, now)
	if err != nil {
		t.Fatalf("领取失败: %v", err)
	}
	if len(got) != 2 || got[0].ID != m1.ID || got[1].ID != m2.ID {
		t.Fatalf("应只领到指向 agent 的两条: %+v", got)
	}
	if got[0].Body != "给 agent 的第一条" || got[1].Body != "给 agent 的第二条" {
		t.Fatalf("领取应带正文（正文只存一份）: %+v", got)
	}
	if got[0].Seq == 0 || got[1].Seq == 0 {
		t.Fatalf("领取应带正文消息的会话内序号: %+v", got)
	}
	if n := stepA2ACount(t, st, work, "user", item); n != 2 {
		t.Fatalf("领取记录应 2 行: %d", n)
	}
	for _, m := range got {
		row, err := st.GetWorkMessage(ctx, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if row.State != WorkMsgClaimed || row.LeaseUntil == "" {
			t.Fatalf("领取后消息应 claimed 且带租约: %+v", row)
		}
	}
	// 给别人的消息仍 pending（不被本次认领动到），其收件人仍可领。
	other, err := st.ClaimWorkMessage(ctx, work, "service", "other-agent", time.Minute)
	if err != nil || other.Body != "给别人的消息" {
		t.Fatalf("给别人的消息应仍可被其收件人领取: %+v err=%v", other, err)
	}

	// 再领一次（同一触发、租约未过期）：没有可领的，返回空且不重复记录。
	again, err := st.ClaimA2AForStep(ctx, work, "user", item, "reasoner", 3*time.Minute, now)
	if err != nil || len(again) != 0 {
		t.Fatalf("租约内重复领取应为空: %+v err=%v", again, err)
	}
	if n := stepA2ACount(t, st, work, "user", item); n != 2 {
		t.Fatalf("重复领取不得新增记录: %d", n)
	}
}

// TestAckA2AForTrigger ack 把本次领取的消息置 delivered 并清记录；幂等。
func TestAckA2AForTrigger(t *testing.T) {
	const work = "w-a2a-ack"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	m := postA2A(t, st, work, spv2.AgentRef("reasoner"), "待 ack")
	if _, err := st.ClaimA2AForStep(ctx, work, "user", item, "reasoner", 3*time.Minute, now); err != nil {
		t.Fatal(err)
	}
	n, err := st.AckA2AForTrigger(ctx, work, "user", item)
	if err != nil || n != 1 {
		t.Fatalf("ack 应推进 1 条: n=%d err=%v", n, err)
	}
	row, err := st.GetWorkMessage(ctx, m.ID)
	if err != nil || row.State != WorkMsgDelivered || row.LeaseUntil != "" {
		t.Fatalf("ack 后应 delivered 且清租约: %+v err=%v", row, err)
	}
	if n := stepA2ACount(t, st, work, "user", item); n != 0 {
		t.Fatalf("ack 后领取记录应清空: %d", n)
	}
	// 幂等：再 ack 一次不报错、不推进任何消息。
	if n, err := st.AckA2AForTrigger(ctx, work, "user", item); err != nil || n != 0 {
		t.Fatalf("重复 ack 应幂等: n=%d err=%v", n, err)
	}
}

// TestReleaseA2AForTriggerRequeue 回队把租约已过期的 claimed 置回 pending、清租约与
// 记录；回队后可被再次领取（对账在单步租约过期时调用）。
func TestReleaseA2AForTriggerRequeue(t *testing.T) {
	const work = "w-a2a-release"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	m := postA2A(t, st, work, spv2.AgentRef("reasoner"), "待回队")
	if _, err := st.ClaimA2AForStep(ctx, work, "user", item, "reasoner", 3*time.Minute, now); err != nil {
		t.Fatal(err)
	}
	// 租约未过期时回队不动在途消息、记录保留（对账只在过期后调用；这里钉住不抢在途）。
	if n, err := st.ReleaseA2AForTrigger(ctx, work, "user", item, now.Add(time.Minute)); err != nil || n != 0 {
		t.Fatalf("租约未过期不得回队: n=%d err=%v", n, err)
	}
	if n := stepA2ACount(t, st, work, "user", item); n != 1 {
		t.Fatalf("未回队的领取记录应保留: %d", n)
	}
	n, err := st.ReleaseA2AForTrigger(ctx, work, "user", item, now.Add(4*time.Minute))
	if err != nil || n != 1 {
		t.Fatalf("过期后回队应推进 1 条: n=%d err=%v", n, err)
	}
	row, err := st.GetWorkMessage(ctx, m.ID)
	if err != nil || row.State != WorkMsgPending || row.LeaseUntil != "" {
		t.Fatalf("回队后应 pending 且清租约: %+v err=%v", row, err)
	}
	if row.Attempts != 1 {
		t.Fatalf("回队不得回退 attempts（领取已消耗一次投递尝试）: %+v", row)
	}
	if n := stepA2ACount(t, st, work, "user", item); n != 0 {
		t.Fatalf("回队后领取记录应清空: %d", n)
	}
	// 回队后可再次领取（同一触发的重新认领口径）。
	got, err := st.ClaimA2AForStep(ctx, work, "user", item, "reasoner", 3*time.Minute, now.Add(5*time.Minute))
	if err != nil || len(got) != 1 || got[0].ID != m.ID {
		t.Fatalf("回队后应可再次领取: %+v err=%v", got, err)
	}
	if n := stepA2ACount(t, st, work, "user", item); n != 1 {
		t.Fatalf("再次领取应重新记录: %d", n)
	}
	// 幂等：没有领取记录时回队返回 0。
	if _, err := st.AckA2AForTrigger(ctx, work, "user", item); err != nil {
		t.Fatal(err)
	}
	if n, err := st.ReleaseA2AForTrigger(ctx, work, "user", item, now.Add(10*time.Minute)); err != nil || n != 0 {
		t.Fatalf("无记录时回队应幂等: n=%d err=%v", n, err)
	}
}

// TestReleaseA2AOnlyOwnClaim 回队只动租约已过期的 claimed：已被别的触发在过期后
// 重新领取（新租约未到期）的消息不被旧触发抢走；delivered 终态也不被改写。
func TestReleaseA2AOnlyOwnClaim(t *testing.T) {
	const work = "w-a2a-own"
	st, _, _, item := newStepStore(t, work)
	ctx := context.Background()
	now := time.Now()

	m := postA2A(t, st, work, spv2.AgentRef("reasoner"), "被两个触发先后领取")
	if _, err := st.ClaimA2AForStep(ctx, work, "user", item, "reasoner", time.Minute, now); err != nil {
		t.Fatal(err)
	}
	// 租约过期后，另一个触发领走同一条消息（attempts+1，新租约）。
	other, err := st.ClaimA2AForStep(ctx, work, "retry", item, "reasoner", 3*time.Minute, now.Add(2*time.Minute))
	if err != nil || len(other) != 1 || other[0].ID != m.ID {
		t.Fatalf("过期后另一触发应能重领: %+v err=%v", other, err)
	}
	// 旧触发的回队不得抢新触发的在途消息（新租约未过期）。
	if n, err := st.ReleaseA2AForTrigger(ctx, work, "user", item, now.Add(3*time.Minute)); err != nil || n != 0 {
		t.Fatalf("不得抢别的触发刚领走的在途消息: n=%d err=%v", n, err)
	}
	row, err := st.GetWorkMessage(ctx, m.ID)
	if err != nil || row.State != WorkMsgClaimed {
		t.Fatalf("新触发的在途消息不得被旧触发回队: %+v err=%v", row, err)
	}
	// 新触发 ack 后，旧触发的回队也不得改 delivered 终态。
	if _, err := st.AckA2AForTrigger(ctx, work, "retry", item); err != nil {
		t.Fatal(err)
	}
	n, err := st.ReleaseA2AForTrigger(ctx, work, "user", item, now.Add(10*time.Minute))
	if err != nil || n != 0 {
		t.Fatalf("已 delivered 的消息不得被旧触发回队: n=%d err=%v", n, err)
	}
	row, err = st.GetWorkMessage(ctx, m.ID)
	if err != nil || row.State != WorkMsgDelivered {
		t.Fatalf("delivered 状态不得被回队改写: %+v err=%v", row, err)
	}
}
