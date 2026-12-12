package session

// 会话 / 任务读接口与管理接口的归属鉴权测试（第二步出口标准第 4 条）。
//
// 三种口径各验允许与拒绝：
//   - 带已登记 work（reasoner）：只能访问该 work 绑定的 conversation_id / task_id；
//   - 门户 trace（未登记 work）：按会话 entry 归属隔离（frontend / qq 互不可读写）；
//   - 匿名：一律拒绝。
//
// 每条拒绝路径都断言零副作用：messages / tasks / conversations 的行数与目标行内容不变。

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// convAuthzFixture 是归属测试的最小世界：两个入口各一个会话 + 任务 + 已登记 work，
// 外加一个无 entry 的旧会话。
// 第四步 B4：权限只来自账本事实——alice 是两条 work 的 owner；自称 runtime / owner 的
// 陌生身份（runtimeC / intruderAg）没有任何权限。
type convAuthzFixture struct {
	taskWeb string
	taskQQ  string
}

var (
	portalWeb  = testCaller("trace-web", spv2.ServiceRef("frontend"))
	portalQQ   = testCaller("trace-qq", spv2.ServiceRef("qq"))
	agentWeb   = testCaller("w-web", spv2.AgentRef("reasoner-web"))
	agentQQ    = testCaller("w-qq", spv2.AgentRef("reasoner-qq"))
	anonConv   = testCaller("trace-web", spv2.Ref{Kind: "service"})
	ownerConv  = testCaller("trace-owner", spv2.HumanRef("alice"))
	runtimeC   = testCaller("trace-rt", spv2.AgentRef("ops").WithAuthority(spv2.AuthorityRuntime))
	intruderAg = testCaller("w-web", spv2.AgentRef("mallory"))
)

