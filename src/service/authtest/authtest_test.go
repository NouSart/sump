package authtest

// 助手自身的验收：真设置中心的 -bootstrap 与 strict 启动 + 进程内 strict 骨架服务。
//
// 证明三件事：
//  1. Enroll → Bootstrap → CenterArgs/Args → DialAs 这条链在 strict 下走得通，而且调用方身份
//     就是登记的名字（骨架的 service.Caller 回报 hello 验签得到的连接身份）；
//  2. 未登记身份（有密钥、但没进名册）被骨架拒绝；
//  3. 裸连接（不带 hello.auth）被骨架拒绝。
//
// 不联网：设置中心二进制从仓库根用 go.work 构建（依赖都在模块缓存里），其余都在本进程内。

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// TestHarnessStrictStack 是助手的端到端自检（顺序与生产里的用法完全一致）。
func TestHarnessStrictStack(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	h, err := New(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// 先登记全部名字：设置中心自己、骨架服务、测试客户端、一个只 Enroll 不登记的名字。
	for _, name := range []string{"settings-center", "skeleton", "probe", "stranger"} {
		if err := h.Enroll(name); err != nil {
			t.Fatalf("Enroll(%q) 失败: %v", name, err)
		}
	}
	if err := h.Enroll("probe"); err != nil {
		t.Fatalf("重复 Enroll 应当幂等: %v", err)
	}
	if err := h.Enroll("  "); err == nil {
		t.Fatal("空名字应当被拒")
	}
	centerBin := buildCenterBinary(t)
	if err := h.Bootstrap(centerBin); err != nil {
		t.Fatalf("Bootstrap 失败: %v", err)
	}
	// 引导清单只生成一次：在此之后的登记不会拿到令牌，必须明确失败。
	if err := h.Enroll("late"); err == nil {
		t.Fatal("Bootstrap 之后 Enroll 应当失败")
	}
	if _, err := h.KeyFor("late"); err == nil {
		t.Fatal("没有登记的名字不该拿到密钥")
	}

	// 起严格模式的设置中心：参数全部来自助手（CenterArgs），只补 -addr / -settings。
	port := freePort(t)
	centerURL := fmt.Sprintf("ws://127.0.0.1:%d/spv2", port)
	startCenterProc(t, centerBin, h, port)
	waitWSReady(t, centerURL, 30*time.Second)
	if err := h.AttachCenter(centerURL); err != nil {
		t.Fatalf("AttachCenter 失败: %v", err)
	}

	// 起严格模式的骨架服务：注册令牌与签名密钥都来自助手（Args 给出的三个参数）。
	skeletonURL := startSkeleton(t, h, "skeleton", centerURL)
	if err := h.WaitRoster(ctx, "skeleton", 30*time.Second); err != nil {
		t.Fatalf("等待骨架服务注册失败: %v", err)
	}

	// 1) 以已登记身份调用成功，且调用方身份 = 连接身份（不是帧里自称的字段）。
	c, err := h.DialAs(ctx, "probe", skeletonURL)
	if err != nil {
		t.Fatalf("DialAs(probe) 失败: %v", err)
	}
	if err := h.WaitRoster(ctx, "probe", 5*time.Second); err != nil {
		t.Fatalf("纯调用方身份没有进名册: %v", err)
	}
	var who struct {
		ID            string `msgpack:"id"`
		Authenticated bool   `msgpack:"authenticated"`
	}
	call, err := spv2.NewCall("authtest-whoami", spv2.ServiceRef("probe"), spv2.ServiceRef("skeleton"), "whoami", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CallDecode(ctx, call, &who); err != nil {
		t.Fatalf("以 probe 身份调用 skeleton.whoami 失败: %v", err)
	}
	if who.ID != "probe" || !who.Authenticated {
		t.Fatalf("调用方身份不符（want probe / 已验证）: %+v", who)
	}
	// 1b) 帧里自称别的名字（≠ 连接身份）必须被拒：身份只认 hello 验签，不认帧里的 from。
	spoof, err := spv2.NewCall("authtest-spoof", spv2.ServiceRef("settings-center"), spv2.ServiceRef("skeleton"), "whoami", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CallDecode(ctx, spoof, &who); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("帧自称他人身份应被拒（from.id 必须等于连接身份），实际: %v", err)
	}

	// 2) 未登记身份被拒：stranger 有密钥（Enroll 过）但没进名册，骨架拿不到它的公钥。
	strangerSeed, err := h.KeyFor("stranger")
	if err != nil {
		t.Fatalf("KeyFor(stranger) 失败: %v", err)
	}
	stranger, err := spv2.Dial(ctx, skeletonURL, spv2.WithHelloAuthSigner(signerFor("stranger", strangerSeed)))
	if err != nil {
		t.Fatalf("以 stranger 身份拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = stranger.Close() })
	if _, err := hello(ctx, stranger, "stranger", "skeleton"); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("未登记身份的 hello 应被拒（permission_denied），实际: %v", err)
	}

	// 3) 裸连接被拒：不带 hello.auth 的连接在 strict 下拿不到身份。
	bare, err := spv2.Dial(ctx, skeletonURL)
	if err != nil {
		t.Fatalf("裸连接拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = bare.Close() })
	_, bareErr := hello(ctx, bare, "probe", "skeleton")
	if !spv2.IsCode(bareErr, spv2.CodePermissionDenied) || !strings.Contains(bareErr.Error(), "hello.auth 缺失") {
		t.Fatalf("裸连接（无 hello.auth）应被拒（permission_denied / auth 缺失），实际: %v", bareErr)
	}
}

// hello 做一次握手，把「被拒」变成可断言的错误。
func hello(ctx context.Context, c *spv2.Client, from, to string) (spv2.Card, error) {
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.Hello(hctx, spv2.ServiceRef(from), spv2.ServiceRef(to))
}

// ---------- 起栈辅助（本文件自用） ----------

// buildCenterBinary 从仓库根构建设置中心二进制：Bootstrap 的 -bootstrap 模式与主流程都要它。
// 走仓库根的 go.work，不联网（依赖都在模块缓存里）。
func buildCenterBinary(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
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

// startCenterProc 用助手的 CenterArgs 起设置中心（-settings "" = 本用例不落盘设置）。
func startCenterProc(t *testing.T, bin string, h *Harness, port int) {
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

// startSkeleton 用助手的 Args 起一个进程内 strict 骨架服务，返回它的 /spv2 地址。
// 骨架只声明一个 whoami：回自报调用方身份，用来钉「连接身份 = 调用方身份」。
func startSkeleton(t *testing.T, h *Harness, name, centerURL string) string {
	t.Helper()
	args := h.Args(name)
	var enrollFile, keyFile, authMode string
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
		t.Fatalf("Args(%q) 没给出严格模式的三件参数: %v", name, args)
	}

	svc := service.New(service.Config{
		Name:        name,
		Title:       "骨架",
		Description: "authtest 骨架服务（只声明 whoami）",
		Listen:      "127.0.0.1:0",
		Center:      centerURL,
		EnrollFile:  enrollFile,
		KeyFile:     keyFile,
		AuthMode:    authMode,
		SecretFile:  filepath.Join(t.TempDir(), name+"-secret.json"),
		Logger:      log.New(os.Stdout, "["+name+"] ", log.LstdFlags|log.Lmicroseconds),
	})
	svc.HandleNative(spv2.Method{Name: "whoami"}, func(_ context.Context, call *spv2.Call) error {
		who := svc.Caller(call)
		return call.Reply(map[string]any{"id": who.ID, "authenticated": who.Authenticated})
	})
	if err := svc.Start(context.Background()); err != nil {
		t.Fatalf("起骨架服务 %s 失败: %v", name, err)
	}
	t.Cleanup(svc.Shutdown)
	return svc.WsURL()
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
