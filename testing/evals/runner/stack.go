// Package runner 负责把一次 harness 评测真正跑起来：
// 起子集服务（真进程 + 真 WS）→ 驱动一条任务 → 采集事实 → 判定终态。
package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// BuildBinaries 把需要的服务编译到 outDir，返回 服务名 → 二进制路径。
// 一次 run 只编译一次，多个 trial 复用——否则每个 trial 都要等一遍 go build。
func BuildBinaries(repoRoot string, outDir string, names []string) (map[string]string, error) {
	return BuildBinariesCached(repoRoot, outDir, names, false)
}

// servicePackages 是「服务名 → main 包所在目录」的例外表：服务名（名册/二进制名）
// 与包目录不必同名。session / experience 拆成独立模块后，main 在 <模块>/cmd/<名字>，
// 不登记就会去找不存在的 src/<名字> 包（评测报错「缺少二进制: session」的另一半原因）。
// 未登记的名字沿用旧约定：包路径 = 服务名（src/settings-center 等）。
var servicePackages = map[string]string{
	"session":    "session/cmd/session",
	"experience": "experience/cmd/experience",
}

func servicePackage(name string) string {
	if pkg, ok := servicePackages[name]; ok {
		return pkg
	}
	return name
}

// BuildBinariesCached 与 BuildBinaries 相同，但当二进制比源码新时跳过编译。
//
// 为什么要缓存：这台机器同时开着一堆进程，反复 go build 五个服务会把换页文件顶满
// （真实报错：`The paging file is too small for this operation to complete`）。
// 判据用**源码内容指纹**而不是时间戳：git checkout / 分支切换会改时间戳却不改内容，
// 只看时间会白编；只看内容才不会拿旧二进制去测新代码。
func BuildBinariesCached(repoRoot string, outDir string, names []string, force bool) (map[string]string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(names))
	for _, name := range names {
		bin := filepath.Join(outDir, binaryName(name))
		stamp := bin + ".srcstamp"

		srcHash, err := sourceFingerprint(repoRoot, name)
		if err != nil {
			return nil, err
		}
		// 多个评测测试进程会并行跑（同一个 data/evals/bin）：必须把「查缓存 → 编译 →
		// 写 stamp」整段串行化。否则两个 go build 同时写同一个 exe，Windows 上会互相
		// 抢文件；抢到半截二进制的那个 test 会以一个看不出根因的 2 秒失败收场。
		if err := withBuildLock(outDir, name, func() error {
			if !force {
				if prev, err := os.ReadFile(stamp); err == nil && string(prev) == srcHash {
					if _, err := os.Stat(bin); err == nil {
						out[name] = bin
						return nil
					}
				}
			}
			pkg := "github.com/NouSart/sump/" + servicePackage(name)
			tmp := fmt.Sprintf("%s.tmp-%d", bin, os.Getpid())
			cmd := exec.Command("go", "build", "-o", tmp, pkg)
			cmd.Dir = repoRoot
			b, err := cmd.CombinedOutput()
			if err != nil {
				_ = os.Remove(tmp)
				return fmt.Errorf("构建 %s 失败: %w\n%s", name, err, b)
			}
			_ = os.Remove(bin) // Windows 上 rename 不覆盖已有文件
			if err := os.Rename(tmp, bin); err != nil {
				_ = os.Remove(tmp)
				return err
			}
			// stamp 最后写，且原子替换：别让另一个进程读到「新二进制 + 旧 stamp」。
			tmpStamp := stamp + fmt.Sprintf(".tmp-%d", os.Getpid())
			if err := os.WriteFile(tmpStamp, []byte(srcHash), 0o644); err != nil {
				return err
			}
			if err := os.Rename(tmpStamp, stamp); err != nil {
				_ = os.Remove(tmpStamp)
				return err
			}
			out[name] = bin
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// withBuildLock 用「独占创建锁文件」做跨进程互斥。锁文件带 pid；超过 5 分钟视为
// 崩溃遗留并回收（不静默跳过：等待超时会报错）。
func withBuildLock(outDir, name string, fn func() error) error {
	lock := filepath.Join(outDir, "."+name+".lock")
	deadline := time.Now().Add(2 * time.Minute)
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			defer os.Remove(lock)
			return fn()
		}
		if !os.IsExist(err) {
			return fmt.Errorf("创建编译锁 %s: %w", lock, err)
		}
		if info, statErr := os.Stat(lock); statErr == nil && time.Since(info.ModTime()) > 5*time.Minute {
			_ = os.Remove(lock)
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待编译锁 %s 超时", lock)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// sourceFingerprint 把"这个服务可能依赖到的 Go 源码"折成一个哈希：
// 服务目录 + protocol + spv2 + service 四个目录下的全部 .go 文件（内容 + 相对路径）。
// 源码在 src/ 下；兼容直接在根目录放包的临时树（测试用）。
func sourceFingerprint(repoRoot, name string) (string, error) {
	var dirs []string
	for _, dir := range []string{name, "protocol", "spv2", "service"} {
		p := filepath.Join(repoRoot, "src", dir)
		if _, err := os.Stat(p); err != nil {
			p = filepath.Join(repoRoot, dir)
		}
		dirs = append(dirs, p)
	}
	h := sha256.New()
	for _, dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		var files []string
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if strings.HasSuffix(p, ".go") || filepath.Base(p) == "go.mod" {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		sort.Strings(files)
		for _, f := range files {
			rel, _ := filepath.Rel(repoRoot, f)
			b, err := os.ReadFile(f)
			if err != nil {
				return "", err
			}
			h.Write([]byte(rel))
			h.Write([]byte{0})
			h.Write(b)
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

func binaryName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// 端口分配：探测后立刻关闭，操作系统可能把同一端口再发一次；
// 进程内记住已发出的端口，避免两个服务抢一个（tests/ 里被这个坑咬过一次）。
var (
	portMu    sync.Mutex
	portTaken = map[int]bool{}
)

// FreePort 返回一个本次 run 未用过的空闲端口。
func FreePort() (int, error) {
	for attempt := 0; attempt < 200; attempt++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		if claimPort(port) {
			return port, nil
		}
	}
	return 0, fmt.Errorf("连续 200 次都拿到已发过的端口")
}

// claimPort 抢占一个端口号；已在本次 run 发过就返回 false。
// 单独拆出来是为了能被确定性地测到：操作系统很少连续两次给同一个端口，
// 所以"重复发放"这种错误在 FreePort 的循环里几乎撞不出来。
func claimPort(port int) bool {
	portMu.Lock()
	defer portMu.Unlock()
	if portTaken[port] {
		return false
	}
	portTaken[port] = true
	return true
}

// proc 是一个被托管的服务进程。
type proc struct {
	name string
	cmd  *exec.Cmd
	done chan struct{}
	log  string
}

// Stack 是一套跑起来的服务栈（一次 trial 一个）。
type Stack struct {
	dir     string
	workDir string
	policy  string
	logf    func(string, ...any)
	procs   []*proc
	clients []*spv2.Client

	CenterURL   string
	MemoryURL   string
	ReasonerURL string
	Boss        *bossServer

	bin map[string]string
}

// StackOptions 控制起哪些服务。
type StackOptions struct {
	// Dir 是本次 trial 的临时工作目录（含数据库与日志）。
	Dir string
	// Bin 是 BuildBinaries 的产物。
	Bin map[string]string
	// LLMBase 指向假 OpenAI 服务。
	LLMBase string
	// ExtraServices 是除 settings-center / memory / reasoner 之外要起的服务名（如 shell、approval）。
	ExtraServices []string
	// WorkDir 是 shell/files 的根目录；为空时用 Dir/work。
	WorkDir string
	// PolicyPath 是 approval 的策略文件（评测要固定审批策略，否则结果不可比）。
	PolicyPath string
	// SkipMemory 故意不启动记忆服务：这是最真实的一种故障（依赖缺席），不该只靠 stub 模拟。
	SkipMemory bool
	// Settings 是启动后要下发到设置中心的键值（用于消融）。
	Settings map[string]string
	Logf     func(string, ...any)
}

// StartStack 起 settings-center + memory + reasoner（+ extras），并注册一个 boss 替身。
//
// 端口是跨进程共享资源：FreePort 探测与实际绑定之间有窗口，并行跑多个评测包时
// 可能被别的测试进程抢走（2026-11-14 全量跑出过一次 TestStackRoundTrip 偶发失败）。
// 失败后换一组端口重试，失败原因保留在返回值里，不静默降级。
func StartStack(opts StackOptions) (*Stack, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		s, err := startStackOnce(opts)
		if err == nil {
			return s, nil
		}
		lastErr = err
		if opts.Logf != nil {
			opts.Logf("起栈第 %d 次失败，换端口重试: %v", attempt, err)
		}
	}
	return nil, fmt.Errorf("起栈连续 3 次失败（最后一次: %w）", lastErr)
}

func startStackOnce(opts StackOptions) (*Stack, error) {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		return nil, err
	}
	s := &Stack{dir: opts.Dir, logf: opts.Logf, bin: opts.Bin, policy: opts.PolicyPath}
	s.workDir = opts.WorkDir
	if s.workDir == "" {
		s.workDir = filepath.Join(opts.Dir, "work")
	}
	if err := os.MkdirAll(s.workDir, 0o755); err != nil {
		return nil, err
	}

	centerPort, err := FreePort()
	if err != nil {
		return nil, err
	}
	s.CenterURL = fmt.Sprintf("ws://127.0.0.1:%d/spv2", centerPort)
	if _, err := s.start("settings-center", "-addr", fmt.Sprintf("127.0.0.1:%d", centerPort), "-settings", ""); err != nil {
		return nil, err
	}
	if err := waitWS(s.CenterURL, 30*time.Second); err != nil {
		s.Close()
		return nil, fmt.Errorf("settings-center 未就绪: %w", err)
	}

	memPort, err := FreePort()
	if err != nil {
		s.Close()
		return nil, err
	}
	if opts.SkipMemory {
		// 故意的"依赖缺席"：不起 memory，reasoner 会在入口就停住。
		s.logf("按配置不启动 memory（依赖缺席故障）")
	} else {
		sessPort, err := FreePort()
		if err != nil {
			s.Close()
			return nil, err
		}
		expPort, err := FreePort()
		if err != nil {
			s.Close()
			return nil, err
		}
		dbFile := filepath.Join(s.dir, "memory.db")
		sharedFile := filepath.Join(s.dir, "experience.db")
		sessURL := fmt.Sprintf("ws://127.0.0.1:%d/spv2", sessPort)
		expURL := fmt.Sprintf("ws://127.0.0.1:%d/spv2", expPort)

		// 起 session（独立二进制）
		if _, err := s.start("session",
			"-name", "session",
			"-addr", fmt.Sprintf("127.0.0.1:%d", sessPort),
			"-center", s.CenterURL,
			"-db", dbFile,
			"-history", "12",
		); err != nil {
			s.Close()
			return nil, fmt.Errorf("session 启动失败: %w", err)
		}
		if err := waitWS(sessURL, 30*time.Second); err != nil {
			s.Close()
			return nil, fmt.Errorf("session 未就绪: %w", err)
		}

		// 起 experience（独立二进制）
		if _, err := s.start("experience",
			"-name", "experience",
			"-addr", fmt.Sprintf("127.0.0.1:%d", expPort),
			"-center", s.CenterURL,
			"-db", dbFile,
			"-shared-db", sharedFile,
		); err != nil {
			s.Close()
			return nil, fmt.Errorf("experience 启动失败: %w", err)
		}
		if err := waitWS(expURL, 30*time.Second); err != nil {
			s.Close()
			return nil, fmt.Errorf("experience 未就绪: %w", err)
		}

		// 等 session 与 experience 注册到名册后起门面
		obs, err := spv2.Dial(context.Background(), s.CenterURL)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("连设置中心失败: %w", err)
		}
		if err := waitRoster(obs, "session", 30*time.Second); err != nil {
			obs.Close()
			s.Close()
			return nil, fmt.Errorf("session 未注册到名册: %w", err)
		}
		if err := waitRoster(obs, "experience", 30*time.Second); err != nil {
			obs.Close()
			s.Close()
			return nil, fmt.Errorf("experience 未注册到名册: %w", err)
		}
		obs.Close()

		s.MemoryURL = fmt.Sprintf("ws://127.0.0.1:%d/spv2", memPort)
		// 过渡期必须传静态对端：门面 Start 先做内部自检（经 Resolve 找 session /
		// experience）再启动服务端并注册到设置中心，自检时它自己还没进名册，名册是空的，
		// 所以查不到 session。门面本身将在后续清理阶段删除，届时这段静态对端一并删除。
		if _, err := s.start("memory",
			"-name", "memory",
			"-addr", fmt.Sprintf("127.0.0.1:%d", memPort),
			"-center", s.CenterURL,
			"-peers", "session="+sessURL+",experience="+expURL,
		); err != nil {
			s.Close()
			return nil, fmt.Errorf("memory 门面启动失败: %w", err)
		}
		if err := waitWS(s.MemoryURL, 30*time.Second); err != nil {
			s.Close()
			return nil, fmt.Errorf("memory 门面未就绪: %w", err)
		}
	}

	boss, err := startBoss()
	if err != nil {
		s.Close()
		return nil, err
	}
	s.Boss = boss
	if err := registerBoss(s.CenterURL, boss.URL()); err != nil {
		s.Close()
		return nil, err
	}

	rsPort, err := FreePort()
	if err != nil {
		s.Close()
		return nil, err
	}
	s.ReasonerURL = fmt.Sprintf("ws://127.0.0.1:%d/spv2", rsPort)
	if _, err := s.start("reasoner",
		"-addr", fmt.Sprintf("127.0.0.1:%d", rsPort),
		"-center", s.CenterURL,
		"-llm-base", opts.LLMBase,
		"-llm-key", "eval-key",
		"-llm-model", "frozen-model",
		"-reflect=false",
	); err != nil {
		s.Close()
		return nil, err
	}
	if err := waitWS(s.ReasonerURL, 30*time.Second); err != nil {
		s.Close()
		return nil, fmt.Errorf("reasoner 未就绪: %w", err)
	}

	// 附加服务：起来后统一等它们进名册（否则下发设置会被拒）。
	for _, name := range opts.ExtraServices {
		if err := s.startExtra(name); err != nil {
			s.Close()
			return nil, err
		}
	}

	obs, err := spv2.Dial(context.Background(), s.CenterURL)
	if err != nil {
		s.Close()
		return nil, err
	}
	s.clients = append(s.clients, obs)
	if err := waitRoster(obs, "reasoner", 30*time.Second); err != nil {
		s.Close()
		return nil, err
	}
	// 附加服务是异步注册的：必须等它们进名册再下发设置，
	// 否则 set_setting 会以"未注册的服务"被拒（这一步曾经时绿时红）。
	for _, name := range opts.ExtraServices {
		if err := waitRoster(obs, name, 30*time.Second); err != nil {
			s.Close()
			return nil, err
		}
	}
	if !opts.SkipMemory {
		if err := waitRoster(obs, "memory", 10*time.Second); err != nil {
			s.Close()
			return nil, err
		}
	}

	if len(opts.Settings) > 0 {
		if err := s.applySettings(opts.Settings); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

// startExtra 起一个附加服务（只覆盖当前用得到的几个）。
func (s *Stack) startExtra(name string) error {
	addr, err := FreePort()
	if err != nil {
		return err
	}
	host := fmt.Sprintf("127.0.0.1:%d", addr)
	args := []string{"-addr", host, "-center", s.CenterURL}
	switch name {
	case "shell":
		args = append(args, "-root", s.workDir, "-shell", defaultShell(), "-approval", "approval")
	case "approval":
		// approval 用子命令 serve；第二层关闭（评测里没有人裁决）。
		args := []string{"serve", "-addr", host, "-center", s.CenterURL, "-portal", ""}
		if s.policy != "" {
			args = append(args, "-policy", s.policy)
		}
		_, err := s.startWithArgs("approval", args)
		return err
	case "files":
		args = append(args, "-db", filepath.Join(s.dir, "files.db"), "-root", filepath.Join(s.dir, "files"))
		_ = os.MkdirAll(filepath.Join(s.dir, "files"), 0o755)
	}
	_, err = s.startWithArgs(name, args)
	return err
}

// defaultShell 固定解释器：跨机对比时不能让它自动探测（bash/pwsh/cmd 行为不同）。
// Windows 上用 powershell（系统自带，必然存在）；pwsh 是可选安装，不能当默认。
func defaultShell() string {
	if runtime.GOOS == "windows" {
		return "powershell"
	}
	return "bash"
}

func (s *Stack) start(name string, args ...string) (*proc, error) {
	return s.startWithArgs(name, args)
}

func (s *Stack) startWithArgs(name string, args []string) (*proc, error) {
	bin, ok := s.bin[name]
	if !ok {
		return nil, fmt.Errorf("缺少二进制 %s（构建列表里没有）", name)
	}
	logPath := filepath.Join(s.dir, name+".log")
	f, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	// 子进程的工作目录固定在本次 trial 的临时目录：服务若用了相对默认路径（比如记忆的
	// 共享库 data/experience.db），产物会落在这块可丢弃的地方，而不是仓库模块目录里。
	cmd.Dir = s.dir
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("启动 %s 失败: %w", name, err)
	}
	p := &proc{name: name, cmd: cmd, done: make(chan struct{}), log: logPath}
	s.procs = append(s.procs, p)
	go func() {
		_ = cmd.Wait()
		_ = f.Close()
		close(p.done)
	}()
	s.logf("起 %s pid=%d", name, cmd.Process.Pid)
	return p, nil
}

// splitSettingKey 把 "<服务名>.<设置项>" 拆开。
//
// 必须带服务名：设置项归服务所有（例如 reasoner.tool.notify_mode），
// 少了服务名就不知道该推给谁——曾经把 tool.notify_mode 当成服务名下发，被中心拒了。
func splitSettingKey(k string) (service, key string, err error) {
	dot := strings.Index(k, ".")
	if dot <= 0 || dot == len(k)-1 {
		return "", "", fmt.Errorf("设置键 %q 不符合 <服务名>.<设置项> 的格式（例如 reasoner.tool.notify_mode）", k)
	}
	return k[:dot], k[dot+1:], nil
}

// applySettings 通过设置中心把消融项下发到各服务。
// 键的格式是 `<服务名>.<设置项>`（例如 `approval.auto_approve`）——
// 设置项归服务所有，不给服务名就不知道该推给谁。
func (s *Stack) applySettings(kv map[string]string) error {
	cli, err := spv2.Dial(context.Background(), s.CenterURL)
	if err != nil {
		return err
	}
	defer cli.Close()
	for k, v := range kv {
		svc, key, err := splitSettingKey(k)
		if err != nil {
			return err
		}
		call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("eval"), spv2.ServiceRef("settings-center"), "set_setting",
			protocol.SetSettingPayload{Service: svc, Key: key, Value: v})
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var res protocol.SettingsResult
		err = cli.CallDecode(ctx, call, &res)
		cancel()
		if err != nil {
			return fmt.Errorf("下发设置 %s 失败: %w", k, err)
		}
		if len(res.Services) != 1 || res.Services[0].Service != svc {
			return fmt.Errorf("下发设置 %s 的回执不符: %+v", k, res)
		}
		s.logf("设置 %s=%s 已下发", k, v)
	}
	// 设置是异步推给服务的，给一拍时间生效。
	time.Sleep(300 * time.Millisecond)
	return nil
}

// Close 收摊：先关客户端，再杀进程。
func (s *Stack) Close() {
	for _, c := range s.clients {
		_ = c.Close()
	}
	if s.Boss != nil {
		s.Boss.Close()
	}
	for _, p := range s.procs {
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
		}
	}
}

// waitWS 重试拨号直到可连（或进程已退出）。
func waitWS(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		c, err := spv2.Dial(context.Background(), url)
		if err == nil {
			_ = c.Close()
			return nil
		}
		last = err
		time.Sleep(150 * time.Millisecond)
	}
	return last
}

func waitRoster(obs *spv2.Client, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("eval"), spv2.ServiceRef("settings-center"), "roster", nil)
		var roster protocol.RosterPayload
		if err == nil {
			err = obs.CallDecode(ctx, call, &roster)
		}
		cancel()
		if err == nil {
			for _, svc := range roster.Services {
				if svc.Name == name {
					return nil
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("名册里等不到 %s", name)
}

// ---------- boss 替身 ----------

// bossServer 扮演「入口方」：接收 deliver，把文本交给评测器；progress 只回执。
type bossServer struct {
	http      *httptest.Server
	mu        sync.Mutex
	delivered []string
}

// evalBossMethods 是评测入口声明的 method：deliver 收文本、progress 只回执。
// hello 卡与注册名片共用这一份声明（tools 标志为 false：两者都不暴露给模型）。
func evalBossMethods() []spv2.Method {
	return []spv2.Method{
		{Name: "deliver", Shape: spv2.ShapeCall},
		{Name: "progress", Shape: spv2.ShapeCall},
	}
}

func startBoss() (*bossServer, error) {
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "eval-boss", Actor: spv2.ServiceRef("eval-boss"),
		Version: "eval-boss/1", Description: "评测器扮演的入口方",
		Methods: evalBossMethods(),
		Limits:  spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		return nil, err
	}
	b := &bossServer{}
	srv.Handle("deliver", func(_ context.Context, call *spv2.Call) error {
		var p struct {
			Text string `msgpack:"text"`
		}
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		b.mu.Lock()
		b.delivered = append(b.delivered, p.Text)
		b.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	// 实况不是评测事实，但推理侧等回执；收下即确认，免得记成未送达。
	srv.Handle("progress", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(map[string]any{"ok": true})
	})
	b.http = httptest.NewServer(srv.Handler())
	return b, nil
}

func (b *bossServer) URL() string {
	return "ws" + strings.TrimPrefix(b.http.URL, "http") + "/spv2"
}

func (b *bossServer) Close() { b.http.Close() }

// Delivered 返回收到的交付文本。
func (b *bossServer) Delivered() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.delivered))
	copy(out, b.delivered)
	return out
}

