package tests

// 设置中心 methods 验收：变更传播（同名覆盖 → revision 递增 + roster 更新）、
// 零副作用（超限拒绝后名册不变、该服务不在名册）、自荐 methods 的 input/output 验证。

import (
	"context"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/server"
	"github.com/NouSart/sump/spv2"
)

func verifyCenter(t *testing.T) *server.Server {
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

// TestVerifySchemaChangePropagates: 同一服务名用不同的 Schema 重新注册 →
// revision 递增，roster 带新 Schema，其他未变服务条目不变。
func TestVerifySchemaChangePropagates(t *testing.T) {
	s := verifyCenter(t)
	c := dialCenter(t, centerURL(s))

	// 注册 svc-a，methods 带 v1
	reg1, err := registerMethods(t, c, protocol.RegisterPayload{
		Name: "svc-chg", Addr: "ws://127.0.0.1:1/spv2",
		Methods: []spv2.Method{
			{
				Name: "act", Shape: spv2.ShapeCall, Version: 1,
				Input:  map[string]any{"type": "object", "properties": map[string]any{"v": map[string]any{"type": "integer"}}},
				Output: map[string]any{"type": "object"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rev1 := reg1.Revision
	card1, _ := cardByName(reg1, "svc-chg")
	if len(card1.Methods) != 1 || card1.Methods[0].Version != 1 {
		t.Fatalf("v1 注册不正确: %+v", card1.Methods)
	}

	// 注册 spec-b（不同服务），作为不变参照
	regRef, err := registerMethods(t, c, protocol.RegisterPayload{
		Name: "spec-b", Addr: "ws://127.0.0.1:2/spv2",
		Methods: []spv2.Method{
			{
				Name: "ref", Shape: spv2.ShapeCall, Version: 1,
				Input:  map[string]any{"type": "object"},
				Output: map[string]any{"type": "object"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	refCard, _ := cardByName(regRef, "spec-b")

	// 同名覆盖 svc-a，Schema 变化（v1→v2，新增属性）
	reg2, err := registerMethods(t, c, protocol.RegisterPayload{
		Name: "svc-chg", Addr: "ws://127.0.0.1:1/spv2",
		Methods: []spv2.Method{
			{
				Name: "act", Shape: spv2.ShapeCall, Version: 2,
				Input: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"v":  map[string]any{"type": "integer"},
						"v2": map[string]any{"type": "string"},
					},
				},
				Output: map[string]any{"type": "object"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// revision 应递增
	if reg2.Revision <= rev1 {
		t.Fatalf("revision 应递增: rev1=%d rev2=%d", rev1, reg2.Revision)
	}

	// 变更条目的 methods 已更新
	card2, _ := cardByName(reg2, "svc-chg")
	if card2.Methods[0].Version != 2 {
		t.Fatalf("methods 未更新到 v2: %+v", card2.Methods)
	}
	if _, ok := card2.Methods[0].Input["properties"].(map[string]any)["v2"]; !ok {
		t.Fatal("新增的 v2 属性未出现")
	}

	// 未变服务 spec-b 的条目保持不变
	refCard2, _ := cardByName(reg2, "spec-b")
	if refCard2.Addr != refCard.Addr {
		t.Fatalf("未变服务 spec-b 条目被改变了: %+v vs %+v", refCard2, refCard)
	}

	// roster 拉取也应一致
	var snap protocol.RosterPayload
	if err := callCenter(t, c, "roster", nil, &snap); err != nil {
		t.Fatal(err)
	}
	cardSnap, _ := cardByName(snap, "svc-chg")
	if cardSnap.Methods[0].Version != 2 {
		t.Fatalf("roster 拉取的 Schema 未更新: %+v", cardSnap.Methods)
	}
}

// TestVerifyZeroSideEffectsOnReject: 超限被拒后名册 revision 不变、该服务不在名册中。
func TestVerifyZeroSideEffectsOnReject(t *testing.T) {
	s := verifyCenter(t)
	c := dialCenter(t, centerURL(s))

	// 先注册正常服务获取 baseline revision
	reg, err := registerMethods(t, c, protocol.RegisterPayload{
		Name: "svc-safe", Addr: "ws://127.0.0.1:1/spv2",
		Methods: []spv2.Method{
			{
				Name: "ok", Shape: spv2.ShapeCall, Version: 1,
				Input:  map[string]any{"type": "object"},
				Output: map[string]any{"type": "object"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	baselineRev := reg.Revision
	baselineServices := len(reg.Services)

	// 尝试注册超限服务
	method := spv2.Method{
		Name: "huge", Shape: spv2.ShapeCall, Version: 1,
		Input: map[string]any{"type": "object", "description": strings.Repeat("x", protocol.MaxMethodSchemaBytes)},
	}
	_, err = registerMethods(t, c, protocol.RegisterPayload{
		Name: "svc-bad", Addr: "ws://127.0.0.1:2/spv2", Methods: []spv2.Method{method},
	})
	if err == nil {
		t.Fatal("超限方法应被拒绝")
	}

	// 拉取名册验证 revision 不变、svc-bad 不在其中
	var snap2 protocol.RosterPayload
	if err := callCenter(t, c, "roster", nil, &snap2); err != nil {
		t.Fatal(err)
	}
	if snap2.Revision != baselineRev {
		t.Fatalf("被拒后 revision 变了: want=%d got=%d", baselineRev, snap2.Revision)
	}
	if _, ok := cardByName(snap2, "svc-bad"); ok {
		t.Fatal("被拒的服务不应出现在名册")
	}
	if len(snap2.Services) != baselineServices {
		t.Fatalf("被拒后名册条目数变了: want=%d got=%d", baselineServices, len(snap2.Services))
	}
}

// TestVerifySelfCardMethodsRealSchemas: 设置中心自身 methods 有真实 properties，
// 不是裸 {"type":"object"} 占位。逐个检验 register/set_setting/ping 等方法。
func TestVerifySelfCardMethodsRealSchemas(t *testing.T) {
	s := verifyCenter(t)
	c := dialCenter(t, centerURL(s))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hello, err := c.Hello(ctx, spv2.ServiceRef("verify-probe"), spv2.ServiceRef("settings-center"))
	if err != nil {
		t.Fatalf("hello 失败: %v", err)
	}

	if len(hello.Methods) == 0 {
		t.Fatal("设置中心 hello 卡没有 methods")
	}

	byName := map[string]spv2.Method{}
	for _, m := range hello.Methods {
		byName[m.Name] = m
	}

	// 每个 method 的 input/output 必须是真实 Schema（非空；properties 有内容）
	checkHasProps := func(name, dir string, schema map[string]any, wantProps ...string) {
		t.Helper()
		if len(schema) == 0 {
			t.Errorf("%s.%s: %s Schema 为空", name, dir, dir)
			return
		}
		props, _ := schema["properties"].(map[string]any)
		for _, key := range wantProps {
			if _, ok := props[key]; !ok {
				t.Errorf("%s.%s.%s: 缺少 property %q", name, dir, dir, key)
			}
		}
	}

	checkHasProps("register", "input", byName["register"].Input, "name", "addr", "methods", "provides", "settings")
	checkHasProps("register", "output", byName["register"].Output, "services", "revision")

	checkHasProps("set_setting", "input", byName["set_setting"].Input, "service", "key", "value")
	checkHasProps("set_setting", "output", byName["set_setting"].Output, "services")

	checkHasProps("reset_setting", "input", byName["reset_setting"].Input, "service", "key")
	checkHasProps("list_settings", "input", byName["list_settings"].Input, "service") // optional
	checkHasProps("list_settings", "output", byName["list_settings"].Output, "services")

	checkHasProps("ping", "output", byName["ping"].Output, "pong", "who")
	checkHasProps("roster", "output", byName["roster"].Output, "services", "revision")
	checkHasProps("heartbeat", "input", byName["heartbeat"].Input, "status")
	checkHasProps("report", "input", byName["report"].Input, "kind", "message")

	// 名册条目与 hello 卡一致
	var roster protocol.RosterPayload
	if err := callCenter(t, c, "roster", nil, &roster); err != nil {
		t.Fatal(err)
	}
	self, ok := cardByName(roster, "settings-center")
	if !ok {
		t.Fatal("名册没有设置中心自己")
	}
	if len(self.Methods) != len(hello.Methods) {
		t.Fatalf("名册 methods 数量与 hello 卡不一致: roster=%d hello=%d", len(self.Methods), len(hello.Methods))
	}
	for i, m := range self.Methods {
		hm := hello.Methods[i]
		if m.Name != hm.Name {
			t.Fatalf("method 顺序/名称不一致: roster[%d]=%s hello[%d]=%s", i, m.Name, i, hm.Name)
		}
	}
}

// TestVerifyCardSizeLimitRejectionDetails: 整卡 methods 超 256KiB，details 含正确字段。
func TestVerifyCardSizeLimitRejectionDetails(t *testing.T) {
	s := verifyCenter(t)
	c := dialCenter(t, centerURL(s))

	chunk := strings.Repeat("x", 14<<10)
	methods := make([]spv2.Method, 0, 20)
	for i := 0; i < 20; i++ {
		methods = append(methods, spv2.Method{
			Name: fmt.Sprintf("m%02d", i), Shape: spv2.ShapeCall, Version: 1,
			Input: map[string]any{"type": "object", "description": chunk},
		})
	}

	_, err := registerMethods(t, c, protocol.RegisterPayload{
		Name: "svc-card-huge-verify", Addr: "ws://127.0.0.1:1/spv2", Methods: methods,
	})
	if err == nil {
		t.Fatal("整卡超限应被拒绝")
	}
	msg := err.Error()
	if !strings.Contains(msg, "262144") {
		t.Fatalf("错误信息应含上限 262144: %v", err)
	}
}
