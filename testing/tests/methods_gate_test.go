package tests

// 已注册 method 的 Input Schema 门禁：名册 `methods[]` 是**唯一名片**。
//
// 守的规则只有一条——**每个经 `Handle` / `HandleNative`（含经辅助函数间接注册）注册的
// method 都必须带非空 `Input` Schema**。名册消费者与模型都从这里取参数形状；空 Schema 只能
// 退化成 `{"type":"object"}`，等于让调用方猜「参数是什么」。
//
// 用源码 AST 比对而不是起服务：17 个模块逐个起进程太慢，而这里要的就是「声明对不对」。
// 动态生成、源码里拿不到静态 Schema 的注册必须登记到 inputExempt 并计数，不能静默跳过；
// 登记过的豁免若一次都没命中就报错——过期豁免会掩盖新问题。
//
// 历史：本文件原名 `provides_gate_test.go`，当年守的是已删除的 `provides` 字段与 `Handle`
// 的双向比对（声明了没实现 / 实现了没声明）。`provides` 整体删除后（破坏性变更，登记在
// docs/concepts/protocol.md §8）名片只剩 `methods`，"声明了没实现"这一半由「注册点即声明」
// 从构造上消失，于是只保留并强化 Input Schema 这一半，文件随之改名。

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// inputExempt 是显式豁免表：key 是模块名，value 是「注册点（文件基名:函数名）→ 理由」。
//
// 只登记**源码里拿不到静态 Schema 声明**的注册点，或明确不是可部署服务的登记；动态注册
// 的处数会一并计数并在失败信息里说明，不会静默跳过。往这里加一条等于承认该注册点无法
// 由静态门禁核对，理由必须写清是哪一类。
var inputExempt = map[string]map[string]string{
	// approval 的 `send` 子命令是观察客户端（注册到设置中心只为收 report_result），
	// 不是可部署服务、不进名册；该 method 的 Schema 随 approval 迁移由服务侧补齐，
	// 本包写范围不含 approval 的文件，故先显式豁免。
	"approval": {
		"main.go:send": "CLI 观察客户端，不是可部署服务；method 随 approval 迁移补 Schema",
	},
	// 评测 harness 的假入口（自派发，不经 service 骨架），不是可部署服务。
	"evals": {
		"stack.go:startBoss": "评测 harness 的假入口，不是可部署服务",
	},
	// mcp 的 import method 按配置动态生成，源码里没有静态 Method 字面量。
	"mcp": {
		"native.go:registerNativeMethods": "按 import 配置动态生成的 method，无静态 Schema 字面量",
	},
	// 骨架把各服务已注册的 native method 转挂到 /spv2 服务端：声明由各服务的 HandleNative 负责，
	// 本规则在那些调用点检查。
	"service": {
		"spv2_bridge.go:buildSPv2": "骨架转挂已注册的 native method，声明由各服务 HandleNative 负责",
	},
}

// TestRegisteredMethodsDeclareSchema 检查每个模块的每个 method 注册点都带非空 Input Schema。
func TestRegisteredMethodsDeclareSchema(t *testing.T) {
	root := repoRoot(t)
	mods := goModules(t, root)
	if len(mods) == 0 {
		t.Fatal("没找到任何 Go 模块")
	}

	rec := &exemptRecorder{used: map[string]bool{}}
	for _, mod := range mods {
		name := filepath.Base(mod) // 例外表按模块名登记，与所在分组无关
		// spv2 是协议参考实现库，不是可部署服务（不在 protocol.md §9 的服务清单里）：
		// 它的 `Handle` 就是 mux API 本身，随包的 entry / memory / reasoner 参考实现是教学样例，
		// 不参与名册，所以不按「可部署服务」的口径要求 Input Schema。
		if name == "spv2" {
			continue
		}
		sc := scanModule(t, filepath.Join(root, mod))
		if len(sc.decls) == 0 && len(sc.sites) == 0 {
			continue // 没有 method 声明的模块（如 protocol、spv2 的 mux 之外的部分）
		}
		problems, notes := checkRegisteredMethodSchemas(name, sc, rec)
		for _, problem := range problems {
			t.Errorf("%s", problem)
		}
		for _, note := range notes {
			t.Log(note)
		}
	}
	for _, problem := range rec.staleProblems(inputExempt) {
		t.Errorf("%s", problem)
	}
}

