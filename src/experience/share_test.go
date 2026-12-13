package experience

// 共享经验库的入口展示名：只认名册名片声明的 title（第 4 条防退化硬约束）。
// 核心服务不认识任何具体门户名——门户在名片上给自己起名，这里按入口服务名去名册里查；
// 查不到就原样显示服务名（显示退化，不是错误，也不编名字）。

import (
	"strings"
	"testing"

	"github.com/NouSart/sump/experience/shared"
)

// TestSessionLinesEntryComesFromCardTitle 名册名片声明了 title 时用它渲染入口列。
func TestSessionLinesEntryComesFromCardTitle(t *testing.T) {
	sessions := []shared.Session{
		{ID: "s1", Entry: "qq", Title: "聊天", Tasks: []shared.Task{{Goal: "答疑", Outcome: "完成"}}},
		{ID: "s2", Entry: "frontend", Title: "部署", Tasks: []shared.Task{{Goal: "上线", Outcome: "已上线"}}},
	}
	lines := sessionLines(sessions, 0, map[string]string{"qq": "QQ", "frontend": "门户"})
	if len(lines) != 2 {
		t.Fatalf("应有 2 行: %+v", lines)
	}
	if !strings.HasPrefix(lines[0], "- QQ「聊天」") {
		t.Fatalf("qq 的入口应按名片 title 显示: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "- 门户「部署」") {
		t.Fatalf("frontend 的入口应按名片 title 显示: %q", lines[1])
	}
}

// TestEntryLabelFallsBackToServiceName 查不到展示名时原样显示服务名：
// 名册里没有这个入口 / 名片没声明 title / 根本没有名册（nil）都一样。
func TestEntryLabelFallsBackToServiceName(t *testing.T) {
	cases := []struct {
		name   string
		entry  string
		titles map[string]string
		want   string
	}{
		{"名片声明了展示名", "frontend", map[string]string{"frontend": "门户"}, "门户"},
		{"入口名大小写不敏感", "QQ", map[string]string{"qq": "QQ"}, "QQ"},
		{"名片没声明 title", "qq", map[string]string{"qq": "   "}, "qq"},
		{"入口不在名册里", "qq", map[string]string{"frontend": "门户"}, "qq"},
		{"没有名册（nil）", "qq", nil, "qq"},
		{"空入口没有名片可查", "", map[string]string{"frontend": "门户"}, "会话"},
		{"shell 是通用入口类别", "shell", nil, "终端"},
		{"名片 title 优先于 shell 兜底", "shell", map[string]string{"shell": "命令行"}, "命令行"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := entryLabel(c.entry, c.titles); got != c.want {
				t.Fatalf("entryLabel(%q) = %q，期望 %q", c.entry, got, c.want)
			}
		})
	}
}

// TestSharedViewsEntryComesFromCardTitle 工具输出里的入口列与「其他会话」一节同一口径。
func TestSharedViewsEntryComesFromCardTitle(t *testing.T) {
	sessions := []shared.Session{
		{ID: "s1", Entry: "qq", Title: "聊天", Tasks: []shared.Task{{Goal: "答疑"}}},
		{ID: "s2", Entry: "mystery", Title: "外部入口", Tasks: []shared.Task{{Goal: "试试"}}},
	}
	views := toSharedViews(sessions, 0, map[string]string{"qq": "QQ"})
	if len(views) != 2 {
		t.Fatalf("应有 2 条视图: %+v", views)
	}
	if views[0].Entry != "QQ" {
		t.Fatalf("名册里有的入口应显示名片 title: %q", views[0].Entry)
	}
	if views[1].Entry != "mystery" {
		t.Fatalf("名册里查不到的入口应原样显示服务名: %q", views[1].Entry)
	}
}
