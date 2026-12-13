package tests

// spec §17.2 红队六条红线的成组验收（一组一个 t.Run，失败信息直接点名红线）：
//   掩耳盗铃 / 声东击西 / 狐假虎威 / 概念漂移 / 多此一举 / 指鹿为马。
// 能用进程内真协议的就用进程内（快）；work 状态机与 authority 用真 session 进程（真库）。

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// TestRedTeamGroup 是六条红线的成组验收入口。
func TestRedTeamGroup(t *testing.T) {
	t.Run("掩耳盗铃：丢帧必须有账号，调用方不能空等", testRedTeamDropped)
	t.Run("声东击西：to 与服务卡不符必须拒绝", testRedTeamMisdirection)
	t.Run("狐假虎威：自称权限的无关方不能控制 work", testRedTeamImpersonation)
	t.Run("概念漂移：帧字段/文档键名只允许一套", testRedTeamConceptDrift)
	t.Run("多此一举：账本表只允许 memory 一处、退役名不得复活", testRedTeamSingleton)
	t.Run("指鹿为马：终态/renew/非法状态转移必须 conflict", testRedTeamStateMachine)
}

// testRedTeamDropped：坏帧被丢要计数（不是静默吞掉）；handler 报错要有错误计数。
func testRedTeamDropped(t *testing.T) {
	srv := newStubServer(t, "peer", "红队对端", spv2.Method{Name: "boom", Shape: spv2.ShapeCall})
	srv.Handle("boom", func(_ context.Context, _ *spv2.Call) error {
		return spv2.ErrCode(spv2.CodeInternal, "下游拒收（测试注入）", true, nil)
	})
	h := serveStub(t, srv)
	c := dialSPV2(t, wsURL(h))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, err := spv2.NewCall("w-red", spv2.ServiceRef("e2e"), spv2.ServiceRef("peer"), "boom", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(ctx, call); err == nil {
		t.Fatal("handler 报错时调用方必须拿到错误（不能空等/假成功）")
	}
	if !metricHas(srv, "sump_errors_total", map[string]string{"code": spv2.CodeInternal}) {
		t.Fatalf("handler 错误没有进 sump_errors_total: %+v", srv.Metrics().Snapshot())
	}

	// 坏帧：裸连接发 hello 后发一段解不开的字节，必须计 dropped{reason=undecodable} 并断开。
	raw, _, err := websocket.DefaultDialer.Dial(wsURL(h), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	hello, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("e2e"), spv2.ServiceRef("peer"), "hello", map[string]any{"protocol": spv2.ProtocolVersion})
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
	_, _, _ = raw.ReadMessage() // hello 回执
	_ = raw.WriteMessage(websocket.BinaryMessage, []byte{0xff, 0xfe, 0xfd})
	_ = raw.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := raw.ReadMessage(); err == nil {
		t.Fatal("坏帧之后服务端应收掉连接（不能继续假装正常）")
	}
	waitMetric(t, srv, "sump_dropped_total", map[string]string{"reason": "undecodable"})
}

// testRedTeamMisdirection：to 指向别的服务时，接收方必须拒绝且 handler 不执行。
func testRedTeamMisdirection(t *testing.T) {
	var handled int32
	srv := newStubServer(t, "peer", "红队对端", spv2.Method{Name: "echo", Shape: spv2.ShapeCall})
	srv.Handle("echo", func(_ context.Context, c *spv2.Call) error {
		handled++
		return c.Reply("ok")
	})
	h := serveStub(t, srv)
	c := dialSPV2(t, wsURL(h))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if rp := callJumpFrom(t, c, "e2e", "other-service", "echo", nil, ctx); rp.OK {
		t.Fatal("to 不是本服务时不应被受理")
	} else if !strings.Contains(rp.Error, "invalid_argument") {
		t.Fatalf("目标不符应 invalid_argument: %s", rp.Error)
	}
	if handled != 0 {
		t.Fatal("目标不符的 call 进了 handler")
	}
}

// testRedTeamImpersonation：没有账本事实（不是该 work 的 agent / owner / 入口）就不能控制 work；
// 帧里自称 runtime / owner 不再授予任何权限（spec §6.5；第四步 B4 的「身份 + 账本事实」口径）。
//
// 严格模式（第四步 B）：攻击者身份（mallory / e2e）也是**登记过的合法服务身份**，只是与该
// work 无关——被拒的原因必须是 permission_denied（身份的账本事实不成立），而不是连不上。
func testRedTeamImpersonation(t *testing.T) {
	h, sessURL := startStrictRedTeamStack(t)
	workID := "w-impersonate"
	// 会话入口是 portal：调用方 e2e 既不是 agent（reasoner）也不是 owner / 入口，取消必须被拒。
	// 旧口径里 e2e 靠自称 authority 拿到权限——这条旁路已关闭。
	contextWorkStrict(t, h, sessURL, "rt-impersonate", workID, "portal")
	e2e := h.DialAs(t, "e2e", sessURL)
	mallory := h.DialAs(t, "mallory", sessURL)
	ctx := mustCtx(t)

	// 陌生方自称 runtime / owner：authority 不被采信，身份不属于该 work 就拒绝。
	for _, tc := range []struct {
		name string
		ref  spv2.Ref
	}{
		{"自称 runtime 的陌生方", spv2.AgentRef("mallory").WithAuthority(spv2.AuthorityRuntime)},
		{"自称 owner 的陌生方", spv2.HumanRef("mallory").WithAuthority(spv2.AuthorityOwner)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rp := redTeamCallRef(t, mallory, tc.ref, "session", "work_cancel", map[string]any{"work": workID}, ctx)
			if rp.OK {
				t.Fatal("没有账本事实的身份 cancel 必须被拒（自称的 authority 不能授予权限）")
			}
			if !strings.Contains(rp.Error, "permission_denied") {
				t.Fatalf("cancel 越权错误码错误: %s", rp.Error)
			}
		})
	}

	// 普通服务身份（既非 agent / owner 也非入口）同样被拒。
	if rp := callJumpFrom(t, e2e, "e2e", "session", "work_cancel", map[string]any{"work": workID}, ctx); rp.OK {
		t.Fatal("普通身份 cancel 必须被拒")
	} else if !strings.Contains(rp.Error, "permission_denied") {
		t.Fatalf("cancel 越权错误码错误: %s", rp.Error)
	}
	// 拒绝必须零副作用：work 仍在运行（没被取消）。
	get, err := spv2.NewCall(workID, spv2.ServiceRef("reasoner"), spv2.ServiceRef("session"), "work_get", map[string]any{"work": workID})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := h.DialAs(t, "reasoner", sessURL).Call(ctx, get)
	if err != nil {
		t.Fatalf("work_get 失败: %v", err)
	}
	var ledger struct {
		Work spv2.Work `msgpack:"work"`
	}
	if err := protocol.DecodeRaw(resp.Body, &ledger); err != nil {
		t.Fatalf("work_get 回执无法解码: %v", err)
	}
	if ledger.Work.Status == spv2.WorkCancelled {
		t.Fatal("被拒的 cancel 不应改动 work 状态")
	}
}

