// 复盘链的数据流转 e2e：交付之后，一段做过的事要真的变成经验网里的条目。
//
// 这条用例守的是一个很容易"看起来做了、其实没接上"的地方：复盘在交付之后跑
// （M2 S2-2 起由 stepReflectNow 同步执行，不起后台协程），任何一环断了都不会有人报错——
//
//	交付 → 复盘（llm 服务自己的第二次补全）→ 解析 JSON → Fire note → 记忆服务落网
//
// 所以这里不看日志、不看返回值，只看**结果**：跑完之后经验网里能不能翻到那条经验。
// 复盘请求本身由假 LLM 按系统提示识别（真 LLM 在这条链里没有可断言的行为）。
package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// reflectNote 是假 LLM 在复盘时写回的那条经验。
const reflectNote = "e2e 复盘经验：并发写要带会话内单调序号，否则落库顺序会乱"

// reflectFakeLLM 是"会复盘"的假 DeepSeek：
// 任务轮次按脚本产出（判定 → 答复），复盘轮次按系统提示识别并吐一段 JSON。
type reflectFakeLLM struct {
	srv *httptest.Server

	mu      sync.Mutex
	calls   int      // 非复盘调用数（任务轮次）
	loads   int      // 复盘调用数
	prompts []string // 复盘请求的 user 提示词（供断言流水里真的带上了这次任务）
}

func startReflectFakeLLM(t *testing.T) *reflectFakeLLM {
	t.Helper()
	f := &reflectFakeLLM{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(body, &req)

		isReflect := false
		for _, m := range req.Messages {
			if m.Role == "system" && strings.Contains(m.Content, "复盘器") {
				isReflect = true
				break
			}
		}

		var msg map[string]any
		if isReflect {
			f.mu.Lock()
			f.loads++
			for _, m := range req.Messages {
				if m.Role == "user" {
					f.prompts = append(f.prompts, m.Content)
				}
			}
			f.mu.Unlock()
			// 故意包一层 ```json 围栏：真模型常这么干，解析要能吃下。
			msg = map[string]any{
				"role":    "assistant",
				"content": "```json\n{\"notes\":[{\"content\":\"" + reflectNote + "\",\"kind\":\"坑\"}]}\n```",
			}
		} else {
			f.mu.Lock()
			f.calls++
			f.mu.Unlock()
			// 无状态单步（M2 S2-3）：判定 + 最终答复合一——只给判定会被停车（judgement_only），
			// 只给答复缺判定会被催办（missing_judgement），都不交付。
			msg = map[string]any{
				"role":    "assistant",
				"content": "E2E 复盘链路最终答复",
				"tool_calls": []any{map[string]any{
					"id":       "call_judge",
					"type":     "function",
					"function": map[string]any{"name": "task_status", "arguments": `{"status":"done"}`},
				}},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *reflectFakeLLM) URL() string { return f.srv.URL }

func (f *reflectFakeLLM) Reflects() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads
}

// Prompts 返回复盘请求的 user 提示词快照。
func (f *reflectFakeLLM) Prompts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.prompts))
	copy(out, f.prompts)
	return out
}

