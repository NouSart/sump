package tests

// 运行时不变量：名册里每个条目的 methods 名称集合，必须等于对它 hello 取回的卡上
// methods 名称集合；且每个 method 的 input/output 都是非空对象 Schema。
// 起真进程（settings-center + timer + shell），不依赖替身卡片。

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func sortedMethodNames(methods []spv2.Method) []string {
	names := make([]string, 0, len(methods))
	for _, m := range methods {
		names = append(names, m.Name)
	}
	sort.Strings(names)
	return names
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRosterMethodsMatchHelloCards(t *testing.T) {
	scBin := buildService(t, "github.com/NouSart/sump/settings-center")
	timerBin := buildServiceNamed(t, "github.com/NouSart/sump/timer", "sump-timer")
	shellBin := buildServiceNamed(t, "github.com/NouSart/sump/shell", "sump-shell")

	scPort := freePort(t)
	timerPort := freePort(t)
	shellPort := freePort(t)
	centerURL := spv2URL(scPort)

	startProc(t, scBin, "-addr", fmt.Sprintf("127.0.0.1:%d", scPort), "-settings", "")
	waitWSReady(t, centerURL, 60*time.Second)

	// 两个用骨架的服务：一个带异步工具（timer），一个带长命令（shell）。
	startProc(t, timerBin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", timerPort),
		"-center", centerURL,
		"-portal", "", // 本用例不验快照推送
	)
	startProc(t, shellBin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", shellPort),
		"-center", centerURL,
		"-root", t.TempDir(),
	)

	obs := dialSPV2(t, centerURL)
	waitRosterHas(t, obs, "timer", 60*time.Second)
	waitRosterHas(t, obs, "shell", 60*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rp := callJump(t, obs, "settings-center", "roster", nil, ctx)
	if !rp.OK {
		t.Fatalf("拉取名册失败: %s", rp.Error)
	}
	var roster protocol.RosterPayload
	if err := protocol.DecodeRaw(rp.Data, &roster); err != nil {
		t.Fatal(err)
	}

	wantServices := map[string]bool{"settings-center": true, "timer": true, "shell": true}
	checked := 0
	for _, card := range roster.Services {
		if !wantServices[card.Name] {
			continue
		}
		checked++
		if len(card.Methods) == 0 {
			t.Fatalf("名册条目 %s 没有 methods", card.Name)
		}

		// 拿 hello 卡对比：名册与 hello 必须来自同一份声明。
		hc := dialSPV2(t, card.Addr)
		hello, err := hc.Hello(ctx, spv2.ServiceRef("e2e-methods-observer"), spv2.ServiceRef(card.Name))
		if err != nil {
			t.Fatalf("%s: hello 取卡失败: %v", card.Name, err)
		}
		rosterNames, helloNames := sortedMethodNames(card.Methods), sortedMethodNames(hello.Methods)
		if !sameStrings(rosterNames, helloNames) {
			t.Fatalf("%s: 名册 methods 与 hello 卡不一致:\n roster = %v\n  hello = %v",
				card.Name, rosterNames, helloNames)
		}
		// 工具 / 长任务 / 批量标志也必须与 hello 卡一致（同一份声明，不因注册线丢标志）。
		helloByName := make(map[string]spv2.Method, len(hello.Methods))
		for _, m := range hello.Methods {
			helloByName[m.Name] = m
		}
		for _, m := range card.Methods {
			hm, ok := helloByName[m.Name]
			if !ok {
				continue // 名称集合已整体比对过
			}
			if m.Tool != hm.Tool || m.LongRunning != hm.LongRunning || m.Batchable != hm.Batchable {
				t.Errorf("%s.%s: 名册上的标志与 hello 卡不一致（roster tool=%v long_running=%v batchable=%v，hello tool=%v long_running=%v batchable=%v）",
					card.Name, m.Name, m.Tool, m.LongRunning, m.Batchable, hm.Tool, hm.LongRunning, hm.Batchable)
			}
		}
		for _, m := range card.Methods {
			if len(m.Input) == 0 || len(m.Output) == 0 {
				t.Errorf("%s.%s: input/output 必须是非空对象 Schema（input=%d bytes, output=%d bytes）",
					card.Name, m.Name, len(m.Input), len(m.Output))
			}
		}
	}
	if checked != len(wantServices) {
		t.Fatalf("名册里只找到 %d/%d 个预期服务: %+v", checked, len(wantServices), roster.Services)
	}
}
