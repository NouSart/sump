package session

// T9 可信度分层见红样本（规格 §7.2）的永久表驱动量具：只断言新口径的可观察结果，不实现生产判定。
//
// 硬拒的可观察约定：错误回执是 *spv2.Error；外层 code 按各样本表（未规定时 wantCode 留空），
// Details["reason"] 是规格固定原因串。业务零写入 = 调用前后会话库里所有非 sqlite_ 表逐行相等。
//
// 样本 5 的守卫探针按规格在 service 包内（src/service/t9_guard_bare_call_test.go）；
// 本表第 5 行覆盖它的会话侧可观察面（裸造/零值/无章过不了准入）。样本 1a 的旧本地合成路径在
// B4 删除 recordCallTimeout 后改为不带章的准入直调（断言与原因码不变）。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
	"github.com/gorilla/websocket"
)

const (
	t9ReasonInboundStampMissing      = "inbound_stamp_missing"
	t9ReasonSignatureMissing         = "signature_missing"
	t9ReasonSignatureMalformed       = "signature_malformed"
	t9ReasonSignatureInvalid         = "signature_invalid"
	t9ReasonReportSourceUnauthorized = "report_source_unauthorized"
	t9ReasonKeyUnavailable           = "key_unavailable"
	t9ReasonKeyChangedUnverifiable   = "key_changed_unverifiable"
	t9ReasonUnsupportedContentType   = "unsupported_content_type"

	t9ProvenanceSignedVerified = "signed_verified"
	t9ProvenanceUnsignedSelf   = "unsigned_self_report"
	t9ProvenanceLegacy         = "legacy"
	t9SourceKindOwnerTool      = "owner_tool"
	t9SourceKindWorkAgent      = "work_agent"
	t9UnknownClass             = "unknown"
	t9TriggerKindJudgment      = "judgment"
	t9MetricInboundRejected    = "sump_report_inbound_rejected_total"
	t9MetricInboundUnknown     = "sump_report_inbound_unknown_total"
	t9MetricUnknownSuppressed  = "sump_report_inbound_unknown_suppressed_total"
	t9MetricInboundAccepted    = "sump_report_inbound_accepted_total"
)

const (
	t9ModeStrict = "strict"
	t9ModeOff    = "off"
)

type t9Env struct {
	st   *store.Store
	srv  *Server
	mode string
}

type t9Fixture struct {
	work string
	conv string
	task string
	call string
}

func t9StartEnv(t *testing.T, mode string) *t9Env {
	t.Helper()
	sc := startStubCenter(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(Config{
		Name: "session", Listen: "127.0.0.1:0", Center: sc.URL(), Store: st, DBPath: "t9-session.db",
		HeartbeatInterval: 200 * time.Millisecond,
		AuthMode:          mode, KeyFile: "-", EnrollFile: testEnrollFile(t),
	}, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("启动 T9 会话服务（%s）: %v", mode, err)
	}
	t.Cleanup(srv.Shutdown)
	return &t9Env{st: st, srv: srv, mode: mode}
}

func t9Seed(t *testing.T, env *t9Env, work, agent, entry string) t9Fixture {
	t.Helper()
	ctx := context.Background()
	conv := "conv-" + work
	if err := env.st.EnsureConversation(conv, "T9 会话", ""); err != nil {
		t.Fatalf("登记 T9 会话: %v", err)
	}
	task, err := env.st.EnsureTask(conv, "T9 任务")
	if err != nil {
		t.Fatalf("登记 T9 任务: %v", err)
	}
	if _, err := env.st.EnsureWork(ctx, spv2.Work{
		ID: work, Root: work, Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("owner"), Agent: spv2.AgentRef(agent),
		Entry: spv2.ServiceRef(entry), Status: spv2.WorkRunning,
	}); err != nil {
		t.Fatalf("登记 T9 work %s: %v", work, err)
	}
	if err := env.st.LinkWorkTask(ctx, work, task.ID); err != nil {
		t.Fatalf("关联 T9 work 与任务: %v", err)
	}
	call := seedV2Call(t, env.st, work, "shell")
	return t9Fixture{work: work, conv: conv, task: task.ID, call: call}
}

func t9Fresh(t *testing.T, mode, work, agent, entry string) (*t9Env, t9Fixture) {
	t.Helper()
	env := t9StartEnv(t, mode)
	return env, t9Seed(t, env, work, agent, entry)
}

func (e *t9Env) conn(t *testing.T, name string) *spv2.Client {
	t.Helper()
	if e.mode == t9ModeStrict {
		return dialAs(t, context.Background(), e.srv.WsURL(), "session", name)
	}
	c, err := spv2.Dial(context.Background(), e.srv.WsURL())
	if err != nil {
		t.Fatalf("拨号 T9 会话服务: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

type t9Snapshot struct {
	tables map[string][]string
}

func t9TakeSnapshot(t *testing.T, st *store.Store) t9Snapshot {
	t.Helper()
	snap := t9Snapshot{tables: map[string][]string{}}
	rows, err := st.DB().Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatalf("列出会话库表: %v", err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatalf("读取表名: %v", err)
		}
		names = append(names, name)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历表名: %v", err)
	}
	for _, name := range names {
		r, err := st.DB().Query(`SELECT * FROM "` + strings.ReplaceAll(name, `"`, `""`) + `"`)
		if err != nil {
			t.Fatalf("读取表 %s: %v", name, err)
		}
		cols, err := r.Columns()
		if err != nil {
			_ = r.Close()
			t.Fatalf("读取表 %s 列: %v", name, err)
		}
		var lines []string
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				_ = r.Close()
				t.Fatalf("读取表 %s 行: %v", name, err)
			}
			parts := make([]string, len(cols))
			for i, col := range cols {
				parts[i] = col + "=" + t9ValueString(vals[i])
			}
			lines = append(lines, strings.Join(parts, " | "))
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			t.Fatalf("遍历表 %s: %v", name, err)
		}
		_ = r.Close()
		sort.Strings(lines)
		snap.tables[name] = lines
	}
	return snap
}

func t9ValueString(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return "0x" + hex.EncodeToString(x)
	case string:
		return fmt.Sprintf("%q", x)
	default:
		return fmt.Sprint(x)
	}
}

