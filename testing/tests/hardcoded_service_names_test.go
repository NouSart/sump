package tests

// 第 4 条防退化硬约束：通用服务不得硬编码特定服务名。
//
// 核心节点（reasoner / session / experience / 骨架与协议库）一旦按「服务名 == 门户名」分支，
// 换入口、接第二个门户时就被迫改这些通用服务——正是「扩展需要修改别的服务」。
// 正确做法是协议能力标签或帧头引用（见 AGENTS.md 五条防退化硬约束）。
//
// 只扫**非测试**的 Go 源码，且只认字符串字面量：注释里提到门户名不算违规
// （比如解释「这里不再写死 frontend」的注释），测试夹具也不在此列。
// 已有的存量残留登记在 hardcodedLegacy 并写进 TODO.md，只许减少、不许增加；
// 代码修好后忘记删登记，本门禁同样会红（stale 检查），免得豁免表变成垃圾场。

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// hardcodedNameCoreDirs 是本条硬约束覆盖的「通用服务 / 协议底座」模块。
var hardcodedNameCoreDirs = []string{
	"reasoner", "session", "experience", "service", "settings-center", "protocol",
}

// hardcodedForbiddenNames 是明确禁止的具体门户名：诊断文档点名的是这两个。
var hardcodedForbiddenNames = []string{"frontend", "qq"}

// hardcodedLegacy 是四步重构后仍残留的存量命中（键 = 仓库相对路径|字面量）。
// 每条都必须是「非测试代码 + 确实还没解耦」，并在 TODO.md 有对应条目；修好后连同登记一起删。
var hardcodedLegacy = map[string]string{
	"src/session/store/conversations.go|frontend": "门户命名空间一次性迁移常量 PortalEntry（存量数据订正还没改成由配置驱动，TODO「核心服务里残留的门户名硬编码」）",
	"src/session/assemble/render.go|frontend":     "entryLabel 把入口服务名翻成人话（应改成能力标签，TODO「核心服务里残留的门户名硬编码」）",
	"src/session/assemble/render.go|qq":           "entryLabel 把入口服务名翻成人话（应改成能力标签，TODO「核心服务里残留的门户名硬编码」）",
	"src/experience/share.go|frontend":            "entryLabel 与 session 同口径的人话映射（应改成能力标签，TODO「核心服务里残留的门户名硬编码」）",
	"src/experience/share.go|qq":                  "entryLabel 与 session 同口径的人话映射（应改成能力标签，TODO「核心服务里残留的门户名硬编码」）",
}

// hardcodedHit 是一个命中的字符串字面量（带位置，失败信息要能直接点过去）。
type hardcodedHit struct {
	file    string
	line    int
	literal string
}

// TestNoHardcodedServiceNamesInCore 是第 4 条硬约束的门禁本体。
func TestNoHardcodedServiceNamesInCore(t *testing.T) {
	root := repoRootForDocs(t)
	used := map[string]bool{}
	total := 0
	for _, mod := range hardcodedNameCoreDirs {
		dir := filepath.Join(root, "src", mod)
		hits, scanned := scanHardcodedNamesInDir(t, dir)
		total += scanned
		for _, hit := range hits {
			rel, err := filepath.Rel(root, filepath.FromSlash(hit.file))
			if err != nil {
				t.Fatalf("计算 %s 的相对路径失败: %v", hit.file, err)
			}
			relSlash := filepath.ToSlash(rel)
			key := relSlash + "|" + hit.literal
			if _, ok := hardcodedLegacy[key]; ok {
				used[key] = true
				continue
			}
			t.Errorf("%s:%d: 核心服务里写死了门户名 %q——换入口 / 接第二个门户时会被迫改这里；"+
				"改用协议能力标签或帧头引用（见 AGENTS.md 第 4 条）", relSlash, hit.line, hit.literal)
		}
	}
	if total == 0 {
		t.Fatal("一个非测试 Go 文件都没扫到，门禁在空转")
	}
	for key, reason := range hardcodedLegacy {
		if used[key] {
			continue
		}
		t.Errorf("hardcodedLegacy 里的 %q 已不再命中——代码修好了就删掉这条登记（%s）；"+
			"过期豁免会掩盖新问题", key, reason)
	}
}

// scanHardcodedNamesInDir 扫描 dir 下所有非测试 .go 文件里的禁用字面量，返回命中与文件数。
func scanHardcodedNamesInDir(t *testing.T, dir string) ([]hardcodedHit, int) {
	t.Helper()
	var hits []hardcodedHit
	scanned := 0
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", "dist", ".venv", "vendor", ".git", "data":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		scanned++
		found, perr := scanHardcodedNamesInFile(path)
		if perr != nil {
			return perr
		}
		hits = append(hits, found...)
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 %s 失败: %v", dir, err)
	}
	return hits, scanned
}

// scanHardcodedNamesInFile 解析一个 Go 文件，收集等于禁用门户名的字符串字面量。
func scanHardcodedNamesInFile(path string) ([]hardcodedHit, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return scanHardcodedNamesInSource(path, src)
}

// scanHardcodedNamesInSource 是纯函数版本，供自检用合成源码直接调用。
// 用 AST 而不是文本搜索：注释不是 BasicLit，天然被排除。
func scanHardcodedNamesInSource(filename string, src []byte) ([]hardcodedHit, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", filename, err)
	}
	var hits []hardcodedHit
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		value, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		for _, name := range hardcodedForbiddenNames {
			if value == name {
				hits = append(hits, hardcodedHit{
					file:    filepath.ToSlash(filename),
					line:    fset.Position(lit.Pos()).Line,
					literal: value,
				})
				break
			}
		}
		return true
	})
	return hits, nil
}

// TestNoHardcodedServiceNamesGateRules 是门禁自检：命中 / 注释 / 近似串 / 测试文件都要按预期判定。
func TestNoHardcodedServiceNamesGateRules(t *testing.T) {
	t.Run("字面量要红", func(t *testing.T) {
		hits, err := scanHardcodedNamesInSource("x.go", []byte("package x\n\nvar portal = \"frontend\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].literal != "frontend" {
			t.Fatalf("没有抓住字面量 frontend：%v", hits)
		}
	})

	t.Run("注释里的门户名不算", func(t *testing.T) {
		hits, err := scanHardcodedNamesInSource("x.go", []byte("package x\n\n// 这里不再写死 \"qq\"，改由能力标签决定。\nvar portal = \"portal\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 0 {
			t.Fatalf("注释被误判：%v", hits)
		}
	})

	t.Run("近似串不算", func(t *testing.T) {
		hits, err := scanHardcodedNamesInSource("x.go", []byte("package x\n\nvar s = \"frontend-app\"\nvar q = \"qq:group:1\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 0 {
			t.Fatalf("近似串被误判：%v", hits)
		}
	})

	t.Run("_test.go 不算", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package x\n\nvar s = \"qq\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package x\n\nvar s = \"frontend\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		hits, scanned := scanHardcodedNamesInDir(t, dir)
		if scanned != 1 || len(hits) != 1 || hits[0].literal != "qq" {
			t.Fatalf("测试文件没有被跳过（scanned=%d, hits=%v）", scanned, hits)
		}
	})
}