// ---------- 规则：每个已注册 method 必须带非空 Input Schema ----------

// checkRegisteredMethodSchemas 对模块里每个注册点核对规则，返回问题清单与说明。
// 动态注册（扫描器解析不出的）必须在 inputExempt 登记；处数会写进失败信息。
func checkRegisteredMethodSchemas(mod string, sc moduleScan, rec *exemptRecorder) (problems, notes []string) {
	declsByName := map[string][]methodDecl{}
	for _, d := range sc.decls {
		if d.name != "" {
			declsByName[d.name] = append(declsByName[d.name], d)
		}
	}
	dynamic := 0
	for _, s := range sc.sites {
		switch s.kind {
		case regDynamic:
			dynamic++
		case regHelper:
			if len(sc.helpers[s.method]) == 0 {
				dynamic++
			}
		}
	}
	if dynamic > 0 {
		notes = append(notes, fmt.Sprintf("%s: %d 处动态注册无法静态解析（已在 inputExempt 登记）", mod, dynamic))
	}

	for _, s := range sc.sites {
		site := s.key()
		switch s.kind {
		case regLiteral:
			if s.hasInput {
				continue
			}
			if rec.exempt(mod, site) {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s: method %q（%s）经 HandleNative 注册但没有非空 Input Schema 字面量——"+
				"名册消费者与模型只能拿到空 Schema；请补 Input，或在 inputExempt 登记该注册点", mod, s.displayName(), s.where()))
		case regHelper:
			decls := sc.helpers[s.method]
			if len(decls) == 0 {
				if !rec.exempt(mod, site) {
					problems = append(problems, fmt.Sprintf("%s: %s 调用了扫描器解析不出的 helper %q 注册 method（本模块动态注册共 %d 处）——"+
						"必须在 inputExempt 登记该注册点，不能静默跳过", mod, s.where(), s.method, dynamic))
				}
				continue
			}
			missing := false
			for _, d := range decls {
				if !d.hasInput {
					missing = true
				}
			}
			if !missing || rec.exempt(mod, site) {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s: helper %q（%s）返回的 method %q 没有非空 Input Schema——"+
				"请补 Input，或在 inputExempt 登记该注册点", mod, s.method, s.where(), decls[0].name))
		case regHandle:
			decls := declsByName[s.method]
			if len(decls) == 0 {
				if rec.exempt(mod, site) {
					continue
				}
				problems = append(problems, fmt.Sprintf("%s: 注册了 method %q（%s）但模块里找不到任何 spv2.Method 声明——"+
					"名片里没有它，也没有 Input Schema；要么补声明，要么在 inputExempt 登记该注册点", mod, s.method, s.where()))
				continue
			}
			hasInput := false
			for _, d := range decls {
				if d.hasInput {
					hasInput = true
				}
			}
			if hasInput || rec.exempt(mod, site) {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s: method %q（%s）的声明没有非空 Input Schema——"+
				"请补 Input，或在 inputExempt 登记该注册点", mod, s.method, s.where()))
		case regDynamic:
			if !rec.exempt(mod, site) {
				problems = append(problems, fmt.Sprintf("%s: %s 有扫描器解析不出的动态 method 注册（%s，本模块动态注册共 %d 处）——"+
					"必须在 inputExempt 登记该注册点与理由，不能静默跳过", mod, s.where(), s.displayName(), dynamic))
			}
		}
	}
	return problems, notes
}

// exemptRecorder 记录哪些豁免条目在本次扫描中真的命中了；过期条目要报错（防止豁免表变成垃圾场）。
type exemptRecorder struct {
	used map[string]bool
}

