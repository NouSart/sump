package store

// 快照 / 触发状态 / 按 work 查消息的包内测试（S-001 §3.1、§3.1.1、§4.4）。
//
// 与源 af6cfc8:src/memory/store/snapshots_test.go 的差异：
//   - 删掉 ListImageIndex 用例（D7 不搬 image_index）；
//   - 归属用例改为「work_id='' 不再兜底」（R-014 T4）。

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

// insertSnapshotMessage 直接往 messages 写一行（work_id / visibility 是 v2 新列，
// Store.Record 不暴露它们，测试里用 SQL 造数据）。
func insertSnapshotMessage(t *testing.T, st *Store, workID, taskID, role, kind, content, meta string, seq int64) string {
	t.Helper()
	res, err := st.db.Exec(
		`INSERT INTO messages(conversation_id, role, content, kind, meta, seq, task_id, work_id, visibility, created_at)
		 VALUES('c-test', ?, ?, ?, ?, ?, ?, ?, 'work', '2026-01-01T00:00:00Z')`,
		role, content, kind, meta, seq, taskID, workID)
	if err != nil {
		t.Fatalf("写入测试消息失败: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("取测试消息 id 失败: %v", err)
	}
	return strconv.FormatInt(id, 10)
}

// TestTriggerItemExists 触发条目必须已落库，且归属本 work。
// work_id 为空字符串的老记录不再兜底（R-014 T4）：重置后的库里没有这种行，读路径不放宽。
func TestTriggerItemExists(t *testing.T) {
	st := openV2Store(t)
	ctx := context.Background()

	mine := insertSnapshotMessage(t, st, "w1", "t1", "user", "user", "我的消息", "", 1)
	legacy := insertSnapshotMessage(t, st, "", "t1", "user", "user", "旧记录", "", 2)
	other := insertSnapshotMessage(t, st, "w2", "t1", "user", "user", "别人的消息", "", 3)

	for _, tc := range []struct {
		name string
		work string
		item string
		want bool
	}{
		{"本 work 的消息", "w1", mine, true},
		{"旧记录（work_id 为空）不属于任何 work", "w1", legacy, false},
		{"别的 work 的消息", "w1", other, false},
		{"十进制但不存在", "w1", "999999", false},
		{"不是十进制", "w1", "not-an-id", false},
		{"空 item", "w1", "", false},
	} {
		got, err := st.TriggerItemExists(ctx, tc.work, "user", tc.item)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: TriggerItemExists(%q,%q,%q) = %v，期望 %v", tc.name, tc.work, "user", tc.item, got, tc.want)
		}
	}
}

