package tests

// 门户投递端到端（真进程 + 真 WS + 真 SSE）：settings-center + session/experience + reasoner + frontend（Node）。
//
// 浏览器 POST /api/message → 门户调 message 给 reasoner（SPv2 没有 boss 字段：
// 发起方 from 就是结果归属方）→ 记忆往返（recall → resume）→ 假 LLM → 收尾 deliver
// 直达门户 → SSE `deliver` 事件。交付地址错了的话回答回不来，这个测试把回程钉住。
//
// 第四步 D：门户有了登录门禁（本机单主人模式）。未登录时除登录 / 登出 / /api/me /
// 健康检查 / 静态资源外一律 401；用例先用严格起栈助手生成的主人令牌文件登录，
// 再带着会话 Cookie 访问受保护接口（SSE 与 POST 都要带，浏览器会自动带）。
//
// frontend 是 Node 服务（无 Go 二进制）：需要先 `cd frontend; npm run build` 产出
// dist/server（前端源码改动后要重建，否则测到的是旧产物）；dist 目录被 .gitignore 忽略。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startFrontendProc 用 startProc 启动 frontend 服务（node dist/server/index.js）：
// 脚本和静态目录用绝对路径，每个门户的交付记录只写入本次测试的临时目录。
//
// 严格模式（第四步 B）：Node 门户同样支持 -key / -enroll / -auth-mode，由 h.Args("frontend")
// 提供（与其它服务同一份引导材料目录）；h 必须已经 Enroll 过 "frontend" 并 Bootstrap 过。
// 主人登录（第四步 D）：-owner-token 指向引导材料里的 data/bootstrap/owner.token——
// 门户启动时缺这个文件就没人能登录，所以这里显式传入并在缺失时直接判失败。
func startFrontendProc(t *testing.T, h *authHarness, centerURL string, port int) {
	t.Helper()
	root := repoRoot(t)
	script := filepath.Join(root, "src", "frontend", "dist", "server", "index.js")
	if _, err := os.Stat(script); err != nil {
		// 门户是 Node 服务（没有 Go 二进制）：没构建就跳过，而不是红——CI 的 Go 任务不装前端依赖
		t.Skipf("门户全链路 e2e 需要前端构建产物（缺 %s）：先 cd frontend; npm ci; npm run build", script)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("门户全链路 e2e 需要 Node（PATH 里找不到 node）: %v", err)
	}
	ownerFile := ownerTokenPath(t, h)
	// 门户的启动参数 = 严格模式的登记材料（-enroll / -key / -auth-mode）+ 自己的参数；
	// 脚本路径必须在最前面（node 把第一个非选项参数当脚本，否则 -enroll 会被 node 自己吃掉）。
	args := append([]string{script}, h.Args("frontend")...)
	args = append(args,
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-reasoner", "reasoner",
		"-owner-token", ownerFile,
		"-delivery-db", filepath.Join(t.TempDir(), "portal.db"),
		"-web", filepath.Join(root, "src", "frontend", "dist", "web"),
	)
	startProc(t, node, args...)
}

// ownerTokenPath 返回引导生成的主人令牌文件路径（h.Bootstrap 一并生成 owner.token）。
func ownerTokenPath(t *testing.T, h *authHarness) string {
	t.Helper()
	path := filepath.Join(h.dataDir, "bootstrap", "owner.token")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("引导后缺少主人令牌文件 %s: %v", path, err)
	}
	return path
}

