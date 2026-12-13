package tests

// 工具暴露面：sleep（异步）与 cancel 给模型；list 只给门户，不得被模型看见。
//
// 名册条目由已注册 method 出，因此 methods 里除了这三条还有骨架控制面与 owner 控制面
// （configure/hello/health/metrics/owner_status/owner_control），但都不是工具。要守的
// 不变量是「模型可见的工具集只有 sleep 与 cancel」。

import (
	"testing"

	"github.com/NouSart/sump/spv2"
	"github.com/NouSart/sump/timer/server"
)

func TestToolExposure(t *testing.T) {
	sc := startStubCenter(t)
	_ = startTimer(t, sc, server.Config{})

	sc.mu.Lock()
	card := sc.cards["timer"]
	sc.mu.Unlock()
	if card.Name != "timer" {
		t.Fatalf("未找到 timer 名片: %+v", card)
	}

	byName := map[string]spv2.Method{}
	for _, m := range card.Methods {
		byName[m.Name] = m
	}
	sleep, ok := byName["sleep"]
	if !ok || !sleep.Tool || !sleep.LongRunning || sleep.Batchable {
		t.Fatalf("sleep 应是 Tool:true + LongRunning:true（不可批量）: %+v", sleep)
	}
	cancel, ok := byName["cancel"]
	if !ok || !cancel.Tool || cancel.LongRunning || cancel.Batchable {
		t.Fatalf("cancel 应暴露给模型（同步回执，不是长任务）: %+v", cancel)
	}
	if list, ok := byName["list"]; !ok || list.Tool {
		t.Fatalf("list 必须存在且只给门户，不暴露给模型: %+v", list)
	}
	for _, m := range card.Methods {
		if m.Name == "sleep" || m.Name == "cancel" {
			continue
		}
		if m.Tool {
			t.Fatalf("timer 只有 sleep / cancel 暴露给模型，%q 不该是工具: %+v", m.Name, m)
		}
	}
}
