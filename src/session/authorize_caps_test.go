package session

// 跨会话读写的入口能力检查（第四步 D3-1b / E1 加固，包内、真 SQLite、直调共享实现）。
//
// 规则：调用方要访问的会话**既不是**自己作为入口的会话、自己也**不是**该会话里任何 work
// 的 agent / owner / entry 时——
//   - 读取类（history / task_list / conversation_list / transcript / context / call_status …）
//     要求 session.read；
//   - 写入 / 管理类（conversation_rename / archive / open、work_open、store、step_*、wake、
//     call_* …）要求 session.write；
//   - 签发者口径（service.CapsFor）在这里不适用：跨会话没有「该 work 的入口」可对照；
//     但令牌的签发者必须在名册上声明了 portal 标签（E1 加固）——普通服务自签的令牌
//     即便 caps 齐全也不构成跨会话能力。包内单测没有服务骨架，用例直接构造 caller 的
//     issuerPortal 来表示「该签发者是门户」。
//   - guest 令牌永远不具备跨会话能力（caps 为空，且 GuestLegal 把这两项列为禁止能力）。
//
// 每条拒绝都断言零副作用：messages / tasks / conversations 行数与目标行内容不变。

import (
	"context"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/spv2"
)

// capCaller 是带**门户签发**能力令牌声明的调用方（包内形式）：caps 即令牌里的能力名。
// from 决定身份（caller.id），work 是帧头 work（门户 trace 用未登记的 id）。
func capCaller(work string, from spv2.Ref, caps ...string) caller {
	c := capCallerFrom(work, from, from.ID, caps...)
	c.issuerPortal = true
	return c
}

// capCallerFrom 是令牌签发者可指定的形态（用来构造「非门户自签」）。
func capCallerFrom(work string, from spv2.Ref, issuer string, caps ...string) caller {
	c := testCaller(work, from)
	c.claims = &protocol.CapabilityClaims{
		V: 1, Iss: issuer, Sub: "owner:" + from.ID, Role: protocol.RoleOwner,
		Caps: append([]string(nil), caps...),
	}
	return c
}

// nonPortalCapCaller 是「普通服务自签」的令牌形状：caps 齐全，但签发者没有 portal 标签。
func nonPortalCapCaller(work string, from spv2.Ref, issuer string, caps ...string) caller {
	return capCallerFrom(work, from, issuer, caps...)
}

// guestCaller 是 guest 令牌的形状：caps 为空（guest 拿不到 session.read / session.write）。
func guestCaller(work string, from spv2.Ref) caller {
	c := testCaller(work, from)
	c.claims = &protocol.CapabilityClaims{
		V: 1, Iss: from.ID, Sub: "guest:" + from.ID, Role: protocol.RoleGuest,
	}
	return c
}

