package tests

// provides ↔ Handle 一致性门禁：协议里 `provides` 是**唯一的发现面**。
//
// 注册了动作却没在 provides 里声明，别人只能靠硬编码调用它——第三方按名册实现同一个服务时
// 永远不知道要实现那些动作（memory 的 7 个任务动作就这样藏了半年，reasoner 一直硬编码调）。
// 反过来声明了却没实现，是更直接的说谎。
//
// 用源码 AST 比对而不是起服务：15 个模块逐个起进程太慢，而这里要的就是"字面量对不对"。
// 允许的例外必须**具名**并写清理由——往表里加一条等于放宽协议真实性。
//
// 名册迁移（目标架构 §2.2）期间本文件同时守三条规则：
//
//	A. 只要模块源码里还有 `[]protocol.Provide{…}` 字面量，就按原规则做 provides ↔ Handle 双向比对；
//	B. 不论是否还有 provides，每个经 `Handle` / `HandleNative` 注册的 method 都必须带非空
//	   `Input` Schema（名册 methods[] 是迁移后的唯一名片来源；空 Schema 等于把"参数是什么"藏起来）。
//	   动态生成、源码里没有静态声明的注册必须登记到 inputExempt 并计数，不能静默跳过；
//	C. 已不再手写 provides 的模块（动作由已注册 method 派生）暂时容忍 handledButUndeclared
//	   白名单里的残留条目——清理白名单是后续专门的步骤 WP-1.2d（切换提交：删 provides、白名单归零）。
//
// 白名单不会放松规则 B：入站动作同样是 method，同样要有 Input Schema。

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

// handledButUndeclared 是允许"注册了但不进 provides"的动作：入站动作与内部调用。
// 它们不是给别的服务按名册调用的，声明出来反而会误导（名册是"我能提供什么"）。
//
// 过渡期状态（规则 C）：模块删掉手写 provides 后，这些条目不再用于抵扣任何错误，
// 但本文件**暂时保留、不报错**；由 WP-1.2d 切换提交统一清理。
var handledButUndeclared = map[string]map[string]string{
	// 别人调它（本服务是接收方），所以不进自己的 provides。
	"reasoner": {
		"report_result": "入站：工具/补报回灌",
	},
	"approval": {"report_result": "入站：裁决回执"},
	"memory": {
		"work_get":        "入站：work 账本由入口/reasoner 内部读，不进入名册",
		"lease_charge":    "入站：租约扣减由 reasoner 工具链内部调用，不进入名册",
		"lease_release":   "入站：租约归还由内部调用，不进入名册",
		"work_update":     "入站：work 状态推进由 reasoner 轮次边界内部调用，不进入名册",
		"work_sweep":      "运维：手动触发 sweep，不属于能力名册",
		"work_cancel":     "入站：取消 work 的内部 method",
		"work_renew":      "入站：续租的内部 method",
		"message_post":    "入站：A2A 队列写入（内部）",
		"message_claim":   "入站：A2A 队列领取（内部）",
		"message_ack":     "入站：A2A 队列确认（内部）",
		"message_nack":    "入站：A2A 队列失败重排（内部）",
		"context_base":    "入站：门面取会话侧上下文原材料（内部）",
		"inject":          "入站：门面取共享经验四节（内部）",
		"staged_pending":  "入站：experience 向 session 取整理池候选（内部）",
		"staged_mark":     "入站：experience 回写整理池状态（内部）",
		"staged_retry":    "入站：experience 重试整理池条目（内部）",
		"settings_schema": "入站：门面读取设置声明做聚合与冲突检查（内部）",
	},
	"mcp": {"cancel_import": "入站：外部取消导入", "report_result": "入站：导入进度补报"},
	// 服务骨架的 owner 控制面：memory 按名直接调用（call_status / call_control 的执行服务
	// 对端，R-029），不是名册里的能力，也不给模型当工具。实现挂在 src/service 骨架里，
	// 接线的服务自动具备，所以按模块登记在骨架这里。
	"service": {
		"owner_status":  "控制面：owner 侧对账（memory 的对端，非能力）",
		"owner_control": "控制面：owner 侧控制（memory 的对端，非能力）",
	},
	// reasoner 自己接收的入站动作（门户停手/继续）。
	"reasoner_self": {
		"user_hold": "入站：门户停手/继续",
	},
}

