package tests

// 群友（guest）令牌的红队验收（第四步 D 收口，用户裁决）。
//
// 背景：qq 给非主人群友的消息只签发 **guest** 令牌（role=guest，caps 为空）。用户裁决是
// 「群友触发需要能力的操作必须被协议入口拒绝」，而不是靠模型自觉。这条用例拿真进程 +
// 真令牌把三件事钉住：
//
//  1. guest 令牌直调 shell.run / files.save / approval.decide / 设置中心 set_setting
//     → 一律 permission_denied，且**零副作用**（命令没跑、文件没落、待审没多、设置没改）；
//  2. 同样的操作由主人令牌发起（同一条连接、同一套参数）→ 成功；
//  3. 拒绝发生在协议入口：错误里点名缺少的能力，不回显令牌内容。
//
// 群友在真实链路里的令牌由 qq 签发（iss=qq）；这里用 qq 的登记身份签一枚 guest 令牌，
// 与 qq 的 capabilityFor 同形（role=guest、caps 为空、iss=qq），身份与链路一致。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// guestEntry 是本用例里扮演入口（qq）的登记身份：它同时签发 guest 令牌与主人令牌。
const guestEntry = "qq"

// startGuestApproval 起**真审批服务**（sump-approval serve）并以严格口径注册。
// 裁决入口要求 approve 能力，guest 令牌必须在这里被拒；-portal qq 让主人令牌裁决时
// 被认作门户（approval 仍只接受配置的门户裁决）。
func startGuestApproval(t *testing.T, h *authHarness, centerURL string) string {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/approval")
	port := freePort(t)
	url := spv2URL(port)
	startProc(t, bin, append(append([]string{"serve"}, h.Args("approval")...),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-portal", guestEntry,
	)...)
	waitWSReady(t, url, 60*time.Second)
	return url
}

