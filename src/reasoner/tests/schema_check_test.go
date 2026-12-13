package tests

// 名片里的 Schema 必须覆盖实现真正解码 / 回复的载荷结构体（schemacheck 反射比对）。
//
// 这是名册迁移的另一半：动作声明只剩 method 一份之后，Input/Output 的散文与字段说明都只剩
// Schema 这一个家——Schema 缺字段就等于对外承诺错参数。工具 method 与非工具 method 一视同仁
// （入站动作的 Schema 同样会被别的服务照着调）。

import (
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/reasoner/server"
	"github.com/NouSart/sump/service/schemacheck"
)

// methodSchema 是名片里一个 method 的两份 Schema。
type methodSchema struct {
	input  map[string]any
	output map[string]any
}

// reasonerMethodSchemas 把注册载荷里的 methods 摊成「名字 → Schema」。
func reasonerMethodSchemas(t *testing.T, reg protocol.RegisterPayload) map[string]methodSchema {
	t.Helper()
	out := make(map[string]methodSchema, len(reg.Methods))
	for _, m := range reg.Methods {
		out[m.Name] = methodSchema{input: m.Input, output: m.Output}
	}
	return out
}

// schemaProps 取 Schema 的 properties 名字（排序后返回，便于逐字比较）。
func schemaProps(schema map[string]any) []string {
	props, _ := schema["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestReasonerSchemaMatchesPayloads：每个 method 的 Input 覆盖 handler 解码的结构体，
// 回复有结构体的再看 Output；回复是内联 map 的，逐个核对「回复里真正出现的键」。
func TestReasonerSchemaMatchesPayloads(t *testing.T) {
	sc := startStubCenter(t)
	startReasoner(t, sc.URL())
	methods := reasonerMethodSchemas(t, reasonerRegister(t, sc))

	// 载荷结构体：handler 解的就是它。
	payloads := []struct {
		method string
		in     any
		out    any // nil = 回复没有结构体（下面用键集合断言）
	}{
		{"message", protocol.MessagePayload{}, nil},
		{"think", protocol.ThinkPayload{}, protocol.ThinkResult{}},
		{"debug_call", server.DebugCallPayload{}, nil},
		{"report_result", protocol.AsyncResultPayload{}, nil},
		{"resume", protocol.ResumePayload{}, nil},
		{"user_hold", protocol.UserHoldPayload{}, nil},
		{"retry", payloads.RetryPayload{}, payloads.RetryResult{}},
		// echo 接收任意值（body 直接解成 any，见 src/reasoner/server/server.go 的 echo）：
		// 没有结构体可反射，是**显式豁免**——Schema 只留一句「任意」，不为它编造 properties。
	}
	for _, tc := range payloads {
		ms, ok := methods[tc.method]
		if !ok {
			t.Fatalf("名片里没有 method %q", tc.method)
		}
		if err := schemacheck.Check(tc.in, ms.input); err != nil {
			t.Fatalf("%s.input 与 handler 解码的载荷不符: %v", tc.method, err)
		}
		if tc.out != nil {
			if err := schemacheck.Check(tc.out, ms.output); err != nil {
				t.Fatalf("%s.output 与 handler 的回复不符: %v", tc.method, err)
			}
		}
	}

	// 回复是内联 map 的 method：Schema 的 properties 必须正好是回复里出现的键。
	// （产出这些键的地方：message.go / infer.go 的 status、queued；async.go 的
	// status、delivery；resume.go 无状态单步只回 status；hold.go 的 status、level；
	// server.go 的 echo 的 who、echo。）
	receipts := []struct {
		method string
		keys   []string
	}{
		{"message", []string{"status", "queued"}},
		{"report_result", []string{"status", "delivery"}},
		{"resume", []string{"status"}},
		{"user_hold", []string{"status", "level"}},
		{"echo", []string{"who", "echo"}},
		{"debug_call", nil}, // 回执是目标服务的原始响应，形状不由本服务决定
	}
	for _, tc := range receipts {
		ms, ok := methods[tc.method]
		if !ok {
			t.Fatalf("名片里没有 method %q", tc.method)
		}
		want := append([]string(nil), tc.keys...)
		sort.Strings(want)
		if got := schemaProps(ms.output); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%s.output 的 properties = %v, 期望 %v（回复里真正出现的键）", tc.method, got, want)
		}
	}

	// 每个 method 的两个 Schema 都要有顶层 description：名册上给人的散文只剩这一个家。
	// 骨架控制面（configure/hello/health/metrics）的通用 Schema 由骨架生成、没有散文，
	// 它们不是本服务的声明，跳过。
	for name, ms := range methods {
		if skeletonMethod(name) {
			continue
		}
		if protocol.SchemaDescription(ms.input) == "" {
			t.Fatalf("%s.input 缺顶层 description", name)
		}
		if protocol.SchemaDescription(ms.output) == "" {
			t.Fatalf("%s.output 缺顶层 description", name)
		}
	}
}

// skeletonMethod 判断是否是 service 骨架自己补进名片的方法（声明不在本模块）。
func skeletonMethod(name string) bool {
	switch name {
	case "configure", "hello", "health", "metrics":
		return true
	}
	return false
}
