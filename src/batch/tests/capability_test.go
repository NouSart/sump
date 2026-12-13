package tests

// 执行类入口的能力检查（第四步 D，batch 侧）：run 要求 `shell` 能力。
//
// batch 的 run 会把每一项真的发给目标服务执行（外部动作），因此与 shell 同口径收口：
//   - 调用方自己签发的 shell 令牌 → 受理并真的执行；
//   - 不带令牌 → permission_denied，任务不建、目标服务零调用；
//   - guest 令牌（caps 为空）→ permission_denied；
//   - 令牌签发者是无关服务 → permission_denied。
//
// 只读查询（status / result / list）与 control 不要求能力，仍按既有身份规则。
// 「work 的入口」在这类执行服务上的形态就是调用方自己：入口服务替自己的主体调用 batch 时，
// 令牌的 iss 就是它的连接身份（batch 没有 work 账本，解析不出别的入口服务）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/batch/payloads"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// capBatchPayload 是一份对目标服务 worker.ok 的两项批量派发。
func capBatchPayload() payloads.BatchRunPayload {
	return payloads.BatchRunPayload{Service: "worker", Action: "ok", Items: items(2), Concurrency: 2}
}

// sendRunAs 以裸客户端发一帧 run（from 固定为 name，令牌由用例给）。
func sendRunAs(t *testing.T, c *spv2.Client, name, token string, p payloads.BatchRunPayload) (payloads.BatchRunResult, error) {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("batch"), "run", p)
	if err != nil {
		t.Fatal(err)
	}
	f.Cap = token
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		return payloads.BatchRunResult{}, err
	}
	var res payloads.BatchRunResult
	if err := protocol.DecodeRaw(resp.Body, &res); err != nil {
		t.Fatalf("受理回执解析失败: %v", err)
	}
	return res, nil
}

// listJobsAs 用裸客户端查任务队列（list 不要求能力，用它证明"任务没建"）。
func listJobsAs(t *testing.T, c *spv2.Client, name string) payloads.BatchListResult {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("batch"),
		"list", payloads.BatchListPayload{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		t.Fatalf("list 失败: %v", err)
	}
	var out payloads.BatchListResult
	if err := protocol.DecodeRaw(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// assertRunDenied 断言一次被拒的 run 零副作用：错误是 permission_denied 且点名 shell 能力、
// 目标服务一次都没被调用、队列里没有新建任务、调用方没有收到任何补报。
func assertRunDenied(t *testing.T, f *fixture, raw *spv2.Client, name string, reports chan protocol.AsyncResultPayload, err error) {
	t.Helper()
	if !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("应回 permission_denied，实际 %v", err)
	}
	if !strings.Contains(err.Error(), protocol.CapShell) {
		t.Fatalf("错误信息应点名缺少的能力 %q: %v", protocol.CapShell, err)
	}
	time.Sleep(200 * time.Millisecond) // 给"偷偷执行了"留出暴露窗口
	if n := f.target.count("ok"); n != 0 {
		t.Fatalf("被拒的 run 竟然调用了目标服务 %d 次", n)
	}
	if jobs := listJobsAs(t, raw, name); len(jobs.Jobs) != 0 {
		t.Fatalf("被拒的 run 不该建任务，队列里有 %d 个: %+v", len(jobs.Jobs), jobs.Jobs)
	}
	assertNoMoreReports(t, reports, 300*time.Millisecond)
}

// TestRunAcceptsShellTokenFromCaller：调用方自己签发的 shell 令牌 → 受理并真的执行。
func TestRunAcceptsShellTokenFromCaller(t *testing.T) {
	f := startFixture(t, nil)
	// 这里显式取令牌而不用自动补全：断言"签发者 = 调用方连接身份"这条口径本身。
	raw := f.center.dialRaw(t, "probe", f.batch.WsURL())
	token := f.center.shellToken(t, "probe")

	res, err := sendRunAs(t, raw, "probe", token, capBatchPayload())
	if err != nil {
		t.Fatalf("带自己签发的 shell 令牌应被受理: %v", err)
	}
	if res.ItemID == "" || res.Phase != payloads.BatchPhaseAccepted || res.Total != 2 {
		t.Fatalf("受理回执不符: %+v", res)
	}
	done := waitReport(t, f.reports, payloads.BatchPhaseDone)
	if done.ItemID != res.ItemID {
		t.Fatalf("终态补报不符: %+v", done)
	}
	if n := f.target.count("ok"); n != 2 {
		t.Fatalf("受理后目标服务应被调用 2 次，实际 %d", n)
	}
}

// TestRunWithoutShellTokenDenied：不带令牌 → permission_denied 且零副作用。
func TestRunWithoutShellTokenDenied(t *testing.T) {
	f := startFixture(t, nil)
	reports := make(chan protocol.AsyncResultPayload, 64)
	startCaller(t, f.center, "caller", f.batch.WsURL(), reports) // 调用方替身（收补报）
	raw := f.center.dialRaw(t, "caller", f.batch.WsURL())

	_, err := sendRunAs(t, raw, "caller", "", capBatchPayload())
	assertRunDenied(t, f, raw, "caller", reports, err)
}

// TestRunGuestTokenDenied：guest 令牌（caps 为空）→ permission_denied 且零副作用。
func TestRunGuestTokenDenied(t *testing.T) {
	f := startFixture(t, nil)
	reports := make(chan protocol.AsyncResultPayload, 64)
	startCaller(t, f.center, "caller", f.batch.WsURL(), reports)
	raw := f.center.dialRaw(t, "caller", f.batch.WsURL())

	guest, err := protocol.SignCapability(f.center.ids.seed("caller"), protocol.CapabilityClaims{
		V: 1, Iss: "caller", Sub: "guest:42", Role: protocol.RoleGuest,
		Caps: []string{}, Exp: time.Now().Add(time.Hour).Unix(), Jti: spv2.NewID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, runErr := sendRunAs(t, raw, "caller", guest, capBatchPayload())
	assertRunDenied(t, f, raw, "caller", reports, runErr)
}

// TestRunTokenFromUnrelatedIssuerDenied：签发者不是调用方自己 → 令牌对本次调用无效，
// 按"没有能力"拒绝，零副作用。
func TestRunTokenFromUnrelatedIssuerDenied(t *testing.T) {
	f := startFixture(t, nil)
	reports := make(chan protocol.AsyncResultPayload, 64)
	startCaller(t, f.center, "caller", f.batch.WsURL(), reports)
	raw := f.center.dialRaw(t, "caller", f.batch.WsURL())

	f.center.ensureCaller(t, "files") // 无关服务：名册里有公钥、令牌能验签，但它不是本次调用方
	waitRoster(t, f.batch.Service, "files")
	token := f.center.shellToken(t, "files")
	_, err := sendRunAs(t, raw, "caller", token, capBatchPayload())
	assertRunDenied(t, f, raw, "caller", reports, err)
}
