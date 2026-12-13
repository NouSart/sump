package tests

// 内部面与 A2A 的归属鉴权（真 WS + 真名册 + 真 SQLite）：
//   - staged_* / work_sweep：匿名之外的普通调用方必须是名册里的已知服务；拒绝零副作用；
//   - settings_schema：非匿名服务身份（门面自检先于注册，不能要求名册命中）；
//   - message_ack / message_nack：跨 work / 非参与者拒绝，消息状态原样；
//   - history / conversation_rename：跨入口拒绝，库里的记录与标题原样。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	sessionpayloads "github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// waitRosterNonEmpty 等会话服务收到名册广播（stub 中心注册即广播，到达有毫秒级窗口）。
func waitRosterNonEmpty(t *testing.T, srv *testStack) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.Roster()) > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("会话服务的名册在超时前仍为空")
}

func expectDeniedRP(t *testing.T, rp callResult, label string) {
	t.Helper()
	if rp.OK || !strings.Contains(rp.Error, "permission_denied") {
		t.Fatalf("%s 应 permission_denied: ok=%v err=%q", label, rp.OK, rp.Error)
	}
}

// TestInternalSurfaceRosterGate 名册闸门：已知服务放行，陌生服务拒绝且整理池零副作用。
//
// 本用例**只能在 off 模式验证**：strict 下陌生身份在 hello 阶段就被拒（名册里没有它的
// 公钥），根本到不了 authorizeInternal 的名册闸门；要证明闸门本身有效，就必须让一条
// 自称 service 的未登记连接进到业务层。strict 下「合法身份但无归属 → 被拒」由
// authorizeTargetWork / authorizeCallOp 等归属判定覆盖（见 a2a / work 用例）。
func TestInternalSurfaceRosterGate(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12, withAuthMode("off"))
	caller := startStubCallerOff(t, sc.URL())
	waitRosterNonEmpty(t, srv)

	if _, err := srv.st.Stage("c-stage", "user", "值得整理的观察"); err != nil {
		t.Fatal(err)
	}
	// 名册里的 reasoner：staged_pending 放行。
	rp := caller.call(t, srv.WsURL(), "staged_pending", map[string]any{"limit": 10})
	if !rp.OK {
		t.Fatalf("名册内服务 staged_pending 失败: %s", rp.Error)
	}
	var pending sessionpayloads.StagedPendingResult
	if err := protocol.DecodeRaw(rp.Data, &pending); err != nil {
		t.Fatal(err)
	}
	if len(pending.Items) != 1 {
		t.Fatalf("应有一条待整理观察: %+v", pending.Items)
	}
	id := pending.Items[0].ID

	intruder := spv2.ServiceRef("intruder")
	for _, tc := range []struct {
		action string
		input  any
	}{
		{"staged_pending", map[string]any{"limit": 10}},
		{"staged_mark", map[string]any{"id": id, "status": "done"}},
		{"staged_retry", map[string]any{"id": id, "last_error": "越权"}},
		{"work_sweep", map[string]any{}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			rp := caller.callAsRef(t, srv.WsURL(), "trace-intrude", intruder, tc.action, tc.input)
			expectDeniedRP(t, rp, "陌生服务 "+tc.action)
		})
	}
	// 零副作用：整理池仍是 1 pending / 0 done。
	p, d, _, _, err := srv.st.StagingCounts()
	if err != nil {
		t.Fatal(err)
	}
	if p != 1 || d != 0 {
		t.Fatalf("越权拒绝后整理池必须原样: pending=%d done=%d", p, d)
	}

	// settings_schema：服务身份放行（门面自检先于注册）；agent 身份与匿名口径拒绝。
	if rp := caller.callAsRef(t, srv.WsURL(), "trace-schema", intruder, "settings_schema", map[string]any{}); !rp.OK {
		t.Fatalf("服务身份 settings_schema 应放行: %s", rp.Error)
	}
	rp = caller.callAsRef(t, srv.WsURL(), "trace-schema", spv2.AgentRef("mallory"), "settings_schema", map[string]any{})
	expectDeniedRP(t, rp, "agent 身份 settings_schema")

	// 名册内服务收尾：staged_mark 正常生效（证明闸门没有把正常链路一起挡掉）。
	if rp := caller.call(t, srv.WsURL(), "staged_mark", map[string]any{"id": id, "status": "done"}); !rp.OK {
		t.Fatalf("名册内服务 staged_mark 失败: %s", rp.Error)
	}
}

