package tests

// 起栈 helper：session + experience 两个独立进程，各自 -center 接入同一个
// 设置中心（先起二者并等它们出现在名册里）——不再有 memory 门面（已整模块删除）。
//
// 本文件还带两件迁移期工具：
//   - callService：指定 to 服务名的原生调用（spv2 校验 to 必须是目标服务本名）；
//   - composeExperience：reasoner 式上下文拼装的测试镜像——session.context 只回基座，
//     experience.inject 出四节，记忆块的拼装与插入位置由调用方（生产里是 reasoner，
//     这里是测试）完成。逻辑照抄 src/reasoner/server/context_assemble.go 的
//     BuildMemory / Inject / recallQuery（不 import 业务模块，只按线协议说话）。

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// startSessionStack 起 session + experience 两进程（临时库）并返回各自的 WS URL。
//
// 第四步 B 起服务默认 strict（入站 hello 验签），而本函数配的是**不做身份登记的替身中心**：
// 用它起的栈只适用于验 method / 记忆行为的用例（客户端裸拨号 + 自报 from）。
// 需要验连接认证 / 能力令牌的用例请用 startStrictSessionStack（登记身份 + 真令牌）。
func startSessionStack(t *testing.T, centerURL string) (sessionURL, experienceURL string) {
	t.Helper()
	dir := t.TempDir()
	s, e, _, _ := startSessionStackProcs(t, centerURL,
		filepath.Join(dir, "memory.db"), filepath.Join(dir, "experience.db"))
	return s, e
}

// startSessionStackAt 与 startSessionStack 相同，但由调用方指定两份库路径（用于检查库隔离）。
func startSessionStackAt(t *testing.T, centerURL string, dbFile, sharedFile string) (sessionURL, experienceURL string) {
	t.Helper()
	s, e, _, _ := startSessionStackProcs(t, centerURL, dbFile, sharedFile)
	return s, e
}

// startSessionStackProcs 同 startSessionStackAt，但额外返回两个子进程句柄
// （供需要主动杀进程的用例使用）。
func startSessionStackProcs(t *testing.T, centerURL string, dbFile, sharedFile string) (
	sessionURL, experienceURL string,
	sessCmd, expCmd *exec.Cmd,
) {
	t.Helper()
	sessBin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	expBin := buildService(t, "github.com/NouSart/sump/experience/cmd/experience")

	sessPort := freePort(t)
	expPort := freePort(t)
	sessionURL = spv2URL(sessPort)
	experienceURL = spv2URL(expPort)

	// 1. 起 session
	sessCmd = startProc(t, sessBin,
		"-name", "session",
		"-addr", fmt.Sprintf("127.0.0.1:%d", sessPort),
		"-center", centerURL,
		"-db", dbFile,
		"-history", "12",
		// 替身中心不登记身份公钥：入站认证只能是 off（客户端裸拨号、from 即自称）。
		// 验连接认证的用例走 startStrictSessionStack。
		"-auth-mode", "off",
	)
	waitWSReady(t, sessionURL, 60*time.Second)

	// 2. 起 experience
	expCmd = startProc(t, expBin,
		"-name", "experience",
		"-addr", fmt.Sprintf("127.0.0.1:%d", expPort),
		"-center", centerURL,
		"-db", dbFile,
		"-shared-db", sharedFile,
		"-auth-mode", "off",
	)
	waitWSReady(t, experienceURL, 60*time.Second)

	// 3. 等 session 与 experience 都注册到名册
	obs := dialSPV2(t, centerURL)
	waitRosterHas(t, obs, "session", 30*time.Second)
	waitRosterHas(t, obs, "experience", 30*time.Second)
	_ = obs.Close()

	return sessionURL, experienceURL, sessCmd, expCmd
}

// ---------- 严格模式（第四步 B）：同样的两进程栈，服务用助手的登记身份启动 ----------

// startStrictSessionStack 在严格模式（-auth-mode strict + 注册令牌 + 独立密钥文件）下起
// session + experience 两进程（临时库）并返回各自的 WS URL。
// 名字 "session" / "experience" 必须已由 h.Enroll 登记、h.Bootstrap 生成过引导材料。
func startStrictSessionStack(t *testing.T, h *authHarness, centerURL string) (sessionURL, experienceURL string) {
	t.Helper()
	dir := t.TempDir()
	s, e, _, _ := startStrictSessionStackProcs(t, h, centerURL,
		filepath.Join(dir, "memory.db"), filepath.Join(dir, "experience.db"))
	return s, e
}

