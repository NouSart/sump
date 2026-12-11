// experience 设置项测试（本域 8 项：5 个注入/语义键 + 2 个共享目录键 + 只读的共享库路径）：
//   - 声明随名片上报；configure 下发即时生效；
//   - 四个预算键的**行为级**验证：core_limit / core_max_chars / rel_limit / rel_max_chars；
//   - 非法值、未声明键与只读项被拒，保持旧值。
//
// 注：context.history_limit 与会话库路径 db 属于 session（基座在这里之外），不在本服务名片里。
package tests

import (
	"strings"
	"testing"
	"time"

	experiencepayloads "github.com/NouSart/sump/experience/payloads"
	"github.com/NouSart/sump/protocol"
)

// TestSettingsLive 验证：名片只声明本域 8 项；configure 合法值即时生效；
// 非法值与未声明键被拒且保持旧值。
func TestSettingsLive(t *testing.T) {
	sc := startStubCenter(t)
	srv := startExperience(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())

	declared := sc.DeclaredSettings("experience")
	want := []struct{ key, def string }{
		{"context.core_limit", "3"},
		{"context.core_max_chars", "400"},
		{"context.rel_limit", "5"},
		{"context.rel_max_chars", "800"},
		{"context.embedding", "embedding"},
		{"share.sessions_limit", "5"},
		{"share.digest_chars", "120"},
		{"shared_db", "test-experience.db"},
	}
	if len(declared) != len(want) {
		t.Fatalf("名片应声明 %d 个设置项: %+v", len(want), declared)
	}
	for i, w := range want {
		if declared[i].Key != w.key || declared[i].Default != w.def {
			t.Fatalf("第 %d 项声明不符: got %+v want %s=%s", i, declared[i], w.key, w.def)
		}
	}
	for _, it := range declared {
		// 只有共享库路径是只读项（库身份，运行中换库不做）。
		if (it.Key == "shared_db") != it.ReadOnly {
			t.Fatalf("%s 的只读标记不符: %+v", it.Key, it)
		}
	}

	// 非法值 / 未声明键：拒绝且保持旧值。
	bad := pushConfigure(t, srv.WsURL(), protocol.ConfigurePayload{Key: "context.core_limit", Value: "-1"})
	if bad.OK || !strings.Contains(bad.Error, "≥0") {
		t.Fatalf("非法值应被拒绝: %+v", bad)
	}
	ghost := pushConfigure(t, srv.WsURL(), protocol.ConfigurePayload{Key: "ghost", Value: "1"})
	if ghost.OK {
		t.Fatalf("未声明键应被拒绝: %+v", ghost)
	}
	if !strings.Contains(ghost.Error, "ghost") && !strings.Contains(ghost.Error, "不负责") {
		t.Fatalf("未声明键的拒绝应指明键: %+v", ghost)
	}

	// 只读项：改动被明确拒绝（启动参数带起来的，换它要重启）。
	if ro := pushConfigure(t, srv.WsURL(), protocol.ConfigurePayload{Key: "shared_db", Value: "改我试试"}); ro.OK || !strings.Contains(ro.Error, "只读") {
		t.Fatalf("只读项应被拒绝: %+v", ro)
	}

	// context.embedding 热改：换成另一个名字的服务 → 语义召回真的改叫新服务（行为断言，
	// 不是只读 SettingValue）。
	embB := startStubEmbeddingNamed(t, sc, "embedding-b")
	remember(t, caller, srv, "偏好", "爱吃苹果")
	waitRosterName(t, srv, "embedding-b")
	if emb := pushConfigure(t, srv.WsURL(), protocol.ConfigurePayload{Key: "context.embedding", Value: "embedding-b", Default: "embedding", Overridden: true}); !emb.OK {
		t.Fatalf("context.embedding 应可热改: %+v", emb)
	}
	if v := srv.SettingValue("context.embedding"); v != "embedding-b" {
		t.Fatalf("生效值应为 embedding-b，实际 %q", v)
	}
	injectSections(t, caller, srv, "settings", "苹果偏好") // 触发一次召回（内部会向 embedding 发 embed）
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(embB.Requests()) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(embB.Requests()) == 0 {
		t.Fatal("热改后新 embedding 服务应收到 embed 请求")
	}

	// 空值 = 关闭语义召回（静默回落 bigram），改回默认再验一次：不再发 embed 请求。
	before := len(embB.Requests())
	if emb := pushConfigure(t, srv.WsURL(), protocol.ConfigurePayload{Key: "context.embedding", Value: ""}); !emb.OK {
		t.Fatalf("清空 embedding 名应被接受: %+v", emb)
	}
	if v := srv.SettingValue("context.embedding"); v != "" {
		t.Fatalf("清空后生效值应为空，实际 %q", v)
	}
	injectSections(t, caller, srv, "settings", "苹果偏好")
	time.Sleep(300 * time.Millisecond)
	if after := len(embB.Requests()); after != before {
		t.Fatalf("关掉 embedding 后不该再发 embed 请求: %d → %d", before, after)
	}
}

