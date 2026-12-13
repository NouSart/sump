package tests

// files 服务级测试：真 WS + 真 SQLite/文件；
// save（URL 下载 / base64 / 缺 filename）→ fetch（base64 回转）→ read（全文 / 截断 / 二进制拒绝 / 不存在）。

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/files/payloads"
	"github.com/NouSart/sump/files/server"
	"github.com/NouSart/sump/files/store"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// ---------- 设置中心替身（精简） ----------

type stubCenter struct {
	srv  *spv2.Server
	http *httptest.Server

	mu   sync.Mutex
	regs []protocol.RegisterPayload // 收到的注册（断言名片声明用）
}

// Registers 返回收到的注册快照（并发安全）。
func (sc *stubCenter) Registers() []protocol.RegisterPayload {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return append([]protocol.RegisterPayload(nil), sc.regs...)
}

func startStubCenter(t *testing.T) *stubCenter {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "list_settings", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := &stubCenter{srv: srv}
	srv.Handle("register", sc.handleRegister)
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	sc.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sc.http.Close)
	return sc
}

func (sc *stubCenter) URL() string {
	return "ws" + strings.TrimPrefix(sc.http.URL, "http") + "/spv2"
}

func (sc *stubCenter) handleRegister(_ context.Context, call *spv2.Call) error {
	var reg protocol.RegisterPayload
	if err := call.Frame.DecodeBody(&reg); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	sc.mu.Lock()
	sc.regs = append(sc.regs, reg)
	sc.mu.Unlock()
	// strict：入站 hello 要用名册里的公钥验签——中心自己的身份与测试调用方身份
	// 都必须在这里带上公钥（真实名册也公开各服务的 pubkey）。
	//
	// 测试调用方扮演门户（替自己的主体签发令牌直调 files 的写入方法），所以名片声明
	// portal：第四步 D 收口起，普通服务自签的令牌不构成能力（见 service.RequireCap）。
	roster := protocol.RosterPayload{
		Services: []protocol.ServiceCard{
			{Name: "settings-center", Addr: sc.URL(), Pubkey: testIdentityPubkey("settings-center")},
			{Name: "test", Addr: testIdentityPlaceholderAddr, Pubkey: testIdentityPubkey("test"),
				Description:  "测试调用方身份（占位地址，不可投递）",
				Capabilities: []string{protocol.CapPortal}},
			// reasoner 是「无关签发者」用例用的身份：名册里有公钥、令牌能验签，
			// 但它不是发起调用的那条连接（见 capability_test.go）。
			{Name: "reasoner", Addr: testIdentityPlaceholderAddr, Pubkey: testIdentityPubkey("reasoner"),
				Description: "无关签发者身份（占位地址，不可投递）"},
		},
		Revision: 1,
	}
	return call.Reply(roster)
}

// ---------- 调用辅助 ----------

// outcome 把原生 reply 摊平成测试关心的两件事：成功数据 / 错误文本。
type outcome struct {
	OK    bool
	Data  []byte
	Error string
}

// testMaxMessageBytes 是测试客户端的单条消息读限：要装得下 fetch 回传的
// base64 原文件（单文件上限 100MiB 的 4/3 再加信封），与 v1 无读限的行为对齐。
const testMaxMessageBytes = 256 << 20

// callService 向 files 发一次原生 call（短连接）；错误回执映射成 outcome，传输错误单独返回。
// strict：连接以 from 的身份签名，帧的 from.id 因此必须等于连接身份。
//
// 第四步 D3-1b 起写入类 method 要求 files.write：这里统一带上 from 自己签发的
// files.write 令牌（模拟入口服务替主体调用）。只读 method 不要求能力，带上也无妨——
// 令牌只被验签、不改变语义。要验「缺失 / 不足即拒绝」的用例必须走 callServiceWithToken
// 显式给令牌（空串 = 不带），绝不能走这个便捷函数。
func callService(addr, work, from, action string, input any) (outcome, error) {
	return callServiceWithToken(addr, work, from, filesWriteToken(from), action, input)
}

