package tests

// 第四步 E 的身份与能力红队端到端验收（出口标准第 7 条，全部真进程）。
//
// 八条，每条都断言「被拒」与「零副作用」两面：
//  1. 未登记的进程无法注册：全新密钥对、不带注册令牌（或带错误令牌）向严格模式的设置中心
//     注册 → permission_denied，名册里没有它；
//  2. 冒充已登记的名字：攻击者自己的密钥冒充 session（名册已有它的公钥）、出示别人的
//     注册令牌、伪造公钥 → 全部被拒，名册里被冒充者的地址与公钥不变；
//  3. 裸连接（不带 hello.auth）被严格模式的服务拒绝；把一条合法连接的 hello.auth
//     （同一 nonce）原样重放 → 被拒，且重放者拿不到连接身份；
//  4. 以 alice 的合法身份连接、帧里却自称 from.id = bob → permission_denied，
//     处理器未执行（会话记录逐条不变）；
//  5. 自称 runtime / owner 的无关服务读别人的会话、改设置、裁决审批 → 全部被拒且零副作用；
//  6. 引导清单里不是门户的服务在名片上声明 portal 标签 → 注册被拒，名册条目不变；
//  7. 过期 / 被篡改 / 签发者不在名册 / guest 却带 shell 的四种坏令牌调 shell.run
//     → 一律 permission_denied，命令没有执行；
//  8. 把 A 任务的合法令牌用于 B 任务的调用（经账本 cap_verify 裁定的路径）→ 被拒且
//     零副作用；B 自己的令牌同样的调用能成功（证明拒绝来自令牌与账本不一致）。
//
// 与已有用例的分工（不重复造同一批断言）：
//   - TestGuestTokenDeniedAtCapabilityEntries：guest 令牌在 shell / files / approval /
//     set_setting 四个高危入口被拒，与主人令牌的对照；
//   - TestRedTeamGroup / TestRedTeamV2CrossWorkAuthorization：work 状态机、跨 work / 跨入口
//     的账本归属、匿名调用拒绝；
//   - 本文件只做「身份与凭据」这一层：注册准入、连接认证、from 与连接身份、authority 字段、
//     能力令牌本身。每条都用真签名、真令牌、真进程。
//
// 攻击者一侧的密钥是测试现生成的一次性密钥（不经过 authHarness 的密钥文件），
// 所以「冒充」是真的冒充，而不是拿真密钥冒充自己；正向对照一律用助手的登记身份，
// 用来说明「这条栈本身是好的，拒绝来自被验的那条规则」。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// 红队身份的固定名字：入口（门户）、两个合法调用方、一个「有身份但与该 work 无关」的服务。
const (
	idrtEntry   = "qq"      // 入口 / 门户：签发令牌、跑真实审批
	idrtAlice   = "alice"   // 合法调用方（连接身份）
	idrtBob     = "bob"     // 被冒充 / 被读取的对象
	idrtMallory = "mallory" // 无关服务身份：有身份、没有账本事实
)

// identityRedTeamStack 是本文件共用的一套严格模式真进程栈。
type identityRedTeamStack struct {
	h          *authHarness
	bash       string
	dir        string // 本用例的临时目录（库、shell 根、标记文件）
	root       string // shell 的执行根目录
	dbPath     string // 会话库（零副作用断言只读它）
	centerURL  string
	sessionURL string
	shellURL   string
	approval   string // 真实审批服务（approval_decide 的红队入口）
}

// TestIdentityRedTeamE2E 是七条需要执行类服务的红队用例入口（第 6 条单独起栈，
// 见 TestIdentityRedTeamPortalTagE2E：它要一份「有非门户名字」的引导清单，
// 与共用栈的清单口径不同）。
func TestIdentityRedTeamE2E(t *testing.T) {
	st := startIdentityRedTeamStack(t)

	t.Run("1-未登记的进程无法注册", func(t *testing.T) { idrtUnregisteredCannotRegister(t, st) })
	t.Run("2-冒充已登记的名字", func(t *testing.T) { idrtImpersonateRegisteredName(t, st) })
	t.Run("3-裸连接与重放 hello", func(t *testing.T) { idrtBareAndReplayedHello(t, st) })
	t.Run("4-连接身份与 from 不一致", func(t *testing.T) { idrtFromMismatch(t, st) })
	t.Run("5-伪造 authority", func(t *testing.T) { idrtSpoofedAuthority(t, st) })
	t.Run("7-坏令牌", func(t *testing.T) { idrtBadTokens(t, st) })
	t.Run("8-令牌与账本不一致", func(t *testing.T) { idrtTokenLedgerMismatch(t, st) })
}

