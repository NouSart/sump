package tests

// 整理 / 固化流程端到端：用户消息进整理池 → consolidate 调 reasoner.think →
// 写入长期记忆并回写整理池标记。
//
// 会话库属于 session 服务：本文件起一个只实现所需 method 的假 session 对端（真 /spv2 网络桩），
// 不 import 任何 session 包，也不直接打开会话库；「用户消息入池、助手答复不入池」与
// mark / retry 的语义按 session 的对外行为在桩里复刻。原文只出现在候选与提示词里。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	experiencepayloads "github.com/NouSart/sump/experience/payloads"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// fakeStagingMaxAttempts 与 session 的 StagingMaxAttempts 对齐：到上限标 failed。
const fakeStagingMaxAttempts = 3

// ---------- 假 session 对端 ----------

// fakeSessionPeer 是一个真的 /spv2 服务：只实现整理流程用到的会话侧 method。
type fakeSessionPeer struct {
	srv  *spv2.Server
	http *httptest.Server

	mu     sync.Mutex
	nextID int64
	stored []protocol.StorePayload
	items  []experiencepayloads.StagedItem
}

// stagingCounts 是整理池各状态的条数（对应 session 的 StagingCounts）。
type stagingCounts struct {
	Pending int
	Done    int
	Skipped int
	Failed  int
}

func startFakeSessionPeer(t *testing.T, centerURL string) *fakeSessionPeer {
	t.Helper()
	f := &fakeSessionPeer{}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "session", Actor: spv2.ServiceRef("session"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "store", Shape: spv2.ShapeCall},
			{Name: "staged_pending", Shape: spv2.ShapeCall},
			{Name: "staged_mark", Shape: spv2.ShapeCall},
			{Name: "staged_retry", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.srv = srv
	srv.Handle("store", f.handleStore)
	srv.Handle("staged_pending", f.handleStagedPending)
	srv.Handle("staged_mark", f.handleStagedMark)
	srv.Handle("staged_retry", f.handleStagedRetry)
	f.http = httptest.NewServer(srv.Handler())
	t.Cleanup(f.http.Close)
	registerService(t, centerURL, "session", f.URL())
	return f
}

func (f *fakeSessionPeer) URL() string {
	return "ws" + strings.TrimPrefix(f.http.URL, "http") + "/spv2"
}

// handleStore 复刻 session 的落库派生：只有用户消息进整理池，助手答复 / 其它 kind 不进。
func (f *fakeSessionPeer) handleStore(_ context.Context, call *spv2.Call) error {
	var p protocol.StorePayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "store body 无效: "+err.Error(), false, nil)
	}
	f.mu.Lock()
	f.stored = append(f.stored, p)
	if p.Role == "user" && (p.Kind == "" || p.Kind == "user") {
		f.nextID++
		cid := p.ConversationID
		if cid == "" {
			cid = "default"
		}
		f.items = append(f.items, experiencepayloads.StagedItem{
			ID: f.nextID, ConversationID: cid, Role: p.Role, Content: p.Content,
			Status: "pending", CreatedAt: time.Now().Format(time.RFC3339Nano),
		})
	}
	id := f.nextID
	f.mu.Unlock()
	return call.Reply(protocol.StoreResult{ItemID: fmt.Sprintf("item-%d", id), Seq: id})
}

func (f *fakeSessionPeer) handleStagedPending(_ context.Context, call *spv2.Call) error {
	var p struct {
		Limit int `msgpack:"limit"`
	}
	if err := call.Frame.DecodeBody(&p); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "staged_pending body 无效: "+err.Error(), false, nil)
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 20
	}
	f.mu.Lock()
	var out experiencepayloads.StagedPendingResult
	for _, it := range f.items {
		if it.Status != "pending" {
			continue
		}
		if len(out.Items) >= limit {
			break
		}
		out.Items = append(out.Items, it)
	}
	f.mu.Unlock()
	return call.Reply(out)
}

