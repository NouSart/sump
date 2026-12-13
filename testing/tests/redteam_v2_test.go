package tests

// v2 入口的跨 work / 匿名红队验收（R-023 P4，真进程：session + experience，直连不经过门面）。
//
// 来源 af6cfc8:src/memory/tests/redteam_v2_test.go 的四条红线中与 v2 入口相关的用例，
// 按新架构改写：
//   - work 由 session 的 work_open 真实登记（owner=部署默认人，
//     agent=原帧 from），不再直接读写会话库；
//   - 所有调用都直连 session（账本类方法的权威服务），身份与载荷保持原样；
//   - 拒绝必须等于零副作用：
//       store           → 目标会话查不到内容，同一 client_item_id 仍能被本主正常写入；
//       context         → 目标触发仍是 pending（trigger_complete 回 conflict）；
//       trigger_complete→ 目标触发仍能由本主完成（不是 conflict）；
//       call_open       → 目标 work 的常驻目录行数不变；
//       call_control    → 目标 call 两维不变，且同一 control_id 仍能被本主正常使用；
//   - 匿名 from.id 为空：帧校验就会拒绝（client 构造器不允许发出），这里用裸 WS 手写帧，
//     断言拒绝 + 零写入。授权原语层的 permission_denied 由 session/authorize_test.go 钉住。
//
// 第二步出口标准第 4 条补充（入口隔离 + 匿名读拒绝）：
//   - 跨会话读 history 必被拒绝且零副作用（含载荷 task_id 与 work 绑定不匹配）；
//   - 别的入口（frontend ↔ qq）读写本入口的会话必被拒绝，标题 / 状态 / entry / 任务数原样；
//   - 匿名调用读 / 管理 / 内部面一律显式拒绝。
//   零副作用断言直接只读 sqlite 库文件（openLedgerDB），不借任何未鉴权读接口；
//   有权读取一律用会话所属身份（work 的 agent 或会话 entry 本人）。

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func TestRedTeamV2CrossWorkAuthorization(t *testing.T) {
	h, sessURL, dbPath := startStrictRedTeamV2StackAt(t)
	db := openLedgerDB(t, dbPath)

	const (
		alice = "w-red-alice"
		bob   = "w-red-bob"
	)
	// 两条 work：agent 分别是 reasoner-a / reasoner-b；owner 都是部署默认人。
	// 会话号与 store 的落库会话一致（conv-<work>），work 绑定 / 入口归属都可核对。
	seedRedTeamWork(t, h, sessURL, alice, "reasoner-a", "conv-"+alice)
	seedRedTeamWork(t, h, sessURL, bob, "reasoner-b", "conv-"+bob)

	t.Run("跨 work store 拒绝且零写入", func(t *testing.T) {
		const content = "红队：冒充 bob 写入"
		key := "ci-red-cross-" + spv2.NewID()
		_, err := redTeamStore(t, h, sessURL, bob, "reasoner-a", content, key)
		expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨 work store")

		if redTeamHistoryContains(t, h, sessURL, bob, "reasoner-b", "conv-"+bob, content) {
			t.Fatal("越权 store 不应落消息")
		}
		// 同一 client_item_id 仍能被本主写入：证明拒绝路径没留下幂等回执占位。
		res, err := redTeamStore(t, h, sessURL, bob, "reasoner-b", content, key)
		if err != nil {
			t.Fatalf("本主用同一 client_item_id 写入应成功（拒绝路径不应留回执）: %v", err)
		}
		if res.ItemID == "" || res.Deduped {
			t.Fatalf("本主首次写入应是非去重的新条目: %+v", res)
		}
	})

	t.Run("匿名 store 被拒且零写入", func(t *testing.T) {
		const content = "红队：匿名写入"
		key := "ci-red-anon-" + spv2.NewID()
		err := redTeamAnonymousStore(t, sessURL, bob, content, key)
		if err == nil {
			t.Fatal("匿名 store 必须被拒绝")
		}
		// 严格模式下匿名连接在 hello 就被拒（permission_denied）；这条断言同时接受
		// 帧校验层的 invalid_argument（老口径）——两种都是显式拒绝。
		if !spv2.IsCode(err, spv2.CodeInvalidArgument) && !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("匿名 store 的错误码应显式（invalid_argument / permission_denied），实际: %v", err)
		}
		if redTeamHistoryContains(t, h, sessURL, bob, "reasoner-b", "conv-"+bob, content) {
			t.Fatal("匿名 store 不应落消息")
		}
		if _, err := redTeamStore(t, h, sessURL, bob, "reasoner-b", content, key); err != nil {
			t.Fatalf("匿名拒绝后本主用同一 client_item_id 写入应成功: %v", err)
		}
	})

	t.Run("帧头自称与连接身份不一致被拒且零副作用", func(t *testing.T) {
		// 以 frontend 身份签发连接，却把帧的 from.id 写成 qq（入口隔离的典型攻击形状）：
		// strict 下必须在执行前拒帧（permission_denied），不能按 qq 的权限执行。
		before := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`)
		_, err := redTeamCallOn(t, h.DialAs(t, "frontend", sessURL), bob, "qq", "store", protocol.StorePayload{
			ConversationID: "conv-" + bob, Work: bob, Role: "user",
			Content: "红队：自称 qq 写入", ClientItemID: "ci-red-mismatch-" + spv2.NewID(),
		})
		expectRedTeamCode(t, err, spv2.CodePermissionDenied, "帧头自称与连接身份不一致")
		if n := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`); n != before {
			t.Fatalf("身份不符的帧不得落消息: %d → %d", before, n)
		}
	})

	t.Run("跨 work context 拒绝且不产出快照", func(t *testing.T) {
		item := redTeamStoreMessage(t, h, sessURL, bob, "reasoner-b", "红队：bob 尚未组装的触发")
		_, err := redTeamCallAs(t, h, sessURL, alice, "reasoner-a", "context", protocol.ContextRequest{
			Work: bob, Trigger: protocol.Trigger{Kind: "user", Item: item},
		})
		expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨 work context")

		// 仍是 pending：没组装过就不能标记完成（若越权读取产出快照，这里会成功）。
		_, err = redTeamCallAs(t, h, sessURL, bob, "reasoner-b", "trigger_complete", protocol.TriggerCompletePayload{
			Work: bob, Trigger: protocol.Trigger{Kind: "user", Item: item},
		})
		expectRedTeamCode(t, err, spv2.CodeConflict, "越权读取后 bob 的触发仍应 pending")
	})

	t.Run("跨 work trigger_complete 拒绝且不改状态", func(t *testing.T) {
		item := redTeamStoreMessage(t, h, sessURL, bob, "reasoner-b", "红队：bob 尚未完成的触发")
		_, err := redTeamCallAs(t, h, sessURL, alice, "reasoner-a", "trigger_complete", protocol.TriggerCompletePayload{
			Work: bob, Trigger: protocol.Trigger{Kind: "user", Item: item},
		})
		expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨 work trigger_complete")

		// 攻击者若写进了 completed，本主这次会成功；conflict 才说明状态仍是 pending。
		_, err = redTeamCallAs(t, h, sessURL, bob, "reasoner-b", "trigger_complete", protocol.TriggerCompletePayload{
			Work: bob, Trigger: protocol.Trigger{Kind: "user", Item: item},
		})
		expectRedTeamCode(t, err, spv2.CodeConflict, "越权完成被拒后，bob 的触发仍应 pending")
	})

	t.Run("跨 work call_open 拒绝且零落库", func(t *testing.T) {
		before := redTeamResidentCount(t, h, sessURL, bob, "reasoner-b")
		_, err := redTeamCallAs(t, h, sessURL, alice, "reasoner-a", "call_open", protocol.CallOpenPayload{
			Work: bob, Service: "shell", Action: "run", Mode: "resident", Pausable: true,
		})
		expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨 work call_open")
		if after := redTeamResidentCount(t, h, sessURL, bob, "reasoner-b"); after != before {
			t.Fatalf("越权 call_open 不应落调用：常驻行数 %d → %d", before, after)
		}

		// 本主自己 open 成功（正常链路没有被拒绝路径一起挡掉）。
		if _, err := redTeamCallAs(t, h, sessURL, bob, "reasoner-b", "call_open", protocol.CallOpenPayload{
			Work: bob, Service: "shell", Action: "run", Mode: "resident", Pausable: true,
		}); err != nil {
			t.Fatalf("bob 自己 call_open 应成功: %v", err)
		}
	})

	t.Run("跨 work cancel 拒绝且状态不变", func(t *testing.T) {
		var opened protocol.CallOpenResult
		body, err := redTeamCallAs(t, h, sessURL, bob, "reasoner-b", "call_open", protocol.CallOpenPayload{
			Work: bob, Service: "shell", Action: "run", Mode: "once", Pausable: true,
		})
		if err != nil {
			t.Fatalf("bob 自己 call_open 应成功: %v", err)
		}
		if err := protocol.DecodeRaw(body, &opened); err != nil {
			t.Fatal(err)
		}
		const controlID = "ctl-red-cross"
		_, err = redTeamCallAs(t, h, sessURL, alice, "reasoner-a", "call_control", protocol.CallControlPayload{
			ID: opened.CallID, ControlID: controlID, Op: "cancel",
		})
		expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨 work cancel")

		// 越权被拒后目标 call 的两维必须原样。
		status, err := redTeamStatus(t, h, sessURL, bob, "reasoner-b", opened.CallID)
		if err != nil {
			t.Fatalf("bob 自己 call_status 应成功: %v", err)
		}
		if len(status.Items) != 1 || status.Items[0].Observe != "waiting" || status.Items[0].Exec != "created" {
			t.Fatalf("越权 cancel 不应改动目标调用: %+v", status.Items)
		}
		// 同一 control_id 仍能被本主使用：证明拒绝路径没留下控制记录。
		if _, err := redTeamCallAs(t, h, sessURL, bob, "reasoner-b", "call_control", protocol.CallControlPayload{
			ID: opened.CallID, ControlID: controlID, Op: "cancel",
		}); err != nil {
			t.Fatalf("越权拒绝后 bob 用同一 control_id 取消应成功: %v", err)
		}
	})

	t.Run("work 不存在时四个入口都显式 not_found", func(t *testing.T) {
		const ghost = "w-red-ghost"
		cases := []struct {
			name   string
			method string
			body   any
		}{
			{"store", "store", protocol.StorePayload{
				ConversationID: "conv-red-ghost", Work: ghost, Role: "user",
				Content: "写幽灵 work", ClientItemID: "ci-red-ghost",
			}},
			{"context", "context", protocol.ContextRequest{
				Work: ghost, Trigger: protocol.Trigger{Kind: "user", Item: "1"},
			}},
			{"trigger_complete", "trigger_complete", protocol.TriggerCompletePayload{
				Work: ghost, Trigger: protocol.Trigger{Kind: "user", Item: "1"},
			}},
			{"call_open", "call_open", protocol.CallOpenPayload{Work: ghost, Service: "shell"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := redTeamCallAs(t, h, sessURL, ghost, "reasoner-a", tc.method, tc.body)
				expectRedTeamCode(t, err, spv2.CodeNotFound, tc.name+" 的 work 不存在")
			})
		}
	})

	t.Run("跨会话读 history 拒绝且零副作用", func(t *testing.T) {
		beforeMsgs := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`)
		beforeConvs := redTeamCount(t, db, `SELECT COUNT(*) FROM conversations`)
		beforeTasks := redTeamCount(t, db, `SELECT COUNT(*) FROM tasks`)

		// alice 的 work 读 bob 的会话：work 绑定不匹配，必须拒绝。
		_, err := redTeamCallAs(t, h, sessURL, alice, "reasoner-a", "history", map[string]any{
			"conversation_id": "conv-" + bob, "all_tasks": true,
		})
		expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨会话读 history")

		// 载荷 task_id 指向 bob 的任务（会话号仍是 alice 自己的）：同样拒绝。
		bobTask := redTeamText(t, db, `SELECT id FROM tasks WHERE conversation_id = ? LIMIT 1`, "conv-"+bob)
		if bobTask == "" {
			t.Fatal("bob 的任务应已落库（seed 的 work_open 建的）")
		}
		_, err = redTeamCallAs(t, h, sessURL, alice, "reasoner-a", "history", map[string]any{
			"conversation_id": "conv-" + alice, "task_id": bobTask,
		})
		expectRedTeamCode(t, err, spv2.CodePermissionDenied, "载荷 task_id 与 work 绑定不匹配")

		// 零副作用：三张表行数一行不多（读接口被拒不得留下任何行）。
		if n := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`); n != beforeMsgs {
			t.Fatalf("越权读不得改 messages 行数: %d → %d", beforeMsgs, n)
		}
		if n := redTeamCount(t, db, `SELECT COUNT(*) FROM conversations`); n != beforeConvs {
			t.Fatalf("越权读不得改 conversations 行数: %d → %d", beforeConvs, n)
		}
		if n := redTeamCount(t, db, `SELECT COUNT(*) FROM tasks`); n != beforeTasks {
			t.Fatalf("越权读不得改 tasks 行数: %d → %d", beforeTasks, n)
		}
		// bob 本人仍能读自己的会话（拒绝没有把正常链路一起挡掉）。
		if _, err := redTeamCallAs(t, h, sessURL, bob, "reasoner-b", "history", map[string]any{
			"conversation_id": "conv-" + bob, "all_tasks": true,
		}); err != nil {
			t.Fatalf("bob 读自己的 history 应成功: %v", err)
		}
	})

	t.Run("别的入口读写本入口会话拒绝且零副作用", func(t *testing.T) {
		// 两个入口各自建房（未登记 work 的门户 trace；entry 取调用方）。
		for _, room := range []struct{ work, from, id, title string }{
			{"w-red-portal-web", "frontend", "frontend:red-room", "frontend 的房间"},
			{"w-red-portal-qq", "qq", "qq:red-room", "qq 的房间"},
		} {
			if _, err := redTeamCallAs(t, h, sessURL, room.work, room.from, "conversation_open",
				map[string]any{"id": room.id, "title": room.title}); err != nil {
				t.Fatalf("%s 建会话应成功: %v", room.from, err)
			}
			if entry := redTeamText(t, db, `SELECT entry FROM conversations WHERE id = ?`, room.id); entry != room.from {
				t.Fatalf("新建会话 entry 应取调用方 %q，实际 %q", room.from, entry)
			}
		}
		beforeMsgs := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`)
		beforeTasks := redTeamCount(t, db, `SELECT COUNT(*) FROM tasks`)

		for _, atk := range []struct{ work, from, target, title string }{
			{"w-red-portal-qq", "qq", "frontend:red-room", "frontend 的房间"},
			{"w-red-portal-web", "frontend", "qq:red-room", "qq 的房间"},
		} {
			t.Run(atk.from+" → "+atk.target, func(t *testing.T) {
				_, err := redTeamCallAs(t, h, sessURL, atk.work, atk.from, "history", map[string]any{
					"conversation_id": atk.target, "all_tasks": true,
				})
				expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨入口读 history")
				_, err = redTeamCallAs(t, h, sessURL, atk.work, atk.from, "conversation_rename",
					map[string]any{"id": atk.target, "title": "被劫持的名"})
				expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨入口改名")
				_, err = redTeamCallAs(t, h, sessURL, atk.work, atk.from, "conversation_archive",
					map[string]any{"id": atk.target, "archived": true})
				expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨入口归档")
				_, err = redTeamCallAs(t, h, sessURL, atk.work, atk.from, "task_open",
					map[string]any{"conversation_id": atk.target, "name": "偷开的任务"})
				expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨入口开任务")
				_, err = redTeamCallAs(t, h, sessURL, atk.work, atk.from, "task_list",
					map[string]any{"conversation_id": atk.target})
				expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨入口列任务")
				_, err = redTeamCallAs(t, h, sessURL, atk.work, atk.from, "conversation_open",
					map[string]any{"id": atk.target, "entry": atk.from})
				expectRedTeamCode(t, err, spv2.CodePermissionDenied, "跨入口改写 entry")

				// 零副作用：标题 / 状态 / entry 原样，无新任务、无新消息。
				var title, status, entry string
				if err := db.QueryRow(`SELECT title, status, entry FROM conversations WHERE id = ?`, atk.target).
					Scan(&title, &status, &entry); err != nil {
					t.Fatal(err)
				}
				if title != atk.title || status != "active" || entry == atk.from {
					t.Fatalf("越权拒绝后会话行必须原样: title=%q status=%q entry=%q", title, status, entry)
				}
				if n := redTeamCount(t, db, `SELECT COUNT(*) FROM tasks WHERE conversation_id = ?`, atk.target); n != 0 {
					t.Fatalf("越权 task_open 不得落任务，实际 %d 行", n)
				}
				if n := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`); n != beforeMsgs {
					t.Fatalf("越权读写不得改 messages 行数: %d → %d", beforeMsgs, n)
				}
				if n := redTeamCount(t, db, `SELECT COUNT(*) FROM tasks`); n != beforeTasks {
					t.Fatalf("越权读写不得改 tasks 行数: %d → %d", beforeTasks, n)
				}
			})
		}

		// 列表隔离：各入口只见自己的房间。
		for _, portal := range []struct{ work, from, own, other string }{
			{"w-red-portal-web", "frontend", "frontend:red-room", "qq:red-room"},
			{"w-red-portal-qq", "qq", "qq:red-room", "frontend:red-room"},
		} {
			body, err := redTeamCallAs(t, h, sessURL, portal.work, portal.from, "conversation_list",
				map[string]any{"include_archived": true})
			if err != nil {
				t.Fatalf("%s conversation_list 失败: %v", portal.from, err)
			}
			var list conversationListResultMini
			if err := protocol.DecodeRaw(body, &list); err != nil {
				t.Fatal(err)
			}
			var sawOwn, sawOther bool
			for _, conv := range list.Conversations {
				if conv.ID == portal.own {
					sawOwn = true
				}
				if conv.ID == portal.other {
					sawOther = true
				}
			}
			if !sawOwn || sawOther {
				t.Fatalf("%s 的列表应只见自己的房间: own=%v other=%v（%+v）", portal.from, sawOwn, sawOther, list.Conversations)
			}
		}
	})

	t.Run("匿名调用读与管理接口一律拒绝且零副作用", func(t *testing.T) {
		beforeMsgs := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`)
		cases := []struct {
			url    string
			to     string
			method string
			body   any
		}{
			{sessURL, "session", "history", map[string]any{"conversation_id": "conv-" + bob, "all_tasks": true}},
			{sessURL, "session", "conversation_list", map[string]any{}},
			{sessURL, "session", "task_list", map[string]any{"conversation_id": "conv-" + bob}},
			{sessURL, "session", "task_current", map[string]any{"conversation_id": "conv-" + bob}},
			{sessURL, "session", "conversation_rename", map[string]any{"id": "frontend:red-room", "title": "匿名改的名"}},
			{sessURL, "session", "conversation_archive", map[string]any{"id": "frontend:red-room", "archived": true}},
			{sessURL, "session", "task_open", map[string]any{"conversation_id": "frontend:red-room", "name": "匿名任务"}},
			{sessURL, "session", "staged_pending", map[string]any{"limit": 10}},
			{sessURL, "session", "settings_schema", map[string]any{}},
			{sessURL, "session", "message_ack", map[string]any{"id": "ghost-msg"}},
		}
		for _, tc := range cases {
			t.Run(tc.method, func(t *testing.T) {
				err := redTeamAnonymousCall(t, tc.url, tc.to, "w-red-anon", tc.method, tc.body)
				if err == nil {
					t.Fatalf("匿名 %s 必须被拒绝", tc.method)
				}
				// 严格模式下匿名连接在 hello 阶段就被拒（permission_denied）；
				// 老口径的帧校验 invalid_argument 同样算显式拒绝。
				if !spv2.IsCode(err, spv2.CodeInvalidArgument) && !spv2.IsCode(err, spv2.CodePermissionDenied) {
					t.Fatalf("匿名 %s 的错误码应显式（invalid_argument / permission_denied），实际: %v", tc.method, err)
				}
			})
		}
		// 零副作用：标题 / 状态原样，消息与任务行数不变。
		var title, status string
		if err := db.QueryRow(`SELECT title, status FROM conversations WHERE id = 'frontend:red-room'`).Scan(&title, &status); err != nil {
			t.Fatal(err)
		}
		if title != "frontend 的房间" || status != "active" {
			t.Fatalf("匿名拒绝后会话行必须原样: title=%q status=%q", title, status)
		}
		if n := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`); n != beforeMsgs {
			t.Fatalf("匿名拒绝不得改 messages 行数: %d → %d", beforeMsgs, n)
		}
		if n := redTeamCount(t, db, `SELECT COUNT(*) FROM tasks WHERE conversation_id = 'frontend:red-room'`); n != 0 {
			t.Fatalf("匿名 task_open 不得落任务，实际 %d 行", n)
		}
	})
}