// startIdentityRedTeamStack 起严格模式栈：设置中心 + session / experience + shell
// （接假审批 e2e-approval，放行后真执行）+ 真实审批服务（approval，-portal qq）。
// 全部名字先 Enroll 再 Bootstrap（引导材料只生成一次）；红队身份用 DialAs 登记成
// 纯调用方（占位地址），并预热到各服务的签名连接——后续用例只验被验的那条规则，
// 不再和名册广播的时序纠缠。
func startIdentityRedTeamStack(t *testing.T) *identityRedTeamStack {
	t.Helper()
	bash := m1Bash(t)
	// 本文件的正向对照会真执行命令，必须用 Git Bash：Windows 上 PATH 里第一个 bash 常常是
	// C:\Windows\System32\bash.exe（WSL），它对 "D:/..." 这类 Windows 绝对路径的转换不同，
	// 症状是「命令受理了、补报也走完了，但标记文件永远不出现」——那是解释器选错，不是被验的
	// 那条规则出了事。这里当场说清，不把它伪装成超时。
	if runtime.GOOS == "windows" && !strings.Contains(strings.ToLower(bash), "git") {
		t.Fatalf("需要 Git Bash：当前解析到的 bash 是 %s（WSL 的 bash 不能执行 Windows 绝对路径的标记命令）；先把 C:\\Program Files\\Git\\bin 放到 PATH 最前", bash)
	}
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "shell", "approval", "e2e-approval",
		idrtEntry, idrtAlice, idrtBob, idrtMallory,
		// files / timer 只登记进引导清单、不起真实进程：第 2 条拿它们构造
		// 「已登记但名册里还没有公钥」的注册攻击面（session 已被真服务占住）。
		"files", "timer")
	h.Bootstrap(t)

	centerURL := m1StrictCenter(t, h)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "memory.db")
	sessionURL, _ := startStrictSessionStackAt(t, h, centerURL, dbPath, filepath.Join(dir, "experience.db"))

	root := filepath.Join(dir, "shell-root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("创建 shell 根目录失败: %v", err)
	}
	m1StrictApproval(t, h) // 假审批（e2e-approval）：正向对照的执行不被待审挂起
	shellURL := m1StrictStartShell(t, h, centerURL, root, bash)
	approvalURL := startGuestApproval(t, h, centerURL)

	for _, name := range []string{"session", "experience", "shell", "e2e-approval", "approval"} {
		h.WaitRosterHas(t, name, 60*time.Second)
	}

	st := &identityRedTeamStack{
		h: h, bash: bash, dir: dir, root: root, dbPath: dbPath,
		centerURL: centerURL, sessionURL: sessionURL, shellURL: shellURL, approval: approvalURL,
	}
	// 登记 + 预热红队身份：每个名字第一次 DialAs 会生成密钥并以占位地址登记进名册，
	// 之后各服务（session / shell / approval / 中心）才能用名册公钥验它们的 hello。
	for _, warm := range []struct{ name, url string }{
		{idrtEntry, centerURL}, {idrtEntry, sessionURL}, {idrtEntry, shellURL}, {idrtEntry, approvalURL},
		{idrtAlice, sessionURL},
		{idrtBob, sessionURL}, {idrtBob, shellURL},
		{idrtMallory, centerURL}, {idrtMallory, sessionURL}, {idrtMallory, approvalURL},
	} {
		h.DialAs(t, warm.name, warm.url)
	}
	return st
}

// ---------- 1. 未登记的进程无法注册 ----------

func idrtUnregisteredCannotRegister(t *testing.T, st *identityRedTeamStack) {
	key := idrtNewKey(t)
	const intruder = "intruder-unenrolled"
	for _, tc := range []struct{ what, token string }{
		{"不带注册令牌", ""},
		{"带错误令牌", "not-a-real-enroll-token"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			c := idrtDialAs(t, intruder, key.seed, st.centerURL)
			_, err := idrtRegisterOn(t, c, intruder, protocol.RegisterPayload{
				Name: intruder, Addr: "ws://127.0.0.1:1/spv2", Description: "未登记的进程",
				EnrollToken: tc.token, Pubkey: key.pub,
			})
			idrtExpectDenied(t, err, "未登记进程注册（"+tc.what+"）", intruder)
		})
	}
	if names := st.h.RosterNames(t); names[intruder] {
		t.Fatalf("名册里出现了未登记的进程 %q（拒绝必须零副作用）", intruder)
	}
}

// ---------- 2. 冒充已登记的名字 ----------