// ownDispatcher 是"不用 service 骨架、自己实现动作分发"的模块：它们的 provides 是真的，
// 只是不走 s.Handle。对这类模块改用弱一点的检查——声明过的动作名必须在源码里出现过，
// 这样"删了实现却忘了撤声明"仍然抓得到。
var ownDispatcher = map[string]string{
	"settings-center": "中心自己写 mux 分发（ping / roster / report 由它直接应答），不经 service 骨架",
	"evals":           "评测 harness 的假入口（冒充 boss 收 deliver），不是可部署服务",
}

// inputExempt 是规则 B 的显式豁免表：key 是模块名，value 是「注册点（文件基名:函数名）→ 理由」。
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
	// 评测 harness 的假入口（ownDispatcher），不是可部署服务。
	"evals": {
		"stack.go:startBoss": "评测 harness 的假入口，不是可部署服务",
	},
	// mcp 的 import method 按配置动态生成，源码里没有静态 Method 字面量。
	"mcp": {
		"native.go:registerNativeMethods": "按 import 配置动态生成的 method，无静态 Schema 字面量",
	},
	// 门面把内部服务名册里的 method 原样转挂：声明来自 session/experience 的已注册 method。
	"memory": {
		"facade.go:registerMethods": "门面原样转挂内部服务名册里的 method，声明不在门面源码里",
	},
	// 骨架把各服务已注册的 native method 转挂到 /spv2 服务端：声明由各服务的 HandleNative 负责，
	// 规则 B 在那些调用点检查。
	"service": {
		"spv2_bridge.go:buildSPv2": "骨架转挂已注册的 native method，声明由各服务 HandleNative 负责",
	},
}

// TestProvidesMatchHandle 比对每个模块的 provides 声明与 Handle 注册，并检查每个已注册
// method 都带 Input Schema（规则 B）。
func TestProvidesMatchHandle(t *testing.T) {
	root := repoRoot(t)
	mods := goModules(t, root)
	if len(mods) == 0 {
		t.Fatal("没找到任何 Go 模块")
	}

	rec := &exemptRecorder{used: map[string]bool{}}
	for _, mod := range mods {
		name := filepath.Base(mod) // 例外表按模块名登记，与所在分组无关
		// spv2 是协议参考实现库，不是可部署服务；它的 Handle 注册是 method 表，不是 provides。
		if name == "spv2" {
			continue
		}
		sc := scanModule(t, filepath.Join(root, mod))
		if len(sc.declared) == 0 && len(sc.handled) == 0 && len(sc.sites) == 0 {
			continue // 没有服务骨架的模块（如 protocol）
		}
		if reason, ok := ownDispatcher[name]; ok {
			// 自己实现分发的模块：provides 必须真的在源码里出现过（否则是过期名片）。
			for _, action := range sortedKeys(sc.declared) {
				if !sc.mentioned[action] {
					t.Errorf("%s: provides 声明了 %q，但源码里没有这个动作名的任何实现痕迹（%s）", mod, action, reason)
				}
			}
		} else {
			for _, problem := range ruleAProblems(name, sc) {
				t.Errorf("%s", problem)
			}
		}
		problems, notes := checkRegisteredMethodSchemas(name, sc, rec)
		for _, problem := range problems {
			t.Errorf("%s", problem)
		}
		for _, note := range notes {
			t.Log(note)
		}
		if reason := ruleCNote(name, sc); reason != "" {
			t.Log(reason)
		}
	}
	for _, problem := range rec.staleProblems(inputExempt) {
		t.Errorf("%s", problem)
	}
}

// ---------- 规则 A：provides ↔ Handle 双向比对（原规则，语义不变） ----------

// ruleAProblems 做 provides ↔ Handle 的双向比对。模块没有 provides 字面量时不做比对
// （规则 A 的触发条件就是"还存在手写 provides"；缺的那一半由规则 B 兜住）。
func ruleAProblems(mod string, sc moduleScan) []string {
	if len(sc.declared) == 0 {
		return nil
	}
	undeclaredOK := mergedUndeclaredOK(mod)
	var problems []string
	for _, action := range sortedKeys(sc.handled) {
		if _, ok := sc.declared[action]; ok {
			continue
		}
		if _, ok := undeclaredOK[action]; ok {
			continue // 例外成立：入站 / 内部
		}
		problems = append(problems, fmt.Sprintf("%s: 动作 %q 已 Handle 但 provides 里没有声明——协议面看不见它，"+
			"别人只能硬编码调用；要么补进 provides，要么在 handledButUndeclared 里写明它是入站动作", mod, action))
	}
	for _, action := range sortedKeys(sc.declared) {
		if !sc.handled[action] {
			problems = append(problems, fmt.Sprintf("%s: provides 声明了 %q 但没有 Handle 实现——名片在承诺一个做不到的动作", mod, action))
		}
	}
	return problems
}

