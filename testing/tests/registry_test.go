package tests

// 设置中心名册的当前形态：session 与 experience 各自注册（不再经门面代注册），
// 门面 memory 在删除之前也仍在名册里。三者是彼此独立的进程，各有自己的名片。

import (
	"testing"
	"time"
)

func TestMemoryRegistryIncludesSessionExperienceAndFacade(t *testing.T) {
	sc := startStubCenter(t)
	_ = startMemory(t, sc.URL(), 12)

	// 注册是子进程启动后异步发生的：等到名册出现，避免用 sleep 猜时序。
	obs := dialSPV2(t, sc.URL())
	for _, name := range []string{"session", "experience", "memory"} {
		waitRosterHas(t, obs, name, 15*time.Second)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, name := range []string{"session", "experience", "memory"} {
		card, ok := sc.cards[name]
		if !ok {
			t.Fatalf("名册应包含 %s（三服务各自注册）: %+v", name, sc.cards)
		}
		if card.Name != name {
			t.Fatalf("名册里 %s 的名片自报名 %q", name, card.Name)
		}
	}
}