func (f *fakeSessionPeer) handleStagedMark(_ context.Context, call *spv2.Call) error {
	var p struct {
		ID      int64  `msgpack:"id"`
		Status  string `msgpack:"status"`
		LastErr string `msgpack:"last_error"`
	}
	if err := call.Frame.DecodeBody(&p); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "staged_mark body 无效: "+err.Error(), false, nil)
	}
	switch p.Status {
	case "done", "skipped", "failed":
	default:
		return call.ReplyError(spv2.CodeInvalidArgument, "mark staged: 非法状态 "+p.Status, false, nil)
	}
	f.mu.Lock()
	for i := range f.items {
		if f.items[i].ID == p.ID {
			f.items[i].Status = p.Status
			f.items[i].LastError = p.LastErr
		}
	}
	f.mu.Unlock()
	return call.Reply(map[string]any{"ok": true})
}

func (f *fakeSessionPeer) handleStagedRetry(_ context.Context, call *spv2.Call) error {
	var p struct {
		ID      int64  `msgpack:"id"`
		LastErr string `msgpack:"last_error"`
	}
	if err := call.Frame.DecodeBody(&p); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "staged_retry body 无效: "+err.Error(), false, nil)
	}
	f.mu.Lock()
	for i := range f.items {
		if f.items[i].ID != p.ID {
			continue
		}
		f.items[i].Attempts++
		f.items[i].LastError = p.LastErr
		// 与 session 一致：未到上限留在 pending，到了上限标 failed。
		if f.items[i].Attempts >= fakeStagingMaxAttempts {
			f.items[i].Status = "failed"
		} else {
			f.items[i].Status = "pending"
		}
	}
	f.mu.Unlock()
	return call.Reply(map[string]any{"ok": true})
}

// counts 返回整理池各状态条数（对应 session 的 StagingCounts）。
func (f *fakeSessionPeer) counts() stagingCounts {
	f.mu.Lock()
	defer f.mu.Unlock()
	var c stagingCounts
	for _, it := range f.items {
		switch it.Status {
		case "pending":
			c.Pending++
		case "done":
			c.Done++
		case "skipped":
			c.Skipped++
		case "failed":
			c.Failed++
		}
	}
	return c
}

// storedRoles 返回假 session 收到的消息角色序列（证明助手答复确实到了会话侧、只是没进池）。
func (f *fakeSessionPeer) storedRoles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.stored))
	for _, p := range f.stored {
		out = append(out, p.Role)
	}
	return out
}

// ---------- 测试侧的网络调用 ----------

