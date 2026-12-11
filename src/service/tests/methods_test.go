package tests

// 骨架注册名片与 hello 卡的一致性：methods 只有一份来源，provides 在未手写时由 method 派生；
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

// TestRegisterCarriesCardMethodsAndDerivesProvides：注册名片带 methods（与 hello 卡逐名一致），
// Config.Provides 为 nil 时按 method 派生 provides（标志与 description 都取自 method）。
func TestRegisterCarriesCardMethodsAndDerivesProvides(t *testing.T) {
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

	// 派生 provides：显式标志与 Schema description 原样带入。
	byAction := map[string]protocol.Provide{}
	for _, p := range reg.Provides {
		byAction[p.Action] = p
	}
	do, ok := byAction["do"]
	if !ok {
		t.Fatalf("派生的 provides 缺少 do: %+v", reg.Provides)
	}
	if !do.Tool || !do.LongRunning || !do.Batchable {
		t.Fatalf("派生 provides 的标志应取自 method: %+v", do)
	}
	if do.Input != "输入说明" || do.Output != "输出说明" {
		t.Fatalf("派生 provides 的 input/output 应取 Schema description: %+v", do)
	}
	if h, ok := byAction["hello"]; !ok || h.Tool {
		t.Fatalf("骨架 method 也应在 derived provides 里（非工具）: %+v", byAction)
	}
}

// TestRegisterKeepsExplicitProvides：Config.Provides 显式给出时原样使用，不替服务改写；
// methods 仍然上报（加法，不影响既有 provides 语义）。
func TestRegisterKeepsExplicitProvides(t *testing.T) {
	sc := startStubCenter(t)
	want := []protocol.Provide{{Action: "echo", Input: "{text}", Output: "原样返回"}}
	s := service.New(service.Config{
		Name: "svc-explicit", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Provides:          want,
		Logger:            testLogger(),
	})
	s.HandleNative(testMethod("echo", false, false, false), handler)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	reg := sc.Registers()[0]
	if len(reg.Provides) != 1 || reg.Provides[0] != want[0] {
		t.Fatalf("显式 provides 应原样上报: got %+v, want %+v", reg.Provides, want)
	}
	if len(reg.Methods) == 0 {
		t.Fatal("显式 provides 时 methods 仍应上报")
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
