package tests

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// 文档不是散文：它得能被人点开。这三个用例守住三件最容易悄悄坏掉的事——
// 相对链接指向不存在的文件、服务清单和真实目录对不上、模块数量和各处写死的数字对不上。

func repoRootForDocs(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("定位本文件失败")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

var mdLinkPattern = regexp.MustCompile(`\[[^\]]*\]\(([^)\s]+)\)`)

// TestDocsLinksResolve 检查项目文档里的相对 Markdown 链接都指向存在的文件。
// 外链、纯锚点与非 .md 目标跳过（图片/脚本由各自的使用处保证）。
func TestDocsLinksResolve(t *testing.T) {
	root := repoRootForDocs(t)
	docs := collectDocs(t, root)
	if len(docs) == 0 {
		t.Fatal("没找到任何文档，检查 collectDocs")
	}
	for _, path := range docs {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", path, err)
		}
		rel, _ := filepath.Rel(root, path)
		for _, m := range mdLinkPattern.FindAllStringSubmatch(string(data), -1) {
			target := m[1]
			if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "mailto:") || strings.HasPrefix(target, "#") {
				continue
			}
			target = strings.SplitN(target, "#", 2)[0]
			if target == "" || !strings.HasSuffix(strings.ToLower(target), ".md") {
				continue
			}
			resolved := filepath.Join(filepath.Dir(path), filepath.FromSlash(target))
			if _, err := os.Stat(resolved); err != nil {
				t.Errorf("%s: 链接目标不存在: %s", filepath.ToSlash(rel), target)
			}
		}
	}
}

// TestDocsServiceListMatchesDirs 检查 protocol.md 的「服务名」基线与仓库真实目录一致：
// 少写一个 = 新人照着名单接不上；多写一个 = 名单里躺着不存在的服务。
func TestDocsServiceListMatchesDirs(t *testing.T) {
	root := repoRootForDocs(t)
	protocolDoc := filepath.Join(root, "docs", "concepts", "protocol.md")
	data, err := os.ReadFile(protocolDoc)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", protocolDoc, err)
	}

	documented := namesFromBaseline(t, string(data))
	actual := serviceDirs(t, root)

	if strings.Join(documented, ",") != strings.Join(actual, ",") {
		t.Fatalf("服务清单与目录不一致\n文档列出: %v\n仓库实际: %v", documented, actual)
	}
}

// moduleCountClaims 覆盖文档里写模块数量的两种中文语序：
// 「N 个模块」（数字在前，README）和「Go 模块 N 个」（数字在后，CONTRIBUTING）。
// 只写一种语序，另一种就是死代码——所以自证时要同时改两份文档。
var moduleCountClaims = []*regexp.Regexp{
	regexp.MustCompile(`([0-9]+)\s*个模块`),
	regexp.MustCompile(`模块\s*([0-9]+)\s*个`),
}

// TestDocsModuleCountMatchesGoWork 检查 README / CONTRIBUTING 里写明的模块数量与 go.work 一致。
// go.work 是「本仓库有几个模块」的唯一权威：文档里的数字一旦手打就会漂，
// 所以这里当场解析 go.work，不预先写死任何数量。
func TestDocsModuleCountMatchesGoWork(t *testing.T) {
	root := repoRootForDocs(t)
	fromGoWork := countGoWorkModules(t, filepath.Join(root, "go.work"))

	found := 0
	for _, name := range []string{"README.md", "CONTRIBUTING.md"} {
		path := filepath.Join(root, name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", name, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			seen := map[string]bool{} // 同一行只报一次，免得两种语序重复计数
			for _, re := range moduleCountClaims {
				for _, m := range re.FindAllStringSubmatch(line, -1) {
					if seen[m[0]] {
						continue
					}
					seen[m[0]] = true
					found++
					n, err := strconv.Atoi(m[1])
					if err != nil {
						t.Fatalf("%s:%d: 模块数量 %q 读不懂: %v", name, i+1, m[1], err)
					}
					if n != fromGoWork {
						t.Errorf("%s:%d: 文档写 %d 个模块，go.work 实际登记 %d 个\n%s",
							name, i+1, n, fromGoWork, strings.TrimSpace(line))
					}
				}
			}
		}
	}
	// 守卫不能被"删掉被守卫的对象"解除：两份文档都不写数量，这个用例就只是空转，
	// 而绿着的空转守卫比没有守卫更糟——它会让人以为数字有人管。
	// 判失败，与 go.work 侧 countGoWorkModules 的写法对称。
	if found == 0 {
		t.Fatalf("README / CONTRIBUTING 里都没出现模块数量，无可校对项（go.work 当场登记 %d 个）——把数量写回文档，别让这个守卫空转", fromGoWork)
	}
}

