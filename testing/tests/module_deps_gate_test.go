// 永久门禁：src/ 下每个模块的 go.mod 不得依赖其他业务服务模块。
//
// 规则（唯一允许共享的就是协议）：
//   - 每个模块只允许依赖本仓的 protocol（协议声明）、spv2（线协议实现）、service（Go 服务骨架）；
//   - 其余 github.com/NouSart/sump/... 的 require / replace 一律算违规；
//   - 模块 replace 自己不算违规；
//   - protocol、spv2、service 是协议基础模块，同样只能依赖彼此，不得依赖任何业务服务模块。
//
// 解析规则覆盖 go.mod 的四种写法：单行 require、多行 require ( ... ) 块、
// 单行 replace、多行 replace ( ... ) 块；replace 同时检查被替换的路径和替换目标。
// 判定逻辑是纯函数 moduleDepViolations（只吃 go.mod 文本），表驱动用例直接喂文本，
// 不需要改动真实文件就能证明门禁对每种写法都有效。
package tests

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// repoModulePrefix 是本仓 Go 模块的公共前缀；去掉它就是模块后缀（如 "memory"）。
const repoModulePrefix = "github.com/NouSart/sump/"

// 依赖种类：replace 的左右两侧分开记，报错时能看出是哪一侧越界。
const (
	kindRequire       = "require"
	kindReplace       = "replace"
	kindReplaceTarget = "replace 目标"
)

// allowedLocalModules 是允许被任何模块依赖的本仓模块（协议基础模块）。
var allowedLocalModules = map[string]bool{
	"protocol": true,
	"spv2":     true,
	"service":  true,
}

// moduleDepViolation 是一条跨业务模块依赖的判定结果。
type moduleDepViolation struct {
	Mod  string // 违规模块的后缀，如 "batch"
	Dep  string // 被依赖的本仓模块后缀（第一段），如 "memory"
	Kind string // require / replace / replace 目标
	Raw  string // 原始行，便于定位
	Base bool   // 违规模块本身是协议基础模块
}

// String 生成门禁报错行：必须能读出「哪个模块依赖了哪个模块」。
func (v moduleDepViolation) String() string {
	role := "业务模块"
	if v.Base {
		role = "协议基础模块"
	}
	return fmt.Sprintf("  %s（%s）依赖了 %s（%s）：%s", v.Mod, role, v.Dep, v.Kind, v.Raw)
}

// key 是表驱动断言用的稳定标识（模块 + 被依赖方 + 种类）。
func (v moduleDepViolation) key() string {
	return v.Mod + " -> " + v.Dep + " (" + v.Kind + ")"
}

// moduleDepViolations 解析一份 go.mod 文本，返回其中的跨业务模块依赖。
//
// 纯函数：不读文件、不看环境，同样的文本永远得到同样的结果。
func moduleDepViolations(modText string) []moduleDepViolation {
	modSuffix, isLocalModule := localModuleSuffix(goModModuleName(modText))
	base := isLocalModule && allowedLocalModules[modSuffix]

	var out []moduleDepViolation

	// check 判一条依赖路径；非本仓路径（外部库、文件系统路径）直接放行。
	check := func(kind, path, raw string) {
		suffix, ok := localModuleSuffix(path)
		if !ok {
			return
		}
		// go.mod 里写的是模块路径；万一是子包路径（memory/payloads），取第一段当模块。
		dep := suffix
		if i := strings.IndexRune(suffix, '/'); i >= 0 {
			dep = suffix[:i]
		}
		if dep == modSuffix {
			return // 模块 replace / require 自己不算违规
		}
		if allowedLocalModules[dep] {
			return
		}
		out = append(out, moduleDepViolation{Mod: modSuffix, Dep: dep, Kind: kind, Raw: raw, Base: base})
	}

	// require 行：第一个字段是依赖路径。
	checkRequire := func(args, raw string) {
		if fields := strings.Fields(args); len(fields) > 0 {
			check(kindRequire, fields[0], raw)
		}
	}

	// replace 行：[A [v]] => [B [v]]；左侧与右侧都可能是本仓模块。
	checkReplace := func(args, raw string) {
		parts := strings.SplitN(args, "=>", 2)
		left := strings.Fields(strings.TrimSpace(parts[0]))
		if len(left) == 0 {
			return
		}
		check(kindReplace, left[0], raw)
		if len(parts) == 2 {
			if right := strings.Fields(strings.TrimSpace(parts[1])); len(right) > 0 {
				check(kindReplaceTarget, right[0], raw)
			}
		}
	}

	block := "" // "" / "require" / "replace"：多行括号块的当前状态
	for _, rawLine := range strings.Split(modText, "\n") {
		line := strings.TrimSpace(stripGoModComment(rawLine))
		if line == "" {
			continue
		}
		switch {
		case block != "" && line == ")":
			block = ""
		case block == "" && line == "require (":
			block = "require"
		case block == "" && line == "replace (":
			block = "replace"
		case block == "" && strings.HasPrefix(line, "require "):
			checkRequire(strings.TrimPrefix(line, "require "), line)
		case block == "" && strings.HasPrefix(line, "replace "):
			checkReplace(strings.TrimPrefix(line, "replace "), line)
		case block == "require":
			checkRequire(line, line)
		case block == "replace":
			checkReplace(line, line)
		}
	}
	return out
}

