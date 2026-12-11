package tests

// 设置中心自己的名册条目只声明 methods：迁移前的 3 条公开动作（ping / roster / report）
// 仍在，散文（Schema 顶层 description）与迁移前一字不差；全部 method 都不是工具 / 长任务 /
// 批量动作——名片从 provides 迁到 methods 不改变模型可见的工具集。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// legacySelfMethod 是迁移前手写 provides 里一条动作的公开声明（名称 + 散文）。
type legacySelfMethod struct {
	name   string
	input  string
	output string
}

// legacySelfMethods 是迁移前的公开动作清单（acbf325 的 src/settings-center/server/server.go，
// 一字未改）；Tool / LongRunning / Batchable 当时均为零值。
var legacySelfMethods = []legacySelfMethod{
	{name: "ping", output: "pong（连通性测试）"},
	{name: "roster", output: "最新全量服务清单（DNS 式拉取）"},
	{name: "report", input: "{kind?, message}", output: "回执（中心记日志并交给消费挂点）"},
}

// schemaDesc 取 JSON Schema 顶层的 description（没有就留空）。
func schemaDesc(schema map[string]any) string {
	desc, _ := schema["description"].(string)
	return desc
}

// TestSelfMethodsKeepLegacyContract：名册条目上 methods 的名称、散文与标志，等价于迁移前
// 手写 provides 承诺的那份契约（迁移后 provides 不再是名片的字段）。
func TestSelfMethodsKeepLegacyContract(t *testing.T) {
	s := startMethodCenter(t)
	c := dialCenter(t, centerURL(s))

	var roster protocol.RosterPayload
	if err := callCenter(t, c, "roster", nil, &roster); err != nil {
		t.Fatal(err)
	}
	self, ok := cardByName(roster, "settings-center")
	if !ok {
		t.Fatalf("名册里没有设置中心自己: %+v", roster)
	}
	if len(self.Methods) == 0 {
		t.Fatal("设置中心自己的名片没有 methods")
	}

	byName := map[string]spv2.Method{}
	for _, m := range self.Methods {
		if _, dup := byName[m.Name]; dup {
			t.Fatalf("methods 出现重复名称 %q: %+v", m.Name, self.Methods)
		}
		byName[m.Name] = m
	}

	// 1. 迁移前的公开动作逐个还在，散文（Schema 顶层 description）原样一致。
	for _, want := range legacySelfMethods {
		got, ok := byName[want.name]
		if !ok {
			t.Fatalf("methods 丢了迁移前声明的动作 %q: %+v", want.name, self.Methods)
		}
		if schemaDesc(got.Input) != want.input || schemaDesc(got.Output) != want.output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.name, schemaDesc(got.Input), schemaDesc(got.Output), want.input, want.output)
		}
	}

	// 2. 全部 method 都不是工具 / 长任务 / 批量动作：迁移前手写 provides 的这三项标志都是
	//    零值，控制面 method（register / heartbeat / list_settings / set_setting /
	//    reset_setting / report_setting）当时也不是工具——模型的工具集不因迁移改变。
	for _, m := range self.Methods {
		if m.Tool || m.LongRunning || m.Batchable {
			t.Fatalf("设置中心 method %q 不应作为工具/长任务/批量动作暴露: %+v", m.Name, m)
		}
	}
}
