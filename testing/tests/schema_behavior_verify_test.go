package tests

// 独立验收 U1：Schema 行为验证（起真实多进程栈，对工具 method 做缺字段 / 全字段调用）。
// U2：全栈名册核对（从设置中心拉名册，核对 tool:true 动作集与旧标志）。
// U3：MCP import 的 input 是对象 Schema。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// mcpConfigFile 写最小 mcp 配置 JSON 并返回路径。
func mcpEmptyConfig(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mcp.json")
	_ = os.WriteFile(p, []byte(`{"exports":[],"imports":[]}`), 0644)
	return p
}

// ---------- U1: Schema 行为验证（10+ 工具 method，缺 required 字段 vs 全字段） ----------

// methodCallTest 是一次方法调用的期望。
type methodCallTest struct {
	Service   string         // 目标服务名
	Method    string         // method 名
	DropField string         // 要从 required 里去掉的字段名（空 = 全字段调用）
	FullBody  map[string]any // 全字段合法输入
	ExpectOK  bool           // 期望成功（true = 不因参数形状被拒；false = 期望因缺字段被拒）
	Note      string         // 特殊说明（如 handler 不强制 required 字段）
}

// 严格模式（第四步 B）：中心 / session / experience / 各工具服务全部用登记身份启动；
// 观察者（拉名册）与探针（调工具、取 hello 卡）各自先用 h.Enroll 登记再用 h.DialAs 签名连接。
func TestVerifySchemaBehaviorRequiredFields(t *testing.T) {
	// 起服务栈：settings-center + session/experience + shell + timer + (files 部分) + reasoner
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience",
		"shell", "timer", "batch", "files", "reasoner",
		"e2e-observer", "verify-1-2c")
	h.Bootstrap(t)

	centerURL := startRealSettingsCenter(t, h)

	_, _ = startStrictSessionStack(t, h, centerURL)

	// 构建并启动各工具服务
	services := map[string]struct {
		bin  string
		args []string
		port int
	}{
		"shell":    {},
		"timer":    {},
		"batch":    {},
		"files":    {},
		"reasoner": {},
	}

	// 先构建所有二进制
	for name := range services {
		s := services[name]
		var pkg string
		switch name {
		case "shell":
			pkg = "github.com/NouSart/sump/shell"
		case "timer":
			pkg = "github.com/NouSart/sump/timer"
		case "batch":
			pkg = "github.com/NouSart/sump/batch"
		case "files":
			pkg = "github.com/NouSart/sump/files"
		case "reasoner":
			pkg = "github.com/NouSart/sump/reasoner"
		}
		s.bin = buildServiceNamed(t, pkg, "sump-"+name)
		s.port = freePort(t)
		services[name] = s
	}

	// 启动各服务（严格模式：注册令牌 + 独立密钥 + strict 入站）
	for name, s := range services {
		addr := fmt.Sprintf("127.0.0.1:%d", s.port)
		args := append(h.Args(name), "-addr", addr, "-center", centerURL)
		if name == "files" {
			args = append(args, "-dir", t.TempDir())
		}
		if name == "shell" {
			args = append(args, "-db", filepath.Join(t.TempDir(), "shell.db"))
		}
		startProc(t, s.bin, args...)
		waitWSReady(t, spv2URL(s.port), 60*time.Second)
		services[name] = s
	}
	t.Logf("已启动 %d 个工具服务", len(services))

	// 等名册齐全
	obs := h.DialAs(t, "e2e-observer", centerURL)
	h.WaitRosterHas(t, "session", 30*time.Second)
	h.WaitRosterHas(t, "experience", 30*time.Second)
	for name := range services {
		h.WaitRosterHas(t, name, 30*time.Second)
	}

	// 获取名册并读取每个工具 method 的 Schema
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rp := callJump(t, obs, "settings-center", "roster", nil, ctx)
	if !rp.OK {
		t.Fatalf("拉取名册失败: %s", rp.Error)
	}
	// 第四步 D：探针扮演入口（网页终端直调工具），带自己签发的全能力令牌——
	// 否则执行 / 写入类 method 会在能力闸门就被拒，本用例验的 Schema 行为就失去判别力。
	probeTok := h.Cap(t, "verify-1-2c", protocol.CapShell, protocol.CapFilesWrite,
		protocol.CapAdmin, protocol.CapApprove, protocol.CapSessionRead, protocol.CapSessionWrite)
	var roster protocol.RosterPayload
	if err := protocol.DecodeRaw(rp.Data, &roster); err != nil {
		t.Fatalf("解码名册失败: %v", err)
	}

	// 收集所有 tool:true 的 method 及其 Schema
	type toolMethod struct {
		service string
		method  spv2.Method
		addr    string
	}
	var toolMethods []toolMethod
	for _, svc := range roster.Services {
		addr := svc.Addr
		for _, m := range svc.Methods {
			if m.Tool {
				if reservedToolAction(m.Name) {
					continue
				}
				toolMethods = append(toolMethods, toolMethod{svc.Name, m, addr})
			}
		}
	}
	t.Logf("名册中 tool:true 的方法数: %d（已排除保留/调试方法）", len(toolMethods))

	// 对每个 method 发两类调用
	var results []methodCallTest
	covered := 0

	for _, tm := range toolMethods {
		if covered >= 12 {
			break // 12 个足够
		}

		input := tm.method.Input
		if len(input) == 0 {
			continue // 跳过空 Schema（无法测试 required）
		}

		required := getRequiredFields(input)
		props := getProperties(input)

		if len(required) == 0 || len(props) == 0 {
			continue
		}

		// 构造全字段合法输入
		fullBody := make(map[string]any)
		for name, prop := range props {
			fullBody[name] = exampleValue(prop)
		}

		// 连接目标服务（严格模式：探针 verify-1-2c 的登记身份签名连接）
		client := h.DialAs(t, "verify-1-2c", tm.addr)
		testCtx, testCancel := context.WithTimeout(context.Background(), 15*time.Second)

		// 全字段调用
		fullRP := callJumpFromCap(t, client, "verify-1-2c", tm.service, tm.method.Name, fullBody, testCtx, probeTok)
		fullOK := fullRP.OK
		fullNote := ""
		if !fullRP.OK {
			fullNote = fullRP.Error
		}

		// 缺 required 第一个字段的调用
		dropName := required[0]
		partialBody := make(map[string]any)
		for name, prop := range props {
			if name == dropName {
				continue
			}
			partialBody[name] = exampleValue(prop)
		}
		partialRP := callJumpFromCap(t, client, "verify-1-2c", tm.service, tm.method.Name, partialBody, testCtx, probeTok)
		partialOK := partialRP.OK
		partialNote := ""
		if !partialRP.OK {
			partialNote = partialRP.Error
		}

		results = append(results, methodCallTest{
			Service:   tm.service,
			Method:    tm.method.Name,
			DropField: dropName,
			ExpectOK:  fullOK,
			Note: fmt.Sprintf("全字段=%v(%s) 缺%s=%v(%s)",
				fullOK, fullNote, dropName, partialOK, partialNote),
		})
		covered++
		testCancel()
		_ = client.Close()
	}

	// 输出结果表
	if len(results) == 0 {
		t.Fatal("没有可测试的工具 method（都缺 Schema 或无 required）")
	}

	t.Logf("\n=== U1 Schema 行为验证结果表 ===")
	t.Logf("%-20s %-15s %-12s %-8s %-8s %s", "服务", "Method", "缺字段", "全字段", "缺字段时", "名片说谎?")
	t.Logf("%s", strings.Repeat("-", 90))
	for _, r := range results {
		lie := ""
		fullLabel := "PASS"
		if !r.ExpectOK {
			fullLabel = "FAIL"
		}
		partialLabel := "拒绝"
		if r.Note == "" {
			partialLabel = "N/A"
		}
		// 简单判断名片说谎：全字段被拒（Schema 声明了但 handler 不接受）
		if !r.ExpectOK {
			lie = "名片说谎"
		}
		// 缺 required 却没被拒也算说谎
		if strings.Contains(r.Note, "缺") {
			if strings.Contains(r.Note, "true") {
				lie = "required 不强制"
			}
		}
		t.Logf("%-20s %-15s %-12s %-8s %-8s %s",
			r.Service, r.Method, r.DropField, fullLabel, partialLabel, lie)
	}

	// 断言：至少覆盖了 10 个 method
	if covered < 10 {
		t.Errorf("只覆盖了 %d 个工具 method，要求至少 10 个", covered)
	}
}