func (s t9Snapshot) diff(after t9Snapshot) []string {
	seen := map[string]bool{}
	var names []string
	for name := range s.tables {
		seen[name] = true
		names = append(names, name)
	}
	for name := range after.tables {
		if !seen[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var out []string
	for _, name := range names {
		before := s.tables[name]
		now := after.tables[name]
		if reflect.DeepEqual(before, now) {
			continue
		}
		beforeSet := map[string]int{}
		for _, l := range before {
			beforeSet[l]++
		}
		nowSet := map[string]int{}
		for _, l := range now {
			nowSet[l]++
		}
		var added, removed []string
		for l, n := range nowSet {
			if beforeSet[l] < n {
				added = append(added, l)
			}
		}
		for l, n := range beforeSet {
			if nowSet[l] < n {
				removed = append(removed, l)
			}
		}
		sort.Strings(added)
		sort.Strings(removed)
		if len(added) > 0 || len(removed) > 0 {
			out = append(out, fmt.Sprintf("表 %s: 新增 %d 行 %v；减少 %d 行 %v", name, len(added), t9TruncateRows(added), len(removed), t9TruncateRows(removed)))
		} else {
			out = append(out, fmt.Sprintf("表 %s: 行内容变化", name))
		}
	}
	return out
}

func t9TruncateRows(rows []string) []string {
	const maxRows, maxLen = 3, 240
	var out []string
	for i, r := range rows {
		if i >= maxRows {
			out = append(out, fmt.Sprintf("…（共 %d 行）", len(rows)))
			break
		}
		if len(r) > maxLen {
			r = r[:maxLen] + "…"
		}
		out = append(out, r)
	}
	return out
}

func t9RequireNoBusinessWrite(t *testing.T, before, after t9Snapshot) {
	t.Helper()
	if d := before.diff(after); len(d) > 0 {
		t.Errorf("业务零写入被破坏：%s", strings.Join(d, "；"))
	}
}

// 重放正对照只允许活动时间戳（tasks.updated_at）被 TouchTask 刷新；业务行与回执不得新增或改写。
func (s t9Snapshot) withoutColumn(table, column string) t9Snapshot {
	out := t9Snapshot{tables: map[string][]string{}}
	for name, lines := range s.tables {
		if name != table {
			out.tables[name] = append([]string(nil), lines...)
			continue
		}
		cp := make([]string, 0, len(lines))
		for _, line := range lines {
			var kept []string
			for _, part := range strings.Split(line, " | ") {
				if strings.HasPrefix(part, column+"=") {
					continue
				}
				kept = append(kept, part)
			}
			cp = append(cp, strings.Join(kept, " | "))
		}
		out.tables[name] = cp
	}
	return out
}

func t9Encode(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := protocol.EncodePayload(v)
	if err != nil {
		t.Fatalf("编码 T9 载荷: %v", err)
	}
	return raw
}

func t9NewFrame(t *testing.T, work, callID, method string, from spv2.Ref, body []byte, edit func(*spv2.Frame)) spv2.Frame {
	t.Helper()
	f := spv2.Frame{
		V: spv2.ProtocolVersion, ID: spv2.NewID(), Type: spv2.TypeCall, Work: work,
		From: from, To: spv2.ServiceRef("session"), Method: method,
		CallID: callID, ContentType: spv2.ContentTypeMsgPack, Body: body,
	}
	if edit != nil {
		edit(&f)
	}
	f.Normalize()
	if err := f.Validate(); err != nil {
		t.Fatalf("T9 夹具帧自身不合法: %v", err)
	}
	return f
}

func t9Send(t *testing.T, conn *spv2.Client, f spv2.Frame) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := conn.Call(ctx, f)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func t9ExpectHardReject(t *testing.T, err error, wantCode, wantReason string) bool {
	t.Helper()
	if err == nil {
		t.Errorf("期望硬拒（code=%q reason=%q），实际调用成功（未被拒绝）", wantCode, wantReason)
		return false
	}
	var se *spv2.Error
	if !errors.As(err, &se) {
		t.Errorf("期望 SPv2 错误回执（code=%q reason=%q），实际得到 %T: %v", wantCode, wantReason, err, err)
		return false
	}
	reason := ""
	if se.Details != nil {
		if v, ok := se.Details["reason"].(string); ok {
			reason = v
		}
	}
	ok := true
	if wantCode != "" && se.Code != wantCode {
		t.Errorf("硬拒外层错误码不符：期望 code=%q，实际 code=%q reason=%q message=%q", wantCode, se.Code, reason, se.Message)
		ok = false
	}
	if wantReason != "" && reason != wantReason {
		t.Errorf("硬拒原因码不符：期望 reason=%q，实际 code=%q reason=%q message=%q details=%v", wantReason, se.Code, reason, se.Message, se.Details)
		ok = false
	}
	return ok
}

func t9ReportResultFrame(t *testing.T, work, callID string, from spv2.Ref, p protocol.AsyncResultPayload) spv2.Frame {
	t.Helper()
	return t9NewFrame(t, work, callID, "report_result", from, t9Encode(t, p), nil)
}

func t9StoreReportFrame(t *testing.T, work, callID string, from spv2.Ref, p protocol.StorePayload) spv2.Frame {
	t.Helper()
	return t9NewFrame(t, work, callID, "store", from, t9Encode(t, p), nil)
}

func t9SignResultAs(t *testing.T, signer, work, callID, source, role string, p protocol.AsyncResultPayload) protocol.AsyncResultPayload {
	t.Helper()
	raw := reportsig.RawFields{
		Work: work, CallID: callID, SourceService: source, ReportID: p.ReportID,
		ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID, RawPhase: p.Phase,
		Final: p.Final, Text: p.Text, Data: append([]byte(nil), p.Data...),
	}
	env, err := reportsig.Sign(raw, role, testSeed(signer))
	if err != nil {
		t.Fatalf("签 T9 report_result（signer=%s role=%s）: %v", signer, role, err)
	}
	p.SigAlg, p.SignerKeyFP, p.Sig = env.SigAlg, env.SignerKeyFP, append([]byte(nil), env.Sig...)
	return p
}

func t9SignResult(t *testing.T, work, callID, source, role string, p protocol.AsyncResultPayload) protocol.AsyncResultPayload {
	t.Helper()
	return t9SignResultAs(t, source, work, callID, source, role, p)
}

func t9SignStoreAs(t *testing.T, signer string, p protocol.StorePayload, source, role string) protocol.StorePayload {
	t.Helper()
	if p.Report == nil {
		t.Fatal("T9 store 签名夹具要求 Report != nil")
	}
	r := p.Report
	raw := reportsig.RawFields{
		Work: p.Work, CallID: r.CallID, SourceService: r.SourceService, ReportID: r.ReportID,
		ReportSeq: r.ReportSeq, RemoteItemID: r.RemoteItemID, RawPhase: r.Phase,
		Final: r.Final, Text: p.Content, Data: append([]byte(nil), r.Data...),
	}
	if raw.SourceService != source {
		t.Fatalf("T9 store 签名夹具的 source 不一致: Report.SourceService=%q source=%q", raw.SourceService, source)
	}
	env, err := reportsig.Sign(raw, role, testSeed(signer))
	if err != nil {
		t.Fatalf("签 T9 store+Report（signer=%s role=%s）: %v", signer, role, err)
	}
	p.ReportSig = &protocol.ReportSignature{
		SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: append([]byte(nil), env.Sig...),
	}
	return p
}

func t9SignStore(t *testing.T, p protocol.StorePayload, source, role string) protocol.StorePayload {
	t.Helper()
	return t9SignStoreAs(t, source, p, source, role)
}

func t9Fingerprint(name string) string {
	pub := ed25519.NewKeyFromSeed(testSeed(name)).Public().(ed25519.PublicKey)
	fp, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		panic(err)
	}
	return fp
}

func t9AllowUnknownAudit(before *t9Snapshot, after t9Snapshot) {
	for _, table := range []string{"report_admission_unknown", "report_admission_unknown_buckets"} {
		before.tables[table] = after.tables[table]
	}
}

func t9DecodeResultReceipt(t *testing.T, raw []byte) reportResultReceipt {
	t.Helper()
	var out reportResultReceipt
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatalf("解码 report_result 回执: %v", err)
	}
	return out
}

func t9DecodeStoreResult(t *testing.T, raw []byte) protocol.StoreResult {
	t.Helper()
	var out protocol.StoreResult
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatalf("解码 store 回执: %v", err)
	}
	return out
}

func t9RawWSConnect(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("裸 WebSocket 拨号 %s: %v", url, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func t9RawWSWrite(t *testing.T, conn *websocket.Conn, f spv2.Frame) {
	t.Helper()
	data, err := spv2.Marshal(f)
	if err != nil {
		t.Fatalf("编码裸 WebSocket 帧: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		t.Fatalf("写裸 WebSocket 帧: %v", err)
	}
}

func t9RawWSRead(t *testing.T, conn *websocket.Conn) spv2.Frame {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("读裸 WebSocket 帧: %v", err)
	}
	f, err := spv2.Unmarshal(data)
	if err != nil {
		t.Fatalf("解码裸 WebSocket 回执帧: %v", err)
	}
	return f
}

func t9OneRowCount(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("计数查询失败 %q: %v", query, err)
	}
	return n
}

func t9ColumnExists(t *testing.T, st *store.Store, table, column string) bool {
	t.Helper()
	rows, err := st.DB().Query(`PRAGMA table_info("` + strings.ReplaceAll(table, `"`, `""`) + `")`)
	if err != nil {
		t.Fatalf("读取表 %s 列信息: %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("读取表 %s 列信息: %v", table, err)
		}
		if name == column {
			return true
		}
	}
	return false
}

type t9Entry struct {
	id   int
	name string
	gate string
	run  func(t *testing.T)
}

var t9Table = []t9Entry{
	{1, "no_inbound_stamp_local_path", "入站章：本地/直调无章不得入账", t9Sample01NoStamp},
	{2, "bad_signature_byte_flip", "指纹相符仍须完整 Verify", t9Sample02BadSignature},
	{3, "signed_field_tamper_matrix", "签名摘要覆盖全部原始字段", t9Sample03FieldTamperMatrix},
	{4, "store_report_cross_service_impersonation", "来源绑定：reasoner 借 store 代 shell 补报", t9Sample04StoreImpersonation},
	{5, "bare_forged_call_guard", "入站章：裸造 Call 不铸章；零值/无章过不了准入", t9Sample05SessionSide},
	{6, "strict_registered_service_missing_signature", "缺签硬拒（两条补报路径）", t9Sample06MissingSignature},
	{7, "non_msgpack_content_type", "入口 content_type 门控先于业务解码/验签", t9Sample07ContentType},
	{8, "same_client_item_id_same_hash_original_value_differs", "Report 第一层不得同 hash 早退；原始值全量身份比较", t9Sample08OriginalValueDedup},
	{9, "store_report_outer_field_matrix", "Report!=nil 外层 14 字段账本派生或锁死", t9Sample09OuterFieldMatrix},
}

func TestT9CredibilitySamples(t *testing.T) {
	for _, sample := range t9Table {
		sample := sample
		t.Run(fmt.Sprintf("T9-%02d-%s", sample.id, sample.name), func(t *testing.T) {
			if sample.run == nil {
				t.Fatalf("T9 样本 %d 未提供构造", sample.id)
			}
			sample.run(t)
		})
	}
}

// 样本 3 的逐字段矩阵（§7.2）：按此表逐项构造「只改一项不重签」，并另验纯摘要逐字段覆盖。
var t9DigestFieldMatrix = []string{
	"work", "call_id", "source_kind", "source_service", "report_id", "report_seq",
	"remote_item_id", "raw_phase", "final", "body_sha256_tail_beyond_8000", "data", "data_wire_sha256", "signer_key_fp",
}

func TestT9DigestFieldMatrixCoverage(t *testing.T) {
	required := []string{"work", "call_id", "source_kind", "source_service", "report_id", "report_seq", "remote_item_id", "raw_phase", "final", "body_sha256_tail_beyond_8000", "data", "signer_key_fp"}
	have := map[string]bool{}
	for _, f := range t9DigestFieldMatrix {
		have[f] = true
	}
	for _, f := range required {
		if !have[f] {
			t.Errorf("样本 3 摘要字段矩阵缺 %q", f)
		}
	}
}

func TestT9SampleTableCoverage(t *testing.T) {
	if len(t9Table) != 9 {
		t.Fatalf("T9 表必须恰好九类，实际 %d", len(t9Table))
	}
	for i, sample := range t9Table {
		if sample.id != i+1 {
			t.Fatalf("T9 表第 %d 行 id=%d，期望 %d", i+1, sample.id, i+1)
		}
		if strings.TrimSpace(sample.name) == "" || strings.TrimSpace(sample.gate) == "" {
			t.Fatalf("T9 样本 %d 缺名称或防线说明", sample.id)
		}
		if sample.run == nil {
			t.Fatalf("T9 样本 %d 缺构造", sample.id)
		}
	}
}

func t9Sample01NoStamp(t *testing.T) {
	t.Run("1a_local_reconcile_timeout_path", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-01a", "reasoner", "frontend")
		before := t9TakeSnapshot(t, env.st)
		err := t9Sample01LocalSynthesis(t, env, fx)
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, "", t9ReasonInboundStampMissing)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("1b_direct_admission_bypass_guard", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-01b", "shell", "frontend")
		p := protocol.AsyncResultPayload{
			ItemID: "item-1", Phase: "timeout", Text: "session 对账：伪造的 timeout 终态", Final: true,
			ReportID: "reconcile-timeout:" + fx.call, ReportSeq: 1,
		}
		bare := &spv2.Call{Frame: t9NewFrame(t, fx.work, fx.call, "report_result", spv2.ServiceRef("shell"), t9Encode(t, p), nil)}
		before := t9TakeSnapshot(t, env.st)
		_, err := env.srv.reportResult(context.Background(), bare)
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, "", t9ReasonInboundStampMissing)
		t9RequireNoBusinessWrite(t, before, after)
	})
}

