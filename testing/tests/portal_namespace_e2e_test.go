package tests

// 门户命名空间统一的真进程验证：真实 settings-center + session 进程、每次全新的空库。
//
// 背景：session 按「会话号前缀 == 调用方服务名」授权新会话。门户注册的服务名是 frontend，
// 默认会话号必须是 frontend:private:owner；旧 web:private:owner 会被入口隔离拒掉。
// 这条用例从空库起步，钉住「门户能开自己的默认会话」和「旧命名空间不再被门户冒用」。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// 严格模式（第四步 B）：中心与 session 用登记身份启动；测试客户端以前端口径的登记身份
// frontend 签名连接（strict 下帧的 from.id 必须等于连接身份），断言与剧本不变。
func TestPortalDefaultConversationFreshDBE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "frontend")
	h.Bootstrap(t)

	centerURL := startRealSettingsCenter(t, h)
	sessionURL := startSessionProc(t, h, centerURL) // t.TempDir()/memory.db：全新空库

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn := h.DialAs(t, "frontend", sessionURL)

	// callAs 用指定身份发一次原生调用；服务端错误 reply 原样返回。
	callAs := func(from spv2.Ref, id string) ([]byte, error) {
		t.Helper()
		call, err := spv2.NewCall("trace-portal-fresh", from, spv2.ServiceRef("session"), "conversation_open",
			protocol.ConversationOpenPayload{ID: id, Title: "门户默认会话"})
		if err != nil {
			t.Fatalf("构造 conversation_open 失败: %v", err)
		}
		resp, err := conn.Call(ctx, call)
		if err != nil {
			return nil, err
		}
		return resp.Body, nil
	}

	// 门户以自己注册的服务名打开默认会话：必须成功，entry 就是 frontend。
	body, err := callAs(spv2.ServiceRef("frontend"), "frontend:private:owner")
	if err != nil {
		t.Fatalf("全新空库上以 frontend 身份开门户默认会话失败: %v", err)
	}
	var opened conversationResultMiniLocal
	if err := protocol.DecodeRaw(body, &opened); err != nil {
		t.Fatalf("解析 conversation_open 回执失败: %v", err)
	}
	if opened.Conversation.ID != "frontend:private:owner" || opened.Conversation.Entry != "frontend" {
		t.Fatalf("门户默认会话不符: %+v", opened.Conversation)
	}

	// 旧默认会话号属于 web 命名空间：门户打开必须被拒。
	if _, err := callAs(spv2.ServiceRef("frontend"), "web:private:owner"); err == nil {
		t.Fatal("frontend 不该能打开 web: 前缀的会话")
	} else if !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("旧命名空间应以 permission_denied 拒绝，实际: %v", err)
	}

	// 零副作用：以建会话的入口身份看会话列表，只有刚建的那一条（被拒的 web: 没有建行）。
	// 第四步 B4 之后 owner 不再有「看全部会话」的旁路：这里用会话的 entry（frontend）列。
	listCall, err := spv2.NewCall("trace-portal-list", spv2.ServiceRef("frontend"), spv2.ServiceRef("session"),
		"conversation_list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := conn.Call(ctx, listCall)
	if err != nil {
		t.Fatalf("owner conversation_list 失败: %v", err)
	}
	var list struct {
		Conversations []conversationMiniFull `msgpack:"conversations"`
	}
	if err := resp.DecodeBody(&list); err != nil {
		t.Fatalf("解析 conversation_list 失败: %v", err)
	}
	if len(list.Conversations) != 1 || list.Conversations[0].ID != "frontend:private:owner" {
		t.Fatalf("被拒的 web: 会话不该建行，实际列表: %+v", list.Conversations)
	}
}