// countGoWorkModules 解析 go.work 的 use ( ... ) 块，返回登记的模块数。
// go.work 缺失或一条都没有时直接判失败——那种情况下本用例什么都证明不了。
func countGoWorkModules(t *testing.T, goWorkPath string) int {
	t.Helper()
	data, err := os.ReadFile(goWorkPath)
	if err != nil {
		t.Fatalf("读 go.work 失败: %v（模块数量没有权威来源，用例无法校验）", err)
	}
	count := 0
	inUse := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if !inUse {
			switch {
			case strings.HasPrefix(line, "use ("):
				inUse = true
			case len(strings.Fields(line)) == 2 && strings.HasPrefix(line, "use "):
				count++ // 单行写法 use ./src/foo
			}
			continue
		}
		if line == ")" {
			inUse = false
			continue
		}
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		count++
	}
	if count == 0 {
		t.Fatal("go.work 的 use 块里一个模块都没解析出来，用例无从校验（检查 go.work 或本用例的解析逻辑）")
	}
	return count
}

func namesFromBaseline(t *testing.T, doc string) []string {
	t.Helper()
	for _, line := range strings.Split(doc, "\n") {
		if !strings.HasPrefix(line, "| 服务名 |") {
			continue
		}
		var names []string
		for _, m := range regexp.MustCompile("`([a-z][a-z0-9-]*)`").FindAllStringSubmatch(line, -1) {
			names = append(names, m[1])
		}
		sort.Strings(names)
		return names
	}
	t.Fatal("protocol.md 里找不到「| 服务名 |」这一行（命名基线被删了？）")
	return nil
}

// serviceDirs 返回仓库里真正的服务目录：带 go.mod / pyproject.toml / package.json 的目录，
// 去掉库与测试模块（protocol、service、tests、approval-integration）。
func serviceDirs(t *testing.T, root string) []string {
	t.Helper()
	excluded := map[string]bool{
		"protocol": true, "service": true, "tests": true, "approval-integration": true,
		// spv2 是协议参考实现库（不是独立服务），不进入服务清单。
		"spv2": true,
		// evals 是评测与守卫异变用的工具模块（有自己的 go.mod，不是独立服务），
		// 不进入服务清单；它与 tests / approval-integration 一样目前住在 testing/ 下，
		// 这一条是防它哪天挪进 src/ 时混进清单。
		"evals": true,
		// l1check 是独立只读 L1 事后核查库与命令（离线工具，有自己的 go.mod，不是网络服务、不进名册），
		// 不进入服务清单。
		"l1check": true,
		// reportverify 是独立离线报告签名复核工具与命令（离线工具，有自己的 go.mod，不是网络服务、不进名册），
		// 不进入服务清单。
		"reportverify": true,
	}
	entries, err := os.ReadDir(filepath.Join(root, "src"))
	if err != nil {
		t.Fatalf("读仓库根失败: %v", err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() || excluded[e.Name()] {
			continue
		}
		dir := filepath.Join(root, "src", e.Name())
		for _, marker := range []string{"go.mod", "pyproject.toml", "package.json"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				names = append(names, e.Name())
				break
			}
		}
	}
	sort.Strings(names)
	return names
}

// ---------- 第 1 条防退化硬约束：独立性四条不得被文档改写稀释 ----------

// independenceHeading 是 protocol.md 里承载核心架构三原则的那一节。
const independenceHeading = "## 1. 独立性硬约束"

// independenceRequired 是四条约束各自的关键表述。只认一个词可以被同义改写绕过，
// 所以钉住「读者能据此判断合规」的整句；删改任意一句，门禁就红。
var independenceRequired = []struct{ rule, phrase string }{
	{"独立进程", "可单独启动 / 停止 / 重启"},
	{"独立存储", "直接访问其他服务的库表或文件"},
	{"独立存储·权威数据", "权威数据只有一份"},
	{"只经网络访问", "不经过任何中转"},
	{"不驻留链状态", "reasoner 是无状态单步处理器"},
}

// independenceForbiddenWords 是为临时妥协开脱的措辞：出现在这一节，说明有人在改设计迁就实现。
var independenceForbiddenWords = []string{"例外", "临时妥协", "过渡期"}

// sectionBody 取 Markdown 里某个二级标题到下一个二级标题之间的正文。
func sectionBody(doc, heading string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == heading {
			start = i
			break
		}
	}
	if start < 0 {
		return "", false
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "## ") {
			end = i
			break
		}
	}
	return strings.Join(lines[start+1:end], "\n"), true
}

// independenceProblems 返回这一节违反第 1 条的问题清单（空 = 合规）。
func independenceProblems(section string) []string {
	var problems []string
	for _, want := range independenceRequired {
		if !strings.Contains(section, want.phrase) {
			problems = append(problems, fmt.Sprintf("「%s」缺少关键表述 %q——把约束删成模糊说法等于为妥协开脱", want.rule, want.phrase))
		}
	}
	for _, word := range independenceForbiddenWords {
		if strings.Contains(section, word) {
			problems = append(problems, fmt.Sprintf("出现为临时妥协开脱的措辞 %q——代码与三原则冲突时必须提报或重构代码，不得改写设计文档", word))
		}
	}
	return problems
}