// TestCrossSessionReadRequiresSessionRead：跨会话读取要求 session.read；没有令牌 / guest /
// 只有 session.write 一律拒，且零副作用；带了就读得到。
func TestCrossSessionReadRequiresSessionRead(t *testing.T) {
	s, st, _ := newConvAuthzServer(t)
	msgs, tasks, convs := convAuthzCounts(t, st)
	outsider := spv2.HumanRef("local-owner") // 不是 conv-web 的入口，也不是其中任何 work 的成员
	body := entryPayload(t, payloads.HistoryPayload{ConversationID: "conv-web", AllTasks: true})

	for _, tc := range []struct {
		name string
		c    caller
	}{
		{"不带令牌", testCaller("trace-owner", outsider)},
		{"guest 令牌", guestCaller("trace-owner", outsider)},
		{"只有 session.write", capCaller("trace-owner", outsider, protocol.CapSessionWrite)},
		// 红队：陌生身份带 authority 也没用（判定只看身份 + 账本事实 + 令牌能力）。
		{"自称 runtime 的陌生身份", testCaller("trace-atk",
			spv2.AgentRef("mallory").WithAuthority(spv2.AuthorityRuntime))},
		// E1 加固：普通服务自签的令牌（caps 齐全、签发者没有 portal 标签）不构成跨会话能力。
		{"非门户服务自签的 session.read", nonPortalCapCaller("trace-owner", outsider, "files", protocol.CapSessionRead)},
		{"非门户服务自签的 session.write", nonPortalCapCaller("trace-owner", outsider, "files", protocol.CapSessionWrite)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.history(body, tc.c); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("%s 跨会话读应 permission_denied，实际: %v", tc.name, err)
			}
			assertConvAuthzCounts(t, st, msgs, tasks, convs)
		})
	}

	// session.read 放行：读到 conv-web 的记录。
	out, err := s.history(body, capCaller("trace-owner", outsider, protocol.CapSessionRead))
	if err != nil {
		t.Fatalf("带 session.read 的跨会话读应放行: %v", err)
	}
	res := out.(payloads.HistoryResult)
	if len(res.Messages) != 1 || res.Messages[0].Content != "web 的记录" {
		t.Fatalf("跨会话读应带回目标会话记录: %+v", res.Messages)
	}

	// task_list 同口径：没有能力拒，有 session.read 放行。
	taskBody := entryPayload(t, payloads.TaskListPayload{ConversationID: "conv-web"})
	if _, err := s.taskList(taskBody, testCaller("trace-owner", outsider)); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("没有能力的 task_list 应 permission_denied，实际: %v", err)
	}
	if _, err := s.taskList(taskBody, capCaller("trace-owner", outsider, protocol.CapSessionRead)); err != nil {
		t.Fatalf("带 session.read 的 task_list 应放行: %v", err)
	}
}

// TestCrossSessionWriteRequiresSessionWrite：跨会话管理 / 写入要求 session.write；
// 没有令牌 / guest / 只有 session.read 一律拒，且目标行与记录都不变。
func TestCrossSessionWriteRequiresSessionWrite(t *testing.T) {
	s, st, fx := newConvAuthzServer(t)
	msgs, tasks, convs := convAuthzCounts(t, st)
	outsider := spv2.HumanRef("local-owner")
	before, err := st.ConversationByID("conv-web")
	if err != nil {
		t.Fatal(err)
	}
	rename := entryPayload(t, payloads.ConversationRenamePayload{ID: "conv-web", Title: "被改的名"})

	for _, tc := range []struct {
		name string
		c    caller
	}{
		{"不带令牌", testCaller("trace-owner", outsider)},
		{"guest 令牌", guestCaller("trace-owner", outsider)},
		{"只有 session.read", capCaller("trace-owner", outsider, protocol.CapSessionRead)},
		// E1 加固：非门户服务自签的 session.write 也不构成跨会话能力。
		{"非门户服务自签的 session.write", nonPortalCapCaller("trace-owner", outsider, "files", protocol.CapSessionWrite)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.conversationRename(rename, tc.c); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("%s 跨会话改名应 permission_denied，实际: %v", tc.name, err)
			}
			if _, err := s.taskRename(entryPayload(t, protocol.TaskRenamePayload{
				TaskID: fx.taskWeb, Name: "被改的任务名",
			}), tc.c); !spv2.IsCode(err, spv2.CodePermissionDenied) {
				t.Fatalf("%s 跨会话改任务名应 permission_denied，实际: %v", tc.name, err)
			}
			assertConvAuthzCounts(t, st, msgs, tasks, convs)
			now, err := st.ConversationByID("conv-web")
			if err != nil || now != before {
				t.Fatalf("拒绝后会话行必须原样: %+v err=%v", now, err)
			}
		})
	}

	// session.write 放行：改名真的生效。
	if _, err := s.conversationRename(rename, capCaller("trace-owner", outsider, protocol.CapSessionWrite)); err != nil {
		t.Fatalf("带 session.write 的跨会话改名应放行: %v", err)
	}
	if now, err := st.ConversationByID("conv-web"); err != nil || now.Title != "被改的名" {
		t.Fatalf("改名未生效: %+v err=%v", now, err)
	}

	// 跨会话 store：没有能力拒绝且不落库；有 session.write 真的写进目标 work。
	storeBody := entryPayload(t, protocol.StorePayload{
		ConversationID: "conv-web", Work: "w-web", TaskID: fx.taskWeb, Boss: "frontend",
		Role: "user", Content: "owner 的跨会话记录", ClientItemID: "owner:cross-1",
	})
	msgsBefore, _, _ := convAuthzCounts(t, st)
	if _, err := s.store(storeBody, testCaller("trace-owner", outsider)); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("没有能力的跨会话 store 应 permission_denied，实际: %v", err)
	}
	if m, _, _ := convAuthzCounts(t, st); m != msgsBefore {
		t.Fatalf("被拒的跨会话 store 不得写消息: %d → %d", msgsBefore, m)
	}
	if _, err := s.store(storeBody, capCaller("trace-owner", outsider, protocol.CapSessionWrite)); err != nil {
		t.Fatalf("带 session.write 的跨会话 store 应放行: %v", err)
	}
	if m, _, _ := convAuthzCounts(t, st); m != msgsBefore+1 {
		t.Fatalf("放行的跨会话 store 应写入一条记录: %d → %d", msgsBefore, m)
	}
}

