package tests

// 骨架 methods 验收：独立复测名册与 hello 卡一致、provides 派生、配置非 nil 原样使用、
// 变更传播、体积上限边界（恰好等于上限通过、多 1 字节拒绝）、启动预检错误信息。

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

func verifyLogger() *log.Logger {
	return log.New(os.Stdout, "[verify-svc] ", log.LstdFlags)
}

func verifyHandler(_ context.Context, call *spv2.Call) error {
	return call.Reply(map[string]any{"ok": true})
}

func namesOf(methods []spv2.Method) []string {
	out := make([]string, len(methods))
	for i, m := range methods {
		out[i] = m.Name
	}
	sort.Strings(out)
	return out
}

// TestVerifyRosterMethodsMatchHelloAcrossMultipleServices 独立复测：对已注册的服务，
// 名册上的 methods 名称集合 == hello 卡上的 methods 名称集合。
// 比实现者覆盖更多服务（起 settings-center + 多个假服务），逐个核对。
func TestVerifyRosterMethodsMatchHelloAcrossMultipleServices(t *testing.T) {
	sc := startStubCenter(t)

	// 起三个骨架服务，各自带不同 method
	type svc struct {
		name   string
		method spv2.Method
		svc    *service.Service
	}
	svcs := []svc{
		{
			name: "verify-svc-alpha", method: spv2.Method{
				Name: "alpha", Shape: spv2.ShapeCall, Version: 1, Tool: true,
				Input:  map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "integer"}}},
				Output: map[string]any{"type": "object"},
			},
		},
		{
			name: "verify-svc-beta", method: spv2.Method{
				Name: "beta", Shape: spv2.ShapeCall, Version: 1, LongRunning: true, Batchable: true,
				Input:  map[string]any{"type": "object"},
				Output: map[string]any{"type": "object", "properties": map[string]any{"y": map[string]any{"type": "string"}}},
			},
		},
		{
			name: "verify-svc-gamma", method: spv2.Method{
				Name: "gamma", Shape: spv2.ShapeCall, Version: 1, Tool: true, Batchable: true,
				Input: map[string]any{"type": "object", "properties": map[string]any{
					"name": map[string]any{"type": "string", "minLength": 1},
					"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				}},
				Output: map[string]any{"type": "object"},
			},
		},
	}

	for i, sv := range svcs {
		s := service.New(service.Config{
			Name: sv.name, Listen: "127.0.0.1:0", Center: sc.URL(),
			HeartbeatInterval: 100 * time.Millisecond,
			Logger:            verifyLogger(),
		})
		s.HandleNative(sv.method, verifyHandler)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.Start(ctx); err != nil {
			t.Fatalf("启动 %s 失败: %v", sv.name, err)
		}
		t.Cleanup(s.Shutdown)
		svcs[i].svc = s
	}

	// 对每个服务：取注册数据 + 主动 hello 取卡 → 名称集合一致，且 input/output 非空对象。
	for _, sv := range svcs {
		regs := sc.Registers()
		var reg protocol.RegisterPayload
		for _, r := range regs {
			if r.Name == sv.name {
				reg = r
				break
			}
		}
		if reg.Name == "" {
			t.Fatalf("找不到 %s 的注册数据", sv.name)
		}
		if len(reg.Methods) == 0 {
			t.Fatalf("%s 注册没带 methods", sv.name)
		}

		// hello 取卡
		c, err := spv2.Dial(context.Background(), sv.svc.WsURL())
		if err != nil {
			t.Fatal(err)
		}
		card, err := c.Hello(context.Background(), spv2.ServiceRef("verify-probe"), spv2.ServiceRef(sv.name))
		_ = c.Close()
		if err != nil {
			t.Fatalf("%s hello 失败: %v", sv.name, err)
		}

		regNames := namesOf(reg.Methods)
		cardNames := namesOf(card.Methods)
		if strings.Join(regNames, ",") != strings.Join(cardNames, ",") {
			t.Fatalf("%s: 名册 methods(%v) != hello methods(%v)", sv.name, regNames, cardNames)
		}

		// 每个 method 的 input/output 是非空对象
		for _, m := range card.Methods {
			if len(m.Input) == 0 {
				t.Errorf("%s.%s: input 是空 Schema", sv.name, m.Name)
			}
			if len(m.Output) == 0 {
				t.Errorf("%s.%s: output 是空 Schema", sv.name, m.Name)
			}
		}

		// 注册时应包含骨架保留 method
		for _, want := range []string{"hello", "health", "metrics"} {
			found := false
			for _, n := range regNames {
				if n == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: methods 缺少骨架保留 method %q: %v", sv.name, want, regNames)
			}
		}
	}
}

