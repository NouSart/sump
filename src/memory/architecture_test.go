package main

// 架构测试：三条 import 规则不靠自觉，靠编译/测试钉住。
//   - session 只能依赖自己的 store / assemble / payloads；
//   - experience 只能依赖 experience/* 与本服务的 payloads 子包；
//   - facade 只能依赖 facade/compose 与模块级共享载荷。
// 共享物只允许 protocol / spv2 / service（以及标准库）。
// 载荷子包（*/payloads）只放线载荷声明，不 import 任何域实现，不构成反向依赖。

import (
	"os/exec"
	"strings"
	"testing"
)

func importsOf(t *testing.T, pkg string) []string {
	t.Helper()
	out, err := exec.Command("go", "list", "-f", `{{join .Imports "\n"}}`, pkg).Output()
	if err != nil {
		t.Fatalf("go list %s: %v", pkg, err)
	}
	return strings.Fields(string(out))
}

func TestDomainImportBoundaries(t *testing.T) {
	cases := []struct {
		pkg     string
		allowed []string
	}{
		{"./session", []string{
			"github.com/NouSart/sump/memory/session/store",
			// session 自有纯函数渲染子包，不触库：组装只吃快照、不 import 任何域实现。
			"github.com/NouSart/sump/memory/session/assemble",
			// session 自己的线载荷（WP-1.3b 从 protocol 迁回）。
			"github.com/NouSart/sump/memory/session/payloads",
			// 模块级共享线载荷（staged 项等 session 与 experience 共用的类型）。
			"github.com/NouSart/sump/memory/payloads",
		}},
		{"./experience", []string{
			"github.com/NouSart/sump/memory/experience/compose",
			"github.com/NouSart/sump/memory/experience/longterm",
			"github.com/NouSart/sump/memory/experience/memnet",
			"github.com/NouSart/sump/memory/experience/redact",
			"github.com/NouSart/sump/memory/experience/shared",
			// experience 自己的线载荷（WP-1.3b 从 protocol 迁回）。
			"github.com/NouSart/sump/memory/experience/payloads",
			// 模块级共享线载荷（staged 项等 session 与 experience 共用的类型）。
			"github.com/NouSart/sump/memory/payloads",
		}},
		{"./facade", []string{
			"github.com/NouSart/sump/memory/facade/compose",
			// 模块级共享线载荷（inject 请求等门面与 experience 共用的类型）。
			"github.com/NouSart/sump/memory/payloads",
		}},
	}
	for _, c := range cases {
		allowed := map[string]bool{}
		for _, p := range c.allowed {
			allowed[p] = true
		}
		for _, imp := range importsOf(t, c.pkg) {
			if !strings.HasPrefix(imp, "github.com/NouSart/sump/memory/") {
				continue
			}
			if !allowed[imp] {
				t.Errorf("%s 不允许 import %s（域边界被打破）", c.pkg, imp)
			}
		}
	}
}
