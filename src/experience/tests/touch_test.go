package tests

// 注入后的访问计数：只有真正随上下文发出去的条目才累加。
// 注入动作现在是 experience.inject（facade 负责调用与拼装），所以这里直接打 inject，不再经 session。

import (
	"strings"
	"testing"

	experiencepayloads "github.com/NouSart/sump/experience/payloads"
	"github.com/NouSart/sump/experience/shared"
)

func TestContextTouchesInjectedMemories(t *testing.T) {
	sc := startStubCenter(t)
	var sh *shared.Store
	srv := startExperience(t, sc.URL(), 12, func(c *stackConfig) {
		sh = c.Shared
	})
	caller := startStubCaller(t, sc.URL())

	var cat, city experiencepayloads.RememberResult
	if err := callMemory(t, srv.WsURL(), "remember", experiencepayloads.RememberPayload{Kind: "身份", Content: "我养了一只猫", Salience: 0.5}, &cat); err != nil {
		t.Fatal(err)
	}
	if err := callMemory(t, srv.WsURL(), "remember", experiencepayloads.RememberPayload{Kind: "身份", Content: "我住在杭州"}, &city); err != nil {
		t.Fatal(err)
	}

	out := injectSections(t, caller, srv, "c-touch", "我养了一只猫")
	// 前提：命中查询的那条确实被注入了（否则下面的访问计数断言没有意义）。
	if !containsLine(out.Core, "我养了一只猫") && !containsLine(out.Relevant, "我养了一只猫") {
		t.Fatalf("命中查询的条目应被注入: %+v", out)
	}

	entries, err := sh.Longterm.ListActive()
	if err != nil {
		t.Fatal(err)
	}
	hit, ok := findEntry(entries, "我养了一只猫")
	if !ok || hit.AccessCount != 1 || hit.LastAccessAt <= 0 {
		t.Fatalf("被注入的条目应记一次访问: %+v", hit)
	}
	if miss, ok := findEntry(entries, "我住在杭州"); !ok || miss.AccessCount != 0 {
		t.Fatalf("未被注入的条目不应计数: %+v", miss)
	}
}

// containsLine 判断某节里有没有包含 want 的行。
func containsLine(lines []string, want string) bool {
	for _, line := range lines {
		if strings.Contains(line, want) {
			return true
		}
	}
	return false
}