// 去合成后旧本地超时合成路径已删除；本样本直接不带章调用新准入入口：候选仍自称
// 他方 SourceService=shell、timeout 终态，断言 inbound_stamp_missing + 全表零写入。
func t9Sample01LocalSynthesis(t *testing.T, env *t9Env, fx t9Fixture) error {
	t.Helper()
	ctx := context.Background()
	text := "session 对账：调用 " + fx.call + " 超时，已按终态标败；结果不会再送达。"
	reportID := "reconcile-timeout:" + fx.call
	p := protocol.AsyncResultPayload{
		ItemID: "item-1", Phase: "timeout", Text: text, Final: true,
		ReportID: reportID, ReportSeq: 1,
	}
	bare := &spv2.Call{Frame: t9NewFrame(t, fx.work, fx.call, "report_result", spv2.ServiceRef("shell"), t9Encode(t, p), nil)}
	cand := reportCandidate{
		Work: fx.work, CallID: fx.call, SourceService: "shell", SourceKind: reportsig.RoleOwnerTool,
		ReportID: reportID, ReportSeq: 1, RemoteItemID: "item-1", RawPhase: "timeout", Final: true,
		RawText: text, BodySHA256: reportsig.TextSHA256(text), DataWireSHA256: reportsig.DataWireSHA256(nil),
	}
	_, err := env.srv.admitReport(ctx, bare, reportAdmissionRequest{
		Method: store.InboundMethodReportResult, Candidate: cand, Envelope: reportsig.Envelope{},
	})
	if err != nil {
		return err
	}
	return errors.New("无章直调新准入入口意外成功")
}

func t9Sample02BadSignature(t *testing.T) {
	base := protocol.AsyncResultPayload{
		ItemID: "item-1", Phase: "done", Text: "T9-02 合法正文", Final: true, ReportID: "r-t9-02", ReportSeq: 1,
	}
	t.Run("report_result/bit_flip", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-02-rr-bad", "shell", "frontend")
		conn := env.conn(t, "shell")
		signed := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, base)
		bad := signed
		bad.Sig = append([]byte(nil), signed.Sig...)
		bad.Sig[0] ^= 0x01
		if bad.SignerKeyFP != t9Fingerprint("shell") {
			t.Fatalf("夹具前提：翻位后声称指纹仍等于名册，实际 %q", bad.SignerKeyFP)
		}
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), bad))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
		if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != 0 {
			t.Errorf("指纹相符的坏签不得写 unknown 审计，实际 %d 行", n)
		}
	})
	t.Run("store_report/bit_flip", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-02-st-bad", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-02-st", "T9-02 合法 store 正文"), "shell", reportsig.RoleOwnerTool)
		p.ReportSig.Sig = append([]byte(nil), p.ReportSig.Sig...)
		p.ReportSig.Sig[17] ^= 0x80
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("report_result/bad_retry_after_recorded_not_deduped", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-02-rr-retry", "shell", "frontend")
		conn := env.conn(t, "shell")
		signed := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, base)
		firstRaw, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("首次有效签应入账: %v", err)
		}
		if first := t9DecodeResultReceipt(t, firstRaw); first.Status != "recorded" {
			t.Fatalf("首次有效签回执应为 recorded，实际 %+v", first)
		}
		bad := signed
		bad.Sig = append([]byte(nil), signed.Sig...)
		bad.Sig[len(bad.Sig)-1] ^= 0x01
		before := t9TakeSnapshot(t, env.st)
		_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), bad))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
		t9RequireReportRow(t, env, fx.work, base.ReportID, t9ProvenanceSignedVerified)
	})
	t.Run("store_report/bad_retry_after_recorded_not_deduped", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-02-st-retry", "shell", "frontend")
		conn := env.conn(t, "shell")
		signed := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-02-st-retry", "T9-02 重试正文"), "shell", reportsig.RoleOwnerTool)
		if _, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed)); err != nil {
			t.Fatalf("首次有效签 store 应入账: %v", err)
		}
		bad := signed
		badCopy := *signed.ReportSig
		badCopy.Sig = append([]byte(nil), signed.ReportSig.Sig...)
		badCopy.Sig[0] ^= 0x01
		bad.ReportSig = &badCopy
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), bad))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("positive/report_result/valid_signature_recorded", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-02-rr-pos", "shell", "frontend")
		conn := env.conn(t, "shell")
		signed := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, base)
		raw, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("真 strict 有效签正对照应入账: %v", err)
		}
		got := t9DecodeResultReceipt(t, raw)
		if got.Status != "recorded" || got.ItemID == "" {
			t.Fatalf("有效签正对照回执应为 recorded，实际 %+v", got)
		}
		t9RequireReportRow(t, env, fx.work, base.ReportID, t9ProvenanceSignedVerified)
		var alg, fp string
		var sig []byte
		if err := env.st.DB().QueryRow(`SELECT sig_alg, signer_key_fp, sig FROM report_receipts WHERE work = ? AND report_id = ?`, fx.work, base.ReportID).
			Scan(&alg, &fp, &sig); err != nil {
			t.Fatalf("读已签回执列: %v", err)
		}
		if alg != reportsig.AlgEd25519 || fp != signed.SignerKeyFP || !bytes.Equal(sig, signed.Sig) {
			t.Fatalf("已签回执列不符: alg=%q fp=%q sigEqual=%v", alg, fp, bytes.Equal(sig, signed.Sig))
		}
	})
	t.Run("positive/store_report/valid_signature_recorded", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-02-st-pos", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-02-st-pos", "T9-02 正对照 store 正文"), "shell", reportsig.RoleOwnerTool)
		raw, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if err != nil {
			t.Fatalf("真 strict 有效签 store 正对照应入账: %v", err)
		}
		res := t9DecodeStoreResult(t, raw)
		if res.ItemID == "" || res.Deduped {
			t.Fatalf("有效签 store 正对照应新入账，实际 %+v", res)
		}
		t9RequireCanonicalStoreReport(t, env, fx, "r-t9-02-st-pos", p.Content)
		t9RequireReportRow(t, env, fx.work, "r-t9-02-st-pos", t9ProvenanceSignedVerified)
	})
}

