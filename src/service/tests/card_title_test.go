package tests

// 名册名片的展示名（title）在骨架的注册路径上原样透传（第 4 条防退化硬约束）：
//   - 出方向：Config 里声明的 Title 进注册载荷，中心名片与广播回来的名册都保留它；
//   - 入方向：中心广播进来的名片带 title，骨架名册原样可见。
//
// 核心服务（session / experience）就靠这一项渲染「入口怎么显示给人看」，
// 所以它必须是名片上的公开事实，而不是各服务各自写死的一张翻译表。

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
)

// rosterTitle 返回骨架名册里某个服务的展示名（找不到返回 ok=false）。
func rosterTitle(s *service.Service, name string) (string, bool) {
	for _, card := range s.Roster() {
		if card.Name == name {
			return card.Title, true
		}
	}
	return "", false
}

// TestRegisterCarriesCardTitle 骨架注册路径的往返：Config.Title → 注册载荷 → 名片 → 名册。
func TestRegisterCarriesCardTitle(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name:              "svc-title",
		Title:             "示例服务",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            log.New(os.Stdout, "[svc-title] ", log.LstdFlags),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	t.Cleanup(s.Shutdown)

	// 出方向 1：注册载荷带上了 Config 里声明的 title。
	regs := sc.Registers()
	if len(regs) == 0 {
		t.Fatal("骨架没有向设置中心注册")
	}
	if regs[0].Title != "示例服务" {
		t.Fatalf("注册载荷 title = %q，期望 %q", regs[0].Title, "示例服务")
	}

	// 出方向 2：中心落下的名片（注册载荷的 Card()）保留 title。
	sc.mu.Lock()
	card, ok := sc.cards["svc-title"]
	sc.mu.Unlock()
	if !ok {
		t.Fatal("中心没收到 svc-title 的名片")
	}
	if card.Title != "示例服务" {
		t.Fatalf("中心名片 title = %q，期望 %q", card.Title, "示例服务")
	}

	// 出方向 3：中心广播回来的名册也带着它（名册是各服务渲染入口名的唯一来源）。
	waitRosterHas(t, s, "svc-title")
	if title, _ := rosterTitle(s, "svc-title"); title != "示例服务" {
		t.Fatalf("骨架名册里自己的 title = %q，期望 %q", title, "示例服务")
	}

	// 入方向：中心广播一张带 title 的对端名片，骨架名册原样看得见。
	sc.PutCard(protocol.ServiceCard{Name: "peer-title", Addr: "ws://127.0.0.1:1/spv2", Title: "对端展示名"})
	waitRosterHas(t, s, "peer-title")
	if title, _ := rosterTitle(s, "peer-title"); title != "对端展示名" {
		t.Fatalf("骨架名册里对端 title = %q，期望 %q", title, "对端展示名")
	}
}

// TestCardTitleAbsentStaysAbsent 没声明 title 的服务在名册里就是空串——
// 渲染侧据此回退为原样显示服务名，而不是凭空编一个名字。
func TestCardTitleAbsentStaysAbsent(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{
		Name:              "svc-no-title",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            log.New(os.Stdout, "[svc-no-title] ", log.LstdFlags),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	t.Cleanup(s.Shutdown)

	waitRosterHas(t, s, "svc-no-title")
	if title, ok := rosterTitle(s, "svc-no-title"); !ok || title != "" {
		t.Fatalf("没声明 title 的服务在名册里应是空串，实际 ok=%v title=%q", ok, title)
	}
}
