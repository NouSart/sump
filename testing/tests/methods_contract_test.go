package tests

// 名片契约测试（WP-1.2d）：用真进程 + 真 WS 断言注册名片里的 methods 与迁移前
// d80fe83 的手写清单逐条相同（名称 / Tool / LongRunning / Batchable 四项）。
//
// 本文件不 import 任何业务服务模块（session / experience / memory）：它只当第三方
// 调用方——起真正的服务进程（接入真实的设置中心），连上去发 hello 取名片，再比对。
//
// 三组断言：
//  1. session 名片的外部 method 与迁移前 session 手写清单逐条一致（19 条，全部不是工具/长任务/批量动作）
//  2. experience 名片的外部 method 与迁移前 experience 手写清单逐条一致（10 条，dig/remember/shared_sessions 是工具）
//  3. 门面的 method 与迁移前门面手写清单逐条一致（30 条；控制面方法另列不参与对比但三项标志全 false）
//     暴露给模型的工具恰好仍是 dig/remember/shared_sessions 三个
//
// 起栈方式：先起真设置中心，再只起需要的那个服务进程（session / experience 单独起；
// 门面用 startMemoryStack 起 session + experience + 门面三进程）；卡片一律经 hello 取。

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// legacyMethod 是迁移前手写清单的一行：动作名 + 三项标志。
type legacyMethod struct {
	Name        string
	Tool        bool
	LongRunning bool
	Batchable   bool
}

// legacySessionMethods 是从 d80fe83:src/memory/session/session.go 抄出的手写清单（一字未改）。
var legacySessionMethods = []legacyMethod{
	{Name: "store"},
	{Name: "history"},
	{Name: "conversation_list"},
	{Name: "conversation_rename"},
	{Name: "conversation_open"},
	{Name: "conversation_archive"},
	{Name: "task_current"},
	{Name: "task_open"},
	{Name: "task_finish"},
	{Name: "task_rename"},
	{Name: "task_resume"},
	{Name: "task_list"},
	{Name: "work_open"},
	{Name: "trigger_complete"},
	{Name: "transcript"},
	{Name: "call_open"},
	{Name: "call_control"},
	{Name: "call_status"},
	{Name: "resident_list"},
}

// legacyExperienceMethods 是从 d80fe83:src/memory/experience/experience.go 抄出的手写清单。
var legacyExperienceMethods = []legacyMethod{
	{Name: "note"},
	{Name: "dig", Tool: true},
	{Name: "lineheads"},
	{Name: "prune"},
	{Name: "remember", Tool: true},
	{Name: "consolidate"},
	{Name: "publish_session"},
	{Name: "shared_sessions", Tool: true},
	{Name: "shared_forget"},
	{Name: "forget"},
}

// legacyFacadeMethods 是从 d80fe83:src/memory/facade/domain.go 抄出的手写清单（30 条，只保留四项标志）。
var legacyFacadeMethods = []legacyMethod{
	{Name: "context"},
	{Name: "work_open"},
	{Name: "trigger_complete"},
	{Name: "transcript"},
	{Name: "call_open"},
	{Name: "call_control"},
	{Name: "call_status"},
	{Name: "resident_list"},
	{Name: "store"},
	{Name: "history"},
	{Name: "conversation_list"},
	{Name: "conversation_rename"},
	{Name: "note"},
	{Name: "dig", Tool: true},
	{Name: "lineheads"},
	{Name: "prune"},
	{Name: "remember", Tool: true},
	{Name: "consolidate"},
	{Name: "publish_session"},
	{Name: "shared_sessions", Tool: true},
	{Name: "shared_forget"},
	{Name: "conversation_open"},
	{Name: "conversation_archive"},
	{Name: "task_current"},
	{Name: "task_open"},
	{Name: "task_finish"},
	{Name: "task_rename"},
	{Name: "task_resume"},
	{Name: "task_list"},
	{Name: "forget"},
}

// 模型可见工具（迁移前后都恰好是这三个）。
var wantModelTools = map[string]bool{"dig": true, "remember": true, "shared_sessions": true}