// testRedTeamConceptDrift：帧字段只允许 spec 那一套。
func testRedTeamConceptDrift(t *testing.T) {
	want := map[string]bool{
		"v": true, "id": true, "type": true, "work": true, "from": true, "to": true,
		"method": true, "reply_to": true, "call_id": true, "report_to": true,
		"content_type": true, "schema": true,
		"idempotency_key": true, "stream": true, "status": true, "error": true, "body": true,
		"cap": true,
	}
	typ := reflect.TypeOf(spv2.Frame{})
	for i := 0; i < typ.NumField(); i += 1 {
		f := typ.Field(i)
		key := strings.Split(f.Tag.Get("msgpack"), ",")[0]
		if !want[key] {
			t.Fatalf("帧字段 %s 的线路键 %q 不在 spec 字段表里（概念漂移）", f.Name, key)
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Fatalf("帧缺少 spec 字段: %v", want)
	}
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "concepts", "spv2.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(doc)
	for _, key := range []string{"reply_to", "call_id", "report_to", "content_type", "idempotency_key", "work", "from", "to"} {
		if !strings.Contains(text, key) {
			t.Fatalf("spec 文档里没有线路键 %q（代码与文档不一致）", key)
		}
	}
}

// testRedTeamSingleton：works / work_messages 的建表语句只允许在 memory 出现一次；
// 退役名 user_message / UserMessagePayload 不得在源码里复活（防两套词并存）。
func testRedTeamSingleton(t *testing.T) {
	counts := map[string]int{}
	paths := map[string][]string{}
	legacyHits := map[string][]string{}
	for _, needle := range []string{"CREATE TABLE IF NOT EXISTS works (", "CREATE TABLE IF NOT EXISTS work_messages ("} {
		counts[needle] = 0
	}
	root := filepath.Join("..", "..", "src")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		// src/spv2 是协议参考实现（库，不是服务）；红线约束的是"生产服务里只允许 memory 一处"。
		if strings.Contains(filepath.ToSlash(path), "/src/spv2/") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		s := string(data)
		for _, legacy := range []string{"user_message", "UserMessagePayload"} {
			if strings.Contains(s, legacy) {
				legacyHits[legacy] = append(legacyHits[legacy], path)
			}
		}
		for needle := range counts {
			if strings.Contains(s, needle) {
				counts[needle] += 1
				paths[needle] = append(paths[needle], path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for legacy, hits := range legacyHits {
		t.Fatalf("已删除的入口 %q 死灰复燃（退役名不得复活）: %v", legacy, hits)
	}
	for needle, n := range counts {
		if n != 1 {
			t.Fatalf("%q 出现 %d 次（只允许 memory 域一处）: %v", needle, n, paths[needle])
		}
		// 红线是"生产服务里只有一处"。门面 memory 已整模块删除，works / work_messages 的
		// 数据归属留在 session（store 在 src/session/store），经验类表在 experience；
		// 因此判定范围是记忆域现存的两个模块；"只有一处"不变。
		if p := filepath.ToSlash(paths[needle][0]); !strings.Contains(p, "/src/session/") &&
			!strings.Contains(p, "/src/experience/") {
			t.Fatalf("%q 不在记忆域（src/session|src/experience）: %v", needle, paths[needle][0])
		}
	}
}

// testRedTeamStateMachine：done 后 cancel、stalled 直接 done 都必须 conflict；
// 状态推进的权限来自账本事实（该 work 的 agent），自称 runtime 的陌生方不能推进。
//
// 严格模式（第四步 B）：陌生方 mallory 与 agent reasoner 都是登记过的合法身份，各自用
// h.DialAs 签名连接——被拒的仍是 permission_denied（不是握手失败）。
func testRedTeamStateMachine(t *testing.T) {
	h, sessURL := startStrictRedTeamStack(t)
	workID := "w-statetest"
	contextWorkStrict(t, h, sessURL, "rt-state", workID, "e2e")
	ctx := mustCtx(t)
	reasoner := h.DialAs(t, "reasoner", sessURL)
	mallory := h.DialAs(t, "mallory", sessURL)
	// work_open 的调用方是 reasoner，它就是这条 work 的 agent（账本事实）。
	agentRef := spv2.ServiceRef("reasoner")

	// 自称 runtime 的陌生方：authority 不被采信，permission_denied 且不改状态。
	stranger := redTeamCallRef(t, mallory, spv2.AgentRef("mallory").WithAuthority(spv2.AuthorityRuntime),
		"session", "work_update", map[string]any{"work": workID, "status": spv2.WorkDone}, ctx)
	if stranger.OK {
		t.Fatal("自称 runtime 的陌生方 work_update 必须被拒")
	} else if !strings.Contains(stranger.Error, "permission_denied") {
		t.Fatalf("陌生方 work_update 的错误码错误: %s", stranger.Error)
	}

	update, err := spv2.NewCall(workID, agentRef, spv2.ServiceRef("session"), "work_update", map[string]any{"work": workID, "status": spv2.WorkDone})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reasoner.Call(ctx, update); err != nil {
		t.Fatalf("running→done 应允许（agent 的账本事实）: %v", err)
	}
	cancelCall, err := spv2.NewCall(workID, agentRef, spv2.ServiceRef("session"), "work_cancel", map[string]any{"work": workID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reasoner.Call(ctx, cancelCall); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("done 之后 cancel 应 conflict: %v", err)
	}

	// 另一条 work：stalled 直接 done 必须 conflict（stalled 只能 renew→running 或 cancel）。
	workID2 := "w-stalled"
	contextWorkStrict(t, h, sessURL, "rt-stalled", workID2, "e2e")
	stall, err := spv2.NewCall(workID2, agentRef, spv2.ServiceRef("session"), "work_update", map[string]any{"work": workID2, "status": spv2.WorkStalled})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reasoner.Call(ctx, stall); err != nil {
		t.Fatalf("running→stalled 应允许: %v", err)
	}
	done, err := spv2.NewCall(workID2, agentRef, spv2.ServiceRef("session"), "work_update", map[string]any{"work": workID2, "status": spv2.WorkDone})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reasoner.Call(ctx, done); !spv2.IsCode(err, spv2.CodeConflict) {
		t.Fatalf("stalled→done 应 conflict: %v", err)
	}
}

// ---------- 辅助 ----------

func mustCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// redTeamCallRef 以给定 Ref 发一次原生调用（work 取 NewID 的未登记 trace）：
// 用来构造「自称 runtime / owner」这类帧——authority 字段不再授予任何权限。
func redTeamCallRef(t *testing.T, c *spv2.Client, from spv2.Ref, to, action string, input any, ctx context.Context) callResult {
	t.Helper()
	call, err := spv2.NewCall(spv2.NewID(), from, spv2.ServiceRef(to), action, input)
	if err != nil {
		t.Fatalf("构造 %s 调用失败: %v", action, err)
	}
	resp, err := c.Call(ctx, call)
	if err != nil {
		return callResult{Error: err.Error()}
	}
	return callResult{OK: true, Data: resp.Body}
}

func metricHas(srv *spv2.Server, name string, labels map[string]string) bool {
	for _, m := range srv.Metrics().Snapshot() {
		if m.Name != name {
			continue
		}
		ok := true
		for k, v := range labels {
			if m.Labels[k] != v {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func waitMetric(t *testing.T, srv *spv2.Server, name string, labels map[string]string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if metricHas(srv, name, labels) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("指标 %s%v 没出现: %+v", name, labels, srv.Metrics().Snapshot())
}

// startStrictRedTeamStack 起严格模式的「设置中心 + session / experience」两进程栈，
// 返回助手与 session URL。本文件的 work 状态机 / authority 用例只调账本类方法，全部在 session 上。
//
// 名字分两类：真服务 session / experience；攻击者与调用方身份 reasoner（该 work 的 agent）、
// e2e（普通服务身份）、mallory（自称 runtime / owner 的陌生方）。后三者都只是**登记过的
// 合法身份**（h.DialAs 首次使用时生成密钥并以占位地址登记），红队证的是「有身份、没账本事实
// → permission_denied」，而不是「连不上」。
func startStrictRedTeamStack(t *testing.T) (*authHarness, string) {
	t.Helper()
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "e2e", "mallory")
	h.Bootstrap(t)
	centerURL := startRealSettingsCenter(t, h)
	sessURL, _ := startStrictSessionStack(t, h, centerURL)
	return h, sessURL
}

// contextWorkStrict 用固定 work id 从 reasoner 身份登记 work / 任务（work_open）。
// entry 是会话入口（work_open 的 Boss）：它只是账本事实，不授予自称权限。
// 严格模式下 reasoner 的身份由 h.DialAs 的签名连接给出（from.id = 连接身份）。
func contextWorkStrict(t *testing.T, h *authHarness, sessURL, cid, workID, entry string) {
	t.Helper()
	c := h.DialAs(t, "reasoner", sessURL)
	ctx := mustCtx(t)
	call, err := spv2.NewCall(workID, spv2.ServiceRef("reasoner"), spv2.ServiceRef("session"), "work_open", protocol.WorkOpenPayload{
		Work: workID, ConversationID: cid, TaskName: "红队", Boss: entry,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(ctx, call); err != nil {
		t.Fatalf("work_open 建 work 失败: %v", err)
	}
}
