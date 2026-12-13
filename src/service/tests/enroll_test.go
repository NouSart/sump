package tests

// 骨架的注册令牌：Config.EnrollFile 非空时从文件读令牌并填进 register 的 enroll_token；
// 留空时注册载荷不带该字段（旧实现互通）；指定了文件却读不到 / 为空 → 启动失败。

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/service"
)

// writeTokenFile 写一个注册令牌文件（带换行，模拟引导生成的文件）。
func writeTokenFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "svc.token")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// startEnrollService 起一个骨架服务并返回它（调用方负责 Shutdown）。
func startEnrollService(t *testing.T, sc *stubCenter, name, enrollFile string) *service.Service {
	t.Helper()
	s := service.New(service.Config{
		Name:              name,
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: time.Second,
		EnrollFile:        enrollFile,
		Logger:            log.New(os.Stdout, "[svc-enroll] ", log.LstdFlags),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("启动 %s 失败: %v", name, err)
	}
	t.Cleanup(s.Shutdown)
	return s
}

// TestEnrollFileFillsRegisterToken：有 EnrollFile → 注册载荷带 enroll_token（去掉首尾空白）；
// Config 没配 EnrollFile → 注册载荷不带该字段。
func TestEnrollFileFillsRegisterToken(t *testing.T) {
	sc := startStubCenter(t)
	tokenPath := writeTokenFile(t, "tok-abc\n")

	startEnrollService(t, sc, "svc-enroll", tokenPath)
	startEnrollService(t, sc, "svc-noenroll", "")

	regs := sc.Registers()
	if len(regs) != 2 {
		t.Fatalf("应注册 2 个服务，实际 %d", len(regs))
	}
	byName := map[string]string{}
	for _, reg := range regs {
		byName[reg.Name] = reg.EnrollToken
	}
	if got := byName["svc-enroll"]; got != "tok-abc" {
		t.Fatalf("svc-enroll 的 enroll_token = %q，期望 tok-abc", got)
	}
	if got := byName["svc-noenroll"]; got != "" {
		t.Fatalf("没配 EnrollFile 时不应带 enroll_token，实际 %q", got)
	}
}

// TestEnrollFileMissingFailsStart：指定了令牌文件但读不到 → 启动失败（不静默无令牌注册）。
func TestEnrollFileMissingFailsStart(t *testing.T) {
	sc := startStubCenter(t)
	missing := filepath.Join(t.TempDir(), "nope.token")
	s := service.New(service.Config{
		Name:              "svc-missing",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: time.Second,
		EnrollFile:        missing,
		Logger:            log.New(os.Stdout, "[svc-enroll] ", log.LstdFlags),
	})
	err := s.Start(context.Background())
	if err == nil {
		s.Shutdown()
		t.Fatal("令牌文件不存在时应启动失败")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("错误信息应指明令牌文件路径，实际: %v", err)
	}
	if regs := sc.Registers(); len(regs) != 0 {
		t.Fatalf("启动失败不应注册: %+v", regs)
	}
}

// TestEnrollFileEmptyFailsStart：令牌文件为空 → 启动失败。
func TestEnrollFileEmptyFailsStart(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name:              "svc-empty-token",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: time.Second,
		EnrollFile:        writeTokenFile(t, " \n\t\n"),
		Logger:            log.New(os.Stdout, "[svc-enroll] ", log.LstdFlags),
	})
	if err := s.Start(context.Background()); err == nil {
		s.Shutdown()
		t.Fatal("空令牌文件应启动失败")
	}
}