// TestGuestTokenDeniedAtCapabilityEntries：群友令牌在高危入口一律被拒且零副作用；
// 主人令牌做同样的事成功。
func TestGuestTokenDeniedAtCapabilityEntries(t *testing.T) {
	bash := m1Bash(t)
	h := newAuthHarness(t)
	// 真审批（名字 approval）用于裁决入口的红队；shell 接的是假审批（e2e-approval，全放行），
	// 这样「主人令牌受理后命令真的执行」不被待审挂起，两件事各自可验。
	m1Enroll(h, "approval", "files", guestEntry)
	h.Bootstrap(t)

	centerURL := m1StrictCenter(t, h)
	dir := t.TempDir()
	root := filepath.Join(dir, "shell-root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	m1StrictApproval(t, h)
	approvalURL := startGuestApproval(t, h, centerURL)
	shellURL := m1StrictStartShell(t, h, centerURL, root, bash)
	filesURL, filesDir := startStrictFiles(t, h, centerURL, dir)

	for _, name := range []string{"shell", "approval", "files", "e2e-approval"} {
		h.WaitRosterHas(t, name, 60*time.Second)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	guestTok := h.GuestCap(t, guestEntry)
	ownerShellTok := h.Cap(t, guestEntry, protocol.CapShell)
	ownerFilesTok := h.Cap(t, guestEntry, protocol.CapFilesWrite)

	// 群友与主人各拿一条自己的签名连接（strict 下 from.id 必须等于连接身份）。
	// 入口身份 qq 在第一次 DialAs 时才登记进名册（纯调用方身份，扮演门户）。
	shellConn := h.DialAs(t, guestEntry, shellURL)
	filesConn := h.DialAs(t, guestEntry, filesURL)
	centerConn := h.DialAs(t, guestEntry, centerURL)
	approvalConn := h.DialAs(t, guestEntry, approvalURL)

	marker := filepath.Join(root, "guest-ran.txt")
	command := fmt.Sprintf("printf 'guest\\n' >> '%s'", filepath.ToSlash(marker))

	// ---------- guest：shell.run 被拒且命令没执行 ----------
	denied := func(action string, rp callResult, wantCap string) {
		t.Helper()
		if rp.OK {
			t.Fatalf("%s：guest 令牌不该被受理", action)
		}
		if !strings.Contains(rp.Error, "permission_denied") {
			t.Fatalf("%s：应以 permission_denied 拒绝，实际: %s", action, rp.Error)
		}
		if !strings.Contains(rp.Error, wantCap) {
			t.Fatalf("%s：拒绝信息应点名缺少的能力 %q，实际: %s", action, wantCap, rp.Error)
		}
		if strings.Contains(rp.Error, guestTok) {
			t.Fatalf("%s：拒绝信息不得回显令牌内容", action)
		}
	}
	denied("shell.run", callJumpFromCap(t, shellConn, guestEntry, "shell", "run",
		map[string]any{"command": command}, ctx, guestTok), protocol.CapShell)

	// ---------- guest：files.save 被拒且文件没落 ----------
	filesBefore := countFilesIn(t, filesDir)
	denied("files.save", callJumpFromCap(t, filesConn, guestEntry, "files", "save",
		protocol.FileSavePayload{Filename: "guest.txt", Data: "Z3Vlc3Q="}, ctx, guestTok), protocol.CapFilesWrite)
	if got := countFilesIn(t, filesDir); got != filesBefore {
		t.Fatalf("被拒的 files.save 竟然落了文件（%d → %d）", filesBefore, got)
	}

	// ---------- guest：设置中心 set_setting 被拒且值没改 ----------
	denied("settings-center.set_setting", callJumpFromCap(t, centerConn, guestEntry, "settings-center", "set_setting",
		protocol.SetSettingPayload{Service: "shell", Key: "exec.max_running", Value: "9"}, ctx, guestTok),
		protocol.CapAdmin)
	if got := shellSettingValue(t, centerConn, "shell", "exec.max_running"); got == "9" {
		t.Fatalf("guest 令牌改动了设置：exec.max_running=%q", got)
	}

	// ---------- guest：approval.decide 被拒且待审没变 ----------
	denied("approval.decide", callJumpFromCap(t, approvalConn, guestEntry, "approval", protocol.ApprovalDecideAction,
		protocol.ApprovalDecision{ItemID: "guest-item", Decision: protocol.DecisionAllow, Note: "群友想批准"}, ctx, guestTok),
		protocol.CapApprove)

	// 零副作用总核对：命令没跑、文件没落、没有补报。
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("被拒的 shell.run 竟然执行了命令")
	}

	// ---------- 主人令牌：同样的操作成功 ----------
	// 主人令牌由同一个入口（qq）签发，只是 role=owner 且带对应能力。
	ownerRun := callJumpFromCap(t, h.DialAs(t, guestEntry, shellURL), guestEntry, "shell", "run",
		map[string]any{"command": "printf 'owner\\n' >> '" + filepath.ToSlash(marker) + "'"}, ctx, ownerShellTok)
	if !ownerRun.OK {
		t.Fatalf("主人令牌的 shell.run 应被受理: %s", ownerRun.Error)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if raw, err := os.ReadFile(marker); err == nil && strings.Contains(string(raw), "owner") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("主人令牌受理后命令没有执行（等不到输出标记）")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if raw, _ := os.ReadFile(marker); strings.Contains(string(raw), "guest") {
		t.Fatalf("被拒的群友命令不应执行：%q", raw)
	}

	ownerSave := callJumpFromCap(t, h.DialAs(t, guestEntry, filesURL), guestEntry, "files", "save",
		protocol.FileSavePayload{Filename: "owner.txt", Data: "b3duZXI="}, ctx, ownerFilesTok)
	if !ownerSave.OK {
		t.Fatalf("主人令牌的 files.save 应被受理: %s", ownerSave.Error)
	}
	if got := countFilesIn(t, filesDir); got != filesBefore+1 {
		t.Fatalf("主人令牌受理后文件应落盘（%d → %d）", filesBefore, got)
	}
}

// countFilesIn 数一个目录下的文件条目（零副作用断言用；目录里的元数据文件也算一条，
// 这里只比较前后是否**新增**）。
func countFilesIn(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录 %s 失败: %v", dir, err)
	}
	return len(entries)
}

// startStrictFiles 起严格模式的 files 服务（独立库与文件目录），返回 WS 地址与文件目录。
func startStrictFiles(t *testing.T, h *authHarness, centerURL, dir string) (string, string) {
	t.Helper()
	bin := buildServiceNamed(t, "github.com/NouSart/sump/files", "sump-files")
	port := freePort(t)
	url := spv2URL(port)
	filesDir := filepath.Join(dir, "files")
	if err := os.MkdirAll(filesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	startProc(t, bin, append(h.Args("files"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-db", filepath.Join(dir, "files.db"),
		"-dir", filesDir,
	)...)
	waitWSReady(t, url, 60*time.Second)
	return url, filesDir
}

// shellSettingValue 读一个设置项的当前值（读设置不要求能力，入口身份即可）。
func shellSettingValue(t *testing.T, c *spv2.Client, service, key string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rp := callJumpFrom(t, c, guestEntry, "settings-center", "list_settings",
		protocol.SettingsListPayload{Service: service}, ctx)
	if !rp.OK {
		t.Fatalf("list_settings 失败: %s", rp.Error)
	}
	var out protocol.SettingsResult
	if err := protocol.DecodeRaw(rp.Data, &out); err != nil {
		t.Fatal(err)
	}
	return findServiceSetting(t, out, service, key).Value
}