// startStrictSessionStackAt 与 startStrictSessionStack 相同，但由调用方指定两份库路径。
func startStrictSessionStackAt(t *testing.T, h *authHarness, centerURL, dbFile, sharedFile string) (sessionURL, experienceURL string) {
	t.Helper()
	s, e, _, _ := startStrictSessionStackProcs(t, h, centerURL, dbFile, sharedFile)
	return s, e
}

// startStrictSessionStackProcs 同 startStrictSessionStackAt，但额外返回两个子进程句柄
// （供需要主动杀进程的用例使用）。
func startStrictSessionStackProcs(t *testing.T, h *authHarness, centerURL, dbFile, sharedFile string) (
	sessionURL, experienceURL string,
	sessCmd, expCmd *exec.Cmd,
) {
	t.Helper()
	sessBin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	expBin := buildService(t, "github.com/NouSart/sump/experience/cmd/experience")

	sessPort := freePort(t)
	expPort := freePort(t)
	sessionURL = spv2URL(sessPort)
	experienceURL = spv2URL(expPort)

	// 1. 起 session（严格模式：注册令牌 + 自己的签名密钥）
	sessCmd = startProc(t, sessBin, append(h.Args("session"),
		"-name", "session",
		"-addr", fmt.Sprintf("127.0.0.1:%d", sessPort),
		"-center", centerURL,
		"-db", dbFile,
		"-history", "12",
	)...)
	waitWSReady(t, sessionURL, 60*time.Second)

	// 2. 起 experience
	expCmd = startProc(t, expBin, append(h.Args("experience"),
		"-name", "experience",
		"-addr", fmt.Sprintf("127.0.0.1:%d", expPort),
		"-center", centerURL,
		"-db", dbFile,
		"-shared-db", sharedFile,
	)...)
	waitWSReady(t, experienceURL, 60*time.Second)

	// 3. 等 session 与 experience 都注册到名册（strict 观察者口径）
	h.WaitRosterHas(t, "session", 30*time.Second)
	h.WaitRosterHas(t, "experience", 30*time.Second)

	return sessionURL, experienceURL, sessCmd, expCmd
}

// callService 向指定服务发一次原生调用并解回执（to 必须是目标服务本名）。
// 与 stubCaller.callTo 的区别只在 from 可指定。
func callService(t *testing.T, url, from, to, work, method string, in, out any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := spv2.Dial(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close()
	frame, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef(to), method, in)
	if err != nil {
		return err
	}
	resp, err := conn.Call(ctx, frame)
	if err != nil {
		return err
	}
	if out != nil {
		return protocol.DecodeRaw(resp.Body, out)
	}
	return nil
}

// callContextComposed 取一次完整上下文：session.context 基座 + experience 现注入。
// 错误原样返回（基座失败就不拼装）；completed 只补 ACK，不调 experience。
func callContextComposed(t *testing.T, sessionURL, experienceURL, from, work string, req protocol.ContextRequest, out *protocol.ContextResponse) error {
	t.Helper()
	if err := callService(t, sessionURL, from, "session", work, "context", req, out); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return composeExperience(ctx, experienceURL, from, work, out)
}

// mustComposeExperience 是 composeExperience 的测试断言版：拼装失败即 Fatal。
func mustComposeExperience(t *testing.T, experienceURL, from, work string, resp *protocol.ContextResponse) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := composeExperience(ctx, experienceURL, from, work, resp); err != nil {
		t.Fatalf("experience 注入失败: %v", err)
	}
}

// injectResultMini 是 experience.inject 回执的最小本地投影
// （照抄 src/experience/payloads/payloads.go 的 InjectResult 线形状）。
type injectResultMini struct {
	Core       []string `msgpack:"core,omitempty"`
	Relevant   []string `msgpack:"relevant,omitempty"`
	Experience []string `msgpack:"experience,omitempty"`
	Others     []string `msgpack:"others,omitempty"`
}