// TestTriggerItemExistsJudgmentKind（F16）：kind=="judgment" 仅精确接受同 work 的
// local_judgments.judgment_id；空/仅空白/不存在/别 work/消息 id 均 false，不回退查 messages。
// 其它六类与任意未识别 kind 仍只接受正十进制同 work messages.id，绝不回退查 local_judgments。
func TestTriggerItemExistsJudgmentKind(t *testing.T) {
	st, _, _, _ := newStepStore(t, "w-judge-1")
	ctx := context.Background()
	if _, err := st.EnsureWork(ctx, spv2.Work{
		ID: "w-judge-2", Root: "w-judge-2", Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("owner"), Agent: spv2.AgentRef("reasoner"),
		Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	in1 := baseJudgmentInput("w-judge-1", "", now)
	j1, err := st.AppendJudgmentWithTrigger(ctx, in1)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := st.AppendJudgmentWithTrigger(ctx, baseJudgmentInput("w-judge-2", "", now))
	if err != nil {
		t.Fatal(err)
	}
	mine := insertSnapshotMessage(t, st, "w-judge-1", "", "user", "user", "本 work 消息", "", 7)
	other := insertSnapshotMessage(t, st, "w-judge-2", "", "user", "user", "别 work 消息", "", 8)

	for _, tc := range []struct {
		name, work, kind, item string
		want                   bool
	}{
		{"judgment 本 work 精确命中", "w-judge-1", JudgmentTriggerKind, j1.Judgment.JudgmentID, true},
		{"judgment 别 work", "w-judge-1", JudgmentTriggerKind, j2.Judgment.JudgmentID, false},
		{"judgment 空 item", "w-judge-1", JudgmentTriggerKind, "", false},
		{"judgment 仅空白", "w-judge-1", JudgmentTriggerKind, "   ", false},
		{"judgment 带空白不精确", "w-judge-1", JudgmentTriggerKind, " " + j1.Judgment.JudgmentID, false},
		{"judgment 尾随空白不精确", "w-judge-1", JudgmentTriggerKind, j1.Judgment.JudgmentID + " ", false},
		{"judgment 不存在", "w-judge-1", JudgmentTriggerKind, "session.judgment:NOPE", false},
		{"judgment 不按数值解析", "w-judge-1", JudgmentTriggerKind, "7", false},
		{"judgment 不回退查 messages", "w-judge-1", JudgmentTriggerKind, mine, false},
		{"judgment 别 work 消息 id", "w-judge-1", JudgmentTriggerKind, other, false},
		{"judgment 前缀仅部分匹配", "w-judge-1", JudgmentTriggerKind, "session.judgment:", false},

		{"user 本 work 消息", "w-judge-1", "user", mine, true},
		{"report 本 work 消息", "w-judge-1", "report", mine, true},
		{"continue 本 work 消息", "w-judge-1", "continue", mine, true},
		{"reminder 本 work 消息", "w-judge-1", "reminder", mine, true},
		{"message 本 work 消息", "w-judge-1", "message", mine, true},
		{"retry 本 work 消息", "w-judge-1", "retry", mine, true},
		{"未识别 kind 仍按消息", "w-judge-1", "whatever-kind", mine, true},
		{"空 kind 仍按消息", "w-judge-1", "", mine, true},
		{"别 work 消息", "w-judge-1", "user", other, false},
		{"负数消息 id", "w-judge-1", "user", "-7", false},
		{"零消息 id", "w-judge-1", "user", "0", false},
		{"非十进制消息 id", "w-judge-1", "user", "not-an-id", false},
		{"空消息 item", "w-judge-1", "report", "", false},
		{"非 judgment kind 不得查 local_judgments", "w-judge-1", "user", j1.Judgment.JudgmentID, false},
		{"report kind 不得借用 judgment", "w-judge-1", "report", j1.Judgment.JudgmentID, false},
		{"retry kind 不得借用 judgment", "w-judge-1", "retry", j1.Judgment.JudgmentID, false},
		{"判断类别当 kind 也不得借用", "w-judge-1", JudgmentKindWaitExpired, j1.Judgment.JudgmentID, false},
		{"未识别 kind 不得借用 judgment", "w-judge-1", "unknown-kind", j1.Judgment.JudgmentID, false},
		{"judgment kind 别 work 精确 id", "w-judge-2", JudgmentTriggerKind, j1.Judgment.JudgmentID, false},
	} {
		got, err := st.TriggerItemExists(ctx, tc.work, tc.kind, tc.item)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: TriggerItemExists(%q,%q,%q) = %v，期望 %v", tc.name, tc.work, tc.kind, tc.item, got, tc.want)
		}
	}
}

// TestTriggerStateLifecycle 状态读写的 upsert / 幂等完成 / pending 冲突。
func TestTriggerStateLifecycle(t *testing.T) {
	st := openV2Store(t)
	ctx := context.Background()

	state, snap, err := st.GetTriggerState(ctx, "w1", "user", "item-1")
	if err != nil || state != "" || snap != "" {
		t.Fatalf("不存在的触发状态应为空，实际 (%q,%q,%v)", state, snap, err)
	}

	if err := st.SetTriggerState(ctx, "w1", "user", "item-1", TriggerStatePending, ""); err != nil {
		t.Fatal(err)
	}
	state, snap, err = st.GetTriggerState(ctx, "w1", "user", "item-1")
	if err != nil || state != TriggerStatePending || snap != "" {
		t.Fatalf("pending 状态不对: (%q,%q,%v)", state, snap, err)
	}

	// pending 不能直接完成：必须 conflict（S-001 §3.1.1）。
	if err := st.CompleteTrigger(ctx, "w1", "user", "item-1"); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("对 pending 调 CompleteTrigger 应 ErrTriggerConflict，实际: %v", err)
	}
	// 没有状态记录同样是「尚未组装」→ conflict。
	if err := st.CompleteTrigger(ctx, "w1", "user", "never-assembled"); !errors.Is(err, ErrTriggerConflict) {
		t.Fatalf("对不存在的触发调 CompleteTrigger 应 ErrTriggerConflict，实际: %v", err)
	}

	// assembled 可以完成；completed 幂等，且 snapshot_id 保留。
	if err := st.SetTriggerState(ctx, "w1", "user", "item-1", TriggerStateAssembled, "snap-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteTrigger(ctx, "w1", "user", "item-1"); err != nil {
		t.Fatalf("assembled → completed 失败: %v", err)
	}
	state, snap, err = st.GetTriggerState(ctx, "w1", "user", "item-1")
	if err != nil || state != TriggerStateCompleted || snap != "snap-1" {
		t.Fatalf("completed 状态不对: (%q,%q,%v)", state, snap, err)
	}
	if err := st.CompleteTrigger(ctx, "w1", "user", "item-1"); err != nil {
		t.Fatalf("重复 trigger_complete 应幂等成功，实际: %v", err)
	}
}

