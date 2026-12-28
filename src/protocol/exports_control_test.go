package protocol

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Category A：控制面 / 线协议（注册、名册、心跳、设置下发与查询、错误上报）。
// 这些类型 + 常量 + 函数构成 SPv2 的控制面契约，留在协议包。
var exportsControl = map[string]bool{
	// types.go — 事件 method 名
	"TypeRoster":   true,
	"TypeSettings": true,

	// control.go — 控制面结构体
	"Setting":              true,
	"RegisterPayload":      true,
	"ServiceCard":          true,
	"MethodSizeError":      true,
	"RosterPayload":        true,
	"HeartbeatPayload":     true,
	"SettingView":          true,
	"ServiceSettings":      true,
	"SettingsListPayload":  true,
	"SettingsResult":       true,
	"SetSettingPayload":    true,
	"ResetSettingPayload":  true,
	"ConfigurePayload":     true,
	"ConfigureResult":      true,
	"ReportSettingPayload": true,
	"SettingReport":        true,
	"SettingResult":        true,
	"SettingsEventPayload": true,
	"ReportPayload":        true,

	// 控制面常量
	"SettingPending":       true,
	"SettingApplied":       true,
	"SettingRejected":      true,
	"SettingUnconfirmed":   true,
	"SettingUndelivered":   true,
	"SettingNotApplied":    true,
	"MaxMethodSchemaBytes": true,
	"MaxCardMethodsBytes":  true,

	// 控制面函数
	"SchemaDescription":   true,
	"ValidateMethodsSize": true,
	"EncodedMethodsBytes": true,

	// codec.go — 编解码工具
	"EncodePayload": true,
	"DecodeRaw":     true,

	// id.go — ID 生成
	"NewID": true,

	// execution_profile.go — 执行环境工具
	"PowerShellArgs":        true,
	"PowerShellEnvironment": true,

	// payloads.go → control.go / payloads_contracts.go 带的函数
	"ClampTaskName": true,
	"MessageMeta":   true,

	// jsonnum (NormalizeJSONNumbers 在 control.go)
	"NormalizeJSONNumbers": true,
}

func TestExportsControl(t *testing.T) {
	checkCategory(t, "control", exportsControl, "control.go", "types.go", "codec.go", "id.go", "execution_profile.go")
}

func init() {
	registerCategory("control", exportsControl)
}

// checkCategory 扫 protocol 包的全部导出名，断言声明的集合与实际完全相等。
func checkCategory(t *testing.T, cat string, declared map[string]bool, files ...string) {
	t.Helper()
	actual := allExportedNames(t, files...)

	for name := range declared {
		if !actual[name] {
			t.Errorf("[%s] 清单里有 %q，但包未导出", cat, name)
		}
	}
	for name := range actual {
		if !declared[name] {
			// 检查是否属于其他类别（归入别的文件）
			if belongsToOtherCategory(name) {
				continue
			}
			t.Errorf("[%s] 包导出了 %q，但清单里没有（应归入哪一类？）", cat, name)
		}
	}
}

// allExportedNames 返回指定文件中定义的所有导出名（type/const/func/var）。
func allExportedNames(t *testing.T, files ...string) map[string]bool {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	// Read all .go files in the package (excluding _test.go)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var goFiles []string
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), "_test.go") || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		goFiles = append(goFiles, filepath.Join(dir, e.Name()))
	}

	fset := token.NewFileSet()
	names := map[string]bool{}

	for _, f := range goFiles {
		node, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, decl := range node.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							names[s.Name.Name] = true
						}
					case *ast.ValueSpec:
						for _, name := range s.Names {
							if name.IsExported() {
								names[name.Name] = true
							}
						}
					}
				}
			case *ast.FuncDecl:
				if d.Name.IsExported() && d.Recv == nil {
					names[d.Name.Name] = true
				}
			}
		}
	}
	return names
}

// registered 是全局去重登记表：同一个导出名不能归入两个类别。
var registered = map[string]string{} // name → category

func registerCategory(cat string, m map[string]bool) {
	for name := range m {
		if prev, ok := registered[name]; ok {
			panic("导出名 " + name + " 已在 " + prev + " 中登记，不能重复归入 " + cat)
		}
		registered[name] = cat
	}
}

// belongsToOtherCategory 在运行时判断：名字是否已被其它 init() 登记。
func belongsToOtherCategory(name string) bool {
	_, ok := registered[name]
	return ok
}

// TestAllExportsCovered 运行时校验：包实际导出的名字，必须有且仅有一个类别登记。
func TestAllExportsCovered(t *testing.T) {
	actual := allExportedNames(t)

	// 检查登记覆盖
	for name := range actual {
		if _, ok := registered[name]; !ok {
			t.Errorf("导出 %q 未在任何类别登记", name)
		}
	}

	// 检查没有登记了但实际不存在的名字
	for name, cat := range registered {
		if !actual[name] {
			t.Errorf("类别 %q 登记了 %q，但包未导出", cat, name)
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
