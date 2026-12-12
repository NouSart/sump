package tests

// 名册契约（WP-1.2d）：动作的唯一声明是注册名片里的 Methods。
//
// 迁移前手写的 5 条（HEAD d80fe83 的 src/reasoner/server/server.go）原样抄在
// legacyReasonerMethods 里作为显式期望：动作名、tool / long_running / batchable 必须
// 逐条相同，输入 / 输出散文（现在只剩 Schema 顶层 description 这一个家）也必须一致。
// 名片还会覆盖两个入站 method（report_result / user_hold）与骨架控制面
// （configure / hello / health / metrics）——零暗门是预期的，它们**不是模型工具**，
// 模型可见工具集不因迁移改变。

import (
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// legacyMethodSpec 是迁移前手写清单里的一条（值一字未改），只作为本测试的期望。
type legacyMethodSpec struct {
	Name        string
	Tool        bool
	LongRunning bool
	Batchable   bool
	Input       string
	Output      string
}

var legacyReasonerMethods = []legacyMethodSpec{
	{
		Name: "message",
		Tool: true,
		// 第四步 B4：来源判定改为「连接身份 + 账本事实」（发送方必须是该链路入口），
		// 帧里的 authority 不再参与，散文随之改口——标志与输出散文不变。
		Input:  "统一消息 {text, sender?, intent?, reply_to?, conversation?}（入口身份由连接认证给出，帧里的 authority 不参与判定）",
		Output: "受理回执（最终结果由 deliver 另行送达）",
	},
	{
		Name:   "think",
		Input:  "单步推理 {prompt, system?, model?, max_tokens?}",
		Output: "{text}（一次补全：不带工具、不开任务、不进黑板；所有非任务型模型调用的统一出口）",
	},
	{
		Name:   "echo",
		Input:  "任意",
		Output: "原样返回（测试用）",
	},
	{
		Name:   "debug_call",
		Input:  "{to, action, input}",
		Output: "目标服务的响应数据（调试用）",
	},
	{
		Name: "retry",
		// M2 S2-2：来源校验改账本事实（entry/owner），work 可选（省略时按会话经 work_latest 解析）。
		Input:  "{conversation_id, work?}（对上一轮失败、任务还开着的 work 再跑一轮；work 省略时按会话经 work_latest 解析）",
		Output: "{retried, conversation_id}",
	},
}

// reasonerNewlyRostered 是迁移前**不在**手写清单里、迁移后随 methods 进入名册的 method：
// 两个入站动作（别人调它 / 入口服务的控制面）与骨架控制面。进名册是为了零暗门，
// 但它们都不是模型工具、不是长耗时受理、也不能攒批重放。
var reasonerNewlyRostered = []string{
	"report_result", // 入站：异步动作的补报回灌
	// 第三步 M1 经确认的新增方法（2026-12-11 出口标准第 3 条「M1 的架构约定」）：
	// session 直报入账后的账本唤醒。只增不改的加法；非工具 / 非长任务 / 非批量。
	"resume",
	"user_hold", // 入站：门户停手 / 继续的控制面
	"configure", // 骨架：设置中心下发单个设置项
	"hello",     // 骨架：取服务卡
	"health",    // 骨架：健康探针
	"metrics",   // 骨架：指标快照
}

// reasonerRegister 取 reasoner 的注册载荷（名片与 methods 同一份来源）。
func reasonerRegister(t *testing.T, sc *stubCenter) protocol.RegisterPayload {
	t.Helper()
	for _, reg := range sc.Registers() {
		if reg.Name == "reasoner" {
			return reg
		}
	}
	t.Fatalf("reasoner 没有向设置中心注册: %+v", sc.Registers())
	return protocol.RegisterPayload{}
}

// TestReasonerMethodsMatchLegacyContract：注册名片的 methods 与迁移前手写清单逐条相同
// （顺序按动作名排序比较）。
func TestReasonerMethodsMatchLegacyContract(t *testing.T) {
	sc := startStubCenter(t)
	startReasoner(t, sc.URL())
	reg := reasonerRegister(t, sc)

	if len(reg.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods（method 是唯一声明）")
	}

	byName := map[string]spv2.Method{}
	for _, m := range reg.Methods {
		if _, dup := byName[m.Name]; dup {
			t.Fatalf("methods 出现重复动作 %q: %+v", m.Name, reg.Methods)
		}
		byName[m.Name] = m
	}

	// 1. 迁移前手写的 5 条逐项相同（三项标志 + 散文）。
	for _, want := range legacyReasonerMethods {
		got, ok := byName[want.Name]
		if !ok {
			t.Fatalf("注册 methods 丢了迁移前声明的动作 %q: %+v", want.Name, reg.Methods)
		}
		if got.Tool != want.Tool || got.LongRunning != want.LongRunning || got.Batchable != want.Batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.Name, got.Tool, got.LongRunning, got.Batchable, want.Tool, want.LongRunning, want.Batchable)
		}
		in, out := protocol.SchemaDescription(got.Input), protocol.SchemaDescription(got.Output)
		if in != want.Input || out != want.Output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.Name, in, out, want.Input, want.Output)
		}
	}

	// 2. 迁移后新进入名册的 method 都在，且都不是工具（零暗门的代价必须只是"看得见"）。
	for _, name := range reasonerNewlyRostered {
		got, ok := byName[name]
		if !ok {
			t.Fatalf("注册 methods 缺少新进入名册的 method %q: %+v", name, reg.Methods)
		}
		if got.Tool || got.LongRunning || got.Batchable {
			t.Fatalf("新进入名册的 method %q 不应作为工具/长任务/批量动作暴露: %+v", name, got)
		}
	}

	// 3. 名册动作集合 = 迁移前 5 条 ∪ 新进入名册的 method（多一条少一条都要红）。
	var names []string
	for _, m := range reg.Methods {
		names = append(names, m.Name)
	}
	wantNames := make([]string, 0, len(legacyReasonerMethods)+len(reasonerNewlyRostered))
	for _, m := range legacyReasonerMethods {
		wantNames = append(wantNames, m.Name)
	}
	wantNames = append(wantNames, reasonerNewlyRostered...)
	sort.Strings(names)
	sort.Strings(wantNames)
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("名册动作集合不符:\n got = %v\nwant = %v", names, wantNames)
	}
}