// ruleCNote 说明规则 C 的过渡期状态：模块已不再手写 provides，但白名单里还留着条目。
// 这些条目当前不参与抵扣（也不报错），由 WP-1.2d 切换提交清理。
func ruleCNote(mod string, sc moduleScan) string {
	if len(sc.declared) > 0 {
		return ""
	}
	entries := mergedUndeclaredOK(mod)
	if len(entries) == 0 {
		return ""
	}
	names := make([]string, 0, len(entries))
	for k := range entries {
		names = append(names, k)
	}
	sort.Strings(names)
	return fmt.Sprintf("%s: 已不再手写 provides（动作由已注册 method 派生），handledButUndeclared 仍登记 %d 条（%s）——"+
		"过渡期容忍、暂不报错，由 WP-1.2d 切换提交清理", mod, len(names), strings.Join(names, ", "))
}

// mergedUndeclaredOK 返回某模块的白名单副本（含 `_self` 增量），不改写共享表。
func mergedUndeclaredOK(mod string) map[string]string {
	out := map[string]string{}
	for k, v := range handledButUndeclared[mod] {
		out[k] = v
	}
	for k, v := range handledButUndeclared[mod+"_self"] {
		out[k] = v
	}
	return out
}

// ---------- 规则 B：每个已注册 method 必须带非空 Input Schema ----------

// checkRegisteredMethodSchemas 对模块里每个注册点核对规则 B，返回问题清单与说明。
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

// methodDecl 是源码里一个 spv2.Method 声明的摘要（规则 B 只关心名字与 Input 有无）。
type methodDecl struct {
	name     string
	hasInput bool
}