// ---------- 真进程环境 ----------

// startRedTeamV2Stack 起 设置中心 + session / experience 两进程，返回 session URL
// （关闭认证的过渡模式，供 context_positive_test.go 使用；本文件用下面的严格模式版本）。
func startRedTeamV2Stack(t *testing.T) string {
	t.Helper()
	u, _ := startRedTeamV2StackAt(t)
	return u
}

// startRedTeamV2StackAt 同 startRedTeamV2Stack，但额外返回会话库路径
// （零副作用断言只读库文件）。
func startRedTeamV2StackAt(t *testing.T) (sessionURL, dbPath string) {
	t.Helper()
	centerBin := buildService(t, "github.com/NouSart/sump/settings-center")
	centerPort := freePort(t)
	centerURL := spv2URL(centerPort)
	startProc(t, centerBin, "-addr", fmt.Sprintf("127.0.0.1:%d", centerPort))
	waitWSReady(t, centerURL, 60*time.Second)

	dir := t.TempDir()
	dbPath = filepath.Join(dir, "memory.db")
	sessionURL, _ = startSessionStackAt(t, centerURL, dbPath, filepath.Join(dir, "experience.db"))
	return sessionURL, dbPath
}

// startStrictRedTeamV2StackAt 是本文件用的严格模式版本：设置中心 -auth-mode strict，
// session / experience 用引导登记的身份启动；返回助手、session URL 与会话库路径。
// 名字集合固定：真服务 session / experience；纯调用方身份 reasoner-a / reasoner-b /
// reasoner-v2 / frontend / qq 由 h.DialAs 首次使用时生成密钥并登记进名册
// （reasoner-v2 是 context_positive_test.go 的 work agent 身份）。
func startStrictRedTeamV2StackAt(t *testing.T) (h *authHarness, sessionURL, dbPath string) {
	t.Helper()
	h = newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner-a", "reasoner-b", "reasoner-v2", "frontend", "qq")
	h.Bootstrap(t)

	centerBin := buildService(t, "github.com/NouSart/sump/settings-center")
	centerPort := freePort(t)
	centerURL := spv2URL(centerPort)
	startProc(t, centerBin, append(h.CenterArgs(t), "-addr", fmt.Sprintf("127.0.0.1:%d", centerPort))...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)

	dir := t.TempDir()
	dbPath = filepath.Join(dir, "memory.db")
	sessionURL, _ = startStrictSessionStackAt(t, h, centerURL, dbPath, filepath.Join(dir, "experience.db"))
	return h, sessionURL, dbPath
}