// TestMessageAckNackCrossWorkViaWS：非消息所属 work 的调用方 ack/nack 拒绝，状态原样。
func TestMessageAckNackCrossWorkViaWS(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())
	caller.openWork(t, srv.WsURL(), "trace-test", "conv-a2a-authz", "A2A 鉴权")

	rp := caller.call(t, srv.WsURL(), "message_post", map[string]any{
		"work": "trace-test", "to": map[string]any{"kind": "agent", "id": "reasoner"},
		"body": "鉴权样本",
	})
	if !rp.OK {
		t.Fatalf("message_post 失败: %s", rp.Error)
	}
	var posted struct {
		Message store.WorkMessage `msgpack:"message"`
	}
	if err := protocol.DecodeRaw(rp.Data, &posted); err != nil {
		t.Fatal(err)
	}
	if rp := caller.call(t, srv.WsURL(), "message_claim", map[string]any{"work": "trace-test"}); !rp.OK {
		t.Fatalf("message_claim 失败: %s", rp.Error)
	}

	// 陌生服务（不是该 work 的 agent/owner/entry）：ack/nack 都拒绝。
	for _, action := range []string{"message_ack", "message_nack"} {
		rp := caller.callAsRef(t, srv.WsURL(), "trace-test", spv2.ServiceRef("intruder"), action,
			map[string]any{"id": posted.Message.ID})
		expectDeniedRP(t, rp, "陌生服务 "+action)
	}
	// 本 work 的 agent 但帧头 work 不符：同样拒绝（R-011 口径）。
	rp = caller.callAsWork(t, srv.WsURL(), "trace-other", "message_ack", map[string]any{"id": posted.Message.ID})
	expectDeniedRP(t, rp, "帧头 work 不符的 ack")

	// 零副作用：消息仍是 claimed，attempts 不被越权消耗。
	got, err := srv.st.GetWorkMessage(context.Background(), posted.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.WorkMsgClaimed || got.Attempts != 1 {
		t.Fatalf("越权拒绝后消息必须原样: %+v", got)
	}
	// 本主 ack 正常生效。
	if rp := caller.call(t, srv.WsURL(), "message_ack", map[string]any{"id": posted.Message.ID}); !rp.OK {
		t.Fatalf("本主 ack 失败: %s", rp.Error)
	}
}

// TestConversationEntryIsolationViaWS：frontend 的会话 qq 读不了、改不了；本入口正常。
func TestConversationEntryIsolationViaWS(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())
	opened := caller.openWork(t, srv.WsURL(), "trace-test", "conv-iso", "入口隔离")
	rp := caller.callAsWork(t, srv.WsURL(), "trace-test", "store", protocol.StorePayload{
		ConversationID: "conv-iso", Work: "trace-test", TaskID: opened.TaskID,
		ClientItemID: "reasoner:iso-1", Boss: "frontend", Role: "user", Content: "frontend 的记录",
	})
	if !rp.OK {
		t.Fatalf("store 失败: %s", rp.Error)
	}

	qq := spv2.ServiceRef("qq")
	rp = caller.callAsRef(t, srv.WsURL(), "trace-qq", qq, "history",
		sessionpayloads.HistoryPayload{ConversationID: "conv-iso", AllTasks: true})
	expectDeniedRP(t, rp, "qq 读 frontend 的 history")
	rp = caller.callAsRef(t, srv.WsURL(), "trace-qq", qq, "conversation_rename",
		sessionpayloads.ConversationRenamePayload{ID: "conv-iso", Title: "qq 改的名"})
	expectDeniedRP(t, rp, "qq 改 frontend 的会话名")
	rp = caller.callAsRef(t, srv.WsURL(), "trace-qq", qq, "task_list",
		sessionpayloads.TaskListPayload{ConversationID: "conv-iso"})
	expectDeniedRP(t, rp, "qq 列 frontend 的任务")

	// 零副作用：标题与记录原样。
	conv, err := srv.st.ConversationByID("conv-iso")
	if err != nil {
		t.Fatal(err)
	}
	if conv.Title != "" || conv.Entry != "frontend" {
		t.Fatalf("越权拒绝后会话行必须原样: %+v", conv)
	}
	msgs, err := srv.st.History("conv-iso", 50, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Content != "frontend 的记录" {
		t.Fatalf("越权拒绝后记录必须原样: %+v", msgs)
	}

	// 本入口（frontend）读自己的会话：放行。
	rp = caller.callAsRef(t, srv.WsURL(), "trace-web", spv2.ServiceRef("frontend"), "history",
		sessionpayloads.HistoryPayload{ConversationID: "conv-iso", AllTasks: true})
	if !rp.OK {
		t.Fatalf("本入口 history 失败: %s", rp.Error)
	}
	var hist sessionpayloads.HistoryResult
	if err := protocol.DecodeRaw(rp.Data, &hist); err != nil {
		t.Fatal(err)
	}
	if len(hist.Messages) != 1 || hist.Messages[0].Content != "frontend 的记录" {
		t.Fatalf("本入口应读到自己的记录: %+v", hist.Messages)
	}
}