func (r *exemptRecorder) exempt(mod, site string) bool {
	if _, ok := inputExempt[mod][site]; !ok {
		return false
	}
	r.used[mod+"|"+site] = true
	return true
}

// staleProblems 返回登记了但从未命中的豁免条目。
func (r *exemptRecorder) staleProblems(table map[string]map[string]string) []string {
	var problems []string
	for mod, sites := range table {
		for site, reason := range sites {
			if !r.used[mod+"|"+site] {
				problems = append(problems, fmt.Sprintf("inputExempt 登记了 %s 的 %q（%s），但扫描没有任何注册点命中——"+
					"过期豁免会掩盖新问题，请删掉", mod, site, reason))
			}
		}
	}
	sort.Strings(problems)
	return problems
}

// ---------- 扫描 ----------

type regKind int

const (
	regLiteral regKind = iota // HandleNative(spv2.Method{...}, ...)
	regHelper                 // HandleNative(helper(), ...)
	regHandle                 // Handle("name", ...)
	regDynamic                // 参数是变量 / 范围元素，静态解析不出
)

// regSite 是一个 method 注册点。
type regSite struct {
	file     string
	line     int
	fn       string
	kind     regKind
	method   string // literal 名 / helper 名 / Handle 的 method 名 / 动态表达式的简写
	hasInput bool   // 仅 regLiteral：字面量是否带非空 Input
}

func (s regSite) key() string { return s.file + ":" + s.fn }

func (s regSite) where() string { return fmt.Sprintf("%s:%d", s.file, s.line) }

func (s regSite) displayName() string {
	if s.method == "" {
		return "<未解析的名字>"
	}
	return s.method
}

// methodDecl 是源码里一个 spv2.Method 声明的摘要（规则只关心名字与 Input 有无）。
type methodDecl struct {
	name     string
	hasInput bool
}

// moduleScan 是一个模块的静态扫描结果。
type moduleScan struct {
	sites   []regSite               // 所有 method 注册点
	decls   []methodDecl            // 模块里所有 spv2.Method 声明（Handle 名字匹配）
	helpers map[string][]methodDecl // helper 函数体里的 method 声明（间接注册解析）
}

// goModules 列出仓库根下含 go.mod 的目录名。
func goModules(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, group := range []string{"src", "testing"} {
		entries, err := os.ReadDir(filepath.Join(root, group))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(root, group, e.Name(), "go.mod")); err == nil {
				out = append(out, group+"/"+e.Name())
			}
		}
	}
	sort.Strings(out)
	return out
}

// scanModule 解析模块下所有非测试 .go 文件，收集 method 声明与注册点。
func scanModule(t *testing.T, dir string) moduleScan {
	t.Helper()
	sc := moduleScan{helpers: map[string][]methodDecl{}}
	fset := token.NewFileSet()
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			// 不进去的目录：依赖、构建产物、前端资源。
			switch info.Name() {
			case "node_modules", "dist", ".venv", "vendor", ".git", "data":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		rel := filepath.Base(path)
		// 模块里所有 spv2.Method 声明（含 `[]spv2.Method{{...}}` 里省略类型的元素）。
		sc.decls = append(sc.decls, methodDeclsIn(file)...)
		// 函数体：helper 的 method 声明与注册点。
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			sc.helpers[fd.Name.Name] = append(sc.helpers[fd.Name.Name], methodDeclsIn(fd.Body)...)
			sc.sites = append(sc.sites, registrationSites(fd.Body, fd.Name.Name, rel, fset)...)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 %s 失败: %v", dir, err)
	}
	return sc
}

