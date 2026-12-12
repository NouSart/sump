package tests

// context/2 的公开入口（真二进制：session + experience，直连不经过门面）：
// work_open 登记 → store 产生触发条目 → session.context 返回基座，调用方（测试镜像
// reasoner 的拼装，见 callContextComposed）再注入 experience 四节。
// 断言与迁移前的 memory/tests/context_test.go 一致：任务/归属/四态、快照复用、
// 越权拒绝、终态冲突。全走网络，不 import 任何业务模块。

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// contextRemember 是 remember 载荷的最小镜像（不 import experience 模块，只按 msgpack 契约说话）。
type contextRemember struct {
	Kind     string `msgpack:"kind"`
	Content  string `msgpack:"content"`
	Priority int    `msgpack:"priority,omitempty"`
}

// peerStack 是 session + experience 两进程（注册到最小假中心）。
type peerStack struct {
	sessionURL    string
	experienceURL string
}

func startPeerStack(t *testing.T) peerStack {
	t.Helper()
	center := startFakePeerCenter(t)
	dir := t.TempDir()

	sessBin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	sessPort := freePort(t)
	sessURL := spv2URL(sessPort)
	startProc(t, sessBin,
		"-name", "session",
		"-addr", "127.0.0.1:"+strconv.Itoa(sessPort),
		"-center", center.URL(),
		"-db", filepath.Join(dir, "memory.db"),
		"-history", "12",
	)
	waitWSReady(t, sessURL, 60*time.Second)

	expBin := buildService(t, "github.com/NouSart/sump/experience/cmd/experience")
	expPort := freePort(t)
	expURL := spv2URL(expPort)
	startProc(t, expBin,
		"-name", "experience",
		"-addr", "127.0.0.1:"+strconv.Itoa(expPort),
		"-center", center.URL(),
		"-db", filepath.Join(dir, "memory.db"),
		"-shared-db", filepath.Join(dir, "experience.db"),
	)
	waitWSReady(t, expURL, 60*time.Second)
	return peerStack{sessionURL: sessURL, experienceURL: expURL}
}

// TestContextReturnsBaseAndExperience 验证基座 + experience 注入、快照复用与参数校验。
func TestContextReturnsBaseAndExperience(t *testing.T) {
	st := startPeerStack(t)
	const work = "w-ctx"

	var opened protocol.WorkOpenResult
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: "conv-context", TaskName: "上下文任务", Boss: "reasoner",
	}, &opened); err != nil {
		t.Fatalf("work_open 失败: %v", err)
	}

	var prev, current protocol.StoreResult
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "store", protocol.StorePayload{
		ConversationID: "conv-context", Work: work, TaskID: opened.TaskID, Boss: "reasoner",
		Role: "user", Content: "上一轮", ClientItemID: "reasoner:prev",
	}, &prev); err != nil {
		t.Fatalf("store 上一轮失败: %v", err)
	}
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "store", protocol.StorePayload{
		ConversationID: "conv-context", Work: work, TaskID: opened.TaskID, Boss: "reasoner",
		Role: "user", Content: "给我上下文", ClientItemID: "reasoner:cur",
	}, &current); err != nil {
		t.Fatalf("store 当前轮失败: %v", err)
	}
	if err := callService(t, st.experienceURL, "reasoner", "experience", work, "remember", contextRemember{
		Kind: "偏好", Content: "用户喜欢简洁", Priority: 1,
	}, nil); err != nil {
		t.Fatalf("remember 失败: %v", err)
	}

	var got protocol.ContextResponse
	req := protocol.ContextRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: current.ItemID}}
	if err := callContextComposed(t, st.sessionURL, st.experienceURL, "reasoner", work, req, &got); err != nil {
		t.Fatalf("context 失败: %v", err)
	}
	if got.Task.ID != opened.TaskID || got.Task.Name != "上下文任务" {
		t.Fatalf("context 返回的 task 不对: %+v", got.Task)
	}
	if got.Work.ID != work || got.Work.Status != spv2.WorkRunning || got.Work.Agent != "reasoner" {
		t.Fatalf("context 返回的 work 不对: %+v", got.Work)
	}
	if got.TriggerState != "assembled" || got.SnapshotID == "" {
		t.Fatalf("首次组装状态不对: %+v", got)
	}
	var joined string
	for _, m := range got.Messages {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "上一轮") || !strings.Contains(joined, "给我上下文") {
		t.Fatalf("基座应包含全部库内历史: %+v", got.Messages)
	}
	if !strings.Contains(joined, "【记忆】") || !strings.Contains(joined, "用户喜欢简洁") {
		t.Fatalf("experience 注入不符: %q", joined)
	}

	// assembled：同一触发复用同一基座快照。
	var second protocol.ContextResponse
	if err := callContextComposed(t, st.sessionURL, st.experienceURL, "reasoner", work, req, &second); err != nil {
		t.Fatalf("第二次 context 失败: %v", err)
	}
	if second.SnapshotID != got.SnapshotID {
		t.Fatalf("assembled 应复用快照: %q vs %q", second.SnapshotID, got.SnapshotID)
	}

	// 空 work / 缺触发必须 invalid_argument，不能静默返回空上下文。
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "context", protocol.ContextRequest{}, nil); err == nil {
		t.Fatal("空 context 请求应失败")
	} else if !strings.Contains(err.Error(), "work 必填") {
		t.Fatalf("错误应说明 work 必填: %v", err)
	}
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "context", protocol.ContextRequest{Work: work}, nil); err == nil {
		t.Fatal("缺 trigger 的 context 应失败")
	}
}