// TestRecallBudgetsLive 行为级验证四个预算键（cumulative 顺序执行，各步显式断言：
// core_limit=1 条数截断 → rel_limit=1 条数截断 → rel_max_chars=1 相关节整体排除 →
// core_max_chars=1 核心节整体排除）。
func TestRecallBudgetsLive(t *testing.T) {
	sc := startStubCenter(t)
	srv := startExperience(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())

	// 预置：两条核心（priority 2 / 1）+ 两条命中查询词「苹果」的相关条目（同分 → 新近优先）。
	for _, p := range []experiencepayloads.RememberPayload{
		{Kind: "身份", Content: "核心甲高优", Priority: 2},
		{Kind: "身份", Content: "核心乙低优", Priority: 1},
		{Kind: "偏好", Content: "爱吃苹果"},
		{Kind: "偏好", Content: "苹果派好吃"},
	} {
		if rp := caller.call(t, srv.WsURL(), "remember", p); !rp.OK {
			t.Fatalf("remember 失败: %s", rp.Error)
		}
	}

	steps := []struct {
		key, value string
		want       []string // 记忆块中必须出现
		notWant    []string // 记忆块中必须不出现
	}{
		// core_limit=1：核心节只留优先级最高那条；相关节不受影响（两条都在）。
		{"context.core_limit", "1",
			[]string{"核心甲高优", "苹果派好吃", "爱吃苹果"},
			[]string{"核心乙低优"}},
		// rel_limit=1：相关节只留新近那条（「苹果派好吃」后写入，ID 更大）。
		{"context.rel_limit", "1",
			[]string{"核心甲高优", "苹果派好吃"},
			[]string{"核心乙低优", "爱吃苹果"}},
		// rel_max_chars=1：预算小于任何条目 → 相关节整体排除。
		{"context.rel_max_chars", "1",
			[]string{"核心甲高优"},
			[]string{"核心乙低优", "苹果派好吃", "爱吃苹果"}},
		// core_max_chars=1：核心节整体排除；核心条目也不因预算溢出而漏进相关节（不命中查询词）。
		{"context.core_max_chars", "1",
			nil,
			[]string{"核心甲高优", "核心乙低优", "苹果派好吃", "爱吃苹果"}},
	}
	for _, step := range steps {
		if rp := pushConfigure(t, srv.WsURL(), protocol.ConfigurePayload{Key: step.key, Value: step.value, Default: "x", Overridden: true}); !rp.OK {
			t.Fatalf("%s=%s 下发失败: %s", step.key, step.value, rp.Error)
		}
		block := sectionText(injectSections(t, caller, srv, "budget", "苹果"))
		for _, want := range step.want {
			if !strings.Contains(block, want) {
				t.Fatalf("%s=%s：记忆块缺 %q\n%s", step.key, step.value, want, block)
			}
		}
		for _, notWant := range step.notWant {
			if strings.Contains(block, notWant) {
				t.Fatalf("%s=%s：记忆块不应含 %q\n%s", step.key, step.value, notWant, block)
			}
		}
	}
}

// 改名不是兼容层：旧 recall.* 键必须被明确拒绝（不能悄悄还能用）。
func TestLegacyRecallSettingKeysRejected(t *testing.T) {
	sc := startStubCenter(t)
	srv := startExperience(t, sc.URL(), 12)
	legacy := []string{
		"recall.history_limit", "recall.core_limit", "recall.core_max_chars",
		"recall.rel_limit", "recall.rel_max_chars", "recall.embedding",
	}
	for _, key := range legacy {
		rp := pushConfigure(t, srv.WsURL(), protocol.ConfigurePayload{Key: key, Value: "1"})
		if rp.OK {
			t.Fatalf("旧键 %s 应被拒绝（改名不是兼容层）", key)
		}
	}
	// 新键可用。
	if rp := pushConfigure(t, srv.WsURL(), protocol.ConfigurePayload{Key: "context.core_limit", Value: "1"}); !rp.OK {
		t.Fatalf("context.core_limit 应可下发: %s", rp.Error)
	}
}
