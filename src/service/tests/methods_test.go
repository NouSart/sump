package tests

// 骨架注册名片与 hello 卡的一致性：methods 是唯一声明（注册名片原样复用 hello 卡那一份）；
// 启动前按设置中心同一套体积口径预检（超限失败并指明 method 与实际字节数）。

import (
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

func testLogger() *log.Logger {
	return log.New(os.Stdout, "[svc-methods-test] ", log.LstdFlags)
}

// handler 是永不执行的占位实现：本文件只验证名片，不真正调用业务 method。
func handler(_ context.Context, call *spv2.Call) error {
	return call.Reply(map[string]any{"ok": true})
}

func testMethod(name string, tool, longRunning, batchable bool) spv2.Method {
	return spv2.Method{
		Name: name, Shape: spv2.ShapeCall, Version: 1,
		Tool: tool, LongRunning: longRunning, Batchable: batchable,
		Description: name + " 的说明",
		Input: map[string]any{
			"type": "object", "description": "输入说明",
			"properties": map[string]any{"x": map[string]any{"type": "string"}},
		},
		Output: map[string]any{
			"type": "object", "description": "输出说明",
			"properties": map[string]any{"y": map[string]any{"type": "string"}},
		},
	}
}

func methodNames(methods []spv2.Method) []string {
	names := make([]string, 0, len(methods))
	for _, m := range methods {
		names = append(names, m.Name)
	}
	sort.Strings(names)
	return names
}

// methodByName 在 method 列表里按名取一条。
func methodByName(methods []spv2.Method, name string) (spv2.Method, bool) {
	for _, m := range methods {
		if m.Name == name {
			return m, true
		}
	}
	return spv2.Method{}, false
}

// schemaDescription 取 JSON Schema 顶层的 description（没有就留空）。
func schemaDescription(schema map[string]any) string {
	desc, _ := schema["description"].(string)
	return desc
}

// TestRegisterCarriesCardMethods：注册名片带 methods（与 hello 卡逐名一致），method 的工具
// 标志与 Schema 散文随注册线原样往返；骨架保留的 method 都不是工具。
func TestRegisterCarriesCardMethods(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name: "svc-methods", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            testLogger(),
	})
	s.HandleNative(testMethod("do", true, true, true), handler)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	regs := sc.Registers()
	if len(regs) != 1 {
		t.Fatalf("注册次数 = %d, want 1", len(regs))
	}
	reg := regs[0]
	if len(reg.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}

	// 注册名片上的 methods 与 hello 卡上的 methods 必须来自同一份数据（名称集合完全相等）。
	c, err := spv2.Dial(context.Background(), s.WsURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	card, err := c.Hello(ctx, spv2.ServiceRef("svc-methods-probe"), spv2.ServiceRef("svc-methods"))
	if err != nil {
		t.Fatalf("hello 取卡失败: %v", err)
	}
	regNames, cardNames := methodNames(reg.Methods), methodNames(card.Methods)
	if strings.Join(regNames, ",") != strings.Join(cardNames, ",") {
		t.Fatalf("注册名片的 methods 与 hello 卡不一致:\n reg = %v\ncard = %v", regNames, cardNames)
	}
	for _, want := range []string{"do", "configure", "hello", "health", "metrics"} {
		if !contains(regNames, want) {
			t.Fatalf("methods 缺少 %q: %v", want, regNames)
		}
	}

	// method 的工具标志与 Schema 散文在注册线上原样往返（工具暴露与参数契约的载体）。
	do, ok := methodByName(reg.Methods, "do")
	if !ok {
		t.Fatalf("注册名片缺少 method do: %v", regNames)
	}
	if !do.Tool || !do.LongRunning || !do.Batchable {
		t.Fatalf("注册名片上的工具标志丢失: %+v", do)
	}
	if do.Description != "do 的说明" || schemaDescription(do.Input) != "输入说明" || schemaDescription(do.Output) != "输出说明" {
		t.Fatalf("注册名片上的 method 散文丢失: %+v", do)
	}
	// 骨架保留的 method 都在，且都不是工具（管理 / 调试面不暴露给模型）。
	for _, name := range []string{"configure", "hello", "health", "metrics"} {
		m, ok := methodByName(reg.Methods, name)
		if !ok {
			t.Fatalf("注册名片缺少骨架 method %q: %v", name, regNames)
		}
		if m.Tool {
			t.Fatalf("骨架 method %q 不该是工具: %+v", name, m)
		}
	}
}

// TestStartFailsWhenMethodSchemaTooLarge：单 method 的 input+output 超 16 KiB 时启动失败，
// 报错指明 method 名、实际字节数与上限，且不向中心注册（零副作用）。
func TestStartFailsWhenMethodSchemaTooLarge(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name: "svc-huge", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            testLogger(),
	})
	big := strings.Repeat("x", protocol.MaxMethodSchemaBytes)
	s.HandleNative(spv2.Method{
		Name: "huge", Shape: spv2.ShapeCall, Version: 1,
		Input: map[string]any{"type": "object", "description": big},
	}, handler)

	err := s.Start(context.Background())
	if err == nil {
		t.Fatal("Schema 超限时启动应失败")
	}
	msg := err.Error()
	for _, want := range []string{"huge", "超过上限", fmt.Sprint(protocol.MaxMethodSchemaBytes)} {
		if !strings.Contains(msg, want) {
			t.Fatalf("错误信息应含 %q，实际: %v", want, err)
		}
	}
	if regs := sc.Registers(); len(regs) != 0 {
		t.Fatalf("超限的服务不该注册到中心: %+v", regs)
	}
}

// TestStartFailsWhenCardMethodsTooLarge：整张卡的 methods 超 256 KiB 时同样启动失败。
func TestStartFailsWhenCardMethodsTooLarge(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name: "svc-card-huge", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            testLogger(),
	})
	chunk := strings.Repeat("x", 14<<10) // 单个 14 KiB < 16 KiB，20 个合计 > 256 KiB
	for i := 0; i < 20; i++ {
		s.HandleNative(spv2.Method{
			Name: fmt.Sprintf("m%02d", i), Shape: spv2.ShapeCall, Version: 1,
			Input: map[string]any{"type": "object", "description": chunk},
		}, handler)
	}

	err := s.Start(context.Background())
	if err == nil {
		t.Fatal("整卡 methods 超限时启动应失败")
	}
	for _, want := range []string{"名片全部 methods", "超过上限"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误信息应含 %q，实际: %v", want, err)
		}
	}
	if regs := sc.Registers(); len(regs) != 0 {
		t.Fatalf("超限的服务不该注册到中心: %+v", regs)
	}
}

func contains(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}
