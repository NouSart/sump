// 命令 credcal：T9 逐防线变异校准（规格 §7.3 第 2 步）。
//
// 只在隔离副本里动手：把 -repo 的 src/、testing/、go.work、go.work.sum 复制到系统临时目录，
// 在副本里把某道防线改坏、只跑指定测试（-run），原工作树只读。对应样本必须变红（KILLED）；
// 测试仍通过（SURVIVED）、锚点找不到、变异后编译失败或没有测试真正运行（INVALID）都算失败。
// 防线尚未落地的变异 status 为 pending-B*，列出但不执行。
//
// 用法（在 testing/tests 下）：
//
//	go run ./cmd/credcal -list
//	go run ./cmd/credcal -repo <worktree> [-only id1,id2] [-out <dir>] [-keep] [-v]
//	go run ./cmd/credcal -selftest
package main

import (
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

//go:embed t9_mutations.json
var manifestFS embed.FS

type edit struct {
	File string `json:"file"`
	Old  string `json:"old"`
	New  string `json:"new"`
}

type mutation struct {
	ID        string   `json:"id"`
	Defense   string   `json:"defense"`
	Status    string   `json:"status"`
	Samples   []string `json:"samples"`
	Module    string   `json:"module"`
	TestRegex string   `json:"test_regex"`
	Edits     []edit   `json:"edits"`
	Note      string   `json:"note"`
}

type manifest struct {
	Schema    string     `json:"schema"`
	Mutations []mutation `json:"mutations"`
}

const (
	statusActive  = "active"
	statusKilled  = "killed"
	statusSurvive = "survived"
	statusInvalid = "invalid"
)

func loadManifest(data []byte) (manifest, error) {
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("解析变异清单: %w", err)
	}
	if m.Schema != "sump.credcal.v1" {
		return m, fmt.Errorf("未知清单 schema %q（期望 sump.credcal.v1）", m.Schema)
	}
	seen := map[string]bool{}
	for i, mu := range m.Mutations {
		if strings.TrimSpace(mu.ID) == "" || strings.TrimSpace(mu.Defense) == "" {
			return m, fmt.Errorf("第 %d 条变异缺 id 或 defense", i+1)
		}
		if seen[mu.ID] {
			return m, fmt.Errorf("变异 id 重复: %s", mu.ID)
		}
		seen[mu.ID] = true
		switch {
		case mu.Status == statusActive:
			if mu.Module == "" || mu.TestRegex == "" || len(mu.Edits) == 0 {
				return m, fmt.Errorf("active 变异 %s 必须有 module / test_regex / edits", mu.ID)
			}
		case strings.HasPrefix(mu.Status, "pending-"):
		default:
			return m, fmt.Errorf("变异 %s 的 status %q 不认识（只允许 active 或 pending-B*）", mu.ID, mu.Status)
		}
		for _, e := range mu.Edits {
			if e.File == "" || e.Old == "" {
				return m, fmt.Errorf("变异 %s 的 edits 需要 file 与非空 old", mu.ID)
			}
		}
	}
	return m, nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("credcal", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", "", "待校准工作树根（原树只读；默认从当前目录向上找 go.work）")
	manifestPath := fs.String("manifest", "", "外部变异清单 JSON（默认用内嵌 t9_mutations.json）")
	only := fs.String("only", "", "只执行/列出这些 id（逗号分隔）")
	outDir := fs.String("out", "", "把每条实跑变异的原始输出写到该目录 <id>.log")
	keep := fs.Bool("keep", false, "保留隔离副本目录（调试用）")
	verbose := fs.Bool("v", false, "同时打印实跑测试原始输出")
	list := fs.Bool("list", false, "列出清单（不执行）")
	selftest := fs.Bool("selftest", false, "用合成夹具自测隔离与 KILLED/SURVIVED 判定")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	data, err := manifestFS.ReadFile("t9_mutations.json")
	name := "内嵌 t9_mutations.json"
	if *manifestPath != "" {
		name = *manifestPath
		data, err = os.ReadFile(*manifestPath)
	}
	if err != nil {
		fmt.Fprintf(stderr, "读取变异清单失败: %v\n", err)
		return 2
	}
	man, err := loadManifest(data)
	if err != nil {
		fmt.Fprintf(stderr, "变异清单无效（%s）: %v\n", name, err)
		return 2
	}
	selected := func(mu mutation) bool {
		if *only == "" {
			return true
		}
		for _, id := range strings.Split(*only, ",") {
			if strings.TrimSpace(id) == mu.ID {
				return true
			}
		}
		return false
	}

	if *list {
		for _, mu := range man.Mutations {
			if !selected(mu) {
				continue
			}
			fmt.Fprintf(stdout, "%-40s %-12s 模块=%-14s 样本=%-18s 防线=%s\n", mu.ID, mu.Status, mu.Module, strings.Join(mu.Samples, ","), mu.Defense)
			if mu.Note != "" {
				fmt.Fprintf(stdout, "    %s\n", mu.Note)
			}
		}
		return 0
	}

	if *selftest {
		if err := runSelfTest(stdout); err != nil {
			fmt.Fprintf(stderr, "自测失败: %v\n", err)
			return 1
		}
		return 0
	}

	if *repo == "" {
		root, err := findRepoRoot()
		if err != nil {
			fmt.Fprintf(stderr, "找不到工作树根（用 -repo 指定）: %v\n", err)
			return 2
		}
		*repo = root
	}
	repoAbs, err := filepath.Abs(*repo)
	if err != nil {
		fmt.Fprintf(stderr, "解析 -repo 失败: %v\n", err)
		return 2
	}
	for _, need := range []string{"go.work", filepath.Join("src", "session"), filepath.Join("src", "service"), "testing"} {
		if _, err := os.Stat(filepath.Join(repoAbs, filepath.FromSlash(need))); err != nil {
			fmt.Fprintf(stderr, "-repo %s 不像 SUMP 工作树（缺 %s）: %v\n", repoAbs, need, err)
			return 2
		}
	}
	if *outDir != "" {
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			fmt.Fprintf(stderr, "创建 -out 目录失败: %v\n", err)
			return 2
		}
	}

	baseTmp, err := os.MkdirTemp("", "sump-credcal-")
	if err != nil {
		fmt.Fprintf(stderr, "创建校准临时根失败: %v\n", err)
		return 2
	}
	if *keep {
		fmt.Fprintf(stdout, "隔离临时根（-keep，不自动删除）: %s\n", baseTmp)
	} else {
		defer func() { _ = os.RemoveAll(baseTmp) }()
	}
	sharedCache := os.Getenv("GOCACHE")
	if sharedCache == "" {
		sharedCache = filepath.Join(baseTmp, "gocache")
	}

	counts := map[string]int{}
	var failed []string
	for _, mu := range man.Mutations {
		if !selected(mu) {
			continue
		}
		if mu.Status != statusActive {
			counts["pending"]++
			fmt.Fprintf(stdout, "[pending] %-40s %s｜%s｜样本 %s\n", mu.ID, mu.Status, mu.Defense, strings.Join(mu.Samples, ","))
			continue
		}
		outcome, output, detail := executeOne(repoAbs, baseTmp, sharedCache, mu)
		counts[outcome]++
		label := map[string]string{statusKilled: "killed", statusSurvive: "survived", statusInvalid: "invalid"}[outcome]
		fmt.Fprintf(stdout, "[%-8s] %-40s %s", label, mu.ID, mu.Defense)
		if detail != "" {
			fmt.Fprintf(stdout, "｜%s", detail)
		}
		fmt.Fprintln(stdout)
		if *outDir != "" && output != "" {
			logPath := filepath.Join(*outDir, mu.ID+".log")
			if err := os.WriteFile(logPath, []byte(output), 0o644); err != nil {
				fmt.Fprintf(stderr, "写变异日志 %s 失败: %v\n", logPath, err)
				outcome = statusInvalid
			}
		}
		if outcome != statusKilled {
			failed = append(failed, mu.ID+"("+label+")")
		}
		if *verbose && output != "" {
			fmt.Fprintln(stdout, indentOutput(output))
		}
	}
	active := counts[statusKilled] + counts[statusSurvive] + counts[statusInvalid]
	fmt.Fprintf(stdout, "\n变异校准汇总：active %d（killed %d / survived %d / invalid %d），pending %d\n",
		active, counts[statusKilled], counts[statusSurvive], counts[statusInvalid], counts["pending"])
	if active == 0 {
		fmt.Fprintln(stdout, "当前清单没有 active 变异（防线尚未落地，全部 pending）；本命令未执行任何实跑变异。")
	}
	if len(failed) > 0 {
		fmt.Fprintf(stdout, "未通过：%s\n", strings.Join(failed, ", "))
		return 1
	}
	return 0
}

