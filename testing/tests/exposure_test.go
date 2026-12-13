package tests

// 工具暴露面：experience 名片 methods 里只有 dig / remember / shared_sessions 标了 Tool:true，
// 其余动作（note / lineheads / prune / consolidate / 发布会话摘要 …）不得被模型看见。
// 改错一个 flag，模型就会多一个不该有的工具；这里钉住。
//
// （同一组断言原先读的是 memory 门面名片；门面已删，改读 experience 自己的卡。）

import (
	"testing"

	"github.com/NouSart/sump/spv2"
)

// 严格模式（第四步 B）：中心与 experience 用登记身份启动，名片经 hello 取
// （探针身份先登记再签名连接）。
func TestExperienceToolExposure(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "experience", "e2e-methods-observer")
	h.Bootstrap(t)

	centerURL := startRealSettingsCenter(t, h)
	experienceURL := startExperienceProc(t, h, centerURL)

	card := fetchCardViaHello(t, h, "e2e-methods-observer", experienceURL, "experience")
	tools := map[string]spv2.Method{}
	for _, m := range card.Methods {
		if m.Tool {
			tools[m.Name] = m
		}
	}
	if len(tools) != 3 {
		t.Fatalf("应只暴露 3 个工具，实际 %v", tools)
	}
	for _, want := range []string{"dig", "remember", "shared_sessions"} {
		if _, ok := tools[want]; !ok {
			t.Fatalf("experience.%s 没暴露给模型（Tool: true 缺失）; 实际暴露=%v", want, tools)
		}
	}
	for _, notWant := range []string{
		"note", "lineheads", "prune", "consolidate",
		"publish_session", "shared_forget", "forget", "inject", "settings_schema",
	} {
		if _, ok := tools[notWant]; ok {
			t.Fatalf("experience.%s 不应作为工具暴露", notWant)
		}
	}
}
