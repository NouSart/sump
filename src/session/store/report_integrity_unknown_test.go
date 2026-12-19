package store

// 批 B S-10 / I-07：未知补报隔离审计的两层键防刷盘存储层测试（D10）。
// 入站门禁 classifications、有效签验签与「有效签不进入限额桶」的端到端断言归 B3.3；
// 这里证明存储层的幂等行、限额桶、分桶隔离、窗口滚动与零写入。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol/reportsig"
)

const (
	b3FP1 = "1111111111111111111111111111111111111111111111111111111111111111"
	b3FP2 = "2222222222222222222222222222222222222222222222222222222222222222"
)

func b3UnknownInput(now time.Time, work, source, reportID, fp string, sig []byte) UnknownAdmissionInput {
	return UnknownAdmissionInput{
		AttemptID: "att-" + reportID, Now: now, AuthMode: InboundAuthModeStrict, Authenticated: true,
		PeerID: source, ClaimedID: source, Method: InboundMethodReportResult, FrameID: "frame-" + reportID,
		Work: work, CallID: "call-1", SourceKind: SourceKindOwnerTool, SourceService: source,
		ReportID: reportID, ReportSeq: 1, RemoteItemID: "remote-" + reportID, RawPhase: " Done ",
		Final: true, RawTextSHA256: strings.Repeat("a", 64), Data: []byte{0x01},
		Sig: append([]byte(nil), sig...), ClaimedFP: fp, RosterFP: strings.Repeat("b", 64),
		Reason: "key_changed_unverifiable", Class: "unknown",
	}
}