// goModModuleName 取出 `module github.com/NouSart/sump/x` 里的完整路径。
func goModModuleName(modText string) string {
	for _, rawLine := range strings.Split(modText, "\n") {
		line := strings.TrimSpace(stripGoModComment(rawLine))
		if !strings.HasPrefix(line, "module ") {
			continue
		}
		return strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "module ")), `"`)
	}
	return ""
}

// localModuleSuffix 判断一个模块路径是不是本仓模块，是则返回去掉公共前缀的后缀。
func localModuleSuffix(modPath string) (string, bool) {
	if !strings.HasPrefix(modPath, repoModulePrefix) {
		return "", false
	}
	suffix := strings.TrimPrefix(modPath, repoModulePrefix)
	if suffix == "" {
		return "", false
	}
	return suffix, true
}

// stripGoModComment 去掉行尾 // 注释（模块路径里不会出现 //，替换目标也不会）。
func stripGoModComment(line string) string {
	if i := strings.Index(line, "//"); i >= 0 {
		return line[:i]
	}
	return line
}

// TestBusinessModuleDeps 扫真实 src/*/go.mod：任何跨业务模块依赖都让门禁失败。
func TestBusinessModuleDeps(t *testing.T) {
	srcDir, err := filepath.Abs(filepath.Join("..", "..", "src"))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Fatal(err)
	}

	var violations []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		modPath := filepath.Join(srcDir, e.Name(), "go.mod")
		data, err := os.ReadFile(modPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatalf("读 %s 失败: %v", modPath, err)
		}
		for _, v := range moduleDepViolations(string(data)) {
			violations = append(violations, v.String())
		}
	}
	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("跨业务模块依赖（违反架构红线「唯一共享物是协议」）：\n%s", strings.Join(violations, "\n"))
	}
}