// redTeamCount 只读库文件数行（零副作用断言不借任何读接口）。
func redTeamCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("查询 %q: %v", query, err)
	}
	return n
}

// redTeamText 只读库文件取一个文本列。
func redTeamText(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var s string
	if err := db.QueryRow(query, args...).Scan(&s); err != nil {
		t.Fatalf("查询 %q: %v", query, err)
	}
	return s
}

// seedRedTeamWork 用 work_open（直连 session）登记一条 work：
// owner=部署默认人，agent=from，entry=from；同时建好会话与任务。
// 严格模式下 from 是登记过的连接身份（identity == from.id）。
func seedRedTeamWork(t *testing.T, h *authHarness, sessURL, work, from, conversation string) {
	t.Helper()
	_, err := redTeamCallAs(t, h, sessURL, work, from, "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: conversation, TaskName: "红队 v2 任务", Boss: from,
	})
	if err != nil {
		t.Fatalf("登记 work %s 失败: %v", work, err)
	}
}

// ---------- 原生调用辅助 ----------

// redTeamCall 直连 session 发一次原生调用（关闭认证的过渡模式，供 context_positive 使用）：
// 帧头 work / from 由调用方指定，错误原样返回。
func redTeamCall(t *testing.T, url, work, from, method string, input any) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := spv2.Dial(ctx, url)
	if err != nil {
		t.Fatalf("连接 %s 失败: %v", url, err)
	}
	defer func() { _ = conn.Close() }()
	call, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("session"), method, input)
	if err != nil {
		t.Fatalf("构造 %s 调用失败: %v", method, err)
	}
	resp, err := conn.Call(ctx, call)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// redTeamCallAs 是严格模式版本：以 from 的登记身份连接 session（助手负责签名与登记）。
