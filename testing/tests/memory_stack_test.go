package tests

// memory 域的三进程启动 helper：session（独立二进制）+ experience（独立二进制）+ facade。
// e2e 里所有"起 memory"的地方都走这里，避免再回到已退役的单进程形态。
//
// 起栈顺序：先起 settings-center → 再起 session 与 experience（等它们注册到名册）→
// 最后起门面（门面启动时要求两个对端已在线）。
// 门面目前需要静态对端：它先自检后注册，自检时名册里还没有自己。

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// startMemoryStack 起 memory 三进程并返回门面 URL。
func startMemoryStack(t *testing.T, centerURL string) string {
	t.Helper()
	dir := t.TempDir()
	u, _, _ := startMemoryStackAt(t, centerURL,
		filepath.Join(dir, "memory.db"), filepath.Join(dir, "experience.db"))
	return u
}

// startMemoryStackAt 与 startMemoryStack 相同，但由调用方指定两份库路径（用于检查库隔离）。
// 返回门面、session、experience 的 WS URL。
func startMemoryStackAt(t *testing.T, centerURL string, dbFile, sharedFile string) (facadeURL, sessionURL, experienceURL string) {
	t.Helper()
	u, _, _, _, _ := startMemoryStackProcs(t, centerURL, dbFile, sharedFile)
	return u, "", ""
}

// startMemoryStackProcs 同 startMemoryStackAt，但额外返回 session/experience 子进程句柄
// （供 facade_failure_test 等需要主动杀进程的用例使用）。
func startMemoryStackProcs(t *testing.T, centerURL string, dbFile, sharedFile string) (
	facadeURL, sessionURL, experienceURL string,
	sessCmd, expCmd *exec.Cmd,
) {
	t.Helper()
	sessBin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	expBin := buildService(t, "github.com/NouSart/sump/experience/cmd/experience")
	facadeBin := buildService(t, "github.com/NouSart/sump/memory")

	sessPort := freePort(t)
	expPort := freePort(t)
	memPort := freePort(t)
	sessionURL = spv2URL(sessPort)
	experienceURL = spv2URL(expPort)
	facadeURL = spv2URL(memPort)

	// 1. 起 session
	sessCmd = startProc(t, sessBin,
		"-name", "session",
		"-addr", fmt.Sprintf("127.0.0.1:%d", sessPort),
		"-center", centerURL,
		"-db", dbFile,
		"-history", "12",
	)
	waitWSReady(t, sessionURL, 60*time.Second)

	// 2. 起 experience
	expCmd = startProc(t, expBin,
		"-name", "experience",
		"-addr", fmt.Sprintf("127.0.0.1:%d", expPort),
		"-center", centerURL,
		"-db", dbFile,
		"-shared-db", sharedFile,
	)
	waitWSReady(t, experienceURL, 60*time.Second)

	// 3. 等 session 与 experience 都注册到名册
	obs := dialSPV2(t, centerURL)
	waitRosterHas(t, obs, "session", 30*time.Second)
	waitRosterHas(t, obs, "experience", 30*time.Second)
	obs.Close()

	// 4. 起门面。过渡期必须传静态对端：门面 Start 先做内部自检（经 Resolve 找 session /
	// experience）再启动服务端并注册到设置中心，自检时它自己还没进名册，名册是空的，
	// 所以查不到 session。门面本身将在后续清理阶段删除，届时这段静态对端一并删除。
	startProc(t, facadeBin,
		"-name", "memory",
		"-addr", fmt.Sprintf("127.0.0.1:%d", memPort),
		"-center", centerURL,
		"-peers", "session="+sessionURL+",experience="+experienceURL,
	)
	waitWSReady(t, facadeURL, 60*time.Second)

	return facadeURL, sessionURL, experienceURL, sessCmd, expCmd
}
