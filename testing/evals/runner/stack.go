// Package runner 负责把一次 harness 评测真正跑起来：
// 起子集服务（真进程 + 真 WS）→ 驱动一条任务 → 采集事实 → 判定终态。
package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/authtest"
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
//
// 严格鉴权（第四步 B）：起栈前用 authtest 在本次 trial 的临时目录下登记**全部**身份
// （服务 + 评测入口 eval-boss + 评测器自己的调用方 eval）并生成引导材料，中心与各服务
// 都以 strict 启动；评测器自己访问服务时也用 DialAs 以已登记身份连接。
type Stack struct {
	dir     string
	workDir string
	policy  string
	logf    func(string, ...any)
	procs   []*proc

	CenterURL   string
	SessionURL  string
	ReasonerURL string
	Boss        *bossServer

	bin map[string]string
	// h 是本次 trial 的严格鉴权引导材料与登记连接（Close 时释放）。
	h *authtest.Harness
}

// StackOptions 控制起哪些服务。
type StackOptions struct {
	// Dir 是本次 trial 的临时工作目录（含数据库与日志）。
	Dir string
	// Bin 是 BuildBinaries 的产物。
	Bin map[string]string
	// LLMBase 指向假 OpenAI 服务。
	LLMBase string
	// ExtraServices 是除 settings-center / session / experience / reasoner 之外要起的服务名（如 shell、approval）。
	ExtraServices []string
	// WorkDir 是 shell/files 的根目录；为空时用 Dir/work。
	WorkDir string
	// PolicyPath 是 approval 的策略文件（评测要固定审批策略，否则结果不可比）。
	PolicyPath string
	// SkipSession 故意不启动会话服务：这是最真实的一种故障（依赖缺席），不该只靠 stub 模拟。
	SkipSession bool
	// Settings 是启动后要下发到设置中心的键值（用于消融）。
	Settings map[string]string
	Logf     func(string, ...any)
}

// StartStack 起 settings-center + session + experience + reasoner（+ extras），并注册一个 boss 替身。
//
// 严格鉴权口径（第四步 B）：先用 authtest 在本次 trial 的临时目录下登记全部名字、生成注册
// 令牌与签名密钥（一次 -bootstrap），再让中心与各服务以 strict 启动。**所有 Enroll 必须在
// Bootstrap 之前完成**——引导清单只生成一次，中心启动后不会再读。重试只换端口，不重新引导。
//
// 端口是跨进程共享资源：FreePort 探测与实际绑定之间有窗口，并行跑多个评测包时
// 可能被别的测试进程抢走（2026-11-14 全量跑出过一次 TestStackRoundTrip 偶发失败）。
// 失败后换一组端口重试，失败原因保留在返回值里，不静默降级。
func StartStack(opts StackOptions) (*Stack, error) {
	// 严格模式的身份必须一次登记齐：中心自己、固定服务、附加服务、评测入口与评测器调用方。
	h, err := authtest.New(filepath.Join(opts.Dir, "auth"))
	if err != nil {
		return nil, fmt.Errorf("准备严格鉴权引导目录失败: %w", err)
	}
	centerBin := opts.Bin["settings-center"]
	if centerBin == "" {
		_ = h.Close()
		return nil, fmt.Errorf("缺少 settings-center 二进制：strict 启动要用它的 -bootstrap 生成注册令牌")
	}
	for _, name := range stackServiceNames(opts) {
		if err := h.Enroll(name); err != nil {
			_ = h.Close()
			return nil, err
		}
	}
	if err := h.Bootstrap(centerBin); err != nil {
		_ = h.Close()
		return nil, err
	}

	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		s, err := startStackOnce(opts, h)
		if err == nil {
			return s, nil
		}
		lastErr = err
		if opts.Logf != nil {
			opts.Logf("起栈第 %d 次失败，换端口重试: %v", attempt, err)
		}
	}
	_ = h.Close()
	return nil, fmt.Errorf("起栈连续 3 次失败（最后一次: %w）", lastErr)
}

