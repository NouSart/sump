package tests

// B5.2 独立发布验收：真实服务进程 + 真实 SPv2 strict 连接 + 隔离数据目录。
// 本文件只写断言与独立夹具，不改生产实现；原始 go test -v 输出归档在批 B 审计目录。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
	"github.com/vmihailenco/msgpack/v5"
)

type b5Proc struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	stopped bool
}

func b5StartProc(t *testing.T, bin string, args ...string) *b5Proc {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 %s 失败: %v", bin, err)
	}
	p := &b5Proc{cmd: cmd}
	t.Cleanup(p.Stop)
	return p
}

func (p *b5Proc) Stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.stopped = true
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.cmd.Process.Wait()
	}
}

func (p *b5Proc) PID() int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func b5StrictCenter(t *testing.T, h *authHarness, overrides map[string]map[string]string) (string, *spv2.Client, *settingsRecorder) {
	t.Helper()
	bin := h.CenterBinary(t)
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	if len(overrides) > 0 {
		raw, err := json.Marshal(map[string]any{"version": 1, "overrides": overrides})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(settingsPath, raw, 0o644); err != nil {
			t.Fatalf("写 settings.json: %v", err)
		}
	}
	port := freePort(t)
	url := spv2URL(port)
	b5StartProc(t, bin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port), "-settings", settingsPath)...)
	waitWSReady(t, url, 60*time.Second)
	h.AttachCenter(t, url)
	obs, rec := s4StrictObserver(t, h)
	return url, obs, rec
}

