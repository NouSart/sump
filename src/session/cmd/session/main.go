// session 服务独立进程入口。
// 向设置中心注册，同伴地址一律取自名册；不再使用 Standalone 模式。
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"

	"github.com/NouSart/sump/session"
	"github.com/NouSart/sump/session/store"
)

func main() {
	name := flag.String("name", "session", "服务名")
	addr := flag.String("addr", "127.0.0.1:9311", "监听地址")
	center := flag.String("center", "ws://127.0.0.1:9000/spv2", "设置中心 WS 地址")
	db := flag.String("db", "data/memory.db", "会话库（私有）路径")
	_ = flag.String("shared-db", "", "共享经验库路径（session 不打开它；保留参数兼容旧脚本）")
	history := flag.Int("history", 12, "context_base 返回的最近消息条数")
	snapshotTotal := flag.Int64("snapshot-total", store.DefaultSnapshotTotalLimit,
		"已存上下文快照总量上限（字节，按 gzip 后的 payload 累加）")
	flag.Parse()

	logger := log.New(os.Stdout, "[session] ", log.LstdFlags|log.Lmicroseconds)

	st, err := store.Open(*db, store.WithSnapshotTotalLimit(*snapshotTotal))
	if err != nil {
		logger.Fatalf("打开会话库失败: %v", err)
	}
	defer st.Close()

	// 入口名对齐：门户注册的服务名是 frontend，旧版门户把会话 entry 写死成 web。
	// 存量行在这里一次性订正（幂等：没有匹配行就什么都不做），否则门户按入口隔离
	// 读不到自己建的历史会话。
	if n, err := st.MigrateLegacyPortalEntry(); err != nil {
		logger.Fatalf("订正遗留会话入口失败: %v", err)
	} else if n > 0 {
		logger.Printf("会话入口订正：%d 条遗留会话的 entry 由 %q 改为 %q", n, store.LegacyPortalEntry, store.PortalEntry)
	}

	s := session.New(session.Config{
		Name: *name, Listen: *addr, Center: *center,
		Store:        st,
		HistoryLimit: *history,
		DBPath:       *db,
		Logger:       logger,
	}, logger)
	// owner 客户端要拿本服务骨架做出站一跳（按服务名解析），所以在 New 之后注入。
	s.SetOwnerClient(session.NewSPv2OwnerClient(s.Service))

	if err := s.Start(context.Background()); err != nil {
		logger.Fatalf("启动失败: %v", err)
	}
	defer s.Shutdown()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	logger.Println("退出")
}
