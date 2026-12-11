package tests

// register 的名册 methods：上限校验（拒绝且零副作用）、通过后原样进名册；
// 设置中心自身名片与 hello 卡同源，且占位 Schema 已补成真实 Schema。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/server"
	"github.com/NouSart/sump/spv2"
)

func startMethodCenter(t *testing.T) *server.Server {
	t.Helper()
	s, err := server.Start(server.Config{
		Addr: "127.0.0.1:0", SettingsPath: filepath.Join(t.TempDir(), "settings.json"),
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	return s
}

// registerMethods 发一条带 methods 的 register，返回回执名册或错误。
func registerMethods(t *testing.T, c *spv2.Client, p protocol.RegisterPayload) (protocol.RosterPayload, error) {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(p.Name), spv2.ServiceRef("settings-center"), "register", p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, f, &roster); err != nil {
		return protocol.RosterPayload{}, err
	}
	return roster, nil
}

func cardByName(roster protocol.RosterPayload, name string) (protocol.ServiceCard, bool) {
	for _, card := range roster.Services {
		if card.Name == name {
			return card, true
		}
	}
	return protocol.ServiceCard{}, false
}

func methodNameSet(methods []spv2.Method) []string {
	names := make([]string, 0, len(methods))
	for _, m := range methods {
		names = append(names, m.Name)
	}
	sort.Strings(names)
	return names
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case uint64:
		return int64(n)
	default:
		var out int64
		_, _ = fmt.Sscan(fmt.Sprint(v), &out)
		return out
	}
}

// TestRegisterRejectsOversizedMethodSchema：单 method input+output 超 16KiB →
// invalid_argument，details 带 method/实际字节/上限；名册与设置声明都不留痕迹。
func TestRegisterRejectsOversizedMethodSchema(t *testing.T) {
	s := startMethodCenter(t)
	c := dialCenter(t, centerURL(s))

	method := spv2.Method{
		Name: "huge", Shape: spv2.ShapeCall, Version: 1,
		Input: map[string]any{"type": "object", "description": strings.Repeat("x", protocol.MaxMethodSchemaBytes)},
	}
	_, err := registerMethods(t, c, protocol.RegisterPayload{
		Name: "svc-huge", Addr: "ws://127.0.0.1:1/spv2", Methods: []spv2.Method{method},
	})
	if err == nil {
		t.Fatal("超限的 method Schema 应被拒绝注册")
	}
	var coded *spv2.Error
	if !errors.As(err, &coded) || coded.Code != spv2.CodeInvalidArgument {
		t.Fatalf("应回 invalid_argument，实际 %v", err)
	}
	if coded.Details["method"] != "huge" {
		t.Fatalf("details 应指明 method，实际 %+v", coded.Details)
	}
	if got, limit := toInt64(coded.Details["actual_bytes"]), toInt64(coded.Details["limit_bytes"]); got <= limit || limit != protocol.MaxMethodSchemaBytes {
		t.Fatalf("details 的实际/上限不符: actual=%d limit=%d（上限应为 %d）", got, limit, protocol.MaxMethodSchemaBytes)
	}

	var roster protocol.RosterPayload
	if err := callCenter(t, c, "roster", nil, &roster); err != nil {
		t.Fatal(err)
	}
	if _, ok := cardByName(roster, "svc-huge"); ok {
		t.Fatalf("被拒的服务不该出现在名册: %+v", roster)
	}
	var settings protocol.SettingsResult
	if err := callCenter(t, c, "list_settings", protocol.SettingsListPayload{Service: "svc-huge"}, &settings); err != nil {
		t.Fatal(err)
	}
	if len(settings.Services) != 0 {
		t.Fatalf("被拒的服务不该留下设置声明: %+v", settings)
	}
}

// TestRegisterRejectsOversizedCardMethods：整卡 methods 超 256KiB 同样拒绝，
// details 的 scope=card 且给出实际字节数与上限。
func TestRegisterRejectsOversizedCardMethods(t *testing.T) {
	s := startMethodCenter(t)
	c := dialCenter(t, centerURL(s))

	chunk := strings.Repeat("x", 14<<10) // 单个 14KiB，20 个合计 > 256KiB
	methods := make([]spv2.Method, 0, 20)
	for i := 0; i < 20; i++ {
		methods = append(methods, spv2.Method{
			Name: fmt.Sprintf("m%02d", i), Shape: spv2.ShapeCall, Version: 1,
			Input: map[string]any{"type": "object", "description": chunk},
		})
	}
	_, err := registerMethods(t, c, protocol.RegisterPayload{
		Name: "svc-card-huge", Addr: "ws://127.0.0.1:1/spv2", Methods: methods,
	})
	if err == nil {
		t.Fatal("整卡 methods 超限应被拒绝注册")
	}
	var coded *spv2.Error
	if !errors.As(err, &coded) || coded.Code != spv2.CodeInvalidArgument {
		t.Fatalf("应回 invalid_argument，实际 %v", err)
	}
	if coded.Details["scope"] != "card" {
		t.Fatalf("details.scope 应为 card，实际 %+v", coded.Details)
	}
	if got, limit := toInt64(coded.Details["actual_bytes"]), toInt64(coded.Details["limit_bytes"]); got <= limit || limit != protocol.MaxCardMethodsBytes {
		t.Fatalf("details 的实际/上限不符: actual=%d limit=%d（上限应为 %d）", got, limit, protocol.MaxCardMethodsBytes)
	}
	if coded.Details["method"] == "" {
		t.Fatalf("details 应指出最大的 method: %+v", coded.Details)
	}
}

