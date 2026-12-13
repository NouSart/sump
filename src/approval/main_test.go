package main

// `approval send` 的严格鉴权验收：默认（strict）设置中心下，CLI 必须用引导生成的
// 注册令牌与签名密钥登记自己，然后才能完成一次审批请求的往返；不带令牌必须被拒。
//
// 这里用真设置中心（service/authtest 起栈），不是替身：CLI 的注册路径要走中心的
// strict 校验（hello 与 pubkey 绑定、注册令牌哈希比对），替身中心证明不了这一点。
// 审批链路上的 shell 是一个进程内骨架替身：它受理 shell.run，再用一次
// report_result 把最终反馈投回 approval-cli——CLI 收到 Final 才返回。

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/service/authtest"
	"github.com/NouSart/sump/spv2"
)

// TestSendStrictRegistration 证明两件事：
//  1. 不带 -enroll 的 `approval send` 在 strict 中心注册失败（permission_denied）；
//  2. 带 -enroll / -key / -auth-mode strict 时注册成功，并以固定名字 approval-cli
//     调用 shell.run、收到自己的 report_result（一次审批请求的往返）。
func TestSendStrictRegistration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	h, err := authtest.New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("准备引导目录失败: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	// 先登记全部名字（引导清单只生成一次）：CLI 的固定名字与 shell 替身。
	for _, name := range []string{sendServiceName, "shell"} {
		if err := h.Enroll(name); err != nil {
			t.Fatalf("Enroll(%q) 失败: %v", name, err)
		}
	}
	centerBin := buildCenterBinary(t)
	if err := h.Bootstrap(centerBin); err != nil {
		t.Fatalf("生成引导材料失败: %v", err)
	}
	port := freePort(t)
	centerURL := fmt.Sprintf("ws://127.0.0.1:%d/spv2", port)
	startCenterProc(t, centerBin, h, port)
	waitWSReady(t, centerURL, 30*time.Second)
	if err := h.AttachCenter(centerURL); err != nil {
		t.Fatalf("AttachCenter 失败: %v", err)
	}

	t.Run("不带令牌被拒", func(t *testing.T) {
		// 只给 -key，不给 -enroll：默认 strict 的中心必须拒绝注册。
		sendCtx, sendCancel := context.WithTimeout(ctx, 20*time.Second)
		defer sendCancel()
		keyFile := filepath.Join(t.TempDir(), "approval-cli.key")
		err := send(sendCtx, []string{
			"-center", centerURL,
			"-command", "Get-Date",
			"-key", keyFile,
		})
		if err == nil {
			t.Fatal("不带注册令牌的 approval send 应当被 strict 中心拒绝，实际启动成功")
		}
		if !strings.Contains(err.Error(), "permission_denied") {
			t.Fatalf("拒绝原因应为 permission_denied（注册令牌缺失），实际: %v", err)
		}
	})

	t.Run("带令牌与密钥完成审批往返", func(t *testing.T) {
		fake := startFakeShell(t, h, centerURL)
		args := append(h.Args(sendServiceName),
			"-center", centerURL,
			"-command", "Get-Date",
			"-work-dir", t.TempDir(),
		)
		sendCtx, sendCancel := context.WithTimeout(ctx, 30*time.Second)
		defer sendCancel()
		if err := send(sendCtx, args); err != nil {
			t.Fatalf("带令牌与密钥的 approval send 应当完成往返，实际: %v", err)
		}

		select {
		case got := <-fake.runCh:
			if got.Command != "Get-Date" {
				t.Fatalf("shell.run 收到的命令不符: %+v", got)
			}
		default:
			t.Fatal("shell 替身没有收到 shell.run：CLI 没有走到审批请求")
		}
		select {
		case caller := <-fake.callerCh:
			if caller != sendServiceName {
				t.Fatalf("shell 看到的调用方身份应为 %q（strict 连接身份），实际 %q", sendServiceName, caller)
			}
		default:
			t.Fatal("shell 替身没有记录到调用方身份")
		}
		select {
		case <-fake.reported:
		default:
			t.Fatal("CLI 没有收到 report_result 补报：审批请求的往返没有完成")
		}
	})
}

