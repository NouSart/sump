// 经验网的真进程端到端：note → 召回 → resume 里的记忆块。
//
// 这条用例存在的理由：memnet 的包内单测喂的是**手写向量**，只证明数据层算术对；
// 它证明不了"一句经验真能走到模型眼前"。这里跑真进程（center + session/experience +
// Python embedding fake 后端），验的是**数据流转**：
//
//	note（带向量化） → 落库并挂到大类 → recall 组装记忆块 → resume 里出现「经验线头」
//
// fake 后端是确定性 bigram 哈希（无语义，但排序可预期），所以用例只断言
// "相关的那条进了线头、无关的不进"，不涉及阈值调优。
package tests

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// 严格模式（第四步 B）：中心 / session / experience / embedding 全部用登记身份启动；
// 探针（probe）与写经验、取 context 的调用方都用 h.DialAs 以登记身份签名连接。
func TestMemnetDataFlowE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "embedding", "probe")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)

	scPort := freePort(t)
	embPort := freePort(t)
	centerURL := spv2URL(scPort)

	startProc(t, scBin, append(h.CenterArgs(t), "-addr", fmt.Sprintf("127.0.0.1:%d", scPort))...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)
	sessURL, expURL := startStrictSessionStack(t, h, centerURL)

	h.WaitRosterHas(t, "session", 60*time.Second)
	h.WaitRosterHas(t, "experience", 60*time.Second)

	// embedding 后上线：顺带验"种子向量懒补齐"（note 之前网里还没有大类向量）。
	startStrictEmbeddingProc(t, h, centerURL, embPort)
	waitWSReady(t, spv2URL(embPort), 60*time.Second)
	h.WaitRosterHas(t, "embedding", 60*time.Second)

	// 探针的两条连接各建一次（probe 身份），重试只重发业务调用，不重建身份。
	sessClient := h.DialAs(t, "probe", sessURL)
	expClient := h.DialAs(t, "probe", expURL)

	const (
		relevant  = "进程内计数器做消息 seq，重启之后序号会倒流"
		unrelated = "用户喜欢整站配色跟随本地时间变化"
	)
	for _, content := range []string{relevant, unrelated} {
		rp := experienceCallOn(t, expClient, "note", protocol.NotePayload{
			Content: content,
			TaskID:  "task-e2e-net",
		})
		if !rp.OK {
			t.Fatalf("note %q 失败: %s", content, rp.Error)
		}
		var res protocol.NoteResult
		if err := protocol.DecodeRaw(rp.Data, &res); err != nil {
			t.Fatal(err)
		}
		if res.ID == "" || len(res.NodeIDs) == 0 {
			t.Fatalf("经验应落库并挂到大类: %+v", res)
		}
	}

	// 一次 recall：记忆块里必须出现「经验线头」，且只带相关的那条。
	block := recallEventuallyOn(t, sessClient, expClient, "消息顺序 进程内计数器 seq 重启 倒流", "e2e-memnet", func(b string) bool {
		return strings.Contains(b, "（经验线头）")
	})
	if !strings.Contains(block, "进程内计数器") {
		t.Fatalf("线头里应出现相关经验，实际记忆块:\n%s", block)
	}
	if strings.Contains(block, "整站配色") {
		t.Fatalf("无关经验不该被当成线头塞进上下文，实际记忆块:\n%s", block)
	}
	if !strings.Contains(block, "task-e2e-net") {
		t.Fatalf("线头应带上它来自哪个任务（可回溯），实际记忆块:\n%s", block)
	}

	// dig：顺着线头往下扒，entry_id 取自线头给出的成员 id（模拟模型"抓线头"）。
	var heads lineHeadsResultMini
	rp := experienceCallOn(t, expClient, "lineheads", map[string]any{
		"query": "消息顺序 进程内计数器 seq", "limit": 4,
	})
	if !rp.OK {
		t.Fatalf("lineheads 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &heads); err != nil {
		t.Fatal(err)
	}
	if len(heads.Heads) == 0 || len(heads.Heads[0].Members) == 0 {
		t.Fatalf("lineheads 应给出可下探的成员 id: %+v", heads)
	}
	var dig digResultMini
	rp = experienceCallOn(t, expClient, "dig", map[string]any{"entry_id": heads.Heads[0].Members[0], "limit": 5})
	if !rp.OK {
		t.Fatalf("dig 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &dig); err != nil {
		t.Fatal(err)
	}
	if dig.EntryID == "" || dig.Content == "" {
		t.Fatalf("dig 应带回中心条目: %+v", dig)
	}

	// prune：软剪枝不该误伤（刚写的经验还新鲜）。
	rp = experienceCallOn(t, expClient, "prune", map[string]any{})
	if !rp.OK {
		t.Fatalf("prune 失败: %s", rp.Error)
	}
	var pr pruneResultMini
	if err := protocol.DecodeRaw(rp.Data, &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Entries != 0 {
		t.Fatalf("新鲜经验不该被剪枝，实际 %d 条", pr.Entries)
	}
}

// experienceCallOn 用一条已建立的登记身份连接直连 experience 发一次原生调用并等回执。
// 严格模式下这条连接必须由 h.DialAs 以 probe 身份建立（from.id 必须等于连接身份）。
func experienceCallOn(t *testing.T, expClient *spv2.Client, action string, input any) callResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return callJumpFrom(t, expClient, "probe", "experience", action, input, ctx)
}

// recallEventuallyOn 反复要 context 直到记忆块满足条件（embedding/种子补齐是异步的）。
// 连接由调用方按登记身份建好，这里只重发业务调用。
func recallEventuallyOn(t *testing.T, sessClient, expClient *spv2.Client, query, conv string, ok func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last string
	var lastErr error
	for time.Now().Before(deadline) {
		block, err := recallOnceOn(t, sessClient, expClient, query, conv)
		if err != nil {
			lastErr = err
			time.Sleep(200 * time.Millisecond)
			continue
		}
		last = block
		if ok(block) {
			return block
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待记忆块满足条件超时；最后一次:\n%s\n错误: %v", last, lastErr)
	return ""
}
