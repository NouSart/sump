package service_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/service"
)

type foreignStampContextKey struct{}

func TestInboundStampExternalSurfaceIsReadOnly(t *testing.T) {
	typ := reflect.TypeOf(service.InboundStamp{})
	if typ.Kind() != reflect.Struct {
		t.Fatalf("InboundStamp 的底层类型 = %v，期望 struct", typ.Kind())
	}
	if typ.PkgPath() != "github.com/NouSart/sump/service" {
		t.Fatalf("InboundStamp 所属包 = %q，期望 github.com/NouSart/sump/service", typ.PkgPath())
	}
	wantFields := map[string]reflect.Type{
		"authMode":      reflect.TypeOf(""),
		"authenticated": reflect.TypeOf(false),
		"peerID":        reflect.TypeOf(""),
		"claimedID":     reflect.TypeOf(""),
		"method":        reflect.TypeOf(""),
		"frameID":       reflect.TypeOf(""),
		"workID":        reflect.TypeOf(""),
		"callID":        reflect.TypeOf(""),
	}
	if typ.NumField() != len(wantFields) {
		var names []string
		for i := 0; i < typ.NumField(); i++ {
			names = append(names, typ.Field(i).Name)
		}
		t.Fatalf("InboundStamp 字段 = %v，期望恰好 %d 个字段", names, len(wantFields))
	}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath == "" {
			t.Errorf("InboundStamp.%s 是导出字段，章字段必须全部未导出", field.Name)
		}
		if field.Anonymous {
			t.Errorf("InboundStamp.%s 是嵌入字段，章不得嵌入外部可提供的方法集", field.Name)
		}
		want, ok := wantFields[field.Name]
		if !ok {
			t.Errorf("InboundStamp 出现规格之外的字段 %q", field.Name)
			continue
		}
		if field.Type != want {
			t.Errorf("InboundStamp.%s 类型 = %v，期望 %v", field.Name, field.Type, want)
		}
	}

	wantMethods := map[string]reflect.Type{
		"AuthMode":      reflect.TypeOf(""),
		"Authenticated": reflect.TypeOf(false),
		"PeerID":        reflect.TypeOf(""),
		"ClaimedID":     reflect.TypeOf(""),
		"Method":        reflect.TypeOf(""),
		"FrameID":       reflect.TypeOf(""),
		"WorkID":        reflect.TypeOf(""),
		"CallID":        reflect.TypeOf(""),
	}
	for _, rt := range []reflect.Type{typ, reflect.PointerTo(typ)} {
		var names []string
		for i := 0; i < rt.NumMethod(); i++ {
			m := rt.Method(i)
			names = append(names, m.Name)
			want, ok := wantMethods[m.Name]
			if !ok {
				t.Errorf("%v 出现规格之外的导出方法 %s", rt, m.Name)
				continue
			}
			if m.Type.NumIn() != 1 || m.Type.NumOut() != 1 {
				t.Errorf("%v.%s 签名 = %v，期望只接收者这一个入参且仅返回一个只读值", rt, m.Name, m.Type)
				continue
			}
			if m.Type.Out(m.Type.NumOut()-1) != want {
				t.Errorf("%v.%s 返回 %v，期望 %v", rt, m.Name, m.Type.Out(m.Type.NumOut()-1), want)
			}
		}
		if len(names) != len(wantMethods) {
			t.Errorf("%v 导出方法 = %v，期望恰好 %d 个只读访问器", rt, names, len(wantMethods))
		}
	}

	var zero service.InboundStamp
	if zero.AuthMode() != "" || zero.Authenticated() || zero.PeerID() != "" || zero.ClaimedID() != "" ||
		zero.Method() != "" || zero.FrameID() != "" || zero.WorkID() != "" || zero.CallID() != "" {
		t.Errorf("零值章必须是全零只读值：mode=%q authenticated=%v peer=%q claimed=%q method=%q frame=%q work=%q call=%q",
			zero.AuthMode(), zero.Authenticated(), zero.PeerID(), zero.ClaimedID(), zero.Method(), zero.FrameID(), zero.WorkID(), zero.CallID())
	}

	if st, ok := service.InboundStampFrom(nil); ok || st != (service.InboundStamp{}) {
		t.Errorf("InboundStampFrom(nil) = (%+v, %v)，期望零值、false", st, ok)
	}
	if st, ok := service.InboundStampFrom(context.Background()); ok || st != (service.InboundStamp{}) {
		t.Errorf("InboundStampFrom(空 context) = (%+v, %v)，期望零值、false", st, ok)
	}
	forged := context.WithValue(context.Background(), foreignStampContextKey{}, service.InboundStamp{})
	if st, ok := service.InboundStampFrom(forged); ok || st != (service.InboundStamp{}) {
		t.Errorf("外部包用同名私有 key 类型塞入的零值被当成章：(%+v, %v)", st, ok)
	}
}

func inboundStampSourceDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller 取不到测试文件位置")
	}
	return filepath.Dir(file)
}

func mentionsInboundStamp(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name == "InboundStamp"
	case *ast.StarExpr:
		return mentionsInboundStamp(e.X)
	case *ast.ParenExpr:
		return mentionsInboundStamp(e.X)
	}
	return false
}

func TestInboundStampSingleMintSiteInGuard(t *testing.T) {
	dir := inboundStampSourceDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取 service 包目录: %v", err)
	}
	fset := token.NewFileSet()
	mintCalls := map[string]int{}
	contextValueSites := map[string]int{}
	filledLiterals := map[string]int{}
	foundStampType := false
	foundContextKeyType := false
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok != token.TYPE {
					continue
				}
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					switch ts.Name.Name {
					case "InboundStamp":
						foundStampType = true
						st, ok := ts.Type.(*ast.StructType)
						if !ok {
							t.Errorf("%s: InboundStamp 不是 struct 类型", name)
							continue
						}
						for _, field := range st.Fields.List {
							if len(field.Names) == 0 {
								t.Errorf("%s: InboundStamp 不得有嵌入字段", name)
								continue
							}
							for _, ident := range field.Names {
								if ast.IsExported(ident.Name) {
									t.Errorf("%s: InboundStamp.%s 是导出字段", name, ident.Name)
								}
							}
						}
					case "inboundStampContextKey":
						foundContextKeyType = true
						if ast.IsExported(ts.Name.Name) {
							t.Errorf("%s: context key 类型 inboundStampContextKey 不得导出", name)
						}
					default:
						if ast.IsExported(ts.Name.Name) && mentionsInboundStamp(ts.Type) {
							t.Errorf("%s: 导出的类型 %s 指向 InboundStamp，可能绕过私有字段边界", name, ts.Name.Name)
						}
					}
				}
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				if d.Type.Results != nil {
					returnsStamp := false
					for _, field := range d.Type.Results.List {
						if mentionsInboundStamp(field.Type) {
							returnsStamp = true
						}
					}
					if returnsStamp {
						switch {
						case d.Recv == nil && d.Name.Name == "InboundStampFrom":
						case d.Recv == nil && d.Name.Name == "mintInboundStamp":
							if ast.IsExported(d.Name.Name) {
								t.Errorf("%s: mintInboundStamp 必须未导出", name)
							}
						default:
							t.Errorf("%s: %s 能返回 InboundStamp，除 InboundStampFrom 与守卫专用 mintInboundStamp 外不得有其它入口", name, d.Name.Name)
						}
					}
				}
				owner := d.Name.Name
				ast.Inspect(d.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.CallExpr:
						if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "mintInboundStamp" {
							mintCalls[owner]++
						}
						if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WithValue" {
							if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "context" {
								contextValueSites[owner]++
							}
						}
					case *ast.CompositeLit:
						if id, ok := x.Type.(*ast.Ident); ok && id.Name == "InboundStamp" && len(x.Elts) > 0 {
							filledLiterals[owner]++
						}
					}
					return true
				})
			}
		}
	}
	if !foundStampType {
		t.Fatal("未在 service 包源码中找到 InboundStamp 类型声明")
	}
	if !foundContextKeyType {
		t.Fatal("未在 service 包源码中找到包内 context key 类型 inboundStampContextKey")
	}
	if !reflect.DeepEqual(mintCalls, map[string]int{"guardHandler": 1}) {
		t.Errorf("mintInboundStamp 调用点 = %v，期望只有 guardHandler 调用 1 次", mintCalls)
	}
	if !reflect.DeepEqual(filledLiterals, map[string]int{"mintInboundStamp": 1}) {
		t.Errorf("带字段的 InboundStamp 复合字面量位置 = %v，期望只有 mintInboundStamp 中的 1 处", filledLiterals)
	}
	if !reflect.DeepEqual(contextValueSites, map[string]int{"guardHandler": 1}) {
		t.Errorf("context.WithValue 调用点 = %v，期望只有 guardHandler 交付章的这一处", contextValueSites)
	}
}

