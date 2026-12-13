package tests

// M7 e2e：真进程全链——stub NapCat 发文件 → qq → files（真入库）→ reasoner → session/experience
// → 假 LLM（从占位文本提取 id、调 files__read 自取文本）→ deliver 回发 QQ。
// 验证点：占位带 id / read 结果注入模型 / 链终点回发。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 文件链专用假 LLM ----------

// fileFakeLLM（M2 S2-2 无状态单步）：第 1 步从用户消息的占位文本（[文件: 名, id=xxx]）
// 提取 id 并调 files__read（同步执行、report_result 入账）；工具结果入账后被唤醒，
// 第 2 步判定+最终答复合一交付。
type fileFakeLLM struct {
	mu       sync.Mutex
	calls    int
	requests []map[string]any
	readID   string
	srv      *httptest.Server
}

func startFileFakeLLM(t *testing.T) *fileFakeLLM {
	t.Helper()
	f := &fileFakeLLM{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)

		f.mu.Lock()
		f.calls++
		f.requests = append(f.requests, req)
		call := f.calls
		f.mu.Unlock()

		var msg map[string]any
		if call == 1 {
			id := extractFileID(req)
			f.mu.Lock()
			f.readID = id
			f.mu.Unlock()
			if id != "" {
				msg = map[string]any{
					"role": "assistant",
					"tool_calls": []any{map[string]any{
						"id":   "call_read",
						"type": "function",
						"function": map[string]any{
							"name":      "files__read",
							"arguments": fmt.Sprintf(`{"id":%q}`, id),
						},
					}},
				}
			}
		}
		if msg == nil {
			// 判定 + 最终答复合一（无状态单步据此 step_commit(final) 交付）。
			msg = map[string]any{
				"role":    "assistant",
				"content": "E2E 最终答复",
				"tool_calls": []any{map[string]any{
					"id":   "call_judge",
					"type": "function",
					"function": map[string]any{
						"name":      "task_status",
						"arguments": `{"status":"done"}`,
					},
				}},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fileFakeLLM) URL() string { return f.srv.URL }

func (f *fileFakeLLM) ReadID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readID
}

func (f *fileFakeLLM) Requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, len(f.requests))
	copy(out, f.requests)
	return out
}

// extractFileID 从请求消息里提取占位文本携带的文件 id（"[文件: 名, id=xxx]"）。
func extractFileID(req map[string]any) string {
	msgs, _ := req["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		m, _ := msgs[i].(map[string]any)
		c, _ := m["content"].(string)
		if j := strings.Index(c, "id="); j >= 0 {
			rest := c[j+3:]
			if k := strings.IndexByte(rest, ']'); k > 0 {
				return rest[:k]
			}
		}
	}
	return ""
}

// qqPrivateFileEvent 构造一条带文件附件的私聊事件（OneBot 11 file 段）。
func qqPrivateFileEvent(uid int64, text, fileURL, fileName string) map[string]any {
	segs := []any{}
	if text != "" {
		segs = append(segs, map[string]any{"type": "text", "data": map[string]any{"text": text}})
	}
	segs = append(segs, map[string]any{"type": "file", "data": map[string]any{"url": fileURL, "file": fileName}})
	return map[string]any{
		"post_type": "message", "message_type": "private", "sub_type": "friend",
		"user_id": uid, "self_id": 2578428650, "message_id": 2, "time": time.Now().Unix(),
		"raw_message": text, "font": 0, "message": segs,
	}
}

// ---------- 用例 ----------

