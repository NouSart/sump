package tests

// M8 总测试：跨语言真进程——settings-center + session/experience（Go）+ embedding（Python，fake 后端）。
//
// 场景：session/experience 先起（名册无 embedding）→ Python embedding 后上线（热注册）→ remember 三条
// → 首次 recall 经 Python 服务懒补齐向量并语义排序 → resume 回观察者。
//
// 判别设计：查询 "apple" 时——
//   - "apple pie" 在 embedding 几何（词项集合）下重叠 → 必须命中；
//   - "apples are red" 是 bigram 子串命中、但词项集合不重叠 → **若走了 bigram 兜底它就会出现**，
//     所以"它不在"即证明本次召回走的是 embedding 路径（跨语言链路真的通了）。
//   - "天气好" 两边都不命中 → 不应出现。

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// pythonExe 选择运行 embedding 服务的解释器：仓库内 venv 优先（本地开发），
// 其次环境变量 SUMP_PYTHON，最后 PATH 上的 python（CI 用系统解释器 + pip 安装的依赖）。
func pythonExe(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	for _, c := range []string{
		filepath.Join(root, "src", "embedding", ".venv", "Scripts", "python.exe"),
		filepath.Join(root, "src", "embedding", ".venv", "bin", "python"),
	} {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	if env := os.Getenv("SUMP_PYTHON"); env != "" {
		return env
	}
	return "python"
}

// startEmbeddingProc 启动 Python embedding 服务（fake 后端——无模型依赖、确定性）。
func startEmbeddingProc(t *testing.T, centerURL string, port int) {
	t.Helper()
	cmd := exec.Command(pythonExe(t), "-m", "sump_embedding",
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-backend", "fake",
		"-heartbeat-ms", "1000",
	)
	cmd.Dir = filepath.Join(repoRoot(t), "src", "embedding")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 embedding 服务失败（%s）: %v（需要 Python ≥3.12 且已装 embedding 依赖，见 CONTRIBUTING.md）", cmd.Path, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
}

// startStrictEmbeddingProc 与 startEmbeddingProc 相同，但按严格模式启动：Python 服务同样
// 支持 -key / -enroll / -auth-mode，由 h.Args("embedding") 提供（h 必须已 Enroll 过
// "embedding" 并 Bootstrap 过），出站 hello 用同一份密钥签名。
func startStrictEmbeddingProc(t *testing.T, h *authHarness, centerURL string, port int) {
	t.Helper()
	args := append(h.Args("embedding"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-backend", "fake",
		"-heartbeat-ms", "1000",
	)
	cmd := exec.Command(pythonExe(t), append([]string{"-m", "sump_embedding"}, args...)...)
	cmd.Dir = filepath.Join(repoRoot(t), "src", "embedding")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 embedding 服务失败（%s）: %v（需要 Python ≥3.12 且已装 embedding 依赖，见 CONTRIBUTING.md）", cmd.Path, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
}

// ---------- 用例 ----------

// TestSemanticRecallCrossLanguageE2E：Go ↔ Python 跨语言语义召回全链（含热注册与懒补齐）。
//
// 严格模式（第四步 B）：中心 / session / experience / embedding 全部用登记身份启动；
// 测试探针以已登记的 probe 身份签名连接 session 与 experience（帧的 from.id 同样是 probe）。
func TestSemanticRecallCrossLanguageE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "embedding", "probe")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)

	dir := t.TempDir()
	scPort := freePort(t)
	embPort := freePort(t)
	centerURL := spv2URL(scPort)

	startProc(t, scBin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", scPort),
		"-settings", filepath.Join(dir, "settings.json"),
	)...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)

	// embedding 地址先给 experience：进程后上线，但地址固定；可验懒补齐。
	sessURL, expURL := startStrictSessionStack(t, h, centerURL)

	h.WaitRosterHas(t, "session", 60*time.Second)
	h.WaitRosterHas(t, "experience", 60*time.Second)

	// 写入三条（embedding 尚未上线 → 向量留空）。
	for _, content := range []string{"apple pie", "apples are red", "天气好"} {
		rp := experienceCallStrict(t, h, expURL, "remember", map[string]any{"kind": "偏好", "content": content})
		if !rp.OK {
			t.Fatalf("remember %q 失败: %s", content, rp.Error)
		}
	}

	// Python embedding 后上线：热注册 → 中心广播名册。
	startStrictEmbeddingProc(t, h, centerURL, embPort)
	waitWSReady(t, spv2URL(embPort), 60*time.Second)
	h.WaitRosterHas(t, "embedding", 60*time.Second)

	block := recallStableStrict(t, h, sessURL, expURL, "apple", "e2e-semantic-1")
	if !strings.Contains(block, "apple pie") {
		t.Fatalf("语义召回应命中「apple pie」: %q", block)
	}
	if strings.Contains(block, "apples are red") {
		t.Fatalf("出现「apples are red」= 走了 bigram 兜底（embedding 几何不命中它）: %q", block)
	}
	if strings.Contains(block, "天气好") {
		t.Fatalf("无关条目不应出现: %q", block)
	}
}