// stackServiceNames 返回本次起栈要登记的全部名字。
//
// session / experience 即便 SkipSession（依赖缺席场景）也一并登记：引导清单只在 Bootstrap
// 生成一次，漏登会让下一次启发式地补名字变成「Bootstrap 之后 Enroll」——助手直接报错。
func stackServiceNames(opts StackOptions) []string {
	names := []string{"settings-center", "session", "experience", "reasoner", evalBossName, evalClientName}
	return append(names, opts.ExtraServices...)
}

func startStackOnce(opts StackOptions, h *authtest.Harness) (*Stack, error) {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		return nil, err
	}
	s := &Stack{dir: opts.Dir, logf: opts.Logf, bin: opts.Bin, policy: opts.PolicyPath, h: h}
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
	// 中心自己的参数来自助手（strict 注册鉴权 + 中心密钥 + 引导材料目录），这里只补监听与设置。
	centerProc, err := s.start("settings-center", append(h.CenterArgs(),
		"-addr", fmt.Sprintf("127.0.0.1:%d", centerPort), "-settings", "")...)
	if err != nil {
		return nil, err
	}
	if err := s.attachCenter(centerProc, 30*time.Second); err != nil {
		s.closeForRetry()
		return nil, err
	}

	if opts.SkipSession {
		// 故意的"依赖缺席"：不起 session，reasoner 会在入口就停住。
		s.logf("按配置不启动 session（依赖缺席故障）")
	} else {
		sessPort, err := FreePort()
		if err != nil {
			s.closeForRetry()
			return nil, err
		}
		expPort, err := FreePort()
		if err != nil {
			s.closeForRetry()
			return nil, err
		}
		dbFile := filepath.Join(s.dir, "memory.db")
		sharedFile := filepath.Join(s.dir, "experience.db")
		sessURL := fmt.Sprintf("ws://127.0.0.1:%d/spv2", sessPort)

		// 起 session（独立二进制）：严格模式的注册令牌与签名密钥来自助手。
		sessProc, err := s.start("session", append(h.Args("session"),
			"-name", "session",
			"-addr", fmt.Sprintf("127.0.0.1:%d", sessPort),
			"-center", s.CenterURL,
			"-db", dbFile,
			"-history", "12",
		)...)
		if err != nil {
			s.closeForRetry()
			return nil, fmt.Errorf("session 启动失败: %w", err)
		}
		// strict 下「就绪」= 已带令牌注册进名册（比只看端口在听更强）。
		if err := s.waitRegistered(sessProc, "session"); err != nil {
			s.closeForRetry()
			return nil, err
		}

		// 起 experience（独立二进制）
		expProc, err := s.start("experience", append(h.Args("experience"),
			"-name", "experience",
			"-addr", fmt.Sprintf("127.0.0.1:%d", expPort),
			"-center", s.CenterURL,
			"-db", dbFile,
			"-shared-db", sharedFile,
		)...)
		if err != nil {
			s.closeForRetry()
			return nil, fmt.Errorf("experience 启动失败: %w", err)
		}
		if err := s.waitRegistered(expProc, "experience"); err != nil {
			s.closeForRetry()
			return nil, err
		}

		// 会话服务是轨迹断言的读取目标：记下地址，起栈后由 History 以入口身份直连它。
		s.SessionURL = sessURL
	}

	boss, err := startBoss()
	if err != nil {
		s.closeForRetry()
		return nil, err
	}
	s.Boss = boss
	// eval-boss 是评测器扮演的入口（进程内替身）：它也要以严格口径登记——签名 hello、
	// 出示注册令牌与验签公钥，否则 strict 中心不收、别家服务也没法用名册公钥验它的身份。
	if err := registerBoss(h, s.CenterURL, boss); err != nil {
		s.closeForRetry()
		return nil, err
	}

	rsPort, err := FreePort()
	if err != nil {
		s.closeForRetry()
		return nil, err
	}
	s.ReasonerURL = fmt.Sprintf("ws://127.0.0.1:%d/spv2", rsPort)
	rsProc, err := s.start("reasoner", append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", rsPort),
		"-center", s.CenterURL,
		"-llm-base", opts.LLMBase,
		"-llm-key", "eval-key",
		"-llm-model", "frozen-model",
		"-reflect=false",
	)...)
	if err != nil {
		s.closeForRetry()
		return nil, err
	}
	if err := s.waitRegistered(rsProc, "reasoner"); err != nil {
		s.closeForRetry()
		return nil, err
	}

	// 附加服务：起来后统一等它们进名册（否则下发设置会被拒）。
	for _, name := range opts.ExtraServices {
		p, err := s.startExtra(name)
		if err != nil {
			s.closeForRetry()
			return nil, err
		}
		if err := s.waitRegistered(p, name); err != nil {
			s.closeForRetry()
			return nil, err
		}
	}

	if len(opts.Settings) > 0 {
		if err := s.applySettings(opts.Settings); err != nil {
			s.closeForRetry()
			return nil, err
		}
	}
	return s, nil
}

