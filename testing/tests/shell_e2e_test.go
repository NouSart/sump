// 跨进程总测试：settings-center + shell（真进程）。
//
// 场景：中心起 → shell 注册（名片声明 run 为“受理即回执”async）→ 调用方替身发起 run：
//   - 受理回执立刻返回（不等审批、不等执行）：{item_id, state: queued}；
//   - 未接入审批（默认 FailClosed）→ 补报 report_result（phase=rejected, final=true）回到调用方；
//   - 工作目录越界 → 同步拒绝（请求本身不合法，不入队列）。
//
// 覆盖的是跨进程的三条边界（受理 / 拒绝 / 补报）。命令的“执行路径”由 shell 自带测试覆盖
// （注入审批实现后跑真子进程）；fail-closed 下 true 进程不会执行任何命令。
//
// 严格模式（第四步 B）：中心与 shell 用助手的登记参数启动；调用方替身以严格口径登记，
// 调用与读名册都用该身份（e2e-observer）的签名连接发出。
package tests

import (
	"context"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// reportProbe 是调用方替身：注册进中心，收 shell 的补报（report_result）。
// 名字必须是 "e2e-observer"——补报发往发起调用的 From，而 callJump 的 From 就是它。
type reportProbe struct {
	srv     *httptest.Server
	reports chan protocol.AsyncResultPayload
}

func startReportProbe(t *testing.T, centerURL string) *reportProbe {
	t.Helper()
	p := &reportProbe{reports: make(chan protocol.AsyncResultPayload, 16)}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "e2e-observer", Actor: spv2.ServiceRef("e2e-observer"),
		Version: "e2e-observer/1", Description: "shell e2e 调用方替身",
		Methods: []spv2.Method{{Name: "report_result", Shape: spv2.ShapeCall}},
		Limits:  spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		var pl protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&pl); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		select {
		case p.reports <- pl:
		default:
		}
		return call.Reply(map[string]string{"status": "accepted"})
	})
	p.srv = httptest.NewServer(srv.Handler())
	t.Cleanup(p.srv.Close)

	reg := dialSPV2(t, centerURL)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("e2e-observer"), spv2.ServiceRef("settings-center"), "register", protocol.RegisterPayload{
		Name: "e2e-observer", Addr: p.URL(), Description: "shell e2e 调用方替身",
	})
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	if err := reg.CallDecode(ctx, call, &roster); err != nil {
		t.Fatalf("调用方替身注册失败: %v", err)
	}
	return p
}

func (p *reportProbe) URL() string {
	return "ws" + strings.TrimPrefix(p.srv.URL, "http") + "/spv2"
}

// startStrictReportProbe 与 startReportProbe 同构，但以严格口径登记调用方替身：签名 hello
// + 注册令牌 + 公钥（登记连接保持到测试结束并周期心跳）。名字仍是 "e2e-observer"——补报发往
// 发起调用的 From，而本文件的调用都使用该登记身份。
func startStrictReportProbe(t *testing.T, h *authHarness) *reportProbe {
	t.Helper()
	p := &reportProbe{reports: make(chan protocol.AsyncResultPayload, 16)}
	srv := newStubServer(t, "e2e-observer", "shell e2e 调用方替身",
		spv2.Method{Name: "report_result", Shape: spv2.ShapeCall})
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		var pl protocol.AsyncResultPayload
		if err := call.Frame.DecodeBody(&pl); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		select {
		case p.reports <- pl:
		default:
		}
		return call.Reply(map[string]string{"status": "accepted"})
	})
	p.srv = serveStub(t, srv)
	h.RegisterStub(t, srv, p.URL())
	return p
}

// waitReport 等一条指定阶段的补报。
func (p *reportProbe) waitReport(t *testing.T, phase string, timeout time.Duration) protocol.AsyncResultPayload {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case r := <-p.reports:
			if r.Phase == phase {
				return r
			}
		case <-deadline:
			t.Fatalf("等待 phase=%s 的补报超时", phase)
		}
	}
}