// TestConversationListCapability：没有 session.read 只列自己的会话；有 session.read 列全部。
func TestConversationListCapability(t *testing.T) {
	s, _, _ := newConvAuthzServer(t)
	body := entryPayload(t, payloads.ConversationListPayload{IncludeArchived: true})
	outsider := spv2.HumanRef("local-owner")

	count := func(c caller) int {
		t.Helper()
		out, err := s.conversationList(body, c)
		if err != nil {
			t.Fatalf("conversation_list 失败: %v", err)
		}
		return len(out.(payloads.ConversationListResult).Conversations)
	}
	if n := count(testCaller("trace-owner", outsider)); n != 0 {
		t.Fatalf("没有 session.read 的陌生身份不该看到任何会话，实际 %d 条", n)
	}
	if n := count(guestCaller("trace-owner", outsider)); n != 0 {
		t.Fatalf("guest 令牌不该看到别人的会话，实际 %d 条", n)
	}
	// 三个会话：conv-web / conv-qq / conv-legacy。
	if n := count(capCaller("trace-owner", outsider, protocol.CapSessionRead)); n != 3 {
		t.Fatalf("带 session.read 应列出全部会话，实际 %d 条", n)
	}
	// 本入口照旧只列自己的（不带令牌）。
	if n := count(portalWeb); n != 1 {
		t.Fatalf("入口照旧只列自己的会话，实际 %d 条", n)
	}
}

// TestOwnWorkAccessUnaffected：自己入口的会话与自身 work 仍按身份 / 账本事实放行——
// 不带任何令牌也能读自己的会话、写自己的 work（第四步 D 的能力检查不碰这条路径）。
func TestOwnWorkAccessUnaffected(t *testing.T) {
	s, _, fx := newConvAuthzServer(t)
	// 本入口读自己的会话。
	if _, err := s.history(entryPayload(t, payloads.HistoryPayload{
		ConversationID: "conv-web", AllTasks: true,
	}), portalWeb); err != nil {
		t.Fatalf("本入口读自己的会话被拒: %v", err)
	}
	// work 的 agent 读自己绑定的会话与任务。
	if _, err := s.history(entryPayload(t, payloads.HistoryPayload{
		ConversationID: "conv-web", TaskID: fx.taskWeb,
	}), agentWeb); err != nil {
		t.Fatalf("work 的 agent 读自己绑定的会话被拒: %v", err)
	}
	// work 的 agent 写自己的 work（不带令牌）。
	if _, err := s.store(entryPayload(t, protocol.StorePayload{
		ConversationID: "conv-web", Work: "w-web", TaskID: fx.taskWeb, Boss: "frontend",
		Role: "assistant", Content: "自己的记录", ClientItemID: "agent:own-1",
	}), agentWeb); err != nil {
		t.Fatalf("work 的 agent 写自己的 work 被拒: %v", err)
	}
	// work 的 owner（账本事实）读该会话。
	if _, err := s.history(entryPayload(t, payloads.HistoryPayload{
		ConversationID: "conv-web", AllTasks: true,
	}), ownerConv); err != nil {
		t.Fatalf("work 的 owner 读该会话被拒: %v", err)
	}
	// 匿名仍一律拒绝（能力不是匿名的替代品）。
	anon := testCaller("trace-anon", spv2.Ref{Kind: "service"})
	if _, err := s.history(entryPayload(t, payloads.HistoryPayload{ConversationID: "conv-web"}),
		anon); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("匿名读会话应 permission_denied，实际: %v", err)
	}
}