func goBuildTool(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	p := filepath.Join(runtime.GOROOT(), "bin", name)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("找不到 go 可执行文件（LookPath 失败，GOROOT 候选 %s 也不存在）: %v", p, err)
	}
	return p
}

func buildExternalProbe(t *testing.T, goBin, dir, source string) (string, bool) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o600); err != nil {
		t.Fatalf("写编译探针 main.go: %v", err)
	}
	exe := "probe"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "build", "-o", filepath.Join(dir, exe), ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOTOOLCHAIN=local")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("外部编译探针超时: %v\n%s", ctx.Err(), out)
	}
	return string(out), err == nil
}

func TestInboundStampCompileNegativeProbes(t *testing.T) {
	goBin := goBuildTool(t)
	serviceDir := inboundStampSourceDir(t)
	root := filepath.Clean(filepath.Join(serviceDir, "..", ".."))
	dep := func(name string) string {
		return strconv.Quote(filepath.ToSlash(filepath.Join(root, "src", name)))
	}
	mod := strings.Join([]string{
		"module ingressc01probe",
		"",
		"go 1.26",
		"",
		"require github.com/NouSart/sump/service v0.0.0",
		"",
		"replace github.com/NouSart/sump/service => " + dep("service"),
		"replace github.com/NouSart/sump/spv2 => " + dep("spv2"),
		"replace github.com/NouSart/sump/protocol => " + dep("protocol"),
		"",
	}, "\n")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o600); err != nil {
		t.Fatalf("写外部模块 go.mod: %v", err)
	}

	const positive = `package main

import (
	"context"
	"fmt"

	"github.com/NouSart/sump/service"
)

func main() {
	var st service.InboundStamp
	got, ok := service.InboundStampFrom(context.Background())
	fmt.Println(st.AuthMode(), st.Authenticated(), got.CallID(), ok)
}
`
	if out, ok := buildExternalProbe(t, goBin, dir, positive); !ok {
		t.Fatalf("正对照失败：外部包使用零值章、只读访问器与 InboundStampFrom 应当可以编译。go build 输出:\n%s", out)
	}

	negative := []struct {
		name       string
		source     string
		wantSubstr []string
	}{
		{
			name: "field_composite_literal",
			source: `package main

import "github.com/NouSart/sump/service"

func main() {
	_ = service.InboundStamp{authMode: "strict", authenticated: true}
}
`,
			wantSubstr: []string{"unexported field authMode"},
		},
		{
			name: "field_assignment",
			source: `package main

import "github.com/NouSart/sump/service"

func main() {
	var st service.InboundStamp
	st.authenticated = true
	_ = st
}
`,
			wantSubstr: []string{"st.authenticated undefined"},
		},
		{
			name: "exported_mint_function_missing",
			source: `package main

import "github.com/NouSart/sump/service"

func main() {
	_, _ = service.MintInboundStamp(nil, "report_result")
}
`,
			wantSubstr: []string{"undefined: service.MintInboundStamp"},
		},
		{
			name: "context_key_not_exported",
			source: `package main

import (
	"context"

	"github.com/NouSart/sump/service"
)

func main() {
	ctx := context.WithValue(context.Background(), service.inboundStampContextKey{}, service.InboundStamp{})
	_, _ = service.InboundStampFrom(ctx)
}
`,
			wantSubstr: []string{"inboundStampContextKey not exported by package service"},
		},
	}
	for _, tc := range negative {
		t.Run(tc.name, func(t *testing.T) {
			out, ok := buildExternalProbe(t, goBin, dir, tc.source)
			if ok {
				t.Fatalf("外部包负例 %s 竟然编译通过；生产导出面可能出现了后门:\n%s", tc.name, tc.source)
			}
			for _, want := range tc.wantSubstr {
				if !strings.Contains(out, want) {
					t.Errorf("编译失败输出未包含 %q，无法确认是预期边界拒绝。输出:\n%s", want, out)
				}
			}
		})
	}
}