// TestContextAuthorityAndTerminal：work 已存在时只有它的 agent/owner/entry 能取；
// 终态 work 不能再要 context。
func TestContextAuthorityAndTerminal(t *testing.T) {
	st := startPeerStack(t)
	const work = "trace-test"

	var opened protocol.WorkOpenResult
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: "conv-auth", TaskName: "权限任务", Boss: "reasoner",
	}, &opened); err != nil {
		t.Fatalf("work_open 失败: %v", err)
	}
	var msg protocol.StoreResult
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "store", protocol.StorePayload{
		ConversationID: "conv-auth", Work: work, TaskID: opened.TaskID, Boss: "reasoner",
		Role: "user", Content: "跑", ClientItemID: "reasoner:a1",
	}, &msg); err != nil {
		t.Fatalf("store 失败: %v", err)
	}
	req := protocol.ContextRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: msg.ItemID}}
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "context", req, nil); err != nil {
		t.Fatalf("首次 context 失败: %v", err)
	}

	// 另一个服务来取同一条 work：permission_denied。
	if err := callService(t, st.sessionURL, "intruder", "session", work, "context", req, nil); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("越权 context 应 permission_denied: %v", err)
	}

	// 陌生服务（不是该 work 的 agent / owner / 入口）cancel：permission_denied。
	if err := callService(t, st.sessionURL, "intruder", "session", work, "work_cancel", map[string]any{"work": work}, nil); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("陌生服务 cancel 应 permission_denied: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := spv2.Dial(ctx, st.sessionURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// 自称 runtime 的陌生方不能把 work 置终态：帧里的 authority 不再被采信。
	claimed, err := spv2.NewCall(work,
		spv2.AgentRef("mallory").WithAuthority(spv2.AuthorityRuntime),
		spv2.ServiceRef("session"), "work_cancel", map[string]any{"work": work})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Call(ctx, claimed); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("自称 runtime 的陌生方 cancel 应 permission_denied: %v", err)
	}

	// 被拒之后 work 仍可读（零副作用），随后由账本事实（该 work 的 agent）把它置终态。
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "context", req, nil); err != nil {
		t.Fatalf("被拒的 cancel 不应影响 work（agent 仍能取 context）: %v", err)
	}
	agentCall, err := spv2.NewCall(work, spv2.ServiceRef("reasoner"),
		spv2.ServiceRef("session"), "work_cancel", map[string]any{"work": work})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Call(ctx, agentCall); err != nil {
		t.Fatalf("该 work 的 agent cancel 应成功: %v", err)
	}
	if err := callService(t, st.sessionURL, "reasoner", "session", work, "context", req, nil); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("终态 work 的 context 应 conflict: %v", err)
	}
}