func redTeamCallAs(t *testing.T, h *authHarness, url, work, from, method string, input any) ([]byte, error) {
	t.Helper()
	return redTeamCallOn(t, h.DialAs(t, from, url), work, from, method, input)
}

// redTeamCallOn 在给定连接上发一次原生调用：帧头 from 由调用方指定。
// 只用于负向用例——帧头自称与连接身份不一致时，strict 服务必须在执行前拒帧。
func redTeamCallOn(t *testing.T, c *spv2.Client, work, from, method string, input any) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("session"), method, input)
	if err != nil {
		t.Fatalf("构造 %s 调用失败: %v", method, err)
	}
	resp, err := c.Call(ctx, call)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func redTeamStore(t *testing.T, h *authHarness, url, work, from, content, key string) (protocol.StoreResult, error) {
	t.Helper()
	body, err := redTeamCallAs(t, h, url, work, from, "store", protocol.StorePayload{
		ConversationID: "conv-" + work, Work: work, Role: "user",
		Content: content, ClientItemID: key,
	})
	if err != nil {
		return protocol.StoreResult{}, err
	}
	var res protocol.StoreResult
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatalf("store 回执无法解码: %v", err)
	}
	return res, nil
}

func redTeamStoreMessage(t *testing.T, h *authHarness, url, work, from, content string) string {
	t.Helper()
	res, err := redTeamStore(t, h, url, work, from, content, "ci-red-"+spv2.NewID())
	if err != nil {
		t.Fatalf("store（%s）失败: %v", work, err)
	}
	if res.ItemID == "" {
		t.Fatal("store 应返回 item_id（context 的 trigger.item 靠它）")
	}
	return res.ItemID
}