// fakeShell 记录 shell 替身收到的一次 run 与它投回的补报。
type fakeShell struct {
	runCh    chan protocol.ShellRunPayload
	callerCh chan string
	reported chan struct{}
}

// startFakeShell 起一个严格模式的 shell 骨架替身：注册进真设置中心（用 authtest 的
// 令牌与密钥），受理 shell.run 后向 approval-cli 投一条 Final 补报。
func startFakeShell(t *testing.T, h *authtest.Harness, centerURL string) *fakeShell {
	t.Helper()
	enrollFile, keyFile, authMode := authFlags(t, h, "shell")
	fake := &fakeShell{
		runCh:    make(chan protocol.ShellRunPayload, 1),
		callerCh: make(chan string, 1),
		reported: make(chan struct{}),
	}
	svc := service.New(service.Config{
		Name: "shell", Listen: "127.0.0.1:0", Center: centerURL,
		Description: "测试用 shell 替身（受理即回执 + 一次补报）",
		EnrollFile:  enrollFile, KeyFile: keyFile, AuthMode: authMode,
		SecretFile: "-", Logger: log.New(io.Discard, "", 0),
	})
	svc.HandleNative(spv2.Method{Name: "run", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		var payload protocol.ShellRunPayload
		if err := protocol.DecodeRaw(call.Frame.Body, &payload); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		fake.runCh <- payload
		fake.callerCh <- svc.Caller(call).ID
		itemID := protocol.NewID()
		// 补报用一次 call 投回 CLI（不是 Fire：这里要确认 CLI 收到了 Final）。
		go func() {
			deadline := time.Now().Add(10 * time.Second)
			for {
				_, err := svc.Call(context.Background(), sendServiceName, "report_result", protocol.AsyncResultPayload{
					ItemID: itemID, Phase: "done", Text: "测试 shell 替身完成", Final: true,
				}, protocol.NewID())
				if err == nil {
					close(fake.reported)
					return
				}
				if time.Now().After(deadline) {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
		return call.Reply(protocol.ShellRunResult{ItemID: itemID, Phase: "accepted"})
	})
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("起 shell 替身失败: %v", err)
	}
	t.Cleanup(svc.Shutdown)
	return fake
}

// authFlags 把 authtest 给出的严格模式启动参数拆成三项，顺带断言它确实是 strict 三件套。
func authFlags(t *testing.T, h *authtest.Harness, name string) (enrollFile, keyFile, authMode string) {
	t.Helper()
	args := h.Args(name)
	for i := 0; i+1 < len(args); i += 2 {
		switch args[i] {
		case "-enroll":
			enrollFile = args[i+1]
		case "-key":
			keyFile = args[i+1]
		case "-auth-mode":
			authMode = args[i+1]
		}
	}
	if enrollFile == "" || keyFile == "" || authMode != "strict" {
		t.Fatalf("authtest.Args(%q) 没给出严格模式的三件参数: %v", name, args)
	}
	return enrollFile, keyFile, authMode
}

// buildCenterBinary 从仓库根构建设置中心二进制（走仓库根的 go.work，不联网）。
func buildCenterBinary(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	name := "settings-center"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", bin, "github.com/NouSart/sump/settings-center")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建设置中心失败: %v\n%s", err, out)
	}
	return bin
}

// startCenterProc 用 authtest 的严格模式参数起设置中心（-settings "" = 本用例不落盘设置）。
func startCenterProc(t *testing.T, bin string, h *authtest.Harness, port int) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "settings-center.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	args := append(h.CenterArgs(),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-settings", "",
	)
	cmd := exec.Command(bin, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("起设置中心失败: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		_ = logFile.Close()
		if t.Failed() {
			raw, _ := os.ReadFile(logPath)
			t.Logf("设置中心日志:\n%s", raw)
		}
	})
}

// freePort 探测一个空闲端口（先占再放，供子进程使用）。
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("探测空闲端口失败: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// waitWSReady 重试拨号直到目标可连接（只证明端口在听，不做握手）。
func waitWSReady(t *testing.T, url string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := spv2.Dial(context.Background(), url)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等待 %s 就绪超时", url)
}