// callServiceWithToken 同 callService，但令牌由用例显式给出（"" = 不带令牌）。
func callServiceWithToken(addr, work, from, token, action string, input any) (outcome, error) {
	c, err := spv2.Dial(context.Background(), addr,
		spv2.WithClientMaxMessageBytes(testMaxMessageBytes),
		spv2.WithHelloAuthSigner(testIdentitySigner(from)))
	if err != nil {
		return outcome{}, err
	}
	defer c.Close()
	f, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("files"), action, input)
	if err != nil {
		return outcome{}, err
	}
	f.Cap = token
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		var se *spv2.Error
		if errors.As(err, &se) {
			return outcome{Error: se.Error()}, nil
		}
		return outcome{}, err
	}
	return outcome{OK: true, Data: resp.Body}, nil
}

func call(t *testing.T, url, action string, input any) outcome {
	t.Helper()
	rp, err := callService(url, "trace-file", "test", action, input)
	if err != nil {
		t.Fatal(err)
	}
	return rp
}

// startFiles 起真 files 服务（存根中心 + 临时库）。
func startFiles(t *testing.T, centerURL string, readMaxChars int) *server.Server {
	t.Helper()
	srv, _ := startFilesIn(t, centerURL, readMaxChars)
	return srv
}

// startFilesIn 同 startFiles，另返回库所在的临时目录根（元数据库 + 文件二进制都在里面）：
// 能力拒绝用例拿它比对目录快照，证明「一个文件都没多、字节没变」。
func startFilesIn(t *testing.T, centerURL string, readMaxChars int) (*server.Server, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "m.db"), filepath.Join(root, "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	logger := log.New(os.Stdout, "[files-test] ", log.LstdFlags)
	srv := server.New(testAuthConfig(server.Config{
		Name: "files", Listen: "127.0.0.1:0", Center: centerURL,
		HeartbeatInterval: 200 * time.Millisecond, Store: st,
		ReadMaxChars: readMaxChars,
		// httptest 对端在 127.0.0.1：走下载逃生闸（默认（生产）口径的拒绝由 fetch_guard_test.go 覆盖）。
		FetchAllowLoopback: true,
	}), logger)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	return srv, root
}

// ---------- 用例 ----------

// TestSaveFetchReadFlow 验证 save（URL/base64）→ fetch 回转 → read 全文，与错误场景。
func TestSaveFetchReadFlow(t *testing.T) {
	sc := startStubCenter(t)
	md := []byte("# 你好\n这是 Markdown 文件内容。\n")
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown")
		_, _ = w.Write(md)
	}))
	t.Cleanup(fileSrv.Close)
	srv := startFiles(t, sc.URL(), 4000)

	// save by URL（filename 必填）
	rp := call(t, srv.WsURL(), "save", protocol.FileSavePayload{URL: fileSrv.URL + "/notes.md", Filename: "notes.md"})
	if !rp.OK {
		t.Fatalf("save 失败: %s", rp.Error)
	}
	var sr protocol.FileSaveResult
	if err := protocol.DecodeRaw(rp.Data, &sr); err != nil {
		t.Fatal(err)
	}
	if sr.ID == "" || sr.Filename != "notes.md" || sr.Mime != "text/markdown" || sr.Size != int64(len(md)) {
		t.Fatalf("save 结果不符: %+v", sr)
	}

	// fetch → base64 回转一致（含文件名）
	rp2 := call(t, srv.WsURL(), "fetch", payloads.FileFetchPayload{ID: sr.ID})
	if !rp2.OK {
		t.Fatalf("fetch 失败: %s", rp2.Error)
	}
	var fr payloads.FileFetchResult
	if err := protocol.DecodeRaw(rp2.Data, &fr); err != nil {
		t.Fatal(err)
	}
	got, err := base64.StdEncoding.DecodeString(fr.Data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, md) || fr.Filename != "notes.md" || fr.Mime != "text/markdown" {
		t.Fatalf("fetch 内容不符: len=%d meta=%+v", len(got), fr)
	}

	// read 文本类 → 全文、未截断
	rp3 := call(t, srv.WsURL(), "read", protocol.FileReadPayload{ID: sr.ID})
	if !rp3.OK {
		t.Fatalf("read 失败: %s", rp3.Error)
	}
	var rr protocol.FileReadResult
	if err := protocol.DecodeRaw(rp3.Data, &rr); err != nil {
		t.Fatal(err)
	}
	if rr.Text != string(md) || rr.Truncated || rr.Filename != "notes.md" {
		t.Fatalf("read 结果不符: %+v", rr)
	}

	// save by base64（无 mime → 内容嗅探）
	rp4 := call(t, srv.WsURL(), "save", protocol.FileSavePayload{
		Data:     base64.StdEncoding.EncodeToString([]byte("你好，世界")),
		Filename: "hi.txt",
	})
	if !rp4.OK {
		t.Fatalf("base64 save 失败: %s", rp4.Error)
	}

	// 二进制文件 read → 明确拒绝
	rp5 := call(t, srv.WsURL(), "save", protocol.FileSavePayload{
		Data:     base64.StdEncoding.EncodeToString([]byte{0x25, 0x50, 0x44, 0x46, 0x01}),
		Filename: "x.bin", Mime: "application/octet-stream",
	})
	if !rp5.OK {
		t.Fatalf("binary save 失败: %s", rp5.Error)
	}
	var sr5 protocol.FileSaveResult
	if err := protocol.DecodeRaw(rp5.Data, &sr5); err != nil {
		t.Fatal(err)
	}
	if rp6 := call(t, srv.WsURL(), "read", protocol.FileReadPayload{ID: sr5.ID}); rp6.OK {
		t.Fatal("二进制文件 read 应报错")
	}

	// read / fetch 不存在的 id → 报错
	if rp7 := call(t, srv.WsURL(), "read", protocol.FileReadPayload{ID: "不存在"}); rp7.OK {
		t.Fatal("不存在的 id（read）应报错")
	}
	if rp8 := call(t, srv.WsURL(), "fetch", payloads.FileFetchPayload{ID: "不存在"}); rp8.OK {
		t.Fatal("不存在的 id（fetch）应报错")
	}

	// save 缺 filename → 报错
	if rp9 := call(t, srv.WsURL(), "save", protocol.FileSavePayload{
		Data: base64.StdEncoding.EncodeToString([]byte("x")),
	}); rp9.OK {
		t.Fatal("缺 filename 应报错")
	}
}