// Reset 清空——每次 trial 开头调用。
func (b *bossServer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.delivered = nil
}

func registerBoss(centerURL, bossURL string) error {
	c, err := spv2.Dial(context.Background(), centerURL)
	if err != nil {
		return err
	}
	defer c.Close()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("eval-boss"), spv2.ServiceRef("settings-center"), "register", protocol.RegisterPayload{
		Name:        "eval-boss",
		Addr:        bossURL,
		Title:       "评测入口",
		Description: "评测器扮演的入口方",
		Methods:     evalBossMethods(),
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		return fmt.Errorf("boss 注册失败: %w", err)
	}
	// 注册回执里的名片必须带回 methods（工具暴露与调用契约的唯一声明面）。
	for _, card := range roster.Services {
		if card.Name != "eval-boss" {
			continue
		}
		got := make([]string, 0, len(card.Methods))
		for _, m := range card.Methods {
			if m.Tool {
				return fmt.Errorf("eval-boss 的 method %q 不该是工具（入口动作不经模型调度）", m.Name)
			}
			got = append(got, m.Name)
		}
		sort.Strings(got)
		if want := []string{"deliver", "progress"}; !reflect.DeepEqual(got, want) {
			return fmt.Errorf("eval-boss 注册名片的 methods = %v, want %v", got, want)
		}
		return nil
	}
	return fmt.Errorf("注册回执里没有 eval-boss: %+v", roster.Services)
}

