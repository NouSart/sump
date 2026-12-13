package session

// 能力令牌随任务落账（第四步 D3-2）的包内测试。
//
// 要证的三件事：
//   - work_open 与用户消息入账把帧头令牌原样写进 works.cap_token（无令牌不覆盖）；
//   - step_open 的回执把它带回给需要转发的 agent（无令牌时不出现）；
//   - session 自己作为中间方（向 agent 发 resume）**不**转发令牌：这些调用按连接身份授权。
//
// 令牌统一用「形状与真实令牌一致的原样字符串」（base64url(payload).base64url(sig)），
// 断言按逐字节相同比较：账本是转发链上的唯一凭据来源，任何改写都会让下游验签失败。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

const (
	// testCapTokenA / testCapTokenB 是两枚不同时刻签发的令牌原文。
	testCapTokenA = "eyJ2IjoxLCJpc3MiOiJmcm9udGVuZCJ9.c2lnLWE"
	testCapTokenB = "eyJ2IjoxLCJpc3MiOiJxIn0.c2lnLWI"
)

// callerWithCap 构造一个带帧头令牌的调用方（身份与归属按生产链路填：入口 / agent）。
func callerWithCap(work, id, token string) caller {
	return caller{work: work, from: spv2.AgentRef(id), id: id, token: token}
}

// openWorkWithCap 以带令牌的调用方登记 work（载荷带会话与任务名，work 会挂上任务）。
func openWorkWithCap(t *testing.T, s *Server, work, token string) protocol.WorkOpenResult {
	t.Helper()
	body, err := protocol.EncodePayload(protocol.WorkOpenPayload{
		Work: work, ConversationID: "conv-" + work, TaskName: "令牌落账", Boss: "stub-boss",
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.workOpen(context.Background(), body, callerWithCap(work, "reasoner", token))
	if err != nil {
		t.Fatalf("work_open(%q) 失败: %v", token, err)
	}
	res, ok := out.(protocol.WorkOpenResult)
	if !ok {
		t.Fatalf("work_open 应返回 protocol.WorkOpenResult，实际 %T", out)
	}
	return res
}

// storeWithCap 以带令牌的调用方入账一条消息（work 已由 work_open 登记，task 由 work 派生）。
func storeWithCap(t *testing.T, s *Server, work, role, kind, content, key, token string) protocol.StoreResult {
	t.Helper()
	p := protocol.StorePayload{
		ConversationID: "conv-" + work, Work: work, Role: role, Kind: kind,
		Content: content, ClientItemID: key, Boss: "stub-boss",
	}
	body, err := protocol.EncodePayload(p)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.store(body, callerWithCap(work, "reasoner", token))
	if err != nil {
		t.Fatalf("store(%s/%s) 失败: %v", kind, content, err)
	}
	res, ok := out.(protocol.StoreResult)
	if !ok {
		t.Fatalf("store 应返回 protocol.StoreResult，实际 %T", out)
	}
	return res
}

// capTokenOf 读账本里该 work 的令牌（测试只关心值，不关心错误路径）。
func capTokenOf(t *testing.T, s *Server, work string) string {
	t.Helper()
	token, err := s.cfg.Store.WorkCapToken(context.Background(), work)
	if err != nil {
		t.Fatalf("读 work %s 的令牌失败: %v", work, err)
	}
	return token
}

// TestWorkOpenStoresCapToken work_open 把帧头令牌原样落账；没有令牌的重复登记不覆盖，
// 带新令牌的重复登记刷新（入口重新登录后重开同一 work 是正常链路）。
func TestWorkOpenStoresCapToken(t *testing.T) {
	s, _ := newStoreV2TestServer(t)
	const workID = "w-cap-open"

	openWorkWithCap(t, s, workID, testCapTokenA)
	if got := capTokenOf(t, s, workID); got != testCapTokenA {
		t.Fatalf("work_open 的令牌没有原样落账: %q，期望 %q", got, testCapTokenA)
	}

	// 没有令牌的调用（内部登记 / 维护路径）不覆盖已有值。
	openWorkWithCap(t, s, workID, "")
	if got := capTokenOf(t, s, workID); got != testCapTokenA {
		t.Fatalf("无令牌的 work_open 不得覆盖已有令牌: %q", got)
	}

	// 带新令牌的重复登记刷新到新值。
	openWorkWithCap(t, s, workID, testCapTokenB)
	if got := capTokenOf(t, s, workID); got != testCapTokenB {
		t.Fatalf("新令牌应刷新 work 的令牌: %q，期望 %q", got, testCapTokenB)
	}
}

// TestStoreUserMessageRefreshesCapToken 用户消息入账刷新 work 的令牌：
// 带令牌 → 覆盖；不带令牌 → 保留；assistant 消息 → 不动；重放 → 不动。
func TestStoreUserMessageRefreshesCapToken(t *testing.T) {
	s, _ := newStoreV2TestServer(t)
	const workID = "w-cap-store"
	openWorkWithCap(t, s, workID, testCapTokenA)

	// 用户消息带新令牌：刷新。
	res := storeWithCap(t, s, workID, "user", "user", "帮我看看目录", "frontend:u1", testCapTokenB)
	if res.ItemID == "" || res.Deduped {
		t.Fatalf("首次用户消息应新入账: %+v", res)
	}
	if got := capTokenOf(t, s, workID); got != testCapTokenB {
		t.Fatalf("用户消息应刷新令牌: %q，期望 %q", got, testCapTokenB)
	}

	// 用户消息不带令牌（reasoner 代写的用户输入 / 内部链路）：不覆盖。
	storeWithCap(t, s, workID, "user", "user", "第二条", "frontend:u2", "")
	if got := capTokenOf(t, s, workID); got != testCapTokenB {
		t.Fatalf("无令牌的用户消息不得覆盖已有令牌: %q", got)
	}

	// assistant 消息即使带了令牌也不刷新：账本记的是「用户那一侧」的授权。
	storeWithCap(t, s, workID, "assistant", "assistant", "好的", "frontend:a1", testCapTokenA)
	if got := capTokenOf(t, s, workID); got != testCapTokenB {
		t.Fatalf("assistant 消息不得刷新令牌: %q", got)
	}

	// 同一用户消息的重放（同 client_item_id 同载荷）：没有新事实，不刷新。
	replay := storeWithCap(t, s, workID, "user", "user", "帮我看看目录", "frontend:u1", testCapTokenA)
	if !replay.Deduped {
		t.Fatalf("同键同载荷应判为重放: %+v", replay)
	}
	if got := capTokenOf(t, s, workID); got != testCapTokenB {
		t.Fatalf("重放不得刷新令牌: %q", got)
	}
}

// TestStepOpenReplyCarriesCapToken step_open 的回执带上账本里该 work 的令牌，
// 逐字节等于入账时的原文（reasoner 凭它继续转发，改写即验签失败）。
func TestStepOpenReplyCarriesCapToken(t *testing.T) {
	const workID = "w-step-cap"
	s, st, taskID := newContextBaseTestServer(t, workID)
	if err := st.SetWorkCapToken(context.Background(), workID, testCapTokenA); err != nil {
		t.Fatal(err)
	}
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	resp, err := callStepOpen(t, s, protocol.StepOpenRequest{
		Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item},
	})
	if err != nil {
		t.Fatalf("step_open 失败: %v", err)
	}
	if !resp.Claimed {
		t.Fatalf("应认领成功: %+v", resp)
	}
	if resp.Cap != testCapTokenA {
		t.Fatalf("step_open 回执的 cap = %q，期望账本里的 %q", resp.Cap, testCapTokenA)
	}
}

// TestStepOpenReplyWithoutCapToken 账本里没有令牌时，回执的 cap 为空（帧上不出现该键）。
func TestStepOpenReplyWithoutCapToken(t *testing.T) {
	const workID = "w-step-cap-empty"
	s, st, taskID := newContextBaseTestServer(t, workID)
	item := insertContextBaseMessage(t, st, workID, taskID, "user", "user", "触发", "", 1)
	resp, err := callStepOpen(t, s, protocol.StepOpenRequest{
		Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: item},
	})
	if err != nil {
		t.Fatalf("step_open 失败: %v", err)
	}
	if resp.Cap != "" {
		t.Fatalf("没有令牌的 work 不该带回 cap: %q", resp.Cap)
	}
}