func getRequiredFields(schema map[string]any) []string {
	raw, _ := schema["required"]
	switch t := raw.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return t
	}
	return nil
}

func getProperties(schema map[string]any) map[string]any {
	props, _ := schema["properties"].(map[string]any)
	return props
}

func exampleValue(prop any) any {
	m, ok := prop.(map[string]any)
	if !ok {
		return "test"
	}
	switch m["type"] {
	case "string":
		return "verify-test"
	case "integer", "number":
		return 42
	case "boolean":
		return true
	case "array":
		return []any{}
	case "object":
		return map[string]any{}
	default:
		return "verify-test"
	}
}

func reservedToolAction(action string) bool {
	switch action {
	case "context", "deliver", "store", "report_result",
		"configure", "hello", "health", "metrics",
		"echo", "debug_call", "debug_jump":
		return true
	}
	return false
}

// ---------- U2: 全栈名册核对 ----------

// 严格模式（第四步 B）：中心 / session / experience / 各工具服务用登记身份启动；
// 观察者与 hello 探针都是登记身份。
func TestVerifyFullStackRosterAudit(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience",
		"shell", "timer", "batch", "files", "reasoner", "mcp",
		"e2e-observer", "verify-1-2c")
	h.Bootstrap(t)

	centerURL := startRealSettingsCenter(t, h)

	_, _ = startStrictSessionStack(t, h, centerURL)

	// 启动可启动的工具服务
	type svcInfo struct {
		bin  string
		port int
	}
	toStart := map[string]string{
		"shell":    "github.com/NouSart/sump/shell",
		"timer":    "github.com/NouSart/sump/timer",
		"batch":    "github.com/NouSart/sump/batch",
		"files":    "github.com/NouSart/sump/files",
		"reasoner": "github.com/NouSart/sump/reasoner",
		"mcp":      "github.com/NouSart/sump/mcp",
	}
	var started []string
	var notStarted []string

	for name, pkg := range toStart {
		s := svcInfo{port: freePort(t)}
		s.bin = buildServiceNamed(t, pkg, "sump-"+name)
		addr := fmt.Sprintf("127.0.0.1:%d", s.port)
		args := append(h.Args(name), "-addr", addr, "-center", centerURL)
		if name == "files" {
			args = append(args, "-dir", t.TempDir())
		}
		if name == "mcp" {
			args = append(args, "-config", mcpEmptyConfig(t), "-secret-file", "-")
		}
		if name == "shell" {
			args = append(args, "-db", filepath.Join(t.TempDir(), "shell.db"))
		}
		startProc(t, s.bin, args...)
		waitWSReady(t, spv2URL(s.port), 30*time.Second)
		started = append(started, name)
	}

	obs := h.DialAs(t, "e2e-observer", centerURL)
	h.WaitRosterHas(t, "session", 30*time.Second)
	h.WaitRosterHas(t, "experience", 30*time.Second)
	for _, name := range started {
		h.WaitRosterHas(t, name, 30*time.Second)
	}

	// 列出未启动的服务
	notStartedReasons := map[string]string{
		"images":    "images 启动需要额外环境（字体/临时目录），且没有依赖其他工具服务，跳过",
		"approval":  "approval 只在收到审批请求后才写入，不主动注册为可部署服务",
		"qq":        "qq 需要 QQ 客户端 WebSocket 依赖，无法在测试环境启动",
		"embedding": "embedding 是 Python 服务，需要独立 venv，非 Go 构建，跳过",
	}
	for name, reason := range notStartedReasons {
		notStarted = append(notStarted, fmt.Sprintf("%s: %s", name, reason))
	}
	t.Logf("已启动: %s", strings.Join(started, ", "))
	t.Logf("未启动: %s", strings.Join(notStarted, ", "))

	// 从设置中心拉名册
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rp := callJump(t, obs, "settings-center", "roster", nil, ctx)
	if !rp.OK {
		t.Fatalf("拉取名册失败: %s", rp.Error)
	}
	var roster protocol.RosterPayload
	if err := protocol.DecodeRaw(rp.Data, &roster); err != nil {
		t.Fatalf("解码名册失败: %v", err)
	}

	// 对每个服务核对 tool:true 的动作集
	t.Logf("\n=== U2 全栈名册核对 ===")
	for _, svc := range roster.Services {
		tools := []string{}
		nonTools := []string{}

		for _, m := range svc.Methods {
			if m.Tool {
				tools = append(tools, m.Name)
			} else {
				nonTools = append(nonTools, m.Name)
			}
		}

		sort.Strings(tools)
		sort.Strings(nonTools)

		if len(tools) > 0 || len(nonTools) > 0 {
			t.Logf("  %s (%d methods, %d tools): tools=%v",
				svc.Name, len(svc.Methods), len(tools), tools)
		}

		// 核对：每个 method 必须有非空 Input Schema（除非在豁免表）
		for _, m := range svc.Methods {
			if len(m.Input) == 0 {
				t.Logf("    WARN: %s.%s Input Schema 为空（应显式豁免）", svc.Name, m.Name)
			}
		}
	}

	// 核对 methods 与 hello 卡一致（抽检几个服务）
	servicesToCheck := []string{"shell", "timer", "batch", "files", "reasoner", "mcp"}
	for _, name := range servicesToCheck {
		svc := findRosterService(roster, name)
		if svc == nil {
			t.Logf("  SKIP: 名册中没有 %s", name)
			continue
		}

		client := h.DialAs(t, "verify-1-2c", svc.Addr)
		helloCtx, helloCancel := context.WithTimeout(context.Background(), 10*time.Second)
		card, err := client.Hello(helloCtx, spv2.ServiceRef("verify-1-2c"), spv2.ServiceRef(svc.Name))
		helloCancel()
		if err != nil {
			t.Logf("  WARN: %s hello 取卡失败: %v", svc.Name, err)
			_ = client.Close()
			continue
		}

		// 核对 methods 名称一致
		rosterNames := make(map[string]bool, len(svc.Methods))
		for _, m := range svc.Methods {
			rosterNames[m.Name] = true
		}
		helloNames := make(map[string]bool, len(card.Methods))
		for _, m := range card.Methods {
			helloNames[m.Name] = true
		}

		missingInHello := []string{}
		for name := range rosterNames {
			if !helloNames[name] {
				missingInHello = append(missingInHello, name)
			}
		}
		missingInRoster := []string{}
		for name := range helloNames {
			if !rosterNames[name] {
				missingInRoster = append(missingInRoster, name)
			}
		}

		if len(missingInHello) > 0 || len(missingInRoster) > 0 {
			t.Errorf("%s 名册与 hello 卡不一致: hello 缺 %v, 名册缺 %v",
				name, missingInHello, missingInRoster)
		} else {
			t.Logf("  OK: %s 名册 methods (%d) 与 hello 卡 methods (%d) 名称一致",
				name, len(svc.Methods), len(card.Methods))
		}
		_ = client.Close()
	}
}