func b5StartSession(t *testing.T, h *authHarness, centerURL, dbFile string) (string, *b5Proc) {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	port := freePort(t)
	url := spv2URL(port)
	p := b5StartProc(t, bin, append(h.Args("session"),
		"-name", "session", "-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL, "-db", dbFile, "-history", "12")...)
	waitWSReady(t, url, 60*time.Second)
	return url, p
}

func b5StartExperience(t *testing.T, h *authHarness, centerURL, dbFile, sharedFile string) (string, *b5Proc) {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/experience/cmd/experience")
	port := freePort(t)
	url := spv2URL(port)
	p := b5StartProc(t, bin, append(h.Args("experience"),
		"-name", "experience", "-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL, "-db", dbFile, "-shared-db", sharedFile)...)
	waitWSReady(t, url, 60*time.Second)
	return url, p
}

func b5Dial(t *testing.T, h *authHarness, name, url string) *spv2.Client {
	t.Helper()
	return h.DialAs(t, name, url)
}

func b5CallRaw(t *testing.T, conn *spv2.Client, work, from, to, method string, in any, edit func(*spv2.Frame)) ([]byte, error) {
	t.Helper()
	f, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef(to), method, in)
	if err != nil {
		t.Fatalf("构造 %s→%s.%s 失败: %v", from, to, method, err)
	}
	if edit != nil {
		edit(&f)
	}
	if err := f.Validate(); err != nil {
		t.Fatalf("测试帧 %s.%s 不合法: %v", to, method, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := conn.Call(ctx, f)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func b5CallOK(t *testing.T, conn *spv2.Client, work, from, to, method string, in any, out any, edit func(*spv2.Frame)) []byte {
	t.Helper()
	raw, err := b5CallRaw(t, conn, work, from, to, method, in, edit)
	if err != nil {
		t.Fatalf("%s.%s 调用失败: %v", to, method, err)
	}
	if out != nil {
		if err := protocol.DecodeRaw(raw, out); err != nil {
			t.Fatalf("解码 %s.%s 回执失败: %v", to, method, err)
		}
	}
	return raw
}

func b5ErrorCodeReason(t *testing.T, err error) (string, string) {
	t.Helper()
	if err == nil {
		return "", ""
	}
	var se *spv2.Error
	if !errors.As(err, &se) || se == nil {
		t.Fatalf("期望 SPv2 错误回执，实际 %T: %v", err, err)
	}
	reason := ""
	if se.Details != nil {
		if s, ok := se.Details["reason"].(string); ok {
			reason = s
		}
	}
	return se.Code, reason
}

func b5SeedWork(t *testing.T, h *authHarness, sessURL, work, agent, conv, entry, service, action, wake string, execDeadlineMS int64) (callID, taskID string) {
	t.Helper()
	conn := b5Dial(t, h, agent, sessURL)
	var opened protocol.WorkOpenResult
	b5CallOK(t, conn, work, agent, "session", "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: conv, TaskName: "批B发布验收 " + work, Boss: entry,
	}, &opened, nil)
	if opened.TaskID == "" {
		t.Fatalf("work_open 未返回 task_id: %+v", opened)
	}
	var co protocol.CallOpenResult
	b5CallOK(t, conn, work, agent, "session", "call_open", protocol.CallOpenPayload{
		Work: work, Service: service, Action: action, Mode: "once", Pausable: true,
		Wake: wake, ExecDeadlineMS: execDeadlineMS,
	}, &co, nil)
	if co.CallID == "" {
		t.Fatalf("call_open 未返回 call_id: %+v", co)
	}
	return co.CallID, opened.TaskID
}

func b5SignResult(t *testing.T, seed []byte, work, callID, source string, p protocol.AsyncResultPayload) protocol.AsyncResultPayload {
	t.Helper()
	env, err := reportsig.Sign(reportsig.RawFields{
		Work: work, CallID: callID, SourceService: source, ReportID: p.ReportID,
		ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID, RawPhase: p.Phase,
		Final: p.Final, Text: p.Text, Data: append([]byte(nil), p.Data...),
	}, reportsig.RoleOwnerTool, seed)
	if err != nil {
		t.Fatalf("签 report_result 失败: %v", err)
	}
	p.SigAlg, p.SignerKeyFP, p.Sig = env.SigAlg, env.SignerKeyFP, append([]byte(nil), env.Sig...)
	return p
}

func b5SendResult(t *testing.T, conn *spv2.Client, work, callID, from string, p protocol.AsyncResultPayload, edit func(*spv2.Frame)) ([]byte, error) {
	t.Helper()
	return b5CallRaw(t, conn, work, from, "session", "report_result", p, func(f *spv2.Frame) {
		f.CallID = callID
		if edit != nil {
			edit(f)
		}
	})
}

func b5SignStore(t *testing.T, seed []byte, p protocol.StorePayload, source string) protocol.StorePayload {
	t.Helper()
	if p.Report == nil {
		t.Fatalf("b5SignStore 需要 Report")
	}
	r := p.Report
	env, err := reportsig.Sign(reportsig.RawFields{
		Work: p.Work, CallID: r.CallID, SourceService: r.SourceService, ReportID: r.ReportID,
		ReportSeq: r.ReportSeq, RemoteItemID: r.RemoteItemID, RawPhase: r.Phase,
		Final: r.Final, Text: p.Content, Data: append([]byte(nil), r.Data...),
	}, reportsig.RoleOwnerTool, seed)
	if err != nil {
		t.Fatalf("签 store+Report 失败: %v", err)
	}
	p.ReportSig = &protocol.ReportSignature{SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: append([]byte(nil), env.Sig...)}
	return p
}

func b5SendStore(t *testing.T, conn *spv2.Client, work, callID, from string, p protocol.StorePayload) ([]byte, error) {
	t.Helper()
	return b5CallRaw(t, conn, work, from, "session", "store", p, func(f *spv2.Frame) {
		f.CallID = callID
	})
}

func b5Snapshot(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatalf("列出数据库表: %v", err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, name := range names {
		r, err := db.Query(`SELECT * FROM "` + strings.ReplaceAll(name, `"`, `""`) + `"`)
		if err != nil {
			t.Fatalf("读取表 %s: %v", name, err)
		}
		cols, err := r.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				t.Fatalf("扫描 %s: %v", name, err)
			}
			var parts []string
			for i, v := range vals {
				switch x := v.(type) {
				case nil:
					parts = append(parts, cols[i]+"=NULL")
				case []byte:
					parts = append(parts, cols[i]+"=0x"+hex.EncodeToString(x))
				case string:
					parts = append(parts, fmt.Sprintf("%s=%q", cols[i], x))
				default:
					parts = append(parts, fmt.Sprintf("%s=%v", cols[i], x))
				}
			}
			lines = append(lines, strings.Join(parts, " | "))
		}
		if err := r.Err(); err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(lines)
		out[name] = lines
	}
	return out
}

func b5AssertSnapshotEqual(t *testing.T, what string, before, after map[string][]string) {
	t.Helper()
	if reflect.DeepEqual(before, after) {
		return
	}
	var diffs []string
	seen := map[string]bool{}
	for name := range before {
		seen[name] = true
	}
	for name := range after {
		seen[name] = true
	}
	for name := range seen {
		if !reflect.DeepEqual(before[name], after[name]) {
			diffs = append(diffs, fmt.Sprintf("%s(前%d行/后%d行)", name, len(before[name]), len(after[name])))
		}
	}
	sort.Strings(diffs)
	t.Fatalf("%s 后业务库发生写入（应全表逐行不变）：%s", what, strings.Join(diffs, ", "))
}

func b5QueryInt(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("查询计数失败 %q: %v", query, err)
	}
	return n
}

func b5Wait(t *testing.T, what string, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待超时（%s，%v）", what, timeout)
}

func TestB5ReleaseF09F10StrictReportAdmissionE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "shell", "e2e-boss", "e2e-observer")
	h.Bootstrap(t)
	centerURL, _, _ := b5StrictCenter(t, h, nil)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "session.db")
	sessURL, _ := b5StartSession(t, h, centerURL, dbFile)
	_, _ = b5StartExperience(t, h, centerURL, filepath.Join(dir, "experience.db"), filepath.Join(dir, "shared.db"))
	h.WaitRosterHas(t, "session", 30*time.Second)
	h.WaitRosterHas(t, "experience", 30*time.Second)
	db := openLedgerDB(t, dbFile)
	shellSeed := h.keySeed(t, "shell")
	shellConn := b5Dial(t, h, "shell", sessURL)
	reasonerConn := b5Dial(t, h, "reasoner", sessURL)

	// F09：strict 真连接 + 真报告签名，以 owner_tool 角色入账。
	const w = "w-b5-f09"
	callID, _ := b5SeedWork(t, h, sessURL, w, "reasoner", "conv-"+w, "e2e-boss", "shell", "run", "each", 0)
	altCall, _ := b5SeedWork(t, h, sessURL, w, "reasoner", "conv-"+w, "e2e-boss", "shell", "run", "each", 0)
	const wAlt = "w-b5-f09-alt"
	altWorkCall, _ := b5SeedWork(t, h, sessURL, wAlt, "reasoner", "conv-"+wAlt, "e2e-boss", "shell", "run", "each", 0)

	// 先对多个会改变已签摘要的字段逐一篡改，并确认每次拒绝都不写业务库。
	baseData := msgpack.RawMessage(mustB5Encode(t, map[string]any{"n": "a"}))
	altData := msgpack.RawMessage(mustB5Encode(t, map[string]any{"n": "b"}))
	valid := func(id string) protocol.AsyncResultPayload {
		return b5SignResult(t, shellSeed, w, callID, "shell", protocol.AsyncResultPayload{
			ItemID: "item-f09-" + id, Phase: "done", Text: "原始已签完成正文", Data: baseData, Final: true,
			ReportID: "r-f09-" + id, ReportSeq: 1,
		})
	}
	type negCase struct {
		name string
		send func() error
		code string
		want string
	}
	neg := []negCase{
		{"missing_signature", func() error {
			p := protocol.AsyncResultPayload{ItemID: "item-missing", Phase: "done", Text: "缺签", Final: true, ReportID: "r-missing", ReportSeq: 1}
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_missing"},
		{"bad_signature_byte_flip", func() error {
			p := valid("bad")
			p.Sig[len(p.Sig)-1] ^= 0x01
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_phase", func() error {
			p := valid("phase")
			p.Phase = "failed"
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_final", func() error {
			p := valid("final")
			p.Final = false
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_text", func() error {
			p := valid("text")
			p.Text += "篡改"
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_data", func() error {
			p := valid("data")
			p.Data = altData
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_item_id", func() error {
			p := valid("item")
			p.ItemID += "-tampered"
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_report_id", func() error {
			p := valid("rid")
			p.ReportID += "-tampered"
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_report_seq", func() error {
			p := valid("seq")
			p.ReportSeq++
			_, err := b5SendResult(t, shellConn, w, callID, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_frame_call_id", func() error {
			p := valid("callid")
			_, err := b5SendResult(t, shellConn, w, altCall, "shell", p, nil)
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
		{"tamper_frame_work", func() error {
			p := valid("work")
			_, err := b5CallRaw(t, shellConn, wAlt, "shell", "session", "report_result", p, func(f *spv2.Frame) { f.CallID = altWorkCall })
			return err
		}, spv2.CodePermissionDenied, "signature_invalid"},
	}
	for _, tc := range neg {
		before := b5Snapshot(t, db)
		err := tc.send()
		code, reason := b5ErrorCodeReason(t, err)
		if err == nil || code != tc.code || reason != tc.want {
			t.Fatalf("F09 %s: 期望硬拒 code=%s reason=%s，实际 err=%v（code=%q reason=%q）", tc.name, tc.code, tc.want, err, code, reason)
		}
		b5AssertSnapshotEqual(t, "F09 "+tc.name, before, b5Snapshot(t, db))
	}

	good := valid("good")
	raw, err := b5SendResult(t, shellConn, w, callID, "shell", good, nil)
	if err != nil {
		t.Fatalf("F09 已签 report_result 正向应成功: %v", err)
	}
	var rr struct {
		Status   string `msgpack:"status"`
		ItemID   string `msgpack:"item_id"`
		Seq      int64  `msgpack:"seq"`
		Ledgered bool   `msgpack:"ledgered"`
	}
	if err := protocol.DecodeRaw(raw, &rr); err != nil || rr.Status != "recorded" || !rr.Ledgered {
		t.Fatalf("F09 正向回执不符: raw=%s err=%v", raw, err)
	}
	var prov, skind, rawPhase, rawItem, rawHash, alg, fp string
	var sig []byte
	var witness string
	if err := db.QueryRow(`SELECT provenance, source_kind, raw_phase, remote_item_id, raw_text_sha256, sig_alg, sig, signer_key_fp, inbound_witness_json
		FROM report_receipts WHERE work=? AND report_id=?`, w, good.ReportID).Scan(&prov, &skind, &rawPhase, &rawItem, &rawHash, &alg, &sig, &fp, &witness); err != nil {
		t.Fatalf("读 F09 report_receipts: %v", err)
	}
	if prov != "signed_verified" || skind != "owner_tool" || rawPhase != "done" || rawItem != good.ItemID ||
		rawHash != reportsig.TextSHA256(good.Text) || alg != "ed25519" || fp != good.SignerKeyFP || !bytes.Equal(sig, good.Sig) {
		t.Fatalf("F09 回执持久化不符: prov=%s kind=%s rawPhase=%s rawItem=%s alg=%s fp=%s sigByteEq=%v",
			prov, skind, rawPhase, rawItem, alg, fp, bytes.Equal(sig, good.Sig))
	}
	var wit map[string]any
	if err := json.Unmarshal([]byte(witness), &wit); err != nil || wit["authMode"] != "strict" || wit["authenticated"] != true ||
		wit["peerID"] != "shell" || wit["method"] != "report_result" || wit["workID"] != w || wit["callID"] != callID {
		t.Fatalf("F09 入站见证快照不符: %s err=%v", witness, err)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_result' AND content=?`, w, good.Text); n != 1 {
		t.Fatalf("F09 工具结果消息应恰一条，实际 %d", n)
	}
	var execState, observe, phase string
	if err := db.QueryRow(`SELECT exec_state, observe_state, COALESCE(phase,'') FROM calls WHERE id=?`, callID).Scan(&execState, &observe, &phase); err != nil {
		t.Fatal(err)
	}
	if execState != "done" || observe != "closed" || phase != "done" {
		t.Fatalf("F09 calls 未按已签终报推进: exec=%s observe=%s phase=%s", execState, observe, phase)
	}

	// 同一份已签报告完整重放：仍返回原回执，不新增行；坏签重传同一 report_id 不能靠去重成功。
	beforeReplay := b5Snapshot(t, db)
	raw2, err := b5SendResult(t, shellConn, w, callID, "shell", good, nil)
	if err != nil {
		t.Fatalf("F09 同签同载荷重放应返回原回执: %v", err)
	}
	var rr2 struct {
		Status   string `msgpack:"status"`
		ItemID   string `msgpack:"item_id"`
		Seq      int64  `msgpack:"seq"`
		Ledgered bool   `msgpack:"ledgered"`
	}
	if err := protocol.DecodeRaw(raw2, &rr2); err != nil || rr2.Status != "duplicate" || !rr2.Ledgered || rr2.ItemID != rr.ItemID || rr2.Seq != rr.Seq {
		t.Fatalf("F09 重放回执不符: %+v err=%v", rr2, err)
	}
	_ = beforeReplay
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND report_id=?`, w, good.ReportID); n != 1 {
		t.Fatalf("F09 重放不得多写回执: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_result'`, w); n != 1 {
		t.Fatalf("F09 重放不得多写工具消息: %d", n)
	}
	beforeBadReplay := b5Snapshot(t, db)
	badReplay := good
	badReplay.Sig = append([]byte(nil), good.Sig...)
	badReplay.Sig[0] ^= 0x80
	_, err = b5SendResult(t, shellConn, w, callID, "shell", badReplay, nil)
	code, reason := b5ErrorCodeReason(t, err)
	if err == nil || code != spv2.CodePermissionDenied || reason != "signature_invalid" {
		t.Fatalf("F09 已有 report_id 的坏签重试必须硬拒 signature_invalid，得到 err=%v code=%q reason=%q", err, code, reason)
	}
	b5AssertSnapshotEqual(t, "F09 已有回执后的坏签重试", beforeBadReplay, b5Snapshot(t, db))

	// F10：store+Report 正向（真实 strict shell 身份、有效签名），错外层字段一律取账本/锁死值。
	const ws = "w-b5-f10-store"
	storeCall, storeTask := b5SeedWork(t, h, sessURL, ws, "shell", "conv-"+ws, "e2e-boss", "shell", "run", "each", 0)
	storeText := "store 已签原始完成正文"
	outerData := msgpack.RawMessage(mustB5Encode(t, map[string]any{"v": 7, "tag": "store"}))
	sp := protocol.StorePayload{
		ConversationID: "forged-conversation", Work: ws, Boss: "forged-boss", Role: "assistant", Content: storeText,
		Kind: "plain-note", Meta: `{"forged":true}`, Seq: 987654, TaskID: "forged-task", TaskName: "forged-name",
		ClientItemID: "forged-client-key", Visibility: "task", Wake: true,
		Report: &protocol.StoreReport{SourceService: "shell", ReportID: "r-f10-store-1", ReportSeq: 1, CallID: storeCall,
			Phase: "done", Final: true, Data: outerData, RemoteItemID: "item-f10-store"},
	}
	sp = b5SignStore(t, shellSeed, sp, "shell")
	raw, err = b5SendStore(t, shellConn, ws, storeCall, "shell", sp)
	if err != nil {
		t.Fatalf("F10 已签 store+Report 正向应成功: %v", err)
	}
	var sr protocol.StoreResult
	if err := protocol.DecodeRaw(raw, &sr); err != nil || sr.ItemID == "" || sr.Deduped {
		t.Fatalf("F10 store 回执不符: raw=%s err=%v", raw, err)
	}
	var cid, wid, boss, role, content, kind, meta, taskID, visibility, clientKey string
	if err := db.QueryRow(`SELECT m.conversation_id,m.work_id,c.entry,m.role,m.content,m.kind,m.meta,m.task_id,m.visibility,s.client_item_id
		FROM messages m JOIN conversations c ON c.id=m.conversation_id
		JOIN store_receipts s ON s.work=m.work_id AND s.item_id=CAST(m.id AS TEXT)
		WHERE m.id=?`, sr.ItemID).Scan(&cid, &wid, &boss, &role, &content, &kind, &meta, &taskID, &visibility, &clientKey); err != nil {
		t.Fatalf("读 F10 规范消息: %v", err)
	}
	if cid != "conv-"+ws || wid != ws || boss != "e2e-boss" || role != "tool" || kind != "tool_result" ||
		content != storeText || taskID != storeTask || visibility != "work" || clientKey != "report:shell:r-f10-store-1" {
		t.Fatalf("F10 外层字段未按账本派生的规范值入账: conv=%q work=%q boss=%q role=%q kind=%q content=%q task=%q vis=%q key=%q",
			cid, wid, boss, role, kind, content, taskID, visibility, clientKey)
	}
	var metaMap map[string]any
	if err := json.Unmarshal([]byte(meta), &metaMap); err != nil || metaMap["tool"] != "shell" || metaMap["call_id"] != storeCall ||
		metaMap["item_id"] != "item-f10-store" || metaMap["phase"] != "done" || strings.Contains(meta, "forged") {
		t.Fatalf("F10 Meta 未重建: %s err=%v", meta, err)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND report_id=? AND provenance='signed_verified' AND source_kind='owner_tool'`, ws, "r-f10-store-1"); n != 1 {
		t.Fatalf("F10 未写 signed_verified 回执: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='user'`, ws); n != 0 {
		t.Fatalf("F10 伪造外层 Wake=true 不得创建用户触发: %d", n)
	}

	// F10 负向：缺签 store+Report；reasoner 在 strict 连接上签自己或冒签 shell 借 store 代报，两条都硬拒零写入。
	const wsMiss = "w-b5-f10-missing"
	missCall, _ := b5SeedWork(t, h, sessURL, wsMiss, "shell", "conv-"+wsMiss, "e2e-boss", "shell", "run", "each", 0)
	missPayload := protocol.StorePayload{Work: wsMiss, Content: "缺签 store 补报",
		Report: &protocol.StoreReport{SourceService: "shell", ReportID: "r-f10-missing", ReportSeq: 1, CallID: missCall, Phase: "done", Final: true, RemoteItemID: "item-missing"}}
	before := b5Snapshot(t, db)
	_, err = b5SendStore(t, shellConn, wsMiss, missCall, "shell", missPayload)
	code, reason = b5ErrorCodeReason(t, err)
	if err == nil || code != spv2.CodePermissionDenied || reason != "signature_missing" {
		t.Fatalf("F10 缺签 store+Report 必须硬拒 signature_missing，得到 err=%v code=%q reason=%q", err, code, reason)
	}
	b5AssertSnapshotEqual(t, "F10 缺签 store+Report", before, b5Snapshot(t, db))

	const wImp = "w-b5-f10-impersonate"
	impCall, _ := b5SeedWork(t, h, sessURL, wImp, "reasoner", "conv-"+wImp, "e2e-boss", "shell", "run", "each", 0)
	imp := protocol.StorePayload{ConversationID: "conv-" + wImp, Work: wImp, Content: "reasoner 借 store 自称 shell",
		Report: &protocol.StoreReport{SourceService: "shell", ReportID: "r-f10-imp", ReportSeq: 1, CallID: impCall, Phase: "accepted", RemoteItemID: "item-imp"}}
	before = b5Snapshot(t, db)
	_, err = b5SendStore(t, reasonerConn, wImp, impCall, "reasoner", imp)
	code, reason = b5ErrorCodeReason(t, err)
	if err == nil || code != spv2.CodePermissionDenied || reason != "report_source_unauthorized" {
		t.Fatalf("F10 reasoner 无签冒名必须硬拒 report_source_unauthorized，得到 err=%v code=%q reason=%q", err, code, reason)
	}
	b5AssertSnapshotEqual(t, "F10 reasoner 无签冒名", before, b5Snapshot(t, db))
	impSigned := imp
	impSigned.ReportSig = &protocol.ReportSignature{}
	rseed := h.keySeed(t, "reasoner")
	env, err := reportsig.Sign(reportsig.RawFields{
		Work: impSigned.Work, CallID: impCall, SourceService: "shell", ReportID: impSigned.Report.ReportID,
		ReportSeq: 1, RemoteItemID: impSigned.Report.RemoteItemID, RawPhase: impSigned.Report.Phase,
		Final: impSigned.Report.Final, Text: impSigned.Content,
	}, reportsig.RoleOwnerTool, rseed)
	if err != nil {
		t.Fatal(err)
	}
	impSigned.ReportSig = &protocol.ReportSignature{SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: env.Sig}
	before = b5Snapshot(t, db)
	_, err = b5SendStore(t, reasonerConn, wImp, impCall, "reasoner", impSigned)
	code, reason = b5ErrorCodeReason(t, err)
	if err == nil || code != spv2.CodePermissionDenied || reason != "report_source_unauthorized" {
		t.Fatalf("F10 reasoner 自签冒名必须硬拒 report_source_unauthorized，得到 err=%v code=%q reason=%q", err, code, reason)
	}
	b5AssertSnapshotEqual(t, "F10 reasoner 自签冒名", before, b5Snapshot(t, db))

	// ordinary store 回归：无 Report 的 user 消息原路径可写，不要求签名、不进 report_receipts。
	const wo = "w-b5-ordinary"
	b5SeedWork(t, h, sessURL, wo, "reasoner", "conv-"+wo, "e2e-boss", "shell", "run", "each", 0)
	ordinary := protocol.StorePayload{ConversationID: "conv-" + wo, Work: wo, Role: "user", Kind: "user",
		Content: "ordinary store 不携带 Report", ClientItemID: "ordinary-key-1"}
	raw, err = b5CallRaw(t, reasonerConn, wo, "reasoner", "session", "store", ordinary, nil)
	if err != nil {
		t.Fatalf("ordinary store 回归失败: %v", err)
	}
	if err := protocol.DecodeRaw(raw, &sr); err != nil || sr.ItemID == "" {
		t.Fatalf("ordinary store 回执不符: raw=%s err=%v", raw, err)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND content=? AND kind='user'`, wo, ordinary.Content); n != 1 {
		t.Fatalf("ordinary store 消息未写入: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=?`, wo); n != 0 {
		t.Fatalf("ordinary store 不得进入 report_receipts: %d", n)
	}
	t.Logf("F09/F10 通过：strict 真实连接+真签 report_result/store+Report 正例、缺签/坏签/逐字段篡改/冒名硬拒与全库零副作用、ordinary store 回归；call=%s/%s", callID, storeCall)
}

func mustB5Encode(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := protocol.EncodePayload(v)
	if err != nil {
		t.Fatalf("编码夹具载荷: %v", err)
	}
	return raw
}

// 下面的 LLM / 账本等待夹具与 S-14 真进程场景测试共用。
type b5LLMRecord struct {
	Messages []map[string]any
	RawBody  string
}

type b5FakeLLM struct {
	mu       sync.Mutex
	calls    int
	fail     bool
	requests []b5LLMRecord
	srv      *httptest.Server
	handle   func(messages []map[string]any, call int) map[string]any
}

func (l *b5FakeLLM) SetFail(fail bool) {
	l.mu.Lock()
	l.fail = fail
	l.mu.Unlock()
}

func b5StartFakeLLM(t *testing.T, handle func(messages []map[string]any, call int) map[string]any) *b5FakeLLM {
	t.Helper()
	l := &b5FakeLLM{handle: handle}
	l.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		msgs, _ := req["messages"].([]any)
		out := make([]map[string]any, 0, len(msgs))
		for _, m := range msgs {
			if mm, ok := m.(map[string]any); ok {
				out = append(out, mm)
			}
		}
		l.mu.Lock()
		l.calls++
		n := l.calls
		l.requests = append(l.requests, b5LLMRecord{Messages: out, RawBody: string(body)})
		h := l.handle
		fail := l.fail
		l.mu.Unlock()
		if fail {
			http.Error(w, "judgment model unavailable for B5 R9 stalled boundary", http.StatusInternalServerError)
			return
		}
		msg := h(out, n)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(l.srv.Close)
	return l
}

func (l *b5FakeLLM) URL() string { return l.srv.URL }

func (l *b5FakeLLM) Calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

func (l *b5FakeLLM) Requests() []b5LLMRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]b5LLMRecord, len(l.requests))
	copy(out, l.requests)
	return out
}

func b5StartReasoner(t *testing.T, h *authHarness, centerURL, llmURL, logPath string) (string, *b5Proc) {
	t.Helper()
	bin := buildService(t, "github.com/NouSart/sump/reasoner")
	port := freePort(t)
	url := spv2URL(port)
	args := append(h.Args("reasoner"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port), "-center", centerURL,
		"-llm-base", llmURL, "-llm-key", "test-key", "-llm-model", "fake-model",
		"-secret-file", "-", "-reflect=false", "-tool-notify", "each")
	cmd := exec.Command(bin, args...)
	if logPath != "" {
		f, err := os.Create(logPath)
		if err != nil {
			t.Fatalf("建 reasoner 日志: %v", err)
		}
		cmd.Stdout = f
		cmd.Stderr = f
		t.Cleanup(func() { _ = f.Close() })
	} else {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stdout
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 reasoner: %v", err)
	}
	p := &b5Proc{cmd: cmd}
	t.Cleanup(p.Stop)
	waitWSReady(t, url, 60*time.Second)
	return url, p
}

func b5LLMHasJudgment(msgs []map[string]any, judgmentID string) string {
	for _, m := range msgs {
		content, _ := m["content"].(string)
		if strings.Contains(content, "【L4 建议｜session 本地判断】") && strings.Contains(content, judgmentID) {
			return content
		}
	}
	return ""
}

func b5StatusCall(status string) map[string]any {
	return map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
		"id": "call_status_b5", "type": "function",
		"function": map[string]any{"name": "task_status", "arguments": fmt.Sprintf(`{"status":%q,"title":"执行未知待核实"}`, status)},
	}}}
}

