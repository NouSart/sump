package tests

// context/2 的公开入口（真二进制：session + experience，直连不经过门面）：
// work_open 登记 → store 产生触发条目 → session.context 返回基座，调用方（测试镜像
// reasoner 的拼装，见 peerContextComposed）再注入 experience 四节。
// 断言与迁移前的 memory/tests/context_test.go 一致：任务/归属/四态、快照复用、
// 越权拒绝、终态冲突。全走网络，不 import 任何业务模块。
//
// 严格模式（第四步 B）：设置中心与 session / experience 都用登记身份启动（h.Args），
// 测试里的每个调用方身份（reasoner / intruder / mallory）也先 h.Enroll 再用 h.DialAs
// 签名连接。越权用例因此验的是「合法身份但对该 work 没有账本事实 → permission_denied」，
// 而不是「连不上」——断言口径与迁移前一致（仍是 permission_denied / conflict）。

import (
	"context"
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

// peerStack 是 session + experience 两进程（注册到严格模式的真设置中心），
// 外加登记身份的助手（每个调用方身份都从它签名连接）。
type peerStack struct {
	h             *authHarness
	sessionURL    string
	experienceURL string
}

// startPeerStack 起「严格模式设置中心 + session + experience」三进程，并登记本文件用到的
// 全部名字（真服务 session / experience，纯调用方身份 reasoner / intruder / mallory）。
func startPeerStack(t *testing.T) peerStack {
	t.Helper()
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "intruder", "mallory")
	h.Bootstrap(t)
	centerURL := startRealSettingsCenter(t, h)
	sessURL, expURL := startStrictSessionStack(t, h, centerURL)
	return peerStack{h: h, sessionURL: sessURL, experienceURL: expURL}
}

// peerCall 以 from 的登记身份直连 url 发一次原生调用并解回执（to 必须是目标服务本名）。
// 严格模式下连接身份来自 hello 验签，帧的 from.id 必须等于它。
func peerCall(t *testing.T, h *authHarness, url, from, to, work, method string, in, out any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn := h.DialAs(t, from, url)
	frame, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef(to), method, in)
	if err != nil {
		return err
	}
	resp, err := conn.Call(ctx, frame)
	if err != nil {
		return err
	}
	if out != nil {
		return protocol.DecodeRaw(resp.Body, out)
	}
	return nil
}

// peerContextComposed 取一次完整上下文：session.context 基座 + experience 现注入。
// 错误原样返回（基座失败就不拼装）；completed 只补 ACK，不调 experience。
func peerContextComposed(t *testing.T, h *authHarness, sessionURL, experienceURL, from, work string, req protocol.ContextRequest, out *protocol.ContextResponse) error {
	t.Helper()
	if err := peerCall(t, h, sessionURL, from, "session", work, "context", req, out); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return composeExperienceOn(ctx, h.DialAs(t, from, experienceURL), from, work, out)
}

// TestContextReturnsBaseAndExperience 验证基座 + experience 注入、快照复用与参数校验。
func TestContextReturnsBaseAndExperience(t *testing.T) {
	st := startPeerStack(t)
	const work = "w-ctx"

	var opened protocol.WorkOpenResult
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: "conv-context", TaskName: "上下文任务", Boss: "reasoner",
	}, &opened); err != nil {
		t.Fatalf("work_open 失败: %v", err)
	}

	var prev, current protocol.StoreResult
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "store", protocol.StorePayload{
		ConversationID: "conv-context", Work: work, TaskID: opened.TaskID, Boss: "reasoner",
		Role: "user", Content: "上一轮", ClientItemID: "reasoner:prev",
	}, &prev); err != nil {
		t.Fatalf("store 上一轮失败: %v", err)
	}
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "store", protocol.StorePayload{
		ConversationID: "conv-context", Work: work, TaskID: opened.TaskID, Boss: "reasoner",
		Role: "user", Content: "给我上下文", ClientItemID: "reasoner:cur",
	}, &current); err != nil {
		t.Fatalf("store 当前轮失败: %v", err)
	}
	if err := peerCall(t, st.h, st.experienceURL, "reasoner", "experience", work, "remember", contextRemember{
		Kind: "偏好", Content: "用户喜欢简洁", Priority: 1,
	}, nil); err != nil {
		t.Fatalf("remember 失败: %v", err)
	}

	var got protocol.ContextResponse
	req := protocol.ContextRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: current.ItemID}}
	if err := peerContextComposed(t, st.h, st.sessionURL, st.experienceURL, "reasoner", work, req, &got); err != nil {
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
	if err := peerContextComposed(t, st.h, st.sessionURL, st.experienceURL, "reasoner", work, req, &second); err != nil {
		t.Fatalf("第二次 context 失败: %v", err)
	}
	if second.SnapshotID != got.SnapshotID {
		t.Fatalf("assembled 应复用快照: %q vs %q", second.SnapshotID, got.SnapshotID)
	}

	// 空 work / 缺触发必须 invalid_argument，不能静默返回空上下文。
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "context", protocol.ContextRequest{}, nil); err == nil {
		t.Fatal("空 context 请求应失败")
	} else if !strings.Contains(err.Error(), "work 必填") {
		t.Fatalf("错误应说明 work 必填: %v", err)
	}
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "context", protocol.ContextRequest{Work: work}, nil); err == nil {
		t.Fatal("缺 trigger 的 context 应失败")
	}
}