func newConvAuthzServer(t *testing.T) (*Server, *store.Store, convAuthzFixture) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, c := range []struct{ id, title, entry string }{
		{"conv-web", "web 会话", "frontend"},
		{"conv-qq", "qq 会话", "qq"},
		{"conv-legacy", "", ""},
	} {
		if err := st.EnsureConversation(c.id, c.title, c.entry); err != nil {
			t.Fatal(err)
		}
	}
	tw, err := st.OpenTask("conv-web", "web 任务")
	if err != nil {
		t.Fatal(err)
	}
	tq, err := st.OpenTask("conv-qq", "qq 任务")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Append("conv-web", "user", "web 的记录"); err != nil {
		t.Fatal(err)
	}
	if err := st.Append("conv-qq", "user", "qq 的记录"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, w := range []struct {
		id, agent, entry, task string
	}{
		{"w-web", "reasoner-web", "frontend", tw.ID},
		{"w-qq", "reasoner-qq", "qq", tq.ID},
	} {
		if _, err := st.EnsureWork(ctx, spv2.Work{
			ID: w.id, Root: w.id, Class: spv2.ClassRequest,
			Owner: spv2.HumanRef("alice"), Agent: spv2.AgentRef(w.agent),
			Entry: spv2.ServiceRef(w.entry), Status: spv2.WorkRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.LinkWorkTask(ctx, w.id, w.task); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{cfg: Config{Store: st}, logger: log.New(io.Discard, "", 0)}, st,
		convAuthzFixture{taskWeb: tw.ID, taskQQ: tq.ID}
}

// convAuthzCounts 抓三张表的行数快照：拒绝路径必须一行不多、一行不改。
func convAuthzCounts(t *testing.T, st *store.Store) (msgs, tasks, convs int) {
	t.Helper()
	for _, q := range []struct {
		sql string
		dst *int
	}{
		{`SELECT COUNT(*) FROM messages`, &msgs},
		{`SELECT COUNT(*) FROM tasks`, &tasks},
		{`SELECT COUNT(*) FROM conversations`, &convs},
	} {
		if err := st.DB().QueryRow(q.sql).Scan(q.dst); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func assertConvAuthzCounts(t *testing.T, st *store.Store, msgs, tasks, convs int) {
	t.Helper()
	m, k, c := convAuthzCounts(t, st)
	if m != msgs || k != tasks || c != convs {
		t.Fatalf("拒绝路径必须零副作用：messages %d→%d tasks %d→%d conversations %d→%d",
			msgs, m, tasks, k, convs, c)
	}
}

func expectDenied(t *testing.T, err error, label string) {
	t.Helper()
	if !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("%s 应 permission_denied，实际: %v", label, err)
	}
}

// TestConvAuthzHistory：history 的三种口径 + 任务过滤绑定 + 零副作用。
func TestConvAuthzHistory(t *testing.T) {
	s, st, fx := newConvAuthzServer(t)
	body := entryPayload(t, payloads.HistoryPayload{ConversationID: "conv-web", AllTasks: true})

	// 允许：本入口门户、绑定 work 的 agent、work 的账本 owner（alice）。
	for _, c := range []caller{portalWeb, agentWeb, ownerConv} {
		out, err := s.history(body, c)
		if err != nil {
			t.Fatalf("有权身份读 history 失败（%+v）: %v", c.from, err)
		}
		res := out.(payloads.HistoryResult)
		if len(res.Messages) != 1 || res.Messages[0].Content != "web 的记录" {
			t.Fatalf("history 应带回本会话记录: %+v", res.Messages)
		}
	}

	m, k, c := convAuthzCounts(t, st)
	for _, tc := range []struct {
		name string
		c    caller
		cid  string
	}{
		{"跨入口门户", portalQQ, "conv-web"},
		{"work 与会话不匹配", agentWeb, "conv-qq"},
		{"别的 work 的 agent", agentQQ, "conv-web"},
		{"匿名", anonConv, "conv-web"},
		{"无 entry 旧会话", portalWeb, "conv-legacy"},
		{"冒充 work 参与者", intruderAg, "conv-web"},
		{"自称 runtime 的陌生身份", runtimeC, "conv-web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := entryPayload(t, payloads.HistoryPayload{ConversationID: tc.cid, AllTasks: true})
			_, err := s.history(b, tc.c)
			expectDenied(t, err, tc.name)
			assertConvAuthzCounts(t, st, m, k, c)
		})
	}

	// 任务过滤绑定：带 work 的调用方给别的任务 id 必须拒绝，且零副作用。
	cross := entryPayload(t, payloads.HistoryPayload{ConversationID: "conv-web", TaskID: fx.taskQQ})
	_, err := s.history(cross, agentWeb)
	expectDenied(t, err, "work 绑定外的 task_id")
	assertConvAuthzCounts(t, st, m, k, c)
	own := entryPayload(t, payloads.HistoryPayload{ConversationID: "conv-web", TaskID: fx.taskWeb})
	if _, err := s.history(own, agentWeb); err != nil {
		t.Fatalf("work 绑定的 task_id 应可读: %v", err)
	}
	// 门户路径的跨会话 task_id 带不出记录（History 同时按 conversation_id 过滤）。
	out, err := s.history(cross, portalWeb)
	if err != nil {
		t.Fatalf("门户带跨会话 task_id 应回空而不是报错: %v", err)
	}
	if res := out.(payloads.HistoryResult); len(res.Messages) != 0 {
		t.Fatalf("跨会话 task_id 不得带出记录: %+v", res.Messages)
	}
}

// TestConvAuthzList：conversation_list 只列账本事实允许的会话
// （本入口的会话，或自己是其中某条 work 的 agent / owner / entry）；匿名拒绝。
func TestConvAuthzList(t *testing.T) {
	s, _, _ := newConvAuthzServer(t)
	body := entryPayload(t, payloads.ConversationListPayload{IncludeArchived: true})

	for _, tc := range []struct {
		c    caller
		want []string
	}{
		{portalWeb, []string{"conv-web"}},
		{portalQQ, []string{"conv-qq"}},
		// alice 是两条 work 的 owner：看得到它们的会话；无 entry 的旧会话没有账本依据，看不到。
		{ownerConv, []string{"conv-web", "conv-qq"}},
		// 自称 runtime 的陌生身份看不到任何会话（不再有「runtime 可看全部」）。
		{runtimeC, nil},
	} {
		out, err := s.conversationList(body, tc.c)
		if err != nil {
			t.Fatalf("%s 列表失败: %v", tc.c.from.ID, err)
		}
		got := map[string]bool{}
		for _, conv := range out.(payloads.ConversationListResult).Conversations {
			got[conv.ID] = true
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%s 应只见 %v，实际 %v", tc.c.from.ID, tc.want, got)
		}
		for _, id := range tc.want {
			if !got[id] {
				t.Fatalf("%s 缺会话 %s: %v", tc.c.from.ID, id, got)
			}
		}
	}
	if _, err := s.conversationList(body, anonConv); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("匿名 conversation_list 应 permission_denied: %v", err)
	}
}

// TestConvAuthzRenameArchive：改名 / 归档跨入口拒绝且目标行不变；本入口与绑定 work 放行。
func TestConvAuthzRenameArchive(t *testing.T) {
	s, st, _ := newConvAuthzServer(t)
	rename := entryPayload(t, payloads.ConversationRenamePayload{ID: "conv-web", Title: "被改的名"})
	archive := entryPayload(t, payloads.ConversationArchivePayload{ID: "conv-web", Archived: true})
	m, k, c := convAuthzCounts(t, st)

	for _, tc := range []struct {
		name   string
		c      caller
		body   []byte
		rename bool
	}{
		{"rename 跨入口", portalQQ, rename, true},
		{"rename 匿名", anonConv, rename, true},
		{"rename 别的 work", agentQQ, rename, true},
		{"archive 跨入口", portalQQ, archive, false},
		{"archive 匿名", anonConv, archive, false},
		{"archive 别的 work", agentQQ, archive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.rename {
				_, err = s.conversationRename(tc.body, tc.c)
			} else {
				_, err = s.conversationArchive(tc.body, tc.c)
			}
			expectDenied(t, err, tc.name)
			conv, cerr := st.ConversationByID("conv-web")
			if cerr != nil {
				t.Fatal(cerr)
			}
			if conv.Title != "web 会话" || conv.Status != store.ConversationActive || conv.Entry != "frontend" {
				t.Fatalf("拒绝后会话行必须原样: %+v", conv)
			}
			assertConvAuthzCounts(t, st, m, k, c)
		})
	}

	// 允许路径：本入口门户改名；绑定 work 的 agent 归档。
	if _, err := s.conversationRename(rename, portalWeb); err != nil {
		t.Fatalf("本入口改名应成功: %v", err)
	}
	if conv, _ := st.ConversationByID("conv-web"); conv.Title != "被改的名" {
		t.Fatalf("改名未生效: %+v", conv)
	}
	if _, err := s.conversationArchive(archive, agentWeb); err != nil {
		t.Fatalf("绑定 work 的 agent 归档应成功: %v", err)
	}
	if conv, _ := st.ConversationByID("conv-web"); conv.Status != store.ConversationArchived {
		t.Fatalf("归档未生效: %+v", conv)
	}
}

// TestConvAuthzOpen：新建 entry 取调用方；已有 entry 不可被别的入口改写；跨入口拒绝零建行。
func TestConvAuthzOpen(t *testing.T) {
	s, st, _ := newConvAuthzServer(t)

	// 新建：entry 取调用方（即使会话号前缀是别的入口也拒绝）。
	out, err := s.conversationOpen(entryPayload(t, protocol.ConversationOpenPayload{ID: "plain-new"}), portalWeb)
	if err != nil {
		t.Fatalf("本入口新建应成功: %v", err)
	}
	if conv := out.(payloads.ConversationResult).Conversation; conv.Entry != "frontend" {
		t.Fatalf("新建会话 entry 应取调用方: %+v", conv)
	}
	for _, tc := range []struct {
		name string
		c    caller
		p    protocol.ConversationOpenPayload
	}{
		{"替别的入口建会话", portalWeb, protocol.ConversationOpenPayload{ID: "plain-x", Entry: "qq"}},
		{"别的入口前缀", portalWeb, protocol.ConversationOpenPayload{ID: "qq:new"}},
		{"匿名", anonConv, protocol.ConversationOpenPayload{ID: "plain-y"}},
		{"跨入口打开已有会话", portalQQ, protocol.ConversationOpenPayload{ID: "conv-web"}},
		{"改写已有入口", portalWeb, protocol.ConversationOpenPayload{ID: "conv-web", Entry: "qq"}},
		{"work 与会话不匹配", agentWeb, protocol.ConversationOpenPayload{ID: "conv-qq"}},
		// 第四步 B4：任何身份都不能替别的入口建会话（不再有 owner 代建通道）。
		{"owner 替入口建会话", ownerConv, protocol.ConversationOpenPayload{ID: "qq:owner-made", Entry: "qq"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeM, beforeK, beforeC := convAuthzCounts(t, st)
			_, err := s.conversationOpen(entryPayload(t, tc.p), tc.c)
			expectDenied(t, err, tc.name)
			assertConvAuthzCounts(t, st, beforeM, beforeK, beforeC)
			if conv, err := st.ConversationByID("conv-web"); err != nil || conv.Entry != "frontend" {
				t.Fatalf("已有会话 entry 不得被改写: %+v err=%v", conv, err)
			}
		})
	}

	// 幂等打开自己的会话：entry 不变。
	if _, err := s.conversationOpen(entryPayload(t, protocol.ConversationOpenPayload{ID: "conv-web"}), portalWeb); err != nil {
		t.Fatalf("幂等打开本入口会话应成功: %v", err)
	}
	if conv, _ := st.ConversationByID("conv-web"); conv.Entry != "frontend" {
		t.Fatalf("幂等打开不得改 entry: %+v", conv)
	}
	// 替别的入口建会话一律拒绝，且零建行（第四步 B4：只看账本事实）。
	if _, err := s.conversationOpen(entryPayload(t, protocol.ConversationOpenPayload{ID: "qq:owner-made", Entry: "qq"}), ownerConv); err == nil {
		t.Fatal("owner 也不能替别的入口建会话")
	}
	if _, err := st.ConversationByID("qq:owner-made"); err == nil {
		t.Fatal("被拒的建会话不得留下会话行")
	}
	// 绑定 work 的 agent 打开自己的会话：放行。
	if _, err := s.conversationOpen(entryPayload(t, protocol.ConversationOpenPayload{ID: "conv-web"}), agentWeb); err != nil {
		t.Fatalf("绑定 work 打开本会话应成功: %v", err)
	}
}

// TestConvAuthzTaskRead：task_current / task_list 的口径与零副作用。
func TestConvAuthzTaskRead(t *testing.T) {
	s, st, fx := newConvAuthzServer(t)
	cur := entryPayload(t, payloads.TaskCurrentPayload{ConversationID: "conv-web"})
	list := entryPayload(t, payloads.TaskListPayload{ConversationID: "conv-web"})
	m, k, c := convAuthzCounts(t, st)

	out, err := s.taskCurrent(cur, portalWeb)
	if err != nil {
		t.Fatalf("本入口 task_current 失败: %v", err)
	}
	if task := out.(payloads.TaskResult).Task; task == nil || task.ID != fx.taskWeb {
		t.Fatalf("当前任务不符: %+v", task)
	}
	if _, err := s.taskList(list, agentWeb); err != nil {
		t.Fatalf("绑定 work task_list 失败: %v", err)
	}
	for _, tc := range []struct {
		name string
		c    caller
		body []byte
		cur  bool
	}{
		{"current 跨入口", portalQQ, cur, true},
		{"current 匿名", anonConv, cur, true},
		{"current work 不匹配", agentQQ, cur, true},
		{"list 跨入口", portalQQ, list, false},
		{"list 匿名", anonConv, list, false},
		{"list work 不匹配", agentQQ, list, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.cur {
				_, err = s.taskCurrent(tc.body, tc.c)
			} else {
				_, err = s.taskList(tc.body, tc.c)
			}
			expectDenied(t, err, tc.name)
			assertConvAuthzCounts(t, st, m, k, c)
		})
	}
}