func TestB5ReleaseF04F13F14F15R9JudgmentAndLateReportE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "shell", "e2e-boss", "e2e-observer")
	h.Bootstrap(t)
	centerURL, obs, rec := b5StrictCenter(t, h, map[string]map[string]string{
		"session": {"reconcile.interval_ms": "250", "call.exec_timeout_ms": "1500", "deliver.retry_ms": "500"},
	})
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "session.db")
	sessURL, _ := b5StartSession(t, h, centerURL, dbFile)
	_, _ = b5StartExperience(t, h, centerURL, filepath.Join(dir, "experience.db"), filepath.Join(dir, "shared.db"))
	h.WaitRosterHas(t, "session", 30*time.Second)
	h.WaitRosterHas(t, "experience", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "reconcile.interval_ms", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "call.exec_timeout_ms", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "deliver.retry_ms", 30*time.Second)
	db := openLedgerDB(t, dbFile)

	const w = "w-b5-judgment"
	const conv = "conv-" + w
	const callA, callB = "call-b5-a", "call-b5-b"
	reasonerConn := b5Dial(t, h, "reasoner", sessURL)
	var wo protocol.WorkOpenResult
	b5CallOK(t, reasonerConn, w, "reasoner", "session", "work_open", protocol.WorkOpenPayload{
		Work: w, ConversationID: conv, TaskName: "判断与迟到补报验收", Boss: "e2e-boss",
	}, &wo, nil)
	var ca, cb protocol.CallOpenResult
	b5CallOK(t, reasonerConn, w, "reasoner", "session", "call_open", protocol.CallOpenPayload{
		Work: w, Service: "shell", Action: "run", Mode: "once", Pausable: true, Wake: "batch", ExecDeadlineMS: 1500,
	}, &ca, nil)
	b5CallOK(t, reasonerConn, w, "reasoner", "session", "call_open", protocol.CallOpenPayload{
		Work: w, Service: "shell", Action: "run", Mode: "once", Pausable: true, Wake: "batch", ExecDeadlineMS: 20000,
	}, &cb, nil)
	if ca.CallID != callA || cb.CallID != callB {
		// call_open 分配 id；下文的 callA/callB 使用实际值，保持常量仅作文档占位。
	}
	callAID, callBID := ca.CallID, cb.CallID
	shellSeed := h.keySeed(t, "shell")
	shellConn := b5Dial(t, h, "shell", sessURL)

	// 独立 work 用于验证直接 context 回执的 F14 只读投影；不占主 work 的 pending 触发。
	const wCtx = "w-b5-context"
	ctxCallID, _ := b5SeedWork(t, h, sessURL, wCtx, "reasoner", "conv-"+wCtx, "e2e-boss", "shell", "run", "batch", 1500)
	ctxAccepted := b5SignResult(t, shellSeed, wCtx, ctxCallID, "shell", protocol.AsyncResultPayload{
		ItemID: "item-context", Phase: "accepted", Text: "context 投影样本调用已受理，不回报终态", ReportID: "r-context-accepted", ReportSeq: 1,
	})
	if _, err := b5SendResult(t, shellConn, wCtx, ctxCallID, "shell", ctxAccepted, nil); err != nil {
		t.Fatalf("发送 context 样本 accepted 失败: %v", err)
	}

	sendA := func(p protocol.AsyncResultPayload) {
		t.Helper()
		p = b5SignResult(t, shellSeed, w, callAID, "shell", p)
		if _, err := b5SendResult(t, shellConn, w, callAID, "shell", p, nil); err != nil {
			t.Fatalf("发送调用 A 的已签补报 %s/%d 失败: %v", p.ReportID, p.ReportSeq, err)
		}
	}
	sendB := func(p protocol.AsyncResultPayload) {
		t.Helper()
		p = b5SignResult(t, shellSeed, w, callBID, "shell", p)
		if _, err := b5SendResult(t, shellConn, w, callBID, "shell", p, nil); err != nil {
			t.Fatalf("发送调用 B 的已签补报 %s/%d 失败: %v", p.ReportID, p.ReportSeq, err)
		}
	}
	// A 永不回报；B 正常完成。两者 call_open 均声明 Wake=batch；A 在途时 B 的完成不得自动建 report 触发/唤醒。
	sendA(protocol.AsyncResultPayload{ItemID: "item-a", Phase: "accepted", Text: "调用A已受理，之后永不回报", ReportID: "r-a-accepted", ReportSeq: 1})
	sendB(protocol.AsyncResultPayload{ItemID: "item-b", Phase: "accepted", Text: "调用B已受理", ReportID: "r-b-accepted", ReportSeq: 1})
	sendB(protocol.AsyncResultPayload{ItemID: "item-b", Phase: "done", Text: "调用B正常完成输出", Final: true, ReportID: "r-b-done", ReportSeq: 2})
	b5Wait(t, "调用 B 正常完成且 A 仍在途", 10*time.Second, func() bool {
		var execB, phaseB, execA string
		if db.QueryRow(`SELECT exec_state, COALESCE(phase,'') FROM calls WHERE id=?`, callBID).Scan(&execB, &phaseB) != nil {
			return false
		}
		_ = db.QueryRow(`SELECT exec_state FROM calls WHERE id=?`, callAID).Scan(&execA)
		return execB == "done" && phaseB == "done" && execA == "running"
	})
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE work=? AND exec_state NOT IN ('done','failed','cancelled')`, w); n != 1 {
		t.Fatalf("CountInFlightCalls 真值应为 1（A 在途），实际 %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='report'`, w); n != 0 {
		t.Fatalf("batch 闸门应拦住 A 在途时 B 完成的 report 触发，实际 %d", n)
	}
	beforeSynthetic := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_result'`, w)

	var jid, jkind, jproducer, jcall, jbasis, juncert, jaction, jrevises string
	b5Wait(t, "A 执行到期只写 wait_expired 本地判断", 50*time.Second, func() bool {
		err := db.QueryRow(`SELECT judgment_id,kind,producer,COALESCE(call_id,''),basis_json,uncertainty,recommended_action,COALESCE(revises_id,'')
			FROM local_judgments WHERE work=? AND call_id=?`, w, callAID).Scan(&jid, &jkind, &jproducer, &jcall, &jbasis, &juncert, &jaction, &jrevises)
		return err == nil
	})
	if jkind != "wait_expired" || jproducer != "session" || jcall != callAID || jrevises != "" ||
		!strings.Contains(juncert, "unknown") || !strings.Contains(jaction, "人工") || !strings.Contains(jbasis, "不是工具终态") {
		t.Fatalf("wait_expired 判断字段不符: kind=%q producer=%q call=%q uncertainty=%q action=%q basis=%s", jkind, jproducer, jcall, juncert, jaction, jbasis)
	}
	var basis []struct {
		Category string `json:"category"`
		Ref      string `json:"ref"`
	}
	if err := json.Unmarshal([]byte(jbasis), &basis); err != nil {
		t.Fatalf("判断 basis_json 非结构化带类别依据: %v %s", err, jbasis)
	}
	cats := map[string]bool{}
	for _, it := range basis {
		cats[it.Category] = true
		if it.Category == "" {
			t.Fatalf("判断依据缺类别: %s", jbasis)
		}
	}
	for _, cat := range []string{"call_state", "unknown_attempt", "session_assessment"} {
		if !cats[cat] {
			t.Fatalf("wait_expired 判断依据缺 %s: %s", cat, jbasis)
		}
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM local_judgments WHERE work=?`, w); n != 1 {
		t.Fatalf("首次到期应恰一条判断，实际 %d", n)
	}
	state, item := s4TriggerState(t, db, w, "judgment")
	if state != "pending" || item != jid {
		t.Fatalf("judgment 触发应同事务为 pending 且 item=judgment_id，实际 state=%s item=%s", state, item)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND final=1`, w); n != 1 {
		t.Fatalf("应只有 B 的一条真实终报，A 不得被合成 timeout/final，实际 final 回执 %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND call_id=? AND final=1`, w, callAID); n != 0 {
		t.Fatalf("A 在途不得生成合成终态回执: %d", n)
	}
	var execA, phaseA, observeA string
	if err := db.QueryRow(`SELECT exec_state, COALESCE(phase,''), observe_state FROM calls WHERE id=?`, callAID).Scan(&execA, &phaseA, &observeA); err != nil {
		t.Fatal(err)
	}
	if execA != "running" || phaseA != "" || observeA == "closed" {
		t.Fatalf("判断不得把 A 压成工具终态: exec=%q phase=%q observe=%q", execA, phaseA, observeA)
	}
	if got := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_result'`, w); got != beforeSynthetic {
		t.Fatalf("到期判断不得新增合成工具消息: before=%d after=%d", beforeSynthetic, got)
	}

	// F14：直接 context 的只读 judgment 字段带依据/不确定性/建议，且未混进消息或工具终态。
	// 用独立 work 的到期判断验证，避免把主 work 的 pending 触发提前置成 assembled。
	var ctxJID, ctxKind, ctxUncert, ctxAction string
	b5Wait(t, "context 样本 work 写入到期判断", 10*time.Second, func() bool {
		err := db.QueryRow(`SELECT judgment_id,kind,uncertainty,recommended_action FROM local_judgments WHERE work=? AND call_id=?`, wCtx, ctxCallID).
			Scan(&ctxJID, &ctxKind, &ctxUncert, &ctxAction)
		return err == nil
	})
	var ctxResp protocol.ContextResponse
	b5CallOK(t, reasonerConn, wCtx, "reasoner", "session", "context", protocol.ContextRequest{
		Work: wCtx, Trigger: protocol.Trigger{Kind: "judgment", Item: ctxJID},
	}, &ctxResp, nil)
	if ctxResp.Completed || ctxResp.Judgment == nil || ctxResp.Judgment.JudgmentID != ctxJID || ctxResp.Judgment.Kind != ctxKind ||
		ctxResp.Judgment.CallID != ctxCallID || ctxResp.Judgment.Producer != "session" ||
		ctxResp.Judgment.Uncertainty != ctxUncert || ctxResp.Judgment.RecommendedAction != ctxAction || len(ctxResp.Judgment.Basis) < 3 {
		t.Fatalf("context 的 judgment 只读投影不符: %+v", ctxResp.Judgment)
	}
	for _, m := range ctxResp.Messages {
		if strings.Contains(m.Content, "session 的判断") || strings.Contains(m.Content, ctxJID) {
			t.Fatalf("判断内容不得混入模型 tool/user 消息: %+v", m)
		}
	}

	// F04/F13：真实 reasoner 进程启动时接收方原本离线；pending judgment 由现有对账重派唤醒，
	// 在 A 仍在途（CountInFlightCalls=1）时仍抵达模型，模型给出「执行未知/请人工」，无自动重试。
	portal := s4StartPortal(t, h)
	const finalText = "执行结果未知：这是 session 的本地判断，请人工核实；不会自动重试。"
	llm := b5StartFakeLLM(t, func(msgs []map[string]any, n int) map[string]any {
		if sug := b5LLMHasJudgment(msgs, jid); sug != "" {
			msg := b5StatusCall("done")
			msg["content"] = finalText
			return msg
		}
		return map[string]any{"role": "assistant", "content": ""}
	})
	reasonerURL, _ := b5StartReasoner(t, h, centerURL, llm.URL(), "")
	waitRosterAddr(t, obs, "reasoner", reasonerURL, 60*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 30*time.Second)

	delivered := s4WaitDeliver(t, portal, 45*time.Second, "离线重派 judgment 唤醒真实 reasoner 并交付人工核实说明")
	if delivered != finalText {
		t.Fatalf("交付文本不符: %q", delivered)
	}
	s4WaitTriggerState(t, db, w, "judgment", "completed", 15*time.Second)
	s4WaitWorkDone(t, db, w, 15*time.Second)
	s4WaitDeliveryState(t, db, w, "sent", 15*time.Second)
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)

	if got := llm.Calls(); got != 1 {
		t.Fatalf("离线重派 judgment 应只调一次模型、不得自动重试工具：calls=%d", got)
	}
	reqs := llm.Requests()
	if len(reqs) != 1 {
		t.Fatalf("模型请求数不符: %d", len(reqs))
	}
	sug := b5LLMHasJudgment(reqs[0].Messages, jid)
	for _, want := range []string{"【L4 建议｜session 本地判断】", "不是工具终态", "wait_expired", "uncertainty", "recommended_action", "call_state", "unknown_attempt", "不要", "自动重试"} {
		if !strings.Contains(sug, want) {
			t.Fatalf("真实 reasoner 提交给假模型的 L4 建议缺 %q: %s", want, sug)
		}
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE work=?`, w); n != 2 {
		t.Fatalf("模型判断步不得自动派发/重放工具：calls 总数应仍为 2，实际 %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE work=? AND exec_state NOT IN ('done','failed','cancelled')`, w); n != 1 {
		t.Fatalf("judgment 唤醒/答复后不得清零或改写 A 的在途计数，实际 %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_result'`, w); n != beforeSynthetic {
		t.Fatalf("判断步不得伪造工具结果：before=%d after=%d", beforeSynthetic, n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM deliveries WHERE work=?`, w); n != 1 {
		t.Fatalf("判断答复应只交付一次: deliveries=%d", n)
	}

	// 记录旧判断原列，随后 A 的迟到真实 signed_verified 终报经 strict 入账（F15）。
	oldRaw := b5JudgmentRaw(t, db, jid)
	toolBeforeLate := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_result'`, w)
	late := b5SignResult(t, shellSeed, w, callAID, "shell", protocol.AsyncResultPayload{
		ItemID: "item-a", Phase: "done", Text: "迟到真实终态：A 命令已完成", Final: true,
		ReportID: "r-a-late-final", ReportSeq: 2,
	})
	raw, err := b5SendResult(t, shellConn, w, callAID, "shell", late, nil)
	if err != nil {
		t.Fatalf("迟到 signed_verified 终报应正常入账: %v", err)
	}
	var lateReceipt struct {
		Status   string `msgpack:"status"`
		Ledgered bool   `msgpack:"ledgered"`
	}
	if err := protocol.DecodeRaw(raw, &lateReceipt); err != nil || lateReceipt.Status != "recorded" || !lateReceipt.Ledgered {
		t.Fatalf("迟到终报回执不符: raw=%s err=%v", raw, err)
	}
	b5Wait(t, "迟到真签终报推进 A 并追加修订判断", 10*time.Second, func() bool {
		return b5QueryInt(t, db, `SELECT COUNT(*) FROM local_judgments WHERE work=?`, w) == 2 &&
			b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE id=? AND exec_state='done' AND phase='done' AND observe_state='closed'`, callAID) == 1
	})
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND call_id=? AND provenance='signed_verified' AND final=1`, w, callAID); n != 1 {
		t.Fatalf("迟到已签终报应恰一条 signed_verified final 回执: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_result'`, w); n != toolBeforeLate+1 {
		t.Fatalf("迟到终报应恰新增一条工具结果消息: before=%d after=%d", toolBeforeLate, n)
	}
	if got := b5QueryInt(t, db, `SELECT COUNT(*) FROM local_judgments WHERE work=?`, w); got != 2 {
		t.Fatalf("应恰两条判断（原判断+修订）: %d", got)
	}
	if got := b5JudgmentRaw(t, db, jid); got != oldRaw {
		t.Fatalf("F15 旧判断行被改写:\n旧=%s\n新=%s", oldRaw, got)
	}
	var newID, newRevises, newKind, newBasis string
	if err := db.QueryRow(`SELECT judgment_id,COALESCE(revises_id,''),kind,basis_json FROM local_judgments WHERE work=? AND judgment_id<>? ORDER BY rowid DESC LIMIT 1`, w, jid).Scan(&newID, &newRevises, &newKind, &newBasis); err != nil {
		t.Fatalf("读修订判断: %v", err)
	}
	if newID == jid || newRevises != jid || newKind != jkind {
		t.Fatalf("修订判断字段不符: id=%s revises=%s kind=%s（旧 id=%s kind=%s）", newID, newRevises, newKind, jid, jkind)
	}
	var rb []struct {
		Category string `json:"category"`
		Ref      string `json:"ref"`
	}
	if err := json.Unmarshal([]byte(newBasis), &rb); err != nil {
		t.Fatalf("新判断 basis 不是 JSON: %v %s", err, newBasis)
	}
	var signedRef, priorRef string
	for _, it := range rb {
		switch it.Category {
		case "signed_verified":
			signedRef = it.Ref
		case "prior_judgment":
			priorRef = it.Ref
		}
	}
	if signedRef != "shell/r-a-late-final" || priorRef != jid {
		t.Fatalf("修订依据应引用真实已签回执并指回旧判断: signed=%q prior=%q basis=%s", signedRef, priorRef, newBasis)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='judgment'`, w); n != 1 {
		t.Fatalf("修订判断不得新建 judgment 触发: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='report'`, w); n != 0 {
		t.Fatalf("终态 work 的迟到报告不得新建 report 触发: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM deliveries WHERE work=?`, w); n != 1 {
		t.Fatalf("迟到报告与修订不得产生第二次交付: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='assistant'`, w); n != 1 {
		t.Fatalf("不得重复终稿 assistant 消息: %d", n)
	}
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)
	if got := portal.calls(); got != 1 {
		t.Fatalf("门户 deliver 处理器应有效调用一次，实际 %d", got)
	}
	t.Logf("F04/F13/F14/F15/R9 通过：A 永不回报、B 正常完成未越过 batch 闸门；judgment 离线重派唤醒真实 reasoner、A 仍在途仍给出人工核实说明且不自动重试；迟到 signed_verified 仅新增一条工具结果、旧判断不变并追加 revises（旧=%s 新=%s）", jid, newID)
	_ = execA
	_ = phaseA
	_ = observeA
	_ = reflect.DeepEqual
	_ = base64.RawURLEncoding
	_ = ed25519.SeedSize
	_ = sort.Strings
}

func b5JudgmentRaw(t *testing.T, db *sql.DB, jid string) string {
	t.Helper()
	var line string
	if err := db.QueryRow(`SELECT judgment_id||'|'||idempotency_key||'|'||work||'|'||COALESCE(call_id,'')||'|'||kind||'|'||producer||'|'||policy_key||'|'||policy_value||'|'||basis_json||'|'||uncertainty||'|'||recommended_action||'|'||COALESCE(revises_id,'')||'|'||created_at
		FROM local_judgments WHERE judgment_id=?`, jid).Scan(&line); err != nil {
		t.Fatalf("读判断原列 %s: %v", jid, err)
	}
	return line
}

type b5L1Result struct {
	Conclusion                  string `json:"conclusion"`
	BaselineCreationFiletimeRaw string `json:"baseline_creation_filetime_raw"`
	ObservedCreationFiletimeRaw string `json:"observed_creation_filetime_raw"`
	OpenLastErrorRaw            int    `json:"open_last_error_raw"`
	WaitRaw                     int    `json:"wait_raw"`
	SameAccountWindows          bool   `json:"same_account_windows_precondition"`
	QueriedAt                   string `json:"queried_at"`
}

func TestB5ReleaseF11ShellHardKillJudgmentAndL2GapE2E(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("F11 需要 Windows Job/L1/L2 真内核机制；POSIX 不提供该保证")
	}
	bash := m1Bash(t)
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "shell", "e2e-approval", "e2e-boss", "e2e-observer")
	h.Bootstrap(t)
	centerURL, obs, rec := b5StrictCenter(t, h, map[string]map[string]string{
		"session": {"reconcile.interval_ms": "250", "call.exec_timeout_ms": "1500", "deliver.retry_ms": "500"},
	})
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "session.db")
	sessURL, _ := b5StartSession(t, h, centerURL, dbFile)
	_ = sessURL
	_, _ = b5StartExperience(t, h, centerURL, filepath.Join(dir, "experience.db"), filepath.Join(dir, "shared.db"))
	h.WaitRosterHas(t, "session", 30*time.Second)
	h.WaitRosterHas(t, "experience", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "reconcile.interval_ms", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "call.exec_timeout_ms", 30*time.Second)
	db := openLedgerDB(t, dbFile)

	m1StrictApproval(t, h)
	h.WaitRosterHas(t, "e2e-approval", 30*time.Second)
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	shellDB := filepath.Join(dir, "shell.db")
	shellBin := buildService(t, "github.com/NouSart/sump/shell")
	shellPort := freePort(t)
	shellURL := spv2URL(shellPort)
	shellProc := b5StartProc(t, shellBin, append(h.Args("shell"),
		"-name", "shell", "-addr", fmt.Sprintf("127.0.0.1:%d", shellPort), "-center", centerURL,
		"-root", root, "-shell", bash, "-approval", "e2e-approval", "-timeout-ms", "120000", "-db", shellDB)...)
	waitWSReady(t, shellURL, 60*time.Second)
	h.WaitRosterHas(t, "shell", 30*time.Second)

	portal := s4StartPortal(t, h)
	marker := filepath.Join(root, "side-effect.log")
	pidFile := filepath.Join(root, "command.pid")
	command := fmt.Sprintf("printf 'started\\n' >> '%s'; cat /proc/$$/winpid > '%s'; sleep 30",
		filepath.ToSlash(marker), filepath.ToSlash(pidFile))
	argsJSON, _ := json.Marshal(map[string]any{"command": command})
	const finalText = "执行结果未知：shell 被硬杀且没有退出读数，请人工核实；不会自动重试。"
	fakeLLM := b5StartFakeLLM(t, func(msgs []map[string]any, n int) map[string]any {
		for _, m := range msgs {
			content, _ := m["content"].(string)
			if strings.Contains(content, "【L4 建议｜session 本地判断】") {
				msg := b5StatusCall("done")
				msg["content"] = finalText
				return msg
			}
		}
		dispatched := false
		for _, m := range msgs {
			if m["role"] == "tool" {
				dispatched = true
			}
			if tcs, ok := m["tool_calls"].([]any); ok && len(tcs) > 0 {
				dispatched = true
			}
		}
		if !dispatched {
			return map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": "call_shell_b5", "type": "function",
				"function": map[string]any{"name": "shell__run", "arguments": string(argsJSON)},
			}}}
		}
		return map[string]any{"role": "assistant", "content": ""}
	})
	reasonerURL, _ := b5StartReasoner(t, h, centerURL, fakeLLM.URL(), "")
	waitRosterAddr(t, obs, "reasoner", reasonerURL, 60*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 30*time.Second)
	waitRosterAddr(t, obs, "shell", shellURL, 30*time.Second)

	const w = "w-b5-f11"
	const conv = "conv-" + w
	s4SendMessage(t, h, reasonerURL, w, conv, "启动长命令并验证 shell 被硬杀后的执行未知语义")

	callID := m1WaitReceiptPhase(t, db, w, "approved", 60*time.Second)
	var remoteItem string
	b5Wait(t, "calls 回填 shell 受理句柄", 10*time.Second, func() bool {
		return db.QueryRow(`SELECT COALESCE(remote_item_id,'') FROM calls WHERE id=?`, callID).Scan(&remoteItem) == nil && remoteItem != ""
	})
	shellRO := openShellDBReadOnly(t, shellDB)
	base := waitShellBaseline(t, shellRO, remoteItem, 20*time.Second)
	if base.Work != w || base.CallID != callID || base.JobMemberRecorded != 1 || base.PID <= 0 || base.CreationRawBits == 0 {
		t.Fatalf("shell 真实基线不符: %+v call=%s", base, callID)
	}
	b5Wait(t, "命令副作用标记与 PID 文件出现（确认命令已开始执行）", 15*time.Second, func() bool {
		b, err := os.ReadFile(marker)
		return err == nil && strings.Contains(string(b), "started")
	})
	readingsBefore, err := queryShellReadings(shellRO, base.BaselineID)
	if err != nil {
		t.Fatalf("读 shell 读数表: %v", err)
	}
	if len(readingsBefore) != 0 {
		t.Fatalf("命令仍在运行时不得已有 L2 最终退出读数: %+v", readingsBefore)
	}
	t.Logf("F11 杀 shell 前：base=%s pid=%d creation_raw=0x%016x job_member_recorded=%d readings=0 call=%s item=%s",
		base.BaselineID, base.PID, base.CreationRawBits, base.JobMemberRecorded, callID, remoteItem)

	// 硬杀真实 shell 进程；内核 Job 关闭应杀掉命令，shell 来不及持句柄读取并写 L2。
	shellProc.Stop()
	l1Bin := buildServiceNamed(t, "github.com/NouSart/sump/l1check/cmd/l1check", "sump-l1check-b5")
	var l1 b5L1Result
	var l1Raw []byte
	deadline := time.Now().Add(15 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, l1Bin, "-db", shellDB, "-baseline", base.BaselineID)
		raw, runErr := cmd.CombinedOutput()
		cancel()
		if runErr == nil {
			if err := json.Unmarshal(raw, &l1); err != nil {
				t.Fatalf("解码 l1check 输出失败: %v raw=%s", err, raw)
			}
			l1Raw = raw
			if l1.Conclusion == "not_present_now" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("硬杀 shell 后 l1check 未在 15s 观察到原命令进程消失: err=%v raw=%s", runErr, raw)
		}
		time.Sleep(100 * time.Millisecond)
	}
	wantBits := fmt.Sprintf("0x%016x", base.CreationRawBits)
	if l1.Conclusion != "not_present_now" || l1.BaselineCreationFiletimeRaw != wantBits || l1.OpenLastErrorRaw != 87 || !l1.SameAccountWindows {
		t.Fatalf("L1 当前查证结论不符: %+v want_bits=%s raw=%s", l1, wantBits, l1Raw)
	}
	readingsAfter, err := queryShellReadings(shellRO, base.BaselineID)
	if err != nil {
		t.Fatalf("读杀后 shell 读数表: %v", err)
	}
	if len(readingsAfter) != 0 {
		t.Fatalf("shell 被硬杀不得补造 L2 process_readings: %+v", readingsAfter)
	}
	t.Logf("F11 硬杀后 l1check=%s（基线位型=%s，observed=%s，wait=%d）readings=0", l1Raw, l1.BaselineCreationFiletimeRaw, l1.ObservedCreationFiletimeRaw, l1.WaitRaw)

	// 到期/失联只写本地判断并唤醒真实 reasoner；模型给出执行未知/人工核实，不自动重跑命令。
	var jid, jkind, juncert, jaction, jbasis string
	b5Wait(t, "shell 硬杀后 session 写本地判断", 50*time.Second, func() bool {
		return db.QueryRow(`SELECT judgment_id,kind,uncertainty,recommended_action,basis_json FROM local_judgments WHERE work=? AND call_id=? ORDER BY rowid LIMIT 1`, w, callID).
			Scan(&jid, &jkind, &juncert, &jaction, &jbasis) == nil
	})
	if (jkind != "wait_expired" && jkind != "execution_unknown") || !strings.Contains(juncert, "unknown") ||
		!strings.Contains(jaction, "人工") || !strings.Contains(jbasis, "不是工具终态") {
		t.Fatalf("F11 判断字段不符: kind=%q uncertainty=%q action=%q basis=%s", jkind, juncert, jaction, jbasis)
	}
	delivered := s4WaitDeliver(t, portal, 30*time.Second, "F11 执行未知判断经真实 reasoner 交付说明")
	if delivered != finalText {
		t.Fatalf("F11 交付说明不符: %q", delivered)
	}
	s4WaitTriggerState(t, db, w, "judgment", "completed", 20*time.Second)
	s4WaitWorkDone(t, db, w, 15*time.Second)
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)

	// 无合成 timeout/final 回执、无合成工具消息；只有真实 shell 的 accepted/approved，calls 未被压成完成/失败。
	var synthFinal, synthTimeout int
	var phase string
	if err := db.QueryRow(`SELECT COUNT(*) FROM report_receipts WHERE work=? AND call_id=? AND final=1`, w, callID).Scan(&synthFinal); err != nil {
		t.Fatal(err)
	}
	if synthFinal != 0 {
		t.Fatalf("硬杀 shell 后不得合成 final/timeout 回执: %d", synthFinal)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM report_receipts WHERE work=? AND call_id=? AND lower(COALESCE(phase,''))='timeout'`, w, callID).Scan(&synthTimeout); err != nil {
		t.Fatal(err)
	}
	if synthTimeout != 0 {
		t.Fatalf("硬杀 shell 后出现 timeout 合成回执: %d", synthTimeout)
	}
	var execState, resultRef string
	if err := db.QueryRow(`SELECT exec_state,COALESCE(phase,''),COALESCE(result_ref,'') FROM calls WHERE id=?`, callID).Scan(&execState, &phase, &resultRef); err != nil {
		t.Fatal(err)
	}
	if execState == "done" || execState == "failed" || execState == "cancelled" || phase == "timeout" || phase == "failed" || resultRef != "" {
		t.Fatalf("F11 不得合成工具终态: exec=%q phase=%q result_ref=%q", execState, phase, resultRef)
	}
	var toolMsgs []string
	rows, err := db.Query(`SELECT content FROM messages WHERE work_id=? AND kind='tool_result' ORDER BY id`, w)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		toolMsgs = append(toolMsgs, s)
	}
	_ = rows.Close()
	for _, s := range toolMsgs {
		if strings.Contains(s, "超时") || strings.Contains(s, "timeout") || strings.Contains(s, "已按终态标败") {
			t.Fatalf("出现合成 timeout 工具消息: %q", s)
		}
	}
	// L2 缺口在判断与模型交付后仍保持；命令副作用标记恰一行，证明未自动重放。
	readingsFinal, err := queryShellReadings(shellRO, base.BaselineID)
	if err != nil {
		t.Fatal(err)
	}
	if len(readingsFinal) != 0 {
		t.Fatalf("判断/交付后不得补造退出读数: %+v", readingsFinal)
	}
	markerBytes, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.TrimSpace(string(markerBytes)), "started"); n != 1 {
		t.Fatalf("命令应只执行一次（无自动重放），marker 行数=%d raw=%q", n, markerBytes)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE work=?`, w); n != 1 {
		t.Fatalf("F11 不得自动重发/重放命令: calls=%d", n)
	}
	reqs := fakeLLM.Requests()
	foundJudgment := false
	for _, r := range reqs {
		for _, m := range r.Messages {
			if c, _ := m["content"].(string); strings.Contains(c, "【L4 建议｜session 本地判断】") && strings.Contains(c, jid) {
				foundJudgment = true
			}
		}
	}
	if !foundJudgment {
		t.Fatalf("真实 reasoner 未把该 judgment 作为 L4 建议交给模型: requests=%d", len(reqs))
	}
	t.Logf("F11 通过：真实 shell 被硬杀、命令由 Job 终止、l1check=not_present_now、process_readings=0（L2 缺口）；session 写 %s 判断并经真实 reasoner 交付人工核实说明；无合成 timeout、无自动重试（tool_msgs=%d marker=1）", jkind, len(toolMsgs))
	_ = execState
	_ = phase
	_ = resultRef
}