// portalLogin 用主人令牌文件的内容登录门户，返回后续请求要带的 Cookie 头。
//
// 主人令牌只出现在请求体里：失败信息不带它，也不带回执里的会话 Cookie 值。
func portalLogin(t *testing.T, port int, ownerFile string) string {
	t.Helper()
	raw, err := os.ReadFile(ownerFile)
	if err != nil {
		t.Fatalf("读主人令牌文件失败: %v", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		t.Fatalf("主人令牌文件 %s 为空", ownerFile)
	}
	body, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		t.Fatalf("编码登录请求失败: %v", err)
	}
	resp, err := http.Post(
		fmt.Sprintf("http://127.0.0.1:%d/api/login", port),
		"application/json",
		bytes.NewReader(body),
	)
	if err != nil {
		t.Fatalf("调用门户登录接口失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("门户登录失败：HTTP %d（回执与令牌内容都不打印）", resp.StatusCode)
	}
	var view struct {
		Authenticated bool   `json:"authenticated"`
		Subject       string `json:"subject"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatalf("解析登录回执失败: %v", err)
	}
	if !view.Authenticated || view.Subject != "local-owner" {
		t.Fatalf("登录回执不符：authenticated=%v subject=%q", view.Authenticated, view.Subject)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "sump_owner" && c.Value != "" {
			return c.Name + "=" + c.Value
		}
	}
	t.Fatalf("登录回执没有会话 Cookie（HttpOnly Cookie 是门户的唯一会话凭据）")
	return ""
}

// httpDo 用给定的方法 / Cookie 发一次请求并关掉响应体（只关心状态码的断言用）。
func httpDo(t *testing.T, method, url, cookie, body string) int {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求 %s %s 失败: %v", method, url, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// sseEvent 是一条 SSE 事件（门户的 data 都是 JSON.stringify 的单行 JSON，event 名区分类型）。
type sseEvent struct {
	name string
	data string
}

// openSSE 用标准库打开事件流并后台读进通道。默认 http.Client 不带 Origin、Host 是
// 127.0.0.1:<port>——正好过门户的信任栅栏（Host 必须在回环 / 绑定地址）。
// 第四步 D：门户要求登录，cookie 是 portalLogin 拿到的会话 Cookie（空串表示不登录）。
func openSSE(t *testing.T, url, cookie string) <-chan sseEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("打开 SSE 失败: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("打开 SSE 状态码 %d", resp.StatusCode)
	}
	ch := make(chan sseEvent, 64)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		// roster 事件是单行 JSON，名册里的服务越多越长（三进程栈之后 memory 域就有
		// session / experience / memory 三张卡）。Scanner 默认单行上限 64KB，超了会静默
		// 结束扫描、把流当"已关闭"——这里给足缓冲并报出真实错误，别把"读不下"当成"断了"。
		sc.Buffer(make([]byte, 0, 256*1024), 8*1024*1024)
		defer func() {
			if err := sc.Err(); err != nil {
				t.Logf("SSE 读取中断: %v", err)
			}
		}()
		name := ""
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event:"):
				name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				select {
				case ch <- sseEvent{name: name, data: strings.TrimSpace(strings.TrimPrefix(line, "data:"))}:
				default: // 缓冲区满也不阻塞读取（本测试只关心少数几条）
				}
			case line == "":
				name = ""
			}
		}
	}()
	return ch
}

// waitSSE 在超时内等一条满足条件的事件；流关闭或超时即失败。
func waitSSE(t *testing.T, ch <-chan sseEvent, timeout time.Duration, what string, ok func(sseEvent) bool) sseEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev, open := <-ch:
			if !open {
				t.Fatalf("SSE 流已关闭（等待 %s）", what)
			}
			if ok(ev) {
				return ev
			}
		case <-deadline:
			t.Fatalf("等待 SSE %s 超时（%s）", what, timeout)
		}
	}
}

// TestPortalChainE2E：门户全链路回程——POST 受理回执 + SSE 收到与假 LLM 固定答复一致的 deliver。
//
// 严格模式（第四步 B）：中心 / session / experience / reasoner / 门户全部用登记身份启动
// （门户用 h.Args("frontend") 传 -key / -enroll / -auth-mode strict），测试不再裸拨号。
func TestPortalChainE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "frontend")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	alBin := buildService(t, "github.com/NouSart/sump/reasoner")
	fakeLLM := startFakeDeepSeek(t, false) // 每轮直接回文本，不开工具轮

	scPort := freePort(t)
	alPort := freePort(t)
	fePort := freePort(t)
	centerURL := spv2URL(scPort)
	reasonerURL := spv2URL(alPort)
	feURL := spv2URL(fePort)

	startProc(t, scBin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", scPort),
		"-settings", filepath.Join(t.TempDir(), "settings.json"),
	)...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)

	// session / experience 先起：reasoner 的记忆往返要能从名册解析到它们。
	_, _ = startStrictSessionStack(t, h, centerURL)

	startProc(t, alBin, append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", alPort),
		"-center", centerURL,
		"-llm-base", fakeLLM.URL(),
		"-llm-key", "test-key",
		"-llm-model", "fake-model",
		"-secret-file", filepath.Join(t.TempDir(), "reasoner-secret.json"),
		"-reflect=false", // 复盘会多花一次模型调用；门户用例只验界面链路
	)...)
	waitWSReady(t, reasonerURL, 60*time.Second)

	// 门户（Node 进程，同样以 strict 口径注册并签名出站）。
	startFrontendProc(t, h, centerURL, fePort)
	waitWSReady(t, feURL, 60*time.Second)

	h.WaitRosterHas(t, "reasoner", 60*time.Second)
	h.WaitRosterHas(t, "session", 10*time.Second)
	h.WaitRosterHas(t, "experience", 10*time.Second)
	h.WaitRosterHas(t, "frontend", 60*time.Second)

	feBase := fmt.Sprintf("http://127.0.0.1:%d", fePort)

	// 第四步 D：未登录时受保护接口一律 401（门禁在服务端，不靠界面藏按钮），
	// 首页跳到登录页，登录页本身可达并写明主人令牌文件的位置。
	for _, path := range []string{"/api/overview", "/api/tasks", "/api/history", "/api/events"} {
		if code := httpDo(t, http.MethodGet, feBase+path, "", ""); code != http.StatusUnauthorized {
			t.Fatalf("未登录访问 %s 应回 401，实际 %d", path, code)
		}
	}
	if code := httpDo(t, http.MethodPost, feBase+"/api/message", "", `{"text":"未登录不该被受理"}`); code != http.StatusUnauthorized {
		t.Fatalf("未登录 POST /api/message 应回 401，实际 %d", code)
	}
	if code := httpDo(t, http.MethodGet, feBase+"/login", "", ""); code != http.StatusOK {
		t.Fatalf("登录页应无需登录即可访问（否则没路可走），实际 %d", code)
	}

	// 用引导生成的主人令牌登录，之后的请求都带上会话 Cookie。
	cookie := portalLogin(t, fePort, ownerTokenPath(t, h))

	// 先订阅 SSE 再发消息（deliver 只推给当时的订阅者，不补发）。
	sse := openSSE(t, feBase+"/api/events", cookie)

	// 等门户自己的名册视图里出现 reasoner（jumpTo 按它本地名册解析地址）——避免与
	// 门户处理注册回执的时序抢跑。
	waitSSE(t, sse, 60*time.Second, "门户名册含 reasoner", func(ev sseEvent) bool {
		if ev.name != "roster" {
			return false
		}
		var r struct {
			Services []struct {
				Name string `json:"name"`
			} `json:"services"`
		}
		if json.Unmarshal([]byte(ev.data), &r) != nil {
			return false
		}
		for _, s := range r.Services {
			if s.Name == "reasoner" {
				return true
			}
		}
		return false
	})

	// POST /api/message：只应回受理回执（不等 LLM），最终回答从 SSE 回来。
	postReq, err := http.NewRequest(http.MethodPost, feBase+"/api/message", strings.NewReader(`{"text":"你好"}`))
	if err != nil {
		t.Fatal(err)
	}
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("Cookie", cookie)
	resp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var ack struct {
		OK             bool   `json:"ok"`
		ConversationID string `json:"conversationId"`
		Error          string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
		t.Fatal(err)
	}
	if !ack.OK {
		t.Fatalf("POST /api/message 未被受理（HTTP %d）: %+v", resp.StatusCode, ack)
	}

	// 断言：SSE 出现 deliver 事件，文本 = 假 LLM 的固定答复。
	const fakeReply = "E2E 最终答复" // 与 startFakeDeepSeek 的固定答复一致
	ev := waitSSE(t, sse, 60*time.Second, "deliver 事件", func(ev sseEvent) bool { return ev.name == "deliver" })
	var dm struct {
		Text           string `json:"text"`
		ConversationID string `json:"conversationId"`
	}
	if err := json.Unmarshal([]byte(ev.data), &dm); err != nil {
		t.Fatal(err)
	}
	if dm.Text != fakeReply {
		t.Fatalf("SSE deliver 文本不符: %q（want %q；若是“[交付失败] …”说明回答没回到门户）", dm.Text, fakeReply)
	}
}