// TestConvAuthzTaskWrite：task_open / finish / resume / rename 的拒绝路径零副作用。
func TestConvAuthzTaskWrite(t *testing.T) {
	s, st, fx := newConvAuthzServer(t)
	open := entryPayload(t, payloads.TaskOpenPayload{ConversationID: "conv-web", Name: "越权任务"})
	finish := entryPayload(t, protocol.TaskFinishPayload{TaskID: fx.taskWeb, Name: "越权完结"})
	resume := entryPayload(t, payloads.TaskResumePayload{TaskID: fx.taskWeb})
	rename := entryPayload(t, protocol.TaskRenamePayload{TaskID: fx.taskWeb, Name: "越权改名"})
	m, k, c := convAuthzCounts(t, st)
	before, err := st.TaskByID(fx.taskWeb)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		c    caller
		body []byte
		run  func([]byte, caller) (any, error)
	}{
		{"open 跨入口", portalQQ, open, s.taskOpen},
		{"open 匿名", anonConv, open, s.taskOpen},
		{"open work 不匹配", agentWeb, entryPayload(t, payloads.TaskOpenPayload{ConversationID: "conv-qq"}), s.taskOpen},
		{"finish 跨入口", portalQQ, finish, s.taskFinish},
		{"finish 匿名", anonConv, finish, s.taskFinish},
		{"finish 别的 work", agentQQ, finish, s.taskFinish},
		{"resume 跨入口", portalQQ, resume, s.taskResume},
		{"resume 匿名", anonConv, resume, s.taskResume},
		{"rename 跨入口", portalQQ, rename, s.taskRename},
		{"rename 匿名", anonConv, rename, s.taskRename},
		{"rename 别的 work", agentQQ, rename, s.taskRename},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.run(tc.body, tc.c)
			expectDenied(t, err, tc.name)
			after, aerr := st.TaskByID(fx.taskWeb)
			if aerr != nil {
				t.Fatal(aerr)
			}
			if after != before {
				t.Fatalf("拒绝后任务行必须原样: %+v → %+v", before, after)
			}
			assertConvAuthzCounts(t, st, m, k, c)
		})
	}

	// 允许路径：本入口改 / 恢复；绑定 work 的 agent 完结自己的任务；完结后本入口再开新任务
	// （同一会话最多一个 active，先完结再开）。
	if _, err := s.taskRename(rename, portalWeb); err != nil {
		t.Fatalf("本入口 task_rename 应成功: %v", err)
	}
	if _, err := s.taskResume(resume, portalWeb); err != nil {
		t.Fatalf("本入口 task_resume 应成功: %v", err)
	}
	if _, err := s.taskFinish(finish, agentWeb); err != nil {
		t.Fatalf("绑定 work task_finish 应成功: %v", err)
	}
	if task, _ := st.TaskByID(fx.taskWeb); task.Status != store.TaskDone || task.Name != "越权完结" {
		t.Fatalf("完结未生效: %+v", task)
	}
	if _, err := s.taskOpen(open, portalWeb); err != nil {
		t.Fatalf("本入口 task_open 应成功: %v", err)
	}

	// 新会话上开任务：会话行以调用方为 entry 建出来。
	fresh := entryPayload(t, payloads.TaskOpenPayload{ConversationID: "frontend:fresh", Name: "新会话任务"})
	if _, err := s.taskOpen(fresh, portalWeb); err != nil {
		t.Fatalf("新会话 task_open 应成功: %v", err)
	}
	if conv, err := st.ConversationByID("frontend:fresh"); err != nil || conv.Entry != "frontend" {
		t.Fatalf("新会话 entry 应取调用方: %+v err=%v", conv, err)
	}

	// 未知任务：显式 not_found（不是 permission_denied，也不悄悄建）。
	_, err = s.taskFinish(entryPayload(t, protocol.TaskFinishPayload{TaskID: "ghost"}), portalWeb)
	if !spv2.IsCode(err, spv2.CodeNotFound) {
		t.Fatalf("未知任务应 not_found: %v", err)
	}
}