func TestB5ReleaseR9StalledManualRetryE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "session", "experience", "reasoner", "shell", "e2e-boss", "e2e-observer")
	h.Bootstrap(t)
	centerURL, obs, rec := b5StrictCenter(t, h, map[string]map[string]string{
		"session": {"reconcile.interval_ms": "250", "call.exec_timeout_ms": "1500", "deliver.retry_ms": "500"},
	})
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "session.db")
	sessURL, _ := b5StartSession(t, h, centerURL, dbFile)
	_, _ = b5StartExperience(t, h, centerURL, filepath.Join(dir, "experience.db"), filepath.Join(dir, "shared.db"))
	h.WaitRosterHas(t, "session", 30*time.Second)
	h.WaitRosterHas(t, "experience", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "reconcile.interval_ms", 30*time.Second)
	s4WaitSettingApplied(t, rec, "session", "call.exec_timeout_ms", 30*time.Second)
	db := openLedgerDB(t, dbFile)

	const w = "w-b5-r9-stalled"
	const conv = "conv-" + w
	reasonerSeedConn := b5Dial(t, h, "reasoner", sessURL)
	var wo protocol.WorkOpenResult
	b5CallOK(t, reasonerSeedConn, w, "reasoner", "session", "work_open", protocol.WorkOpenPayload{
		Work: w, ConversationID: conv, TaskName: "R9 stalled 人工 retry 验收", Boss: "e2e-boss",
	}, &wo, nil)
	var ca protocol.CallOpenResult
	b5CallOK(t, reasonerSeedConn, w, "reasoner", "session", "call_open", protocol.CallOpenPayload{
		Work: w, Service: "shell", Action: "run", Mode: "once", Pausable: true, Wake: "batch", ExecDeadlineMS: 1500,
	}, &ca, nil)
	shellSeed := h.keySeed(t, "shell")
	shellConn := b5Dial(t, h, "shell", sessURL)
	acc := b5SignResult(t, shellSeed, w, ca.CallID, "shell", protocol.AsyncResultPayload{
		ItemID: "item-r9-stalled", Phase: "accepted", Text: "R9 在途永不回报调用已受理", ReportID: "r-r9-stalled-accepted", ReportSeq: 1,
	})
	if _, err := b5SendResult(t, shellConn, w, ca.CallID, "shell", acc, nil); err != nil {
		t.Fatalf("发送 R9 accepted 失败: %v", err)
	}
	var jid, jkind string
	b5Wait(t, "R9 样本 wait_expired judgment 落库", 50*time.Second, func() bool {
		return db.QueryRow(`SELECT judgment_id,kind FROM local_judgments WHERE work=? AND call_id=?`, w, ca.CallID).Scan(&jid, &jkind) == nil
	})
	if jkind != "wait_expired" {
		t.Fatalf("R9 样本判断类别不符: %s", jkind)
	}
	portal := s4StartPortal(t, h)
	const manualText = "人工 retry 后继续处理并完成：执行结果仍请人工核实，未自动重放工具。"
	llm := b5StartFakeLLM(t, func(msgs []map[string]any, n int) map[string]any {
		msg := b5StatusCall("done")
		msg["content"] = manualText
		return msg
	})
	llm.SetFail(true)
	reasonerURL, _ := b5StartReasoner(t, h, centerURL, llm.URL(), "")
	waitRosterAddr(t, obs, "reasoner", reasonerURL, 60*time.Second)
	waitRosterHas(t, obs, "e2e-boss", 30*time.Second)

	// 判断步模型失败 → 触发 completed、work stalled；之后无自动 resume。
	s4WaitWorkStatus(t, db, w, "stalled", 45*time.Second)
	s4WaitTriggerState(t, db, w, "judgment", "completed", 20*time.Second)
	notice := s4WaitDeliver(t, portal, 15*time.Second, "stalled 后既有模型失败说明")
	if !strings.Contains(notice, "本轮推理失败") || !strings.Contains(notice, "任务还开着") {
		t.Fatalf("stalled 模型失败说明不符: %q", notice)
	}
	callsAtStall := llm.Calls()
	if callsAtStall != 1 {
		t.Fatalf("stalled 判定前应只调用一次模型（失败），实际 %d", callsAtStall)
	}
	time.Sleep(2500 * time.Millisecond)
	if got := llm.Calls(); got != callsAtStall {
		t.Fatalf("stalled 后不得自动 resume 模型: %d -> %d", callsAtStall, got)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM local_judgments WHERE work=?`, w); n != 1 {
		t.Fatalf("stalled 后自动对账不得追加判断: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM deliveries WHERE work=?`, w); n != 0 {
		t.Fatalf("stalled 期间不得产生最终交付: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND final=1`, w); n != 0 {
		t.Fatalf("stalled 期间不得合成工具终态: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE work=? AND exec_state NOT IN ('done','failed','cancelled')`, w); n != 1 {
		t.Fatalf("stalled 判断不得改写在途计数: %d", n)
	}
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)

	// 人工 retry：入口/agent 调 session.wake(kind=retry,item=已落库消息)，真实 reasoner 恢复一步并完成。
	var msgID int64
	if err := db.QueryRow(`SELECT id FROM messages WHERE work_id=? ORDER BY id LIMIT 1`, w).Scan(&msgID); err != nil {
		t.Fatalf("取 R9 work 已有消息 id: %v", err)
	}
	llm.SetFail(false)
	retryConn := b5Dial(t, h, "reasoner", sessURL)
	var wr protocol.WakeResult
	b5CallOK(t, retryConn, w, "reasoner", "session", "wake", protocol.WakePayload{
		Work: w, Trigger: protocol.Trigger{Kind: "retry", Item: fmt.Sprintf("%d", msgID)},
	}, &wr, nil)
	if !wr.Pending {
		t.Fatalf("人工 retry wake 应登记 pending=true: %+v", wr)
	}
	s4WaitTriggerState(t, db, w, "retry", "completed", 30*time.Second)
	s4WaitWorkDone(t, db, w, 15*time.Second)
	gotManual := s4WaitDeliver(t, portal, 30*time.Second, "人工 retry 后真实 reasoner 继续并交付")
	if gotManual != manualText {
		t.Fatalf("人工 retry 交付文本不符: %q", gotManual)
	}
	s4AssertNoMoreDeliver(t, portal, 1500*time.Millisecond)
	if got := llm.Calls(); got != 2 {
		t.Fatalf("人工 retry 应恰触发第二次模型调用，实际 %d", got)
	}
	if got := b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE work=?`, w); got != 1 {
		t.Fatalf("人工 retry 不得自动重放原工具调用: calls=%d", got)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM calls WHERE work=? AND exec_state NOT IN ('done','failed','cancelled')`, w); n != 1 {
		t.Fatalf("人工 retry 也不得清 unknown/在途计数: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM local_judgments WHERE work=?`, w); n != 1 {
		t.Fatalf("retry 不投影、不新增旧判断: %d", n)
	}
	if n := b5QueryInt(t, db, `SELECT COUNT(*) FROM deliveries WHERE work=? AND state='sent'`, w); n != 1 {
		t.Fatalf("人工 retry 后应恰一份最终交付: %d", n)
	}
	s4WaitTriggerState(t, db, w, "judgment", "completed", 5*time.Second)
	t.Logf("R9 stalled 边界通过：判断步模型失败后 work=stalled、无自动 resume/追加判断/交付；人工 wake(retry,msg=%d) 后真实 reasoner 继续并交付一次，原在途调用与未知计数保持", msgID)
}