func t9Sample03FieldTamperMatrix(t *testing.T) {
	prefix := strings.Repeat("a", reportRecordMaxChars)
	d1 := []byte{0x81, 0xa1, 'n', 0x01}
	d2 := []byte{0x81, 0xa1, 'n', 0xcc, 0x01}
	base := protocol.AsyncResultPayload{
		ItemID: "item-1", Phase: "done", Text: prefix + "TAIL-A", Final: true,
		ReportID: "r-t9-03", ReportSeq: 1, Data: d1,
	}

	t.Run("pure_digest_matrix", func(t *testing.T) {
		fp := t9Fingerprint("shell")
		otherFP := t9Fingerprint("t9-03-other-key")
		raw := reportsig.RawFields{
			Work: "t9-03-pure", CallID: "call-t9-03", SourceService: "shell", ReportID: "r-t9-03-pure",
			ReportSeq: 1, RemoteItemID: "item-1", RawPhase: "done", Final: true,
			Text: prefix + "TAIL-A", Data: append([]byte(nil), d1...),
		}
		baseDigest, err := reportsig.Digest(raw, reportsig.RoleOwnerTool, fp)
		if err != nil {
			t.Fatalf("基准摘要失败: %v", err)
		}
		tag1, err := reportsig.DecodeDataTag(d1)
		if err != nil {
			t.Fatal(err)
		}
		tag2, err := reportsig.DecodeDataTag(d2)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(tag1, tag2) {
			t.Fatalf("夹具前提：d1/d2 的类型保真标签树应相同，实际 %#v vs %#v", tag1, tag2)
		}
		type digestCase struct {
			name   string
			role   string
			keyFP  string
			mutate func(*reportsig.RawFields)
		}
		noop := func(*reportsig.RawFields) {}
		cases := []digestCase{
			{"work", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.Work += "-tampered" }},
			{"call_id", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.CallID += "-tampered" }},
			{"source_kind", reportsig.RoleWorkAgent, fp, noop},
			{"source_service", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.SourceService = "timer" }},
			{"report_id", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.ReportID += "-tampered" }},
			{"report_seq", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.ReportSeq++ }},
			{"remote_item_id", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.RemoteItemID = "item-2" }},
			{"raw_phase", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.RawPhase = " DONE " }},
			{"final", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.Final = false }},
			{"body_sha256_tail_beyond_8000", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.Text = prefix + "TAIL-B" }},
			{"data", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.Data = []byte{0x81, 0xa1, 'n', 0x02} }},
			{"data_wire_sha256", reportsig.RoleOwnerTool, fp, func(r *reportsig.RawFields) { r.Data = append([]byte(nil), d2...) }},
			{"signer_key_fp", reportsig.RoleOwnerTool, otherFP, noop},
		}
		for _, tc := range cases {
			r := raw
			r.Data = append([]byte(nil), raw.Data...)
			tc.mutate(&r)
			got, err := reportsig.Digest(r, tc.role, tc.keyFP)
			if err != nil {
				t.Errorf("摘要字段 %s 的合法改动不应报错: %v", tc.name, err)
				continue
			}
			if got == baseDigest {
				t.Errorf("摘要字段 %s 改变后 digest 未变化，摘要未覆盖该字段", tc.name)
			}
		}
	})

	wireCases := []struct {
		name   string
		mutate func(t *testing.T, env *t9Env, fx t9Fixture, signed *protocol.AsyncResultPayload) (work, callID string)
	}{
		{"phase", func(_ *testing.T, _ *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Phase = "failed"
			return fx.work, fx.call
		}},
		{"final", func(_ *testing.T, _ *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Final = false
			return fx.work, fx.call
		}},
		{"text_tail_beyond_8000", func(_ *testing.T, _ *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Text = prefix + "TAIL-B"
			return fx.work, fx.call
		}},
		{"data_raw_bytes", func(_ *testing.T, _ *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Data = append([]byte(nil), d2...)
			return fx.work, fx.call
		}},
		{"call_id", func(t *testing.T, env *t9Env, fx t9Fixture, _ *protocol.AsyncResultPayload) (string, string) {
			return fx.work, seedV2Call(t, env.st, fx.work, "shell")
		}},
		{"report_id", func(_ *testing.T, _ *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.ReportID = "r-t9-03-tampered"
			return fx.work, fx.call
		}},
		{"report_seq", func(_ *testing.T, _ *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.ReportSeq = 2
			return fx.work, fx.call
		}},
		{"remote_item_id", func(_ *testing.T, _ *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.ItemID = "item-2"
			return fx.work, fx.call
		}},
		{"raw_phase", func(_ *testing.T, _ *t9Env, fx t9Fixture, p *protocol.AsyncResultPayload) (string, string) {
			p.Phase = " DONE "
			return fx.work, fx.call
		}},
	}
	for _, tc := range wireCases {
		tc := tc
		t.Run("report_result/"+tc.name, func(t *testing.T) {
			env, fx := t9Fresh(t, t9ModeStrict, "t9-03-"+strings.ReplaceAll(tc.name, "_", "-"), "shell", "frontend")
			conn := env.conn(t, "shell")
			signed := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, base)
			work, callID := tc.mutate(t, env, fx, &signed)
			before := t9TakeSnapshot(t, env.st)
			_, err := t9Send(t, conn, t9ReportResultFrame(t, work, callID, spv2.ServiceRef("shell"), signed))
			after := t9TakeSnapshot(t, env.st)
			t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
			t9RequireNoBusinessWrite(t, before, after)
		})
	}

	t.Run("report_result/work_only", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-03-work", "shell", "frontend")
		other := t9Seed(t, env, fx.work+"-other", "shell", "frontend")
		conn := env.conn(t, "shell")
		signed := t9SignResult(t, fx.work, other.call, "shell", reportsig.RoleOwnerTool, base)
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, other.work, other.call, spv2.ServiceRef("shell"), signed))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
	})

	t.Run("report_result/signer_key_fp_unknown", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-03-fp", "shell", "frontend")
		conn := env.conn(t, "shell")
		signed := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, base)
		signed.SignerKeyFP = t9Fingerprint("t9-03-other-key")
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		after := t9TakeSnapshot(t, env.st)
		if !t9ExpectHardReject(t, err, spv2.CodeUnavailable, t9ReasonKeyChangedUnverifiable) {
			return
		}
		var se *spv2.Error
		if !errors.As(err, &se) || se.Details == nil || se.Details["class"] != "unknown" {
			t.Fatalf("改 fp 应归为 unknown，实际 %v", err)
		}
		t9AllowUnknownAudit(&before, after)
		t9RequireNoBusinessWrite(t, before, after)
		if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown WHERE reason = ? AND class = 'unknown'`, t9ReasonKeyChangedUnverifiable); n != 1 {
			t.Errorf("改 fp 应只写 1 条 key_changed_unverifiable 隔离审计，实际 %d", n)
		}
	})

	t.Run("store_report/source_service_tamper", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-03-st-source", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-03-st-source", "T9-03 改写来源"), "shell", reportsig.RoleOwnerTool)
		p.Report.SourceService = "timer"
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonReportSourceUnauthorized)
		t9RequireNoBusinessWrite(t, before, after)
	})

	t.Run("role_switch/owner_tool_claim_rejected_on_work_agent", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-03-role-bad", "reasoner", "frontend")
		if _, err := env.st.DB().Exec(`UPDATE calls SET sync = 1 WHERE id = ?`, fx.call); err != nil {
			t.Fatalf("设置同步调用: %v", err)
		}
		conn := env.conn(t, "reasoner")
		signed := t9SignResult(t, fx.work, fx.call, "reasoner", reportsig.RoleOwnerTool, base)
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("reasoner"), signed))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
	})

	t.Run("role_switch/work_agent_positive_control", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-03-role-pos", "reasoner", "frontend")
		if _, err := env.st.DB().Exec(`UPDATE calls SET sync = 1 WHERE id = ?`, fx.call); err != nil {
			t.Fatalf("设置同步调用: %v", err)
		}
		conn := env.conn(t, "reasoner")
		signed := t9SignResult(t, fx.work, fx.call, "reasoner", reportsig.RoleWorkAgent, base)
		raw, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("reasoner"), signed))
		if err != nil {
			t.Fatalf("work_agent 真签正对照应入账: %v", err)
		}
		if got := t9DecodeResultReceipt(t, raw); got.Status != "recorded" || got.ItemID == "" {
			t.Fatalf("work_agent 正对照回执应为 recorded，实际 %+v", got)
		}
		t9RequireReportRow(t, env, fx.work, base.ReportID, t9ProvenanceSignedVerified)
		var kind string
		if err := env.st.DB().QueryRow(`SELECT source_kind FROM report_receipts WHERE work = ? AND report_id = ?`, fx.work, base.ReportID).Scan(&kind); err != nil {
			t.Fatalf("读取 source_kind: %v", err)
		}
		if kind != reportsig.RoleWorkAgent {
			t.Errorf("work_agent 有效签应落 source_kind=%q，实际 %q", reportsig.RoleWorkAgent, kind)
		}
	})

	t.Run("report_result/positive_control", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-03-pos", "shell", "frontend")
		conn := env.conn(t, "shell")
		signed := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, base)
		raw, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("同夹具完整真签正对照应入账: %v", err)
		}
		if got := t9DecodeResultReceipt(t, raw); got.Status != "recorded" || got.ItemID == "" {
			t.Fatalf("同夹具正对照回执应为 recorded，实际 %+v", got)
		}
		t9RequireReportRow(t, env, fx.work, base.ReportID, t9ProvenanceSignedVerified)
		var rawPhase, remoteItem, rawHash, sourceKind string
		if err := env.st.DB().QueryRow(`SELECT source_kind, raw_phase, remote_item_id, raw_text_sha256 FROM report_receipts WHERE work = ? AND report_id = ?`, fx.work, base.ReportID).
			Scan(&sourceKind, &rawPhase, &remoteItem, &rawHash); err != nil {
			t.Fatalf("读已签原始列: %v", err)
		}
		if sourceKind != reportsig.RoleOwnerTool || rawPhase != "done" || remoteItem != "item-1" || rawHash != reportsig.TextSHA256(prefix+"TAIL-A") {
			t.Fatalf("已签原始列不符: kind=%q rawPhase=%q item=%q hash=%q", sourceKind, rawPhase, remoteItem, rawHash)
		}
	})
}

func t9Sample04StoreImpersonation(t *testing.T) {
	t.Run("4a_unsigned_reasoner_claims_shell", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-04a", "reasoner", "frontend")
		conn := env.conn(t, "reasoner")
		p := protocol.StorePayload{
			ConversationID: fx.conv, Work: fx.work, TaskID: fx.task, Boss: "frontend",
			Role: "tool", Kind: "tool_result", Content: "reasoner 代 shell 补报",
			ClientItemID: "report:shell:r-t9-04a",
			Report: &protocol.StoreReport{
				SourceService: "shell", ReportID: "r-t9-04a", ReportSeq: 1,
				CallID: fx.call, Phase: "done", Final: true, RemoteItemID: "item-1",
			},
		}
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("reasoner"), p))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, "", t9ReasonReportSourceUnauthorized)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("4b_signed_with_reasoner_own_key", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-04b", "reasoner", "frontend")
		conn := env.conn(t, "reasoner")
		p := t9CanonicalStoreReport(fx, "r-t9-04b", "reasoner 用自己的有效签名代 shell 补报")
		signed := t9SignStoreAs(t, "reasoner", p, "shell", reportsig.RoleOwnerTool)
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("reasoner"), signed))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonReportSourceUnauthorized)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("positive_shell_owner_store_report_signed", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-04-pos", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-04-pos", "shell 本人真签 store+Report"), "shell", reportsig.RoleOwnerTool)
		raw, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if err != nil {
			t.Fatalf("shell 本人真签 store+Report 正对照应入账: %v", err)
		}
		res := t9DecodeStoreResult(t, raw)
		if res.ItemID == "" || res.Deduped {
			t.Fatalf("shell 本人真签正对照应新入账，实际 %+v", res)
		}
		t9RequireCanonicalStoreReport(t, env, fx, "r-t9-04-pos", p.Content)
		t9RequireReportRow(t, env, fx.work, "r-t9-04-pos", t9ProvenanceSignedVerified)
	})
}

func t9Sample05SessionSide(t *testing.T) {
	t.Run("5b_session_zero_stamp_cannot_pass", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-05b", "shell", "frontend")
		p := protocol.AsyncResultPayload{
			ItemID: "item-1", Phase: "done", Text: "零值章直调", Final: true,
			ReportID: "r-t9-05b", ReportSeq: 1,
		}
		bare := &spv2.Call{Frame: t9NewFrame(t, fx.work, fx.call, "report_result", spv2.ServiceRef("shell"), t9Encode(t, p), nil)}
		before := t9TakeSnapshot(t, env.st)
		_, err := env.srv.reportResult(context.Background(), bare)
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, "", t9ReasonInboundStampMissing)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("5c_stamp_api_and_zero_stamp_rejected", func(t *testing.T) {
		if stamp, ok := service.InboundStampFrom(context.Background()); ok || stamp != (service.InboundStamp{}) {
			t.Errorf("普通 ctx 不应取到入站章: stamp=%+v ok=%v", stamp, ok)
		}
		if stamp, ok := service.InboundStampFrom(nil); ok || stamp != (service.InboundStamp{}) {
			t.Errorf("nil ctx 不应取到入站章: stamp=%+v ok=%v", stamp, ok)
		}
		env, fx := t9Fresh(t, t9ModeStrict, "t9-05c", "shell", "frontend")
		p := protocol.AsyncResultPayload{
			ItemID: "item-1", Phase: "done", Text: "零值章但真签直调", Final: true,
			ReportID: "r-t9-05c", ReportSeq: 1,
		}
		signed := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
		bare := &spv2.Call{Frame: t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed)}
		before := t9TakeSnapshot(t, env.st)
		_, err := env.srv.reportResult(context.Background(), bare)
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, "", t9ReasonInboundStampMissing)
		t9RequireNoBusinessWrite(t, before, after)
	})
}

func t9Sample06MissingSignature(t *testing.T) {
	t.Run("strict/report_result/missing", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-06-rr", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := protocol.AsyncResultPayload{
			ItemID: "item-1", Phase: "done", Text: "strict 漏签 report_result", Final: true,
			ReportID: "r-t9-06-rr", ReportSeq: 1,
		}
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureMissing)
		t9RequireNoBusinessWrite(t, before, after)
		if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
			t.Errorf("strict 漏签不得写回执（含 unsigned 低档），实际 %d 行", n)
		}
	})
	t.Run("strict/store_report/missing", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-06-st", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9CanonicalStoreReport(fx, "r-t9-06-st", "strict 漏签 store+Report")
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureMissing)
		t9RequireNoBusinessWrite(t, before, after)
		if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
			t.Errorf("strict 漏签 store+Report 不得写回执，实际 %d 行", n)
		}
	})
	t.Run("off/report_result/control_unsigned_self_report", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-06-off-rr", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := protocol.AsyncResultPayload{
			ItemID: "item-1", Phase: "done", Text: "off 无签对照 report_result", Final: true,
			ReportID: "r-t9-06-off-rr", ReportSeq: 1,
		}
		raw, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if err != nil {
			t.Fatalf("off 同载荷无签应受理为低档，实际被拒: %v", err)
		}
		if got := t9DecodeResultReceipt(t, raw); got.Status != "recorded" || got.ItemID == "" {
			t.Fatalf("off 无签对照回执应为 recorded，实际 %+v", got)
		}
		t9RequireReportRow(t, env, fx.work, p.ReportID, t9ProvenanceUnsignedSelf)
	})
	t.Run("off/store_report/control_unsigned_self_report", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-06-off-st", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9CanonicalStoreReport(fx, "r-t9-06-off-st", "off 无签对照 store+Report")
		raw, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if err != nil {
			t.Fatalf("off 同载荷无签 store+Report 应受理为低档，实际被拒: %v", err)
		}
		if res := t9DecodeStoreResult(t, raw); res.ItemID == "" || res.Deduped {
			t.Fatalf("off 无签 store 对照应新入账，实际 %+v", res)
		}
		t9RequireCanonicalStoreReport(t, env, fx, "r-t9-06-off-st", p.Content)
		t9RequireReportRow(t, env, fx.work, "r-t9-06-off-st", t9ProvenanceUnsignedSelf)
		var alg, fp string
		var sig []byte
		if err := env.st.DB().QueryRow(`SELECT sig_alg, signer_key_fp, sig FROM report_receipts WHERE work = ? AND report_id = ?`, fx.work, "r-t9-06-off-st").
			Scan(&alg, &fp, &sig); err != nil {
			t.Fatalf("读低档签名字段: %v", err)
		}
		if alg != "" || fp != "" || len(sig) != 0 {
			t.Errorf("off 低档签名列应为空，实际 alg=%q fp=%q siglen=%d", alg, fp, len(sig))
		}
	})
}

func t9Sample07ContentType(t *testing.T) {
	type ctCase struct {
		name        string
		entry       string
		mode        string
		contentType string
		jsonBody    bool
	}
	var cases []ctCase
	cts := []struct{ name, value string }{
		{"json", spv2.ContentTypeJSON},
		{"text", spv2.ContentTypeText},
		{"binary", spv2.ContentTypeBinary},
	}
	for _, entry := range []string{"report_result", "store_report"} {
		for _, mode := range []string{t9ModeStrict, t9ModeOff} {
			for _, ct := range cts {
				cases = append(cases, ctCase{
					name: mode + "/" + entry + "/" + ct.name + "/msgpack_body", entry: entry, mode: mode,
					contentType: ct.value,
				})
			}
		}
		for _, ct := range cts[:1] {
			cases = append(cases, ctCase{
				name: t9ModeStrict + "/" + entry + "/" + ct.name + "/native_json_body", entry: entry, mode: t9ModeStrict,
				contentType: ct.value, jsonBody: true,
			})
		}
	}
	for i, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			work := fmt.Sprintf("t9-07-%d", i+1)
			env, fx := t9Fresh(t, tc.mode, work, "shell", "frontend")
			conn := env.conn(t, "shell")
			rid := fmt.Sprintf("r-t9-07-%d", i+1)
			var method string
			var body []byte
			if tc.entry == "report_result" {
				method = "report_result"
				p := protocol.AsyncResultPayload{
					ItemID: "item-1", Phase: "done", Text: "content_type 样本", Final: true,
					ReportID: rid, ReportSeq: 1,
				}
				if tc.jsonBody {
					var err error
					if body, err = json.Marshal(p); err != nil {
						t.Fatalf("编码 JSON 报告: %v", err)
					}
				} else {
					body = t9Encode(t, p)
				}
			} else {
				method = "store"
				p := t9CanonicalStoreReport(fx, rid, "content_type 样本")
				if tc.jsonBody {
					var err error
					if body, err = json.Marshal(p); err != nil {
						t.Fatalf("编码 JSON 补报: %v", err)
					}
				} else {
					body = t9Encode(t, p)
				}
			}
			f := t9NewFrame(t, fx.work, fx.call, method, spv2.ServiceRef("shell"), body, func(f *spv2.Frame) {
				f.ContentType = tc.contentType
			})
			before := t9TakeSnapshot(t, env.st)
			_, err := t9Send(t, conn, f)
			after := t9TakeSnapshot(t, env.st)
			t9ExpectHardReject(t, err, spv2.CodeInvalidArgument, t9ReasonUnsupportedContentType)
			t9RequireNoBusinessWrite(t, before, after)
		})
	}
	t.Run("positive/off/report_result/msgpack", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-07-pos-off-rr", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-07-pos-off-rr"
		p := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "msgpack 正对照", Final: true, ReportID: rid, ReportSeq: 1}
		body, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if err != nil {
			t.Fatalf("off 模式 MsgPack report_result 正对照应被受理，实际被拒: %v", err)
		}
		var receipt reportResultReceipt
		if err := protocol.DecodeRaw(body, &receipt); err != nil {
			t.Fatalf("解码 report_result 回执: %v", err)
		}
		if receipt.Status != "recorded" || receipt.ItemID == "" {
			t.Fatalf("off 模式 MsgPack report_result 正对应 recorded，实际 %+v", receipt)
		}
		t9RequireReportRow(t, env, fx.work, rid, t9ProvenanceUnsignedSelf)
	})
	t.Run("positive/off/store_report/msgpack", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-07-pos-off-st", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-07-pos-off-st"
		p := t9CanonicalStoreReport(fx, rid, "msgpack 正对照")
		body, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if err != nil {
			t.Fatalf("off 模式 MsgPack store+Report 正对照应被受理，实际被拒: %v", err)
		}
		var res protocol.StoreResult
		if err := protocol.DecodeRaw(body, &res); err != nil {
			t.Fatalf("解码 store 回执: %v", err)
		}
		if res.ItemID == "" || res.Deduped {
			t.Fatalf("off 模式 MsgPack store+Report 正对应新入账，实际 %+v", res)
		}
		t9RequireReportRow(t, env, fx.work, rid, t9ProvenanceUnsignedSelf)
	})
	t.Run("positive/off/empty_content_type_normalized_to_msgpack", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-07-pos-off-empty", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-07-pos-off-empty"
		p := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "空 content_type 规范化正对照", Final: true, ReportID: rid, ReportSeq: 1}
		f := t9NewFrame(t, fx.work, fx.call, "report_result", spv2.ServiceRef("shell"), t9Encode(t, p), nil)
		f.ContentType = ""
		if _, err := t9Send(t, conn, f); err != nil {
			t.Fatalf("空 content_type 规范化后应被受理，实际被拒: %v", err)
		}
		t9RequireReportRow(t, env, fx.work, rid, t9ProvenanceUnsignedSelf)
	})
	for _, entry := range []string{"report_result", "store_report"} {
		for _, ct := range cts {
			entry, ct := entry, ct
			t.Run("strict_signed_invalid_ct/"+entry+"/"+ct.name, func(t *testing.T) {
				env, fx := t9Fresh(t, t9ModeStrict, "t9-07-signed-"+entry+"-"+ct.name, "shell", "frontend")
				conn := env.conn(t, "shell")
				rid := "r-t9-07-signed-" + entry + "-" + ct.name
				var method string
				var body []byte
				if entry == "report_result" {
					method = "report_result"
					p := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "带有效签但 content_type 非 MsgPack", Final: true, ReportID: rid, ReportSeq: 1}
					body = t9Encode(t, t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p))
				} else {
					method = "store"
					p := t9SignStore(t, t9CanonicalStoreReport(fx, rid, "带有效签但 content_type 非 MsgPack"), "shell", reportsig.RoleOwnerTool)
					body = t9Encode(t, p)
				}
				f := t9NewFrame(t, fx.work, fx.call, method, spv2.ServiceRef("shell"), body, func(f *spv2.Frame) {
					f.ContentType = ct.value
				})
				before := t9TakeSnapshot(t, env.st)
				_, err := t9Send(t, conn, f)
				after := t9TakeSnapshot(t, env.st)
				t9ExpectHardReject(t, err, spv2.CodeInvalidArgument, t9ReasonUnsupportedContentType)
				t9RequireNoBusinessWrite(t, before, after)
				if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != 0 {
					t.Errorf("content_type 门控应先于验签，不得写 unknown 审计，实际 %d 行", n)
				}
			})
		}
	}
	t.Run("positive/strict/report_result/msgpack_signed", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-07-pos-strict-rr", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-07-pos-strict-rr"
		p := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "strict msgpack 真签正对照", Final: true, ReportID: rid, ReportSeq: 1}
		body, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)))
		if err != nil {
			t.Fatalf("strict MsgPack 真签 report_result 正对照应被受理: %v", err)
		}
		got := t9DecodeResultReceipt(t, body)
		if got.Status != "recorded" || got.ItemID == "" {
			t.Fatalf("strict 真签 report_result 正对应 recorded，实际 %+v", got)
		}
		t9RequireReportRow(t, env, fx.work, rid, t9ProvenanceSignedVerified)
	})
	t.Run("positive/strict/store_report/msgpack_signed", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-07-pos-strict-st", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-07-pos-strict-st"
		p := t9SignStore(t, t9CanonicalStoreReport(fx, rid, "strict msgpack 真签 store 正对照"), "shell", reportsig.RoleOwnerTool)
		body, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if err != nil {
			t.Fatalf("strict MsgPack 真签 store+Report 正对照应被受理: %v", err)
		}
		res := t9DecodeStoreResult(t, body)
		if res.ItemID == "" || res.Deduped {
			t.Fatalf("strict 真签 store+Report 正对应新入账，实际 %+v", res)
		}
		t9RequireCanonicalStoreReport(t, env, fx, rid, p.Content)
		t9RequireReportRow(t, env, fx.work, rid, t9ProvenanceSignedVerified)
	})
	for _, mode := range []string{t9ModeStrict, t9ModeOff} {
		mode := mode
		t.Run("unknown_content_type_low_level/"+mode, func(t *testing.T) {
			env, fx := t9Fresh(t, mode, "t9-07-raw-"+mode, "shell", "frontend")
			_ = env.conn(t, "shell")
			conn := t9RawWSConnect(t, env.srv.WsURL())
			helloReq := spv2.HelloRequest{Protocol: spv2.ProtocolVersion, Actor: spv2.ServiceRef("shell")}
			if mode == t9ModeStrict {
				auth, err := testSigner("shell")(helloReq)
				if err != nil {
					t.Fatalf("裸 WebSocket strict hello 签名: %v", err)
				}
				helloReq.Auth = auth
			}
			hello, err := spv2.NewCall("t9-07-raw-hello", spv2.ServiceRef("shell"), spv2.ServiceRef("session"), "hello", helloReq)
			if err != nil {
				t.Fatalf("构造裸 WebSocket hello 帧: %v", err)
			}
			t9RawWSWrite(t, conn, hello)
			helloResp := t9RawWSRead(t, conn)
			if helloResp.Type != spv2.TypeReply || helloResp.Status != spv2.StatusOK {
				t.Fatalf("裸 WebSocket hello（%s）失败: %+v", mode, helloResp)
			}
			rid := "r-t9-07-raw-" + mode
			p := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "未知 content_type 原始帧", Final: true, ReportID: rid, ReportSeq: 1}
			body := t9Encode(t, t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p))
			f, err := spv2.NewCall(fx.work, spv2.ServiceRef("shell"), spv2.ServiceRef("session"), "report_result", body)
			if err != nil {
				t.Fatalf("构造原始业务帧: %v", err)
			}
			f.CallID = fx.call
			f.ContentType = "application/x-unknown"
			if err := f.Validate(); err == nil {
				t.Fatalf("夹具前提不成立：高层 Validate 应拒绝未知 content_type")
			}
			before := t9TakeSnapshot(t, env.st)
			t9RawWSWrite(t, conn, f)
			resp := t9RawWSRead(t, conn)
			if resp.Type != spv2.TypeReply || resp.Status != spv2.StatusError || resp.Error == nil {
				t.Fatalf("未知 content_type 原始帧回执应为 error reply，实际 %+v", resp)
			}
			if resp.ReplyTo != f.ID {
				t.Errorf("未知 content_type 回执 reply_to=%q，期望 %q", resp.ReplyTo, f.ID)
			}
			if !t9ExpectHardReject(t, resp.Error, spv2.CodeInvalidArgument, t9ReasonUnsupportedContentType) {
				return
			}
			after := t9TakeSnapshot(t, env.st)
			t9RequireNoBusinessWrite(t, before, after)
			if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != 0 {
				t.Errorf("未知 content_type 低层帧不得写 unknown 审计，实际 %d 行", n)
			}
		})
	}
}

func t9RequireReportRow(t *testing.T, env *t9Env, work, reportID, wantProvenance string) {
	t.Helper()
	n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_receipts WHERE work = ? AND report_id = ?`, work, reportID)
	if n != 1 {
		t.Errorf("report_receipts 应有 1 行（work=%s report_id=%s），实际 %d", work, reportID, n)
		return
	}
	if t9ColumnExists(t, env.st, "report_receipts", "provenance") {
		var got string
		if err := env.st.DB().QueryRow(`SELECT provenance FROM report_receipts WHERE work = ? AND report_id = ?`, work, reportID).Scan(&got); err != nil {
			t.Fatalf("读取 report_receipts.provenance: %v", err)
		}
		if got != wantProvenance {
			t.Errorf("report_receipts.provenance 期望 %q，实际 %q", wantProvenance, got)
		}
	}
}