// TestShellHotPathE2E：跨进程走通“受理即回执 + 补报”。
func TestShellHotPathE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "shell", "e2e-observer")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	shBin := buildService(t, "github.com/NouSart/sump/shell")

	scPort := freePort(t)
	shPort := freePort(t)
	centerURL := spv2URL(scPort)
	shellURL := spv2URL(shPort)
	root := t.TempDir()

	startProc(t, scBin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", scPort),
		"-settings", "",
	)...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)
	startProc(t, shBin, append(h.Args("shell"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", shPort),
		"-center", centerURL,
		"-root", root,
		"-db", filepath.Join(t.TempDir(), "shell.db"),
	)...)

	probe := startStrictReportProbe(t, h)
	obs := h.DialAs(t, "e2e-observer", centerURL)
	h.WaitRosterHas(t, "shell", 60*time.Second)

	// 断言 a：名片跨进程带来了 long_running 声明（受理即回执的动作契约）。
	ctxA, cancelA := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelA()
	rpRoster := callJump(t, obs, "settings-center", "roster", nil, ctxA)
	if !rpRoster.OK {
		t.Fatalf("取名册失败: %s", rpRoster.Error)
	}
	var roster protocol.RosterPayload
	if err := protocol.DecodeRaw(rpRoster.Data, &roster); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, card := range roster.Services {
		if card.Name != "shell" {
			continue
		}
		for _, m := range card.Methods {
			if m.Name == "run" {
				found = true
				if !m.LongRunning || !m.Tool {
					t.Fatalf("run 应声明 long_running + tool: %+v", m)
				}
			}
		}
	}
	if !found {
		t.Fatal("名册里 shell 的名片没有 run")
	}

	// 断言 b：受理即回执——回执立刻返回，且只表示“已入队列”。
	// 第四步 D：run 在协议入口要求 shell 能力。测试客户端扮演入口（网页终端直调 shell），
	// 令牌由它自己签发（iss = 它的连接身份，名片带 portal 标签）。
	caller := h.DialAs(t, "e2e-observer", shellURL)
	shellTok := h.Cap(t, "e2e-observer", protocol.CapShell)
	ctxB, cancelB := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelB()
	start := time.Now()
	rp := callJumpFromCap(t, caller, "e2e-observer", "shell", "run", map[string]any{"command": "echo hi"}, ctxB, shellTok)
	if !rp.OK {
		t.Fatalf("run 未被受理: %s", rp.Error)
	}
	var res protocol.ShellRunResult
	if err := protocol.DecodeRaw(rp.Data, &res); err != nil {
		t.Fatal(err)
	}
	if res.ItemID == "" || res.Phase != "queued" {
		t.Fatalf("受理回执不符: %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("受理回执拖了 %v（受理不该等审批 / 执行）", elapsed)
	}

	// 断言 c：未接入审批 → 补报未通过（终态），句柄对得上。
	p := probe.waitReport(t, "rejected", 30*time.Second)
	if p.ItemID != res.ItemID {
		t.Fatalf("补报句柄不符: %s != %s", p.ItemID, res.ItemID)
	}
	if !p.Final {
		t.Fatal("rejected 应为终态")
	}
	if !strings.Contains(p.Text, "审批未通过") {
		t.Fatalf("补报文本未说明未通过: %q", p.Text)
	}
	var data shellEventDataMini
	if err := protocol.DecodeRaw(p.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Error == "" {
		t.Fatal("结构化补充应带上拒绝原因")
	}

	// 断言 d：工作目录越界 → 同步拒绝（不入队列、无补报）。
	ctxD, cancelD := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelD()
	if rp := callJumpFromCap(t, caller, "e2e-observer", "shell", "run", map[string]any{
		"command":  "echo hi",
		"work_dir": "..",
	}, ctxD, shellTok); rp.OK {
		t.Fatal("越界的工作目录应被同步拒绝")
	}
}
