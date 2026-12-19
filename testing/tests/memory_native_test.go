package tests

// memory 域（session / experience）的 SPv2.1 原生入口：直接打各自的 /spv2，
// 确认全部动作只走原生 method。同时钉住 method 的 Tool 暴露面（与名片 methods 一致）
// 与 Input/Output schema。账本类方法在 session 名片上，经验类方法在 experience 名片上。

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
)

// nativeActions 是 memory 域注册的全部原生动作（顺序无关；按归属拆到两张名片核对）。
var nativeActions = []string{
	"context", "work_open", "trigger_complete", "transcript",
	"store", "history", "conversation_list", "conversation_rename",
	"note", "dig", "lineheads", "prune", "remember", "forget", "consolidate",
	"publish_session", "shared_sessions", "shared_forget",
	"conversation_open", "conversation_archive",
	"task_current", "task_open", "task_finish", "task_resume", "task_rename", "task_list",
	"call_open", "call_control", "call_status", "resident_list",
}

// experienceNativeActions 是经验类动作（数据权威在 experience）；其余都在 session。
var experienceNativeActions = map[string]bool{
	"note": true, "dig": true, "lineheads": true, "prune": true,
	"remember": true, "forget": true, "consolidate": true,
	"publish_session": true, "shared_sessions": true, "shared_forget": true,
}

