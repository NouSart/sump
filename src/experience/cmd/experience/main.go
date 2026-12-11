// experience 服务独立进程入口。
// 向设置中心注册，同伴地址一律取自名册；不再使用 Standalone 模式。
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/NouSart/sump/experience"
	"github.com/NouSart/sump/experience/shared"
)

func main() {
	name := flag.String("name", "experience", "服务名")
	addr := flag.String("addr", "127.0.0.1:9312", "监听地址")
	center := flag.String("center", "ws://127.0.0.1:9000/spv2", "设置中心 WS 地址")
	db := flag.String("db", "data/memory.db", "会话库路径（experience 不打开它，只用于推断共享库默认路径）")
	sharedDB := flag.String("shared-db", "", "共享经验库路径（空 = 与会话库同目录的 experience.db）")
	embedding := flag.String("embedding", "embedding", "embedding 服务名")
	flag.Parse()

	logger := log.New(os.Stdout, "[experience] ", log.LstdFlags|log.Lmicroseconds)

	sharedPath := *sharedDB
	if sharedPath == "" {
		sharedPath = filepath.Join(filepath.Dir(*db), "experience.db")
	}

	sh, err := shared.Open(sharedPath, time.Now())
	if err != nil {
		logger.Fatalf("打开共享经验库: %v", err)
	}
	defer sh.Close()

	s := experience.New(experience.Config{
		Name:       *name,
		Listen:     *addr,
		Center:     *center,
		Shared:     sh,
		Embedding:  *embedding,
		SharedPath: sharedPath,
		Logger:     logger,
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