// TestReflectWritesExperienceE2E 验证复盘真的落进了经验网。
//
// 严格模式（第四步 B）：中心 / session / experience / reasoner / embedding 全部用登记身份
// 启动；假门户以 e2e-boss 的身份注册进名册并被交付，测试客户端也用它签名连接 reasoner
// （from.id 必须等于连接身份）。
func TestReflectWritesExperienceE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "embedding", "e2e-boss", "probe")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	rsBin := buildService(t, "github.com/NouSart/sump/reasoner")

	fakeLLM := startReflectFakeLLM(t)
	boss := startE2EBoss(t)

	scPort := freePort(t)
	rsPort := freePort(t)
	embPort := freePort(t)
	centerURL := spv2URL(scPort)
	reasonerURL := spv2URL(rsPort)

	startProc(t, scBin, append(h.CenterArgs(t), "-addr", fmt.Sprintf("127.0.0.1:%d", scPort))...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)

	// 记忆服务带经验网；embedding 后上线，顺带覆盖"种子向量懒补齐"。
	sessURL, expURL := startStrictSessionStack(t, h, centerURL)

	// 假门户先进名册（严格模式：签名 hello + 注册令牌 + 公钥），交付目标必须能解析到地址。
	boss.registerStrict(t, h)

	// 不传 -reflect：要验的就是默认打开。
	startProc(t, rsBin, append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", rsPort),
		"-center", centerURL,
		"-llm-base", fakeLLM.URL(),
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
	)...)
	waitWSReady(t, reasonerURL, 60*time.Second)

	h.WaitRosterHas(t, "reasoner", 60*time.Second)
	h.WaitRosterHas(t, "session", 60*time.Second)
	h.WaitRosterHas(t, "experience", 60*time.Second)

	startStrictEmbeddingProc(t, h, centerURL, embPort)
	waitWSReady(t, spv2URL(embPort), 60*time.Second)
	h.WaitRosterHas(t, "embedding", 60*time.Second)

	// 发起一次任务并等它交付完。
	ac := h.DialAs(t, "e2e-boss", reasonerURL)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ack := callJumpFromCap(t, ac, "e2e-boss", "reasoner", "message", map[string]any{"text": "把并发写的序号问题修一下", "conversation": "e2e-reflect", "sender": map[string]any{"channel": "private", "owner": true}}, ctx, h.OwnerCap(t, "e2e-boss"))
	if !ack.OK {
		t.Fatalf("message 未被受理: %s", ack.Error)
	}
	select {
	case text := <-boss.delivered:
		if text != "E2E 复盘链路最终答复" {
			t.Fatalf("交付文本不符: %q", text)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("超时：boss 未收到 deliver")
	}

	// 交付完成之后复盘才开始，所以这里必须轮询（不能立刻断言）。
	// 顺手验一件只有真链路能验的事：会话的「入口」是从 boss 灌进 conversations.entry 的
	// （记录是 reasoner 代写的，env.From 永远是 reasoner，不是真正进门的那个人）。
	conversationEntryEventually(t, h, sessURL, "e2e-reflect", "e2e-boss", 10*time.Second)

	deadline := time.Now().Add(30 * time.Second)
	var lastHeads lineHeadsResultMini
	for time.Now().Before(deadline) {
		rp := experienceCallStrict(t, h, expURL, "lineheads", lineHeadsPayloadMini{Query: reflectNote, Limit: 8})
		if rp.OK {
			if err := protocol.DecodeRaw(rp.Data, &lastHeads); err != nil {
				t.Fatal(err)
			}
			for _, h := range lastHeads.Heads {
				if strings.Contains(h.Text, "复盘经验") {
					if fakeLLM.Reflects() == 0 {
						t.Fatalf("复盘请求次数为 0，但经验已经出现了——说明这条路不是复盘写的")
					}
					if h.TaskID == "" {
						t.Fatalf("经验应带上来源任务（可回溯）: %+v", h)
					}
					// 流水里必须真的带上这次任务的内容，否则复盘就是在凭空编。
					prompts := fakeLLM.Prompts()
					if len(prompts) == 0 || !strings.Contains(prompts[0], "把并发写的序号问题修一下") {
						t.Fatalf("复盘提示词里应带上用户这次说的话: %q", prompts)
					}
					if !strings.Contains(prompts[0], "[最终答复]") {
						t.Fatalf("复盘提示词里应带上最终答复: %.300s", prompts[0])
					}
					return
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("复盘写回的经验没进网（复盘请求 %d 次）；最后的线头: %+v", fakeLLM.Reflects(), lastHeads.Heads)
}

// conversationEntryEventually 轮询会话清单，直到该会话的入口变成 want。
// "从哪扇门进来"只有真链路能验：记录是 reasoner 代写的，env.From 永远是 reasoner。
// 入口隔离后 conversation_list 只列本入口的会话：以入口本人（want）的身份轮询
// （严格模式下这意味着用 want 的登记身份签名连接 session）。
func conversationEntryEventually(t *testing.T, h *authHarness, sessURL, id, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last []conversationMini
	for time.Now().Before(deadline) {
		c := h.DialAs(t, want, sessURL)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		rp := callJumpFrom(t, c, want, "session", "conversation_list", conversationListPayloadMini{}, ctx)
		cancel()
		_ = c.Close()
		if rp.OK {
			var res conversationListResultMini
			if err := protocol.DecodeRaw(rp.Data, &res); err != nil {
				t.Fatal(err)
			}
			last = res.Conversations
			for _, c := range last {
				if c.ID == id && c.Entry == want {
					return
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("会话 %q 的入口在超时前没变成 %q（最后看到: %+v）", id, want, last)
}