func executeOne(repoAbs, baseTmp, sharedCache string, mu mutation) (outcome, output, detail string) {
	workDir, err := os.MkdirTemp(baseTmp, "m-")
	if err != nil {
		return statusInvalid, "", fmt.Sprintf("创建隔离副本目录失败: %v", err)
	}
	cp := filepath.Join(workDir, "tree")
	tmp := filepath.Join(workDir, "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return statusInvalid, "", fmt.Sprintf("创建副本临时目录失败: %v", err)
	}
	if err := makeIsolatedCopy(repoAbs, cp); err != nil {
		return statusInvalid, "", fmt.Sprintf("复制隔离副本失败: %v", err)
	}
	if err := applyEdits(cp, mu.Edits); err != nil {
		return statusInvalid, "", err.Error()
	}
	env := childEnv(cp, sharedCache, tmp)
	exit, out := goTest(filepath.Join(cp, filepath.FromSlash(mu.Module)), mu.TestRegex, env)
	status, why := classify(exit, out)
	return status, out, why
}

func classify(exit int, out string) (status, detail string) {
	if strings.Contains(out, "[build failed]") || strings.Contains(out, "[setup failed]") {
		return statusInvalid, "变异后编译或环境失败（不是被断言抓住）"
	}
	hasFail := strings.Contains(out, "--- FAIL:") || strings.Contains(out, "panic:")
	hasPass := strings.Contains(out, "--- PASS:")
	if exit != 0 && hasFail {
		return statusKilled, ""
	}
	if exit == 0 && hasPass {
		return statusSurvive, "变异后对应测试仍通过（断言没抓住这道防线）"
	}
	if exit == 0 && !hasPass {
		return statusInvalid, "没有测试真正运行（-run 选择器没命中？）"
	}
	return statusInvalid, fmt.Sprintf("无法归类（exit=%d）", exit)
}