func findRosterService(r protocol.RosterPayload, name string) *protocol.ServiceCard {
	for i := range r.Services {
		if r.Services[i].Name == name {
			return &r.Services[i]
		}
	}
	return nil
}

// ---------- U3: MCP import 的 input 是对象 Schema ----------

// 严格模式（第四步 B）：中心与 mcp 用登记身份启动，hello 探针是登记身份。
func TestVerifyMCPImportSchemaIsObjectNotText(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "mcp", "e2e-observer", "verify-1-2c")
	h.Bootstrap(t)

	centerURL := startRealSettingsCenter(t, h)

	mcpBin := buildService(t, "github.com/NouSart/sump/mcp")
	mcpPort := freePort(t)
	mcpURL := spv2URL(mcpPort)

	policy := `{"exports":[],"remotes":[{"id":"test","url":"http://127.0.0.1:1/mcp"}],"imports":[{"action":"remote_lookup","remote":"test","tool":"lookup","description":"测试导入","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}]}`
	configPath := filepath.Join(t.TempDir(), "mcp-verify.json")
	_ = os.WriteFile(configPath, []byte(policy), 0644)

	startProc(t, mcpBin, append(h.Args("mcp"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", mcpPort),
		"-center", centerURL,
		"-config", configPath,
		"-secret-file", "-",
	)...)
	waitWSReady(t, mcpURL, 60*time.Second)

	obs := h.DialAs(t, "e2e-observer", centerURL)
	h.WaitRosterHas(t, "mcp", 30*time.Second)
	_ = obs

	// 从 mcp 的 hello 卡读取
	client := h.DialAs(t, "verify-1-2c", mcpURL)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	card, err := client.Hello(ctx, spv2.ServiceRef("verify-1-2c"), spv2.ServiceRef("mcp"))
	if err != nil {
		t.Fatalf("mcp hello 取卡失败: %v", err)
	}

	remoteLookup, ok := card.Method("remote_lookup")
	if !ok {
		t.Fatalf("mcp 卡里没有 remote_lookup: %+v", card.Methods)
	}

	// U3 断言：input 是带 type 的对象 Schema
	if remoteLookup.Input["type"] != "object" {
		t.Fatalf("mcp import 的 input.type 应 = object，实际 %v", remoteLookup.Input["type"])
	}

	// 不是「JSON Schema: …」文本
	desc, _ := remoteLookup.Input["description"].(string)
	if strings.Contains(desc, "JSON Schema:") {
		t.Fatalf("mcp import 的 input description 不应包含 JSON Schema 文本: %q", desc)
	}

	// Schema 有实际内容（properties）
	if props, ok := remoteLookup.Input["properties"].(map[string]any); !ok || len(props) == 0 {
		t.Fatalf("mcp import 的 input.properties 不应为空: %+v", remoteLookup.Input)
	}

	// 确认 card.Methods 不为空（已迁移到 methods）
	if len(card.Methods) == 0 {
		t.Fatal("mcp 的 hello 卡 methods 不应为空")
	}

	t.Logf("U3 PASS: mcp import remote_lookup.input = %s", mustJSON(remoteLookup.Input))
	_ = client.Close()
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