// TestQQFileE2E 是 M7 的验收：主人私聊发文件 → files 真入库 → 假 LLM 凭占位 id
// 调 files__read 自取文本（结果注入下一轮）→ 最终答复回发 QQ。
//
// 严格模式（第四步 B）：中心 / session / experience / files / reasoner / qq 全部用登记身份
// 启动；NapCat 桩与假 LLM 不是 SUMP 服务，不登记。
func TestQQFileE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "files", "reasoner", "qq")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	filBin := buildServiceNamed(t, "github.com/NouSart/sump/files", "sump-files")
	alBin := buildService(t, "github.com/NouSart/sump/reasoner")
	qqBin := buildService(t, "github.com/NouSart/sump/qq")
	nc := startNapCatStub(t)
	fakeLLM := startFileFakeLLM(t)

	// 素材：httptest 提供一个 Markdown 文件（files 服务会来下载）。
	md := []byte("# 周报\n会议要点：季度营收上涨\n")
	mdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown")
		_, _ = w.Write(md)
	}))
	t.Cleanup(mdSrv.Close)

	scPort := freePort(t)
	filPort := freePort(t)
	alPort := freePort(t)
	qqPort := freePort(t)
	centerURL := spv2URL(scPort)
	filURL := spv2URL(filPort)
	alURL := spv2URL(alPort)
	qqURL := spv2URL(qqPort)

	startProc(t, scBin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", scPort),
	)...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)
	_, _ = startStrictSessionStack(t, h, centerURL)

	startProc(t, filBin, append(h.Args("files"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", filPort),
		"-center", centerURL,
		"-db", filepath.Join(t.TempDir(), "files.db"),
		"-dir", t.TempDir(),
		// 这条用例的被下载方就是本机的 httptest 服务：不加这个开关，
		// 下载守卫会按生产口径拒掉环回地址（默认必须是拒）。
		// 只放开首个地址，重定向仍严格检查——所以它不构成守卫的绕行。
		"-fetch-allow-loopback",
	)...)
	waitWSReady(t, filURL, 60*time.Second)

	startProc(t, alBin, append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", alPort),
		"-center", centerURL,
		"-llm-base", fakeLLM.URL(),
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-reflect=false", // 复盘会多花一次模型调用；这条用例只验取图链
	)...)
	waitWSReady(t, alURL, 60*time.Second)

	startProc(t, qqBin, append(h.Args("qq"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", qqPort),
		"-center", centerURL,
		"-napcat", nc.URL(),
		"-owner", "2271917353",
	)...)
	waitWSReady(t, qqURL, 60*time.Second)

	// 等名册齐全（严格观察者口径）。
	for _, name := range []string{"session", "experience", "files", "reasoner", "qq"} {
		h.WaitRosterHas(t, name, 60*time.Second)
	}

	// 主人私聊发文件 + 文本。
	nc.waitConn(t, 60*time.Second)
	nc.sendEvent(t, qqPrivateFileEvent(2271917353, "看看这个文件", mdSrv.URL+"/report.md", "report.md"))

	// 最终回复经 send_msg 发回。
	act := nc.waitSendMsg(t, 60*time.Second)
	params, _ := act["params"].(map[string]any)
	if params["message"] != "E2E 最终答复" {
		t.Fatalf("回复文本不符: %+v", params)
	}
	if int64(params["user_id"].(float64)) != 2271917353 || params["message_type"] != "private" {
		t.Fatalf("回复目标不符: %+v", params)
	}

	// 假 LLM 第一轮应从占位文本提取到文件 id（占位带 id 的证明）。
	if fakeLLM.ReadID() == "" {
		t.Fatal("占位文本未携带文件 id（假 LLM 未能提取）")
	}

	// 工具结果应注入后续某一轮请求（无状态单步：同步执行 + report_result 入账后唤醒），
	// 扫描全部请求而非固定下标。M2 S2-2 起工具结果以配对的 tool 消息回灌（不再是黑板
	// 的「[工具结果] …」user 消息）：断言 files__read 调用与文件内容都进了模型上下文。
	reqs := fakeLLM.Requests()
	if len(reqs) < 2 {
		t.Fatalf("假 LLM 调用轮次 = %d, want >= 2", len(reqs))
	}
	foundToolResult := false
	foundContent := false
	for _, r := range reqs {
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), "files__read") {
			foundToolResult = true
		}
		if strings.Contains(string(b), "季度营收上涨") {
			foundContent = true
		}
	}
	if !foundToolResult {
		t.Fatalf("缺少 files__read 工具结果注入: %+v", reqs[len(reqs)-1])
	}
	if !foundContent {
		t.Fatalf("文件内容未注入模型: %+v", reqs[len(reqs)-1])
	}
}