// moduleScan 是一个模块的静态扫描结果。
type moduleScan struct {
	declared  map[string]bool         // []protocol.Provide 字面量里的 Action
	handled   map[string]bool         // Handle / HandleNative 注册的动作名
	mentioned map[string]bool         // 源码里出现过的所有字符串字面量（自派发模块的弱检查）
	sites     []regSite               // 所有 method 注册点（规则 B）
	decls     []methodDecl            // 模块里所有 spv2.Method 声明（规则 B 的 Handle 名字匹配）
	helpers   map[string][]methodDecl // helper 函数体里的 method 声明（规则 B 的间接注册解析）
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

// scanModule 解析模块下所有非测试 .go 文件，收集 provides 声明、Handle 注册、
// "源码里出现过的动作名字面量"，以及规则 B 需要的 method 声明与注册点。
func scanModule(t *testing.T, dir string) moduleScan {
	t.Helper()
	sc := moduleScan{
		declared:  map[string]bool{},
		handled:   map[string]bool{},
		mentioned: map[string]bool{},
		helpers:   map[string][]methodDecl{},
	}
	// 直接传 helper 返回值的注册（如 `s.HandleNative(contextMethod(), ...)`）：
	// 先记下 helper 名，扫完整个模块后从它的函数体里回填动作名（规则 A）与声明（规则 B）。
	pendingHelpers := map[string]bool{}
	helperMethods := map[string][]string{}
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
		// 规则 B：模块里所有 spv2.Method 声明（含 `[]spv2.Method{{...}}` 里省略类型的元素）。
		sc.decls = append(sc.decls, methodDeclsIn(file)...)
		// provides 列表：`[]protocol.Provide{{Action: "x", ...}, ...}` —— 元素是**省略类型**的
		// 复合字面量，所以要先认外层切片，再看它的元素。
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isProvideSlice(lit.Type) {
				return true
			}
			for _, elt := range lit.Elts {
				inner, ok := elt.(*ast.CompositeLit)
				if !ok {
					continue
				}
				for _, field := range inner.Elts {
					kv, ok := field.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, ok := kv.Key.(*ast.Ident)
					if !ok || key.Name != "Action" {
						continue
					}
					if v, ok := stringLit(kv.Value); ok {
						sc.declared[v] = true
					}
				}
			}
			return true
		})
		// s.Handle("x", ...) / s.HandleNative(spv2.Method{Name: "x"}, ...)：
		// 注册动作（HandleSetting / HandleReadOnly 不是动作）。
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			switch sel.Sel.Name {
			case "Handle":
				// 兼容 spv2.Server 的 mux 式注册（settings-center 等自派发模块）。
				if v, ok := stringLit(call.Args[0]); ok {
					// mux.Handle("/spv2", ...) 是 HTTP 路由，不是服务动作。
					if strings.HasPrefix(v, "/") {
						return true
					}
					sc.handled[v] = true
				}
			case "HandleNative":
				lit, ok := call.Args[0].(*ast.CompositeLit)
				if !ok {
					// 直接把 helper 返回值注册进来（如 facade 的 contextMethod()）：
					// 名字先记下，等整个模块扫完再从函数体回填。
					if name, ok := directCallName(call.Args[0]); ok {
						pendingHelpers[name] = true
					}
					return true
				}
				for _, field := range lit.Elts {
					kv, ok := field.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, ok := kv.Key.(*ast.Ident)
					if !ok || key.Name != "Name" {
						continue
					}
					if v, ok := stringLit(kv.Value); ok {
						sc.handled[v] = true
					}
				}
			}
			return true
		})
		// 所有字符串字面量：给自己写分发的模块（settings-center）用它做"声明是否还活着"的弱检查。
		ast.Inspect(file, func(n ast.Node) bool {
			if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING {
				if v, ok := stringLit(bl); ok {
					sc.mentioned[v] = true
				}
			}
			return true
		})
		// 函数体：helper 的 method 声明（规则 B）与注册点（规则 B）。
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			helperMethods[fd.Name.Name] = append(helperMethods[fd.Name.Name], methodNameLits(fd.Body)...)
			sc.helpers[fd.Name.Name] = append(sc.helpers[fd.Name.Name], methodDeclsIn(fd.Body)...)
			sc.sites = append(sc.sites, registrationSites(fd.Body, fd.Name.Name, rel, fset)...)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 %s 失败: %v", dir, err)
	}
	for name := range pendingHelpers {
		for _, action := range helperMethods[name] {
			sc.handled[action] = true
		}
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

// directCallName 取 `f(...)` 形式的被调函数名；选择器（如 pkg.F）与变量表达式不解析。
func directCallName(e ast.Expr) (string, bool) {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	id, ok := call.Fun.(*ast.Ident)
	if !ok {
		return "", false
	}
	return id.Name, true
}

// methodNameLits 返回节点里 `spv2.Method{Name: "x", ...}` 字面量的动作名。
func methodNameLits(n ast.Node) []string {
	var out []string
	ast.Inspect(n, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || !isMethodType(lit.Type) {
			return true
		}
		for _, field := range lit.Elts {
			kv, ok := field.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "Name" {
				continue
			}
			if v, ok := stringLit(kv.Value); ok {
				out = append(out, v)
			}
		}
		return true
	})
	return out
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

// isProvideSlice 判断类型是不是 `[]Provide` / `[]protocol.Provide`。
func isProvideSlice(e ast.Expr) bool {
	arr, ok := e.(*ast.ArrayType)
	if !ok {
		return false
	}
	return isTypeName(arr.Elt, "Provide")
}

// isTypeName 判断表达式是不是叫 name 的类型（兼容 protocol.Provide 与裸 Provide）。
func isTypeName(e ast.Expr, name string) bool {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name == name
	case *ast.SelectorExpr:
		return t.Sel.Name == name
	}
	return false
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

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------- 规则自检：用合成扫描结果证明门禁真的会红 ----------

// TestProvidesGateRules 是门禁自身的回归测试：每条规则的"该红"与"该绿"都钉死，
// 未来改扫描逻辑时不会悄悄把规则放松成永远绿。
func TestProvidesGateRules(t *testing.T) {
	t.Run("规则A：已 Handle 未声明且不在白名单要报错", func(t *testing.T) {
		problems := ruleAProblems("testmod", moduleScan{
			declared:  map[string]bool{"declared": true},
			handled:   map[string]bool{"declared": true, "hidden": true},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{},
		})
		if len(problems) != 1 || !strings.Contains(problems[0], `"hidden"`) {
			t.Fatalf("规则 A 没有抓住未声明的 Handle：%v", problems)
		}
	})

	t.Run("规则A：声明了但没有 Handle 要报错", func(t *testing.T) {
		problems := ruleAProblems("testmod", moduleScan{
			declared:  map[string]bool{"ghost": true},
			handled:   map[string]bool{},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{},
		})
		if len(problems) != 1 || !strings.Contains(problems[0], `"ghost"`) {
			t.Fatalf("规则 A 没有抓住空承诺：%v", problems)
		}
	})

	t.Run("规则B：HandleNative 字面量缺 Input 要报错", func(t *testing.T) {
		sc := moduleScan{
			declared:  map[string]bool{},
			handled:   map[string]bool{},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{},
			decls:     []methodDecl{{name: "noinput", hasInput: false}},
			sites: []regSite{{
				file: "x.go", line: 10, fn: "Register", kind: regLiteral, method: "noinput",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "Input Schema") {
			t.Fatalf("规则 B 没有抓住缺 Input 的 method：%v", problems)
		}
	})

	t.Run("规则B：HandleNative 字面量有 Input 不报错", func(t *testing.T) {
		sc := moduleScan{
			declared:  map[string]bool{},
			handled:   map[string]bool{},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{},
			sites: []regSite{{
				file: "x.go", line: 10, fn: "Register", kind: regLiteral, method: "ok", hasInput: true,
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 0 {
			t.Fatalf("规则 B 误报：%v", problems)
		}
	})

	t.Run("规则B：helper 间接注册缺 Input 要报错", func(t *testing.T) {
		sc := moduleScan{
			declared:  map[string]bool{},
			handled:   map[string]bool{},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{"m": {{name: "noinput", hasInput: false}}},
			sites: []regSite{{
				file: "x.go", line: 20, fn: "Register", kind: regHelper, method: "m",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "Input Schema") {
			t.Fatalf("规则 B 没有抓住 helper 里的缺 Input：%v", problems)
		}
	})

	t.Run("规则B：动态注册未登记豁免要报错并计数", func(t *testing.T) {
		sc := moduleScan{
			declared:  map[string]bool{},
			handled:   map[string]bool{},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{},
			sites: []regSite{{
				file: "x.go", line: 30, fn: "Register", kind: regDynamic, method: "method",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "动态 method 注册") || !strings.Contains(problems[0], "共 1 处") {
			t.Fatalf("规则 B 没有抓住/计数未豁免的动态注册：%v", problems)
		}
	})

	t.Run("规则B：动态注册登记豁免后不报错且标记命中", func(t *testing.T) {
		withExempt(t, "testmod", "x.go:Register", "测试用动态注册")
		sc := moduleScan{
			declared:  map[string]bool{},
			handled:   map[string]bool{},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{},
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

	t.Run("规则B：Handle 名字找不到 Method 声明要报错", func(t *testing.T) {
		sc := moduleScan{
			declared:  map[string]bool{},
			handled:   map[string]bool{},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{},
			sites: []regSite{{
				file: "x.go", line: 40, fn: "Register", kind: regHandle, method: "orphan",
			}},
		}
		problems, _ := checkRegisteredMethodSchemas("testmod", sc, &exemptRecorder{used: map[string]bool{}})
		if len(problems) != 1 || !strings.Contains(problems[0], "spv2.Method 声明") {
			t.Fatalf("规则 B 没有抓住没有名片声明的 Handle 注册：%v", problems)
		}
	})

	t.Run("规则C：没有 provides 的模块不再按规则A报错，并说明过渡期状态", func(t *testing.T) {
		withUndeclared(t, "testmod", map[string]string{"inbound": "入站：测试"})
		sc := moduleScan{
			declared:  map[string]bool{},
			handled:   map[string]bool{"inbound": true, "derived": true},
			mentioned: map[string]bool{},
			helpers:   map[string][]methodDecl{},
		}
		if problems := ruleAProblems("testmod", sc); len(problems) != 0 {
			t.Fatalf("已不再手写 provides 的模块不应按规则 A 报错：%v", problems)
		}
		note := ruleCNote("testmod", sc)
		if !strings.Contains(note, "WP-1.2d") || !strings.Contains(note, "inbound") {
			t.Fatalf("规则 C 过渡期说明缺失：%q", note)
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

// withUndeclared 临时给 handledButUndeclared 加一组条目，测试结束后恢复。
func withUndeclared(t *testing.T, mod string, entries map[string]string) {
	t.Helper()
	old, had := handledButUndeclared[mod]
	cp := map[string]string{}
	for k, v := range old {
		cp[k] = v
	}
	for k, v := range entries {
		cp[k] = v
	}
	handledButUndeclared[mod] = cp
	t.Cleanup(func() {
		if had {
			handledButUndeclared[mod] = old
		} else {
			delete(handledButUndeclared, mod)
		}
	})
}
