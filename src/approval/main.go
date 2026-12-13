// approval 提供三个入口：serve 启动服务，inspect 只分析，send 通过现有 shell 执行并观察反馈。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"time"

	"github.com/NouSart/sump/approval/analysis"
	"github.com/NouSart/sump/approval/engine"
	"github.com/NouSart/sump/approval/policy"
	"github.com/NouSart/sump/approval/server"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// sendServiceName 是 `approval send` 注册到设置中心的服务名。
//
// 必须是固定名字：注册令牌按服务名登记（引导清单 data/bootstrap/enrollment.json），
// 随机名字无法在 -bootstrap -services 里预登记，默认 strict 的设置中心会拒绝注册。
// 该名字与 scripts/run-local.ps1 的引导名单一致（approval-cli）。
const sendServiceName = "approval-cli"

func main() {
	if len(os.Args) < 2 {
		fmt.Println("用法: sump-approval serve | inspect -command 'Get-Location' | send -command 'Get-Location'")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, os.Args[2:])
	case "inspect":
		err = inspect(ctx, os.Args[2:])
	case "send":
		err = send(ctx, os.Args[2:])
	default:
		err = errors.New("未知子命令：使用 serve、inspect 或 send")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newEngine(path string) (*engine.Engine, string, error) {
	text := policy.DefaultJSON
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, "", err
		}
		text = string(b)
	}
	exe, err := analysis.FindPowerShell()
	if err != nil {
		return nil, "", err
	}
	e, err := engine.New(analysis.PowerShell{Executable: exe}, text)
	return e, text, err
}

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:9901", "监听地址")
	center := fs.String("center", "ws://127.0.0.1:9000/spv2", "设置中心")
	name := fs.String("name", "approval", "服务名")
	enrollFile := fs.String("enroll", "", "注册令牌文件（引导生成的 data/bootstrap/<服务名>.token；留空 = 不带令牌；指定了但读不到 → 启动失败）")
	keyFile := fs.String("key", "", "签名密钥文件（留空 = data/keys/<服务名>.key；- = 只放内存）")
	authMode := fs.String("auth-mode", "", "入站连接认证口径：strict / off（留空 = 默认 strict；off 仅供本地调试）")
	path := fs.String("policy", "", "本地 JSON 规则包；中心 policy.json 可覆盖")
	portal := fs.String("portal", "frontend", "能裁决的门户服务名（空 = 关闭第二层，非白名单直接按未通过返回）")
	ttl := fs.Duration("review-ttl", 60*time.Second, "一条待审命令最多挂多久（必须与 shell 的 approval.timeout_ms 对齐，否则用户批准的是已放弃等待的命令）")
	maxPending := fs.Int("max-pending", 32, "同时挂起的待审上限（满了按未通过返回，不排队）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, text, err := newEngine(*path)
	if err != nil {
		return err
	}
	s, err := server.New(server.Config{Name: *name, Listen: *addr, Center: *center, Engine: e, PolicyJSON: text, Logger: log.Default(),
		Portal: *portal, ReviewTTL: *ttl, MaxPending: *maxPending,
		EnrollFile: *enrollFile, KeyFile: *keyFile, AuthMode: *authMode})
	if err != nil {
		return err
	}
	if err := s.Start(ctx); err != nil {
		return err
	}
	defer s.Shutdown()
	if *portal == "" {
		log.Printf("approval 已就绪 %s；第一层，PowerShell；第二层关闭（-portal 为空）", s.WsURL())
	} else {
		log.Printf("approval 已就绪 %s；第一层 + 第二层（挂起等门户 %s 裁决，TTL %s）", s.WsURL(), *portal, *ttl)
	}
	<-ctx.Done()
	return nil
}

func inspect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	command := fs.String("command", "", "只分析这条命令，绝不执行")
	dir := fs.String("work-dir", ".", "假定执行目录")
	path := fs.String("policy", "", "JSON 规则包")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, _, err := newEngine(*path)
	if err != nil {
		return err
	}
	exe, err := analysis.FindPowerShell()
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	result, err := e.Evaluate(ctx, protocol.CommandApprovalRequest{Version: 1, ItemID: protocol.NewID(), Plan: protocol.ExecutionPlan{
		Version: 1, Command: *command, WorkDir: abs, ShellPath: exe, Args: protocol.PowerShellArgs(), Dialect: "powershell",
		Platform: runtime.GOOS, Profile: protocol.PowerShellProfile, TimeoutMS: 300000, MaxOutputBytes: 256 << 10,
	}})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(result)
}

func send(parent context.Context, args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	command := fs.String("command", "", "提交给 shell 的命令（通过后真实执行）")
	dir := fs.String("work-dir", "", "执行目录，默认 shell 根目录")
	center := fs.String("center", "ws://127.0.0.1:9000/spv2", "设置中心")
	enrollFile := fs.String("enroll", "", "注册令牌文件（引导生成的 data/bootstrap/"+sendServiceName+".token；留空 = 不带令牌，strict 中心会拒绝注册）")
	keyFile := fs.String("key", "", "签名密钥文件（留空 = data/keys/"+sendServiceName+".key；- = 只放内存）")
	authMode := fs.String("auth-mode", "", "入站连接认证口径：strict / off（留空 = 默认 strict；off 仅供本地调试）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 6*time.Minute)
	defer cancel()
	results := make(chan protocol.AsyncResultPayload, 16)
	c := service.New(service.Config{
		Name: sendServiceName, Listen: "127.0.0.1:0", Center: *center,
		Description: "命令提交与反馈观察客户端；不是真实 LLM",
		EnrollFile:  *enrollFile, KeyFile: *keyFile, AuthMode: *authMode,
	})
	c.HandleNative(spv2.Method{Name: "report_result", Shape: spv2.ShapeCall}, func(_ context.Context, call *spv2.Call) error {
		var r protocol.AsyncResultPayload
		if err := protocol.DecodeRaw(call.Frame.Body, &r); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		select {
		case results <- r:
			return call.Reply(map[string]string{"status": "accepted"})
		default:
			return call.ReplyError(spv2.CodeResourceExhausted, "反馈队列已满", false, nil)
		}
	})
	if err := c.Start(ctx); err != nil {
		return err
	}
	defer c.Shutdown()
	raw, err := c.Call(ctx, "shell", "run", protocol.ShellRunPayload{Command: *command, WorkDir: *dir}, protocol.NewID())
	if err != nil {
		return err
	}
	var accepted protocol.ShellRunResult
	if err := protocol.DecodeRaw(raw, &accepted); err != nil {
		return err
	}
	fmt.Printf("已受理 item=%s；正在等待审批和执行反馈\n", accepted.ItemID)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r := <-results:
			if r.ItemID != accepted.ItemID {
				continue
			}
			fmt.Printf("[%s] %s\n", r.Phase, r.Text)
			if r.Final {
				return nil
			}
		}
	}
}
