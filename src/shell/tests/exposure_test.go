package tests

// 工具暴露面：run 是给模型的异步工具；审批与执行反馈走别的通道，不在 provides 里多露工具。
//
// 名册迁移后 provides 由已注册 method 派生，因此条目不再只有 run：骨架控制面与 owner
// 控制面（configure/hello/health/metrics/owner_status/owner_control）也在名册里，但都不是
// 工具。要守的不变量是「模型可见的工具集只有 run」——这也是理由器选工具的唯一判据。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/shell/server"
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

	byAction := map[string]protocol.Provide{}
	for _, p := range card.Provides {
		byAction[p.Action] = p
	}
	run, ok := byAction["run"]
	if !ok || !run.Tool || !run.LongRunning || run.Batchable {
		t.Fatalf("run 应是 Tool:true + LongRunning:true（不可批量）: %+v", run)
	}
	for _, p := range card.Provides {
		if p.Action == "run" {
			continue
		}
		if p.Tool {
			t.Fatalf("shell 只有 run 暴露给模型，%q 不该是工具: %+v", p.Action, p)
		}
	}
}