// TestWorkOpenCrossSessionRequiresSessionWrite：把新 work 登记进别人的会话要求 session.write；
// 自己的入口 / 替会话入口登记 / 冷启动会话不受影响。
func TestWorkOpenCrossSessionRequiresSessionWrite(t *testing.T) {
	s, st, fx := newConvAuthzServer(t)
	ctx := context.Background()
	msgs, tasks, convs := convAuthzCounts(t, st)

	// work_open 要求 from.kind 是 agent / service（既有约束），这里用服务身份。
	outsider := spv2.ServiceRef("local-owner")
	body := entryPayload(t, protocol.WorkOpenPayload{
		Work: "w-owner-new", ConversationID: "conv-web", TaskName: "塞进别人的会话", Boss: "qq",
	})
	// 帧头 work 必须等于载荷 work（work_open 的既有约束）。
	sameTrace := testCaller("w-owner-new", outsider)
	if _, err := s.workOpen(ctx, body, sameTrace); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("跨会话 work_open 应 permission_denied，实际: %v", err)
	}
	if _, err := s.workOpen(ctx, body, guestCaller("w-owner-new", outsider)); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("guest 令牌的跨会话 work_open 应 permission_denied，实际: %v", err)
	}
	assertConvAuthzCounts(t, st, msgs, tasks, convs)

	// 带 session.write 放行：work 真的登记了，并挂到该会话当前的任务上。
	out, err := s.workOpen(ctx, body, capCaller("w-owner-new", outsider, protocol.CapSessionWrite))
	if err != nil {
		t.Fatalf("带 session.write 的跨会话 work_open 应放行: %v", err)
	}
	if got := out.(protocol.WorkOpenResult).TaskID; got != fx.taskWeb {
		t.Fatalf("放行的 work_open 应挂到该会话当前任务 %s，实际 %q", fx.taskWeb, got)
	}
	if bound, err := st.TaskIDOfWork(ctx, "w-owner-new"); err != nil || bound != fx.taskWeb {
		t.Fatalf("work 未登记到目标会话: bound=%q err=%v", bound, err)
	}
	if m, k, c := convAuthzCounts(t, st); m != msgs || k != tasks || c != convs {
		t.Fatalf("放行的 work_open 不该多出行: messages %d→%d tasks %d→%d conversations %d→%d",
			msgs, m, tasks, k, convs, c)
	}

	// 替会话入口登记（boss == 会话 entry）：不带令牌即可（reasoner 替门户登记的正常链路）。
	if _, err := s.workOpen(ctx, entryPayload(t, protocol.WorkOpenPayload{
		Work: "w-frontend-new", ConversationID: "conv-web", TaskName: "门户的新任务", Boss: "frontend",
	}), testCaller("w-frontend-new", spv2.AgentRef("reasoner-web"))); err != nil {
		t.Fatalf("替会话入口登记 work 被拒: %v", err)
	}

	// 冷启动会话（还不存在）：任何非匿名身份都可以登记（R4）。
	if _, err := s.workOpen(ctx, entryPayload(t, protocol.WorkOpenPayload{
		Work: "w-cold", ConversationID: "conv-cold", TaskName: "冷启动", Boss: "frontend",
	}), testCaller("w-cold", outsider)); err != nil {
		t.Fatalf("冷启动会话的 work_open 被拒: %v", err)
	}
}