// TestSnapshotSaveLoadCompressExpire 快照的压缩存储、冲突、缺失与过期语义。
func TestSnapshotSaveLoadExpire(t *testing.T) {
	st := openV2Store(t)
	ctx := context.Background()
	now := time.Now()
	payload := []byte(`{"schema":"context/2","messages":[]}`)

	if _, err := st.SaveSnapshot(ctx, "snap-1", "w1", "user", "item-1", payload, "context/2", now, now.Add(time.Hour)); err != nil {
		t.Fatalf("保存快照失败: %v", err)
	}

	// 落盘的 payload 是 gzip：不是明文，且解压回来与原文一致。
	var raw []byte
	if err := st.db.QueryRow(`SELECT payload FROM context_snapshots WHERE snapshot_id = 'snap-1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(raw, payload) {
		t.Error("快照 payload 未压缩")
	}
	if !bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		t.Errorf("快照 payload 不是 gzip 格式: % x", raw[:min(8, len(raw))])
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip 头不合法: %v", err)
	}
	plain, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || !bytes.Equal(plain, payload) {
		t.Fatalf("解压结果不对: %q err=%v", plain, err)
	}

	// 正常读取：id / 载荷 / 过期时间都对。
	snapID, got, expiresAt, err := st.LoadSnapshot(ctx, "w1", "user", "item-1")
	if err != nil || snapID != "snap-1" || !bytes.Equal(got, payload) {
		t.Fatalf("读取快照不对: (%q,%q,%v) err=%v", snapID, got, expiresAt, err)
	}
	if time.Until(expiresAt) <= 0 {
		t.Fatalf("未过期快照的 expires_at 应在将来: %v", expiresAt)
	}

	// 同一 (work, kind, item) 已有快照 → conflict，原快照不被覆盖。
	_, err = st.SaveSnapshot(ctx, "snap-2", "w1", "user", "item-1", []byte("新的"), "context/2", now, now.Add(time.Hour))
	if !errors.Is(err, ErrSnapshotConflict) {
		t.Fatalf("重复快照应 ErrSnapshotConflict，实际: %v", err)
	}
	if _, got, _, err := st.LoadSnapshot(ctx, "w1", "user", "item-1"); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("冲突不应覆盖原快照: %q err=%v", got, err)
	}

	// 缺失 → ErrSnapshotNotFound。
	if _, _, _, err := st.LoadSnapshot(ctx, "w1", "user", "missing"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("缺失快照应 ErrSnapshotNotFound，实际: %v", err)
	}

	// 过期 → ErrSnapshotExpired，且不返回载荷。
	if _, err := st.SaveSnapshot(ctx, "snap-old", "w1", "tool_result", "item-2", payload, "context/2",
		now.Add(-2*time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatalf("保存过期快照失败: %v", err)
	}
	snapID, got, _, err = st.LoadSnapshot(ctx, "w1", "tool_result", "item-2")
	if !errors.Is(err, ErrSnapshotExpired) {
		t.Fatalf("过期快照应 ErrSnapshotExpired，实际: %v", err)
	}
	if snapID != "snap-old" || got != nil {
		t.Fatalf("过期快照应返回 id 且不返回载荷，实际 (%q,%q)", snapID, got)
	}
}

// TestSnapshotPayloadLimit 单份投影上限 1 MiB（S-001 §4.4）：
// 恰好 1 MiB 放行，多 1 字节拒绝，且拒绝不留下截断行。
func TestSnapshotPayloadLimit(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	t.Run("恰 1 MiB 放行", func(t *testing.T) {
		st := openV2Store(t)
		payload := bytes.Repeat([]byte("x"), SnapshotMaxPayloadBytes)
		if _, err := st.SaveSnapshot(ctx, "snap-edge", "w1", "user", "item-edge", payload,
			"context/2", now, now.Add(time.Hour)); err != nil {
			t.Fatalf("恰好 %d 字节的投影应放行，实际: %v", SnapshotMaxPayloadBytes, err)
		}
		if _, got, _, err := st.LoadSnapshot(ctx, "w1", "user", "item-edge"); err != nil ||
			!bytes.Equal(got, payload) {
			t.Fatalf("边界快照应可原样读回: err=%v len=%d", err, len(got))
		}
	})

	t.Run("超 1 字节拒绝", func(t *testing.T) {
		st := openV2Store(t)
		payload := bytes.Repeat([]byte("x"), SnapshotMaxPayloadBytes+1)
		_, err := st.SaveSnapshot(ctx, "snap-over", "w1", "user", "item-over", payload,
			"context/2", now, now.Add(time.Hour))
		if !errors.Is(err, ErrSnapshotTooLarge) {
			t.Fatalf("投影超过 1 MiB 应 ErrSnapshotTooLarge，实际: %v", err)
		}
		for _, want := range []string{"w1", "user/item-over", strconv.Itoa(SnapshotMaxPayloadBytes)} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("拒绝信息应带 %q（work / trigger / 上限）: %v", want, err)
			}
		}
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM context_snapshots`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("拒绝后不得留下截断或半截快照，实际 %d 行", n)
		}
	})
}

