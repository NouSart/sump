package session

// 会话服务的真进程级测试：真 WS + 真 SQLite + 设置中心替身，不依赖外网。
// 覆盖：store→history 回路、context 的授权与正常路径、整理池回执、
// 名片只含本域 method、默认值对齐。

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/payloads"
	mempayloads "github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// startService 起一个接入设置中心替身的会话服务（真 WS + 真 SQLite）。
// peers 里的名字先放进名册：内部数据面按名册放行调用方。
func startService(t *testing.T, peers ...string) (*Server, *store.Store) {
	t.Helper()
	sc := startStubCenter(t)
	for _, name := range peers {
		sc.addPlaceholderCard(t, name)
	}
	db := filepath.Join(t.TempDir(), "memory.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(Config{
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		Store:             st,
		DBPath:            db,
		HeartbeatInterval: 200 * time.Millisecond,
		// 显式严格模式：入站 hello 必须验签，帧的 from.id 必须等于连接身份。
		AuthMode:   "strict",
		KeyFile:    "-", // 只放内存：测试不落 data/keys
		EnrollFile: testEnrollFile(t),
	}, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	return srv, st
}

// dial 以默认测试身份 "test" 建立一条到 /spv2 的签名连接（strict 下的合法客户端）。
func dial(t *testing.T, url string) *spv2.Client {
	t.Helper()
	return dialAs(t, context.Background(), url, "session", "test")
}