func t9CanonicalStoreReport(fx t9Fixture, reportID, content string) protocol.StorePayload {
	meta, _ := json.Marshal(map[string]any{
		"tool": "shell", "call_id": fx.call, "item_id": "item-1", "phase": "done",
	})
	return protocol.StorePayload{
		ConversationID: fx.conv, Work: fx.work, TaskID: fx.task, Boss: "frontend",
		Role: "tool", Kind: "tool_result", Content: content, Meta: string(meta),
		Seq: 1, ClientItemID: "report:shell:" + reportID, Visibility: "work",
		Report: &protocol.StoreReport{
			SourceService: "shell", ReportID: reportID, ReportSeq: 1, CallID: fx.call,
			Phase: "done", Final: true, RemoteItemID: "item-1",
		},
	}
}

func t9Sample08OriginalValueDedup(t *testing.T) {
	t.Run("off/report_result/tail_beyond_8000", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-08-tail", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-tail"
		prefix := strings.Repeat("a", 8000)
		first := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: prefix + "TAIL-A", Final: true, ReportID: rid, ReportSeq: 1}
		if _, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first)); err != nil {
			t.Fatalf("首份报告应入账，实际被拒: %v", err)
		}
		var content string
		if err := env.st.DB().QueryRow(`SELECT content FROM messages WHERE work_id = ?`, fx.work).Scan(&content); err != nil {
			t.Fatalf("读取首份消息: %v", err)
		}
		if content != prefix {
			t.Fatalf("夹具前提不成立：首份消息应截断为 8000 rune 前缀，实际 %d rune", len([]rune(content)))
		}
		second := first
		second.Text = prefix + "TAIL-B"
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), second))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodeConflict, "")
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("off/report_result/data_raw_bytes_same_decoded_value", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-08-data", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-data"
		d1 := []byte{0x81, 0xa1, 'n', 0x01}
		d2 := []byte{0x81, 0xa1, 'n', 0xcc, 0x01}
		v1, err := storeReportData(d1)
		if err != nil {
			t.Fatalf("夹具前提：首份 Data 应可解码: %v", err)
		}
		v2, err := storeReportData(d2)
		if err != nil {
			t.Fatalf("夹具前提：第二份 Data 应可解码: %v", err)
		}
		j1, err := json.Marshal(v1)
		if err != nil {
			t.Fatalf("夹具前提：首份 Data 应可 JSON 规范化: %v", err)
		}
		j2, err := json.Marshal(v2)
		if err != nil {
			t.Fatalf("夹具前提：第二份 Data 应可 JSON 规范化: %v", err)
		}
		if string(j1) != string(j2) {
			t.Fatalf("夹具前提不成立：两份 Data 的 JSON 规范化值应相同，实际 %s vs %s", j1, j2)
		}
		first := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "data 样本", Final: true, ReportID: rid, ReportSeq: 1, Data: d1}
		if _, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first)); err != nil {
			t.Fatalf("首份报告应入账，实际被拒: %v", err)
		}
		second := first
		second.Data = d2
		before := t9TakeSnapshot(t, env.st)
		_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), second))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodeConflict, "")
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("off/store_report/remote_item_raw_value_whitespace", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-08-remote", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-remote"
		first := t9CanonicalStoreReport(fx, rid, "remote_item 样本")
		if _, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first)); err != nil {
			t.Fatalf("首份 store+Report 应入账，实际被拒: %v", err)
		}
		second := first
		reportCopy := *first.Report
		reportCopy.RemoteItemID = " item-1"
		second.Report = &reportCopy
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), second))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodeConflict, "")
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("off/report_result/raw_phase_original_case", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-08-phase", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-phase"
		first := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "phase 样本", Final: true, ReportID: rid, ReportSeq: 1}
		if _, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first)); err != nil {
			t.Fatalf("首份报告应入账，实际被拒: %v", err)
		}
		second := first
		second.Phase = " DONE "
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), second))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodeConflict, "")
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("off/report_result/exact_replay_deduped", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-08-pos-rr", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-pos-rr"
		first := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "完全重放", Final: true, ReportID: rid, ReportSeq: 1}
		raw1, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first))
		if err != nil {
			t.Fatalf("首份报告应入账，实际被拒: %v", err)
		}
		var r1 reportResultReceipt
		if err := protocol.DecodeRaw(raw1, &r1); err != nil {
			t.Fatalf("解码首份回执: %v", err)
		}
		before := t9TakeSnapshot(t, env.st)
		raw2, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first))
		if err != nil {
			t.Fatalf("完全相同的重放应返回原回执，实际被拒: %v", err)
		}
		after := t9TakeSnapshot(t, env.st)
		var r2 reportResultReceipt
		if err := protocol.DecodeRaw(raw2, &r2); err != nil {
			t.Fatalf("解码重放回执: %v", err)
		}
		if r2.Status != "duplicate" || r2.ItemID != r1.ItemID {
			t.Errorf("完全相同重放应 duplicate 且回原 item_id=%q，实际 %+v", r1.ItemID, r2)
		}
		t9RequireNoBusinessWrite(t, before.withoutColumn("tasks", "updated_at"), after.withoutColumn("tasks", "updated_at"))
	})
	t.Run("off/store_report/exact_replay_deduped", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeOff, "t9-08-pos-st", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-pos-st"
		first := t9CanonicalStoreReport(fx, rid, "完全重放")
		raw1, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first))
		if err != nil {
			t.Fatalf("首份 store+Report 应入账，实际被拒: %v", err)
		}
		var r1 protocol.StoreResult
		if err := protocol.DecodeRaw(raw1, &r1); err != nil {
			t.Fatalf("解码首份回执: %v", err)
		}
		before := t9TakeSnapshot(t, env.st)
		raw2, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), first))
		if err != nil {
			t.Fatalf("完全相同的重放应返回原回执，实际被拒: %v", err)
		}
		after := t9TakeSnapshot(t, env.st)
		var r2 protocol.StoreResult
		if err := protocol.DecodeRaw(raw2, &r2); err != nil {
			t.Fatalf("解码重放回执: %v", err)
		}
		if !r2.Deduped || r2.ItemID != r1.ItemID {
			t.Errorf("完全相同重放应 Deduped 且回原 item_id=%q，实际 %+v", r1.ItemID, r2)
		}
		t9RequireNoBusinessWrite(t, before.withoutColumn("tasks", "updated_at"), after.withoutColumn("tasks", "updated_at"))
	})
	t.Run("strict/signed_report_result/tail_beyond_8000", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-08-strict-tail", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-strict-tail"
		prefix := strings.Repeat("b", reportRecordMaxChars)
		first := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: prefix + "TAIL-A", Final: true, ReportID: rid, ReportSeq: 1}
		if _, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, first))); err != nil {
			t.Fatalf("首份严格已签报告应入账: %v", err)
		}
		second := first
		second.Text = prefix + "TAIL-B"
		secondSigned := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, second)
		if bytes.Equal(secondSigned.Sig, t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, first).Sig) {
			t.Fatalf("夹具前提：只改 8000 rune 后尾字符的新签应与原签不同")
		}
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), secondSigned))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodeConflict, "")
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("strict/signed_report_result/data_raw_bytes_same_decoded_value", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-08-strict-data", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-strict-data"
		d1 := []byte{0x81, 0xa1, 'n', 0x01}
		d2 := []byte{0x81, 0xa1, 'n', 0xcc, 0x01}
		first := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "strict data 样本", Final: true, ReportID: rid, ReportSeq: 1, Data: d1}
		if _, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, first))); err != nil {
			t.Fatalf("首份严格已签报告应入账: %v", err)
		}
		second := first
		second.Data = d2
		secondSigned := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, second)
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), secondSigned))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodeConflict, "")
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("strict/signed_report_result/raw_phase_original_case", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-08-strict-phase", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-strict-phase"
		first := protocol.AsyncResultPayload{ItemID: "item-1", Phase: "done", Text: "strict phase 样本", Final: true, ReportID: rid, ReportSeq: 1}
		if _, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, first))); err != nil {
			t.Fatalf("首份严格已签报告应入账: %v", err)
		}
		second := first
		second.Phase = " DONE "
		secondSigned := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, second)
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), secondSigned))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodeConflict, "")
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("strict/signed_store_report/tail_beyond_8000", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-08-strict-store-tail", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-strict-store-tail"
		prefix := strings.Repeat("c", reportRecordMaxChars)
		first := t9CanonicalStoreReport(fx, rid, prefix+"TAIL-A")
		firstSigned := t9SignStore(t, first, "shell", reportsig.RoleOwnerTool)
		if _, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), firstSigned)); err != nil {
			t.Fatalf("首份严格已签 store+Report 应入账: %v", err)
		}
		secondSigned := t9SignStore(t, t9CanonicalStoreReport(fx, rid, prefix+"TAIL-B"), "shell", reportsig.RoleOwnerTool)
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), secondSigned))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodeConflict, "")
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("strict/signed_report_result/exact_replay_deduped", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-08-strict-pos-rr", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-strict-pos-rr"
		signed := t9SignResult(t, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, protocol.AsyncResultPayload{
			ItemID: "item-1", Phase: "done", Text: "strict 完整重放", Final: true, ReportID: rid, ReportSeq: 1,
		})
		raw1, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("首次有效签应入账: %v", err)
		}
		r1 := t9DecodeResultReceipt(t, raw1)
		before := t9TakeSnapshot(t, env.st)
		raw2, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("完全相同的已签重放应返回原回执: %v", err)
		}
		r2 := t9DecodeResultReceipt(t, raw2)
		after := t9TakeSnapshot(t, env.st)
		if r2.Status != "duplicate" || r2.ItemID != r1.ItemID || r2.Seq != r1.Seq {
			t.Errorf("完全相同的已签重放应 duplicate 且回原回执 item_id=%q seq=%d，实际 %+v", r1.ItemID, r1.Seq, r2)
		}
		t9RequireNoBusinessWrite(t, before.withoutColumn("tasks", "updated_at"), after.withoutColumn("tasks", "updated_at"))
		t9RequireReportRow(t, env, fx.work, rid, t9ProvenanceSignedVerified)
	})
	t.Run("strict/signed_store_report/exact_replay_deduped", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-08-strict-pos-st", "shell", "frontend")
		conn := env.conn(t, "shell")
		rid := "r-t9-08-strict-pos-st"
		signed := t9SignStore(t, t9CanonicalStoreReport(fx, rid, "strict 完整 store 重放"), "shell", reportsig.RoleOwnerTool)
		raw1, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("首次有效签 store+Report 应入账: %v", err)
		}
		r1 := t9DecodeStoreResult(t, raw1)
		before := t9TakeSnapshot(t, env.st)
		raw2, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
		if err != nil {
			t.Fatalf("完全相同的已签 store 重放应返回原回执: %v", err)
		}
		r2 := t9DecodeStoreResult(t, raw2)
		after := t9TakeSnapshot(t, env.st)
		if !r2.Deduped || r2.ItemID != r1.ItemID || r2.Seq != r1.Seq {
			t.Errorf("完全相同的已签 store 重放应 Deduped 且回原 item_id=%q seq=%d，实际 %+v", r1.ItemID, r1.Seq, r2)
		}
		t9RequireNoBusinessWrite(t, before.withoutColumn("tasks", "updated_at"), after.withoutColumn("tasks", "updated_at"))
		t9RequireReportRow(t, env, fx.work, rid, t9ProvenanceSignedVerified)
		var sig []byte
		var fp string
		if err := env.st.DB().QueryRow(`SELECT sig, signer_key_fp FROM report_receipts WHERE work = ? AND report_id = ?`, fx.work, rid).Scan(&sig, &fp); err != nil {
			t.Fatalf("读取重放后的签名列: %v", err)
		}
		if !bytes.Equal(sig, signed.ReportSig.Sig) || fp != signed.ReportSig.SignerKeyFP {
			t.Errorf("重放不得改写原签名或指纹")
		}
	})
}