// TestDocsIndependenceConstraints 是第 1 条硬约束的文档门禁：独立性四条不许被改成
// 「暂可例外」这类说法。改设计迁就 Bug 的第一步总是先改这一节。
func TestDocsIndependenceConstraints(t *testing.T) {
	root := repoRootForDocs(t)
	path := filepath.Join(root, "docs", "concepts", "protocol.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	section, ok := sectionBody(string(data), independenceHeading)
	if !ok {
		t.Fatalf("docs/concepts/protocol.md 里找不到 %q 一节——独立性硬约束被整体删了？", independenceHeading)
	}
	for _, problem := range independenceProblems(section) {
		t.Errorf("docs/concepts/protocol.md %s: %s", independenceHeading, problem)
	}
}

// TestDocsConceptsRetiredNames 守住 docs/concepts 不复活退役术语：
// `recall` 已由 `context` 顶替、`user_message` 已由 `message` 顶替；文档先复活它们，
// 读者就会照着写回旧接口。范围只到 docs/concepts（历史归档允许保留旧词）。
func TestDocsConceptsRetiredNames(t *testing.T) {
	root := repoRootForDocs(t)
	dir := filepath.Join(root, "docs", "concepts")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", dir, err)
	}
	retired := []struct {
		name string
		re   *regexp.Regexp
	}{
		{"recall", regexp.MustCompile(`\brecall\b`)},
		{"user_message", regexp.MustCompile(`\buser_message\b`)},
	}
	checked := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("读 %s 失败: %v", e.Name(), err)
		}
		checked++
		for _, word := range retired {
			if word.re.Match(data) {
				t.Errorf("docs/concepts/%s 出现退役术语 %q——现行叫法见 protocol.md §9 命名基线", e.Name(), word.name)
			}
		}
	}
	if checked == 0 {
		t.Fatal("docs/concepts 下一篇 .md 都没读到，门禁在空转")
	}
}

// TestDocsIndependenceGateRules 是上面两条门禁的自检：合成的合规 / 违规文本都要按预期判定，
// 免得哪天把规则改成永远绿。
func TestDocsIndependenceGateRules(t *testing.T) {
	full := strings.Join([]string{
		"1. **独立进程**：可单独启动 / 停止 / 重启。",
		"2. **独立存储**：不得直接访问其他服务的库表或文件；权威数据只有一份。",
		"3. **只经网络访问**：按地址点对点直连，不经过任何中转。",
		"4. **不驻留链状态**：reasoner 是无状态单步处理器。",
	}, "\n")
	if problems := independenceProblems(full); len(problems) != 0 {
		t.Fatalf("合规文本被误判：%v", problems)
	}

	t.Run("缺一条关键表述要红", func(t *testing.T) {
		broken := strings.Replace(full, "按地址点对点直连，不经过任何中转。", "按地址访问。", 1)
		problems := independenceProblems(broken)
		if len(problems) != 1 || !strings.Contains(problems[0], "只经网络访问") {
			t.Fatalf("没有抓住被删掉的网络约束：%v", problems)
		}
	})

	t.Run("为妥协开脱的措辞要红", func(t *testing.T) {
		problems := independenceProblems(full + "\n过渡期允许 reasoner 暂存会话表。")
		if len(problems) != 1 || !strings.Contains(problems[0], "过渡期") {
			t.Fatalf("没有抓住开脱措辞：%v", problems)
		}
	})

	t.Run("缺整节要红", func(t *testing.T) {
		doc := "## 1. 独立性硬约束\n\n" + full + "\n\n## 2. 引导与生命周期\n"
		section, ok := sectionBody(doc, independenceHeading)
		if !ok || strings.Contains(section, "## 2.") {
			t.Fatalf("分节提取把下一节也吞进来了（ok=%v）：%q", ok, section)
		}
		if _, ok := sectionBody("## 2. 引导\n", independenceHeading); ok {
			t.Fatal("缺节时仍然返回 ok")
		}
	})
}

// collectDocs 收集需要检查链接的文档：根目录几篇、docs 下全部、每个服务目录的 README。
// 跳过依赖目录（node_modules / .venv / third_party）。
func collectDocs(t *testing.T, root string) []string {
	t.Helper()
	var docs []string
	add := func(path string) {
		if _, err := os.Stat(path); err == nil {
			docs = append(docs, path)
		}
	}
	for _, name := range []string{"README.md", "CONTRIBUTING.md", "TODO.md", "AGENTS.md"} {
		add(filepath.Join(root, name))
	}
	skip := map[string]bool{"node_modules": true, ".venv": true, "third_party": true, ".git": true}
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && skip[d.Name()] {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".md") {
			docs = append(docs, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 docs 失败: %v", err)
	}
	for _, name := range serviceDirs(t, root) {
		add(filepath.Join(root, "src", name, "README.md"))
	}
	sort.Strings(docs)
	return docs
}