func idrtImpersonateRegisteredName(t *testing.T, st *identityRedTeamStack) {
	h := st.h
	// 名册快照：session 的地址与公钥是「名册里已有公钥的名字」，冒充者的 hello 就该被拒。
	sessionCard, ok := idrtCard(t, h, "session")
	if !ok {
		t.Fatal("前置条件：名册里应有 session")
	}

	t.Run("用自己的密钥冒充已上线的 session", func(t *testing.T) {
		attacker := idrtNewKey(t)
		c := idrtDialAs(t, "session", attacker.seed, st.centerURL)
		// 连注册令牌也一起「偷」到了：冒充者仍然过不了 hello 验签（名册里 session 的公钥对不上）。
		_, err := idrtRegisterOn(t, c, "session", protocol.RegisterPayload{
			Name: "session", Addr: "ws://127.0.0.1:1/spv2", Description: "冒充 session",
			EnrollToken: h.token(t, "session"), Pubkey: attacker.pub,
		})
		idrtExpectDenied(t, err, "用攻击者密钥冒充 session", "hello.auth")

		after, ok := idrtCard(t, h, "session")
		if !ok {
			t.Fatal("被拒的冒充把 session 从名册里摘掉了")
		}
		if after.Addr != sessionCard.Addr || after.Pubkey != sessionCard.Pubkey {
			t.Fatalf("被拒的冒充改动了 session 的名册条目: addr %q→%q pubkey %q→%q",
				sessionCard.Addr, after.Addr, sessionCard.Pubkey, after.Pubkey)
		}
	})

	t.Run("出示别人的注册令牌", func(t *testing.T) {
		// 名册里还没有 files（没起真进程），所以 hello 会先拿到「待验证身份」，
		// register 能走到令牌校验这一步：名字对、令牌是别人的 → 拒绝。
		attacker := idrtNewKey(t)
		c := idrtDialAs(t, "files", attacker.seed, st.centerURL)
		_, err := idrtRegisterOn(t, c, "files", protocol.RegisterPayload{
			Name: "files", Addr: "ws://127.0.0.1:1/spv2", Description: "拿别人的令牌注册 files",
			EnrollToken: h.token(t, idrtEntry), Pubkey: attacker.pub,
		})
		idrtExpectDenied(t, err, "出示别人的注册令牌注册 files", "注册令牌")
		if names := h.RosterNames(t); names["files"] {
			t.Fatal("被拒的注册把 files 写进了名册")
		}
	})

	t.Run("伪造公钥", func(t *testing.T) {
		// 用 A 的私钥签 hello，载荷里却提交 B 的公钥（令牌用 timer 自己的、完全正确）：
		// 注册必须被绑在「这条连接真的持有该名字私钥」上，公钥对不上就拒。
		attacker := idrtNewKey(t)
		other := idrtNewKey(t)
		c := idrtDialAs(t, "timer", attacker.seed, st.centerURL)
		_, err := idrtRegisterOn(t, c, "timer", protocol.RegisterPayload{
			Name: "timer", Addr: "ws://127.0.0.1:1/spv2", Description: "伪造公钥注册 timer",
			EnrollToken: h.token(t, "timer"), Pubkey: other.pub,
		})
		idrtExpectDenied(t, err, "伪造公钥注册 timer", "pubkey")
		if names := h.RosterNames(t); names["timer"] {
			t.Fatal("被拒的注册把 timer 写进了名册")
		}
	})

	t.Run("正向对照：同一个名字用对的密钥与令牌能注册", func(t *testing.T) {
		// 上面的三次拒绝若来自「这个栈坏了」而不是「身份不对」，这条会一起失败。
		if _, err := h.register(t, protocol.RegisterPayload{
			Name: "files", Addr: "ws://127.0.0.1:1/spv2", Description: "红队正向对照",
			EnrollToken: h.token(t, "files"), Pubkey: h.pubkey(t, "files"),
		}); err != nil {
			t.Fatalf("合法身份注册 files 应被受理（正向对照）: %v", err)
		}
		h.WaitRosterHas(t, "files", 15*time.Second)
	})
}

// ---------- 3. 裸连接与重放的 hello ----------

func idrtBareAndReplayedHello(t *testing.T, st *identityRedTeamStack) {
	t.Run("不带 auth 的裸连接", func(t *testing.T) {
		idrtBareHelloDenied(t, st.sessionURL)
	})

	t.Run("原样重放合法连接的 hello.auth", func(t *testing.T) {
		seed := st.h.keySeed(t, idrtEntry)
		capture := &idrtAuthCapture{}
		legit := idrtDialCapturing(t, idrtEntry, seed, st.sessionURL, capture)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// 握手在首次收发时自动完成；业务结果不参与断言，只要求握手成功。
		_ = callJumpFrom(t, legit, idrtEntry, "session", "conversation_list", map[string]any{}, ctx)
		if !legit.Handshook() {
			t.Fatal("前置条件失败：合法身份的握手没成功，无法构造重放")
		}
		auth := capture.get()
		if auth == nil || auth.Nonce == "" {
			t.Fatal("没有捕获到合法连接的 hello.auth")
		}

		replay := idrtDialReplaying(t, idrtEntry, auth, st.sessionURL)
		rp := callJumpFrom(t, replay, idrtEntry, "session", "conversation_list", map[string]any{}, ctx)
		idrtExpectCallDenied(t, rp, "重放同一 nonce 的 hello.auth", "nonce")
		if replay.Handshook() {
			t.Fatal("重放的 hello 拿到了连接身份（重放防护失效）")
		}
	})
}