type b5BatchTarget struct {
	srv         *spv2.Server
	mu          sync.Mutex
	called      chan string
	gates       map[string]chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func (tg *b5BatchTarget) ReleaseGate(id string) {
	tg.mu.Lock()
	ch := tg.gates[id]
	tg.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func b5StartBatchTarget(t *testing.T, h *authHarness, gateIDs ...string) *b5BatchTarget {
	t.Helper()
	tg := &b5BatchTarget{called: make(chan string, 16), gates: map[string]chan struct{}{}, release: make(chan struct{})}
	for _, id := range gateIDs {
		tg.gates[id] = make(chan struct{})
	}
	t.Cleanup(func() { tg.releaseOnce.Do(func() { close(tg.release) }) })
	m := spv2.Method{Name: "work", Shape: spv2.ShapeCall, Tool: true, Batchable: true,
		Input: map[string]any{"type": "object", "properties": map[string]any{
			"id":    map[string]any{"type": "string"},
			"block": map[string]any{"type": "boolean"},
			"gate":  map[string]any{"type": "string"},
		}}}
	tg.srv = newStubServer(t, "e2e-work", "B5 真实进程批处理目标桩", m)
	tg.srv.Handle("work", func(ctx context.Context, call *spv2.Call) error {
		var in struct {
			ID    string `msgpack:"id"`
			Block bool   `msgpack:"block"`
			Gate  string `msgpack:"gate"`
		}
		if err := protocol.DecodeRaw(call.Frame.Body, &in); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		select {
		case tg.called <- in.ID:
		default:
		}
		if in.Gate != "" {
			tg.mu.Lock()
			gate := tg.gates[in.Gate]
			tg.mu.Unlock()
			if gate == nil {
				return call.ReplyError(spv2.CodeInvalidArgument, "unknown gate "+in.Gate, false, nil)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-gate:
			}
		}
		if in.Block {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tg.release:
			}
		}
		return call.Reply(map[string]any{"ok": true, "id": in.ID})
	})
	hs := serveStub(t, tg.srv)
	h.RegisterStub(t, tg.srv, wsURL(hs))
	return tg
}

func b5SeedWorkCap(t *testing.T, h *authHarness, sessURL, capToken, work, agent, conv, entry, service, action, wake string) (callID, taskID string) {
	t.Helper()
	conn := b5Dial(t, h, agent, sessURL)
	var opened protocol.WorkOpenResult
	b5CallOK(t, conn, work, agent, "session", "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: conv, TaskName: "批B S14 验收 " + work, Boss: entry,
	}, &opened, func(f *spv2.Frame) { f.Cap = capToken })
	var co protocol.CallOpenResult
	b5CallOK(t, conn, work, agent, "session", "call_open", protocol.CallOpenPayload{
		Work: work, Service: service, Action: action, Mode: "once", Pausable: true, Wake: wake,
	}, &co, func(f *spv2.Frame) { f.Cap = capToken })
	if opened.TaskID == "" || co.CallID == "" {
		t.Fatalf("seed work/call 失败: work=%+v call=%+v", opened, co)
	}
	return co.CallID, opened.TaskID
}