// attachCenter 等设置中心就绪：判据是观察者能以已登记口径连上并读到一次名册
// （端口在听不等于中心能用——strict 模式还要读引导清单与自己的密钥）。
func (s *Stack) attachCenter(center *proc, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if err := s.h.AttachCenter(s.CenterURL); err == nil {
			return nil
		} else {
			lastErr = err
		}
		select {
		case <-center.done:
			return fmt.Errorf("settings-center 未就绪（进程已退出）: %w", lastErr)
		default:
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("settings-center 未就绪: %w", lastErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitRegistered 等某个服务以严格模式注册进名册（失败时附上该服务日志末尾，便于定位接法问题）。
func (s *Stack) waitRegistered(p *proc, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.h.WaitRoster(ctx, name, 30*time.Second); err != nil {
		return fmt.Errorf("等 %s 以严格模式注册失败: %w%s", name, err, logTail(p.log))
	}
	return nil
}

// logTail 取服务日志末尾（最多 2 KiB），只用于失败时的诊断。
func logTail(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return ""
	}
	if len(raw) > 2048 {
		raw = raw[len(raw)-2048:]
	}
	return "\n" + filepath.Base(path) + " 末尾:\n" + string(raw)
}

// startExtra 起一个附加服务（只覆盖当前用得到的几个），严格启动参数来自助手。
func (s *Stack) startExtra(name string) (*proc, error) {
	addr, err := FreePort()
	if err != nil {
		return nil, err
	}
	host := fmt.Sprintf("127.0.0.1:%d", addr)
	switch name {
	case "shell":
		args := append(s.h.Args(name),
			"-addr", host, "-center", s.CenterURL, "-root", s.workDir, "-shell", defaultShell(), "-approval", "approval")
		return s.startWithArgs("shell", args)
	case "approval":
		// approval 用子命令 serve；第二层关闭（评测里没有人裁决）。
		args := append([]string{"serve"}, s.h.Args(name)...)
		args = append(args, "-addr", host, "-center", s.CenterURL, "-portal", "")
		if s.policy != "" {
			args = append(args, "-policy", s.policy)
		}
		return s.startWithArgs("approval", args)
	case "files":
		args := append(s.h.Args(name),
			"-addr", host, "-center", s.CenterURL,
			"-db", filepath.Join(s.dir, "files.db"), "-root", filepath.Join(s.dir, "files"))
		_ = os.MkdirAll(filepath.Join(s.dir, "files"), 0o755)
		return s.startWithArgs("files", args)
	default:
		return s.startWithArgs(name, append(s.h.Args(name), "-addr", host, "-center", s.CenterURL))
	}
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
	// 子进程的工作目录固定在本次 trial 的临时目录：服务若用了相对默认路径（比如经验服务的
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
//
// strict 下调用方身份来自 hello 验签：这条连接以已登记的 `eval` 身份连中心，
// 帧里的 from 必须等于它（中心对每帧比对连接身份，不一致回 permission_denied）。
// 第四步 C 起 set_setting 还要求持 admin 能力，所以每帧带上由同一登记身份签发的管理令牌。
func (s *Stack) applySettings(kv map[string]string) error {
	cli, err := s.h.DialAs(context.Background(), evalClientName, s.CenterURL)
	if err != nil {
		return err
	}
	defer cli.Close()
	token, err := s.h.AdminToken(evalClientName)
	if err != nil {
		return err
	}
	for k, v := range kv {
		svc, key, err := splitSettingKey(k)
		if err != nil {
			return err
		}
		call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(evalClientName), spv2.ServiceRef("settings-center"), "set_setting",
			protocol.SetSettingPayload{Service: svc, Key: key, Value: v})
		if err != nil {
			return err
		}
		call.Cap = token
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

// Close 收摊：先关 boss 与登记连接，再杀子进程。
func (s *Stack) Close() {
	s.closeForRetry()
	if s.h != nil {
		_ = s.h.Close()
	}
}

// closeForRetry 关闭本次尝试的进程与 boss 替身，但**不关闭共享的 authtest 助手**：
// 换端口重试还要用同一份引导材料与登记连接。
func (s *Stack) closeForRetry() {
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

// ---------- boss 替身 ----------

// bossServer 扮演「入口方」：接收 deliver，把文本交给评测器；progress 只回执。
//
// 它是评测器扮演的进程内入口替身（不是生产服务骨架）：严格鉴权下它同样要以登记身份
// 注册进设置中心（签名 hello + 注册令牌 + 验签公钥），并保持注册连接与心跳——中心对
// 「注册了该名字的那条连接」维护在线状态，没有心跳的名片约 30 秒后会被判离线。
type bossServer struct {
	http      *httptest.Server
	mu        sync.Mutex
	delivered []string

	closeOnce sync.Once
	reg       *spv2.Client // 注册连接（注册了 eval-boss 名字的那条）
	hbDone    chan struct{}
}

// evalBossName 是评测入口的服务名：它发起 message，也是本次 trial 会话的 entry（归因身份）。
const evalBossName = "eval-boss"

// evalClientName 是评测器自己访问服务时用的调用方身份（下发设置等）。
const evalClientName = "eval"

// evalBossMethods 是评测入口声明的 method：deliver 收文本、progress 只回执。
// hello 卡与注册名片共用这一份声明（tools 标志为 false：两者都不暴露给模型）。
// deliver 声明幂等 + 保留 1 小时（M2 边界 2）：与真实入口一致，同键重发由骨架
// 重放原回执，评测里的重复交付不会多记一条。
func evalBossMethods() []spv2.Method {
	return []spv2.Method{
		{Name: "deliver", Shape: spv2.ShapeCall, Idempotent: true, IdempotencyTTLMS: time.Hour.Milliseconds()},
		{Name: "progress", Shape: spv2.ShapeCall},
	}
}

func startBoss() (*bossServer, error) {
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: evalBossName, Actor: spv2.ServiceRef(evalBossName),
		Version: "eval-boss/1", Description: "评测器扮演的入口方",
		Methods: evalBossMethods(),
		Limits:  spv2.Limits{MaxBody: 1 << 20},
	}, spv2.WithIdempotency(spv2.NewIdempotencyCache(time.Hour)))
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

// holdRegistration 记下注册连接并周期发心跳（中心据此保持 eval-boss 在线）。
func (b *bossServer) holdRegistration(c *spv2.Client) {
	b.mu.Lock()
	b.reg = c
	b.hbDone = make(chan struct{})
	done := b.hbDone
	b.mu.Unlock()
	go func() {
		tk := time.NewTicker(5 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-done:
				return
			case <-tk.C:
				// 心跳仍是 from=eval-boss 的 event：strict 下 from.id 必须等于连接身份，
				// 这条连接的名字就是 eval-boss，所以中心的守卫会放行并刷新在线时间。
				event, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef(evalBossName), spv2.ServiceRef("settings-center"),
					"heartbeat", protocol.HeartbeatPayload{Status: "ok"})
				if err != nil {
					continue
				}
				_ = c.Send(event)
			}
		}
	}()
}

func (b *bossServer) Close() {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		done, reg := b.hbDone, b.reg
		b.hbDone, b.reg = nil, nil
		b.mu.Unlock()
		if done != nil {
			close(done)
		}
		if reg != nil {
			_ = reg.Close()
		}
		b.http.Close()
	})
}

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

