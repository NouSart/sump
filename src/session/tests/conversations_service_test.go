package tests

import (
	"errors"
	"testing"

	"github.com/NouSart/sump/protocol"
	sessionpayloads "github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// TestConversationActions 验证会话表在服务层的接线（不只是 store 的算术）：
//   - 落消息之后会话自动出现（谁都不用显式建）；
//   - 入口取 boss（记录是 reasoner 代写的，"从哪扇门进来"由它替谁办事决定）；
//   - conversation_list / conversation_rename 两个动作通，且改名对不存在的会话报错。
func TestConversationActions(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())

	// 空库先列一次：要的是空列表而不是错误（门户冷启动就是这么调的）。
	var empty sessionpayloads.ConversationListResult
	rp := caller.call(t, srv.WsURL(), "conversation_list", sessionpayloads.ConversationListPayload{})
	if !rp.OK {
		t.Fatalf("空库 conversation_list 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &empty); err != nil {
		t.Fatal(err)
	}
	if len(empty.Conversations) != 0 {
		t.Fatalf("空库不该有会话: %+v", empty.Conversations)
	}

	opened := caller.openWork(t, srv.WsURL(), "trace-test", "conv-a", "从门户进来的第一句")
	rp = caller.call(t, srv.WsURL(), "store", protocol.StorePayload{
		ConversationID: "conv-a", Work: "trace-test", TaskID: opened.TaskID,
		ClientItemID: "reasoner:conv-a", Boss: "frontend", Role: "user", Content: "从门户进来的第一句",
	})
	if !rp.OK {
		t.Fatalf("store 失败: %s", rp.Error)
	}

	// 入口隔离后普通身份只列本入口的会话：conv-a 归属 frontend，这里以 owner 身份看全部
	// （断言不放宽：仍要求恰好一条且 entry=frontend；入口过滤本身由新鉴权测试钉住）。
	var list sessionpayloads.ConversationListResult
	rp = caller.callAsRef(t, srv.WsURL(), "trace-list", spv2.HumanRef("owner"), "conversation_list", sessionpayloads.ConversationListPayload{})
	if !rp.OK {
		t.Fatalf("conversation_list 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Conversations) != 1 {
		t.Fatalf("落一条消息后应有一个会话: %+v", list.Conversations)
	}
	if got := list.Conversations[0]; got.ID != "conv-a" || got.Entry != "frontend" || got.Status != "active" {
		t.Fatalf("会话内容不符: %+v", got)
	}

	var renamed sessionpayloads.ConversationResult
	rp = caller.call(t, srv.WsURL(), "conversation_rename", sessionpayloads.ConversationRenamePayload{ID: "conv-a", Title: "  门户调样式  "})
	if !rp.OK {
		t.Fatalf("conversation_rename 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &renamed); err != nil {
		t.Fatal(err)
	}
	if renamed.Conversation.Title != "门户调样式" {
		t.Fatalf("标题应去掉首尾空白: %q", renamed.Conversation.Title)
	}

	// 不存在的会话：明确报错，不悄悄造一个（否则门户一个手滑就多出一条空会话）。
	rp = caller.call(t, srv.WsURL(), "conversation_rename", sessionpayloads.ConversationRenamePayload{ID: "nope", Title: "x"})
	if rp.OK {
		t.Fatal("给不存在的会话改名应失败")
	}
}

// TestPortalDefaultConversationOnFreshStore：门户命名空间统一之后，全新的空库上
// 门户（from=frontend）打开自己的默认会话必须成功——默认会话号前缀写错成 web 时，
// 这一步会被入口隔离拒绝，导致全新安装的门户连自己的默认会话都开不出来。
// 同时钉住旧命名空间不再被门户冒用（拒绝且零写入）。
func TestPortalDefaultConversationOnFreshStore(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12) // 新库：store.Open(t.TempDir()/memory.db)
	caller := startStubCaller(t, sc.URL())

	rp := caller.callAsRef(t, srv.WsURL(), "trace-portal-open", spv2.ServiceRef("frontend"), "conversation_open",
		protocol.ConversationOpenPayload{ID: "frontend:private:owner", Title: "门户默认会话"})
	if !rp.OK {
		t.Fatalf("全新空库上以 frontend 身份开门户默认会话失败: %s", rp.Error)
	}
	var opened sessionpayloads.ConversationResult
	if err := protocol.DecodeRaw(rp.Data, &opened); err != nil {
		t.Fatal(err)
	}
	if opened.Conversation.ID != "frontend:private:owner" || opened.Conversation.Entry != "frontend" {
		t.Fatalf("门户默认会话不符: %+v", opened.Conversation)
	}

	// 旧默认会话号属于 web 命名空间，不是门户的：拒绝，而且不建行。
	rp = caller.callAsRef(t, srv.WsURL(), "trace-portal-legacy", spv2.ServiceRef("frontend"), "conversation_open",
		protocol.ConversationOpenPayload{ID: "web:private:owner"})
	if rp.OK {
		t.Fatal("frontend 不该能打开 web: 前缀的会话")
	}
	if _, err := srv.st.ConversationByID("web:private:owner"); !errors.Is(err, store.ErrConversationNotFound) {
		t.Fatalf("被拒的 conversation_open 不该建会话行（读到 %v）", err)
	}
}
