package tests

// memory 的 SPv2.1 原生入口：直接打 /spv2，确认全部动作只走原生 method。
// 同时钉住 method 的 Tool 暴露面（与名片 methods 一致）与 Input/Output schema。

import (
	"context"
	"errors"
	"testing"
	"time"

	experiencepayloads "github.com/NouSart/sump/memory/experience/payloads"
	sessionpayloads "github.com/NouSart/sump/memory/session/payloads"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// nativeActions 是 server 注册的全部原生动作（顺序无关）。
var nativeActions = []string{
	"context", "work_open", "trigger_complete", "transcript",
	"store", "history", "conversation_list", "conversation_rename",
	"note", "dig", "lineheads", "prune", "remember", "forget", "consolidate",
	"publish_session", "shared_sessions", "shared_forget",
	"conversation_open", "conversation_archive",
	"task_current", "task_open", "task_finish", "task_resume", "task_rename", "task_list",
	"call_open", "call_control", "call_status", "resident_list",
}

func TestMemoryNativeSPv2(t *testing.T) {
	sc := startStubCenter(t)
	srv := startMemory(t, sc.URL(), 12)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, srv.WsURL())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	card, err := c.Hello(ctx, spv2.ServiceRef("tester"), spv2.ServiceRef("memory"))
	if err != nil {
		t.Fatal(err)
	}
	wantTools := map[string]bool{"dig": true, "remember": true, "shared_sessions": true}
	for _, name := range nativeActions {
		m, ok := card.Method(name)
		if !ok {
			t.Fatalf("SPv2 卡片缺少原生 method %q", name)
		}
		if m.Tool != wantTools[name] {
			t.Fatalf("method %s 的 Tool=%v，应与迁移前清单一致（期望 %v）", name, m.Tool, wantTools[name])
		}
		if len(m.Input) == 0 || len(m.Output) == 0 {
			t.Fatalf("method %s 缺 Input/Output schema", name)
		}
	}

	callOn := func(work, name string, body any) (spv2.Frame, error) {
		f, err := spv2.NewCall(work, spv2.ServiceRef("reasoner"), spv2.ServiceRef("memory"), name, body)
		if err != nil {
			t.Fatalf("%s: 构造 call 失败: %v", name, err)
		}
		return c.Call(ctx, f)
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

	// 会话 / 记录
	var opened sessionpayloads.ConversationResult
	must("conversation_open", protocol.ConversationOpenPayload{ID: "native1", Title: "原生", Entry: "web"}, &opened)
	if opened.Conversation.ID != "native1" {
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
	var hist sessionpayloads.HistoryResult
	must("history", sessionpayloads.HistoryPayload{ConversationID: "native1"}, &hist)
	if len(hist.Messages) != 1 || hist.Messages[0].Content != "你好" {
		t.Fatalf("history = %+v", hist)
	}
	var list sessionpayloads.ConversationListResult
	must("conversation_list", sessionpayloads.ConversationListPayload{}, &list)
	if len(list.Conversations) == 0 || list.Conversations[0].ID != "native1" {
		t.Fatalf("conversation_list = %+v", list)
	}
	var renamed sessionpayloads.ConversationResult
	must("conversation_rename", sessionpayloads.ConversationRenamePayload{ID: "native1", Title: "改过"}, &renamed)
	if renamed.Conversation.Title != "改过" {
		t.Fatalf("conversation_rename = %+v", renamed)
	}
	var archived sessionpayloads.ConversationResult
	must("conversation_archive", sessionpayloads.ConversationArchivePayload{ID: "native1", Archived: true}, &archived)
	if archived.Conversation.Status != "archived" {
		t.Fatalf("conversation_archive = %+v", archived)
	}

	// 任务
	var current sessionpayloads.TaskResult
	must("task_current", sessionpayloads.TaskCurrentPayload{ConversationID: "native1"}, &current)
	if current.Task == nil {
		t.Fatal("store 之后应有当前任务")
	}
	taskID := current.Task.ID
	var tasks sessionpayloads.TaskListResult
	must("task_list", sessionpayloads.TaskListPayload{ConversationID: "native1"}, &tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].ID != taskID {
		t.Fatalf("task_list = %+v", tasks)
	}
	var renamedTask sessionpayloads.TaskResult
	must("task_rename", protocol.TaskRenamePayload{TaskID: taskID, Name: "原生任务"}, &renamedTask)
	if renamedTask.Task == nil || renamedTask.Task.Name != "原生任务" {
		t.Fatalf("task_rename = %+v", renamedTask)
	}
	var finished sessionpayloads.TaskResult
	must("task_finish", protocol.TaskFinishPayload{TaskID: taskID}, &finished)
	if finished.Task == nil || finished.Task.Status != "done" {
		t.Fatalf("task_finish = %+v", finished)
	}
	var openedTask sessionpayloads.TaskResult
	must("task_open", sessionpayloads.TaskOpenPayload{ConversationID: "native2", Name: "恢复我"}, &openedTask)
	if openedTask.Task == nil {
		t.Fatal("task_open 应返回任务")
	}
	var resumed sessionpayloads.TaskResumeResult
	must("task_resume", sessionpayloads.TaskResumePayload{TaskID: openedTask.Task.ID}, &resumed)
	if resumed.Task.ID != openedTask.Task.ID || len(resumed.Messages) != 0 {
		t.Fatalf("task_resume = %+v", resumed)
	}

	// 长期记忆 / 共享库 / 经验网（无 embedding 服务：note / lineheads 走错误路径）
	var remembered experiencepayloads.RememberResult
	must("remember", experiencepayloads.RememberPayload{Kind: "身份", Content: "原生记忆", Priority: 1}, &remembered)
	if remembered.ID <= 0 || !remembered.Created {
		t.Fatalf("remember = %+v", remembered)
	}
	must("forget", experiencepayloads.ForgetPayload{ID: remembered.ID}, nil)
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
	must("shared_sessions", experiencepayloads.SharedSessionsPayload{Exclude: "native2"}, nil)
	must("shared_forget", experiencepayloads.SharedForgetPayload{SessionID: "native1"}, nil)
	must("prune", nil, nil)

	if _, err := call("note", protocol.NotePayload{Content: "一条经验"}); err == nil {
		t.Fatal("note 在缺少 embedding 服务时应报错")
	} else if e := new(spv2.Error); !errors.As(err, &e) || e.Code != spv2.CodeInvalidArgument {
		t.Fatalf("note 错误码不符: %v", err)
	}
	if _, err := call("dig", experiencepayloads.DigPayload{}); err == nil {
		t.Fatal("dig 缺少 entry_id/node_id 时应报错")
	}
	if _, err := call("lineheads", experiencepayloads.LineHeadsPayload{Query: "原生"}); err == nil {
		t.Fatal("lineheads 在缺少 embedding 服务时应报错")
	}

	// context：原生入口同步返回组装后的消息与 work/task（不再有 resume 回调）。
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

	// 调用账本 / 常驻目录（R-023 P3）：门面转发到 session；先登记一条 work。
	if _, err := srv.st.EnsureWork(ctx, spv2.Work{
		ID: "w-native-call", Root: "w-native-call", Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("alice"), Agent: spv2.ServiceRef("reasoner"),
		Entry: spv2.ServiceRef("web"), Status: spv2.WorkRunning,
	}); err != nil {
		t.Fatalf("登记 work 失败: %v", err)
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
	// 未注入 owner 客户端：pause 必须 unavailable（错误路径，且不改状态）。
	if _, err := callOn("w-native-call", "call_control", protocol.CallControlPayload{
		ID: openedCall.CallID, ControlID: "ctl-native-pause", Op: "pause",
	}); err == nil {
		t.Fatal("未接 owner 的 pause 应报错")
	} else if e := new(spv2.Error); !errors.As(err, &e) || e.Code != spv2.CodeUnavailable {
		t.Fatalf("pause 错误码不符: %v", err)
	}
	var cancelled protocol.CallControlResult
	mustOn("w-native-call", "call_control", protocol.CallControlPayload{
		ID: openedCall.CallID, ControlID: "ctl-native-cancel", Op: "cancel",
	}, &cancelled)
	if cancelled.Observe != "closed" || cancelled.Exec != "cancelled" {
		t.Fatalf("call_control cancel = %+v", cancelled)
	}
	// 不带 work 时回退帧头 work（w-native 是 context 阶段登记过的 work → 空目录而不是错误）。
	var fallback protocol.ResidentListResult
	must("resident_list", map[string]string{}, &fallback)
	if len(fallback.Items) != 0 {
		t.Fatalf("w-native 名下不应有常驻调用: %+v", fallback.Items)
	}
	// 显式给一个不存在的 work → not_found（不是空列表）。
	if _, err := call("resident_list", map[string]string{"work": "w-missing"}); err == nil {
		t.Fatal("未知 work 的 resident_list 应报错")
	} else if e := new(spv2.Error); !errors.As(err, &e) || e.Code != spv2.CodeNotFound {
		t.Fatalf("resident_list 错误码不符: %v", err)
	}
}