// HistoryEntry 是记忆里的一条记录（只取判定需要的最小字段）。
type HistoryEntry struct {
	Seq     int64  `msgpack:"seq" json:"seq"`
	Role    string `msgpack:"role" json:"role"`
	Kind    string `msgpack:"kind" json:"kind"`
	Content string `msgpack:"content" json:"content"`
	At      string `msgpack:"at" json:"at"`
}

// historyPayload 是 memory 的 history 入参的最小本地投影。
// 字段与 msgpack 标签照抄线上载荷：评测夹具不 import 任何业务服务模块（含 memory），
// 只按线协议编解码。
type historyPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	Limit          int    `msgpack:"limit,omitempty"`
	AfterSeq       int64  `msgpack:"after_seq,omitempty"`
	TaskID         string `msgpack:"task_id,omitempty"`
	AllTasks       bool   `msgpack:"all_tasks,omitempty"`
}

// WorkDir 是 shell/files 的根目录（文件类断言相对它解析）。
func (s *Stack) WorkDir() string { return s.workDir }

// HasMemory 表示记忆服务在本次 trial 里起着。
// 不起时（依赖缺席场景）拿不到轨迹——这是被测环境的事实，不是契约违规。
func (s *Stack) HasMemory() bool { return s.MemoryURL != "" }