// callSession 以测试身份向假 session 发一次原生调用（与 experience 走同一条线）。
func callSession(t *testing.T, sessionURL, work, method string, in, out any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := spv2.Dial(ctx, sessionURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call, err := spv2.NewCall(work, spv2.ServiceRef("tester"), spv2.ServiceRef("session"), method, in)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := conn.Call(ctx, call)
	if err != nil {
		return err
	}
	if out != nil {
		return resp.DecodeBody(out)
	}
	return nil
}

// storeSessionMessage 经网络向假 session 记一条会话消息（准备待处理材料）。
func storeSessionMessage(t *testing.T, sessionURL, cid, role, content string) {
	t.Helper()
	if err := callSession(t, sessionURL, "w-consolidate", "store", protocol.StorePayload{
		ConversationID: cid, Work: "w-consolidate",
		ClientItemID: "reasoner:" + spv2.NewID(),
		Role:         role, Content: content,
	}, nil); err != nil {
		t.Fatalf("store 失败: %v", err)
	}
}

// pendingStaged 经网络读待处理候选（experience 读的是同一个 method）。
func pendingStaged(t *testing.T, sessionURL string) []experiencepayloads.StagedItem {
	t.Helper()
	var out experiencepayloads.StagedPendingResult
	if err := callSession(t, sessionURL, "w-consolidate", "staged_pending", map[string]any{"limit": 20}, &out); err != nil {
		t.Fatalf("staged_pending 失败: %v", err)
	}
	return out.Items
}

// pendingID 取当前唯一的待整理候选 id（测试里铺一条就取一条）。
func pendingID(t *testing.T, sessionURL string) int64 {
	t.Helper()
	items := pendingStaged(t, sessionURL)
	if len(items) != 1 {
		t.Fatalf("应有 1 条待整理候选: %+v", items)
	}
	return items[0].ID
}

// ---------- 假 reasoner ----------

// consolidateReasoner 是只实现 think 的 reasoner 替身：回复内容可切换。
type consolidateReasoner struct {
	http *httptest.Server

	mu   sync.Mutex
	text string
}

func startConsolidateReasoner(t *testing.T, centerURL string) *consolidateReasoner {
	t.Helper()
	r := &consolidateReasoner{}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "reasoner", Actor: spv2.ServiceRef("reasoner"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "think", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Handle("think", func(_ context.Context, call *spv2.Call) error {
		r.mu.Lock()
		text := r.text
		r.mu.Unlock()
		return call.Reply(protocol.ThinkResult{Text: text})
	})
	r.http = httptest.NewServer(srv.Handler())
	t.Cleanup(r.http.Close)
	registerService(t, centerURL, "reasoner", r.URL())
	return r
}

func (r *consolidateReasoner) URL() string {
	return "ws" + strings.TrimPrefix(r.http.URL, "http") + "/spv2"
}

func (r *consolidateReasoner) setText(text string) {
	r.mu.Lock()
	r.text = text
	r.mu.Unlock()
}

// consolidateUntilReady 处理「reasoner 刚注册、experience 名册未更新」的时序。
func consolidateUntilReady(t *testing.T, experienceURL string) (experiencepayloads.ConsolidateResult, error) {
	t.Helper()
	for i := 0; i < 30; i++ {
		var res experiencepayloads.ConsolidateResult
		err := callMemory(t, experienceURL, "consolidate", struct{}{}, &res)
		if err == nil {
			return res, nil
		}
		if !strings.Contains(err.Error(), "未知目标服务") {
			return experiencepayloads.ConsolidateResult{}, err
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("consolidate 重试超时：experience 名册中始终未见 reasoner")
	return experiencepayloads.ConsolidateResult{}, nil
}

func TestConsolidateArchivesStagedCandidates(t *testing.T) {
	sc := startStubCenter(t)
	srv := startExperience(t, sc.URL(), 12)
	sess := startFakeSessionPeer(t, sc.URL())
	stub := startConsolidateReasoner(t, sc.URL())
	waitRosterName(t, srv, "session")
	waitRosterName(t, srv, "reasoner")
	if _, addr, err := srv.Resolve("session"); err != nil || addr != sess.URL() {
		t.Fatalf("session 名册解析失败: addr=%q err=%v want=%q", addr, err, sess.URL())
	}
	if _, addr, err := srv.Resolve("reasoner"); err != nil || addr != stub.URL() {
		t.Fatalf("reasoner 名册解析失败: addr=%q err=%v want=%q", addr, err, stub.URL())
	}

	// remember 的 salience 参数要校验；合法值只升不降。
	var bad experiencepayloads.RememberResult
	if err := callMemory(t, srv.WsURL(), "remember", experiencepayloads.RememberPayload{Kind: "身份", Content: "测试记忆", Salience: 1.5}, &bad); err == nil {
		t.Fatal("salience 越界应报错")
	}
	var first experiencepayloads.RememberResult
	if err := callMemory(t, srv.WsURL(), "remember", experiencepayloads.RememberPayload{Kind: "身份", Content: "会合并的记忆", Salience: 0.2}, &first); err != nil || !first.Created {
		t.Fatalf("remember 失败: %+v err=%v", first, err)
	}
	var merged experiencepayloads.RememberResult
	if err := callMemory(t, srv.WsURL(), "remember", experiencepayloads.RememberPayload{Kind: "身份", Content: "会合并的记忆", Salience: 0.9}, &merged); err != nil || merged.Created {
		t.Fatalf("重复 remember 应幂等合并: %+v err=%v", merged, err)
	}
	entries, err := srv.sh.Longterm.ListActive()
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := findEntry(entries, "会合并的记忆"); !ok || e.Salience != 0.9 {
		t.Fatalf("salience 应只升不降: %+v", e)
	}

	// 用户消息进入整理池；助手答复不进。
	storeSessionMessage(t, sess.URL(), "c1", "user", "我住在杭州")
	storeSessionMessage(t, sess.URL(), "c1", "assistant", "好的")
	if c := sess.counts(); c.Pending != 1 {
		t.Fatalf("整理池应只有 1 条用户候选: pending=%d", c.Pending)
	}
	if roles := sess.storedRoles(); len(roles) != 2 || roles[0] != "user" || roles[1] != "assistant" {
		t.Fatalf("会话侧应收到两条消息（助手答复只是不入池）: %v", roles)
	}

	pid := pendingID(t, sess.URL())
	stub.setText("结果：\n```json\n" + fmt.Sprintf(`[{"id":%d,"keep":true,"kind":"身份","content":"住在杭州","salience":0.7,"priority":0,"durability":"durable","reason":"稳定事实"}]`, pid) + "\n```")
	res, err := consolidateUntilReady(t, srv.WsURL())
	if err != nil {
		t.Fatalf("consolidate 失败: %v", err)
	}
	if res.Processed != 1 || res.Archived != 1 || res.Failed != 0 {
		t.Fatalf("整理结果不符: %+v", res)
	}
	entries, err = srv.sh.Longterm.ListActive()
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := findEntry(entries, "住在杭州"); !ok || e.Salience != 0.7 {
		t.Fatalf("整理后的长期记忆不符: %+v", e)
	}
	if c := sess.counts(); c.Pending != 0 || c.Done != 1 {
		t.Fatalf("整理池计数不符: pending=%d done=%d", c.Pending, c.Done)
	}

	// 冲突 keep_old：模型选择保留旧条目 → 新候选 skipped，旧条目不动。
	storeSessionMessage(t, sess.URL(), "c1", "user", "我养了一只猫")
	pid = pendingID(t, sess.URL())
	stub.setText(fmt.Sprintf(`[{"id":%d,"keep":true,"kind":"身份","content":"养猫","salience":0.5,"priority":0,"durability":"durable","conflicts":[{"id":%d,"resolution":"keep_old"}]}]`, pid, merged.ID))
	res, err = consolidateUntilReady(t, srv.WsURL())
	if err != nil {
		t.Fatalf("keep_old 冲突不应报错: %v", err)
	}
	if res.Skipped != 1 || res.Conflicts != 1 {
		t.Fatalf("keep_old 应跳过候选: %+v", res)
	}
	if entries, err = srv.sh.Longterm.ListActive(); err != nil {
		t.Fatal(err)
	}
	if _, ok := findEntry(entries, "养猫"); ok {
		t.Fatal("keep_old 不应写入新条目")
	}

	// transient：只属于当前任务，不入长期记忆。
	storeSessionMessage(t, sess.URL(), "c1", "user", "今天有点热")
	pid = pendingID(t, sess.URL())
	stub.setText(fmt.Sprintf(`[{"id":%d,"keep":true,"kind":"事件","content":"今天有点热","salience":0.2,"priority":0,"durability":"transient"}]`, pid))
	res, err = consolidateUntilReady(t, srv.WsURL())
	if err != nil || res.Skipped != 1 {
		t.Fatalf("transient 应跳过: %+v err=%v", res, err)
	}

	// 模型输出坏掉：整批不落共享库，候选留在池里重试。
	stub.setText("这不是 JSON")
	storeSessionMessage(t, sess.URL(), "c1", "user", "再记一条")
	var dummy experiencepayloads.ConsolidateResult
	if err := callMemory(t, srv.WsURL(), "consolidate", struct{}{}, &dummy); err == nil {
		t.Fatal("模型输出坏掉时应报错")
	}
	if c := sess.counts(); c.Pending != 1 || c.Done != 1 || c.Skipped != 2 {
		t.Fatalf("失败候选应留在 pending: pending=%d done=%d skipped=%d", c.Pending, c.Done, c.Skipped)
	}
	if items := pendingStaged(t, sess.URL()); len(items) != 1 || items[0].Content != "再记一条" || items[0].Attempts != 1 || items[0].LastError == "" {
		t.Fatalf("失败候选应记一次重试并留在池里: %+v", items)
	}
}