// registerBoss 以严格口径把 eval-boss 注册进设置中心：签名 hello、提交该名字的注册令牌
// 与验签公钥（strict 中心用注册载荷里的 pubkey 验本次连接的 hello）。注册回执里的名片
// 仍按原断言核对：methods 恰为 deliver / progress 且都不是工具。
//
// 注册连接保持打开并心跳（见 holdRegistration）：中心对「注册该名字的那条连接」维护在线状态。
func registerBoss(h *authtest.Harness, centerURL string, boss *bossServer) error {
	seed, err := h.KeyFor(evalBossName)
	if err != nil {
		return err
	}
	tokenPath, err := enrollPath(h.Args(evalBossName))
	if err != nil {
		return err
	}
	rawToken, err := os.ReadFile(tokenPath)
	if err != nil {
		return fmt.Errorf("读 eval-boss 的注册令牌 %s 失败: %w", tokenPath, err)
	}
	token := strings.TrimSpace(string(rawToken))
	if token == "" {
		return fmt.Errorf("eval-boss 的注册令牌 %s 为空", tokenPath)
	}

	c, err := spv2.Dial(context.Background(), centerURL, spv2.WithHelloAuthSigner(helloSigner(evalBossName, seed)))
	if err != nil {
		return fmt.Errorf("以 eval-boss 身份连接设置中心失败: %w", err)
	}
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(evalBossName), spv2.ServiceRef("settings-center"), "register", protocol.RegisterPayload{
		Name:        evalBossName,
		Addr:        boss.URL(),
		Title:       "评测入口",
		Description: "评测器扮演的入口方",
		Methods:     evalBossMethods(),
		EnrollToken: token,
		Pubkey:      pubkeyOf(seed),
		// 评测器扮演的是入口（门户）：名片声明 portal，它自签的能力令牌才构成能力
		// （第四步 D 收紧：普通服务自签的令牌不算能力，见 service.RequireCap）。
		Capabilities: []string{protocol.CapPortal},
	})
	if err != nil {
		_ = c.Close()
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		_ = c.Close()
		return fmt.Errorf("boss 注册失败: %w", err)
	}
	// 注册回执里的名片必须带回 methods（工具暴露与调用契约的唯一声明面）。
	for _, card := range roster.Services {
		if card.Name != evalBossName {
			continue
		}
		got := make([]string, 0, len(card.Methods))
		for _, m := range card.Methods {
			if m.Tool {
				_ = c.Close()
				return fmt.Errorf("eval-boss 的 method %q 不该是工具（入口动作不经模型调度）", m.Name)
			}
			got = append(got, m.Name)
		}
		sort.Strings(got)
		if want := []string{"deliver", "progress"}; !reflect.DeepEqual(got, want) {
			_ = c.Close()
			return fmt.Errorf("eval-boss 注册名片的 methods = %v, want %v", got, want)
		}
		// strict 注册必须把验签公钥写进名册：没有公钥，别家服务拒绝它的 hello，
		// 评测器自己以 eval-boss 身份读会话也会被拒。
		if card.Pubkey != pubkeyOf(seed) {
			_ = c.Close()
			return fmt.Errorf("eval-boss 名册条目的 pubkey = %q，与登记密钥不符", card.Pubkey)
		}
		boss.holdRegistration(c)
		return nil
	}
	_ = c.Close()
	return fmt.Errorf("注册回执里没有 eval-boss: %+v", roster.Services)
}

