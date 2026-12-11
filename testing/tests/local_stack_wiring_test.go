package tests

// 本地栈的静态接线（R-029 ⑨ 之后的目标形态）：
// session 与 experience 已从 memory 拆成两个独立服务——各自的可执行文件、各自的进程，
// 各自向设置中心注册；控制与对账要按服务名找到执行服务，名字取自名册而不是静态对端。
//
// 这里只钉接线本身，不判断服务是否真的在线（那是 e2e 的事）：
//   - session.exe / experience.exe 是两条独立的启动行（不是同一个 exe 加 -role 演两个角色）；
//   - 两条都带 -center（内部服务自己注册设置中心）；
//   - 两条都不带 -peers、也不带 -role（旧设计的这两个开关都已废弃）。
//     留着 -peers 说明有人还在照旧设计接线；两条都不注册中心则会出现第二组设置真相。
//
// 门面那行（memory.exe）是临时保留项，断言按脚本现状写，见下面用例末尾的注释。
//
// 为什么盯脚本文本：接线就写在这里，没有别的可执行载体；断言的是"这一行带了什么"，
// 不改脚本行为，也不启动任何进程。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// startLine 返回 run-local.ps1 里唯一一条启动某个可执行文件的行。
// 只看 Start-Process 行：同一个文件名在 go build 行里也会出现一次，那是构建不是接线。
func startLine(t *testing.T, script, exe string) string {
	t.Helper()
	var found []string
	for _, l := range strings.Split(script, "\n") {
		if !strings.Contains(l, "Start-Process") || !strings.Contains(l, "'"+exe+"'") {
			continue
		}
		found = append(found, l)
	}
	if len(found) != 1 {
		t.Fatalf("run-local.ps1 里 %s 的启动行应恰好 1 处，实际 %d 处（多了一处就先决定该盯哪一处）", exe, len(found))
	}
	return found[0]
}

func TestRunLocalSessionOwnerPeers(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "run-local.ps1"))
	if err != nil {
		t.Fatalf("读 run-local.ps1 失败: %v", err)
	}
	script := string(raw)

	// -role 是旧设计的招牌（一个 exe 按角色演三个服务）。整个脚本里都不该再有它：
	// 出现一次就说明还有人照旧设计接线，而那种接线下 session / experience 不注册中心。
	if strings.Contains(script, "'-role'") {
		t.Fatalf("run-local.ps1 里仍有 '-role'：session / experience 已各自独立成可执行文件，那个开关随旧设计一起废弃")
	}

	for _, exe := range []string{"session.exe", "experience.exe"} {
		line := startLine(t, script, exe)
		if !strings.Contains(line, "'-center'") {
			t.Fatalf("%s 未带 -center：拆分后它自己向设置中心注册，同伴地址取自名册：%s", exe, strings.TrimSpace(line))
		}
		if strings.Contains(line, "'-peers'") {
			t.Fatalf("%s 不应带 -peers（静态对端是旧设计的接线，现在按名册解析）：%s", exe, strings.TrimSpace(line))
		}
	}

	// 门面（memory.exe）是临时保留项：脚本现状仍是起它，并让它用 -peers 指向两个新服务。
	//
	// 【门面将在清理阶段删除】删掉那行启动时，把这一整段断言一起删——
	// 不要改成"找不到门面也算通过"（那样的守卫会静默空转），也不要把 -peers 断言平移到
	// session / experience 上（它们已不接静态对端）。
	facade := startLine(t, script, "memory.exe")
	if !strings.Contains(facade, "'-center'") {
		t.Fatalf("门面那行按脚本现状应带 -center：%s", strings.TrimSpace(facade))
	}
	if !strings.Contains(facade, "'-peers'") {
		t.Fatalf("门面那行按脚本现状应带 -peers（指向 session / experience）：%s", strings.TrimSpace(facade))
	}
	for _, peer := range []string{"session=ws://", "experience=ws://"} {
		if !strings.Contains(facade, peer) {
			t.Fatalf("门面的静态对端缺 %s：%s", peer, strings.TrimSpace(facade))
		}
	}
}