// composeExperience 在 session 基座上做 reasoner 式拼装：调 experience.inject 取四节，
// 拼成一条 system 记忆块插进消息链。completed 直通（不读快照、不调 experience）。
func composeExperience(ctx context.Context, experienceURL, from, work string, resp *protocol.ContextResponse) error {
	if resp.Completed {
		return nil
	}
	conn, err := spv2.Dial(ctx, experienceURL)
	if err != nil {
		return err
	}
	defer conn.Close()
	return composeExperienceOn(ctx, conn, from, work, resp)
}

// composeExperienceOn 与 composeExperience 相同，但用调用方给的一条已建立的连接
// （严格模式下这条连接必须由 h.DialAs 以 from 身份签名建立；off 模式的裸连接照旧）。
func composeExperienceOn(ctx context.Context, conn *spv2.Client, from, work string, resp *protocol.ContextResponse) error {
	if resp.Completed {
		return nil
	}
	cid := strings.TrimSpace(resp.Task.ConversationID)
	if cid == "" {
		cid = "default"
	}
	frame, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("experience"), "inject", map[string]any{
		"viewer": from, "origin": cid, "query": recallQueryText(resp.Messages),
	})
	if err != nil {
		return err
	}
	reply, err := conn.Call(ctx, frame)
	if err != nil {
		return err
	}
	var injected injectResultMini
	if err := protocol.DecodeRaw(reply.Body, &injected); err != nil {
		return err
	}
	memoryText := buildMemoryText(injected.Core, injected.Relevant, injected.Experience, injected.Others)
	resp.Messages = injectMemoryBlock(resp.Messages, memoryText)
	return nil
}

// recallQueryText 取最后一条非空 user 消息作为召回查询（与 reasoner 同口径）。
func recallQueryText(messages []protocol.LLMMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" && strings.TrimSpace(messages[i].Content) != "" {
			return messages[i].Content
		}
	}
	return ""
}

// buildMemoryText 组装记忆文本：核心记忆 + 相关记忆 + 经验线头 + 其他会话。
// 与 src/reasoner/server/context_assemble.go 的 BuildMemory(nil, …) 等价。
func buildMemoryText(core, relevant, experience, others []string) string {
	var sections []string
	if len(core) > 0 {
		sections = append(sections, "（核心记忆）\n"+strings.Join(core, "\n"))
	}
	if len(relevant) > 0 {
		sections = append(sections, "（相关记忆）\n"+strings.Join(relevant, "\n"))
	}
	if len(experience) > 0 {
		sections = append(sections, "（经验线头）\n"+
			"以下是以前干过的同类事，每条一行；想深挖就调 experience__dig（按 id）。\n"+
			strings.Join(experience, "\n"))
	}
	if len(others) > 0 {
		sections = append(sections, "（其他会话）\n"+
			"这些是别的会话**在做什么**的摘要；你看不到它们的对话、工具输出与文件。\n"+
			strings.Join(others, "\n"))
	}
	return strings.Join(sections, "\n\n")
}

// injectMemoryBlock 将记忆文本注入消息链：替换已有记忆块，否则插到第一条 system 之后。
// 与 src/reasoner/server/context_assemble.go 的 Inject 等价。
func injectMemoryBlock(messages []protocol.LLMMessage, memoryText string) []protocol.LLMMessage {
	const prefix = "【记忆】"
	out := make([]protocol.LLMMessage, 0, len(messages)+1)
	placed := false
	for _, m := range messages {
		if m.Role == "system" && strings.HasPrefix(m.Content, prefix) {
			if memoryText != "" && !placed {
				out = append(out, protocol.LLMMessage{Role: "system", Content: prefix + "\n" + memoryText})
				placed = true
			}
			continue
		}
		out = append(out, m)
		if memoryText != "" && !placed && m.Role == "system" {
			out = append(out, protocol.LLMMessage{Role: "system", Content: prefix + "\n" + memoryText})
			placed = true
		}
	}
	if memoryText != "" && !placed {
		out = append([]protocol.LLMMessage{{Role: "system", Content: prefix + "\n" + memoryText}}, out...)
	}
	return out
}
