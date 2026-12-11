package tests

// 名片契约测试（WP-1.2b-e 第3步）：用真三进程栈断言骨架派生出的 provides 与迁移前
// d80fe83 的手写期望逐条相同（Action / Tool / LongRunning / Batchable 四项）。
//
// 三组断言：
//  1. session 自身派生 provides 与迁移前 session 手写 provides 逐条一致（19 条，全部 Tool=false）
//  2. experience 自身派生 provides 与迁移前 experience 手写 provides 逐条一致（10 条，dig/remember/shared_sessions Tool=true）
//  3. 门面注册出的 provides 与迁移前门面手写 provides 逐条一致（30 条；控制面方法另列不参与对比但全部 Tool=false）
//     暴露给模型的工具恰好仍是 dig/remember/shared_sessions 三个
//
// session/experience 是 standalone 模式（不连设置中心），通过 WS hello 获取卡片。
// 门面通过设置中心注册获取卡片。

import (
	"context"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/NouSart/sump/memory/experience"
	"github.com/NouSart/sump/memory/experience/shared"
	"github.com/NouSart/sump/memory/session"
	"github.com/NouSart/sump/memory/session/store"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// legacySessionProvides 是从 d80fe83:src/memory/session/session.go 抄出的手写 provides（一字未改）。
var legacySessionProvides = []protocol.Provide{
	{Action: "store"},
	{Action: "history"},
	{Action: "conversation_list"},
	{Action: "conversation_rename"},
	{Action: "conversation_open"},
	{Action: "conversation_archive"},
	{Action: "task_current"},
	{Action: "task_open"},
	{Action: "task_finish"},
	{Action: "task_rename"},
	{Action: "task_resume"},
	{Action: "task_list"},
	{Action: "work_open"},
	{Action: "trigger_complete"},
	{Action: "transcript"},
	{Action: "call_open"},
	{Action: "call_control"},
	{Action: "call_status"},
	{Action: "resident_list"},
}

// legacyExperienceProvides 是从 d80fe83:src/memory/experience/experience.go 抄出的手写 provides。
var legacyExperienceProvides = []protocol.Provide{
	{Action: "note"},
	{Action: "dig", Tool: true},
	{Action: "lineheads"},
	{Action: "prune"},
	{Action: "remember", Tool: true},
	{Action: "consolidate"},
	{Action: "publish_session"},
	{Action: "shared_sessions", Tool: true},
	{Action: "shared_forget"},
	{Action: "forget"},
}

// legacyFacadeProvides 是从 d80fe83:src/memory/facade/domain.go 抄出的手写 provides（30 条，只保留四项标志）。
var legacyFacadeProvides = []protocol.Provide{
	{Action: "context"},
	{Action: "work_open"},
	{Action: "trigger_complete"},
	{Action: "transcript"},
	{Action: "call_open"},
	{Action: "call_control"},
	{Action: "call_status"},
	{Action: "resident_list"},
	{Action: "store"},
	{Action: "history"},
	{Action: "conversation_list"},
	{Action: "conversation_rename"},
	{Action: "note"},
	{Action: "dig", Tool: true},
	{Action: "lineheads"},
	{Action: "prune"},
	{Action: "remember", Tool: true},
	{Action: "consolidate"},
	{Action: "publish_session"},
	{Action: "shared_sessions", Tool: true},
	{Action: "shared_forget"},
	{Action: "conversation_open"},
	{Action: "conversation_archive"},
	{Action: "task_current"},
	{Action: "task_open"},
	{Action: "task_finish"},
	{Action: "task_rename"},
	{Action: "task_resume"},
	{Action: "task_list"},
	{Action: "forget"},
}

func callDecodeHello(t *testing.T, wsURL, name string, out any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, wsURL)
	if err != nil {
		return fmt.Errorf("连接 %s 失败: %w", wsURL, err)
	}
	defer c.Close()
	call, err := spv2.NewCall("hello-test", spv2.ServiceRef("test"), spv2.ServiceRef(name), "hello", nil)
	if err != nil {
		return err
	}
	return c.CallDecode(ctx, call, out)
}

