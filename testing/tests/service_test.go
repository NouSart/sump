package tests

// 从原 _migrated_tests_work/memory_migrated/service_test.go 恢复的双服务集成测试：
// remember → context 注入 → forget 全链。需要 session + experience 同时在线，
// 通过 memory 门面的 context method 验证组装结果。

import (
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
)

// TestRememberRecallInjection 验证长期记忆 v0 全链：
// remember 写入（幂等）→ context 的 experience 注入带「核心记忆」（priority>0）
// 与「相关记忆」（查询命中）；forget 软删后不再出现；忘记不存在的 id 报错。
// 原名：TestRememberRecallInjection（原文件第 405 行）。
func TestRememberRecallInjection(t *testing.T) {
	sc := startStubCenter(t)
	memURL := startMemory(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())

	// 写入核心条目（身份）与普通条目（偏好）。
	var rr rememberResultMini
	rp := caller.call(t, memURL, "remember", rememberPayloadMini{Kind: "身份", Content: "猫叫团子", Priority: 1})
	if !rp.OK {
		t.Fatalf("remember 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &rr); err != nil || rr.ID <= 0 || !rr.Created {
		t.Fatalf("remember 结果不符: %+v err=%v", rr, err)
	}
	// 幂等：重复写入跳过。
	rp = caller.call(t, memURL, "remember", rememberPayloadMini{Kind: "身份", Content: "猫叫团子", Priority: 1})
	var rr2 rememberResultMini
	if err := protocol.DecodeRaw(rp.Data, &rr2); err != nil || rr2.Created || rr2.ID != rr.ID {
		t.Fatalf("remember 幂等不符: %+v err=%v", rr2, err)
	}
	if rp := caller.call(t, memURL, "remember", rememberPayloadMini{Kind: "偏好", Content: "主人喜欢喝美式咖啡，不加糖"}); !rp.OK {
		t.Fatalf("remember 失败: %s", rp.Error)
	}

	opened := caller.openWork(t, memURL, "w-t3", "t3", "记忆任务")
	// context：最后一条 user 消息是"我明天想喝咖啡"——核心必须带，相关命中"咖啡"。
	q1 := caller.storeV2(t, memURL, "w-t3", "t3", opened.TaskID, "user", "我明天想喝咖啡", "reasoner:q1")
	block := memoryBlockText(caller.contextFor(t, memURL, "w-t3", protocol.Trigger{Kind: "user", Item: q1.ItemID}).Messages)
	for _, want := range []string{"（核心记忆）", "猫叫团子", "（相关记忆）", "美式咖啡"} {
		if !strings.Contains(block, want) {
			t.Fatalf("记忆块缺少 %q: %q", want, block)
		}
	}

	// forget 核心条目 → 新触发再 context 不再出现。
	if rp := caller.call(t, memURL, "forget", forgetPayloadMini{ID: rr.ID}); !rp.OK {
		t.Fatalf("forget 失败: %s", rp.Error)
	}
	q2 := caller.storeV2(t, memURL, "w-t3", "t3", opened.TaskID, "user", "今天写点什么代码", "reasoner:q2")
	if block := memoryBlockText(caller.contextFor(t, memURL, "w-t3", protocol.Trigger{Kind: "user", Item: q2.ItemID}).Messages); strings.Contains(block, "团子") {
		t.Fatalf("forget 后不应再注入核心条目: %q", block)
	}

	// 忘记不存在的 id → 报错。
	if rp := caller.call(t, memURL, "forget", forgetPayloadMini{ID: 99999}); rp.OK {
		t.Fatal("forget 不存在的 id 应报错")
	}
}

// memoryBlockText 返回消息链里记忆块的文本（无则空串）。
func memoryBlockText(messages []protocol.LLMMessage) string {
	for _, m := range messages {
		if m.Role == "system" && strings.HasPrefix(m.Content, "【记忆】") {
			return m.Content
		}
	}
	return ""
}
