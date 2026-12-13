package tests

// 执行类入口的能力检查（第四步 D，shell 侧）：run 要求 `shell` 能力。
//
// 三条放行/拒绝边界各自验一次，且拒绝必须**零副作用**（命令没执行、没占名额、
// 没进控制面账本、没有任何补报）：
//   - 调用方自己签发的 shell 令牌 → 受理并真的执行；
//   - 不带令牌 → permission_denied，命令不执行；
//   - guest 令牌（caps 为空）→ permission_denied；
//   - 令牌签发者是无关服务（既不是调用方自己，也不是本服务的 work 入口）→ permission_denied。
//
// 「work 的入口」在这类执行服务上的形态就是调用方自己：入口服务（门户 / qq / reasoner）
// 替自己的主体调用 shell 时，令牌的 iss 就是它的连接身份。shell 没有 work 账本，解析不出
// 别的入口服务，也不假装知道（见 service.RequireCap 的注释）。

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/shell/server"
	"github.com/NouSart/sump/spv2"
)

// sendRun 以裸客户端发一帧 run（调用方 from 固定为 caller，令牌由用例给）。
func sendRun(t *testing.T, c *spv2.Client, from, token string, payload protocol.ShellRunPayload) error {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef("shell"), "run", payload)
	if err != nil {
		t.Fatal(err)
	}
	f.Cap = token
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = c.Call(ctx, f)
	return err
}

// assertNoRunSideEffect 断言一次被拒的 run 什么都没留下：
// 命令没执行（标记文件不存在）、没有在跑的命令、调用方一条补报都没收到。
func assertNoRunSideEffect(t *testing.T, cl *caller, s *server.Server, marker string) {
	t.Helper()
	time.Sleep(300 * time.Millisecond) // 给"偷偷执行了"留出暴露窗口
	if n := countLines(t, marker); n != 0 {
		t.Fatalf("被拒的 run 竟然执行了命令（%s 有 %d 行）", marker, n)
	}
	if n := s.RunningCount(); n != 0 {
		t.Fatalf("被拒的 run 占了执行名额：在跑 %d 条", n)
	}
	assertNoReports(t, cl, 300*time.Millisecond)
}

// TestRunAcceptsShellTokenFromCaller：调用方自己签发的 shell 令牌 → 受理并执行。
func TestRunAcceptsShellTokenFromCaller(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "cap-ok.txt")
	shellExe, command := appendLineCommand(t, marker)
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "reasoner") // 入口服务替自己的主体发起，iss = 自己的连接身份
	s := startShell(t, sc, server.Config{Root: root, Shell: shellExe, Approver: allowAll{}})

	// 这里显式取令牌而不是用自动补全：断言"签发者 = 调用方连接身份"这条口径本身。
	c := sc.dialRaw(t, "reasoner", s.WsURL())
	token := sc.shellToken(t, "reasoner")
	if err := sendRun(t, c, "reasoner", token, protocol.ShellRunPayload{Command: command}); err != nil {
		t.Fatalf("带自己签发的 shell 令牌应被受理: %v", err)
	}
	done := waitReport(t, cl, "done")
	if !done.Final {
		t.Fatalf("done 应为终态: %+v", done)
	}
	if n := countLines(t, marker); n != 1 {
		t.Fatalf("受理后命令应真的执行一次（%s 应为 1 行，实际 %d 行）", marker, n)
	}
}

// TestRunWithoutShellTokenDenied：不带令牌 → permission_denied 且零副作用。
func TestRunWithoutShellTokenDenied(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "cap-none.txt")
	shellExe, command := appendLineCommand(t, marker)
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: root, Shell: shellExe, Approver: allowAll{}})
	c := sc.dialRaw(t, "caller", s.WsURL())

	err := sendRun(t, c, "caller", "", protocol.ShellRunPayload{Command: command})
	if !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("不带令牌的 run 应回 permission_denied，实际 %v", err)
	}
	if !containsCapName(err.Error()) {
		t.Fatalf("错误信息应点名缺少的能力 %q: %v", protocol.CapShell, err)
	}
	assertNoRunSideEffect(t, cl, s, marker)
}

// TestRunGuestTokenDenied：guest 令牌（caps 为空）→ permission_denied 且零副作用。
// 群聊降权的验收点之一：持 guest 令牌绕过模型直调 shell 也必须被协议入口拒掉。
func TestRunGuestTokenDenied(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "cap-guest.txt")
	shellExe, command := appendLineCommand(t, marker)
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: root, Shell: shellExe, Approver: allowAll{}})
	c := sc.dialRaw(t, "caller", s.WsURL())

	guest, err := protocol.SignCapability(sc.ids.seed("caller"), protocol.CapabilityClaims{
		V: 1, Iss: "caller", Sub: "guest:42", Role: protocol.RoleGuest,
		Caps: []string{}, Exp: time.Now().Add(time.Hour).Unix(), Jti: spv2.NewID(),
	})
	if err != nil {
		t.Fatal(err)
	}

	runErr := sendRun(t, c, "caller", guest, protocol.ShellRunPayload{Command: command})
	if !spv2.IsCode(runErr, spv2.CodePermissionDenied) {
		t.Fatalf("guest 令牌的 run 应回 permission_denied，实际 %v", runErr)
	}
	if !containsCapName(runErr.Error()) {
		t.Fatalf("错误信息应点名缺少的能力 %q: %v", protocol.CapShell, runErr)
	}
	assertNoRunSideEffect(t, cl, s, marker)
}

// TestRunTokenFromUnrelatedIssuerDenied：签发者不是调用方自己（也不是本服务的 work 入口）
// → 令牌对本次调用无效，按"没有能力"拒绝，零副作用。
func TestRunTokenFromUnrelatedIssuerDenied(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "cap-unrelated.txt")
	shellExe, command := appendLineCommand(t, marker)
	sc := startStubCenter(t)
	cl := startCaller(t, sc, "caller")
	s := startShell(t, sc, server.Config{Root: root, Shell: shellExe, Approver: allowAll{}})
	c := sc.dialRaw(t, "caller", s.WsURL())

	sc.ensureCaller(t, "files") // 无关服务：名册里有公钥、令牌能验签，但它不是本次调用方
	// 名册广播是异步的：等 shell 真的收到 files 再发调用。否则 shell 看到的是
	// 「签发者不在名册里」——同样是拒绝，但不是本用例要验的那条理由（签发者不是调用方）。
	waitRoster(t, s.Service, "files")
	token := sc.shellToken(t, "files")
	err := sendRun(t, c, "caller", token, protocol.ShellRunPayload{Command: command})
	if !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("无关签发者的令牌应回 permission_denied，实际 %v", err)
	}
	if !containsCapName(err.Error()) {
		t.Fatalf("错误信息应点名缺少的能力 %q: %v", protocol.CapShell, err)
	}
	assertNoRunSideEffect(t, cl, s, marker)
}

// containsCapName 判断错误信息里有没有点名 shell 能力（不依赖具体措辞）。
func containsCapName(msg string) bool {
	return strings.Contains(msg, protocol.CapShell)
}
