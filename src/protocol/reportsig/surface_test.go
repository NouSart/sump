package reportsig

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProductionSurfaceIsPure(t *testing.T) {
	allowedImports := map[string]bool{
		"crypto/ed25519":                       true,
		"crypto/sha256":                        true,
		"encoding/base64":                      true,
		"encoding/binary":                      true,
		"encoding/hex":                         true,
		"encoding/json":                        true,
		"fmt":                                  true,
		"strconv":                              true,
		"unicode/utf8":                         true,
		"github.com/NouSart/sump/protocol/jcs": true,
	}
	forbidden := []string{"payload_hash", "payloadHash", "storePayloadHash", "storeReportData", "ledgerPhaseOf", "sump/session", "sump/service", "sump/reasoner"}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range forbidden {
			if strings.Contains(string(src), bad) {
				t.Errorf("%s 出现禁止复用或跨服务的标识 %q", name, bad)
			}
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filepath.Join(".", name), src, 0)
		if err != nil {
			t.Fatalf("解析 %s 失败: %v", name, err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok == token.VAR {
					t.Errorf("%s 存在包级可变变量（第 %d 行）", name, fset.Position(d.Pos()).Line)
				}
			}
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if !allowedImports[path] {
				t.Errorf("%s 导入了非白名单依赖 %q", name, path)
			}
		}
	}
	if checked == 0 {
		t.Fatalf("未找到任何生产源文件")
	}
}