func t9Sample09OuterFieldMatrix(t *testing.T) {
	type outerCase struct {
		name string
		edit func(p *protocol.StorePayload, fx t9Fixture)
	}
	const sentinelSeq = int64(424242)
	cases := []outerCase{
		{"conversation_id", func(p *protocol.StorePayload, fx t9Fixture) { p.ConversationID = "evil-conv" }},
		{"work", func(p *protocol.StorePayload, fx t9Fixture) { p.Work = fx.work + "-evil" }},
		{"boss", func(p *protocol.StorePayload, fx t9Fixture) { p.Boss = "evil-boss" }},
		{"role", func(p *protocol.StorePayload, fx t9Fixture) { p.Role = "user" }},
		{"kind", func(p *protocol.StorePayload, fx t9Fixture) { p.Kind = "user" }},
		{"meta", func(p *protocol.StorePayload, fx t9Fixture) { p.Meta = `{"tool":"evil","forged":true}` }},
		{"seq", func(p *protocol.StorePayload, fx t9Fixture) { p.Seq = sentinelSeq }},
		{"task_id", func(p *protocol.StorePayload, fx t9Fixture) { p.TaskID = "evil-task" }},
		{"task_name", func(p *protocol.StorePayload, fx t9Fixture) { p.TaskName = "evil-task-name" }},
		{"client_item_id", func(p *protocol.StorePayload, fx t9Fixture) { p.ClientItemID = "caller-chosen-key" }},
		{"visibility", func(p *protocol.StorePayload, fx t9Fixture) { p.Visibility = "thread" }},
		{"wake", func(p *protocol.StorePayload, fx t9Fixture) { p.Wake = true }},
	}
	for i, tc := range cases {
		i, tc := i, tc
		t.Run("1-12/"+tc.name, func(t *testing.T) {
			work := fmt.Sprintf("t9-09-%d", i+1)
			env, fx := t9Fresh(t, t9ModeStrict, work, "shell", "frontend")
			conn := env.conn(t, "shell")
			rid := fmt.Sprintf("r-t9-09-%d", i+1)
			const original = "T9 规范正文"
			p := t9SignStore(t, t9CanonicalStoreReport(fx, rid, original), "shell", reportsig.RoleOwnerTool)
			tc.edit(&p, fx)
			before := t9TakeSnapshot(t, env.st)
			_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
			after := t9TakeSnapshot(t, env.st)
			if err != nil {
				var se *spv2.Error
				if !errors.As(err, &se) {
					t.Errorf("字段 %s 被拒但不是 SPv2 错误回执: %v", tc.name, err)
				} else if se.Code == spv2.CodeInternal {
					t.Errorf("字段 %s 被拒但外层码是 internal（不是硬拒）: message=%q", tc.name, se.Message)
				} else {
					t.Logf("字段 %s 被硬拒（规格允许的派生/锁死覆盖或硬拒零副作用二选一）: code=%s message=%s", tc.name, se.Code, se.Message)
				}
				t9RequireNoBusinessWrite(t, before, after)
				return
			}
			t9RequireCanonicalStoreReport(t, env, fx, rid, original)
			t9RequireReportRow(t, env, fx.work, rid, t9ProvenanceSignedVerified)
		})
	}
	t.Run("13/content_post_sign_tamper", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-09-13", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-09-13", "已签原文"), "shell", reportsig.RoleOwnerTool)
		p.Content = "签后篡改成别的正文"
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("14/report_subfield_post_sign_tamper", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-09-14", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-09-14", "已签 Report 子字段"), "shell", reportsig.RoleOwnerTool)
		p.Report.RemoteItemID = "item-tampered"
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("14b/report_final_post_sign_tamper", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-09-14b", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-09-14b", "已签 Report.Final 子字段"), "shell", reportsig.RoleOwnerTool)
		p.Report.Final = false
		before := t9TakeSnapshot(t, env.st)
		_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		after := t9TakeSnapshot(t, env.st)
		t9ExpectHardReject(t, err, spv2.CodePermissionDenied, t9ReasonSignatureInvalid)
		t9RequireNoBusinessWrite(t, before, after)
	})
	t.Run("positive/strict_signed_store_report", func(t *testing.T) {
		env, fx := t9Fresh(t, t9ModeStrict, "t9-09-pos", "shell", "frontend")
		conn := env.conn(t, "shell")
		p := t9SignStore(t, t9CanonicalStoreReport(fx, "r-t9-09-pos", "T9-09 真严格有效签规范正文"), "shell", reportsig.RoleOwnerTool)
		raw, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
		if err != nil {
			t.Fatalf("T9-09 真 strict 有效签规范 store+Report 正对照应入账: %v", err)
		}
		res := t9DecodeStoreResult(t, raw)
		if res.ItemID == "" || res.Deduped {
			t.Fatalf("T9-09 正对照应新入账，实际 %+v", res)
		}
		t9RequireCanonicalStoreReport(t, env, fx, "r-t9-09-pos", p.Content)
		t9RequireReportRow(t, env, fx.work, "r-t9-09-pos", t9ProvenanceSignedVerified)
	})
}