// registrationSites 找出函数体里的 method 注册点。
func registrationSites(n ast.Node, fn, file string, fset *token.FileSet) []regSite {
	var out []regSite
	ast.Inspect(n, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pos := fset.Position(call.Pos())
		site := regSite{file: file, line: pos.Line, fn: fn}
		switch sel.Sel.Name {
		case "HandleNative":
			switch arg := call.Args[0].(type) {
			case *ast.CompositeLit:
				d := methodDeclFrom(arg)
				site.kind = regLiteral
				site.method = d.name
				site.hasInput = d.hasInput
			case *ast.CallExpr:
				site.kind = regHelper
				site.method = calleeName(arg)
			default:
				site.kind = regDynamic
				site.method = expressionName(call.Args[0])
			}
		case "Handle":
			v, ok := stringLit(call.Args[0])
			if !ok {
				site.kind = regDynamic
				site.method = expressionName(call.Args[0])
				break
			}
			if strings.HasPrefix(v, "/") {
				return true // mux.Handle 的 HTTP 路由
			}
			site.kind = regHandle
			site.method = v
		default:
			return true
		}
		out = append(out, site)
		return true
	})
	return out
}

// methodDeclsIn 返回节点里所有 spv2.Method 声明的摘要。
func methodDeclsIn(n ast.Node) []methodDecl {
	var out []methodDecl
	ast.Inspect(n, func(node ast.Node) bool {
		lit, ok := node.(*ast.CompositeLit)
		if !ok {
			return true
		}
		switch {
		case isMethodType(lit.Type):
			out = append(out, methodDeclFrom(lit))
		case isMethodSlice(lit.Type):
			// `[]spv2.Method{{Name: ...}}`：元素省略了类型，只能从外层切片认。
			for _, elt := range lit.Elts {
				if inner, ok := elt.(*ast.CompositeLit); ok {
					out = append(out, methodDeclFrom(inner))
				}
			}
		}
		return true
	})
	return out
}

// methodDeclFrom 读一个 Method 复合字面量的名字与 Input。
func methodDeclFrom(lit *ast.CompositeLit) methodDecl {
	var d methodDecl
	for _, field := range lit.Elts {
		kv, ok := field.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "Name":
			if v, ok := stringLit(kv.Value); ok {
				d.name = v
			}
		case "Input":
			d.hasInput = hasNonEmptySchema(kv.Value)
		}
	}
	return d
}

// hasNonEmptySchema 判断 Input 的值是不是一份非空 Schema：空字面量 / nil 不算；
// 构造调用（如 objectSchema(...)）与变量视为已声明（形状由 schema 助手决定）。
//
// 已知的 fail-open 口子：变量本身是不是空的这里看不出来，登记在 TODO.md。
func hasNonEmptySchema(e ast.Expr) bool {
	if e == nil {
		return false
	}
	if id, ok := e.(*ast.Ident); ok && id.Name == "nil" {
		return false
	}
	if cl, ok := e.(*ast.CompositeLit); ok {
		return len(cl.Elts) > 0
	}
	return true
}

// calleeName 取 `f(...)` 的被调函数名；选择器返回空。
func calleeName(call *ast.CallExpr) string {
	if id, ok := call.Fun.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// expressionName 是动态注册点的可读简写（用于失败信息与豁免键）。
func expressionName(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return expressionName(v.X) + "." + v.Sel.Name
	default:
		return fmt.Sprintf("%T", e)
	}
}

// isMethodType 判断类型是不是 `Method` / `spv2.Method`。
func isMethodType(e ast.Expr) bool {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name == "Method"
	case *ast.SelectorExpr:
		return t.Sel.Name == "Method"
	}
	return false
}

// isMethodSlice 判断类型是不是 `[]Method` / `[]spv2.Method`。
func isMethodSlice(e ast.Expr) bool {
	arr, ok := e.(*ast.ArrayType)
	if !ok {
		return false
	}
	return isMethodType(arr.Elt)
}

// stringLit 取出字符串字面量的值。
func stringLit(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(bl.Value)
	if err != nil {
		return "", false
	}
	return v, true
}

// ---------- 第 3 条防退化硬约束：不得复活 memory / facade 服务或名片 ----------

// forbiddenCardNames 是已删除的两个门面名：memory 门面（会话 + 经验混在一个进程里）与
// facade（纯业务流量中转）。服务或名片再叫回这两个名字，等于把拆掉的单点接回来。
var forbiddenCardNames = []string{"memory", "facade"}