// enrollPath 从 authtest.Args 给出的参数里取出 -enroll 的文件路径。
// 用公开 API 拿路径而不是自己拼数据目录：助手文档承诺 Args 就是「strict 启动要的三件参数」。
func enrollPath(args []string) (string, error) {
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] == "-enroll" {
			return args[i+1], nil
		}
	}
	return "", fmt.Errorf("authtest.Args 没有给出 -enroll: %v", args)
}

// helloSigner 用 seed 签 hello.auth（nonce 每次握手现生成，16 字节）；actor 必须等于 name。
// 与 authtest 内部同一套口径，这里只给进程内注册连接用。
func helloSigner(name string, seed []byte) spv2.HelloAuthSigner {
	return func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("身份 %q 的连接声明的 actor 是 %q：strict 下 from.id 必须等于连接身份", name, req.Actor.ID)
		}
		nonceRaw := make([]byte, 16)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig := spv2.SignHello(seed, name, nonce, ts)
		if sig == "" {
			return nil, fmt.Errorf("hello 签名失败：%q 的签名密钥种子不是 %d 字节", name, ed25519.SeedSize)
		}
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}, nil
	}
}

// pubkeyOf 返回 seed 对应的 Ed25519 公钥（32 字节、无填充 base64url）。
func pubkeyOf(seed []byte) string {
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// HistoryEntry 是会话记录里的一条（只取判定需要的最小字段）。
type HistoryEntry struct {
	Seq     int64  `msgpack:"seq" json:"seq"`
	Role    string `msgpack:"role" json:"role"`
	Kind    string `msgpack:"kind" json:"kind"`
	Content string `msgpack:"content" json:"content"`
	At      string `msgpack:"at" json:"at"`
}

// historyPayload 是 session 的 history 入参的最小本地投影。
// 字段与 msgpack 标签照抄线上载荷：评测夹具不 import 任何业务服务模块（含 session / experience），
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

// HasSession 表示会话服务在本次 trial 里起着。
// 不起时（依赖缺席场景）拿不到轨迹——这是被测环境的事实，不是契约违规。
func (s *Stack) HasSession() bool { return s.SessionURL != "" }

// History 拉取整个会话的记录（含轨迹）。
//
// session 的读接口按会话的 entry 归属鉴权：匿名或别的入口身份一律拒绝。
// 评测里的会话是由 eval-boss 这个入口发起的（reasoner 把 from.id 记成它的 entry），
// 所以这里用**同一身份的登记连接**（DialAs）读，读到的就是这次 trial 自己的会话。
func (s *Stack) History(conversationID string) ([]HistoryEntry, error) {
	c, err := s.h.DialAs(context.Background(), evalBossName, s.SessionURL)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(evalBossName), spv2.ServiceRef("session"), "history",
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
// SPv2 没有 boss 字段：发件方（from.id）就是结果归属方，所以这里用已登记的 eval-boss
// 身份发起（strict 下 from.id 必须等于 hello 验签得到的连接身份）。
//
// 第四步 D：评测器是入口，随帧带自己签发的主人令牌（能力全给，与真实门户一致）——
// reasoner 把它原样转发给会话落账，剧本里 shell__run 等工具调用再由账本裁定。
func (s *Stack) Send(conversationID, text string) error {
	c, err := s.h.DialAs(context.Background(), evalBossName, s.ReasonerURL)
	if err != nil {
		return err
	}
	defer c.Close()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(evalBossName), spv2.ServiceRef("reasoner"), "message",
		map[string]any{"text": text, "conversation": conversationID, "sender": map[string]any{"channel": "private", "owner": true}})
	if err != nil {
		return err
	}
	token, err := authtest.Token(s.h, evalBossName, protocol.RoleOwner,
		protocol.CapShell, protocol.CapFilesWrite, protocol.CapAdmin,
		protocol.CapApprove, protocol.CapSessionRead, protocol.CapSessionWrite)
	if err != nil {
		return err
	}
	call.Cap = token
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