// call 以 from 的身份发一跳并交回回执 body；失败回执以 *spv2.Error 返回，交给用例自己判断。
//
// strict 下一条连接只有一个身份（hello 验签得到），所以每个 from 都用一条自己的签名连接；
// 调用方身份由用例的 from 决定。
func call(t *testing.T, url string, from spv2.Ref, work, method string, body any) ([]byte, error) {
	t.Helper()
	if from.ID == "" {
		t.Fatal("strict 模式下网络调用必须给出调用方身份")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialAs(t, ctx, url, "session", from.ID)
	f, err := spv2.NewCall(work, from, spv2.ServiceRef("session"), method, body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Call(ctx, f)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// TestStoreThenHistory 钉住会话库的读写回路：store 落库 → history 原样带回。
func TestStoreThenHistory(t *testing.T) {
	srv, _ := startService(t)

	body, err := call(t, srv.WsURL(), spv2.ServiceRef("reasoner"), "w-store", "work_open", protocol.WorkOpenPayload{
		Work: "w-store", ConversationID: "c-1", TaskName: "记录回路",
	})
	if err != nil {
		t.Fatalf("work_open 失败: %v", err)
	}
	var opened protocol.WorkOpenResult
	if err := protocol.DecodeRaw(body, &opened); err != nil {
		t.Fatal(err)
	}
	if opened.TaskID == "" {
		t.Fatal("work_open 应返回 task_id")
	}
	// 故意不传 task_id：work_open 已把 work 挂到任务，store 应从 works.task 派生。
	// Boss 显式给 portal：会话 entry 归属 portal，下面 history 以 portal 身份读（入口隔离）。
	if _, err := call(t, srv.WsURL(), spv2.ServiceRef("reasoner"), "w-store", "store", protocol.StorePayload{
		ConversationID: "c-1", Work: "w-store", ClientItemID: "reasoner:t1", Boss: "portal",
		Role: "user", Content: "把这一步记下来",
	}); err != nil {
		t.Fatalf("store 失败: %v", err)
	}
	body, err = call(t, srv.WsURL(), spv2.ServiceRef("portal"), "trace-history", "history", payloads.HistoryPayload{ConversationID: "c-1"})
	if err != nil {
		t.Fatalf("history 失败: %v", err)
	}
	var res payloads.HistoryResult
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatal(err)
	}
	if res.ConversationID != "c-1" || len(res.Messages) != 1 {
		t.Fatalf("history 回执不符: %+v", res)
	}
	if m := res.Messages[0]; m.Content != "把这一步记下来" || m.Role != "user" || m.At == "" {
		t.Fatalf("history 应原样带回记录与落库时间: %+v", m)
	}
}

// TestContextBase 钉住 context 的两条路径：正常组装（work_open 登记的任务 + work + 历史）
// 与越权（别人的 work 不能拿来要上下文）。
func TestContextBase(t *testing.T) {
	srv, _ := startService(t)

	var opened protocol.WorkOpenResult
	body, err := call(t, srv.WsURL(), spv2.AgentRef("agent-a"), "w-ctx", "work_open", protocol.WorkOpenPayload{
		Work: "w-ctx", ConversationID: "c-ctx", TaskName: "把这件事做完",
	})
	if err != nil {
		t.Fatalf("work_open 失败: %v", err)
	}
	if err := protocol.DecodeRaw(body, &opened); err != nil {
		t.Fatal(err)
	}
	var stored protocol.StoreResult
	body, err = call(t, srv.WsURL(), spv2.AgentRef("agent-a"), "w-ctx", "store", protocol.StorePayload{
		ConversationID: "c-ctx", Work: "w-ctx", ClientItemID: "agent-a:t1",
		Role: "user", Content: "把这件事做完",
	})
	if err != nil {
		t.Fatalf("store 失败: %v", err)
	}
	if err := protocol.DecodeRaw(body, &stored); err != nil {
		t.Fatal(err)
	}

	req := protocol.ContextRequest{
		Work: "w-ctx", Trigger: protocol.Trigger{Kind: "user", Item: stored.ItemID},
	}
	body, err = call(t, srv.WsURL(), spv2.AgentRef("agent-a"), "w-ctx", "context", req)
	if err != nil {
		t.Fatalf("context 正常路径失败: %v", err)
	}
	var res protocol.ContextResponse
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatal(err)
	}
	if res.Task.ConversationID != "c-ctx" || res.Task.Name != "把这件事做完" || res.Task.ID != opened.TaskID {
		t.Fatalf("任务投影不对: %+v（work_open 回 %q）", res.Task, opened.TaskID)
	}
	if res.Work.ID != "w-ctx" || res.Work.Agent != "agent-a" {
		t.Fatalf("work 应以调用方为 agent 登记: %+v", res.Work)
	}
	if len(res.Messages) == 0 || res.TriggerState != "assembled" {
		t.Fatalf("首次组装回执不对: %+v", res)
	}

	// 换一个调用方用同一条 work：不是它的 agent/owner/entry，必须拒绝。
	if _, err := call(t, srv.WsURL(), spv2.AgentRef("agent-b"), "w-ctx", "context", req); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("越权应回 permission_denied，实际: %v", err)
	}
}

// TestWorkOpenLinksWorkTask 钉住 work → task 归属（R-023 P4.5）：
// work_open 登记 work 之后，必须把解析出的任务写进 works.task——
// context 的 TaskIDOfWork 靠这一列找任务；不接线时 works.task 永远是空的。
func TestWorkOpenLinksWorkTask(t *testing.T) {
	srv, st := startService(t)

	body, err := call(t, srv.WsURL(), spv2.ServiceRef("reasoner"), "w-link", "work_open", protocol.WorkOpenPayload{
		Work: "w-link", ConversationID: "c-link", TaskName: "把归属接上",
	})
	if err != nil {
		t.Fatalf("work_open 失败: %v", err)
	}
	var res protocol.WorkOpenResult
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatal(err)
	}
	got, err := st.TaskIDOfWork(context.Background(), "w-link")
	if err != nil {
		t.Fatalf("读取 works.task 失败: %v", err)
	}
	if res.TaskID == "" || got != res.TaskID {
		t.Fatalf("work_open 后 works.task = %q，期望 %q", got, res.TaskID)
	}

	// 没有任务时跳过关联：work 照样登记，works.task 保持空（不拿空 id 去报错）。
	if _, err := call(t, srv.WsURL(), spv2.ServiceRef("reasoner"), "w-no-task", "work_open", protocol.WorkOpenPayload{
		Work: "w-no-task",
	}); err != nil {
		t.Fatalf("无任务登记 work 失败: %v", err)
	}
	if got, err := st.TaskIDOfWork(context.Background(), "w-no-task"); err != nil || got != "" {
		t.Fatalf("无任务时 works.task 应为空，实际 (%q, %v)", got, err)
	}
}