// fetchCardViaHello 通过 WS 连接服务并发送 hello 获取名片。
func fetchCardViaHello(t *testing.T, wsURL, name string) spv2.Card {
	t.Helper()
	var resp spv2.HelloResponse
	if err := callDecodeHello(t, wsURL, name, &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Card
}

// ---------- session ----------

func TestSessionProvidesMatchesLegacy(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := log.New(io.Discard, "", 0)
	srv := session.New(session.Config{
		Name: "session", Listen: "127.0.0.1:0", Standalone: true,
		Store: st, DBPath: "test.db",
	}, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	card := fetchCardViaHello(t, srv.WsURL(), "session")
	provides := protocol.ProvidesFromMethods(card.Methods)
	if len(provides) == 0 {
		t.Fatal("session 派生 provides 为空")
	}

	byAction := indexProvides(provides)
	legacy := indexProvides(legacySessionProvides)
	compareProvides(t, "session", byAction, legacy)
	// 派生 provides 必须覆盖所有 methods（控制面除外）。
	assertProvidesCoversMethods(t, "session", card.Methods, provides)
}

// ---------- experience ----------

func TestExperienceProvidesMatchesLegacy(t *testing.T) {
	sh, err := shared.Open(filepath.Join(t.TempDir(), "experience.db"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	logger := log.New(io.Discard, "", 0)
	srv := experience.New(experience.Config{
		Name: "experience", Listen: "127.0.0.1:0", Standalone: true,
		Shared: sh, SharedPath: "test.db",
	}, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	card := fetchCardViaHello(t, srv.WsURL(), "experience")
	provides := protocol.ProvidesFromMethods(card.Methods)
	if len(provides) == 0 {
		t.Fatal("experience 派生 provides 为空")
	}

	byAction := indexProvides(provides)
	legacy := indexProvides(legacyExperienceProvides)
	compareProvides(t, "experience", byAction, legacy)
	assertProvidesCoversMethods(t, "experience", card.Methods, provides)
}

// ---------- facade ----------

func TestFacadeProvidesMatchesLegacy(t *testing.T) {
	sc := startStubCenter(t)
	_ = startMemory(t, sc.URL(), 12)

	sc.mu.Lock()
	card := sc.cards["memory"]
	sc.mu.Unlock()
	if card.Name != "memory" {
		t.Fatalf("未找到 memory 名片")
	}

	provides := protocol.ProvidesFromMethods(card.Methods)
	if len(provides) == 0 {
		t.Fatal("门面派生 provides 为空")
	}

	byAction := indexProvides(provides)
	legacy := indexProvides(legacyFacadeProvides)
	compareProvides(t, "memory", byAction, legacy)
	// 控制面 method (configure/hello/health/metrics) 全部 Tool=false。
	assertControlPlaneActions(t, "memory", provides, legacy)

	// 工具暴露面校验：恰好是 dig / remember / shared_sessions。
	tools := map[string]bool{}
	for _, p := range provides {
		if p.Tool {
			tools[p.Action] = true
		}
	}
	wantTools := map[string]bool{"dig": true, "remember": true, "shared_sessions": true}
	for want := range wantTools {
		if !tools[want] {
			t.Fatalf("memory.%s 应该作为工具暴露（Tool=true）", want)
		}
	}
	for got := range tools {
		if !wantTools[got] {
			t.Fatalf("memory.%s 不应作为工具暴露（Tool=true 不应出现）", got)
		}
	}

	// 有散文描述的条目其派生 Input/Output（Schema description）非空。
	for _, legacy := range legacyFacadeProvides {
		p := byAction[legacy.Action]
		if p.Input == "" || p.Output == "" {
			t.Fatalf("memory.%s 的 Input/Output 散文不应为空（迁移自 d80fe83 provides）: input=%q output=%q", legacy.Action, p.Input, p.Output)
		}
	}
}

// ---------- 助手 ----------

func indexProvides(provides []protocol.Provide) map[string]protocol.Provide {
	m := make(map[string]protocol.Provide, len(provides))
	for _, p := range provides {
		if _, dup := m[p.Action]; dup {
			panic("provides 出现重复动作: " + p.Action)
		}
		m[p.Action] = p
	}
	return m
}

func assertProvidesCoversMethods(t *testing.T, who string, methods []spv2.Method, provides []protocol.Provide) {
	t.Helper()
	byAction := indexProvides(provides)
	for _, m := range methods {
		if m.Name == "hello" || m.Name == "health" || m.Name == "metrics" || m.Name == "configure" {
			continue
		}
		if _, ok := byAction[m.Name]; !ok {
			t.Fatalf("%s method %q 注册了但未出现在 provides 中", who, m.Name)
		}
	}
}

func compareProvides(t *testing.T, who string, got, legacy map[string]protocol.Provide) {
	t.Helper()
	for _, action := range sortedKeys(legacy) {
		g, ok := got[action]
		if !ok {
			t.Fatalf("%s 派生 provides 丢了迁移前声明的动作 %q", who, action)
		}
		l := legacy[action]
		if g.Tool != l.Tool || g.LongRunning != l.LongRunning || g.Batchable != l.Batchable {
			t.Fatalf("%s.%s 标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				who, action, g.Tool, g.LongRunning, g.Batchable, l.Tool, l.LongRunning, l.Batchable)
		}
	}
}

func assertControlPlaneActions(t *testing.T, who string, provides []protocol.Provide, legacy map[string]protocol.Provide) {
	t.Helper()
	for _, p := range provides {
		if _, isLegacy := legacy[p.Action]; isLegacy {
			continue
		}
		if p.Tool || p.LongRunning || p.Batchable {
			t.Fatalf("%s 控制面动作 %q 不应作为工具/长任务/批量动作暴露: %+v", who, p.Action, p)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
