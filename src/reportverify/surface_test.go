package reportverify

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProductionSurfaceIsIndependentAndReadOnly(t *testing.T) {
	libraryImports := map[string]bool{
		"crypto/ed25519":                       true,
		"crypto/sha256":                        true,
		"encoding/base64":                      true,
		"encoding/binary":                      true,
		"encoding/hex":                         true,
		"encoding/json":                        true,
		"fmt":                                  true,
		"sort":                                 true,
		"strconv":                              true,
		"strings":                              true,
		"unicode/utf8":                         true,
		"github.com/NouSart/sump/protocol/jcs": true,
	}
	cliImports := map[string]bool{
		"encoding/json":                        true,
		"flag":                                 true,
		"fmt":                                  true,
		"io":                                   true,
		"os":                                   true,
		"github.com/NouSart/sump/reportverify": true,
	}
	forbiddenEverywhere := []string{
		"sump/protocol/reportsig",
		"sump/session",
		"sump/reasoner",
		"sump/shell",
		"sump/service",
		"database/sql",
		"modernc.org/sqlite",
		"net/http",
		"os/exec",
	}
	forbiddenMutationCalls := []string{"os.WriteFile", "os.Create", "os.OpenFile", "os.Remove", "os.Rename", "os.Mkdir", "http.Get", "sql.Open", "exec.Command"}
	checkedLibrary := 0
	checkedCLI := 0
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		isTest := strings.HasSuffix(path, "_test.go")
		isCLI := filepath.ToSlash(path) == "cmd/reportverify/main.go"
		file, err := parser.ParseFile(token.NewFileSet(), path, source, 0)
		if err != nil {
			t.Fatalf("解析 %s 失败: %v", path, err)
		}
		if !isTest {
			if isCLI {
				checkedCLI++
			} else {
				checkedLibrary++
			}
		}
		for _, imp := range file.Imports {
			importPath := strings.Trim(imp.Path.Value, `"`)
			for _, forbidden := range forbiddenEverywhere {
				if strings.Contains(importPath, forbidden) {
					t.Errorf("%s 导入了禁止依赖 %q", path, importPath)
				}
			}
			if isTest {
				continue
			}
			allowed := libraryImports
			if isCLI {
				allowed = cliImports
			}
			if !allowed[importPath] {
				t.Errorf("%s 导入了生产白名单之外的依赖 %q", path, importPath)
			}
		}
		if !isTest && !isCLI {
			for _, decl := range file.Decls {
				if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.VAR {
					t.Errorf("%s 存在包级可变状态（第 %d 行）", path, gen.Pos())
				}
			}
		}
		if !isTest {
			text := string(source)
			for _, call := range forbiddenMutationCalls {
				if strings.Contains(text, call) {
					t.Errorf("%s 出现生产代码不应有的写盘/网络/执行调用 %q", path, call)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历模块源码失败: %v", err)
	}
	if checkedLibrary == 0 || checkedCLI != 1 {
		t.Fatalf("检查到的生产源文件不足: library=%d cli=%d", checkedLibrary, checkedCLI)
	}

	mod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	modText := string(mod)
	if !strings.Contains(modText, "module github.com/NouSart/sump/reportverify") {
		t.Fatalf("go.mod 模块名不符")
	}
	for _, forbidden := range []string{"reportsig", "sump/session", "sump/reasoner", "sump/shell", "sump/service", "sqlite", "modernc"} {
		if strings.Contains(modText, forbidden) {
			t.Errorf("go.mod 不得依赖 %q", forbidden)
		}
	}
	if strings.Count(modText, "require ") != 1 || !strings.Contains(modText, "github.com/NouSart/sump/protocol v0.0.0") {
		t.Errorf("go.mod 只应直接依赖共享协议模块: %s", modText)
	}

	// 独立实现不得调用 reportsig；源码中只允许 tests 通过固定路径读取冻结向量数据文件。
	for _, name := range []string{"data.go", "digest.go", "receipt.go", "trust.go", "verify.go"} {
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"reportsig", "verifyReport", "admitReport", "RecordV2Atomic"} {
			if strings.Contains(string(source), forbidden) {
				t.Errorf("%s 出现禁止的耦合标识 %q", name, forbidden)
			}
		}
	}
	for _, name := range []string{"data.go", "digest.go", "receipt.go", "trust.go", "verify.go"} {
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, derived := range []string{"receipt.Phase", "receipt.PayloadHash", "receipt.InboundWitnessJSON", "r.Phase", "r.PayloadHash", "r.InboundWitnessJSON"} {
			if strings.Contains(string(source), derived) {
				t.Errorf("%s 不得读取加工列或目击快照 %q 参与认证", name, derived)
			}
		}
	}
}