func applyEdits(copyRoot string, edits []edit) error {
	for _, e := range edits {
		p := filepath.Join(copyRoot, filepath.FromSlash(e.File))
		b, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("读副本文件 %s 失败: %v", e.File, err)
		}
		src := string(b)
		old, nw := e.Old, e.New
		if strings.Contains(src, "\r\n") {
			old = strings.ReplaceAll(old, "\n", "\r\n")
			nw = strings.ReplaceAll(nw, "\n", "\r\n")
		}
		if !strings.Contains(src, old) {
			return fmt.Errorf("锚点不存在: %s（防线实现可能已改名/改写，更新清单里的 edits.old）", e.File)
		}
		mutated := strings.Replace(src, old, nw, 1)
		if mutated == src {
			return fmt.Errorf("变异未改变 %s（old 与 new 相同？）", e.File)
		}
		if err := os.WriteFile(p, []byte(mutated), 0o644); err != nil {
			return fmt.Errorf("写副本文件 %s 失败: %v", e.File, err)
		}
	}
	return nil
}

func goTest(dir, runRegex string, env []string) (int, string) {
	cmd := exec.Command("go", "test", "./", "-count=1", "-v", "-run", runRegex)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), string(out)
	}
	return -1, string(out) + "\n" + err.Error()
}

func childEnv(copyRoot, cacheDir, tmpDir string) []string {
	env := os.Environ()
	drop := map[string]bool{"GOWORK": true, "GOCACHE": true, "TEMP": true, "TMP": true, "TMPDIR": true, "GOFLAGS": true}
	out := make([]string, 0, len(env)+5)
	for _, kv := range env {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if !drop[strings.ToUpper(key)] {
			out = append(out, kv)
		}
	}
	out = append(out,
		"GOWORK="+filepath.Join(copyRoot, "go.work"),
		"GOCACHE="+cacheDir,
		"TEMP="+tmpDir,
		"TMP="+tmpDir,
		"TMPDIR="+tmpDir,
	)
	return out
}