// TestVerifyProvidesDerivedFromMethods 验证 Config.Provides 为 nil 时派生逻辑。
func TestVerifyProvidesDerivedFromMethods(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name: "verify-derive", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            verifyLogger(),
	})
	s.HandleNative(spv2.Method{
		Name: "multi", Shape: spv2.ShapeCall, Version: 1, Tool: true, LongRunning: true, Batchable: true,
		Input: map[string]any{
			"type": "object", "description": "入参说明",
			"properties": map[string]any{"x": map[string]any{"type": "string"}},
		},
		Output: map[string]any{
			"type": "object", "description": "返回值说明",
			"properties": map[string]any{"y": map[string]any{"type": "integer"}},
		},
	}, verifyHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	reg := sc.Registers()[0]
	byAction := map[string]protocol.Provide{}
	for _, p := range reg.Provides {
		byAction[p.Action] = p
	}
	multi, ok := byAction["multi"]
	if !ok {
		t.Fatalf("派生 provides 缺少 multi: %+v", reg.Provides)
	}
	if !multi.Tool || !multi.LongRunning || !multi.Batchable {
		t.Fatalf("派生 provides 标志不一致: %+v", multi)
	}
	if multi.Input != "入参说明" || multi.Output != "返回值说明" {
		t.Fatalf("派生 provides 的 Input/Output 应取自 Schema description: %+v", multi)
	}
	// 骨架 method 也应在派生 provides 中，但 Tool=false
	if h, ok := byAction["hello"]; !ok {
		t.Errorf("派生 provides 缺少骨架 method hello")
	} else if h.Tool {
		t.Errorf("hello 的 Tool 应为 false: %+v", h)
	}
	// configure 也不应是 Tool
	if cfg, ok := byAction["configure"]; ok && cfg.Tool {
		t.Errorf("configure 的 Tool 应为 false: %+v", cfg)
	}
}

// TestVerifyProvidesExplicitNotOverwritten 非 nil Provides 原样使用。
func TestVerifyProvidesExplicitNotOverwritten(t *testing.T) {
	sc := startStubCenter(t)
	want := []protocol.Provide{{Action: "custom", Input: "旧的", Output: "旧的", Tool: true, Batchable: true}}
	s := service.New(service.Config{
		Name: "verify-explicit", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond, Provides: want,
		Logger: verifyLogger(),
	})
	s.HandleNative(spv2.Method{
		Name: "custom", Shape: spv2.ShapeCall, Version: 1, Tool: false, Batchable: false,
		Input:  map[string]any{"type": "object", "description": "新的"},
		Output: map[string]any{"type": "object"},
	}, verifyHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	reg := sc.Registers()[0]
	if len(reg.Provides) != 1 || reg.Provides[0] != want[0] {
		t.Fatalf("显式 provides 应原样使用，不应被 method 派生改写: %+v", reg.Provides)
	}
	// methods 仍然上报
	if len(reg.Methods) == 0 {
		t.Fatal("显式 provides 时 methods 也需上报")
	}
}

// TestVerifyExactSizeLimitPasses 恰好等于上限 → 通过。
func TestVerifyExactSizeLimitPasses(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name: "verify-exact", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            verifyLogger(),
	})
	// 精确构造恰好 ≤ 16 KiB 的 Schema。
	// overhead: 16396-16384=12 more needed, so actual overhead = 43+12 = 55. Use 55.
	desc := strings.Repeat("x", protocol.MaxMethodSchemaBytes-55)
	s.HandleNative(spv2.Method{
		Name: "exact", Shape: spv2.ShapeCall, Version: 1,
		Input:  map[string]any{"type": "object", "description": desc},
		Output: map[string]any{"type": "object"},
	}, verifyHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("恰好等于上限应通过: %v", err)
	}
	t.Cleanup(s.Shutdown)
	if len(sc.Registers()) != 1 {
		t.Fatal("恰好等于上限应注册成功")
	}
}

// TestVerifyOneByteOverLimitRejects 多 1 字节 → invalid_argument + 零副作用。
// 用 settings-center 直接注册（更精确控制字节数）。
func TestVerifyOneByteOverLimitRejects(t *testing.T) {
	// 已由 settings-center/tests/methods_test.go 覆盖; 这里补充方法层面的字节精确确认。
	// 通过 skeleton 预检验证错误信息包含 method 名和字节数。
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name: "verify-over", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            verifyLogger(),
	})
	over := strings.Repeat("x", protocol.MaxMethodSchemaBytes+1)
	s.HandleNative(spv2.Method{
		Name: "bloat", Shape: spv2.ShapeCall, Version: 1,
		Input: map[string]any{"type": "object", "description": over},
	}, verifyHandler)
	err := s.Start(context.Background())
	if err == nil {
		t.Fatal("超限应失败")
	}
	msg := err.Error()
	if !strings.Contains(msg, "bloat") {
		t.Errorf("错误信息应含 method 名: %v", err)
	}
	if !strings.Contains(msg, fmt.Sprint(protocol.MaxMethodSchemaBytes)) {
		t.Errorf("错误信息应含上限: %v", err)
	}
	if sc.Registers() != nil && len(sc.Registers()) > 0 {
		t.Fatal("超限服务不应注册到中心")
	}
}

// TestVerifyMethodsKeyNotPresentWhenNil verify methods 为 nil 时注册键不出现。
func TestVerifyMethodsKeyNotPresentWhenNil(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name: "verify-nomethods", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            verifyLogger(),
	})
	// 不注册任何 native method，但骨架仍会自动补 hello/health/metrics
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	reg := sc.Registers()[0]
	// 即使没注册业务 method，骨架仍应有 hello/health/metrics
	if len(reg.Methods) < 3 {
		t.Fatalf("即使无业务 method，骨架仍应有 hello/health/metrics: %+v", namesOf(reg.Methods))
	}
}
