// 跨会话共享经验库的真进程端到端：两个 conversation_id 之间到底共享什么。
//
// 这条用例守的是**边界**，不是功能：
//
//	A 会话存原文 + 发布摘要 → B 会话 recall → 记忆块里有摘要，**没有** A 的原文、会话 id、命令；
//	两个库文件真的分开了（会话库里有 messages，共享库里没有）；
//	删掉共享物后 B 立刻看不到。
package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// 严格模式（第四步 B）：中心 / session / experience 用登记身份启动；探针（probe）
// 以登记身份签名连接 session 与 experience（from.id 必须等于连接身份），断言不变。
func TestSharedExperienceE2E(t *testing.T) {
	h := newAuthHarness(t)
	// qq 是「入口」这一侧的真实身份：目录里要显示它的展示名，就得有一个登记过的 qq
	// 在名册里把展示名声明出来（没有它，目录只能原样显示服务名，见下面的桩服务）。
	h.Enroll("settings-center", "session", "experience", "probe", "qq")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	scPort := freePort(t)
	centerURL := spv2URL(scPort)

	dir := t.TempDir()
	privDB := filepath.Join(dir, "memory.db")
	sharedDB := filepath.Join(dir, "experience.db")
	startProc(t, scBin, append(h.CenterArgs(t), "-addr", fmt.Sprintf("127.0.0.1:%d", scPort))...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)

	// 入口（qq）的展示名由它自己在名册名片上声明，经验服务只按名册渲染（src/experience/
	// share.go 的 entryLabel）：名册里没有带 title 的 qq 时原样显示服务名，目录里就是
	// 「qq「…」」。所以这里让栈里真的有一个 qq——走与真实服务相同的注册路径（登记身份 +
	// 注册令牌 + 验签公钥 + 门户标签），名片上声明展示名「QQ」。与模块内集成用例
	// （src/experience/tests 的 declareEntry）同一口径。
	//
	// 必须在 session / experience 之前注册：两个服务的初始名册直接来自各自 register 的
	// 回执（src/service/spv2_center.go 的 setRoster），这样注入时名册里已经有 qq，不必赌
	// 后续广播的到达时机。
	qqStub := newStubServer(t, "qq", "QQ 入口替身（只在名片上声明展示名，不参与业务链路）")
	h.RegisterStubAs(t, qqStub, wsURL(serveStub(t, qqStub)), "QQ")

	sessURL, expURL := startStrictSessionStackAt(t, h, centerURL, privDB, sharedDB)
	h.WaitRosterHas(t, "session", 60*time.Second)
	h.WaitRosterHas(t, "experience", 60*time.Second)

	// 探针的两条连接各建一次（probe 身份），后面的每次调用都复用它们。
	sessClient := h.DialAs(t, "probe", sessURL)
	expClient := h.DialAs(t, "probe", expURL)

	const (
		ownerCid = "qq:private:42"
		otherCid = "frontend:private:owner"
		secret   = "机密原文：数据库口令是 hunter2"
	)
	// 1) A 会话留一条原文（只该待在自己的会话库里）。走完整 context 链路落库，
	// 这样原文属于 A 的 work，后续 A 自己 recall 时基座里还能看到。
	if _, err := recallOnceOn(t, sessClient, expClient, secret, ownerCid); err != nil {
		t.Fatalf("预置 A 会话原文失败: %v", err)
	}
	// 2) A 发布摘要（复盘在真实链路里做的同一件事）。
	rp := experienceCallStrict(t, h, expURL, "publish_session", protocol.PublishSessionPayload{
		ConversationID: ownerCid,
		TaskID:         "task-e2e-shared",
		Title:          "排查 embedding",
		Goal:           "排查 embedding 缺模型的报错",
		Outcome:        "已定位到模型文件缺失",
		Capabilities:   []string{"shell", "files"},
	})
	if !rp.OK {
		t.Fatalf("publish_session 失败: %s", rp.Error)
	}

	// 3) B 会话 recall：看到摘要，看不到原文。
	block := recallEventuallyOn(t, sessClient, expClient, "继续改门户", otherCid, func(b string) bool {
		return strings.Contains(b, "（其他会话）")
	})
	if !strings.Contains(block, "QQ「排查 embedding」") {
		t.Fatalf("目录里应有 A 的摘要:\n%s", block)
	}
	if !strings.Contains(block, "已定位到模型文件缺失") {
		t.Fatalf("应带上做到哪了:\n%s", block)
	}
	for _, banned := range []string{secret, ownerCid, "hunter2"} {
		if strings.Contains(block, banned) {
			t.Fatalf("泄漏了别的会话的东西 %q:\n%s", banned, block)
		}
	}

	// 4) 库文件是真的分开的：会话库有 messages，共享库里没有这张表。
	//
	// SQLite 把建表语句原文存在 sqlite_master 里，所以直接看文件字节就能判断
	// "这张表在不在"——不必给测试模块加一个 sqlite 驱动依赖。
	if !fileContains(t, privDB, "CREATE TABLE messages") {
		t.Fatal("会话库里应有 messages 表")
	}
	if !fileContains(t, sharedDB, "CREATE TABLE shared_tasks") {
		t.Fatal("共享库里应有会话目录表")
	}
	if fileContains(t, sharedDB, "CREATE TABLE messages") {
		t.Fatal("共享库里不该有 messages 表（原文只在会话库）")
	}
	if fileContains(t, sharedDB, "CREATE TABLE tasks") {
		t.Fatal("共享库里不该有 tasks 表")
	}

	// 5) 删掉共享物：B 立刻看不到（而不是等下次复盘）。
	rp = experienceCallStrict(t, h, expURL, "shared_forget", map[string]any{"session_id": ownerCid})
	if !rp.OK {
		t.Fatalf("shared_forget 失败: %s", rp.Error)
	}
	var after sharedSessionsResultMini
	rp = experienceCallStrict(t, h, expURL, "shared_sessions", map[string]any{"exclude": otherCid})
	if !rp.OK {
		t.Fatalf("shared_sessions 失败: %s", rp.Error)
	}
	if err := protocol.DecodeRaw(rp.Data, &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Sessions) != 0 {
		t.Fatalf("删完目录应为空: %+v", after.Sessions)
	}

	// 6) 原文并没有丢：A 自己 recall 时基座历史里还在（只是别的会话读不到）。
	// 这条与上面一起构成"私有 / 共享"的完整对照——不然"看不到原文"可能只是因为它根本没存下来。
	own, err := contextOn(t, sessClient, func(ctx context.Context, work string, resp *protocol.ContextResponse) error {
		return composeExperienceOn(ctx, expClient, "probe", work, resp)
	}, "继续", ownerCid)
	if err != nil {
		t.Fatalf("A 自己的 context 失败: %v", err)
	}
	var ownText strings.Builder
	for _, m := range own.Messages {
		ownText.WriteString(m.Content)
		ownText.WriteString("\n")
	}
	if !strings.Contains(ownText.String(), secret) {
		t.Fatalf("A 自己的基座历史应还含原文: %s", ownText.String())
	}
	if strings.Contains(ownText.String(), "（其他会话）") {
		t.Fatalf("自己的会话不该在「其他会话」一节里出现自己:\n%s", ownText.String())
	}
}

// fileContains 在文件字节里找一段文本（SQLite 的建表语句是明文存在 sqlite_master 里的）。
func fileContains(t *testing.T, path, needle string) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	return strings.Contains(string(data), needle)
}
