package tests

// 跨会话读写的入口能力检查（第四步 D3-1b，session 侧，真 WS + 真令牌）。
//
// 证的是入口那条路（骨架验签 → Caller().Claims → 会话授权），不是包内构造 caller 的捷径：
//   - 主人令牌（session.read / session.write，签发者 = 名册里的服务）可读写别人的会话；
//   - 不带令牌 / guest 令牌（caps 为空）的调用方跨会话被拒，且零副作用；
//   - 对自身入口会话与自身 work 的访问不受影响（不带令牌照旧可用）；
//   - 只有 session.read 的令牌不能改会话（读 / 写分开）。
//
// 签发者口径（第四步 E1 加固）：跨会话没有「该 work 的入口」可对照，但令牌的签发者
// 必须在名册上声明了 portal 标签——只有门户 / qq 这类入口可以替自己的主体签；
// 普通服务自签的令牌（即便 caps 齐全）不构成跨会话能力。骨架验签仍照旧（名册公钥）。

import (
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	sessionpayloads "github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/spv2"
)

// testCapToken 用 iss 的测试身份密钥签一枚能力令牌（10 分钟）。
func testCapToken(t *testing.T, iss, role string, caps []string) string {
	t.Helper()
	token, err := protocol.SignCapability(testSeed(iss), protocol.CapabilityClaims{
		V: 1, Iss: iss, Sub: "owner:" + iss, Role: role,
		Caps: caps, Exp: time.Now().Add(10 * time.Minute).Unix(), Jti: spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("签发 %q 的能力令牌失败: %v", iss, err)
	}
	return token
}

// countTable 数一张表的行数（零副作用断言）。
func countTable(t *testing.T, s *testStack, table string) int {
	t.Helper()
	var n int
	if err := s.st.DB().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("数 %s 行数: %v", table, err)
	}
	return n
}