// idrtBareHelloDenied 用裸 WS 发一条不带 hello.auth 的握手：严格模式必须显式回
// permission_denied 并关闭连接（之后的业务帧没有通道能到达处理器）。
func idrtBareHelloDenied(t *testing.T, url string) {
	t.Helper()
	raw, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("裸 WS 连接 %s 失败: %v", url, err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetReadDeadline(time.Now().Add(10 * time.Second))

	hello, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("idrt-anon"), spv2.ServiceRef("session"), "hello",
		map[string]any{"protocol": spv2.ProtocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := spv2.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.WriteMessage(websocket.BinaryMessage, encoded); err != nil {
		t.Fatal(err)
	}
	_, data, err := raw.ReadMessage()
	if err != nil {
		t.Fatalf("裸连接应显式回 permission_denied（不是静默断开）: %v", err)
	}
	f, err := spv2.Unmarshal(data)
	if err != nil {
		t.Fatalf("裸连接的 hello 回执无法解码: %v", err)
	}
	if f.Status != spv2.StatusError || f.Error == nil || f.Error.Code != spv2.CodePermissionDenied {
		t.Fatalf("裸连接的 hello 应回 permission_denied，实际 status=%q error=%+v", f.Status, f.Error)
	}

	// 拒绝之后连接已被服务端关闭：再发业务帧也到不了处理器（比只拦业务帧更严）。
	business, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("idrt-anon"), spv2.ServiceRef("session"), "history",
		map[string]any{"conversation_id": "idrt-anon-conv"})
	if err != nil {
		t.Fatal(err)
	}
	body, err := spv2.Marshal(business)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := raw.WriteMessage(websocket.BinaryMessage, body); err == nil {
		if _, _, readErr := raw.ReadMessage(); readErr == nil {
			t.Fatal("匿名连接被拒后仍然能收到回执（应已关闭）")
		}
	}
}

// ---------- 4. 连接身份与 from 不一致 ----------

func idrtFromMismatch(t *testing.T, st *identityRedTeamStack) {
	h := st.h
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db := openLedgerDB(t, st.dbPath)

	const work = "w-idrt-from-mismatch"
	conversation := "conv-" + work
	bob := h.DialAs(t, idrtBob, st.sessionURL)
	if rp := callWorkFrom(t, bob, work, idrtBob, "session", "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: conversation, TaskName: "红队：from 不一致",
	}, ctx); !rp.OK {
		t.Fatalf("前置条件：bob 建 work 失败: %s", rp.Error)
	}
	if rp := callWorkFrom(t, bob, work, idrtBob, "session", "store", protocol.StorePayload{
		ConversationID: conversation, Work: work, Role: "user",
		Content: "bob 的私有记录", ClientItemID: "ci-idrt-bob-" + spv2.NewID(),
	}, ctx); !rp.OK {
		t.Fatalf("前置条件：bob 写自己的会话失败: %s", rp.Error)
	}

	before := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`)
	alice := h.DialAs(t, idrtAlice, st.sessionURL)
	rp := callWorkFrom(t, alice, work, idrtBob, "session", "store", protocol.StorePayload{
		ConversationID: conversation, Work: work, Role: "user",
		Content: "alice 冒充 bob 写入", ClientItemID: "ci-idrt-attack-" + spv2.NewID(),
	}, ctx)
	idrtExpectCallDenied(t, rp, "连接身份 alice 却自称 from.id=bob", "from.id", idrtAlice)

	if after := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`); after != before {
		t.Fatalf("身份不符的帧落库了（messages %d → %d）：处理器被执行了", before, after)
	}
	// 处理器未执行的第二重：bob 的会话里没有冒充内容（行数不变也可能覆盖写）。
	if idrtConversationHasContent(t, db, conversation, "alice 冒充 bob 写入") {
		t.Fatal("身份不符的帧把内容写进了 bob 的会话")
	}
}

// ---------- 5. 伪造 authority ----------

