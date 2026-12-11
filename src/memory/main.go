// memory 门面进程入口。
// 本模块已收缩为只含 facade 的模块：session 与 experience 已迁出为独立服务，
// 本进程只负责 method 注册（来源是对端 card）、转发、context 组合、设置/健康/指标聚合。
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"

	"github.com/NouSart/sump/memory/facade"
)

func main() {
	name := flag.String("name", "memory", "服务名")
	addr := flag.String("addr", "127.0.0.1:9201", "监听地址")
	center := flag.String("center", "ws://127.0.0.1:9000/spv2", "设置中心 WS 地址")
	peers := flag.String("peers", "", "内部对端，逗号分隔：session=ws://...,experience=ws://...")
	flag.Parse()

	logger := log.New(os.Stdout, "[memory] ", log.LstdFlags|log.Lmicroseconds)
	s := facade.New(facade.Config{
		Name: *name, Listen: *addr, Center: *center,
		Peers:  parsePeers(*peers),
		Logger: logger,
	}, logger)
	if err := s.Start(context.Background()); err != nil {
		logger.Fatalf("启动失敗: %v", err)
	}
	defer s.Shutdown()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	logger.Println("退出")
}

func parsePeers(v string) map[string]string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	out := map[string]string{}
	for _, item := range strings.Split(v, ",") {
		name, addr, ok := strings.Cut(strings.TrimSpace(item), "=")
		if ok && name != "" && addr != "" {
			out[name] = addr
		}
	}
	return out
}
