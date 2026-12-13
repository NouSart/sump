package tests

// 工具暴露面：run 是给模型的异步工具；审批与执行反馈走别的通道，不在名片里多露工具。
//
// 名册条目由已注册 method 出，因此 methods 里除了 run 还有骨架控制面与 owner 控制面
// （configure/hello/health/metrics/owner_status/owner_control），但都不是工具。要守的
// 不变量是「模型可见的工具集只有 run」——这也是理由器选工具的唯一判据。

import (
	"testing"

	"github.com/NouSart/sump/shell/server"
	"github.com/NouSart/sump/spv2"
)

func TestToolExposure(t *testing.T) {
	sc := startStubCenter(t)
	_ = startShell(t, sc, server.Config{})

	sc.mu.Lock()
	card := sc.cards["shell"]
	sc.mu.Unlock()
	if card.Name != "shell" {
		t.Fatalf("未找到 shell 名片: %+v", card)
	}

	byName := map[string]spv2.Method{}
	for _, m := range card.Methods {
		byName[m.Name] = m
	}
	run, ok := byName["run"]
	if !ok || !run.Tool || !run.LongRunning || run.Batchable {
		t.Fatalf("run 应是 Tool:true + LongRunning:true（不可批量）: %+v", run)
	}
	for _, m := range card.Methods {
		if m.Name == "run" {
			continue
		}
		if m.Tool {
			t.Fatalf("shell 只有 run 暴露给模型，%q 不该是工具: %+v", m.Name, m)
		}
	}
}