func TestMemoryNativeSPv2(t *testing.T) {
	sc := startStubCenter(t)
	sessURL, expURL := startSessionStack(t, sc.URL())

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, sessURL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ce, err := spv2.Dial(ctx, expURL)
	if err != nil {
		t.Fatal(err)
	}
	defer ce.Close()

	sessCard, err := c.Hello(ctx, spv2.ServiceRef("tester"), spv2.ServiceRef("session"))
	if err != nil {
		t.Fatal(err)
	}
	expCard, err := ce.Hello(ctx, spv2.ServiceRef("tester"), spv2.ServiceRef("experience"))
	if err != nil {
		t.Fatal(err)
	}
	wantTools := map[string]bool{"dig": true, "remember": true, "shared_sessions": true}
	for _, name := range nativeActions {
		card := sessCard
		if experienceNativeActions[name] {
			card = expCard
		}
		m, ok := card.Method(name)
		if !ok {
			t.Fatalf("%s 的 SPv2 卡片缺少原生 method %q", card.Name, name)
		}
		if m.Tool != wantTools[name] {
			t.Fatalf("method %s 的 Tool=%v，应与迁移前清单一致（期望 %v）", name, m.Tool, wantTools[name])
		}
		if len(m.Input) == 0 || len(m.Output) == 0 {
			t.Fatalf("method %s 缺 Input/Output schema", name)
		}
	}

	callOn := func(work, name string, body any) (spv2.Frame, error) {
		to, client := "session", c
		if experienceNativeActions[name] {
			to, client = "experience", ce
		}
		f, err := spv2.NewCall(work, spv2.ServiceRef("reasoner"), spv2.ServiceRef(to), name, body)
		if err != nil {
			t.Fatalf("%s: 构造 call 失败: %v", name, err)
		}
		return client.Call(ctx, f)
	}
	call := func(name string, body any) (spv2.Frame, error) {
		return callOn("w-native", name, body)
	}
	mustOn := func(work, name string, body any, dst any) spv2.Frame {
		resp, err := callOn(work, name, body)
		if err != nil {
			t.Fatalf("%s 原生调用失败: %v", name, err)
		}
		if dst != nil {
			if err := resp.DecodeBody(dst); err != nil {
				t.Fatalf("%s 结果解析失败: %v", name, err)
			}
		}
		return resp
	}
	must := func(name string, body any, dst any) spv2.Frame {
		return mustOn("w-native", name, body, dst)
	}

	// 会话 / 记录。入口归属校验后 entry 取调用方（reasoner）：普通调用方不得替别的入口建会话。
	var opened conversationResultMiniLocal
	must("conversation_open", protocol.ConversationOpenPayload{ID: "native1", Title: "原生", Entry: "reasoner"}, &opened)
	if opened.Conversation.ID != "native1" || opened.Conversation.Entry != "reasoner" {
		t.Fatalf("conversation_open = %+v", opened)
	}
	var openedWork protocol.WorkOpenResult
	must("work_open", protocol.WorkOpenPayload{
		Work: "w-native", ConversationID: "native1", TaskName: "原生任务", Boss: "web",
	}, &openedWork)
	var firstStore protocol.StoreResult
	must("store", protocol.StorePayload{
		ConversationID: "native1", Work: "w-native", TaskID: openedWork.TaskID,
		ClientItemID: "reasoner:native-1", Boss: "web", Role: "user", Content: "你好",
	}, &firstStore)
	var hist historyResultMiniFull
	must("history", historyPayloadMini{ConversationID: "native1"}, &hist)
	if len(hist.Messages) != 1 || hist.Messages[0].Content != "你好" {
		t.Fatalf("history = %+v", hist)
	}
	var list conversationListResultMiniFull
	must("conversation_list", conversationListPayloadMiniFull{}, &list)
	if len(list.Conversations) == 0 || list.Conversations[0].ID != "native1" {
		t.Fatalf("conversation_list = %+v", list)
	}
	var renamed conversationResultMiniLocal
	must("conversation_rename", conversationRenamePayloadMini{ID: "native1", Title: "改过"}, &renamed)
	if renamed.Conversation.Title != "改过" {
		t.Fatalf("conversation_rename = %+v", renamed)
	}
	var archived conversationResultMiniLocal
	must("conversation_archive", conversationArchivePayloadMini{ID: "native1", Archived: true}, &archived)
	if archived.Conversation.Status != "archived" {
		t.Fatalf("conversation_archive = %+v", archived)
	}

	// 任务
	var current taskResultMini
	must("task_current", taskCurrentPayloadMini{ConversationID: "native1"}, &current)
	if current.Task == nil {
		t.Fatal("store 之后应有当前任务")
	}
	taskID := current.Task.ID
	var tasks taskListResultMini
	must("task_list", taskListPayloadMini{ConversationID: "native1"}, &tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].ID != taskID {
		t.Fatalf("task_list = %+v", tasks)
	}
	var renamedTask taskResultMini
	must("task_rename", protocol.TaskRenamePayload{TaskID: taskID, Name: "原生任务"}, &renamedTask)
	if renamedTask.Task == nil || renamedTask.Task.Name != "原生任务" {
		t.Fatalf("task_rename = %+v", renamedTask)
	}
	var finished taskResultMini
	must("task_finish", protocol.TaskFinishPayload{TaskID: taskID}, &finished)
	if finished.Task == nil || finished.Task.Status != "done" {
		t.Fatalf("task_finish = %+v", finished)
	}
	// native2 不属于 w-native 绑定的会话：开任务 / 恢复走门户 trace（未登记 work），
	// 按 entry 归属放行；带 w-native 的帧头会被 work 绑定校验拒绝（红队用例钉住）。
	var openedTask taskResultMini
	mustOn("w-native-portal", "task_open", taskOpenPayloadMini{ConversationID: "native2", Name: "恢复我"}, &openedTask)
	if openedTask.Task == nil {
		t.Fatal("task_open 应返回任务")
	}
	var resumed taskResumeResultMini
	mustOn("w-native-portal", "task_resume", taskResumePayloadMini{TaskID: openedTask.Task.ID}, &resumed)
	if resumed.Task.ID != openedTask.Task.ID || len(resumed.Messages) != 0 {
		t.Fatalf("task_resume = %+v", resumed)
	}

	// 长期记忆 / 共享库 / 经验网（无 embedding 服务：note / lineheads 走错误路径）
	var remembered rememberResultMini
	must("remember", rememberPayloadMini{Kind: "身份", Content: "原生记忆", Priority: 1}, &remembered)
	if remembered.ID <= 0 || !remembered.Created {
		t.Fatalf("remember = %+v", remembered)
	}
	must("forget", forgetPayloadMini{ID: remembered.ID}, nil)
	var published struct {
		Published bool `msgpack:"published"`
	}
	must("publish_session", protocol.PublishSessionPayload{
		ConversationID: "native1", TaskID: taskID, Title: "原生摘要",
		Goal: "验证迁移", Outcome: "通过", Capabilities: []string{"shell"},
	}, &published)
	if !published.Published {
		t.Fatalf("publish_session = %+v", published)
	}
	must("shared_sessions", sharedSessionsPayloadMini{Exclude: "native2"}, nil)
	must("shared_forget", sharedForgetPayloadMini{SessionID: "native1"}, nil)
	must("prune", nil, nil)

	if _, err := call("note", protocol.NotePayload{Content: "一条经验"}); err == nil {
		t.Fatal("note 在缺少 embedding 服务时应报错")
	} else if e := new(spv2.Error); !errors.As(err, &e) || e.Code != spv2.CodeInvalidArgument {
		t.Fatalf("note 错误码不符: %v", err)
	}
	if _, err := call("dig", digPayloadMini{}); err == nil {
		t.Fatal("dig 缺少 entry_id/node_id 时应报错")
	}
	if _, err := call("lineheads", lineHeadsPayloadMiniFull{Query: "原生"}); err == nil {
		t.Fatal("lineheads 在缺少 embedding 服务时应报错")
	}

	// context：session 原生入口同步返回基座消息与 work/task（不再有 resume 回调；
	// 记忆块由调用方拼装，本用例只验基座）。
	var ctxWork protocol.WorkOpenResult
	mustOn("w-native-ctx", "work_open", protocol.WorkOpenPayload{
		Work: "w-native-ctx", ConversationID: "native3", TaskName: "原生上下文", Boss: "stub-boss",
	}, &ctxWork)
	var ctxStore protocol.StoreResult
	mustOn("w-native-ctx", "store", protocol.StorePayload{
		ConversationID: "native3", Work: "w-native-ctx", TaskID: ctxWork.TaskID,
		ClientItemID: "reasoner:native-ctx", Boss: "stub-boss", Role: "user", Content: "原生上下文",
	}, &ctxStore)
	ack := mustOn("w-native-ctx", "context", protocol.ContextRequest{
		Work: "w-native-ctx", Trigger: protocol.Trigger{Kind: "user", Item: ctxStore.ItemID},
	}, nil)
	var got protocol.ContextResponse
	if err := ack.DecodeBody(&got); err != nil {
		t.Fatalf("context 回执解码失败: %v", err)
	}
	if len(got.Messages) == 0 || got.Task.ConversationID != "native3" {
		t.Fatalf("context 回执不符: %+v", got)
	}

	// 调用账本 / 常驻目录（R-023 P3）：直连 session；先登记一条 work（经 work_open 网络调用）。
	var callWork protocol.WorkOpenResult
	mustOn("w-native-call", "work_open", protocol.WorkOpenPayload{
		Work: "w-native-call", ConversationID: "native-call", TaskName: "调用账本", Boss: "shell",
	}, &callWork)
	if callWork.TaskID == "" {
		t.Fatalf("work_open 应返回 task_id，实际: %+v", callWork)
	}
	var openedCall protocol.CallOpenResult
	mustOn("w-native-call", "call_open", protocol.CallOpenPayload{
		Work: "w-native-call", Service: "shell", Action: "run",
		Mode: "resident", Pausable: true,
	}, &openedCall)
	if openedCall.CallID == "" {
		t.Fatal("call_open 应返回 call_id")
	}
	var status protocol.CallStatusResult
	mustOn("w-native-call", "call_status", protocol.CallStatusPayload{IDs: []string{openedCall.CallID, "ghost-call"}}, &status)
	if status.OwnerRecoveryComplete || len(status.Items) != 2 {
		t.Fatalf("call_status = %+v", status)
	}
	if status.Items[0].ID != openedCall.CallID || status.Items[0].Exec != "created" || status.Items[0].Observe != "waiting" {
		t.Fatalf("call_status 已知项 = %+v", status.Items[0])
	}
	if status.Items[1].ID != "ghost-call" || status.Items[1].Exec != "" || status.Items[1].Phase != "" {
		t.Fatalf("本地未知 id 不得被判定: %+v", status.Items[1])
	}
	var residents protocol.ResidentListResult
	mustOn("w-native-call", "resident_list", map[string]string{"work": "w-native-call"}, &residents)
	if len(residents.Items) != 1 || residents.Items[0].ID != openedCall.CallID ||
		residents.Items[0].Kind != "call" || residents.Items[0].OwnerService != "shell" {
		t.Fatalf("resident_list = %+v", residents)
	}
	// 未受理（exec=created）的调用不能暂停。session 的 owner 客户端在生产入口总会注入
	// （src/session/cmd/session/main.go），pause 因此进入状态机而不是「未注入 owner」分支：
	// created 只是本地意图、还没派发，没有可暂停的对象 → conflict。
	if _, err := callOn("w-native-call", "call_control", protocol.CallControlPayload{
		ID: openedCall.CallID, ControlID: "ctl-native-pause", Op: "pause",
	}); err == nil {
		t.Fatal("未受理的调用不能暂停，应报错")
	} else if e := new(spv2.Error); !errors.As(err, &e) || e.Code != spv2.CodeConflict {
		t.Fatalf("pause 错误码不符: %v", err)
	}
	// 拒绝路径零副作用：两维仍是 created / waiting。
	var afterPause protocol.CallStatusResult
	mustOn("w-native-call", "call_status", protocol.CallStatusPayload{IDs: []string{openedCall.CallID}}, &afterPause)
	if len(afterPause.Items) != 1 || afterPause.Items[0].Exec != "created" || afterPause.Items[0].Observe != "waiting" {
		t.Fatalf("pause 被拒后调用状态不得变化: %+v", afterPause.Items)
	}
	var cancelled protocol.CallControlResult
	mustOn("w-native-call", "call_control", protocol.CallControlPayload{
		ID: openedCall.CallID, ControlID: "ctl-native-cancel", Op: "cancel",
	}, &cancelled)
	// 已注入 owner 的 session 不能本地断言远端已停：可暂停但没有受理句柄时，
	// 取消只能保证本地不再等（closed），执行维诚实留 unknown 并标 remote_may_continue。
	if cancelled.Observe != "closed" || cancelled.Exec != "unknown" || cancelled.Reason != "cancel_unconfirmed" {
		t.Fatalf("call_control cancel = %+v", cancelled)
	}
	// 仍可达的 unavailable：owner 已受理、但受理句柄（remote_item_id）尚未回填时，
	// pause 没有可问的对象，只能诚实失败。受理回执走生产同一条 store 补报路径；
	// 这里故意不带 remote_item_id，只把调用推进到 running。
	var acceptedCall protocol.CallOpenResult
	mustOn("w-native-call", "call_open", protocol.CallOpenPayload{
		Work: "w-native-call", Service: "shell", Action: "run",
		Mode: "resident", Pausable: true,
	}, &acceptedCall)
	report := protocol.StorePayload{
		ConversationID: "native-call", Work: "w-native-call", TaskID: callWork.TaskID,
		ClientItemID: "report:shell:accept-native-pause", Role: "tool_result", Kind: "tool_result",
		Content: "owner 已受理（未回填受理句柄）",
		Report: &protocol.StoreReport{
			SourceService: "shell", ReportID: "accept-native-pause", ReportSeq: 1,
			CallID: acceptedCall.CallID, Phase: "accepted",
		},
	}
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	env, err := reportsig.Sign(reportsig.RawFields{
		Work: report.Work, CallID: report.Report.CallID, SourceService: report.Report.SourceService,
		ReportID: report.Report.ReportID, ReportSeq: report.Report.ReportSeq,
		RemoteItemID: report.Report.RemoteItemID, RawPhase: report.Report.Phase,
		Final: report.Report.Final, Text: report.Content, Data: append([]byte(nil), report.Report.Data...),
	}, reportsig.RoleOwnerTool, seed)
	if err != nil {
		t.Fatalf("签 store 补报失败: %v", err)
	}
	report.ReportSig = &protocol.ReportSignature{SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: append([]byte(nil), env.Sig...)}
	shellConn, err := spv2.Dial(ctx, sessURL)
	if err != nil {
		t.Fatalf("连接 shell→session 失败: %v", err)
	}
	defer shellConn.Close()
	if _, err := shellConn.Hello(ctx, spv2.ServiceRef("shell"), spv2.ServiceRef("session")); err != nil {
		t.Fatalf("shell 连接握手失败: %v", err)
	}
	reportFrame, err := spv2.NewCall("w-native-call", spv2.ServiceRef("shell"), spv2.ServiceRef("session"), "store", report)
	if err != nil {
		t.Fatalf("构造 store+Report 帧失败: %v", err)
	}
	reportFrame.CallID = acceptedCall.CallID
	if _, err := shellConn.Call(ctx, reportFrame); err != nil {
		t.Fatalf("store+Report 原生调用失败: %v", err)
	}
	if _, err := callOn("w-native-call", "call_control", protocol.CallControlPayload{
		ID: acceptedCall.CallID, ControlID: "ctl-native-pause-unbound", Op: "pause", TTLMS: 2000,
	}); err == nil {
		t.Fatal("没有 owner 受理句柄的 pause 应报错")
	} else if e := new(spv2.Error); !errors.As(err, &e) || e.Code != spv2.CodeUnavailable {
		t.Fatalf("pause 错误码不符: %v", err)
	}
	// 同样零副作用：受理后的两维保持 running / waiting。
	var afterUnavailable protocol.CallStatusResult
	mustOn("w-native-call", "call_status", protocol.CallStatusPayload{IDs: []string{acceptedCall.CallID}}, &afterUnavailable)
	if len(afterUnavailable.Items) != 1 || afterUnavailable.Items[0].Exec != "running" || afterUnavailable.Items[0].Observe != "waiting" {
		t.Fatalf("pause 失败后调用状态不得变化: %+v", afterUnavailable.Items)
	}
	// 不带 work 时回退帧头 work；常驻目录按 work 的 owner 查（部署默认人），不按 work 过滤，
	// 所以这里看到的是本 owner 名下的全部常驻调用（上面开过的两条）。
	var fallback protocol.ResidentListResult
	must("resident_list", map[string]string{}, &fallback)
	if len(fallback.Items) != 2 {
		t.Fatalf("owner 名下应有 2 条常驻调用: %+v", fallback.Items)
	}
	gotIDs := map[string]bool{}
	for _, item := range fallback.Items {
		if item.Kind != "call" || item.OwnerService != "shell" {
			t.Fatalf("常驻目录项不符: %+v", item)
		}
		gotIDs[item.ID] = true
	}
	for _, id := range []string{openedCall.CallID, acceptedCall.CallID} {
		if !gotIDs[id] {
			t.Fatalf("常驻目录缺 %s: %+v", id, fallback.Items)
		}
	}
	// 显式给一个不存在的 work → not_found（不是空列表）。
	if _, err := call("resident_list", map[string]string{"work": "w-missing"}); err == nil {
		t.Fatal("未知 work 的 resident_list 应报错")
	} else if e := new(spv2.Error); !errors.As(err, &e) || e.Code != spv2.CodeNotFound {
		t.Fatalf("resident_list 错误码不符: %v", err)
	}
}