// TestResumeToAgentDoesNotForwardCapToken session 自己作为中间方（向 agent 发 resume）不带令牌：
// 这次调用按连接身份授权，令牌不该扩散给不必要的对端——即使账本里已经存了一枚。
func TestResumeToAgentDoesNotForwardCapToken(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	seedReportWork(t, env.st, "w-cap-resume", "agent-r")

	// 入口投递一条带令牌的用户消息（wake:true → 入账后唤醒 agent）。
	body, err := protocol.EncodePayload(protocol.StorePayload{
		ConversationID: "conv-w-cap-resume", Work: "w-cap-resume", Role: "user", Kind: "user",
		Content: "帮我跑一下", ClientItemID: "frontend:cap-1", Wake: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.srv.store(body, caller{
		work: "w-cap-resume", from: spv2.ServiceRef("frontend"), id: "frontend", token: testCapTokenA,
	}); err != nil {
		t.Fatalf("带令牌的用户消息入账失败: %v", err)
	}

	// 令牌确实落了账……
	if got := capTokenOf(t, env.srv, "w-cap-resume"); got != testCapTokenA {
		t.Fatalf("用户消息的令牌没有落账: %q", got)
	}
	// ……但发给 agent 的 resume 帧头不带 cap。
	select {
	case got := <-env.resumeCaps:
		if got != "" {
			t.Fatalf("session 向 agent 发 resume 不得转发令牌，实际带了 %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("假 agent 未收到 resume 通知")
	}
}
