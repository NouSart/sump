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
// （门面 memory.exe 已整模块删除，脚本里那条启动行与对应断言一并删除。）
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
}

// startLineWith 返回 run-local.ps1 里唯一一条「Start-Process 且带 marker」的启动行。
// marker 用启动行独有的字面量（门户是入口脚本路径，embedding 是模块名）：同一个词在
// 构建 / 依赖安装行里也会出现，那不是接线。
func startLineWith(t *testing.T, script, marker string) string {
	t.Helper()
	var found []string
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, "Start-Process") && strings.Contains(l, marker) {
			found = append(found, l)
		}
	}
	if len(found) != 1 {
		t.Fatalf("run-local.ps1 里带 %s 的启动行应恰好 1 处，实际 %d 处", marker, len(found))
	}
	return found[0]
}

// TestRunLocalAuthParams 门户与 embedding 的启动行必须显式带上连接认证的三个参数。
// 两个服务的缺省口径已是 strict（off 只能显式指定，仅供本地调试），而密钥与注册令牌
// 必须各自指向自己的文件：少了任何一个，一键启动要么起不来（令牌读不到即失败），
// 要么拿别人的令牌注册——那等于把身份接错。
func TestRunLocalAuthParams(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "run-local.ps1"))
	if err != nil {
		t.Fatalf("读 run-local.ps1 失败: %v", err)
	}
	script := string(raw)

	// 引导清单必须包含两者：没有它们的注册令牌，上面的 -enroll 指过去也读不到。
	var bootstrapLine string
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, "$serviceNames = @(") {
			bootstrapLine = l
		}
	}
	if bootstrapLine == "" {
		t.Fatal("run-local.ps1 里找不到 $serviceNames 的引导清单")
	}
	for _, name := range []string{"frontend", "embedding"} {
		if !strings.Contains(bootstrapLine, "'"+name+"'") {
			t.Fatalf("引导清单里没有 %s（settings-center -bootstrap 就不会给它发注册令牌）：%s", name, strings.TrimSpace(bootstrapLine))
		}
	}

	for _, c := range []struct{ marker, name string }{
		{"'dist/server/index.js'", "frontend"},
		{"'sump_embedding'", "embedding"},
	} {
		line := startLineWith(t, script, c.marker)
		wants := []string{
			"'-key'", "keys\\" + c.name + ".key",
			"'-enroll'", "bootstrap\\" + c.name + ".token",
			"'-auth-mode', 'strict'",
		}
		for _, want := range wants {
			if !strings.Contains(line, want) {
				t.Errorf("%s 的启动行缺 %q：%s", c.name, want, strings.TrimSpace(line))
			}
		}
	}
}

// TestRunLocalPortalAdmission：引导时把门户登记进清单，门户启动行传主人令牌。
//
// 为什么盯这两处：门户标签是「可以替自己的主体签发能力令牌」的准入（设置中心注册时按引导
// 清单核对），不登记就一键启动的门户注册不上；门户登录门禁要主人令牌文件，缺参数时它会
// 落到缺省路径——脚本写死了 -data 的位置，缺省路径不一定对得上。
func TestRunLocalPortalAdmission(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "scripts", "run-local.ps1"))
	if err != nil {
		t.Fatalf("读 run-local.ps1 失败: %v", err)
	}
	script := string(raw)

	// 门户名字只有一份定义：引导行的 -portal 与它同源（不是又写死一遍 frontend,qq）。
	var portalLine string
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, "$portalNames = @(") {
			portalLine = l
		}
	}
	if portalLine == "" {
		t.Fatal("run-local.ps1 里找不到 $portalNames 的门户清单")
	}
	for _, name := range []string{"frontend", "qq"} {
		if !strings.Contains(portalLine, "'"+name+"'") {
			t.Fatalf("门户清单里没有 %s（引导时它就不会被登记为门户）：%s", name, strings.TrimSpace(portalLine))
		}
	}

	// 两条 -bootstrap 调用（首次 / 补齐缺失令牌）都要带 -portal。
	var bootstrapCalls []string
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, "-bootstrap -data") {
			bootstrapCalls = append(bootstrapCalls, l)
		}
	}
	if len(bootstrapCalls) != 2 {
		t.Fatalf("run-local.ps1 里 -bootstrap 调用应恰好 2 处，实际 %d 处", len(bootstrapCalls))
	}
	for _, l := range bootstrapCalls {
		if !strings.Contains(l, "-portal ($portalNames -join ',')") {
			t.Errorf("引导行没把门户登记进清单：%s", strings.TrimSpace(l))
		}
	}

	// 门户启动行：-owner-token 指向引导生成的主人令牌（路径取脚本里已有的变量）。
	frontendLine := startLineWith(t, script, "'dist/server/index.js'")
	for _, want := range []string{"'-owner-token'", "$ownerTokenFile"} {
		if !strings.Contains(frontendLine, want) {
			t.Errorf("门户的启动行缺 %q：%s", want, strings.TrimSpace(frontendLine))
		}
	}
}