// TestConvAuthzMessageAckNack：ack/nack 归属原语——本 work 放行，跨 work / 匿名拒绝。
func TestConvAuthzMessageAckNack(t *testing.T) {
	s, st, _ := newConvAuthzServer(t)
	ctx := context.Background()
	msg, err := st.PostWorkMessage(ctx, "w-qq", spv2.ServiceRef("frontend"), spv2.AgentRef("reasoner-qq"), "message", "给 qq 的 agent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimWorkMessage(ctx, "w-qq", "agent", "reasoner-qq", time.Minute); err != nil {
		t.Fatal(err)
	}

	if err := s.authorizeMessageAckNack(ctx, msg.ID, "message_ack", agentQQ); err != nil {
		t.Fatalf("消息所属 work 的 agent 应可 ack: %v", err)
	}
	for _, tc := range []struct {
		name string
		c    caller
	}{
		{"别的 work 的 agent", agentWeb},
		{"匿名", anonConv},
		{"入口身份但帧头 work 不符", portalQQ},
		{"冒充者", intruderAg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := s.authorizeMessageAckNack(ctx, msg.ID, "message_ack", tc.c)
			expectDenied(t, err, tc.name)
			got, gerr := st.GetWorkMessage(ctx, msg.ID)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if got.State != store.WorkMsgClaimed || got.Attempts != 1 {
				t.Fatalf("拒绝后消息状态必须原样: %+v", got)
			}
		})
	}
	// 账本 owner 通道保留（alice 是 w-qq 的 owner）；自称 runtime 的陌生身份不放行。
	if err := s.authorizeMessageAckNack(ctx, msg.ID, "message_nack", ownerConv); err != nil {
		t.Fatalf("work 的账本 owner 应可 nack: %v", err)
	}
	if err := s.authorizeMessageAckNack(ctx, msg.ID, "message_nack", runtimeC); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("自称 runtime 但不是该 work 的 agent / owner / 入口应拒绝: %v", err)
	}
	// 未知消息：not_found。
	if err := s.authorizeMessageAckNack(ctx, "ghost-msg", "message_ack", agentQQ); !spv2.IsCode(err, spv2.CodeNotFound) {
		t.Fatalf("未知消息应 not_found: %v", err)
	}
}