// TestStagedReceipt 钉住整理池回执：item 走 mempayloads.StagedItem，
// mark / retry 直接落到会话私有库。
func TestStagedReceipt(t *testing.T) {
	srv, st := startService(t, "experience")
	if _, err := st.Stage("c-stage", "user", "值得过一遍的观察"); err != nil {
		t.Fatal(err)
	}

	body, err := call(t, srv.WsURL(), spv2.ServiceRef("experience"), "trace-stage", "staged_pending", map[string]any{"limit": 10})
	if err != nil {
		t.Fatalf("staged_pending 失败: %v", err)
	}
	var res mempayloads.StagedPendingResult
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 1 || res.Items[0].Content != "值得过一遍的观察" || res.Items[0].Status != "pending" {
		t.Fatalf("staged_pending 回执不符: %+v", res)
	}
	id := res.Items[0].ID

	if _, err := call(t, srv.WsURL(), spv2.ServiceRef("experience"), "trace-stage", "staged_mark", map[string]any{
		"id": id, "status": "done",
	}); err != nil {
		t.Fatalf("staged_mark 失败: %v", err)
	}
	// retry 记一次失败：未到上限应留在 pending（done 被拉回待处理）。
	if _, err := call(t, srv.WsURL(), spv2.ServiceRef("experience"), "trace-stage", "staged_retry", map[string]any{
		"id": id, "last_error": "模型超时",
	}); err != nil {
		t.Fatalf("staged_retry 失败: %v", err)
	}
	pending, done, _, _, err := st.StagingCounts()
	if err != nil {
		t.Fatal(err)
	}
	if pending != 1 || done != 0 {
		t.Fatalf("整理池状态不符: pending=%d done=%d", pending, done)
	}
}