func b5StartBatchProc(t *testing.T, bin string, h *authHarness, centerURL, dbFile string, resumeOnStart bool) (string, *b5Proc) {
	t.Helper()
	port := freePort(t)
	url := spv2URL(port)
	p := b5StartProc(t, bin, append(h.Args("batch"),
		"-name", "batch", "-addr", fmt.Sprintf("127.0.0.1:%d", port), "-center", centerURL,
		"-db", dbFile, fmt.Sprintf("-resume-on-start=%v", resumeOnStart))...)
	waitWSReady(t, url, 60*time.Second)
	return url, p
}

type b5BatchWakePolicy struct {
	Mode string `msgpack:"mode,omitempty"`
}

type b5BatchItem struct {
	Input msgpack.RawMessage `msgpack:"input"`
	Key   bool               `msgpack:"key,omitempty"`
	Tag   string             `msgpack:"tag,omitempty"`
}

type b5BatchRunPayload struct {
	Service     string            `msgpack:"service"`
	Action      string            `msgpack:"action"`
	Items       []b5BatchItem     `msgpack:"items"`
	Concurrency int               `msgpack:"concurrency,omitempty"`
	Wake        b5BatchWakePolicy `msgpack:"wake,omitempty"`
}

type b5BatchRunResult struct {
	ItemID string `msgpack:"item_id"`
	Phase  string `msgpack:"phase"`
}