// TestNoFacadeOrMemoryService 守住第 3 条：src/ 下不得再有名为 memory / facade 的服务模块，
// 任何服务的名片也不得用这两个名字。
func TestNoFacadeOrMemoryService(t *testing.T) {
	root := repoRoot(t)
	for _, problem := range facadeOrMemoryDirProblems(t, filepath.Join(root, "src")) {
		t.Error(problem)
	}
	found := 0
	err := filepath.WalkDir(filepath.Join(root, "src"), func(path string, d os.DirEntry, err error) error {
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
		names, cards, perr := cardNamesInFile(path)
		if perr != nil {
			return perr
		}
		found += cards
		rel, _ := filepath.Rel(root, path)
		for _, n := range names {
			if isForbiddenCardName(n.name) {
				t.Errorf("%s:%d: 服务名片名 %q——memory / facade 是被拆掉的门面，不得作为服务名复活", filepath.ToSlash(rel), n.line, n.name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 src 名片失败: %v", err)
	}
	if found == 0 {
		t.Fatal("一张 spv2.Card 字面量都没扫到，门禁在空转（检查 cardNamesInFile）")
	}
}

// facadeOrMemoryDirProblems 返回 src/ 下非法的服务模块目录：
// src 的一级子目录（服务槽位）与任何带 go.mod 的模块目录都不许叫 memory / facade。
func facadeOrMemoryDirProblems(t *testing.T, srcDir string) []string {
	t.Helper()
	seen := map[string]bool{}
	var problems []string
	record := func(path string, isModule bool) {
		if seen[path] {
			return
		}
		seen[path] = true
		kind := "目录"
		if isModule {
			kind = "服务模块目录（带 go.mod）"
		}
		problems = append(problems, fmt.Sprintf("%s: %s 名为 %q——memory / facade 是被拆掉的门面，不得作为服务复活", filepath.ToSlash(path), kind, filepath.Base(path)))
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", srcDir, err)
	}
	for _, e := range entries {
		if e.IsDir() && isForbiddenCardName(e.Name()) {
			record(filepath.Join(srcDir, e.Name()), false)
		}
	}
	err = filepath.WalkDir(srcDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", "dist", ".venv", "vendor", ".git", "data":
				return filepath.SkipDir
			}
			if path != srcDir && isForbiddenCardName(d.Name()) {
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					record(path, true)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 %s 失败: %v", srcDir, err)
	}
	sort.Strings(problems)
	return problems
}

func isForbiddenCardName(name string) bool {
	for _, bad := range forbiddenCardNames {
		if name == bad {
			return true
		}
	}
	return false
}

// cardName 是源码里一张服务名片的名字（位置用于失败信息）。
type cardName struct {
	line int
	name string
}

// cardNamesInFile 解析一个 Go 文件，取出 `spv2.Card{Name: "..."}` 的字面量名字，
// 并返回扫到的 Card 字面量总数（用于「扫描器在看空气」的空转检查）。
func cardNamesInFile(path string) ([]cardName, int, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	return cardNamesInSource(path, src)
}

// cardNamesInSource 是 cardNamesInFile 的纯函数版本，供自检用合成源码直接调用。
func cardNamesInSource(filename string, src []byte) ([]cardName, int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, 0, err
	}
	var out []cardName
	cards := 0
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || !isCardType(lit.Type) {
			return true
		}
		cards++
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "Name" {
				continue
			}
			if v, ok := stringLit(kv.Value); ok {
				out = append(out, cardName{line: fset.Position(kv.Pos()).Line, name: v})
			}
		}
		return true
	})
	return out, cards, nil
}

// isCardType 判断类型是不是 `Card` / `spv2.Card`。
func isCardType(e ast.Expr) bool {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name == "Card"
	case *ast.SelectorExpr:
		return t.Sel.Name == "Card"
	}
	return false
}

