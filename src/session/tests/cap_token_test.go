package tests

// 能力令牌随任务落账、并由回执带回（第四步 D3-2，session 侧，真 WS + 真令牌）。
//
// 走的是入口那条路（骨架验签 → Caller().Token → 账本 → 回执），不是包内构造 caller 的捷径：
// 同一枚令牌在 work_open / 用户消息入账时落进 works.cap_token，work_get 与 step_open 的
// 回执再把它原样带回给需要转发的调用方（reasoner）。逐字节比较，任何改写都会被下游验签拒掉。
//
// 令牌的签发者与调用方连接身份相同（frontend）：dialAs 先把它登记进名册才连得上，
// 所以令牌的签发者在到帧那一刻必然已在被测服务的名册里（不会因为名册广播的时序而抖动）。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func TestCapTokenFollowsWorkOverWire(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())

	frontend := spv2.ServiceRef("frontend")
	// 两枚不同能力的令牌：一枚随 work_open 落账，另一枚随用户消息刷新。
	openTok := testCapToken(t, frontend.ID, protocol.RoleOwner, []string{protocol.CapSessionWrite})
	userTok := testCapToken(t, frontend.ID, protocol.RoleOwner, []string{protocol.CapShell})

	const workID = "w-cap-wire"
	const convID = "conv-cap-wire"

	// work_get 回执里的 cap：这是「账本里现在存着哪枚令牌」的唯一观察点。
	capOf := func() string {
		t.Helper()
		rp := caller.callAsWithCap(t, srv.WsURL(), workID, frontend, "", "work_get",
			map[string]any{"work": workID})
		if !rp.OK {
			t.Fatalf("work_get 失败: %s", rp.Error)
		}
		var got struct {
			Work spv2.Work `msgpack:"work"`
			Cap  string    `msgpack:"cap"`
		}
		if err := protocol.DecodeRaw(rp.Data, &got); err != nil {
			t.Fatal(err)
		}
		if got.Work.ID != workID {
			t.Fatalf("work_get 回执的 work 不对: %+v", got.Work)
		}
		return got.Cap
	}

	// 1. work_open 带令牌 → 原样落账。
	rp := caller.callAsWithCap(t, srv.WsURL(), workID, frontend, openTok, "work_open", protocol.WorkOpenPayload{
		Work: workID, ConversationID: convID, TaskName: "令牌随帧", Boss: frontend.ID,
	})
	if !rp.OK {
		t.Fatalf("work_open 失败: %s", rp.Error)
	}
	if got := capOf(); got != openTok {
		t.Fatalf("work_open 的令牌没有原样落账: %q，期望 %q", got, openTok)
	}

	// 2. 用户消息带新令牌 → work 的令牌刷新到新值。
	storeUser := func(content, key, token string, wake bool) protocol.StoreResult {
		t.Helper()
		rp := caller.callAsWithCap(t, srv.WsURL(), workID, frontend, token, "store", protocol.StorePayload{
			ConversationID: convID, Work: workID, Boss: frontend.ID,
			Role: "user", Kind: "user", Content: content, ClientItemID: key, Wake: wake,
		})
		if !rp.OK {
			t.Fatalf("store(%s) 失败: %s", content, rp.Error)
		}
		var res protocol.StoreResult
		if err := protocol.DecodeRaw(rp.Data, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := storeUser("帮我跑一下", "frontend:cap-1", userTok, true)
	if first.ItemID == "" || first.Deduped {
		t.Fatalf("首次用户消息应新入账: %+v", first)
	}
	if got := capOf(); got != userTok {
		t.Fatalf("用户消息应刷新 work 的令牌: %q，期望 %q", got, userTok)
	}

	// 3. 不带令牌的用户消息（agent 代写的输入 / 内部链路）不覆盖已有值。
	storeUser("第二条", "frontend:cap-2", "", false)
	if got := capOf(); got != userTok {
		t.Fatalf("无令牌的用户消息不得覆盖已有令牌: %q", got)
	}

	// 4. step_open 的回执带上同一枚令牌（agent 据此在后续步骤里转发给工具 / 会话）。
	rp = caller.callAsWithCap(t, srv.WsURL(), workID, frontend, "", "step_open", protocol.StepOpenRequest{
		Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: first.ItemID},
	})
	if !rp.OK {
		t.Fatalf("step_open 失败: %s", rp.Error)
	}
	var open protocol.StepOpenResponse
	if err := protocol.DecodeRaw(rp.Data, &open); err != nil {
		t.Fatal(err)
	}
	if !open.Claimed {
		t.Fatalf("step_open 应认领成功: %+v", open)
	}
	if open.Cap != userTok {
		t.Fatalf("step_open 回执的 cap = %q，期望账本里的 %q", open.Cap, userTok)
	}
}
