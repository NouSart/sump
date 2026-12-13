// settings-center：SUMP v2 的设置中心服务（第一批）。
// 职责：服务注册 · 全局信息分发 · 设置与调度（见 docs/concepts/architecture.md）。
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/NouSart/sump/settings-center/bootstrap"
	"github.com/NouSart/sump/settings-center/server"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9000", "监听地址（host:port）")
	settingsPath := flag.String("settings", "data/settings.json", "设置覆盖值文件路径（空 = 不落盘）")
	dataDir := flag.String("data", "data", "数据目录（引导材料落在这里的 bootstrap/ 下）")
	keyFile := flag.String("key", "", "设置中心自己的 Ed25519 私钥种子文件（空 = <data>/keys/settings-center.key；- = 只放内存）")
	hb := flag.Duration("hb", 15*time.Second, "心跳间隔预期（服务未声明心跳时用于离线判定）")
	sweep := flag.Duration("sweep", 5*time.Second, "离线扫描间隔")
	authMode := flag.String("auth-mode", server.DefaultAuthMode, "注册鉴权模式：strict（校验注册令牌，默认）/ off（仅供本地调试；启动日志会警告）")
	bootstrapMode := flag.Bool("bootstrap", false, "只生成引导材料（幂等；不启动服务）后退出")
	services := flag.String("services", "", "引导时需要的服务名（逗号分隔；已登记的保留，新名字追加）")
	portals := flag.String("portal", "", "引导时登记为门户的服务名（逗号分隔；显式传了就以它为准，未列出的名字标为非门户）")
	flag.Parse()

	// 只有显式传了 -portal 才重写门户标记：否则重复执行时沿用清单里的标记（幂等）。
	portalSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "portal" {
			portalSet = true
		}
	})

	logger := log.New(os.Stdout, "[settings-center] ", log.LstdFlags|log.Lmicroseconds)

	if *bootstrapMode {
		if err := runBootstrap(*dataDir, *services, *portals, portalSet); err != nil {
			logger.Fatalf("引导失败: %v", err)
		}
		return
	}

	s, err := server.Start(server.Config{
		Addr:           *addr,
		SettingsPath:   *settingsPath,
		AuthMode:       *authMode,
		EnrollmentPath: bootstrap.ManifestPath(*dataDir),
		KeyFile:        centerKeyFile(*dataDir, *keyFile),
		Heartbeat:      *hb,
		Sweep:          *sweep,
	}, logger)
	if err != nil {
		logger.Fatalf("启动失败: %v", err)
	}
	defer func() { _ = s.Shutdown() }()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	logger.Println("退出")
}

// centerKeyFile 决定设置中心的签名密钥文件：-key 优先（含 "-" 只放内存），
// 空则落在数据目录的 keys/ 下（与骨架 data/keys/<服务名>.key 的约定一致）。
func centerKeyFile(dataDir, keyFlag string) string {
	if keyFlag != "" {
		return keyFlag
	}
	return filepath.Join(dataDir, "keys", "settings-center.key")
}

// runBootstrap 以幂等方式生成引导材料并打印各文件的绝对路径。
// 已存在的令牌与清单条目一律复用；新服务名追加；门户标记按 -portal 的显式与否决定。
func runBootstrap(dataDir, servicesCSV, portalsCSV string, portalSet bool) error {
	res, err := bootstrap.Ensure(bootstrap.Options{
		DataDir:   dataDir,
		Services:  splitCSV(servicesCSV),
		Portals:   splitCSV(portalsCSV),
		PortalSet: portalSet,
	})
	if err != nil {
		return err
	}
	fmt.Println("引导材料就绪（已存在的一律复用，不覆盖）：")
	fmt.Printf("  注册令牌清单（服务名 → 令牌哈希 + 门户标记）: %s\n", absOrSelf(res.ManifestPath))
	fmt.Println("  各服务的注册令牌（启动时用 -enroll <文件> 指定）:")
	names := make([]string, 0, len(res.TokenPaths))
	for name := range res.TokenPaths {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Printf("    %-12s %s\n", name, absOrSelf(res.TokenPaths[name]))
	}
	fmt.Printf("  主人令牌（门户登录用）: %s\n", absOrSelf(res.OwnerTokenPath))
	fmt.Printf("  门户（可以替自己的主体签发能力令牌）: %s\n", listOrNone(res.Portals))
	if res.PortalsWritten {
		fmt.Println("  本次按 -portal 重写了门户标记：未列出的名字已标为非门户（重复执行以最新一次为准）")
	}
	if len(res.UnknownPortals) > 0 {
		fmt.Printf("  提示: 这些名字不在引导清单里，门户标记未生效: %s\n", listOrNone(res.UnknownPortals))
	}
	owner := "复用"
	if res.OwnerCreated {
		owner = "已生成"
	}
	fmt.Printf("  本次：新增 %s；复用 %s；补登记 %s；重发 %s；主人令牌%s\n",
		listOrNone(res.Created), listOrNone(res.Reused), listOrNone(res.Recovered), listOrNone(res.Regenerated), owner)
	if res.PermissionNote != "" {
		fmt.Printf("  权限提示: %s\n", res.PermissionNote)
	}
	return nil
}

// splitCSV 解析 -services：逗号分隔、去空白、忽略空项。
func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func listOrNone(names []string) string {
	if len(names) == 0 {
		return "无"
	}
	return strings.Join(names, ", ")
}

func absOrSelf(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}