// TestNoFacadeOrMemoryServiceRules 是上述门禁的自检：名片字面量与目录判定都要按预期红 / 绿。
func TestNoFacadeOrMemoryServiceRules(t *testing.T) {
	t.Run("名片叫 memory 要红", func(t *testing.T) {
		names, cards, err := cardNamesInSource("x.go", []byte(`package x
import "p/spv2"
var c = spv2.Card{Name: "memory"}
`))
		if err != nil {
			t.Fatal(err)
		}
		if cards != 1 {
			t.Fatalf("名片字面量计数不对：%d", cards)
		}
		if len(names) != 1 || !isForbiddenCardName(names[0].name) {
			t.Fatalf("没有抓住名片 memory：%v", names)
		}
	})

	t.Run("名片叫 session 不红", func(t *testing.T) {
		names, _, err := cardNamesInSource("x.go", []byte(`package x
var c = Card{Name: "session"}
`))
		if err != nil {
			t.Fatal(err)
		}
		if len(names) != 1 || isForbiddenCardName(names[0].name) {
			t.Fatalf("误报：%v", names)
		}
	})

	t.Run("method 名不参与名片判定", func(t *testing.T) {
		names, cards, err := cardNamesInSource("x.go", []byte(`package x
import "p/spv2"
var m = spv2.Method{Name: "facade"}
`))
		if err != nil {
			t.Fatal(err)
		}
		if cards != 0 || len(names) != 0 {
			t.Fatalf("method 字面量被当成名片：cards=%d names=%v", cards, names)
		}
	})

	t.Run("服务模块目录叫 memory 要红", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "memory")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module mem\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		problems := facadeOrMemoryDirProblems(t, root)
		if len(problems) != 1 || !strings.Contains(problems[0], "memory") {
			t.Fatalf("没有抓住 memory 服务模块目录：%v", problems)
		}
	})

	t.Run("业务子目录叫 memory 不算服务模块", func(t *testing.T) {
		root := t.TempDir()
		nested := filepath.Join(root, "experience", "memory")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "experience", "go.mod"), []byte("module exp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if problems := facadeOrMemoryDirProblems(t, root); len(problems) != 0 {
			t.Fatalf("业务子目录被误判成服务模块：%v", problems)
		}
	})
}

// ---------- 规则自检：用合成扫描结果证明门禁真的会红 ----------