// sessionInternalMethods 是 session 的域内 method：它们也进名片，但从未出现在
// 迁移前的对外清单里，契约比对时按名单排除。
var sessionInternalMethods = map[string]bool{
	"work_get": true, "lease_charge": true, "lease_release": true,
	"work_update": true, "work_sweep": true, "work_cancel": true, "work_renew": true,
	"message_post": true, "message_claim": true, "message_ack": true, "message_nack": true,
	"context_base": true, "staged_pending": true, "staged_mark": true, "staged_retry": true,
	"settings_schema": true,
}

// experienceInternalMethods 是 experience 的域内 method（同样只在域内可见）。
var experienceInternalMethods = map[string]bool{"inject": true, "settings_schema": true}

// facadeInternalMethods 是门面透传的内部面（work / A2A）：也进名片，
// 但从未出现在迁移前的对外清单里，契约比对时按名单排除。
var facadeInternalMethods = map[string]bool{
	"work_get": true, "lease_charge": true, "lease_release": true,
	"work_update": true, "work_sweep": true, "work_cancel": true, "work_renew": true,
	"message_post": true, "message_claim": true, "message_ack": true, "message_nack": true,
}

// controlPlaneMethods 是服务骨架自带的控制面 method：不在迁移前清单里，三项标志必须全 false。
var controlPlaneMethods = []string{"hello", "health", "metrics", "configure"}

// startRealSettingsCenter 起一个真实的设置中心进程，返回它的 WS 地址。
// 服务进程的注册 / 名册都走它，测试里不再用设置中心替身。
func startRealSettingsCenter(t *testing.T) string {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/settings-center")
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin, "-addr", fmt.Sprintf("127.0.0.1:%d", port))
	waitWSReady(t, url, 60*time.Second)
	return url
}

// startSessionProc 只起 session 一个服务进程（接入真实设置中心），返回它的 WS 地址。
func startSessionProc(t *testing.T, centerURL string) string {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin,
		"-name", "session",
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-db", filepath.Join(t.TempDir(), "memory.db"),
		"-history", "12",
	)
	waitWSReady(t, url, 60*time.Second)
	return url
}

// startExperienceProc 只起 experience 一个服务进程（接入真实设置中心），返回它的 WS 地址。
func startExperienceProc(t *testing.T, centerURL string) string {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/experience/cmd/experience")
	dir := t.TempDir()
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin,
		"-name", "experience",
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-db", filepath.Join(dir, "memory.db"),
		"-shared-db", filepath.Join(dir, "experience.db"),
	)
	waitWSReady(t, url, 60*time.Second)
	return url
}

// fetchCardViaHello 通过 WS 连接服务并发送 hello 获取名片。
func fetchCardViaHello(t *testing.T, wsURL, name string) spv2.Card {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, wsURL)
	if err != nil {
		t.Fatalf("连接 %s 失败: %v", wsURL, err)
	}
	defer c.Close()
	card, err := c.Hello(ctx, spv2.ServiceRef("test"), spv2.ServiceRef(name))
	if err != nil {
		t.Fatalf("向 %s 发 hello 取卡失败: %v", name, err)
	}
	if card.Name != name {
		t.Fatalf("%s 名片自报名 %q 与目标处 %q 不一致", wsURL, card.Name, name)
	}
	return card
}

// ---------- session ----------

func TestSessionMethodsMatchLegacy(t *testing.T) {
	centerURL := startRealSettingsCenter(t)
	sessionURL := startSessionProc(t, centerURL)

	card := fetchCardViaHello(t, sessionURL, "session")
	assertCardMethodsMatchLegacy(t, "session", card.Methods, legacySessionMethods, sessionInternalMethods, nil)
}

// ---------- experience ----------

func TestExperienceMethodsMatchLegacy(t *testing.T) {
	centerURL := startRealSettingsCenter(t)
	experienceURL := startExperienceProc(t, centerURL)

	card := fetchCardViaHello(t, experienceURL, "experience")
	assertCardMethodsMatchLegacy(t, "experience", card.Methods, legacyExperienceMethods, experienceInternalMethods, wantModelTools)
}

// ---------- facade ----------