// TestSnapshotEvictionOrder 总量超限时的逐出顺序（S-001 §4.4）：
// 先逐出已过期（哪怕它比某些未过期的新），再按 created_at 最老逐出；
// 被逐出的快照读取走既有 not_found，trigger_states 不被连带删除。
func TestSnapshotEvictionOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	payload := bytes.Repeat([]byte("evict-me"), 128)
	size := gzipSnapshotLen(t, payload)

	path := filepath.Join(t.TempDir(), "memory.db")
	st, err := Open(path) // 默认上限：先造三行，不被容量打扰
	if err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		id, item  string
		createdAt time.Time
		expiresAt time.Time
	}{
		{"snap-old-live", "item-old-live", now.Add(-2 * time.Hour), now.Add(time.Hour)},
		{"snap-expired", "item-expired", now.Add(-30 * time.Minute), now.Add(-10 * time.Minute)},
		{"snap-new-live", "item-new-live", now.Add(-time.Hour), now.Add(time.Hour)},
	}
	for _, r := range rows {
		if _, err := st.SaveSnapshot(ctx, r.id, "w-evict", "user", r.item, payload, "context/2", r.createdAt, r.expiresAt); err != nil {
			t.Fatalf("造快照 %s 失败: %v", r.id, err)
		}
		if err := st.SetTriggerState(ctx, "w-evict", "user", r.item, TriggerStateAssembled, r.id); err != nil {
			t.Fatalf("造触发状态 %s 失败: %v", r.id, err)
		}
	}
	// completed 记录与快照分离：逐出不能动 completed_at（S-001 §4.4）。
	if err := st.SetTriggerState(ctx, "w-evict", "user", "item-done", TriggerStateCompleted, "snap-done"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 上限 = 两行：第 4 次保存必须逐出「已过期」再逐出「最老未过期」。
	st, err = Open(path, WithSnapshotTotalLimit(2*size))
	if err != nil {
		t.Fatalf("按两行上限重开库失败: %v", err)
	}
	defer func() { _ = st.Close() }()

	evicted, err := st.SaveSnapshot(ctx, "snap-new", "w-evict", "user", "item-new", payload,
		"context/2", now, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("超限保存应逐出成功，实际: %v", err)
	}
	if evicted != 2 {
		t.Fatalf("应逐出 2 份（过期 1 + 最老 1），实际 %d", evicted)
	}

	for _, id := range []string{"snap-expired", "snap-old-live"} {
		if _, _, _, err := st.LoadSnapshotByID(ctx, "w-evict", id); !errors.Is(err, ErrSnapshotNotFound) {
			t.Fatalf("被逐出的 %s 读取应 ErrSnapshotNotFound，实际: %v", id, err)
		}
	}
	for _, id := range []string{"snap-new-live", "snap-new"} {
		if _, _, _, err := st.LoadSnapshotByID(ctx, "w-evict", id); err != nil {
			t.Fatalf("未逐出的 %s 应可读: %v", id, err)
		}
	}

	state, snapID, err := st.GetTriggerState(ctx, "w-evict", "user", "item-old-live")
	if err != nil || state != TriggerStateAssembled || snapID != "snap-old-live" {
		t.Fatalf("逐出不应删除 trigger_states: state=%q snapshot=%q err=%v", state, snapID, err)
	}
	state, _, err = st.GetTriggerState(ctx, "w-evict", "user", "item-done")
	if err != nil || state != TriggerStateCompleted {
		t.Fatalf("completed 记录不应受逐出影响: state=%q err=%v", state, err)
	}
	var completedAtSet int
	if err := st.db.QueryRow(
		`SELECT completed_at IS NOT NULL FROM trigger_states
		 WHERE work='w-evict' AND trigger_kind='user' AND trigger_item='item-done'`).Scan(&completedAtSet); err != nil {
		t.Fatal(err)
	}
	if completedAtSet != 1 {
		t.Fatal("completed_at 不应随逐出丢失")
	}
}