// TestMethodsGateRules 是门禁自身的回归测试：每条规则的"该红"与"该绿"都钉死，
// 未来改扫描逻辑时不会悄悄把规则放松成永远绿。
func TestMethodsGateRules(t *testing.T) {
	t.Run("HandleNative 字面量缺 Input 要报错", func(t *testing.T) {
		sc := moduleScan{
			helpers: map[string][]methodDecl{},
			decls:   []methodDecl{{name: "noinput", hasInput: false}},
			sites: []regSite{{
				file: "x.go", line: 10, fn: "Register", kind: regLiteral, method: "noinput",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "Input Schema") {
			t.Fatalf("没有抓住缺 Input 的 method：%v", problems)
		}
	})

	t.Run("HandleNative 字面量有 Input 不报错", func(t *testing.T) {
		sc := moduleScan{
			helpers: map[string][]methodDecl{},
			sites: []regSite{{
				file: "x.go", line: 10, fn: "Register", kind: regLiteral, method: "ok", hasInput: true,
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 0 {
			t.Fatalf("误报：%v", problems)
		}
	})

	t.Run("helper 间接注册缺 Input 要报错", func(t *testing.T) {
		sc := moduleScan{
			helpers: map[string][]methodDecl{"m": {{name: "noinput", hasInput: false}}},
			sites: []regSite{{
				file: "x.go", line: 20, fn: "Register", kind: regHelper, method: "m",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "Input Schema") {
			t.Fatalf("没有抓住 helper 里的缺 Input：%v", problems)
		}
	})

	t.Run("helper 间接注册有 Input 不报错", func(t *testing.T) {
		sc := moduleScan{
			helpers: map[string][]methodDecl{"m": {{name: "ok", hasInput: true}}},
			sites: []regSite{{
				file: "x.go", line: 20, fn: "Register", kind: regHelper, method: "m",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 0 {
			t.Fatalf("误报：%v", problems)
		}
	})

	t.Run("动态注册未登记豁免要报错并计数", func(t *testing.T) {
		sc := moduleScan{
			helpers: map[string][]methodDecl{},
			sites: []regSite{{
				file: "x.go", line: 30, fn: "Register", kind: regDynamic, method: "method",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "动态 method 注册") || !strings.Contains(problems[0], "共 1 处") {
			t.Fatalf("没有抓住/计数未豁免的动态注册：%v", problems)
		}
	})

	t.Run("动态注册登记豁免后不报错且标记命中", func(t *testing.T) {
		withExempt(t, "testmod", "x.go:Register", "测试用动态注册")
		sc := moduleScan{
			helpers: map[string][]methodDecl{},
			sites: []regSite{{
				file: "x.go", line: 30, fn: "Register", kind: regDynamic, method: "method",
			}},
		}
		rec := &exemptRecorder{used: map[string]bool{}}
		problems, notes := checkRegisteredMethodSchemas("testmod", sc, rec)
		if len(problems) != 0 {
			t.Fatalf("已登记豁免的动态注册不应报错：%v", problems)
		}
		if !rec.used["testmod|x.go:Register"] {
			t.Fatal("豁免命中没有被记录")
		}
		if len(notes) != 1 || !strings.Contains(notes[0], "1 处动态注册") {
			t.Fatalf("动态注册处数没有说明：%v", notes)
		}
	})

	t.Run("Handle 名字找不到 Method 声明要报错", func(t *testing.T) {
		sc := moduleScan{
			helpers: map[string][]methodDecl{},
			sites: []regSite{{
				file: "x.go", line: 40, fn: "Register", kind: regHandle, method: "orphan",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "spv2.Method 声明") {
			t.Fatalf("没有抓住没有名片声明的 Handle 注册：%v", problems)
		}
	})

	t.Run("Handle 声明有 Input 不报错", func(t *testing.T) {
		sc := moduleScan{
			helpers: map[string][]methodDecl{},
			decls:   []methodDecl{{name: "declared", hasInput: true}},
			sites: []regSite{{
				file: "x.go", line: 40, fn: "Register", kind: regHandle, method: "declared",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 0 {
			t.Fatalf("误报：%v", problems)
		}
	})

	t.Run("Handle 声明缺 Input 要报错", func(t *testing.T) {
		sc := moduleScan{
			helpers: map[string][]methodDecl{},
			decls:   []methodDecl{{name: "declared", hasInput: false}},
			sites: []regSite{{
				file: "x.go", line: 40, fn: "Register", kind: regHandle, method: "declared",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "Input Schema") {
			t.Fatalf("没有抓住 Handle 声明里的缺 Input：%v", problems)
		}
	})

	t.Run("过期豁免要报错", func(t *testing.T) {
		rec := &exemptRecorder{used: map[string]bool{}}
		table := map[string]map[string]string{"testmod": {"x.go:Gone": "已失效"}}
		if problems := rec.staleProblems(table); len(problems) != 1 || !strings.Contains(problems[0], "已失效") {
			t.Fatalf("过期豁免没有被抓出来：%v", problems)
		}
	})
}

// withExempt 临时给 inputExempt 加一条，测试结束后恢复（避免污染同一进程里的其它用例）。
func withExempt(t *testing.T, mod, site, reason string) {
	t.Helper()
	old, hadMod := inputExempt[mod]
	oldSite, hadSite := old[site]
	if old == nil {
		old = map[string]string{}
		inputExempt[mod] = old
	}
	old[site] = reason
	t.Cleanup(func() {
		if oldSite == "" && !hadSite {
			delete(inputExempt[mod], site)
		} else {
			inputExempt[mod][site] = oldSite
		}
		if !hadMod && len(inputExempt[mod]) == 0 {
			delete(inputExempt, mod)
		}
	})
}