func TestFacadeMethodsMatchLegacy(t *testing.T) {
	centerURL := startRealSettingsCenter(t)
	facadeURL := startMemoryStack(t, centerURL)

	card := fetchCardViaHello(t, facadeURL, "memory")
	if card.Name != "memory" {
		t.Fatalf("未找到 memory 名片")
	}

	assertCardMethodsMatchLegacy(t, "memory", card.Methods, legacyFacadeMethods, facadeInternalMethods, wantModelTools)

	// 有散文描述的条目其 Input/Output 散文（Schema description）非空。
	byName := methodIndex(t, "memory", card.Methods)
	for _, legacy := range legacyFacadeMethods {
		m := byName[legacy.Name]
		if protocol.SchemaDescription(m.Input) == "" || protocol.SchemaDescription(m.Output) == "" {
			t.Fatalf("memory.%s 的 Input/Output 散文不应为空（迁移自 d80fe83 手写清单）: input=%q output=%q",
				legacy.Name, protocol.SchemaDescription(m.Input), protocol.SchemaDescription(m.Output))
		}
	}
}

// ---------- 助手 ----------

func methodIndex(t *testing.T, who string, methods []spv2.Method) map[string]spv2.Method {
	t.Helper()
	m := make(map[string]spv2.Method, len(methods))
	for _, method := range methods {
		if _, dup := m[method.Name]; dup {
			t.Fatalf("%s 名片出现重复 method %q", who, method.Name)
		}
		m[method.Name] = method
	}
	return m
}

// assertCardMethodsMatchLegacy 逐条比对名片 methods 与迁移前清单：
// 名称集合相同（排除控制面与域内 method），且每条的三项标志一致；
// 模型可见工具恰好是 wantTools（nil = 一个都不暴露）。
func assertCardMethodsMatchLegacy(t *testing.T, who string, methods []spv2.Method, legacy []legacyMethod, internal map[string]bool, wantTools map[string]bool) {
	t.Helper()
	byName := methodIndex(t, who, methods)

	legacySet := make(map[string]bool, len(legacy))
	for _, l := range legacy {
		legacySet[l.Name] = true
		m, ok := byName[l.Name]
		if !ok {
			t.Fatalf("%s 名片丢了迁移前声明的 method %q", who, l.Name)
		}
		if m.Tool != l.Tool || m.LongRunning != l.LongRunning || m.Batchable != l.Batchable {
			t.Fatalf("%s.%s 标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				who, l.Name, m.Tool, m.LongRunning, m.Batchable, l.Tool, l.LongRunning, l.Batchable)
		}
	}

	// 名称集合相同：排除控制面与域内 method 后，名片上不得多出迁移前没有的动作。
	for name := range byName {
		if isControlPlane(name) || internal[name] {
			continue
		}
		if !legacySet[name] {
			t.Fatalf("%s 名片出现迁移前清单之外的 method %q", who, name)
		}
	}

	// 控制面 method 必须都在，且不作为工具 / 长任务 / 批量动作。
	for _, name := range controlPlaneMethods {
		m, ok := byName[name]
		if !ok {
			t.Fatalf("%s 名片缺少骨架控制面 method %q", who, name)
		}
		if m.Tool || m.LongRunning || m.Batchable {
			t.Fatalf("%s 控制面 method %q 不应作为工具/长任务/批量动作: %+v", who, name, m)
		}
	}

	// 域内 method 也进名片，但同样不得是工具 / 长任务 / 批量动作（迁移前清单里没有这些标志）。
	for name := range internal {
		m, ok := byName[name]
		if !ok {
			t.Fatalf("%s 名片缺少域内 method %q", who, name)
		}
		if m.Tool || m.LongRunning || m.Batchable {
			t.Fatalf("%s 域内 method %q 不应作为工具/长任务/批量动作: %+v", who, name, m)
		}
	}

	// 模型可见工具恰好是迁移前那三个（session 一个都没有）。
	var tools []string
	for name, m := range byName {
		if m.Tool {
			tools = append(tools, name)
		}
	}
	if len(tools) != len(wantTools) {
		t.Fatalf("%s 模型可见工具应恰好有 %d 个，实际 %v", who, len(wantTools), tools)
	}
	for name := range wantTools {
		if !byName[name].Tool {
			t.Fatalf("%s.%s 应该作为工具暴露（Tool=true）; 实际暴露=%v", who, name, tools)
		}
	}
}

func isControlPlane(name string) bool {
	for _, c := range controlPlaneMethods {
		if name == c {
			return true
		}
	}
	return false
}