func redTeamStatus(t *testing.T, h *authHarness, url, work, from, callID string) (protocol.CallStatusResult, error) {
	t.Helper()
	body, err := redTeamCallAs(t, h, url, work, from, "call_status", protocol.CallStatusPayload{
		IDs: []string{callID},
	})
	if err != nil {
		return protocol.CallStatusResult{}, err
	}
	var res protocol.CallStatusResult
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatalf("call_status 回执无法解码: %v", err)
	}
	return res, nil
}

func redTeamResidentCount(t *testing.T, h *authHarness, url, work, from string) int {
	t.Helper()
	body, err := redTeamCallAs(t, h, url, work, from, "resident_list", map[string]string{"work": work})
	if err != nil {
		t.Fatalf("resident_list（%s）失败: %v", work, err)
	}
	var res protocol.ResidentListResult
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatalf("resident_list 回执无法解码: %v", err)
	}
	return len(res.Items)
}

// redTeamHistoryContains 以会话所属身份（work 的 agent）读 history 并找内容。
// 不再借 alice 的身份跨会话读 bob 的记录——那正是本轮要堵的越权路径。
func redTeamHistoryContains(t *testing.T, h *authHarness, url, work, from, conversation, want string) bool {
	t.Helper()
	body, err := redTeamCallAs(t, h, url, work, from, "history", map[string]any{
		"conversation_id": conversation, "all_tasks": true,
	})
	if err != nil {
		t.Fatalf("history（%s）失败: %v", conversation, err)
	}
	var res historyResultMini
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatalf("history 回执无法解码: %v", err)
	}
	for _, m := range res.Messages {
		if strings.Contains(m.Content, want) {
			return true
		}
	}
	return false
}