// History 拉取整个会话的记录（含轨迹）。
func (s *Stack) History(conversationID string) ([]HistoryEntry, error) {
	c, err := spv2.Dial(context.Background(), s.MemoryURL)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("eval"), spv2.ServiceRef("memory"), "history",
		historyPayload{ConversationID: conversationID, AllTasks: true, Limit: 500})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out struct {
		Messages []HistoryEntry `msgpack:"messages"`
	}
	if err := c.CallDecode(ctx, call, &out); err != nil {
		return nil, fmt.Errorf("history 失败: %w", err)
	}
	return out.Messages, nil
}

// Send 向 reasoner 发一条用户消息（评测的入口动作）。
// SPv2 没有 boss 字段：发件方（from.id）就是结果归属方，所以这里用 eval-boss 身份发起。
func (s *Stack) Send(conversationID, text string) error {
	c, err := spv2.Dial(context.Background(), s.ReasonerURL)
	if err != nil {
		return err
	}
	defer c.Close()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("eval-boss"), spv2.ServiceRef("reasoner"), "message",
		map[string]any{"text": text, "conversation": conversationID, "sender": map[string]any{"channel": "private", "owner": true}})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var out struct {
		Status string `msgpack:"status"`
	}
	if err := c.CallDecode(ctx, call, &out); err != nil {
		return fmt.Errorf("message 未被受理: %w", err)
	}
	if out.Status == "" {
		return fmt.Errorf("message 未被受理: 回执缺少 status")
	}
	return nil
}
