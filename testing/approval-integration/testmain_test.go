package integration_test

// 本模块要起两个真二进制：严格模式的设置中心（-bootstrap 生成引导材料 + 主流程）
// 与 session 服务（reasoner 的硬依赖）。它们只在 TestMain 里各构建一次：
// 每条用例的夹具都要用，`-count=3` 时逐用例重编会把整包耗时翻几倍。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

var (
	centerBinaryPath  string
	sessionBinaryPath string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "approval-integration-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "创建二进制临时目录失败: %v\n", err)
		os.Exit(1)
	}
	if centerBinaryPath, err = buildBinary(dir, "settings-center", "github.com/NouSart/sump/settings-center"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	if sessionBinaryPath, err = buildBinary(dir, "session", "github.com/NouSart/sump/session/cmd/session"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// buildBinary 在仓库根用 go.work 构建一个服务二进制（不联网：依赖都在模块缓存里）。
func buildBinary(outDir, name, pkg string) (string, error) {
	root, err := filepath.Abs("../..")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(outDir, name)
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, pkg)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("构建 %s 失败: %v\n%s", name, err, out)
	}
	return bin, nil
}