// TestContextAuthorityAndTerminal：work 已存在时只有它的 agent/owner/entry 能取；
// 终态 work 不能再要 context。
func TestContextAuthorityAndTerminal(t *testing.T) {
	st := startPeerStack(t)
	const work = "trace-test"

	var opened protocol.WorkOpenResult
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: "conv-auth", TaskName: "权限任务", Boss: "reasoner",
	}, &opened); err != nil {
		t.Fatalf("work_open 失败: %v", err)
	}
	var msg protocol.StoreResult
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "store", protocol.StorePayload{
		ConversationID: "conv-auth", Work: work, TaskID: opened.TaskID, Boss: "reasoner",
		Role: "user", Content: "跑", ClientItemID: "reasoner:a1",
	}, &msg); err != nil {
		t.Fatalf("store 失败: %v", err)
	}
	req := protocol.ContextRequest{Work: work, Trigger: protocol.Trigger{Kind: "user", Item: msg.ItemID}}
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "context", req, nil); err != nil {
		t.Fatalf("首次 context 失败: %v", err)
	}

	// 另一个服务（合法登记身份 intruder，但不是该 work 的 agent / owner / 入口）来取同一条 work：
	// permission_denied——身份是真的，缺的是账本事实。
	if err := peerCall(t, st.h, st.sessionURL, "intruder", "session", work, "context", req, nil); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("越权 context 应 permission_denied: %v", err)
	}

	// 陌生服务（不是该 work 的 agent / owner / 入口）cancel：permission_denied。
	if err := peerCall(t, st.h, st.sessionURL, "intruder", "session", work, "work_cancel", map[string]any{"work": work}, nil); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("陌生服务 cancel 应 permission_denied: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 自称 runtime 的陌生方（mallory 是登记过的合法身份，只是与该 work 无关）不能把 work 置终态：
	// 帧里的 authority 不再被采信。
	mallory := st.h.DialAs(t, "mallory", st.sessionURL)
	claimed, err := spv2.NewCall(work,
		spv2.AgentRef("mallory").WithAuthority(spv2.AuthorityRuntime),
		spv2.ServiceRef("session"), "work_cancel", map[string]any{"work": work})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mallory.Call(ctx, claimed); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("自称 runtime 的陌生方 cancel 应 permission_denied: %v", err)
	}

	// 被拒之后 work 仍可读（零副作用），随后由账本事实（该 work 的 agent）把它置终态。
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "context", req, nil); err != nil {
		t.Fatalf("被拒的 cancel 不应影响 work（agent 仍能取 context）: %v", err)
	}
	agent := st.h.DialAs(t, "reasoner", st.sessionURL)
	agentCall, err := spv2.NewCall(work, spv2.ServiceRef("reasoner"),
		spv2.ServiceRef("session"), "work_cancel", map[string]any{"work": work})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Call(ctx, agentCall); err != nil {
		t.Fatalf("该 work 的 agent cancel 应成功: %v", err)
	}
	if err := peerCall(t, st.h, st.sessionURL, "reasoner", "session", work, "context", req, nil); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("终态 work 的 context 应 conflict: %v", err)
	}
}