// redTeamAnonymousStore 用一条未认证连接尝试 store。
func redTeamAnonymousStore(t *testing.T, url, work, content, key string) error {
	t.Helper()
	return redTeamAnonymousCall(t, url, "session", work, "store", protocol.StorePayload{
		ConversationID: "conv-" + work, Work: work, Role: "user",
		Content: content, ClientItemID: key,
	})
}

// redTeamAnonymousCall 用裸 WS 发一个不带 hello.auth 的握手（匿名连接）。
//
// 严格模式下匿名连「拿到身份」这一步都过不了：spv2 在 hello 阶段回 permission_denied
// 并关闭连接（见 src/spv2/server.go 的 handleHello）。这里断言两件事：
//  1. 拒绝是**显式回执**（permission_denied），不是静默断开；
//  2. 拒绝之后连接不可再用——匿名调用没有任何通道能到达 handler（比只拦业务帧更严）。
//
// 返回错误 reply（调用方按错误码断言拒绝与零副作用）。
func redTeamAnonymousCall(t *testing.T, url, to, work, method string, input any) error {
	t.Helper()
	raw, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("裸 WS 连接 %s 失败: %v", url, err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetReadDeadline(time.Now().Add(10 * time.Second))

	// 连接首帧必须是 hello（这里故意不带 auth）。
	hello, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("e2e-anon"), spv2.ServiceRef(to), "hello",
		map[string]any{"protocol": spv2.ProtocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	helloRaw, err := spv2.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.WriteMessage(websocket.BinaryMessage, helloRaw); err != nil {
		t.Fatal(err)
	}
	_, data, err := raw.ReadMessage()
	if err != nil {
		t.Fatalf("匿名 hello 应显式回错误 reply（不是静默断开）: %v", err)
	}
	f, err := spv2.Unmarshal(data)
	if err != nil {
		t.Fatalf("匿名 hello 回执无法解码: %v", err)
	}
	if f.Status != spv2.StatusError || f.Error == nil {
		t.Fatalf("匿名 hello 应回错误 reply，实际 status=%q error=%+v", f.Status, f.Error)
	}
	// 连接已被服务端关闭：再发业务帧也到不了 handler（匿名请求没有执行通道）。
	payload, err := spv2.EncodeBody(input)
	if err != nil {
		t.Fatal(err)
	}
	anonymous := spv2.Frame{
		V: spv2.ProtocolVersion, ID: spv2.NewID(), Type: spv2.TypeCall, Work: work,
		From: spv2.Ref{Kind: "service"}, To: spv2.ServiceRef(to),
		Method: method, ContentType: spv2.ContentTypeMsgPack, Body: payload,
	}
	encoded, err := spv2.Marshal(anonymous)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := raw.WriteMessage(websocket.BinaryMessage, encoded); err == nil {
		if _, _, readErr := raw.ReadMessage(); readErr == nil {
			t.Fatalf("匿名连接被拒后应关闭（%s 不应有通道到达 handler）", method)
		}
	}
	return &spv2.Error{Code: f.Error.Code, Message: f.Error.Message, Retryable: f.Error.Retryable, Details: f.Error.Details}
}

// expectRedTeamCode 断言业务错误码。
func expectRedTeamCode(t *testing.T, err error, code, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s 必须被拒绝，实际成功", label)
	}
	if !spv2.IsCode(err, code) {
		t.Fatalf("%s 应 %s，实际: %v", label, code, err)
	}
}