// experienceCall 直连 experience 发一次原生调用并等回执（短连接）。
// 经验类方法（remember / note / dig / lineheads / prune / publish_session / shared_*）都在 experience。
func experienceCall(t *testing.T, expURL, action string, input any) callResult {
	t.Helper()
	c := dialSPV2(t, expURL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return callJumpFrom(t, c, "e2e", "experience", action, input, ctx)
}

// recallStable 发起 context 并返回记忆块；名册广播存在毫秒级异步窗口——
// 若结果仍含 bigram 兜底特征（"apples are red"）则短暂重试，直到语义路径稳定或超时。
func recallStable(t *testing.T, sessURL, expURL, query, conv string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var lastBlock, lastErr string
	for time.Now().Before(deadline) {
		block, err := recallOnce(t, sessURL, expURL, query, conv)
		if err != nil {
			lastErr = err.Error()
			time.Sleep(200 * time.Millisecond)
			continue
		}
		lastBlock = block
		if block != "" && !strings.Contains(block, "apples are red") {
			return block
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待语义召回稳定失败；最后记忆块: %q；最后错误: %s", lastBlock, lastErr)
	return ""
}

// recallOnce 以 probe 的身份发起一次 context，同步取回拼装后的消息并提取记忆块。
func recallOnce(t *testing.T, sessURL, expURL, query, conv string) (string, error) {
	t.Helper()
	out, err := contextOnce(t, sessURL, expURL, query, conv)
	if err != nil {
		return "", err
	}
	for _, m := range out.Messages {
		if m.Role == "system" && strings.HasPrefix(m.Content, "【记忆】") {
			return m.Content, nil
		}
	}
	return "", nil
}

// contextOnce 跑一轮完整的 context/2（work_open → store → session.context 基座 →
// experience.inject 拼装），返回整份回执。
// 供既要记忆块又要基座消息的 e2e 用例共用（例如断言原文仍在自己的历史里）。
func contextOnce(t *testing.T, sessURL, expURL, query, conv string) (protocol.ContextResponse, error) {
	t.Helper()
	c := dialSPV2(t, sessURL)
	return contextOn(t, c, func(ctx context.Context, work string, resp *protocol.ContextResponse) error {
		return composeExperience(ctx, expURL, "probe", work, resp)
	}, query, conv)
}

// contextOn 是 context/2 的共享执行体：用调用方给的会话连接依次跑 work_open → store →
// session.context，再把基座回执交给 compose 拼装记忆块。from 固定为 probe（它同时是
// work_open 的 agent 与 store 的 Boss）；严格模式下这条连接必须由 h.DialAs 以 probe 身份建立。
func contextOn(t *testing.T, c *spv2.Client, compose func(ctx context.Context, work string, resp *protocol.ContextResponse) error, query, conv string) (protocol.ContextResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	work := "w-embed-" + conv
	var opened protocol.WorkOpenResult
	openRP := callWorkFrom(t, c, work, "probe", "session", "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: conv, TaskName: "语义召回", Boss: "probe",
	}, ctx)
	if !openRP.OK {
		return protocol.ContextResponse{}, fmt.Errorf("work_open 未被受理: %s", openRP.Error)
	}
	if err := protocol.DecodeRaw(openRP.Data, &opened); err != nil {
		return protocol.ContextResponse{}, fmt.Errorf("work_open 回执无法解码: %w", err)
	}
	storeRP := callWorkFrom(t, c, work, "probe", "session", "store", protocol.StorePayload{
		ConversationID: conv, Work: work, TaskID: opened.TaskID,
		ClientItemID: "probe:" + spv2.NewID(), Boss: "probe",
		Role: "user", Content: query,
	}, ctx)
	if !storeRP.OK {
		return protocol.ContextResponse{}, fmt.Errorf("store 未被受理: %s", storeRP.Error)
	}
	var stored protocol.StoreResult
	if err := protocol.DecodeRaw(storeRP.Data, &stored); err != nil {
		return protocol.ContextResponse{}, fmt.Errorf("store 回执无法解码: %w", err)
	}
	rp := callWorkFrom(t, c, work, "probe", "session", "context", protocol.ContextRequest{
		Work: work, Trigger: protocol.Trigger{Kind: "user", Item: stored.ItemID},
	}, ctx)
	if !rp.OK {
		return protocol.ContextResponse{}, fmt.Errorf("context 未被受理: %s", rp.Error)
	}
	var out protocol.ContextResponse
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		return protocol.ContextResponse{}, fmt.Errorf("context 回执无法解码: %w", err)
	}
	if err := compose(ctx, work, &out); err != nil {
		return protocol.ContextResponse{}, fmt.Errorf("experience 注入失败: %w", err)
	}
	return out, nil
}

// ---------- 严格模式的同构变体（探针用 probe 的登记身份签名连接） ----------

// experienceCallStrict 以 probe 的登记身份直连 experience 发一次原生调用并等回执。
func experienceCallStrict(t *testing.T, h *authHarness, expURL, action string, input any) callResult {
	t.Helper()
	c := h.DialAs(t, "probe", expURL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return callJumpFrom(t, c, "probe", "experience", action, input, ctx)
}

// recallStableStrict 与 recallStable 同口径，只是探针的两条连接都用 probe 的登记身份
// 建立（每条连接只建一次，重试只重发业务调用，不重建身份）。
func recallStableStrict(t *testing.T, h *authHarness, sessURL, expURL, query, conv string) string {
	t.Helper()
	sessClient := h.DialAs(t, "probe", sessURL)
	expClient := h.DialAs(t, "probe", expURL)
	deadline := time.Now().Add(30 * time.Second)
	var lastBlock, lastErr string
	for time.Now().Before(deadline) {
		block, err := recallOnceOn(t, sessClient, expClient, query, conv)
		if err != nil {
			lastErr = err.Error()
			time.Sleep(200 * time.Millisecond)
			continue
		}
		lastBlock = block
		if block != "" && !strings.Contains(block, "apples are red") {
			return block
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待语义召回稳定失败；最后记忆块: %q；最后错误: %s", lastBlock, lastErr)
	return ""
}

// recallOnceOn 用已建立的会话 / 经验连接发起一次 context，并提取拼装后的记忆块。
func recallOnceOn(t *testing.T, sessClient, expClient *spv2.Client, query, conv string) (string, error) {
	t.Helper()
	out, err := contextOn(t, sessClient, func(ctx context.Context, work string, resp *protocol.ContextResponse) error {
		return composeExperienceOn(ctx, expClient, "probe", work, resp)
	}, query, conv)
	if err != nil {
		return "", err
	}
	for _, m := range out.Messages {
		if m.Role == "system" && strings.HasPrefix(m.Content, "【记忆】") {
			return m.Content, nil
		}
	}
	return "", nil
}