func TestD10UnknownAuditTwoLayerKeys(t *testing.T) {
	ctx := context.Background()
	window := time.Minute
	st, err := Open(filepath.Join(t.TempDir(), "memory.db"), WithReportAdmissionUnknownLimit(3, window))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	limit, gotWindow := st.ReportAdmissionUnknownPolicy()
	if limit != 3 || gotWindow != window {
		t.Fatalf("K/W 配置未生效: K=%d W=%s", limit, gotWindow)
	}
	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	windowStart := t0.UnixNano() / int64(window) * int64(window)

	tupleA := b3UnknownInput(t0, "w1", "shell", "r1", b3FP1, []byte{1, 2, 3})
	first, err := st.RecordReportAdmissionUnknown(ctx, tupleA)
	if err != nil {
		t.Fatalf("首次未知审计写入失败: %v", err)
	}
	if first.Outcome != UnknownAdmissionRecorded || first.BucketCount != 1 || first.Limit != 3 || first.WindowStart != windowStart {
		t.Fatalf("首次应 recorded 且占桶 1: %+v", first)
	}
	if first.UnknownKey != b3ExpectedUnknownKey("w1", "shell", "r1", b3FP1, "AQID") {
		t.Fatalf("unknown_key 与独立计算不一致: %q", first.UnknownKey)
	}
	var (
		attempt, firstSeen, authMode, peer, claimed, method, frame string
		stampWork, stampCall, work, callID, sourceKind, source     string
		reportID, remote, rawPhase, rawText, dataWire, fp          string
		roster, reason, class                                      string
		reportSeq                                                  int64
		authenticated, final                                       int
		data, sig                                                  []byte
	)
	if err := st.db.QueryRow(`SELECT attempt_id, first_seen_at, auth_mode, authenticated, peer_id,
		claimed_id, method, frame_id, stamp_work_id, stamp_call_id, work, call_id, source_kind,
		source_service, report_id, report_seq, remote_item_id, raw_phase, final, raw_text_sha256,
		data_wire_sha256, data, sig, claimed_fp, roster_fp, reason, class
		FROM report_admission_unknown WHERE unknown_key = ?`, first.UnknownKey).Scan(
		&attempt, &firstSeen, &authMode, &authenticated, &peer, &claimed, &method, &frame,
		&stampWork, &stampCall, &work, &callID, &sourceKind, &source, &reportID, &reportSeq,
		&remote, &rawPhase, &final, &rawText, &dataWire, &data, &sig, &fp, &roster, &reason, &class,
	); err != nil {
		t.Fatalf("读取首次审计行: %v", err)
	}
	if attempt != "att-r1" || firstSeen != t0.Format(time.RFC3339Nano) || authMode != "strict" || authenticated != 1 ||
		peer != "shell" || claimed != "shell" || method != "report_result" || frame != "frame-r1" ||
		stampWork != "w1" || stampCall != "call-1" || work != "w1" || callID != "call-1" ||
		sourceKind != "owner_tool" || source != "shell" || reportID != "r1" || reportSeq != 1 ||
		remote != "remote-r1" || rawPhase != " Done " || final != 1 ||
		rawText != strings.Repeat("a", 64) || dataWire != reportsig.DataWireSHA256([]byte{0x01}) ||
		fp != b3FP1 || roster != strings.Repeat("b", 64) || reason != "key_changed_unverifiable" || class != "unknown" {
		t.Fatalf("首次审计快照列不完整: attempt=%q seen=%q auth=%q/%d peer=%q claimed=%q method=%q frame=%q stamp=%q/%q work=%q call=%q kind=%q source=%q report=%q seq=%d remote=%q raw_phase=%q final=%d raw_text=%q data_wire=%q fp=%q roster=%q reason=%q class=%q",
			attempt, firstSeen, authMode, authenticated, peer, claimed, method, frame, stampWork, stampCall,
			work, callID, sourceKind, source, reportID, reportSeq, remote, rawPhase, final, rawText,
			dataWire, fp, roster, reason, class)
	}
	if len(data) != 1 || data[0] != 0x01 || len(sig) != 3 || sig[0] != 1 || sig[1] != 2 || sig[2] != 3 {
		t.Fatalf("首次原始 Data/sig BLOB 未原样保存: data=%x sig=%x", data, sig)
	}

	// 同一完整元组重试：改 attempt_id、时间与非键快照字段都不应新增/刷新审计行或再耗桶。
	before := snapshotWholeStore(t, st)
	retry := tupleA
	retry.AttemptID = "att-r1-retry"
	retry.Now = t0.Add(10 * time.Second)
	retry.ReportSeq = 9
	retry.RemoteItemID = "remote-other"
	retry.RawPhase = "other-phase"
	retry.Final = false
	retry.RawTextSHA256 = strings.Repeat("c", 64)
	retry.Data = []byte{0x02}
	retry.DataWireSHA256 = ""
	retry.SourceKind = SourceKindWorkAgent
	retry.CallID = "call-other"
	retry.RosterFP = "different-roster"
	retry.Reason = "key_unavailable"
	dup, err := st.RecordReportAdmissionUnknown(ctx, retry)
	if err != nil {
		t.Fatalf("同元组重试不应失败: %v", err)
	}
	if dup.Outcome != UnknownAdmissionDuplicate || dup.UnknownKey != first.UnknownKey || dup.BucketCount != 1 {
		t.Fatalf("同元组重试应 duplicate 且不耗桶: %+v", dup)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("同元组重试必须零写入、保留首次快照:\nbefore=%s\nafter=%s", before, after)
	}

	// 跨窗重试同一元组仍是重复，不创建新桶也不占新窗额度。
	nextWindow := t0.Add(window)
	dupNext := tupleA
	dupNext.AttemptID = "att-r1-next-window"
	dupNext.Now = nextWindow
	resDupNext, err := st.RecordReportAdmissionUnknown(ctx, dupNext)
	if err != nil {
		t.Fatal(err)
	}
	if resDupNext.Outcome != UnknownAdmissionDuplicate || resDupNext.BucketCount != 0 {
		t.Fatalf("跨窗重复元组应 duplicate 且新窗桶仍为 0: %+v", resDupNext)
	}
	if after := snapshotWholeStore(t, st); after != before {
		t.Fatalf("跨窗重复元组也必须零写入")
	}

	// 同 (work, source_service) 同窗换 report_id/fp/sig 形成新元组，累计 K 条后封顶。
	tupleB := b3UnknownInput(t0.Add(5*time.Second), "w1", "shell", "r2", b3FP1, []byte{1, 2, 3})
	resB, err := st.RecordReportAdmissionUnknown(ctx, tupleB)
	if err != nil || resB.Outcome != UnknownAdmissionRecorded || resB.BucketCount != 2 {
		t.Fatalf("第二个新元组应 recorded 且占桶 2: %+v err=%v", resB, err)
	}
	tupleC := b3UnknownInput(t0.Add(10*time.Second), "w1", "shell", "r2", b3FP2, []byte{4, 5, 6, 7})
	tupleC.AttemptID = "att-c"
	resC, err := st.RecordReportAdmissionUnknown(ctx, tupleC)
	if err != nil || resC.Outcome != UnknownAdmissionRecorded || resC.BucketCount != 3 {
		t.Fatalf("第三个新元组应 recorded 且占桶 3: %+v err=%v", resC, err)
	}
	if resC.UnknownKey == resB.UnknownKey || resC.UnknownKey == first.UnknownKey {
		t.Fatalf("不同元组应得到不同 unknown_key")
	}

	beforeThrottle := snapshotWholeStore(t, st)
	tupleD := b3UnknownInput(t0.Add(20*time.Second), "w1", "shell", "r3", b3FP2, []byte{9, 9})
	tupleD.AttemptID = "att-d"
	throttled, err := st.RecordReportAdmissionUnknown(ctx, tupleD)
	if err != nil {
		t.Fatalf("超限不是存储错误: %v", err)
	}
	if throttled.Outcome != UnknownAdmissionThrottled || throttled.BucketCount != 3 || throttled.Limit != 3 {
		t.Fatalf("第 K+1 个新未知请求应 throttled: %+v", throttled)
	}
	if after := snapshotWholeStore(t, st); after != beforeThrottle {
		t.Fatalf("超限必须零写入（不写审计、不增桶）:\nbefore=%s\nafter=%s", beforeThrottle, after)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM report_admission_unknown WHERE unknown_key = ?`, throttled.UnknownKey); n != 0 {
		t.Fatalf("超限请求不应留下审计行，实际 %d", n)
	}

	// 桶已满时同元组重试仍命中幂等层：duplicate，不是 throttled，也不写盘。
	dupWhenFull := tupleA
	dupWhenFull.Now = t0.Add(30 * time.Second)
	resDupFull, err := st.RecordReportAdmissionUnknown(ctx, dupWhenFull)
	if err != nil || resDupFull.Outcome != UnknownAdmissionDuplicate || resDupFull.BucketCount != 3 {
		t.Fatalf("桶满时旧元组重试应 duplicate: %+v err=%v", resDupFull, err)
	}
	if after := snapshotWholeStore(t, st); after != beforeThrottle {
		t.Fatalf("桶满时重复元组也只能零写入")
	}

	// 不同 work、不同 source_service 各自独立分桶。
	otherWork := b3UnknownInput(t0.Add(20*time.Second), "w2", "shell", "r3", b3FP2, []byte{9, 9})
	otherWork.AttemptID = "att-w2"
	resOtherWork, err := st.RecordReportAdmissionUnknown(ctx, otherWork)
	if err != nil || resOtherWork.Outcome != UnknownAdmissionRecorded || resOtherWork.BucketCount != 1 {
		t.Fatalf("不同 work 应独立计桶: %+v err=%v", resOtherWork, err)
	}
	otherSource := b3UnknownInput(t0.Add(20*time.Second), "w1", "timer", "r3", b3FP2, []byte{9, 9})
	otherSource.AttemptID = "att-timer"
	resOtherSource, err := st.RecordReportAdmissionUnknown(ctx, otherSource)
	if err != nil || resOtherSource.Outcome != UnknownAdmissionRecorded || resOtherSource.BucketCount != 1 {
		t.Fatalf("不同 source_service 应独立计桶: %+v err=%v", resOtherSource, err)
	}
	auditCountBeforeRollover := countTable(t, st, `SELECT COUNT(*) FROM report_admission_unknown`)
	if auditCountBeforeRollover != 5 {
		t.Fatalf("封顶 + 两独立桶后审计行应 5，实际 %d", auditCountBeforeRollover)
	}
	oldWindowBucket := countTable(t, st, `SELECT count FROM report_admission_unknown_buckets WHERE work='w1' AND source_service='shell' AND window_start=?`, windowStart)
	if oldWindowBucket != 3 {
		t.Fatalf("旧窗口桶计数应保持 3，实际 %d", oldWindowBucket)
	}

	// 窗口滚动：新窗计数恢复，旧审计行与旧桶都不删；旧元组仍不占新窗额度。
	tupleE := b3UnknownInput(nextWindow, "w1", "shell", "r4", b3FP1, []byte{7, 7, 7})
	tupleE.AttemptID = "att-e"
	resE, err := st.RecordReportAdmissionUnknown(ctx, tupleE)
	if err != nil || resE.Outcome != UnknownAdmissionRecorded || resE.BucketCount != 1 || resE.WindowStart != windowStart+int64(window) {
		t.Fatalf("新窗口应恢复计数并 recorded: %+v err=%v", resE, err)
	}
	if got := countTable(t, st, `SELECT count FROM report_admission_unknown_buckets WHERE work='w1' AND source_service='shell' AND window_start=?`, windowStart); got != 3 {
		t.Fatalf("窗口滚动不得删改旧桶，实际 %d", got)
	}
	if got := countTable(t, st, `SELECT COUNT(*) FROM report_admission_unknown`); got != 6 {
		t.Fatalf("窗口滚动不得删旧审计行，期望 6，实际 %d", got)
	}
	tupleF := b3UnknownInput(nextWindow.Add(2*time.Second), "w1", "shell", "r5", b3FP1, []byte{8, 8})
	tupleF.AttemptID = "att-f"
	if res, err := st.RecordReportAdmissionUnknown(ctx, tupleF); err != nil || res.Outcome != UnknownAdmissionRecorded || res.BucketCount != 2 {
		t.Fatalf("新窗第二条应 recorded 占桶 2: %+v err=%v", res, err)
	}
	tupleG := b3UnknownInput(nextWindow.Add(3*time.Second), "w1", "shell", "r6", b3FP1, []byte{8, 9})
	tupleG.AttemptID = "att-g"
	if res, err := st.RecordReportAdmissionUnknown(ctx, tupleG); err != nil || res.Outcome != UnknownAdmissionRecorded || res.BucketCount != 3 {
		t.Fatalf("新窗第三条应 recorded 占桶 3: %+v err=%v", res, err)
	}
	tupleH := b3UnknownInput(nextWindow.Add(4*time.Second), "w1", "shell", "r7", b3FP1, []byte{8, 10})
	tupleH.AttemptID = "att-h"
	if res, err := st.RecordReportAdmissionUnknown(ctx, tupleH); err != nil || res.Outcome != UnknownAdmissionThrottled || res.BucketCount != 3 {
		t.Fatalf("新窗第 K+1 条应再次 throttled: %+v err=%v", res, err)
	}
	// 新窗内重放旧元组 A：仍然 duplicate，不占新窗桶。
	dupNewWindow := tupleA
	dupNewWindow.Now = nextWindow.Add(5 * time.Second)
	if res, err := st.RecordReportAdmissionUnknown(ctx, dupNewWindow); err != nil || res.Outcome != UnknownAdmissionDuplicate {
		t.Fatalf("新窗重放旧元组应 duplicate: %+v err=%v", res, err)
	}
	if got := countTable(t, st, `SELECT count FROM report_admission_unknown_buckets WHERE work='w1' AND source_service='shell' AND window_start=?`, windowStart+int64(window)); got != 3 {
		t.Fatalf("重放旧元组不应占新窗桶，实际 %d", got)
	}
	if got := countTable(t, st, `SELECT COUNT(*) FROM report_admission_unknown`); got != 8 {
		t.Fatalf("最终审计行应 8（旧 5 + 新窗 3），实际 %d", got)
	}
}

func b3ExpectedUnknownKey(work, sourceService, reportID, claimedFP, sigB64 string) string {
	canonical := `{"claimed_fp":"` + claimedFP + `","report_id":"` + reportID + `","sig":"` + sigB64 + `","source_service":"` + sourceService + `","work":"` + work + `"}`
	sum := sha256.Sum256([]byte(UnknownAuditDomain + canonical))
	return hex.EncodeToString(sum[:])
}

func TestD10UnknownAuditKeyTuple(t *testing.T) {
	key, err := UnknownAuditKey("w1", "shell", "r1", b3FP1, []byte{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if want := b3ExpectedUnknownKey("w1", "shell", "r1", b3FP1, "AQID"); key != want {
		t.Fatalf("UnknownAuditKey = %q，期望 %q", key, want)
	}
	if strings.Contains(key, "=") || len(key) != 64 {
		t.Fatalf("unknown_key 应是 64 位小写十六进制 SHA-256: %q", key)
	}
	// sig 用无填充 base64url：0xfb 0xff → "-_8"。
	keyRaw, err := UnknownAuditKey("w1", "shell", "r1", b3FP1, []byte{0xfb, 0xff})
	if err != nil {
		t.Fatal(err)
	}
	if want := b3ExpectedUnknownKey("w1", "shell", "r1", b3FP1, "-_8"); keyRaw != want {
		t.Fatalf("base64url 编码不符: %q vs %q", keyRaw, want)
	}
	// nil 与空切片都编码为空串。
	kNil, _ := UnknownAuditKey("w1", "shell", "r1", b3FP1, nil)
	kEmpty, _ := UnknownAuditKey("w1", "shell", "r1", b3FP1, []byte{})
	if kNil != kEmpty {
		t.Fatalf("nil 与空 sig 应同一键")
	}
	// 完整元组的五个维度任一变化都换键。
	variants := []struct {
		name string
		key  string
	}{
		{"work", func() string { k, _ := UnknownAuditKey("w2", "shell", "r1", b3FP1, []byte{1, 2, 3}); return k }()},
		{"source", func() string { k, _ := UnknownAuditKey("w1", "timer", "r1", b3FP1, []byte{1, 2, 3}); return k }()},
		{"report", func() string { k, _ := UnknownAuditKey("w1", "shell", "r2", b3FP1, []byte{1, 2, 3}); return k }()},
		{"fp", func() string { k, _ := UnknownAuditKey("w1", "shell", "r1", b3FP2, []byte{1, 2, 3}); return k }()},
		{"sig", func() string { k, _ := UnknownAuditKey("w1", "shell", "r1", b3FP1, []byte{1, 2, 4}); return k }()},
	}
	seen := map[string]string{key: "base"}
	for _, v := range variants {
		if v.key == key {
			t.Errorf("改变 %s 应改变 unknown_key", v.name)
		}
		if prev, dup := seen[v.key]; dup {
			t.Errorf("%s 的键与 %s 相同", v.name, prev)
		}
		seen[v.key] = v.name
	}
	// 域分隔：不等于裸 JCS 元组的哈希。
	canonical := `{"claimed_fp":"` + b3FP1 + `","report_id":"r1","sig":"AQID","source_service":"shell","work":"w1"}`
	bare := sha256.Sum256([]byte(canonical))
	if key == hex.EncodeToString(bare[:]) {
		t.Fatal("unknown_key 缺少域分隔前缀")
	}
}

func TestUnknownAuditPolicyValidationAndDefaults(t *testing.T) {
	st := openTemp(t)
	limit, window := st.ReportAdmissionUnknownPolicy()
	if limit != DefaultReportAdmissionUnknownLimit || window != DefaultReportAdmissionUnknownWindow {
		t.Fatalf("默认 K/W 不对: %d/%s", limit, window)
	}
	if limit < 1 || limit > 32 || window <= 0 || window > time.Minute {
		t.Fatalf("默认 K/W 应是 Q8 待校准的小整数短窗，实际 %d/%s", limit, window)
	}

	dir := t.TempDir()
	for _, tc := range []struct {
		name   string
		limit  int
		window time.Duration
	}{
		{"zero_limit", 0, time.Minute},
		{"negative_limit", -1, time.Minute},
		{"zero_window", 4, 0},
		{"negative_window", 4, -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Open(filepath.Join(dir, tc.name+".db"), WithReportAdmissionUnknownLimit(tc.limit, tc.window))
			if err == nil {
				_ = s.Close()
				t.Fatal("非法 K/W 应让 Open 失败")
			}
		})
	}
	okStore, err := Open(filepath.Join(dir, "ok.db"), WithReportAdmissionUnknownLimit(2, 30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = okStore.Close() }()
	if l, w := okStore.ReportAdmissionUnknownPolicy(); l != 2 || w != 30*time.Second {
		t.Fatalf("自定义 K/W 未生效: %d/%s", l, w)
	}
}

func TestD10ValidSignedReportDoesNotTouchUnknownAudit(t *testing.T) {
	st := openTemp(t)
	ctx := context.Background()
	ensureCallsWork(t, st, "w1", "alice")
	callID := createV2Call(t, st, "w1", "shell")
	in := b3SignedInput(t, "w1", callID, "shell", "r-idem", 1, " Done ", "done", true, strings.Repeat("v", 8000), strings.Repeat("v", 8000)+"!", " item-valid ", []byte{0x01})
	first, err := st.RecordV2Atomic(ctx, in)
	if err != nil || first.Deduped {
		t.Fatalf("signed 正常入账失败: %+v err=%v", first, err)
	}
	if _, err := st.RecordV2Atomic(ctx, in); err != nil {
		t.Fatalf("signed 重放失败: %v", err)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM report_admission_unknown`); n != 0 {
		t.Fatalf("有效签路径不应写未知审计，实际 %d 行", n)
	}
	if n := countTable(t, st, `SELECT COUNT(*) FROM report_admission_unknown_buckets`); n != 0 {
		t.Fatalf("有效签路径不应消耗限额桶，实际 %d 行", n)
	}
}