// TestModuleDepParser 是门禁本身的表驱动用例：纯函数逐种写法都判得出来。
func TestModuleDepParser(t *testing.T) {
	cases := []struct {
		name string
		mod  string
		want []string // 期望的违规 key：模块 -> 被依赖方 (种类)
	}{
		{
			// 事故里实际出现过的写法：多行括号块里嵌一条别的服务的模块。
			name: "多行 require 块里的业务模块",
			mod: `module github.com/NouSart/sump/batch

go 1.26

require (
	github.com/NouSart/sump/protocol v0.0.0
	github.com/NouSart/sump/memory v0.0.0
	github.com/NouSart/sump/spv2 v0.0.0
)
`,
			want: []string{"batch -> memory (" + kindRequire + ")"},
		},
		{
			name: "单行 require 的业务模块",
			mod: `module github.com/NouSart/sump/files

require github.com/NouSart/sump/shell v0.0.0
`,
			want: []string{"files -> shell (" + kindRequire + ")"},
		},
		{
			name: "单行 replace 的业务模块",
			mod: `module github.com/NouSart/sump/timer

replace github.com/NouSart/sump/memory => ../../src/memory
`,
			want: []string{"timer -> memory (" + kindReplace + ")"},
		},
		{
			name: "多行 replace 块里的业务模块",
			mod: `module github.com/NouSart/sump/reasoner

replace (
	github.com/NouSart/sump/protocol => ../protocol
	github.com/NouSart/sump/memory => ../memory
)
`,
			want: []string{"reasoner -> memory (" + kindReplace + ")"},
		},
		{
			name: "replace 目标指向业务模块",
			mod: `module github.com/NouSart/sump/shell

replace github.com/example/thing => github.com/NouSart/sump/memory v0.0.0
`,
			want: []string{"shell -> memory (" + kindReplaceTarget + ")"},
		},
		{
			name: "子包路径按所属模块判",
			mod: `module github.com/NouSart/sump/images

require github.com/NouSart/sump/memory/payloads v0.0.0
`,
			want: []string{"images -> memory (" + kindRequire + ")"},
		},
		{
			name: "合法依赖：protocol / spv2 / service",
			mod: `module github.com/NouSart/sump/approval

require (
	github.com/NouSart/sump/protocol v0.0.0
	github.com/NouSart/sump/service v0.0.0
	github.com/NouSart/sump/spv2 v0.0.0
	github.com/gorilla/websocket v1.5.3
)

replace (
	github.com/NouSart/sump/protocol => ../protocol
	github.com/NouSart/sump/service => ../service
	github.com/NouSart/sump/spv2 => ../spv2
)
`,
			want: nil,
		},
		{
			name: "模块 replace 自己不算违规",
			mod: `module github.com/NouSart/sump/batch

replace github.com/NouSart/sump/batch => ../../src/batch

require github.com/NouSart/sump/batch v0.0.0
`,
			want: nil,
		},
		{
			name: "协议基础模块依赖业务模块",
			mod: `module github.com/NouSart/sump/protocol

require (
	github.com/NouSart/sump/spv2 v0.0.0
	github.com/NouSart/sump/memory v0.0.0
)
`,
			want: []string{"protocol -> memory (" + kindRequire + ")"},
		},
		{
			name: "协议基础模块之间互相依赖是合法的",
			mod: `module github.com/NouSart/sump/service

require (
	github.com/NouSart/sump/protocol v0.0.0
	github.com/NouSart/sump/spv2 v0.0.0
)

replace github.com/NouSart/sump/protocol => ../protocol
`,
			want: nil,
		},
		{
			name: "外部模块与文件系统替换目标不算违规",
			mod: `module github.com/NouSart/sump/qq

require github.com/gorilla/websocket v1.5.3

replace github.com/gorilla/websocket => ../../vendor/websocket
`,
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := moduleDepViolations(tc.mod)
			var gotKeys []string
			for _, v := range got {
				gotKeys = append(gotKeys, v.key())
				// 报错行必须能读出「哪个模块依赖了哪个模块」。
				msg := v.String()
				if !strings.Contains(msg, v.Mod) || !strings.Contains(msg, v.Dep) {
					t.Errorf("报错行没说清依赖双方: %q", msg)
				}
				if wantBase := (v.Mod == "protocol" || v.Mod == "spv2" || v.Mod == "service"); v.Base != wantBase {
					t.Errorf("%s 的 Base 标记 = %v, want %v", v.Mod, v.Base, wantBase)
				}
			}
			if len(gotKeys) != len(tc.want) {
				t.Fatalf("违规数 = %d %v, want %d %v", len(gotKeys), gotKeys, len(tc.want), tc.want)
			}
			for i := range tc.want {
				if gotKeys[i] != tc.want[i] {
					t.Errorf("第 %d 条违规 = %q, want %q（全部: %v）", i, gotKeys[i], tc.want[i], gotKeys)
				}
			}
		})
	}
}