// TestConcurrentSnapshotSavesStayUnderTotalLimit 并发保存必须靠事务串行化守住总量：
// 不新增进程内锁，也不允许出现「两个保存各自看到旧总量、最后一起越界」。
func TestConcurrentSnapshotSavesStayUnderTotalLimit(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	payload := bytes.Repeat([]byte("concurrent"), 128)
	size := gzipSnapshotLen(t, payload)
	limit := 3 * size

	st, err := Open(filepath.Join(t.TempDir(), "memory.db"), WithSnapshotTotalLimit(limit))
	if err != nil {
		t.Fatalf("按总量上限打开库失败: %v", err)
	}
	defer func() { _ = st.Close() }()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := st.SaveSnapshot(ctx, "snap-"+strconv.Itoa(i), "w-concurrent", "user",
				"item-"+strconv.Itoa(i), payload, "context/2", now, now.Add(time.Hour))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发保存失败: %v", err)
		}
	}

	var count int
	var total int64
	if err := st.db.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(length(payload)), 0) FROM context_snapshots`).Scan(&count, &total); err != nil {
		t.Fatal(err)
	}
	if total > limit {
		t.Fatalf("并发保存后总量 %d 字节超过上限 %d 字节（%d 行）", total, limit, count)
	}
	if want := int(limit / size); count != want {
		t.Fatalf("逐出后应恰好保留 %d 行，实际 %d 行", want, count)
	}
}

// TestOpenRejectsNonPositiveSnapshotTotalLimit 容量上限没有「0 = 不限」语义：
// 非正值让 Open 失败，而不是静默回落到默认值。
func TestOpenRejectsNonPositiveSnapshotTotalLimit(t *testing.T) {
	for _, limit := range []int64{0, -1} {
		if _, err := Open(filepath.Join(t.TempDir(), "memory.db"), WithSnapshotTotalLimit(limit)); err == nil {
			t.Fatalf("上限 %d 应让 Open 失败", limit)
		}
	}
}

// gzipSnapshotLen 用与 store 相同的 gzip 默认参数计算落盘字节数（容量上限测试用）。
func gzipSnapshotLen(t *testing.T, payload []byte) int64 {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return int64(buf.Len())
}

// TestLoadSnapshotByID 按主键读快照，但归属条件必须一起生效（transcript 的读路径）：
// 同一 snapshot_id 在别的 work 名下必须是 ErrSnapshotNotFound——与「不存在」同形，
// 不泄漏别人的快照是否存在。过期语义与 LoadSnapshot 共用一份（同一个 scanSnapshotRow）。
func TestLoadSnapshotByID(t *testing.T) {
	st := openV2Store(t)
	now := time.Now()
	ctx := context.Background()
	payload := []byte(`{"schema":"context/2","messages":[]}`)

	if _, err := st.SaveSnapshot(ctx, "snap-owned", "w1", "user", "item-1", payload,
		"context/2", now, now.Add(time.Hour)); err != nil {
		t.Fatalf("保存快照失败: %v", err)
	}

	snapID, got, expiresAt, err := st.LoadSnapshotByID(ctx, "w1", "snap-owned")
	if err != nil || snapID != "snap-owned" || !bytes.Equal(got, payload) || time.Until(expiresAt) <= 0 {
		t.Fatalf("按 id 读快照不对: (%q,%q,%v) err=%v", snapID, got, expiresAt, err)
	}

	if _, _, _, err := st.LoadSnapshotByID(ctx, "w2", "snap-owned"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("别的 work 引用该快照应 ErrSnapshotNotFound，实际: %v", err)
	}
	if _, _, _, err := st.LoadSnapshotByID(ctx, "w1", "no-such-snapshot"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("不存在的 snapshot_id 应 ErrSnapshotNotFound，实际: %v", err)
	}

	if _, err := st.SaveSnapshot(ctx, "snap-expired", "w1", "user", "item-2", payload,
		"context/2", now.Add(-2*time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatalf("保存过期快照失败: %v", err)
	}
	if _, got, _, err := st.LoadSnapshotByID(ctx, "w1", "snap-expired"); !errors.Is(err, ErrSnapshotExpired) ||
		got != nil {
		t.Fatalf("过期快照应 ErrSnapshotExpired 且不返回载荷，实际: (%q,%v)", got, err)
	}
}

// TestLoadSnapshotRejectsCorruptGzip 已压缩载荷正文 / CRC / 长度损坏时必须报错，
// 不能把「解压失败」当成「空载荷」返回——gzip 头合法不等于正文可解。
//
// 变异对照：LoadSnapshot 里把 io.ReadAll 的 err 丢掉后，坏载荷会以「有数据或无数据 + nil error」
// 返回；两条用例分别覆盖「正文读出来了但校验尾对不上」与「只有头、正文没写全」。
func TestLoadSnapshotRejectsCorruptGzip(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	payload := []byte(`{"schema":"context/2","messages":[{"role":"user","content":"损坏后不能悄悄变空"}]}`)

	cases := []struct {
		name    string
		corrupt func(raw []byte) []byte
	}{
		{
			name: "翻转末尾字节（CRC32 / ISIZE 对不上）",
			corrupt: func(raw []byte) []byte {
				bad := append([]byte(nil), raw...)
				bad[len(bad)-1] ^= 0xff
				return bad
			},
		},
		{
			name: "截断到只剩 gzip 头（deflate 正文与校验尾都丢了）",
			corrupt: func(raw []byte) []byte {
				return append([]byte(nil), raw[:10]...)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openV2Store(t)
			if _, err := st.SaveSnapshot(ctx, "snap-bad", "w-bad", "user", "item-bad", payload,
				"context/2", now, now.Add(time.Hour)); err != nil {
				t.Fatalf("保存快照失败: %v", err)
			}
			raw := readSnapshotPayload(t, st, "snap-bad")
			if !bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) || len(raw) <= 10 {
				t.Fatalf("测试构造失效：落盘载荷不是可用的 gzip（len=%d 头=% x）",
					len(raw), raw[:min(8, len(raw))])
			}
			writeSnapshotPayload(t, st, "snap-bad", tc.corrupt(raw))

			snapshotID, got, _, err := st.LoadSnapshot(ctx, "w-bad", "user", "item-bad")
			if err == nil {
				t.Fatalf("损坏的 gzip 快照应返回错误（snapshot=%q payload=%q）", snapshotID, got)
			}
			if len(got) != 0 {
				t.Fatalf("解压失败时不应返回载荷，实际 %d 字节: %q", len(got), got)
			}
		})
	}
}

// readSnapshotPayload 读 context_snapshots 里的原始（gzip 压缩后）BLOB。
func readSnapshotPayload(t *testing.T, st *Store, snapshotID string) []byte {
	t.Helper()
	var raw []byte
	if err := st.db.QueryRow(
		`SELECT payload FROM context_snapshots WHERE snapshot_id = ?`, snapshotID).Scan(&raw); err != nil {
		t.Fatalf("读取快照 %s 的原始载荷失败: %v", snapshotID, err)
	}
	return raw
}

// writeSnapshotPayload 把（人为损坏的）原始载荷写回同一行，模拟磁盘上的坏数据。
func writeSnapshotPayload(t *testing.T, st *Store, snapshotID string, raw []byte) {
	t.Helper()
	res, err := st.db.Exec(`UPDATE context_snapshots SET payload = ? WHERE snapshot_id = ?`, raw, snapshotID)
	if err != nil {
		t.Fatalf("写回损坏载荷失败: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("应更新 1 行快照 payload，实际 %d", n)
	}
}

// TestRecentMessagesByWork 归属过滤（只认本 work）、seq 升序、默认条数。
func TestRecentMessagesByWork(t *testing.T) {
	st := openV2Store(t)
	ctx := context.Background()

	insertSnapshotMessage(t, st, "w1", "t1", "user", "user", "第二条", "", 2)
	first := insertSnapshotMessage(t, st, "w1", "t1", "user", "user", "第一条", "", 1)
	insertSnapshotMessage(t, st, "", "t1", "assistant", "assistant", "旧记录", "", 3)
	insertSnapshotMessage(t, st, "", "t2", "user", "user", "别的任务", "", 4)
	insertSnapshotMessage(t, st, "w2", "t1", "user", "user", "别的 work", "", 5)
	insertSnapshotMessage(t, st, "w1", "t9", "user", "user", "同 work 别的任务", "", 6)

	rows, err := st.RecentMessagesByWork(ctx, "w1", 0)
	if err != nil {
		t.Fatal(err)
	}
	// 只认 work_id：旧记录（work_id=''）与别的 work 都不进来；同 work 跨 task 仍可见
	// （work 是归属，task 只是元数据）。
	if len(rows) != 3 {
		t.Fatalf("应取到 3 条（work_id='w1'），实际 %d: %+v", len(rows), rows)
	}
	wantOrder := []string{"第一条", "第二条", "同 work 别的任务"}
	for i, want := range wantOrder {
		if rows[i].Content != want {
			t.Fatalf("第 %d 条 = %q，期望 %q（应按 seq 升序）: %+v", i, rows[i].Content, want, rows)
		}
	}
	if rows[0].ItemID != first {
		t.Fatalf("ItemID 应是 messages.id 的十进制串: %+v", rows)
	}
	if rows[2].WorkID != "w1" || rows[2].Visibility != "work" {
		t.Fatalf("字段不符: %+v", rows[2])
	}
	for _, row := range rows {
		if row.Content == "旧记录" {
			t.Fatalf("work_id='' 的旧记录不得进入 v2 读路径（R-014 T4）: %+v", rows)
		}
	}

	// limit 取的是「最近 N 条」（结果仍升序）。
	rows, err = st.RecentMessagesByWork(ctx, "w1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Content != "第二条" || rows[1].Content != "同 work 别的任务" {
		t.Fatalf("limit=2 应取最近两条且升序，实际 %+v", rows)
	}
}

// TestTaskIDOfWork work 所属任务读取；work 不存在报 ErrWorkNotFound。
func TestTaskIDOfWork(t *testing.T) {
	st := openV2Store(t)
	ctx := context.Background()
	if _, err := st.EnsureWork(ctx, spv2.Work{
		ID: "w1", Root: "w1", Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("owner"), Agent: spv2.AgentRef("reasoner"),
		Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkOpen,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE works SET task = 't1' WHERE id = 'w1'`); err != nil {
		t.Fatal(err)
	}
	taskID, err := st.TaskIDOfWork(ctx, "w1")
	if err != nil || taskID != "t1" {
		t.Fatalf("TaskIDOfWork = (%q,%v)，期望 (t1,nil)", taskID, err)
	}
	if _, err := st.TaskIDOfWork(ctx, "missing"); !errors.Is(err, ErrWorkNotFound) {
		t.Fatalf("不存在的 work 应 ErrWorkNotFound，实际: %v", err)
	}
}
