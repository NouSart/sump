package tests

// 名片里的 input/output Schema 必须覆盖实现真正解码 / 回复的载荷结构体
// （名册迁移后 method 的 Schema 就是对外唯一承诺，见 WP-1.2b）。
//
// 覆盖范围：sleep（入 + 出）、cancel（入 + 出）、list（出，含 timers 元素）。
// 显式豁免：list 的 handler 不读请求体（Input 是空对象占位），没有结构体可比；
// 骨架控制面（configure/hello/health/metrics）与 owner 控制面不归本服务的载荷。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
	"github.com/NouSart/sump/timer/payloads"
	"github.com/NouSart/sump/timer/server"
)

func timerMethod(t *testing.T, methods []spv2.Method, name string) spv2.Method {
	t.Helper()
	for _, m := range methods {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("timer 名片里没有 method %q: %+v", name, methods)
	return spv2.Method{}
}

func TestTimerSchemasMatchPayloads(t *testing.T) {
	sc := startStubCenter(t)
	_ = startTimer(t, sc, server.Config{})

	sc.mu.Lock()
	card := sc.cards["timer"]
	sc.mu.Unlock()

	sleep := timerMethod(t, card.Methods, "sleep")
	if err := schemacheck.Check(protocol.TimerSleepPayload{}, sleep.Input); err != nil {
		t.Fatalf("sleep.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.TimerSleepResult{}, sleep.Output); err != nil {
		t.Fatalf("sleep.output 与实际回执不符: %v", err)
	}

	cancel := timerMethod(t, card.Methods, "cancel")
	if err := schemacheck.Check(protocol.TimerCancelPayload{}, cancel.Input); err != nil {
		t.Fatalf("cancel.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.TimerCancelResult{}, cancel.Output); err != nil {
		t.Fatalf("cancel.output 与实际回执不符: %v", err)
	}

	list := timerMethod(t, card.Methods, "list")
	if err := schemacheck.Check(payloads.TimerListResult{}, list.Output); err != nil {
		t.Fatalf("list.output 与实际回执不符: %v", err)
	}
	if err := schemacheck.Check(payloads.TimerItem{}, timerSchemaItems(t, timerSchemaProp(t, list.Output, "timers"))); err != nil {
		t.Fatalf("list.output.timers 的元素与 TimerItem 不符: %v", err)
	}
	// 显式豁免：list 不读请求体，Input 只是空对象占位（没有载荷结构体可比）。
	if desc, _ := list.Input["description"].(string); desc != "{}" {
		t.Fatalf("list.input 应保留迁移前散文 %q，实际 %q", "{}", desc)
	}
}

// timerSchemaProp 取 Schema properties 里的一个子对象 Schema。
func timerSchemaProp(t *testing.T, schema map[string]any, name string) map[string]any {
	t.Helper()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("Schema 没有 properties 对象: %+v", schema)
	}
	sub, ok := props[name].(map[string]any)
	if !ok {
		t.Fatalf("Schema properties 里没有对象 %q: %+v", name, props)
	}
	return sub
}

// timerSchemaItems 取数组 Schema 的元素 Schema。
func timerSchemaItems(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	items, ok := schema["items"].(map[string]any)
	if !ok {
		t.Fatalf("Schema 没有 items 对象: %+v", schema)
	}
	return items
}
