// qq：SUMP v2 的 QQ 接入服务（私聊 + 群聊）。
// NapCat（OneBot 11）正向 WS → message 任务链（带来源标注）；deliver → 发回 QQ。
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"

	"github.com/NouSart/sump/qq/server"
)

func main() {
	name := flag.String("name", "qq", "服务名")
	addr := flag.String("addr", "127.0.0.1:9301", "监听地址（host:port）")
	center := flag.String("center", "ws://127.0.0.1:9000/spv2", "设置中心 WS 地址")
	enrollFile := flag.String("enroll", "", "注册令牌文件（引导生成的 data/bootstrap/<服务名>.token；留空 = 不带令牌；指定了但读不到 → 启动失败）")
	keyFile := flag.String("key", "", "签名密钥文件（留空 = data/keys/<服务名>.key；- = 只放内存）")
	authMode := flag.String("auth-mode", "", "入站连接认证口径：strict / off（留空 = strict；off 仅供本地调试，不可对外暴露）")
	napcatURL := flag.String("napcat", "ws://127.0.0.1:3000", "NapCat 正向 WS 地址（默认端口 3000）")
	napcatToken := flag.String("napcat-token", os.Getenv("SUMP_NAPCAT_TOKEN"), "NapCat access_token（取环境变量 SUMP_NAPCAT_TOKEN；也能在面板里填，由本服务存进 data/qq-secret.json）")
	owner := flag.String("owner", "", "主人 QQ（唯一授权私聊用户；留空则拒绝所有私聊）")
	reasoner := flag.String("reasoner", "reasoner", "任务跳转目标（reasoner 服务名）")
	images := flag.String("images", "images", "图片服务名")
	files := flag.String("files", "files", "文件服务名（设置中心 files 可热改）")
	session := flag.String("session", "session", "会话服务名（群消息只记录时直连它）")
	groupMode := flag.String("group-mode", "judge", "群聊策略：observe（只记录）/ mention（仅@）/ judge（每条都进上下文，由模型判断说不说）")
	secretFile := flag.String("secret-file", "", "秘密文件路径（空 = data/<服务名>-secret.json；\"-\" = 不落盘）")
	flag.Parse()

	logger := log.New(os.Stdout, "[qq] ", log.LstdFlags|log.Lmicroseconds)

	s := server.New(server.Config{
		Name:        *name,
		Listen:      *addr,
		Center:      *center,
		NapCatURL:   *napcatURL,
		NapCatToken: *napcatToken,
		Owner:       *owner,
		Reasoner:    *reasoner,
		Images:      *images,
		Files:       *files,
		Session:     *session,
		GroupMode:   *groupMode,
		SecretFile:  *secretFile,
		EnrollFile:  *enrollFile,
		KeyFile:     *keyFile,
		AuthMode:    *authMode,
	}, logger)
	if err := s.Start(context.Background()); err != nil {
		logger.Fatalf("启动失败: %v", err)
	}
	defer s.Shutdown()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	logger.Println("退出")
}
