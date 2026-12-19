package l1check

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func fileDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	return sha256.Sum256(data)
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取目录 %s 失败: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestLookupBaselineBitExactReadOnlyAndIgnoresReadings(t *testing.T) {
	path := newFixtureDBPath(t)
	baselines := []Baseline{
		{BaselineID: "b1", PID: 4321, CreationFiletimeRaw: 0x01DC5B8C12345679, JobMemberRecorded: true},
		{BaselineID: "b2", PID: 1, CreationFiletimeRaw: 0x8000000000000001, JobMemberRecorded: true},
		{BaselineID: "b3", PID: 0xFFFFFFFF, CreationFiletimeRaw: 0xFFFFFFFFFFFFFFFE, JobMemberRecorded: true},
		{BaselineID: "b4", PID: 65535, CreationFiletimeRaw: 0xC000000000000001, JobMemberRecorded: true},
	}
	writeFixtureDB(t, path, true, baselines...)
	insertFixtureReading(t, path, "b1", 259, 0xFEEDFACE00000001)

	before := fileDigest(t, path)
	beforeNames := strings.Join(dirNames(t, filepath.Dir(path)), ",")

	reader, err := OpenBaselineReader(path)
	if err != nil {
		t.Fatalf("只读打开失败: %v", err)
	}

	var queryOnly int
	if err := reader.db.QueryRow(`PRAGMA query_only`).Scan(&queryOnly); err != nil {
		t.Fatalf("读取 query_only 失败: %v", err)
	}
	if queryOnly != 1 {
		t.Fatalf("query_only 应为 1，实际 %d", queryOnly)
	}

	for _, want := range baselines {
		got, found, err := reader.LookupBaseline(want.BaselineID)
		if err != nil || !found {
			t.Fatalf("读取基线 %s 失败: found=%v err=%v", want.BaselineID, found, err)
		}
		if got.BaselineID != want.BaselineID || got.PID != want.PID ||
			got.CreationFiletimeRaw != want.CreationFiletimeRaw || !got.JobMemberRecorded {
			t.Fatalf("基线 %s 读回不符: got=%+v want=%+v", want.BaselineID, got, want)
		}
		if got.CreationFiletimeRaw == 0 || got.PID == 0 {
			t.Fatalf("基线 %s 位型不应归零", want.BaselineID)
		}
	}

	if _, found, err := reader.LookupBaseline("no-such"); err != nil || found {
		t.Fatalf("缺失基线应返回 found=false err=nil，实际 found=%v err=%v", found, err)
	}
	if _, _, err := reader.LookupBaseline(""); err == nil {
		t.Fatal("空 baseline_id 应报错")
	}
	if _, _, err := reader.LookupBaseline("   "); err == nil {
		t.Fatal("仅空白 baseline_id 应报错")
	}

	writes := []string{
		`INSERT INTO spawn_baselines(baseline_id, job_id, shell_instance_id, pid, creation_filetime_raw, captured_at, job_member_recorded)
		 VALUES('x','j','s',1,1,'t',1)`,
		`UPDATE spawn_baselines SET pid = 99 WHERE baseline_id = 'b1'`,
		`DELETE FROM spawn_baselines WHERE baseline_id = 'b1'`,
		`UPDATE process_readings SET exit_code = 1 WHERE baseline_id = 'b1'`,
		`CREATE TABLE extra_writes (id INTEGER PRIMARY KEY)`,
		`DROP TABLE spawn_baselines`,
	}
	for _, stmt := range writes {
		if _, err := reader.db.Exec(stmt); err == nil {
			t.Fatalf("只读连接不应允许写语句: %s", stmt)
		}
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("关闭只读连接失败: %v", err)
	}

	after := fileDigest(t, path)
	if before != after {
		t.Fatalf("只读查询后库文件字节被改动: before=%x after=%x", before, after)
	}
	afterNames := strings.Join(dirNames(t, filepath.Dir(path)), ",")
	if beforeNames != afterNames {
		t.Fatalf("只读查询后目录出现额外文件: before=%s after=%s", beforeNames, afterNames)
	}
	t.Logf("只读核对: baselines=%d query_only=%d attempts=%d bytes_sha256=%x dir=%s", len(baselines), queryOnly, len(writes), after, afterNames)
}

func TestOpenBaselineReaderMissingFileNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "shell.db")
	if _, err := OpenBaselineReader(path); err == nil {
		t.Fatal("不存在的库应打开失败")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("只读打开不应创建库文件，stat err=%v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err == nil && len(entries) != 0 {
		t.Fatalf("只读打开不应创建目录内容: %v", entries)
	}
	if _, err := OpenBaselineReader(""); err == nil {
		t.Fatal("空路径应报错")
	}
	if _, err := OpenBaselineReader("   "); err == nil {
		t.Fatal("空白路径应报错")
	}
}

func TestLookupWithoutBaselineTableFailsLoudly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "other.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("创建空库失败: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE unrelated (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("创建无关表失败: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭空库失败: %v", err)
	}
	reader, err := OpenBaselineReader(path)
	if err != nil {
		t.Fatalf("空库只读打开失败: %v", err)
	}
	defer func() { _ = reader.Close() }()
	if _, _, err := reader.LookupBaseline("b1"); err == nil || !strings.Contains(err.Error(), "spawn_baselines") {
		t.Fatalf("缺 spawn_baselines 表应报含表名的错误，实际 %v", err)
	}
}

func TestWorksWithoutReadingsTableAndResultDoesNotLeakL2Fields(t *testing.T) {
	path := newFixtureDBPath(t)
	b := Baseline{BaselineID: "no-readings", PID: 4321, CreationFiletimeRaw: 0x01DC5B8C12345679, JobMemberRecorded: true}
	writeFixtureDB(t, path, false, b)
	reader, err := OpenBaselineReader(path)
	if err != nil {
		t.Fatalf("只读打开失败: %v", err)
	}
	defer func() { _ = reader.Close() }()
	got, found, err := reader.LookupBaseline(b.BaselineID)
	if err != nil || !found {
		t.Fatalf("无 process_readings 表时仍应读到基线: found=%v err=%v", found, err)
	}
	fake := &fakeKernel{openHandle: 0, openErr: 87}
	res := queryWith(fake, &got, time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC))
	if res.Conclusion != ConclusionNotPresentNow || res.OpenLastErrorRaw != 87 {
		t.Fatalf("结论不符: %+v", res)
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"exit_code", "process_readings", `"exit_time_filetime_raw"`, `"exit_code"`, `"final_exit`} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("L1 结果不应包含 L2 读数相关字段 %q: %s", forbidden, data)
		}
	}
}
