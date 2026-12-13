package tests

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpTestVersion = "2026-07-28"
const mcpTestInput = `{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`
const mcpTestOutput = `{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`

// TestMCPBidirectional uses real center/files/timer/batch/mcp processes. The external lookup
// target is an HTTP fixture, not a mock of SUMP's translator. Ingress is exercised
// with independent raw JSON-RPC requests rather than the bridge's SDK client.
//
// 严格模式（第四步 B）：中心、files / timer / batch / mcp 与测试进程内的观察者替身都用
// 登记身份启动（h.Args / h.CenterArgs）；测试客户端一律 h.DialAs。唯一不经过 SPv2 连接
// 认证的路径是「外部 MCP 客户端经 HTTP 网关」——那是 MCP 的 Bearer 鉴权，保持原样。
func TestMCPBidirectional(t *testing.T) {
	if os.Getenv("SUMP_MCP_FIXTURE") == "1" {
		serveMCPFixture(t)
		return
	}
	runMCPBidirectional(t, false)
}

// This exercises encrypted traffic between real local processes. It deliberately
// does not claim cross-device or public-network acceptance.
func TestMCPRemoteTLSPreparation(t *testing.T) {
	runMCPBidirectional(t, true)
}

func runMCPBidirectional(t *testing.T, useTLS bool) {
	// 严格模式的登记材料：全部名字必须在 Bootstrap（启动设置中心）之前登记完。
	h := newAuthHarness(t)
	h.Enroll("settings-center", "files", "timer", "mcp", "batch", "e2e-observer")
	h.Bootstrap(t)

	dir := t.TempDir()
	scheme := "http"
	client := http.DefaultClient
	var certFile, keyFile, caFile string
	if useTLS {
		scheme = "https"
		certFile, keyFile, caFile, client = mcpTLSMaterials(t, dir)
	}
	const token = "mcp-ingress-test-01234567890123456789"
	const remoteToken = "mcp-remote-test-01234567890123456789"
	fixtureAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	callsPath := filepath.Join(dir, "remote-calls.jsonl")
	releasePath := filepath.Join(dir, "release-slow")
	fixtureLog, err := os.Create(filepath.Join(dir, "remote.log"))
	if err != nil {
		t.Fatal(err)
	}
	fixtureProcess := exec.Command(os.Args[0], "-test.run=^TestMCPBidirectional$", "-test.timeout=120s")
	fixtureProcess.Env = append(os.Environ(), "SUMP_MCP_FIXTURE=1", "SUMP_MCP_FIXTURE_ADDR="+fixtureAddr, "SUMP_MCP_FIXTURE_TOKEN="+remoteToken, "SUMP_MCP_FIXTURE_CALLS="+callsPath)
	fixtureProcess.Env = append(fixtureProcess.Env, "SUMP_MCP_FIXTURE_RELEASE="+releasePath)
	if useTLS {
		fixtureProcess.Env = append(fixtureProcess.Env, "SUMP_MCP_FIXTURE_CERT="+certFile, "SUMP_MCP_FIXTURE_KEY="+keyFile)
	}
	fixtureProcess.Stdout = fixtureLog
	fixtureProcess.Stderr = fixtureLog
	if err = fixtureProcess.Start(); err != nil {
		fixtureLog.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fixtureProcess.Process.Kill(); _ = fixtureProcess.Wait(); _ = fixtureLog.Close() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, e := net.DialTimeout("tcp", fixtureAddr, 100*time.Millisecond)
		if e == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("external fixture process did not start")
		}
		time.Sleep(25 * time.Millisecond)
	}

	policy := map[string]any{
		"exports": []string{"files__read", "timer__sleep", "timer__cancel"},
		"remotes": []any{map[string]any{"id": "catalog", "url": scheme + "://" + fixtureAddr + "/mcp", "token_required": true}, map[string]any{"id": "offline", "url": fmt.Sprintf("http://127.0.0.1:%d/mcp", freePort(t))}},
		"imports": []any{map[string]any{"action": "offline_lookup", "remote": "offline", "tool": "lookup", "input_schema": json.RawMessage(mcpTestInput), "output_schema": json.RawMessage(mcpTestOutput)}, map[string]any{"action": "lookup", "remote": "catalog", "tool": "lookup", "description": "Look up a fixture value", "input_schema": json.RawMessage(mcpTestInput), "output_schema": json.RawMessage(mcpTestOutput)}},
	}
	if useTLS {
		policy["remotes"].([]any)[0].(map[string]any)["ca_file"] = caFile
	}
	policy["imports"] = append(policy["imports"].([]any), map[string]any{"action": "async_lookup", "remote": "catalog", "tool": "lookup", "async": true, "input_schema": json.RawMessage(mcpTestInput), "output_schema": json.RawMessage(mcpTestOutput)})
	policyFile := filepath.Join(dir, "mcp.json")
	writePolicy := func() {
		t.Helper()
		raw, _ := json.Marshal(policy)
		if err := os.WriteFile(policyFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePolicy()
	var bridgeBinary string
	// start 构建并启动一个服务进程；args 的前半段是严格模式的登记参数（h.Args），
	// 设置中心用 h.CenterBinary（Bootstrap 已经构建过，不重复构建）。
	start := func(name string, args ...string) {
		t.Helper()
		var bin string
		if name == "settings-center" {
			bin = h.CenterBinary(t)
		} else {
			bin = buildServiceNamed(t, "github.com/NouSart/sump/"+name, "sump-"+name)
		}
		if name == "mcp" {
			bridgeBinary = bin
			if useTLS {
				args = append(args, "-tls-cert", certFile, "-tls-key", keyFile)
			}
		}
		logPath := filepath.Join(dir, name+".log")
		logFile, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if err = cmd.Start(); err != nil {
			_ = logFile.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			_ = logFile.Close()
			if t.Failed() {
				raw, _ := os.ReadFile(logPath)
				t.Logf("%s: %s", name, raw)
			}
		})
	}
	addr := func() string { return fmt.Sprintf("127.0.0.1:%d", freePort(t)) }
	center, files, bridge, httpAddr, timer, batch := addr(), addr(), addr(), addr(), addr(), addr()
	centerURL := "ws://" + center + "/spv2"
	secretFile := filepath.Join(dir, "mcp-secret.json")
	start("settings-center", append(h.CenterArgs(t), "-addr", center, "-settings", filepath.Join(dir, "settings.json"))...)
	waitWSReady(t, centerURL, 15*time.Second)
	h.AttachCenter(t, centerURL)
	start("files", append(h.Args("files"), "-addr", files, "-center", centerURL, "-db", filepath.Join(dir, "files.db"), "-dir", filepath.Join(dir, "files"))...)
	start("timer", append(h.Args("timer"), "-addr", timer, "-center", centerURL)...)
	start("mcp", append(h.Args("mcp"), "-addr", bridge, "-center", centerURL, "-http-addr", httpAddr, "-config", policyFile, "-secret-file", secretFile)...)
	waitWSReady(t, "ws://"+bridge+"/spv2", 15*time.Second)
	start("batch", append(h.Args("batch"), "-addr", batch, "-center", centerURL, "-db", filepath.Join(dir, "batch.db"))...)
	waitWSReady(t, "ws://"+batch+"/spv2", 15*time.Second)
	obs, rec, probe := startStrictObserverProbe(t, h)
	for _, name := range []string{"files", "timer", "batch", "mcp"} {
		h.WaitRosterHas(t, name, 30*time.Second)
	}
	// 第四步 D：执行 / 写入类方法在协议入口要求能力。测试客户端 e2e-observer 扮演入口
	// （网页终端 / 门户），直调时带自己签发的令牌：mcp 的导入方法与 batch.run 要 shell，
	// files 的 save 要 files.write。
	shellTok := h.Cap(t, "e2e-observer", protocol.CapShell)
	filesWriteTok := h.Cap(t, "e2e-observer", protocol.CapFilesWrite)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for key, value := range map[string]string{"http.token": token, "remote.catalog.token": remoteToken} {
		view := findServiceSetting(t, listSettings(t, obs, "mcp"), "mcp", key)
		if !view.Secret || view.Value != "" || view.Default != "" {
			t.Fatalf("secret declaration leaked: %s", key)
		}
		rp := h.AdminJump(t, obs, "e2e-observer", "settings-center", "set_setting", protocol.SetSettingPayload{Service: "mcp", Key: key, Value: value}, ctx)
		if !rp.OK || bytes.Contains(rp.Data, []byte(value)) {
			t.Fatalf("secret update rejected or leaked: %s", key)
		}
		if event := waitSetEvent(t, rec, "mcp", key, 5*time.Second); !event.OK || event.Value != "" {
			t.Fatalf("secret event failed/leaked: %s", key)
		}
		waitSecretFlag(t, obs, "mcp", key, true, 5*time.Second)
	}
	// Batch admission is separate from Tool and Async. The translator has not
	// declared imported capabilities batchable: an accepted async receipt must
	// never be counted by batch as a completed remote operation.
	batchClient := h.DialAs(t, "e2e-observer", "ws://"+batch+"/spv2")
	batchInput, err := protocol.EncodePayload(map[string]any{"query": "must-not-execute"})
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"lookup", "async_lookup"} {
		rp := callJumpFromCap(t, batchClient, "e2e-observer", "batch", "run", map[string]any{
			"service": "mcp", "action": action,
			"items": []map[string]any{{"input": batchInput}},
		}, ctx, shellTok)
		if rp.OK || !strings.Contains(rp.Error, "BATCH_NOT_BATCHABLE") {
			t.Fatalf("batch accepted undeclared MCP capability %s: %+v", action, rp)
		}
	}
	if calls, err := os.ReadFile(callsPath); err != nil || len(calls) != 0 {
		t.Fatalf("batch rejection executed a remote tool: %s %v", calls, err)
	}
	if useTLS {
		// The offline binding makes exit status nonzero, while both catalog
		// contracts must pass. Discovery must not execute even one business call.
		check := exec.CommandContext(ctx, bridgeBinary, "-check-remotes", "-config", policyFile, "-secret-file", secretFile, "-call-timeout", "2s")
		check.Dir = dir
		output, checkErr := check.CombinedOutput()
		var diagnosis struct {
			OK     bool `json:"ok"`
			Checks []struct {
				Remote string `json:"remote"`
				OK     bool   `json:"ok"`
			} `json:"checks"`
		}
		if checkErr == nil || json.Unmarshal(output, &diagnosis) != nil || diagnosis.OK || len(diagnosis.Checks) != 3 {
			t.Fatalf("preflight result: %s %v", output, checkErr)
		}
		for _, item := range diagnosis.Checks {
			if item.OK != (item.Remote == "catalog") {
				t.Fatalf("wrong preflight result: %s", output)
			}
		}
		if calls, _ := os.ReadFile(callsPath); len(calls) != 0 {
			t.Fatal("preflight executed a tool")
		}
		if bytes.Contains(output, []byte(remoteToken)) || bytes.Contains(output, []byte(token)) {
			t.Fatal("preflight leaked credential")
		}
	}
	endpoint := scheme + "://" + httpAddr + "/mcp"
	// No initialization or session ID is sent on the external request path.
	rawCall := func(method string, params map[string]any) map[string]any {
		t.Helper()
		params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": mcpTestVersion, "io.modelcontextprotocol/clientInfo": map[string]any{"name": "raw-e2e", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "raw-correlation", "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", mcpTestVersion)
		req.Header.Set("Mcp-Method", method)
		if name, ok := params["name"].(string); ok {
			req.Header.Set("Mcp-Name", name)
		}
		if uri, ok := params["uri"].(string); ok && method == "resources/read" {
			req.Header.Set("Mcp-Name", uri)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, 256<<10))
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if res.StatusCode != http.StatusOK || json.Unmarshal(data, &out) != nil || out["id"] != "raw-correlation" {
			t.Fatalf("invalid raw reply: %d %s", res.StatusCode, data)
		}
		if res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Mcp-Session-Id") != "" {
			t.Fatal("unexpected cache/session semantics")
		}
		return out
	}
	tools := rawCall("tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 3 || tools[0].(map[string]any)["name"] != "files__read" || tools[1].(map[string]any)["name"] != "timer__cancel" || tools[2].(map[string]any)["name"] != "timer__sleep" {
		t.Fatalf("imports leaked through exports: %+v", tools)
	}
	fc := h.DialAs(t, "e2e-observer", "ws://"+files+"/spv2")
	const sample = "真实文件 hello 世界"
	savedReply := callJumpFromCap(t, fc, "e2e-observer", "files", "save", protocol.FileSavePayload{Filename: "sample.txt", Data: base64.StdEncoding.EncodeToString([]byte(sample))}, ctx, filesWriteTok)
	if !savedReply.OK {
		t.Fatal(savedReply.Error)
	}
	var saved protocol.FileSaveResult
	if err = protocol.DecodeRaw(savedReply.Data, &saved); err != nil {
		t.Fatal(err)
	}
	read := rawCall("tools/call", map[string]any{"name": "files__read", "arguments": map[string]any{"id": saved.ID}})
	result := read["result"].(map[string]any)
	if result["isError"] == true || result["structuredContent"].(map[string]any)["text"] != sample {
		t.Fatalf("file translation failed: %+v", result)
	}
	bc := h.DialAs(t, "e2e-observer", "ws://"+bridge+"/spv2")
	// 严格模式的对照（比迁移前更严）：帧里自称别的名字（≠ 连接身份 e2e-observer）
	// 必须被拒，处理器一次都不执行——真执行了就会多出一次远端调用，末尾的计数断言也会红。
	if spoof := callJumpFrom(t, bc, "settings-center", "mcp", "lookup", map[string]any{"query": "spoof"}, ctx); spoof.OK || !strings.Contains(spoof.Error, spv2.CodePermissionDenied) {
		t.Fatalf("帧自称他人身份应被拒（strict 下 from.id 必须等于连接身份）: %+v", spoof)
	}
	callLookup := func(query string) {
		t.Helper()
		// strict 下帧的 from.id 必须等于连接身份：连接与调用方都是 e2e-observer
		// （异步补报也发往这个 From，所以它既是调用方也是上面的可投递替身）。
		call, err := spv2.NewCall("trace-lookup", spv2.ServiceRef("e2e-observer"), spv2.ServiceRef("mcp"), "lookup", map[string]any{"query": query})
		if err != nil {
			t.Fatal(err)
		}
		// 导入方法执行外部动作，入口要求 shell 能力（第四步 D）。
		call.Cap = shellTok
		reply, err := bc.Call(ctx, call)
		if err != nil {
			t.Fatal(err)
		}
		if reply.ReplyTo != call.ID || reply.Work != call.Work || reply.To != call.From {
			t.Fatalf("response association lost: %+v", reply)
		}
		var out struct {
			Phase      string         `msgpack:"phase"`
			IsError    bool           `msgpack:"is_error"`
			Structured map[string]any `msgpack:"structured_content"`
		}
		if err = reply.DecodeBody(&out); err != nil || out.Phase != "completed" || out.IsError || out.Structured["value"] != "found:"+query {
			t.Fatalf("import output: %+v %v", out, err)
		}
	}
	if failure := callJumpFromCap(t, bc, "e2e-observer", "mcp", "offline_lookup", map[string]any{"query": "x"}, ctx, shellTok); failure.OK || !strings.Contains(failure.Error, "not submitted") {
		t.Fatalf("offline target: %+v", failure)
	}
	callLookup("并发框架")
	live := rawCall("tools/call", map[string]any{"name": "files__read", "arguments": map[string]any{"id": saved.ID}})
	if live["result"].(map[string]any)["isError"] == true {
		t.Fatal("offline import blocked local export")
	}
	if hidden := callJump(t, bc, "mcp", "hidden", map[string]any{}, ctx); hidden.OK {
		t.Fatal("unmapped remote action callable")
	}
	rosterReply := callJump(t, obs, "settings-center", "roster", nil, ctx)
	var roster protocol.RosterPayload
	if err = protocol.DecodeRaw(rosterReply.Data, &roster); err != nil {
		t.Fatal(err)
	}
	// 名册里只该有本用例声明的名字（严格模式后观察者与补报替身合并成一个身份 e2e-observer）。
	allowed := map[string]bool{"settings-center": true, "files": true, "timer": true, "batch": true, "mcp": true, "e2e-observer": true}
	for _, card := range roster.Services {
		if !allowed[card.Name] {
			t.Fatalf("foreign server registered as service: %s", card.Name)
		}
		if card.Name == "mcp" {
			// 名册以 methods 为准：按 method 名查找三个 import，而不是依赖条数与顺序。
			byName := map[string]spv2.Method{}
			for _, method := range card.Methods {
				byName[method.Name] = method
			}
			want := map[string]struct{ tool, longRunning, batchable bool }{
				"async_lookup":   {tool: true, longRunning: true},
				"lookup":         {tool: true},
				"offline_lookup": {tool: true},
			}
			for action, flags := range want {
				method, ok := byName[action]
				if !ok {
					t.Fatalf("mcp 名册缺少 import %q: %+v", action, card.Methods)
				}
				if method.Tool != flags.tool || method.LongRunning != flags.longRunning || method.Batchable != flags.batchable {
					t.Fatalf("import %q 的声明标志不符: %+v", action, method)
				}
			}
			for _, method := range card.Methods {
				if method.Batchable {
					t.Fatalf("import acquired implicit batch permission: %+v", method)
				}
				if _, isImport := want[method.Name]; method.Tool && !isImport {
					t.Fatalf("非 import 动作 %q 不应作为工具暴露: %+v", method.Name, method)
				}
			}
		}
	}
	// Two independent HTTP requests start timers. Control remains available at
	// the principal's full in-flight budget; one completes and one is canceled.
	startTimer := func(ms int) (string, string) {
		t.Helper()
		out := rawCall("tools/call", map[string]any{"name": "timer__sleep", "arguments": map[string]any{"ms": ms, "note": "M2 integration"}})["result"].(map[string]any)
		if out["isError"] == true {
			t.Fatalf("timer failed: %+v", out)
		}
		data := out["structuredContent"].(map[string]any)
		return data["job_id"].(string), data["resource_uri"].(string)
	}
	_, doneURI := startTimer(100)
	cancelID, cancelURI := startTimer(60000)
	canceled := rawCall("tools/call", map[string]any{"name": "timer__cancel", "arguments": map[string]any{"job_id": cancelID}})["result"].(map[string]any)
	if canceled["isError"] == true || canceled["structuredContent"].(map[string]any)["status"] != "canceled" {
		t.Fatalf("timer cancel: %+v", canceled)
	}
	for uri, phase := range map[string]string{doneURI: "done", cancelURI: "canceled"} {
		limit := time.Now().Add(5 * time.Second)
		for {
			r := rawCall("resources/read", map[string]any{"uri": uri})
			if r["error"] != nil {
				t.Fatalf("resource read: %+v", r)
			}
			text := r["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"].(string)
			var snapshot struct {
				Phase string `json:"phase"`
				Final bool   `json:"final"`
			}
			if json.Unmarshal([]byte(text), &snapshot) != nil {
				t.Fatal(text)
			}
			if snapshot.Final {
				if snapshot.Phase != phase {
					t.Fatal(text)
				}
				break
			}
			if time.Now().After(limit) {
				t.Fatal("timer result did not arrive")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// The remote fixture blocks slow until an explicit release file appears.
	// Receiving fast first proves receipts detach from the handler and independent
	// work is not serialized behind slow, without a latency threshold assertion.
	asyncCall := func(query string) string {
		t.Helper()
		rp := callJumpFromCap(t, bc, "e2e-observer", "mcp", "async_lookup", map[string]any{"query": query}, ctx, shellTok)
		var receipt struct {
			ItemID string `msgpack:"item_id"`
			Phase  string `msgpack:"phase"`
		}
		if !rp.OK || protocol.DecodeRaw(rp.Data, &receipt) != nil || receipt.ItemID == "" || receipt.Phase != "accepted" {
			t.Fatalf("async receipt: %+v %+v", rp, receipt)
		}
		return receipt.ItemID
	}
	slowID := asyncCall("slow")
	fastID := asyncCall("fast")
	fastReport := probe.waitReport(t, "completed", 5*time.Second)
	if fastReport.ItemID != fastID || !fastReport.Final || !strings.Contains(fastReport.Text, "found:fast") {
		t.Fatalf("results serialized or crossed: %+v", fastReport)
	}
	if err := os.WriteFile(releasePath, []byte("release"), 0600); err != nil {
		t.Fatal(err)
	}
	slowReport := probe.waitReport(t, "completed", 5*time.Second)
	if slowReport.ItemID != slowID || !slowReport.Final || !strings.Contains(slowReport.Text, "found:slow") {
		t.Fatalf("slow result lost/crossed: %+v", slowReport)
	}
	policy["exports"] = []string{}
	writePolicy()
	deadline = time.Now().Add(5 * time.Second)
	for {
		tools = rawCall("tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any)
		if len(tools) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("export revocation did not apply")
		}
		time.Sleep(25 * time.Millisecond)
	}
	denied := rawCall("tools/call", map[string]any{"name": "files__read", "arguments": map[string]any{"id": saved.ID}})
	if denied["result"].(map[string]any)["isError"] != true {
		t.Fatal("revoked export still callable")
	}
	callLookup("still available")
	callsData, err := os.ReadFile(callsPath)
	if err != nil || len(strings.Split(strings.TrimSpace(string(callsData)), "\n")) != 4 {
		t.Fatalf("unexpected target calls: %s %v", callsData, err)
	}
	for _, name := range []string{"settings-center", "files", "timer", "batch", "mcp"} {
		data, _ := os.ReadFile(filepath.Join(dir, name+".log"))
		if strings.Contains(string(data), token) || strings.Contains(string(data), remoteToken) {
			t.Fatalf("credential leaked in %s log", name)
		}
	}
	t.Log("verified external raw MCP -> real files.read; SUMP WS -> external lookup; batch rejects undeclared capabilities without remote execution; explicit exports/imports; secret updates; response association")
}

// This function runs in a separate test-binary process. A file of actual remote
// inputs provides an independent oracle for target dispatch counts.
func serveMCPFixture(t *testing.T) {
	remoteToken := os.Getenv("SUMP_MCP_FIXTURE_TOKEN")
	calls, err := os.OpenFile(os.Getenv("SUMP_MCP_FIXTURE_CALLS"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer calls.Close()
	var input, output any
	_ = json.Unmarshal([]byte(mcpTestInput), &input)
	_ = json.Unmarshal([]byte(mcpTestOutput), &output)
	remote := mcp.NewServer(&mcp.Implementation{Name: "catalog-fixture", Version: "1"}, &mcp.ServerOptions{SupportedProtocolVersions: []string{mcpTestVersion}})
	remote.AddTool(&mcp.Tool{Name: "lookup", InputSchema: input, OutputSchema: output}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if _, err := calls.WriteString(string(req.Params.Arguments) + "\n"); err != nil {
			t.Error(err)
		}
		var in struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
			return nil, err
		}
		if in.Query == "slow" {
			for {
				if _, err := os.Stat(os.Getenv("SUMP_MCP_FIXTURE_RELEASE")); err == nil {
					break
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "found:" + in.Query}}, StructuredContent: map[string]any{"value": "found:" + in.Query}}, nil
	})
	remote.AddTool(&mcp.Tool{Name: "hidden", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		t.Error("unmapped tool called")
		return &mcp.CallToolResult{}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return remote }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, PropagateRequestCancellation: true})
	listener, err := net.Listen("tcp", os.Getenv("SUMP_MCP_FIXTURE_ADDR"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+remoteToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 5 * time.Second}
	if cert := os.Getenv("SUMP_MCP_FIXTURE_CERT"); cert != "" {
		err = server.ServeTLS(listener, cert, os.Getenv("SUMP_MCP_FIXTURE_KEY"))
	} else {
		err = server.Serve(listener)
	}
	if err != nil && err != http.ErrServerClosed {
		t.Fatal(err)
	}
}

// startStrictObserverProbe 起 mcp 用例专用的「设置热链观察者 + 异步补报接收方」。
//
// 为什么必须是一个名字：strict 下帧的 from.id 必须等于连接身份。设置事件只推给**已注册
// 连接**（settings-center 的 hub 按名字记一条连接），而异步补报 report_result 发往发起
// 调用的 From——本文件里的调用都用 e2e-observer，所以观察者与补报替身只能是同一个身份。
// 两个名字会让 callJump 的 from 与补报目标对不上。
//
// 登记在观察者自己的连接上做（不是 h.RegisterStub）：签名 hello + 注册令牌 + 公钥，
// 登记地址就是替身的真实 httptest 地址，中心据此把补报投递过来。
func startStrictObserverProbe(t *testing.T, h *authHarness) (*spv2.Client, *settingsRecorder, *reportProbe) {
	t.Helper()
	const name = "e2e-observer"
	const desc = "mcp e2e 观察者 / 异步补报接收方"
	p := &reportProbe{reports: make(chan protocol.AsyncResultPayload, 16)}
	srv := newStubServer(t, name, desc, spv2.Method{Name: "report_result", Shape: spv2.ShapeCall})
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

	rec := &settingsRecorder{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, h.centerURL,
		spv2.WithHelloAuthSigner(h.signer(t, name)),
		spv2.WithOnEvent(rec.onEvent),
	)
	if err != nil {
		t.Fatalf("观察者以 %q 身份连接设置中心失败: %v", name, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{
			Name: name, Addr: p.URL(), Description: desc,
			EnrollToken: h.token(t, name), Pubkey: h.pubkey(t, name),
			// 这个替身扮演入口（网页终端 / 门户）：名片声明 portal，它自签的能力令牌
			// 才构成能力（第四步 D 收紧，见 service.RequireCap）。
			Capabilities: []string{protocol.CapPortal},
		})
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		t.Fatalf("观察者 %s 注册失败: %v", name, err)
	}
	// 替身没有服务骨架：不心跳会在约 30 秒后被中心判离线（名册里的公钥随之消失，
	// 后续握手会被拒），所以这里自己保活。
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				ev, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"),
					"heartbeat", protocol.HeartbeatPayload{Status: "ok"})
				if err != nil {
					continue
				}
				_ = c.Send(ev)
			}
		}
	}()
	return c, rec, p
}