func t9RequireCanonicalStoreReport(t *testing.T, env *t9Env, fx t9Fixture, reportID, originalContent string) {
	t.Helper()
	rows, err := env.st.DB().Query(`SELECT id, conversation_id, role, content, kind, meta, seq, task_id, visibility FROM messages WHERE work_id = ? ORDER BY id`, fx.work)
	if err != nil {
		t.Fatalf("读取 messages: %v", err)
	}
	type msgRow struct {
		id                              int64
		conv, role, content, kind, meta string
		seq                             int64
		task, visibility                string
	}
	var msgs []msgRow
	for rows.Next() {
		var m msgRow
		if err := rows.Scan(&m.id, &m.conv, &m.role, &m.content, &m.kind, &m.meta, &m.seq, &m.task, &m.visibility); err != nil {
			_ = rows.Close()
			t.Fatalf("扫描 messages: %v", err)
		}
		msgs = append(msgs, m)
	}
	_ = rows.Close()
	if len(msgs) != 1 {
		t.Errorf("规范落库应恰有 1 条消息（work=%s），实际 %d 条", fx.work, len(msgs))
		return
	}
	m := msgs[0]
	wantContent, _ := clampReportText(originalContent)
	if m.conv != fx.conv {
		t.Errorf("messages.conversation_id 应为账本会话 %q，实际 %q", fx.conv, m.conv)
	}
	if m.role != "tool" {
		t.Errorf("messages.role 应锁死为 tool，实际 %q", m.role)
	}
	if m.kind != "tool_result" {
		t.Errorf("messages.kind 应锁死为 tool_result，实际 %q", m.kind)
	}
	if m.content != wantContent {
		t.Errorf("messages.content 应为 clampReportText(已签原文) %q，实际 %q", wantContent, m.content)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(m.meta), &meta); err != nil {
		t.Errorf("messages.meta 应为合法 JSON 对象: %v（实际 %q）", err, m.meta)
	} else {
		for k, want := range map[string]any{"tool": "shell", "call_id": fx.call, "item_id": "item-1", "phase": "done"} {
			if meta[k] != want {
				t.Errorf("messages.meta[%q] 应为账本重建值 %v，实际 %v（完整 meta=%s）", k, want, meta[k], m.meta)
			}
		}
		if _, forged := meta["forged"]; forged {
			t.Errorf("messages.meta 不应采信调用方的 forged 键（实际 %s）", m.meta)
		}
	}
	if m.seq != 1 {
		t.Errorf("messages.seq 应由会话分配器给出（新会话首条=1），实际 %d", m.seq)
	}
	if m.task != fx.task {
		t.Errorf("messages.task_id 应取账本 calls/works 任务 %q，实际 %q", fx.task, m.task)
	}
	if m.visibility != "work" {
		t.Errorf("messages.visibility 应锁死为 work，实际 %q", m.visibility)
	}
	var convEntry string
	if err := env.st.DB().QueryRow(`SELECT entry FROM conversations WHERE id = ?`, fx.conv).Scan(&convEntry); err != nil {
		t.Errorf("读取会话入口: %v", err)
	} else if convEntry != "frontend" {
		t.Errorf("conversations.entry 应取账本 works.entry=%q，实际 %q", "frontend", convEntry)
	}
	keys := t9StringColumn(t, env, `SELECT client_item_id FROM store_receipts WHERE work = ?`, fx.work)
	wantKey := "report:shell:" + reportID
	if !reflect.DeepEqual(keys, []string{wantKey}) {
		t.Errorf("store_receipts.client_item_id 应为派生式 %q，实际 %v", wantKey, keys)
	}
	var rrItem, rrCall, rrPhase string
	var rrSeq int64
	if err := env.st.DB().QueryRow(`SELECT item_id, call_id, phase, report_seq FROM report_receipts WHERE work = ? AND report_id = ?`, fx.work, reportID).
		Scan(&rrItem, &rrCall, &rrPhase, &rrSeq); err != nil {
		t.Errorf("report_receipts 应有补报回执: %v", err)
	} else {
		if rrItem != fmt.Sprint(m.id) {
			t.Errorf("report_receipts.item_id 应指向同事务消息 %d，实际 %q", m.id, rrItem)
		}
		if rrCall != fx.call || rrSeq != 1 {
			t.Errorf("report_receipts call_id/report_seq 应为 %q/1，实际 %q/%d", fx.call, rrCall, rrSeq)
		}
	}
	var callObserve, callExec, callPhase, callRemote string
	if err := env.st.DB().QueryRow(`SELECT observe_state, exec_state, COALESCE(phase,''), COALESCE(remote_item_id,'') FROM calls WHERE id = ?`, fx.call).
		Scan(&callObserve, &callExec, &callPhase, &callRemote); err != nil {
		t.Errorf("读取 calls: %v", err)
	} else {
		if callObserve != store.CallObserveClosed || callExec != store.CallExecDone || callPhase != "done" {
			t.Errorf("calls 应被真实补报推进为 closed/done/done，实际 %s/%s/%s", callObserve, callExec, callPhase)
		}
		if callRemote != "item-1" {
			t.Errorf("calls.remote_item_id 应为规范 Report 的 item-1，实际 %q", callRemote)
		}
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM trigger_states WHERE work = ? AND trigger_kind = 'user'`, fx.work); n != 0 {
		t.Errorf("Wake 强制 false：不应创建 user 触发，实际 %d 行", n)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM tasks WHERE name = 'evil-task-name'`); n != 0 {
		t.Errorf("TaskName 不采信：不应出现 evil-task-name 任务行，实际 %d 行", n)
	}
}

func t9StringColumn(t *testing.T, env *t9Env, query string, args ...any) []string {
	t.Helper()
	rows, err := env.st.DB().Query(query, args...)
	if err != nil {
		t.Fatalf("查询字符串列: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("扫描字符串列: %v", err)
		}
		out = append(out, s)
	}
	return out
}