// TestRegisterPassesMethodsThrough：通过校验的 methods 原样进入注册回执与 roster 拉取。
func TestRegisterPassesMethodsThrough(t *testing.T) {
	s := startMethodCenter(t)
	c := dialCenter(t, centerURL(s))

	methods := []spv2.Method{
		{
			Name: "run", Shape: spv2.ShapeCall, Version: 1, Tool: true, LongRunning: true, Batchable: true,
			Input: map[string]any{
				"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}},
				"required": []any{"command"},
			},
			Output: map[string]any{"type": "object"},
		},
	}
	roster, err := registerMethods(t, c, protocol.RegisterPayload{
		Name: "svc-methods", Addr: "ws://127.0.0.1:2/spv2",
		Provides: []protocol.Provide{{Action: "run", Tool: true, LongRunning: true}},
		Methods:  methods,
	})
	if err != nil {
		t.Fatalf("合规的 methods 应被接受: %v", err)
	}
	card, ok := cardByName(roster, "svc-methods")
	if !ok {
		t.Fatalf("注册回执里没有 svc-methods: %+v", roster)
	}
	if len(card.Methods) != 1 || card.Methods[0].Name != "run" || !card.Methods[0].Batchable {
		t.Fatalf("注册回执的 methods 未原样带回: %+v", card.Methods)
	}
	if len(card.Provides) != 1 || card.Provides[0].Action != "run" {
		t.Fatalf("provides 过渡期字段应保留: %+v", card.Provides)
	}

	var snap protocol.RosterPayload
	if err := callCenter(t, c, "roster", nil, &snap); err != nil {
		t.Fatal(err)
	}
	card, ok = cardByName(snap, "svc-methods")
	if !ok || len(card.Methods) != 1 || card.Methods[0].Input["required"] == nil {
		t.Fatalf("roster 拉取应带回完整 methods: %+v", card.Methods)
	}
}

// TestSelfCardMethodsAreRealAndShared：设置中心自身名片带 methods，与 hello 卡同源；
// register/ping/roster/set_setting 等不再是只有 type 的占位 Schema。
func TestSelfCardMethodsAreRealAndShared(t *testing.T) {
	s := startMethodCenter(t)
	c := dialCenter(t, centerURL(s))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hello, err := c.Hello(ctx, spv2.ServiceRef("methods-probe"), spv2.ServiceRef("settings-center"))
	if err != nil {
		t.Fatalf("hello 取卡失败: %v", err)
	}
	if len(hello.Methods) == 0 {
		t.Fatal("设置中心 hello 卡没有 methods")
	}

	var roster protocol.RosterPayload
	if err := callCenter(t, c, "roster", nil, &roster); err != nil {
		t.Fatal(err)
	}
	self, ok := cardByName(roster, "settings-center")
	if !ok {
		t.Fatalf("名册里没有设置中心自己: %+v", roster)
	}
	if got, want := methodNameSet(self.Methods), methodNameSet(hello.Methods); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("名册 methods 与 hello 卡不一致:\n roster = %v\n  hello = %v", got, want)
	}

	byName := map[string]spv2.Method{}
	for _, m := range hello.Methods {
		byName[m.Name] = m
		if len(m.Input) == 0 || len(m.Output) == 0 {
			t.Fatalf("method %s 缺少 input/output schema: %+v", m.Name, m)
		}
	}
	assertProps := func(name string, schema map[string]any, want ...string) {
		t.Helper()
		props, _ := schema["properties"].(map[string]any)
		for _, key := range want {
			if _, ok := props[key]; !ok {
				t.Fatalf("%s 的 Schema 缺少 property %q: %+v", name, key, schema)
			}
		}
	}
	assertProps("register.input", byName["register"].Input, "name", "addr", "methods", "provides", "settings")
	assertProps("register.output", byName["register"].Output, "services", "revision")
	assertProps("ping.output", byName["ping"].Output, "pong", "who")
	assertProps("roster.output", byName["roster"].Output, "services", "revision")
	assertProps("set_setting.input", byName["set_setting"].Input, "service", "key", "value")
	assertProps("list_settings.output", byName["list_settings"].Output, "services")
}
