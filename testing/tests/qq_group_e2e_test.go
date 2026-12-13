package tests

// 群聊 e2e：真进程全链——stub NapCat 发群消息 → qq（标来源：群名 / 人数 / 谁说的 / 是否@我）
// → reasoner（假 LLM 判 done 并交付）→ session（落库带标签与结构化 meta）→ deliver 回发**群**。
//
// 为什么单独一条：私聊那条链（qq_e2e / file_e2e）证明不了"多人入口"的关键事实——
// 标签写没写对、扩散面（人数）有没有、答复发回的是群还是私聊。这些错一个，模型就会在群里
// 把陌生人的话当指令，或者把该公开的答复发错地方。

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
	"github.com/NouSart/sump/spv2"
)

// groupFakeLLM（M2 S2-2 无状态单步）：一步内判 done + 最终答复合一即交付
// （群里这条消息不需要追问）。只给判定会被停车，故判定与答复同条给出。
type groupFakeLLM struct {
	mu    sync.Mutex
	calls int
	srv   *httptest.Server
}

func startGroupFakeLLM(t *testing.T) *groupFakeLLM {
	t.Helper()
	f := &groupFakeLLM{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.calls++
		f.mu.Unlock()

		msg := map[string]any{
			"role":    "assistant",
			"content": "群里收到的答复",
			"tool_calls": []any{map[string]any{
				"id":   "call_status",
				"type": "function",
				"function": map[string]any{
					"name":      "task_status",
					"arguments": `{"status":"done","title":"群里问的会"}`,
				},
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *groupFakeLLM) URL() string { return f.srv.URL }

// qqGroupEvent 构造一条群消息（OneBot 11 normal group message）。
func qqGroupEvent(groupID, uid int64, text string, mentionSelf bool) map[string]any {
	segs := []any{}
	if mentionSelf {
		segs = append(segs, map[string]any{"type": "at", "data": map[string]any{"qq": "2578428650"}})
	}
	segs = append(segs, map[string]any{"type": "text", "data": map[string]any{"text": text}})
	return map[string]any{
		"post_type": "message", "message_type": "group", "sub_type": "normal",
		"group_id": groupID, "user_id": uid, "self_id": 2578428650,
		"message_id": 7, "time": time.Now().Unix(), "raw_message": text, "font": 0,
		"sender":  map[string]any{"user_id": uid, "nickname": "张三", "card": "张三", "role": "member"},
		"message": segs,
	}
}

// jumpToServiceAs 用一条已经以 from 身份签名连接的客户端调一个服务的动作（走真 WS，
// 不绕过协议）：session 读接口按会话 entry 归属隔离，读 qq 的会话要用会话所属入口（qq）
// 的身份——严格模式下连接身份与帧的 from.id 必须一致，所以连接由调用方用 h.DialAs 建好。
func jumpToServiceAs(t *testing.T, c *spv2.Client, from, to, action string, input any) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rp := callJumpFrom(t, c, from, to, action, input, ctx)
	if !rp.OK {
		t.Fatalf("%s.%s 失败: %s", to, action, rp.Error)
	}
	var out map[string]any
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestQQGroupE2E 群消息进上下文、来源标注带全、答复回到群里，且记忆里存的是同一句话。
//
// 严格模式（第四步 B）：中心 / session / experience / reasoner / qq 全部用登记身份启动；
// 读会话的测试客户端以 qq 的登记身份签名连接（会话 entry 就是 qq）。
func TestQQGroupE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "qq")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	alBin := buildService(t, "github.com/NouSart/sump/reasoner")
	qqBin := buildService(t, "github.com/NouSart/sump/qq")
	nc := startNapCatStub(t)
	fakeLLM := startGroupFakeLLM(t)

	scPort := freePort(t)
	alPort := freePort(t)
	qqPort := freePort(t)
	centerURL := spv2URL(scPort)
	alURL := spv2URL(alPort)
	qqURL := spv2URL(qqPort)

	startProc(t, scBin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", scPort),
	)...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)
	sessURL, _ := startStrictSessionStack(t, h, centerURL)
	startProc(t, alBin, append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", alPort),
		"-center", centerURL,
		"-llm-base", fakeLLM.URL(),
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-reflect=false",
	)...)
	waitWSReady(t, alURL, 60*time.Second)
	startProc(t, qqBin, append(h.Args("qq"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", qqPort),
		"-center", centerURL,
		"-napcat", nc.URL(),
		"-owner", "2271917353",
	)...)
	waitWSReady(t, qqURL, 60*time.Second)

	for _, name := range []string{"session", "experience", "reasoner", "qq"} {
		h.WaitRosterHas(t, name, 60*time.Second)
	}

	// 读接口用 qq 的登记身份连接 session（严格模式下 from.id 必须等于连接身份）。
	sessClient := h.DialAs(t, "qq", sessURL)

	// 群里非主人发言并 @ 了它。
	nc.waitConn(t, 60*time.Second)
	nc.sendEvent(t, qqGroupEvent(67890, 12345, "今天几点开会", true))

	// 1) 答复发回**群**（不是私聊、不是发错群）。
	act := nc.waitSendMsg(t, 60*time.Second)
	params, _ := act["params"].(map[string]any)
	if params["message_type"] != "group" {
		t.Fatalf("答复应发回群聊: %+v", params)
	}
	if gid, _ := params["group_id"].(float64); int64(gid) != 67890 {
		t.Fatalf("答复群号不符: %+v", params)
	}
	if params["message"] != "群里收到的答复" {
		t.Fatalf("答复文本不符: %+v", params)
	}

	// 2) 记忆里存的是同一句话：正文带来源标注（群名 / 人数 / 谁 / 非主人 / 已@我）。
	hist := jumpToServiceAs(t, sessClient, "qq", "session", "history", map[string]any{
		"conversation_id": "qq:group:67890",
		"all_tasks":       true,
		"limit":           50,
	})
	rawMsgs, _ := hist["messages"].([]any)
	if len(rawMsgs) == 0 {
		t.Fatal("记忆里没有这个群会话的记录")
	}
	var userLine map[string]any
	for i := len(rawMsgs) - 1; i >= 0; i-- {
		m, _ := rawMsgs[i].(map[string]any)
		if m["role"] == "user" {
			userLine = m
			break
		}
	}
	if userLine == nil {
		t.Fatal("没有 user 记录")
	}
	content, _ := userLine["content"].(string)
	for _, want := range []string{"[群聊 · ", "群「编程交流」(67890)", "12 人可见", "张三(12345)", "非主人", "已@我", "今天几点开会"} {
		if !strings.Contains(content, want) {
			t.Fatalf("落库正文缺 %q: %q", want, content)
		}
	}
	// 结构化来源跟着记录走（门户/程序读的是它，不是正文标签）。
	metaRaw, _ := userLine["meta"].(string)
	var meta struct {
		Sender map[string]any `json:"sender"`
	}
	if err := json.Unmarshal([]byte(metaRaw), &meta); err != nil || meta.Sender == nil {
		t.Fatalf("记录 meta 应带结构化 sender: %q", metaRaw)
	}
	if meta.Sender["group_name"] != "编程交流" || meta.Sender["id"] != "12345" {
		t.Fatalf("meta.sender 不符: %+v", meta.Sender)
	}

	// 3) 任务名是人话，不是那串标签（标签会显示在历史列表里，没人想点开一坨方括号）。
	// 模型这次顺带把任务名改成了更像人写的标题——两条路径（入口给的正文名 / 模型改的名）
	// 都要求"不含标签"。
	//
	// 断言的是最终一致状态而非即时状态：标题由 reasoner 在交付之后用 Fire（异步）落库，
	// 比"答复已发到群"晚约 10ms。这里轮询等待标题到位再断言，断言本身保持严格相等，
	// 没有放宽——如果产品行为改变导致标题不再落库，它仍然会红。
	var name string
	deadline := time.Now().Add(3 * time.Second)
	for {
		tasks := jumpToServiceAs(t, sessClient, "qq", "session", "task_list", map[string]any{"conversation_id": "qq:group:67890"})
		rawTasks, _ := tasks["tasks"].([]any)
		if len(rawTasks) == 0 {
			t.Fatal("群会话没有任务")
		}
		first, _ := rawTasks[0].(map[string]any)
		name, _ = first["name"].(string)
		if name == "群里问的会" || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if name == "" || strings.Contains(name, "群聊") || strings.Contains(name, "[") {
		t.Fatalf("任务名不该是来源标签: %q", name)
	}
	if name != "群里问的会" {
		t.Fatalf("任务名应取模型判定时给的标题: %q", name)
	}
}