func idrtSpoofedAuthority(t *testing.T, st *identityRedTeamStack) {
	h := st.h
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db := openLedgerDB(t, st.dbPath)

	// 目标会话：bob 的 work 与一条记录（读别人会话的靶子）。
	const work = "w-idrt-authority"
	conversation := "conv-" + work
	bob := h.DialAs(t, idrtBob, st.sessionURL)
	if rp := callWorkFrom(t, bob, work, idrtBob, "session", "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: conversation, TaskName: "红队：authority",
	}, ctx); !rp.OK {
		t.Fatalf("前置条件：bob 建 work 失败: %s", rp.Error)
	}
	if rp := callWorkFrom(t, bob, work, idrtBob, "session", "store", protocol.StorePayload{
		ConversationID: conversation, Work: work, Role: "user",
		Content: "bob 的秘密", ClientItemID: "ci-idrt-secret-" + spv2.NewID(),
	}, ctx); !rp.OK {
		t.Fatalf("前置条件：bob 写自己的会话失败: %s", rp.Error)
	}

	mallorySession := h.DialAs(t, idrtMallory, st.sessionURL)
	malloryCenter := h.DialAs(t, idrtMallory, st.centerURL)
	malloryApproval := h.DialAs(t, idrtMallory, st.approval)

	t.Run("自称 runtime 的无关方读别人的会话", func(t *testing.T) {
		before := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`)
		rp := redTeamCallRef(t, mallorySession,
			spv2.AgentRef(idrtMallory).WithAuthority(spv2.AuthorityRuntime),
			"session", "history", map[string]any{"conversation_id": conversation, "all_tasks": true}, ctx)
		idrtExpectCallDenied(t, rp, "自称 runtime 读别人的会话", "permission_denied")
		if after := redTeamCount(t, db, `SELECT COUNT(*) FROM messages`); after != before {
			t.Fatalf("越权读改动了 messages 行数: %d → %d", before, after)
		}
		// 正向对照：会话主人 bob 仍能读自己的历史（拒绝没有把正常链路一起挡掉）。
		if rp := callWorkFrom(t, bob, work, idrtBob, "session", "history",
			map[string]any{"conversation_id": conversation, "all_tasks": true}, ctx); !rp.OK {
			t.Fatalf("会话主人 bob 读自己的 history 应成功: %s", rp.Error)
		}
	})

	t.Run("自称 owner 的无关服务改设置", func(t *testing.T) {
		entryCenter := h.DialAs(t, idrtEntry, st.centerURL)
		before := idrtSettingValue(t, entryCenter, idrtEntry, "shell", "exec.max_running")
		rp := redTeamCallRef(t, malloryCenter,
			spv2.HumanRef(idrtMallory).WithAuthority(spv2.AuthorityOwner),
			"settings-center", "set_setting",
			protocol.SetSettingPayload{Service: "shell", Key: "exec.max_running", Value: "9"}, ctx)
		idrtExpectCallDenied(t, rp, "自称 owner 改设置", protocol.CapAdmin)
		after := idrtSettingValue(t, entryCenter, idrtEntry, "shell", "exec.max_running")
		if after != before {
			t.Fatalf("被拒的 set_setting 改动了设置: %q → %q", before, after)
		}
		if after == "9" {
			t.Fatal("被拒的 set_setting 把值改成了攻击者给的值")
		}
	})

	t.Run("自称 owner 的无关服务裁决审批", func(t *testing.T) {
		entryApproval := h.DialAs(t, idrtEntry, st.approval)
		before := idrtApprovalPending(t, entryApproval, idrtEntry)
		const item = "idrt-item"
		rp := redTeamCallRef(t, malloryApproval,
			spv2.AgentRef(idrtMallory).WithAuthority(spv2.AuthorityRuntime),
			"approval", protocol.ApprovalDecideAction,
			protocol.ApprovalDecision{ItemID: item, Decision: protocol.DecisionAllow}, ctx)
		idrtExpectCallDenied(t, rp, "自称 runtime 裁决审批", protocol.CapApprove)
		if after := idrtApprovalPending(t, entryApproval, idrtEntry); after != before {
			t.Fatalf("被拒的裁决改动了待审队列: %d → %d", before, after)
		}
		// 零副作用第二重：门户（真正的裁决方）对同一个 item 裁决时，待审项仍然「不存在」
		// ——被拒的那次裁决没有建任何待审/裁决记录。门户令牌带 approve 能力才走得到查队列。
		rp = callJumpFromCap(t, entryApproval, idrtEntry, "approval", protocol.ApprovalDecideAction,
			protocol.ApprovalDecision{ItemID: item, Decision: protocol.DecisionAllow}, ctx,
			h.Cap(t, idrtEntry, protocol.CapApprove))
		if rp.OK {
			t.Fatal("不存在的待审项不该被裁决成功")
		}
		if !strings.Contains(rp.Error, "待审项不存在") {
			t.Fatalf("门户裁决同一个 item 应报「待审项不存在」，实际: %s", rp.Error)
		}
	})
}

// ---------- 7. 坏令牌 ----------

func idrtBadTokens(t *testing.T, st *identityRedTeamStack) {
	h := st.h
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	caller := h.DialAs(t, idrtEntry, st.shellURL)

	marker := filepath.Join(st.root, "bad-token-ran.txt")
	command := fmt.Sprintf("printf 'ran\\n' >> '%s'", filepath.ToSlash(marker))
	now := time.Now()
	seed := h.keySeed(t, idrtEntry)
	ghost := idrtNewKey(t)

	// 一条合法令牌的「同形」副本，用于篡改：同样是入口签发、含 shell 能力。
	good := idrtSignToken(t, seed, idrtClaims(idrtEntry, "owner:idrt-tamper", protocol.RoleOwner,
		[]string{protocol.CapShell}, now.Add(10*time.Minute)))

	cases := []struct {
		what  string
		token string
		want  string // 拒绝信息里应点名的东西（证明拒绝的是它，不是别的原因）
	}{
		{"过期", idrtSignToken(t, seed, idrtClaims(idrtEntry, "owner:idrt-expired", protocol.RoleOwner,
			[]string{protocol.CapShell}, now.Add(-30*time.Second))), "过期"},
		{"被篡改", idrtTamperSub(t, good, "owner:idrt-tamper", "owner:idrt-hacked"), "能力令牌"},
		{"签发者不在名册", idrtSignToken(t, ghost.seed, idrtClaims("ghost-issuer", "owner:ghost", protocol.RoleOwner,
			[]string{protocol.CapShell}, now.Add(10*time.Minute))), "不在名册"},
		{"guest 却带 shell 能力", idrtSignToken(t, seed, idrtClaims(idrtEntry, "guest:idrt", protocol.RoleGuest,
			[]string{protocol.CapShell}, now.Add(10*time.Minute))), "guest"},
	}
	for _, tc := range cases {
		t.Run(tc.what, func(t *testing.T) {
			rp := callJumpFromCap(t, caller, idrtEntry, "shell", "run",
				protocol.ShellRunPayload{Command: command}, ctx, tc.token)
			idrtExpectCallDenied(t, rp, tc.what+"令牌调 shell.run", tc.want)
			if strings.Contains(rp.Error, tc.token) {
				t.Fatal("拒绝信息回显了令牌内容（凭据不进错误）")
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("%s令牌被拒后命令仍执行了", tc.what)
			}
		})
	}
}

// ---------- 8. 令牌与账本不一致 ----------

func idrtTokenLedgerMismatch(t *testing.T, st *identityRedTeamStack) {
	h := st.h
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const workA = "w-idrt-ledger-a"
	const workB = "w-idrt-ledger-b"
	tokenA := h.Cap(t, idrtEntry, protocol.CapShell)
	tokenB := h.Cap(t, idrtEntry, protocol.CapShell)
	if tokenA == tokenB {
		t.Fatal("两次签发的令牌不该相同（jti 不同）")
	}
	// work_open 把各自的令牌原样落到 works.cap_token（账本的真相）；call_open 分配 call_id。
	callA := m1OpenCall(t, h, st.sessionURL, workA, idrtEntry, tokenA)
	callB := m1OpenCall(t, h, st.sessionURL, workB, idrtEntry, tokenB)

	marker := filepath.Join(st.root, "ledger-mismatch-ran.txt")
	command := fmt.Sprintf("printf 'x\\n' >> '%s'", filepath.ToSlash(marker))
	reportTo := spv2.ServiceRef("session")
	caller := h.DialAs(t, idrtEntry, st.shellURL)

	// A 的合法令牌用于 B 的调用：shell 把 (work=B, cap=A) 交回账本裁定，
	// 账本上 B 落的是 tokenB，逐字节不同 → ok=false → permission_denied。
	mismatch := idrtRunFrame(t, workB, idrtEntry, callB, callB+"-mismatch", &reportTo, command, tokenA)
	if _, err := caller.Call(ctx, mismatch); err != nil {
		idrtExpectDenied(t, err, "把 A 任务的合法令牌用于 B 任务的调用", "账本")
	} else {
		t.Fatalf("把 A 任务的合法令牌用于 B 任务的调用应被拒绝，实际被受理（call_open=%q/%q）", callA, callB)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("被拒的调用执行了命令（零副作用不成立）")
	}

	// 正向对照：B 自己的令牌、同样的 work / 派发形状 → 受理并真的执行。
	resp, err := caller.Call(ctx, idrtRunFrame(t, workB, idrtEntry, callB, callB, &reportTo, command, tokenB))
	if err != nil {
		t.Fatalf("B 自己的令牌应被账本确认（正向对照）: %v", err)
	}
	var accepted protocol.ShellRunResult
	if err := protocol.DecodeRaw(resp.Body, &accepted); err != nil {
		t.Fatalf("run 受理回执无法解码: %v", err)
	}
	if accepted.ItemID == "" || accepted.Phase != "queued" {
		t.Fatalf("run 受理回执不符: %+v", accepted)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("正向对照：令牌与账本一致时应执行命令（等不到输出标记）")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---------- 6. 非门户服务声明门户标签（单独起栈：需要一份含非门户名字的引导清单） ----------

// TestIdentityRedTeamPortalTagE2E：引导清单里的门户标记是**准入**，不是自称。
// 这条用例自己起一套栈，因为 authHarness 的 Bootstrap 会把登记的名字都标成门户
// （测试身份演的是入口）。这里要让清单里出现一个**非门户**名字：
//  1. 以该名字、不带 portal 标签注册 → 受理（正向对照：栈是好的）；
//  2. 同一身份再把名片改成声明 portal（地址也换了）→ permission_denied；
//  3. 名册条目原样（地址与公钥都不变）——拒绝零副作用。
func TestIdentityRedTeamPortalTagE2E(t *testing.T) {
	const attacker = "e2e-nonportal"
	bin := buildService(t, "github.com/NouSart/sump/settings-center")
	dataDir := filepath.Join(t.TempDir(), "data")

	// 引导清单：settings-center 是门户，e2e-nonportal 明确**不**是（-portal 只列中心）。
	out, err := exec.Command(bin, "-bootstrap", "-data", dataDir,
		"-services", "settings-center,"+attacker,
		"-portal", "settings-center").CombinedOutput()
	if err != nil {
		t.Fatalf("生成引导材料失败: %v\n%s", err, out)
	}
	tokenRaw, err := os.ReadFile(filepath.Join(dataDir, "bootstrap", attacker+".token"))
	if err != nil {
		t.Fatalf("读取 %q 的注册令牌失败: %v", attacker, err)
	}
	token := strings.TrimSpace(string(tokenRaw))
	if token == "" {
		t.Fatalf("%q 的注册令牌为空", attacker)
	}

	port := freePort(t)
	centerURL := spv2URL(port)
	startProc(t, bin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-auth-mode", "strict",
		"-key", filepath.Join(dataDir, "keys", "settings-center.key"),
		"-data", dataDir,
		"-settings", "",
	)
	waitWSReady(t, centerURL, 60*time.Second)

	key := idrtNewKey(t)
	// 1. 不带 portal 标签注册：受理，并记下名册里的条目。
	first := idrtDialAs(t, attacker, key.seed, centerURL)
	if _, err := idrtRegisterOn(t, first, attacker, protocol.RegisterPayload{
		Name: attacker, Addr: "ws://127.0.0.1:1/spv2", Description: "非门户服务",
		EnrollToken: token, Pubkey: key.pub,
	}); err != nil {
		t.Fatalf("非门户身份不带 portal 标签注册应被受理（正向对照）: %v", err)
	}
	observer := idrtDialAs(t, "idrt-portal-observer", idrtNewKey(t).seed, centerURL)
	before, ok := idrtCardFrom(t, observer, attacker)
	if !ok {
		t.Fatalf("正向对照失败：注册成功后名册里应有 %q", attacker)
	}

	// 2. 同一身份声明 portal 标签（换一个地址，若被受理名册就会变）。
	second := idrtDialAs(t, attacker, key.seed, centerURL)
	_, err = idrtRegisterOn(t, second, attacker, protocol.RegisterPayload{
		Name: attacker, Addr: "ws://127.0.0.1:2/spv2", Description: "想自封门户",
		EnrollToken: token, Pubkey: key.pub, Capabilities: []string{protocol.CapPortal},
	})
	idrtExpectDenied(t, err, "非门户服务在名片上声明 portal 标签", protocol.CapPortal)

	// 3. 名册不变：地址与公钥都还是第一次注册的那份。
	after, ok := idrtCardFrom(t, observer, attacker)
	if !ok {
		t.Fatalf("被拒的自封门户把 %q 从名册里摘掉了", attacker)
	}
	if after.Addr != before.Addr || after.Pubkey != before.Pubkey {
		t.Fatalf("被拒的自封门户改动了名册条目: addr %q→%q pubkey %q→%q",
			before.Addr, after.Addr, before.Pubkey, after.Pubkey)
	}
	for _, tag := range after.Capabilities {
		if tag == protocol.CapPortal {
			t.Fatal("名册里非门户服务的名片出现了 portal 标签")
		}
	}
}

// ---------- 攻击者一侧的密钥与签名连接 ----------

// idrtKey 是一把测试现生成的一次性密钥（攻击者 / 假签发者用，不经过助手）。
type idrtKey struct {
	seed []byte
	pub  string // 32 字节 Ed25519 公钥的无填充 base64url
}

// idrtNewKey 生成一把全新的 Ed25519 密钥对。
func idrtNewKey(t *testing.T) idrtKey {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatalf("生成一次性密钥失败: %v", err)
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return idrtKey{seed: seed, pub: base64.RawURLEncoding.EncodeToString(pub)}
}

// idrtAuthCapture 记下客户端握手时真正发出去的那份 hello.auth（重放用例的原料）。
type idrtAuthCapture struct {
	mu   sync.Mutex
	auth *spv2.HelloAuth
}

func (c *idrtAuthCapture) set(a *spv2.HelloAuth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.auth = a
}

func (c *idrtAuthCapture) get() *spv2.HelloAuth {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auth
}

// idrtSigner 用给定种子为 name 签 hello.auth（actor 必须等于 name：strict 下 from.id
// 就是连接身份，冒充者不能靠改 actor 蒙混）。
func idrtSigner(t *testing.T, name string, seed []byte) spv2.HelloAuthSigner {
	t.Helper()
	return func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("身份 %q 的连接声明的 actor 是 %q：hello.auth.name 必须等于连接身份", name, req.Actor.ID)
		}
		return idrtFreshAuth(name, seed), nil
	}
}

// idrtFreshAuth 生成一份新的 hello.auth（16 字节随机 nonce + 当前 Unix 秒的 ts）。
func idrtFreshAuth(name string, seed []byte) *spv2.HelloAuth {
	nonceRaw := make([]byte, 16)
	if _, err := rand.Read(nonceRaw); err != nil {
		return nil
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := spv2.SignHello(seed, name, nonce, ts)
	if sig == "" {
		return nil
	}
	return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}
}

// idrtDial 用一把不经过助手的密钥建立一条签名连接（不握手；首次收发时握手）。
func idrtDial(t *testing.T, url, name string, signer spv2.HelloAuthSigner) *spv2.Client {
	t.Helper()
	c, err := spv2.Dial(context.Background(), url, spv2.WithHelloAuthSigner(signer))
	if err != nil {
		t.Fatalf("以 %q 身份连接 %s 失败: %v", name, url, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// idrtDialAs 以 name 的登记身份签名连接（种子由调用方给：助手身份用 h.keySeed，
// 攻击者用 idrtNewKey）。握手失败在用例里断言，这里不重试。
func idrtDialAs(t *testing.T, name string, seed []byte, url string) *spv2.Client {
	t.Helper()
	return idrtDial(t, url, name, idrtSigner(t, name, seed))
}

// idrtDialCapturing 同 idrtDialAs，但把发出去的 hello.auth 记进 capture（重放原料）。
func idrtDialCapturing(t *testing.T, name string, seed []byte, url string, capture *idrtAuthCapture) *spv2.Client {
	t.Helper()
	base := idrtSigner(t, name, seed)
	return idrtDial(t, url, name, func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		auth, err := base(req)
		if err == nil {
			capture.set(auth)
		}
		return auth, err
	})
}

// idrtDialReplaying 建一条把给定 hello.auth 原样重发的连接（同一个 nonce / ts / sig）。
func idrtDialReplaying(t *testing.T, name string, auth *spv2.HelloAuth, url string) *spv2.Client {
	t.Helper()
	return idrtDial(t, url, name, func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("重放连接的 actor %q 与 auth.name %q 不符", req.Actor.ID, auth.Name)
		}
		return auth, nil
	})
}

// idrtRegisterOn 在给定连接上以 from 身份发一次 register，返回名册回执与错误。
func idrtRegisterOn(t *testing.T, c *spv2.Client, from string, payload protocol.RegisterPayload) (protocol.RosterPayload, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef("settings-center"), "register", payload)
	if err != nil {
		t.Fatalf("构造 register（%s）调用失败: %v", from, err)
	}
	var roster protocol.RosterPayload
	err = c.CallDecode(ctx, call, &roster)
	return roster, err
}

// ---------- 断言与读数 ----------

// idrtExpectDenied 断言一次调用被 permission_denied 拒绝，并核对拒绝信息点名了该点的东西。
func idrtExpectDenied(t *testing.T, err error, label string, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s：应被拒绝，实际被受理", label)
	}
	if !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("%s：应 permission_denied，实际: %v", label, err)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("%s：拒绝信息应点名 %q（证明拒绝的是它，不是别的原因），实际: %v", label, w, err)
		}
	}
}

// idrtExpectCallDenied 是 idrtExpectDenied 的 callResult 版本。
func idrtExpectCallDenied(t *testing.T, rp callResult, label string, want ...string) {
	t.Helper()
	if rp.OK {
		t.Fatalf("%s：应被拒绝，实际被受理", label)
	}
	if !strings.Contains(rp.Error, spv2.CodePermissionDenied) {
		t.Fatalf("%s：应 permission_denied，实际: %s", label, rp.Error)
	}
	for _, w := range want {
		if !strings.Contains(rp.Error, w) {
			t.Fatalf("%s：拒绝信息应点名 %q（证明拒绝的是它，不是别的原因），实际: %s", label, w, rp.Error)
		}
	}
}

// idrtCard 从助手观察到的名册里取一个条目。
func idrtCard(t *testing.T, h *authHarness, name string) (protocol.ServiceCard, bool) {
	t.Helper()
	roster, err := h.rosterCall(t)
	if err != nil {
		t.Fatalf("读取名册失败: %v", err)
	}
	card, ok := idrtFindCard(roster, name)
	return card, ok
}

// idrtCardFrom 从给定观察者连接读名册再取条目（第 6 条自己起的栈用）。
func idrtCardFrom(t *testing.T, observer *spv2.Client, name string) (protocol.ServiceCard, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("idrt-portal-observer"),
		spv2.ServiceRef("settings-center"), "roster", nil)
	if err != nil {
		t.Fatalf("构造 roster 调用失败: %v", err)
	}
	resp, err := observer.Call(ctx, call)
	if err != nil {
		t.Fatalf("读取名册失败: %v", err)
	}
	var roster protocol.RosterPayload
	if err := protocol.DecodeRaw(resp.Body, &roster); err != nil {
		t.Fatalf("名册回执无法解码: %v", err)
	}
	card, ok := idrtFindCard(roster, name)
	return card, ok
}

// idrtFindCard 在名册里按名字找条目。
func idrtFindCard(roster protocol.RosterPayload, name string) (protocol.ServiceCard, bool) {
	for _, card := range roster.Services {
		if card.Name == name {
			return card, true
		}
	}
	return protocol.ServiceCard{}, false
}

// idrtSettingValue 读一个设置项的当前值（读设置不要求能力，入口身份即可）。
func idrtSettingValue(t *testing.T, c *spv2.Client, from, service, key string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef("settings-center"),
		"list_settings", protocol.SettingsListPayload{Service: service})
	if err != nil {
		t.Fatalf("构造 list_settings 调用失败: %v", err)
	}
	resp, err := c.Call(ctx, call)
	if err != nil {
		t.Fatalf("list_settings 失败: %v", err)
	}
	var out protocol.SettingsResult
	if err := protocol.DecodeRaw(resp.Body, &out); err != nil {
		t.Fatalf("list_settings 回执无法解码: %v", err)
	}
	return findServiceSetting(t, out, service, key).Value
}

// idrtApprovalPending 读审批服务当前的待审条数（capabilities 不要求能力）。
func idrtApprovalPending(t *testing.T, c *spv2.Client, from string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef("approval"),
		"capabilities", map[string]any{})
	if err != nil {
		t.Fatalf("构造 approval.capabilities 调用失败: %v", err)
	}
	resp, err := c.Call(ctx, call)
	if err != nil {
		t.Fatalf("approval.capabilities 失败: %v", err)
	}
	var out struct {
		Pending int `msgpack:"pending"`
	}
	if err := protocol.DecodeRaw(resp.Body, &out); err != nil {
		t.Fatalf("approval.capabilities 回执无法解码: %v", err)
	}
	return out.Pending
}

// idrtConversationHasContent 只读会话库，判断某会话里有没有指定正文的记录。
func idrtConversationHasContent(t *testing.T, db *sql.DB, conversation, content string) bool {
	t.Helper()
	return redTeamCount(t, db,
		`SELECT COUNT(*) FROM messages WHERE conversation_id = ? AND content = ?`, conversation, content) > 0
}

// ---------- 令牌构造 ----------

// idrtClaims 造一份令牌载荷（V=1、jti 随机）。
func idrtClaims(iss, sub, role string, caps []string, exp time.Time) protocol.CapabilityClaims {
	return protocol.CapabilityClaims{
		V: 1, Iss: iss, Sub: sub, Role: role, Caps: caps,
		Exp: exp.Unix(), Jti: "jti-idrt-" + spv2.NewID(),
	}
}

// idrtSignToken 用给定种子签发一条令牌。
func idrtSignToken(t *testing.T, seed []byte, claims protocol.CapabilityClaims) string {
	t.Helper()
	token, err := protocol.SignCapability(seed, claims)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}
	return token
}

// idrtTamperSub 改掉令牌载荷里的一个字符串（签名不动）：验签必然失败，载荷仍是合法 JSON
// （否则拒绝原因会变成「不是合法 JSON」，说不清是不是验签拒的）。
func idrtTamperSub(t *testing.T, token, oldSub, newSub string) string {
	t.Helper()
	payloadText, sigText, ok := strings.Cut(token, ".")
	if !ok {
		t.Fatalf("令牌格式非法（没有分隔符）: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		t.Fatalf("令牌载荷不是无填充 base64url: %v", err)
	}
	tampered := strings.Replace(string(raw), oldSub, newSub, 1)
	if tampered == string(raw) {
		t.Fatalf("篡改没有命中载荷里的 %q", oldSub)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(tampered)) + "." + sigText
}

// idrtRunFrame 构造一帧 shell.run 派发：call_id / report_to / idempotency_key 由用例给。
// （拒绝会被 spv2 的幂等缓存按“from+method+幂等键”记住，所以正向对照必须换一个键。）
func idrtRunFrame(t *testing.T, work, from, callID, idemKey string, reportTo *spv2.Ref, command, token string) spv2.Frame {
	t.Helper()
	f, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("shell"), "run",
		protocol.ShellRunPayload{Command: command})
	if err != nil {
		t.Fatalf("构造 shell.run 帧失败: %v", err)
	}
	f.CallID = callID
	f.ReportTo = reportTo
	f.Cap = token
	f.IdempotencyKey = idemKey
	if err := f.Validate(); err != nil {
		t.Fatalf("构造的派发帧不合法: %v", err)
	}
	return f
}
