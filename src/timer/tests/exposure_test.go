package tests

// 工具暴露面：sleep（异步）与 cancel 给模型；list 只给门户，不得被模型看见。
//
// 名册迁移后 provides 由已注册 method 派生，因此条目不再只有这三条：骨架控制面与 owner
// 控制面（configure/hello/health/metrics/owner_status/owner_control）也在名册里，但都不是
// 工具。要守的不变量是「模型可见的工具集只有 sleep 与 cancel」。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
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

	byAction := map[string]protocol.Provide{}
	for _, p := range card.Provides {
		byAction[p.Action] = p
	}
	sleep, ok := byAction["sleep"]
	if !ok || !sleep.Tool || !sleep.LongRunning || sleep.Batchable {
		t.Fatalf("sleep 应是 Tool:true + LongRunning:true（不可批量）: %+v", sleep)
	}
	cancel, ok := byAction["cancel"]
	if !ok || !cancel.Tool || cancel.LongRunning || cancel.Batchable {
		t.Fatalf("cancel 应暴露给模型（同步回执，不是长任务）: %+v", cancel)
	}
	if list, ok := byAction["list"]; !ok || list.Tool {
		t.Fatalf("list 必须存在且只给门户，不暴露给模型: %+v", list)
	}
	for _, p := range card.Provides {
		if p.Action == "sleep" || p.Action == "cancel" {
			continue
		}
		if p.Tool {
			t.Fatalf("timer 只有 sleep / cancel 暴露给模型，%q 不该是工具: %+v", p.Action, p)
		}
	}
}