// TestReadTruncation 超长文本按字符数截断并置 truncated（“没给全”显式告知）。
func TestReadTruncation(t *testing.T) {
	sc := startStubCenter(t)
	srv := startFiles(t, sc.URL(), 10)
	full := "一二三四五六七八九十还有超出的部分"
	rp := call(t, srv.WsURL(), "save", protocol.FileSavePayload{
		Data:     base64.StdEncoding.EncodeToString([]byte(full)),
		Filename: "long.txt",
	})
	if !rp.OK {
		t.Fatalf("save 失败: %s", rp.Error)
	}
	var sr protocol.FileSaveResult
	if err := protocol.DecodeRaw(rp.Data, &sr); err != nil {
		t.Fatal(err)
	}
	rp2 := call(t, srv.WsURL(), "read", protocol.FileReadPayload{ID: sr.ID})
	if !rp2.OK {
		t.Fatalf("read 失败: %s", rp2.Error)
	}
	var rr protocol.FileReadResult
	if err := protocol.DecodeRaw(rp2.Data, &rr); err != nil {
		t.Fatal(err)
	}
	if !rr.Truncated || rr.Text != "一二三四五六七八九十" {
		t.Fatalf("截断不符: %+v", rr)
	}
}

// TestToolExposure：模型能 save（URL 入库）→ read/write/edit_word，但 fetch 不暴露——
// 它回的是 base64，进了模型上下文只是撑爆窗口。这条断言防的是"顺手把所有动作都开出去"。
func TestToolExposure(t *testing.T) {
	sc := startStubCenter(t)
	srv := startFiles(t, sc.URL(), 4000)
	_ = srv
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(sc.Registers()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	tools := map[string]bool{}
	for _, reg := range sc.Registers() {
		for _, m := range reg.Methods {
			if m.Tool {
				tools[m.Name] = true
			}
		}
	}
	for _, want := range []string{"save", "read", "write", "edit_word"} {
		if !tools[want] {
			t.Fatalf("files.%s 没暴露给模型; 实际暴露=%v", want, tools)
		}
	}
	if tools["fetch"] {
		t.Fatal("files.fetch 不该暴露给模型（base64 会撑爆上下文）")
	}
}