type b5BatchControlPayload struct {
	Op     string `msgpack:"op"`
	Scope  string `msgpack:"scope,omitempty"`
	ItemID string `msgpack:"item_id,omitempty"`
}

type b5BatchControlResult struct {
	Op       string `msgpack:"op"`
	Scope    string `msgpack:"scope"`
	Affected int    `msgpack:"affected"`
}

const (
	b5BatchWakeKey       = "key"
	b5BatchPhaseAccepted = "accepted"
	b5BatchPhaseProgress = "progress"
	b5BatchPhaseFailed   = "failed"
)

func b5BatchRun(t *testing.T, h *authHarness, batchURL, capToken, work, callID string, items []b5BatchItem) string {
	t.Helper()
	return b5BatchRunWake(t, h, batchURL, capToken, work, callID, items, false)
}

func b5BatchRunWake(t *testing.T, h *authHarness, batchURL, capToken, work, callID string, items []b5BatchItem, wakeKey bool) string {
	t.Helper()
	conn := b5Dial(t, h, "reasoner", batchURL)
	p := b5BatchRunPayload{Service: "e2e-work", Action: "work", Items: items, Concurrency: 1}
	if wakeKey {
		p.Wake = b5BatchWakePolicy{Mode: b5BatchWakeKey}
	}
	raw, err := b5CallRaw(t, conn, work, "reasoner", "batch", "run", p, func(f *spv2.Frame) {
		f.CallID = callID
		f.IdempotencyKey = callID
		f.ReportTo = &spv2.Ref{Kind: "service", ID: "session"}
		f.Cap = capToken
	})
	if err != nil {
		t.Fatalf("batch.run 未被受理（work=%s call=%s）: %v", work, callID, err)
	}
	var res b5BatchRunResult
	if err := protocol.DecodeRaw(raw, &res); err != nil || res.ItemID == "" || res.Phase != b5BatchPhaseAccepted {
		t.Fatalf("batch.run 回执不符: raw=%s err=%v", raw, err)
	}
	return res.ItemID
}

func b5BatchControl(t *testing.T, h *authHarness, batchURL, capToken, work, op, jobID string) b5BatchControlResult {
	t.Helper()
	conn := b5Dial(t, h, "reasoner", batchURL)
	var res b5BatchControlResult
	b5CallOK(t, conn, work, "reasoner", "batch", "control", b5BatchControlPayload{Op: op, Scope: "one", ItemID: jobID},
		&res, func(f *spv2.Frame) { f.Cap = capToken })
	return res
}

func b5WaitTargetCalled(t *testing.T, tg *b5BatchTarget, id string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case got := <-tg.called:
			if got == id {
				return
			}
		case <-deadline:
			t.Fatalf("等待目标 e2e-work 收到阻塞项 %q 超时", id)
		}
	}
}

var _ = base64.RawURLEncoding
var _ = ed25519.SeedSize
