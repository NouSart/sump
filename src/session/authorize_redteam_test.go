package session

// 第四步 B4 的红队断言（包内、真 SQLite、直调共享实现）：
// 帧里自带的 authority 不构成任何权限——非 agent / owner / entry 的调用方即使自称
// runtime 或 owner，对 work 域与会话域的读写一律 permission_denied，且零副作用。
// 身份只来自 caller.id（生产里 = 骨架 service.Caller 给的连接身份）。

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// redTeamStore 开一个临时会话库（红队用例各自独立）。
func redTeamStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// countRows 数一张表的行数（零副作用断言）。
func countRows(t *testing.T, s *Server, table string) int {
	t.Helper()
	var n int
	if err := s.cfg.Store.DB().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("数 %s 行数: %v", table, err)
	}
	return n
}

// redTeamServer 准备两条 work（agent 分别是 reasoner-a / reasoner-b，owner 分别是
// alice / bob，entry 都是 frontend），各有会话与任务。
func redTeamServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	st := redTeamStore(t)
	ctx := context.Background()
	ids := map[string]string{}
	for _, fx := range []struct{ work, agent, owner, conv string }{
		{"w-alice", "reasoner-a", "alice", "conv-alice"},
		{"w-bob", "reasoner-b", "bob", "conv-bob"},
	} {
		if err := st.EnsureConversation(fx.conv, fx.work+" 的会话", "frontend"); err != nil {
			t.Fatal(err)
		}
		task, err := st.OpenTask(fx.conv, fx.work+" 的任务")
		if err != nil {
			t.Fatal(err)
		}
		ids[fx.work] = task.ID
		if _, err := st.EnsureWork(ctx, spv2.Work{
			ID: fx.work, Root: fx.work, Class: spv2.ClassRequest,
			Owner: spv2.HumanRef(fx.owner), Agent: spv2.AgentRef(fx.agent),
			Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.LinkWorkTask(ctx, fx.work, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Append("conv-alice", "user", "alice 的记录"); err != nil {
		t.Fatal(err)
	}
	if err := st.Append("conv-bob", "user", "bob 的记录"); err != nil {
		t.Fatal(err)
	}
	return &Server{cfg: Config{Store: st}, logger: log.New(io.Discard, "", 0)}, ids["w-alice"], ids["w-bob"]
}

// TestRedTeamSelfClaimedAuthorityDenied：自称 runtime / owner 的陌生身份在 work 域与
// 会话域的读写全部被拒，且零副作用（行数不变、目标行不变）。
func TestRedTeamSelfClaimedAuthorityDenied(t *testing.T) {
	s, taskAlice, _ := redTeamServer(t)
	ctx := context.Background()
	sb := s.cfg.Store

	msgsBefore := countRows(t, s, "messages")
	tasksBefore := countRows(t, s, "tasks")
	convsBefore := countRows(t, s, "conversations")
	aliceConv, err := sb.ConversationByID("conv-alice")
	if err != nil {
		t.Fatal(err)
	}

	// 四种自称：runtime 的陌生 agent / owner 的陌生人类 / 帧头自称账本 owner 但身份不符 /
	// 匿名（自称 runtime）。work 域用「帧头 work == 目标 work」的调用，会话域用未登记的
	// 门户 trace——两条路径上都只剩「身份是否属于该 work / 该会话」这一道判定。
	attackers := []struct {
		name string
		id   string
		from spv2.Ref
	}{
		{"自称 runtime 的陌生 agent", "mallory",
			spv2.AgentRef("mallory").WithAuthority(spv2.AuthorityRuntime)},
		{"自称 owner 的陌生人类", "mallory", spv2.HumanRef("mallory")},
		{"帧头自称 bob（账本 owner）但身份是 mallory", "mallory", spv2.HumanRef("bob")},
		{"匿名（自称 runtime）", "",
			spv2.AgentRef("").WithAuthority(spv2.AuthorityRuntime)},
		{"别的 work 的 agent（声东击西）", "reasoner-b", spv2.AgentRef("reasoner-b")},
	}

	deny := func(t *testing.T, label string, err error) {
		t.Helper()
		if !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("%s 应 permission_denied，实际: %v", label, err)
		}
	}

	for _, atk := range attackers {
		t.Run(atk.name, func(t *testing.T) {
			// work 域读写：帧头 work == 目标 work（w-alice），身份不属于它。
			workAtk := caller{work: "w-alice", from: atk.from, id: atk.id}
			_, err := s.store(entryPayload(t, protocol.StorePayload{
				ConversationID: "conv-alice", Work: "w-alice", Role: "user",
				Content: "红队：冒充写入", ClientItemID: "ci-redteam-" + spv2.NewID(),
			}), workAtk)
			deny(t, "store 跨 work", err)

			_, err = s.contextBase(ctx, entryPayload(t, protocol.ContextRequest{
				Work: "w-alice", Trigger: protocol.Trigger{Kind: "user", Item: "1"},
			}), workAtk)
			deny(t, "context 跨 work", err)

			_, err = s.triggerComplete(ctx, entryPayload(t, protocol.TriggerCompletePayload{
				Work: "w-alice", Trigger: protocol.Trigger{Kind: "user", Item: "1"},
			}), workAtk)
			deny(t, "trigger_complete 跨 work", err)

			_, err = s.openCall(ctx, entryPayload(t, protocol.CallOpenPayload{
				Work: "w-alice", Service: "shell", Action: "run",
			}), workAtk)
			deny(t, "call_open 跨 work", err)

			// 会话域读写：未登记的门户 trace + alice 的会话（只剩入口 / work 成员判定）。
			traceAtk := caller{work: "trace-atk", from: atk.from, id: atk.id}
			_, err = s.history(entryPayload(t, payloads.HistoryPayload{
				ConversationID: "conv-alice", AllTasks: true,
			}), traceAtk)
			deny(t, "history 跨会话", err)

			_, err = s.taskList(entryPayload(t, payloads.TaskListPayload{ConversationID: "conv-alice"}), traceAtk)
			deny(t, "task_list 跨会话", err)

			_, err = s.taskCurrent(entryPayload(t, payloads.TaskCurrentPayload{ConversationID: "conv-alice"}), traceAtk)
			deny(t, "task_current 跨会话", err)

			_, err = s.taskRename(entryPayload(t, protocol.TaskRenamePayload{TaskID: taskAlice, Name: "被改的名"}), traceAtk)
			deny(t, "task_rename 跨会话", err)

			_, err = s.conversationRename(entryPayload(t, payloads.ConversationRenamePayload{
				ID: "conv-alice", Title: "被改的名",
			}), traceAtk)
			deny(t, "conversation_rename 跨入口", err)

			_, err = s.conversationArchive(entryPayload(t, payloads.ConversationArchivePayload{
				ID: "conv-alice", Archived: true,
			}), traceAtk)
			deny(t, "conversation_archive 跨入口", err)
		})
	}

	// 零副作用：行数不变，目标会话行与 alice 的任务行原样。
	if n := countRows(t, s, "messages"); n != msgsBefore {
		t.Fatalf("越权读写不得改 messages 行数: %d → %d", msgsBefore, n)
	}
	if n := countRows(t, s, "tasks"); n != tasksBefore {
		t.Fatalf("越权读写不得改 tasks 行数: %d → %d", tasksBefore, n)
	}
	if n := countRows(t, s, "conversations"); n != convsBefore {
		t.Fatalf("越权读写不得改 conversations 行数: %d → %d", convsBefore, n)
	}
	if now, err := sb.ConversationByID("conv-alice"); err != nil || now != aliceConv {
		t.Fatalf("越权拒绝后会话行必须原样: %+v err=%v", now, err)
	}
}

// TestRedTeamConversationListOnlyOwn：conversation_list 只回账本事实允许的会话，
// 自称 owner / runtime 都拿不到别人的会话。
func TestRedTeamConversationListOnlyOwn(t *testing.T) {
	s, _, _ := redTeamServer(t)
	body := entryPayload(t, payloads.ConversationListPayload{IncludeArchived: true})

	for _, tc := range []struct {
		name string
		c    caller
		want []string
	}{
		{"自称 owner 的陌生身份", caller{
			work: "trace-x", from: spv2.HumanRef("mallory"), id: "mallory",
		}, nil},
		{"自称 runtime 的陌生身份", caller{
			work: "trace-x",
			from: spv2.AgentRef("mallory").WithAuthority(spv2.AuthorityRuntime),
			id:   "mallory",
		}, nil},
		{"work 的 agent 只看到自己那条", caller{
			work: "w-bob", from: spv2.AgentRef("reasoner-b"), id: "reasoner-b",
		}, []string{"conv-bob"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := s.conversationList(body, tc.c)
			if err != nil {
				t.Fatalf("conversation_list 失败: %v", err)
			}
			got := map[string]bool{}
			for _, conv := range out.(payloads.ConversationListResult).Conversations {
				got[conv.ID] = true
			}
			if len(got) != len(tc.want) {
				t.Fatalf("应只见 %v，实际 %v", tc.want, got)
			}
			for _, id := range tc.want {
				if !got[id] {
					t.Fatalf("缺会话 %s: %v", id, got)
				}
			}
		})
	}
}

// TestRedTeamConversationOpenNoProxy：任何身份都不能替别的入口建会话（第四步 B4 R4）。
func TestRedTeamConversationOpenNoProxy(t *testing.T) {
	s, _, _ := redTeamServer(t)
	before := countRows(t, s, "conversations")
	for _, tc := range []struct {
		name string
		c    caller
		p    protocol.ConversationOpenPayload
	}{
		{"入口替别的入口建", testCaller("trace-a", spv2.ServiceRef("frontend")), protocol.ConversationOpenPayload{
			ID: "qq:proxy", Entry: "qq",
		}},
		{"自称 owner 的陌生身份建", caller{
			work: "trace-a", from: spv2.HumanRef("mallory"), id: "mallory",
		}, protocol.ConversationOpenPayload{ID: "qq:proxy", Entry: "qq"}},
		{"陌生身份用别人的前缀", caller{
			work: "trace-a", from: spv2.ServiceRef("mallory"), id: "mallory",
		}, protocol.ConversationOpenPayload{ID: "frontend:proxy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.conversationOpen(entryPayload(t, tc.p), tc.c); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("替别的入口建会话应 permission_denied，实际: %v", err)
			}
		})
	}
	if n := countRows(t, s, "conversations"); n != before {
		t.Fatalf("被拒的建会话不得留下会话行: %d → %d", before, n)
	}
}

// TestRedTeamAnonymousDeniedEverywhere：匿名身份在 work 域与会话域一律被拒。
func TestRedTeamAnonymousDeniedEverywhere(t *testing.T) {
	s, _, _ := redTeamServer(t)
	ctx := context.Background()
	anon := caller{work: "w-alice", from: spv2.Ref{Kind: "service"}}
	checks := []struct {
		label string
		run   func() error
	}{
		{"store", func() error {
			_, err := s.store(entryPayload(t, protocol.StorePayload{
				ConversationID: "conv-alice", Work: "w-alice", Role: "user", Content: "x",
			}), anon)
			return err
		}},
		{"context", func() error {
			_, err := s.contextBase(ctx, entryPayload(t, protocol.ContextRequest{
				Work: "w-alice", Trigger: protocol.Trigger{Kind: "user", Item: "1"},
			}), anon)
			return err
		}},
		{"history", func() error {
			_, err := s.history(entryPayload(t, payloads.HistoryPayload{ConversationID: "conv-alice"}), anon)
			return err
		}},
		{"task_list", func() error {
			_, err := s.taskList(entryPayload(t, payloads.TaskListPayload{ConversationID: "conv-alice"}), anon)
			return err
		}},
		{"conversation_list", func() error {
			_, err := s.conversationList(entryPayload(t, payloads.ConversationListPayload{}), anon)
			return err
		}},
		{"conversation_open", func() error {
			_, err := s.conversationOpen(entryPayload(t, protocol.ConversationOpenPayload{ID: "plain-anon"}), anon)
			return err
		}},
		{"work_open", func() error {
			_, err := s.workOpen(ctx, entryPayload(t, protocol.WorkOpenPayload{Work: "w-alice"}), anon)
			return err
		}},
	}
	for _, tc := range checks {
		t.Run(tc.label, func(t *testing.T) {
			if err := tc.run(); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("匿名 %s 应 permission_denied，实际: %v", tc.label, err)
			}
		})
	}
}