// TestCardOnlySessionDomain 钉住名片：只有本域 method（没有 experience 动作、
// 没有 context），对外 method 都不作为模型工具暴露；设置项也只声明本域的键。
func TestCardOnlySessionDomain(t *testing.T) {
	srv, _ := startService(t)
	c := dial(t, srv.WsURL())

	// strict 下 hello 是握手帧：用 c.Hello（带签名）拿服务卡，不再手搓 method=hello 的 call。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	card, err := c.Hello(ctx, spv2.ServiceRef("test"), spv2.ServiceRef("session"))
	if err != nil {
		t.Fatalf("hello 失败: %v", err)
	}

	want := []string{
		// 对外 method（迁移前手写清单里的 19 个 + M1 确认新增的 report_result）
		"store", "history", "conversation_list", "conversation_rename",
		"conversation_open", "conversation_archive",
		"task_current", "task_open", "task_finish", "task_resume", "task_rename", "task_list",
		"work_open", "trigger_complete", "transcript",
		// v2 调用账本与常驻目录（R-023 P3）
		"call_open", "call_control", "call_status", "resident_list",
		// 第三步 M1 经确认的新增：工具直报补报入账（非工具）
		"report_result",
		// 第三步 M2 S1a 经确认的新增：单步认领与提交（非工具）
		"step_open", "step_commit",
		// 第三步 M2 S1b 经确认的新增：唤醒（非工具）
		"wake",
		// 内部 method（注册进名片，但不暴露给模型）
		"work_get", "work_latest", "lease_charge", "lease_release", "work_update", "work_sweep",
		"work_cancel", "work_renew", "message_post", "message_claim", "message_ack", "message_nack",
		"context", "staged_pending", "staged_mark", "staged_retry", "settings_schema",
		// 第四步 D 收口经确认的新增：能力令牌的账本裁定（非工具）
		"cap_verify",
		// 骨架自带
		"configure", "hello", "health", "metrics",
	}
	allowed := make(map[string]bool, len(want))
	for _, name := range want {
		allowed[name] = true
	}
	got := make(map[string]bool, len(card.Methods))
	for _, m := range card.Methods {
		got[m.Name] = true
		// 迁移前的 session 手写清单里没有一条是工具 / 长任务 / 批量动作。
		if m.Tool || m.LongRunning || m.Batchable {
			t.Fatalf("%s 不应作为模型工具 / 长任务 / 批量动作暴露（tool=%v long_running=%v batchable=%v）",
				m.Name, m.Tool, m.LongRunning, m.Batchable)
		}
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("名片缺少本域 method %s; 实际=%v", name, got)
		}
	}
	for name := range got {
		if !allowed[name] {
			t.Fatalf("名片出现非本域 method %s", name)
		}
	}

	// 设置项只声明本域：历史条数可调 + 库路径只读。
	body, err := call(t, srv.WsURL(), spv2.ServiceRef("memory"), "trace-settings", "settings_schema", map[string]any{})
	if err != nil {
		t.Fatalf("settings_schema 失败: %v", err)
	}
	var settings []protocol.Setting
	if err := protocol.DecodeRaw(body, &settings); err != nil {
		t.Fatal(err)
	}
	// 设置键按注册顺序钉住（M2 S1c-2 新增对账周期与受理期限，经确认的新增非放宽）。
	wantKeys := []string{"context.history_limit", "step.lease_ms", "reconcile.interval_ms", "call.accept_timeout_ms", "call.exec_timeout_ms", "deliver.retry_ms", "db"}
	if len(settings) != len(wantKeys) {
		t.Fatalf("设置项应只声明本域 %d 个键（%v）: %+v", len(wantKeys), wantKeys, settings)
	}
	for i, key := range wantKeys {
		if settings[i].Key != key {
			t.Fatalf("设置项 %d 应为 %s: %+v", i, key, settings)
		}
	}
	if settings[1].Default != "180000" {
		t.Fatalf("step.lease_ms 默认应为 180000: %+v", settings[1])
	}
	if settings[2].Default != "30000" || settings[3].Default != "60000" || settings[4].Default != "3600000" || settings[5].Default != "15000" {
		t.Fatalf("reconcile.interval_ms / call.accept_timeout_ms / call.exec_timeout_ms / deliver.retry_ms 默认应为 30000 / 60000 / 3600000 / 15000: %+v", settings)
	}
	if !settings[6].ReadOnly {
		t.Fatalf("db 必须是只读项: %+v", settings[6])
	}
}

// TestStartDefaults 接上设置中心后能启动，且默认值对齐：服务名 session、历史条数 12。
func TestStartDefaults(t *testing.T) {
	srv, _ := startService(t)
	if srv.WsURL() == "" {
		t.Fatal("启动后应已监听 /spv2")
	}
	if srv.cfg.Name != "session" {
		t.Fatalf("默认服务名应为 session，实际 %q", srv.cfg.Name)
	}
	if v := srv.SettingValue("context.history_limit"); v != "12" {
		t.Fatalf("默认历史条数应为 12，实际 %q", v)
	}
	// 真实一跳能回，才说明 /spv2 起来了。
	body, err := call(t, srv.WsURL(), spv2.ServiceRef("test"), "trace-defaults",
		"conversation_list", payloads.ConversationListPayload{})
	if err != nil {
		t.Fatalf("应答失败: %v", err)
	}
	var res payloads.ConversationListResult
	if err := protocol.DecodeRaw(body, &res); err != nil {
		t.Fatal(err)
	}
}