// TestConvAuthzInternalPrimitives：内部面原语——匿名拒绝；只有服务身份可用
// （帧里自称 owner / runtime 都不构成权限，第四步 B4）；
// 名册闸门的服务级验证在 tests/authz_internal_test.go（真名册）。
func TestConvAuthzInternalPrimitives(t *testing.T) {
	s, _, _ := newConvAuthzServer(t)
	for _, op := range []string{"staged_pending", "staged_mark", "staged_retry", "work_sweep"} {
		if err := s.authorizeInternal(op, "service", ""); !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("%s 匿名应 permission_denied: %v", op, err)
		}
		if err := s.authorizeInternal(op, "service", "experience"); err != nil {
			t.Fatalf("%s 无名册（裸 Server）服务身份应放行: %v", op, err)
		}
		if err := s.authorizeInternal(op, "agent", "reasoner"); !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("%s 非服务身份应拒绝: %v", op, err)
		}
		if err := s.authorizeInternal(op, "human", "alice"); !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("%s 人类身份应拒绝（内部面只对服务开放）: %v", op, err)
		}
		if err := s.authorizeInternal(op, "agent", "ops"); !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("%s 自称 runtime 的 agent 应拒绝: %v", op, err)
		}
	}
	if err := s.authorizeSettingsSchema("settings_schema", "service", ""); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("settings_schema 匿名应拒绝: %v", err)
	}
	if err := s.authorizeSettingsSchema("settings_schema", "service", "memory"); err != nil {
		t.Fatalf("settings_schema 服务身份应放行: %v", err)
	}
	if err := s.authorizeSettingsSchema("settings_schema", "agent", "reasoner"); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("settings_schema 非服务身份应拒绝: %v", err)
	}
	if err := s.authorizeSettingsSchema("settings_schema", "human", "owner"); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("settings_schema 人类身份应拒绝: %v", err)
	}
}