func makeIsolatedCopy(repoAbs, dst string) error {
	for _, dir := range []string{"src", "testing"} {
		if err := copyDir(filepath.Join(repoAbs, dir), filepath.Join(dst, dir)); err != nil {
			return err
		}
	}
	for _, f := range []string{"go.work", "go.work.sum"} {
		if err := copyFile(filepath.Join(repoAbs, f), filepath.Join(dst, f)); err != nil {
			if f == "go.work.sum" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
	}
	return nil
}

func copyDir(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, e := range entries {
		s := filepath.Join(src, e.Name())
		d := filepath.Join(dst, e.Name())
		if e.IsDir() {
			if err := copyDir(s, d); err != nil {
				return err
			}
			continue
		}
		if !e.Type().IsRegular() {
			continue
		}
		if err := copyFile(s, d); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "src", "session")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("从当前目录向上没找到含 go.work 与 src/session 的工作树根")
		}
		dir = parent
	}
}

func indentOutput(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > 80 {
		lines = append(lines[:80], fmt.Sprintf("…（其余 %d 行省略）", len(lines)-80))
	}
	for i, l := range lines {
		lines[i] = "    | " + l
	}
	return strings.Join(lines, "\n")
}

func runSelfTest(stdout io.Writer) error {
	root, err := os.MkdirTemp("", "sump-credcal-selftest-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(root) }()
	modDir := filepath.Join(root, "fixture")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		return err
	}
	gomod := "module credcalfixture\n\ngo 1.21\n"
	guard := "package fixture\n\nfunc Admit(trusted bool) bool {\n\treturn trusted\n}\n"
	guardTest := "package fixture\n\nimport \"testing\"\n\nfunc TestAdmitRejectsUntrusted(t *testing.T) {\n\tif Admit(false) {\n\t\tt.Fatal(\"未认证输入被放行\")\n\t}\n}\n"
	for name, content := range map[string]string{"go.mod": gomod, "guard.go": guard, "guard_test.go": guardTest} {
		if err := os.WriteFile(filepath.Join(modDir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	if code, out := goTest(modDir, "TestAdmitRejectsUntrusted", append(os.Environ(), "GOWORK=off", "GOFLAGS=")); code != 0 {
		return fmt.Errorf("合成夹具原始版本应通过: exit=%d\n%s", code, out)
	}
	killedEdit := edit{File: "fixture/guard.go", Old: "return trusted", New: "return true"}
	if err := applyEdits(root, []edit{killedEdit}); err != nil {
		return err
	}
	exit, out := goTest(modDir, "TestAdmitRejectsUntrusted", append(os.Environ(), "GOWORK=off", "GOFLAGS="))
	st, why := classify(exit, out)
	if st != statusKilled {
		return fmt.Errorf("合成夹具的放行变异应判 KILLED，实际 %s（%s）\n%s", st, why, out)
	}
	afterKilled, err := os.ReadFile(filepath.Join(modDir, "guard.go"))
	if err != nil {
		return err
	}
	if string(afterKilled) == guard {
		return fmt.Errorf("合成夹具的变异没有落到文件上")
	}
	if err := os.WriteFile(filepath.Join(modDir, "guard.go"), []byte(guard), 0o644); err != nil {
		return err
	}
	survivedEdit := edit{File: "fixture/guard.go", Old: "return trusted", New: "return trusted || false"}
	if err := applyEdits(root, []edit{survivedEdit}); err != nil {
		return err
	}
	exit, out = goTest(modDir, "TestAdmitRejectsUntrusted", append(os.Environ(), "GOWORK=off", "GOFLAGS="))
	st, why = classify(exit, out)
	if st != statusSurvive {
		return fmt.Errorf("合成夹具的等价变异应判 SURVIVED，实际 %s（%s）\n%s", st, why, out)
	}
	exit, out = goTest(modDir, "TestNoSuchTest", append(os.Environ(), "GOWORK=off", "GOFLAGS="))
	if st, _ := classify(exit, out); st != statusInvalid {
		return fmt.Errorf("未命中选择器应判 INVALID，实际 %s", st)
	}
	fmt.Fprintf(stdout, "selftest ok：放行变异→KILLED，等价变异→SURVIVED，空选择器→INVALID；仅改临时夹具（%s %s）\n", runtime.GOOS, runtime.GOARCH)
	return nil
}
