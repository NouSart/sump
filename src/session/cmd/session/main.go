// session 服务独立进程入口。
// 向设置中心注册，同伴地址一律取自名册。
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
	if len(os.Args) > 1 && os.Args[1] == "trace" {
		if err := trace(context.Background(), os.Args[2:], os.Stdout); err != nil {
			log.New(os.Stderr, "", 0).Print(err)
			os.Exit(1)
		}
		return
	}
	name := flag.String("name", "session", "服务名")
	addr := flag.String("addr", "127.0.0.1:9311", "监听地址")
	center := flag.String("center", "ws://127.0.0.1:9000/spv2", "设置中心 WS 地址")
	enrollFile := flag.String("enroll", "", "注册令牌文件（引导生成的 data/bootstrap/<服务名>.token；留空 = 不带令牌；指定了但读不到 → 启动失败）")
	keyFile := flag.String("key", "", "签名密钥文件（留空 = data/keys/<服务名>.key；- = 只放内存）")
	authMode := flag.String("auth-mode", "", "入站连接认证口径：strict / off（留空 = 骨架默认 strict；off 仅供本地调试）")
	db := flag.String("db", "data/memory.db", "会话库（私有）路径")
	_ = flag.String("shared-db", "", "共享经验库路径（session 不打开它；保留参数兼容旧脚本）")
	history := flag.Int("history", 12, "context 返回的最近消息条数")
	snapshotTotal := flag.Int64("snapshot-total", store.DefaultSnapshotTotalLimit,
		"已存上下文快照总量上限（字节，按 gzip 后的 payload 累加）")
	flag.Parse()

	logger := log.New(os.Stdout, "[session] ", log.LstdFlags|log.Lmicroseconds)

	st, err := store.Open(*db, store.WithSnapshotTotalLimit(*snapshotTotal))
	if err != nil {
		logger.Fatalf("打开会话库失败: %v", err)
	}
	defer st.Close()

	// 门户命名空间统一：门户注册的服务名是 frontend，会话号前缀必须等于调用方服务名。
	// 旧版门户默认会话号写死成 web:private:owner、entry 也写死成 web；存量数据在这里
	// 一次性迁移（同一事务、幂等：没有匹配行就什么都不做），否则已有会话读得到、
	// 但全新安装的门户开不出自己的默认会话。
	mig, err := st.MigrateLegacyPortal()
	if err != nil {
		logger.Fatalf("门户会话迁移失败: %v", err)
	}
	switch {
	case mig.Conflict:
		logger.Printf("默认会话迁移：新旧两个默认会话（%q 与 %q）同时存在，保留两条、不改名，只把旧的 entry 订正为 %q",
			store.LegacyPortalConversationID, store.PortalConversationID, store.PortalEntry)
	case mig.Renamed:
		logger.Printf("默认会话改名：%q → %q（conversations %d 行、messages %d 行、tasks %d 行、memory_staging %d 行、seq_counters %d 行，共 %d 行）",
			store.LegacyPortalConversationID, store.PortalConversationID,
			mig.Rows.Conversations, mig.Rows.Messages, mig.Rows.Tasks, mig.Rows.MemoryStaging, mig.Rows.SeqCounters, mig.Rows.Total())
	}
	if mig.EntryFixed > 0 {
		logger.Printf("会话入口订正：%d 条遗留会话的 entry 由 %q 改为 %q", mig.EntryFixed, store.LegacyPortalEntry, store.PortalEntry)
	}

	s := session.New(session.Config{
		Name: *name, Listen: *addr, Center: *center,
		Store:        st,
		HistoryLimit: *history,
		DBPath:       *db,
		Logger:       logger,
		EnrollFile:   *enrollFile,
		KeyFile:      *keyFile,
		AuthMode:     *authMode,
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