func TestCrossSessionCapabilityOverWS(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL()) // 身份 reasoner

	// 非门户服务（files）：名册里有公钥、名片没有 portal 标签。它自签的令牌即便带了
	// session.read / session.write，也不是入口签发的，跨会话一律拒（E1 加固）。
	// 早点登记，给名册广播留出时间（后面的预备 work_open / store 就是等待窗口）。
	sc.enrollIdentityCaps("files", testPubkey("files"))
	plainRead := testCapToken(t, "files", protocol.RoleOwner, []string{protocol.CapSessionRead})
	plainWrite := testCapToken(t, "files", protocol.RoleOwner, []string{protocol.CapSessionWrite})
	// 名册里确实有 files 的公钥、且名片没有 portal 标签：下面的拒绝才是「签发者不是门户」，
	// 而不是坏令牌 / 名册缺公钥（否则判别力被掏空）。
	if card := waitRosterCapability(t, srv, "files", false); card.Pubkey != testPubkey("files") {
		t.Fatalf("名册里 files 的公钥不对: %+v", card)
	}

	// 造一个 qq 入口的会话 + 一条记录（reasoner 替 qq 登记 work 并写一条用户消息）。
	rp := caller.callAsWork(t, srv.WsURL(), "w-qq", "work_open", protocol.WorkOpenPayload{
		Work: "w-qq", ConversationID: "qq:group:1", TaskName: "qq 群", Boss: "qq",
	})
	if !rp.OK {
		t.Fatalf("预备 work_open 失败: %s", rp.Error)
	}
	var opened protocol.WorkOpenResult
	if err := protocol.DecodeRaw(rp.Data, &opened); err != nil {
		t.Fatal(err)
	}
	rp = caller.callAsWork(t, srv.WsURL(), "w-qq", "store", protocol.StorePayload{
		ConversationID: "qq:group:1", Work: "w-qq", TaskID: opened.TaskID, Boss: "qq",
		Role: "user", Content: "群友的记录", ClientItemID: "reasoner:qq-1",
	})
	if !rp.OK {
		t.Fatalf("预备 store 失败: %s", rp.Error)
	}

	frontend := spv2.ServiceRef("frontend") // 既不是该会话的入口，也不是其中任何 work 的成员
	msgsBefore := countTable(t, srv, "messages")
	tasksBefore := countTable(t, srv, "tasks")
	convBefore, err := srv.st.ConversationByID("qq:group:1")
	if err != nil {
		t.Fatal(err)
	}
	readBody := sessionpayloads.HistoryPayload{ConversationID: "qq:group:1", AllTasks: true}
	renameBody := sessionpayloads.ConversationRenamePayload{ID: "qq:group:1", Title: "主人改的名"}

	// 不带令牌 / guest 令牌 / 非门户自签：读、列任务、改名一律 permission_denied，且零副作用。
	guest := testCapToken(t, "frontend", protocol.RoleGuest, nil)
	for _, tk := range []struct {
		name  string
		token string
	}{
		{"不带令牌", ""},
		{"guest 令牌", guest},
		{"非门户服务自签的 session.read", plainRead},
		{"非门户服务自签的 session.write", plainWrite},
	} {
		for _, tc := range []struct {
			action string
			input  any
		}{
			{"history", readBody},
			{"task_list", sessionpayloads.TaskListPayload{ConversationID: "qq:group:1"}},
			{"conversation_rename", renameBody},
		} {
			t.Run(tk.name+"/"+tc.action, func(t *testing.T) {
				if _, err := caller.send(t, srv.WsURL(), "trace-front", frontend, tk.token, tc.action, tc.input); !spv2.IsCode(err, spv2.CodePermissionDenied) {
					t.Fatalf("%s 的跨会话 %s 应回 permission_denied，实际: %v", tk.name, tc.action, err)
				}
			})
		}
		if n := countTable(t, srv, "messages"); n != msgsBefore {
			t.Fatalf("%s：被拒的跨会话访问不得写消息: %d → %d", tk.name, msgsBefore, n)
		}
		if n := countTable(t, srv, "tasks"); n != tasksBefore {
			t.Fatalf("%s：被拒的跨会话访问不得改任务: %d → %d", tk.name, tasksBefore, n)
		}
		if now, err := srv.st.ConversationByID("qq:group:1"); err != nil || now != convBefore {
			t.Fatalf("%s：被拒的跨会话访问不得改会话行: %+v err=%v", tk.name, now, err)
		}
		// 会话行也没有被「顺手建出来」：被拒的访问不产生第二份事实。
		if got := countTable(t, srv, "conversations"); got != 1 {
			t.Fatalf("%s：不该多出会话行，实际 %d", tk.name, got)
		}
	}

	// 判别力对照：同一枚令牌、同一个调用方，只把 files 的名片补上 portal 标签 → 跨会话读放行。
	// 证明前面的拒绝来自「签发者不是门户」，不是令牌无效 / 名册缺公钥。
	sc.enrollIdentityCaps("files", testPubkey("files"), protocol.CapPortal)
	waitRosterCapability(t, srv, "files", true)
	if _, err := caller.send(t, srv.WsURL(), "trace-front", frontend, plainRead, "history", readBody); err != nil {
		t.Fatalf("files 登记为门户后，它签发的 session.read 令牌应能跨会话读: %v", err)
	}

	// session.read：主人令牌读别人的会话（history / task_list / conversation_list）。
	readTok := testCapToken(t, "frontend", protocol.RoleOwner, []string{protocol.CapSessionRead})
	rp, err = caller.send(t, srv.WsURL(), "trace-front", frontend, readTok, "history", readBody)
	if err != nil {
		t.Fatalf("带 session.read 的跨会话 history 应放行: %v", err)
	}
	var hist sessionpayloads.HistoryResult
	if err := protocol.DecodeRaw(rp.Data, &hist); err != nil {
		t.Fatal(err)
	}
	if len(hist.Messages) != 1 || hist.Messages[0].Content != "群友的记录" {
		t.Fatalf("跨会话读应带回别人会话的记录: %+v", hist.Messages)
	}
	if _, err := caller.send(t, srv.WsURL(), "trace-front", frontend, readTok, "task_list",
		sessionpayloads.TaskListPayload{ConversationID: "qq:group:1"}); err != nil {
		t.Fatalf("带 session.read 的跨会话 task_list 应放行: %v", err)
	}
	rp, err = caller.send(t, srv.WsURL(), "trace-front", frontend, readTok, "conversation_list",
		sessionpayloads.ConversationListPayload{IncludeArchived: true})
	if err != nil {
		t.Fatalf("带 session.read 的 conversation_list 应放行: %v", err)
	}
	var list sessionpayloads.ConversationListResult
	if err := protocol.DecodeRaw(rp.Data, &list); err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, conv := range list.Conversations {
		listed = append(listed, conv.ID)
	}
	if !strings.Contains(strings.Join(listed, ","), "qq:group:1") {
		t.Fatalf("带 session.read 应列出别人的会话，实际 %v", listed)
	}

	// 只有 session.read 不能改会话（读 / 写分开）。
	if _, err := caller.send(t, srv.WsURL(), "trace-front", frontend, readTok, "conversation_rename",
		renameBody); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("只有 session.read 的改名应 permission_denied，实际: %v", err)
	}

	// session.write：主人令牌改别人的会话，真的生效。
	writeTok := testCapToken(t, "frontend", protocol.RoleOwner, []string{protocol.CapSessionWrite})
	if _, err := caller.send(t, srv.WsURL(), "trace-front", frontend, writeTok, "conversation_rename",
		renameBody); err != nil {
		t.Fatalf("带 session.write 的跨会话改名应放行: %v", err)
	}
	if now, err := srv.st.ConversationByID("qq:group:1"); err != nil || now.Title != "主人改的名" {
		t.Fatalf("跨会话改名未生效: %+v err=%v", now, err)
	}

	// 自身入口会话与自身 work 不受影响：qq 不带令牌照旧读写自己的会话，reasoner 照旧写自己的 work。
	qq := spv2.ServiceRef("qq")
	if _, err := caller.send(t, srv.WsURL(), "trace-qq", qq, "", "history", readBody); err != nil {
		t.Fatalf("入口身份读自己的会话被拒: %v", err)
	}
	if _, err := caller.send(t, srv.WsURL(), "trace-qq", qq, "", "conversation_rename",
		sessionpayloads.ConversationRenamePayload{ID: "qq:group:1", Title: "qq 自己的名字"}); err != nil {
		t.Fatalf("入口身份改自己的会话被拒: %v", err)
	}
	if rp := caller.callAsWork(t, srv.WsURL(), "w-qq", "store", protocol.StorePayload{
		ConversationID: "qq:group:1", Work: "w-qq", TaskID: opened.TaskID, Boss: "qq",
		Role: "assistant", Content: "自己的答复", ClientItemID: "reasoner:qq-2",
	}); !rp.OK {
		t.Fatalf("work 的 agent 写自己的 work 被拒: %s", rp.Error)
	}
}
