package store

import (
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data", "shell.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("打开 shell 库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

func TestFiletimeRawBitsRoundTripBitExact(t *testing.T) {
	st, path := openTestStore(t)
	creations := []uint64{
		0x01DC5B8C12345679,
		0x8000000000000001,
		0xC000000000000001,
		0xFFFFFFFFFFFFFFFE,
	}
	exits := []uint64{
		0x01DC5B8C98765432,
		0xFFFFFFFFFFFFFFF9,
		0x8000000000000000,
		0xFEEDFACE00000001,
	}
	exitCodes := []uint32{7, 259, 0, math.MaxUint32}
	pids := []uint32{4321, 65535, 4294967295, 1}
	for i := range creations {
		id := "base-bits-" + string(rune('a'+i))
		err := st.AppendSpawnBaseline(SpawnBaseline{
			BaselineID: id, Work: "w", CallID: "c", JobID: "job-" + id, ShellInstanceID: "shell-inst",
			PID: pids[i], CreationFiletimeRaw: creations[i], CapturedAt: "2026-12-19T00:00:00Z", JobMemberRecorded: true,
		})
		if err != nil {
			t.Fatalf("写基线 %d 失败: %v", i, err)
		}
		rid, err := st.AppendProcessReading(ProcessReading{
			BaselineID: id, ExitCode: exitCodes[i], ExitTimeFiletimeRaw: exits[i],
			CapturedAt: "2026-12-19T00:00:01Z", Observer: "shell-inst",
		})
		if err != nil || rid <= 0 {
			t.Fatalf("写读数 %d 失败: id=%d err=%v", i, rid, err)
		}
	}

	if err := st.Close(); err != nil {
		t.Fatalf("关闭 shell 库失败: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("重开 shell 库失败: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	for i := range creations {
		id := "base-bits-" + string(rune('a'+i))
		var creationSigned, exitSigned, exitCodeSigned, pidSigned int64
		var creationType, exitType string
		err := reopened.db.QueryRow(`SELECT pid, creation_filetime_raw, typeof(creation_filetime_raw)
			FROM spawn_baselines WHERE baseline_id = ?`, id).Scan(&pidSigned, &creationSigned, &creationType)
		if err != nil {
			t.Fatalf("读回基线 %d 失败: %v", i, err)
		}
		if uint32(pidSigned) != pids[i] {
			t.Fatalf("pid 不符: got %d want %d", pidSigned, pids[i])
		}
		if uint64(creationSigned) != creations[i] {
			t.Fatalf("creation_filetime_raw 位型不符: got 0x%016x want 0x%016x", uint64(creationSigned), creations[i])
		}
		err = reopened.db.QueryRow(`SELECT exit_code, exit_time_filetime_raw, typeof(exit_time_filetime_raw)
			FROM process_readings WHERE baseline_id = ? ORDER BY id LIMIT 1`, id).Scan(&exitCodeSigned, &exitSigned, &exitType)
		if err != nil {
			t.Fatalf("读回读数 %d 失败: %v", i, err)
		}
		if uint32(exitCodeSigned) != exitCodes[i] {
			t.Fatalf("exit_code 不符: got %d want %d", exitCodeSigned, exitCodes[i])
		}
		if uint64(exitSigned) != exits[i] {
			t.Fatalf("exit_time_filetime_raw 位型不符: got 0x%016x want 0x%016x", uint64(exitSigned), exits[i])
		}
		if creationType != "integer" || exitType != "integer" {
			t.Fatalf("FILETIME 原始位型应以 SQLite INTEGER 存取，实际 creation=%q exit=%q", creationType, exitType)
		}
	}
}

func TestFiletimeSubMillisecondBitsNotRounded(t *testing.T) {
	st, _ := openTestStore(t)
	raw := uint64(0x01DC5B8C12345679)
	if raw%10000 == 0 {
		t.Fatal("测试样本应含亚毫秒位型")
	}
	if err := st.AppendSpawnBaseline(SpawnBaseline{
		BaselineID: "base-subms", JobID: "job-subms", ShellInstanceID: "inst",
		PID: 1234, CreationFiletimeRaw: raw, CapturedAt: "display-only", JobMemberRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendProcessReading(ProcessReading{
		BaselineID: "base-subms", ExitCode: 0, ExitTimeFiletimeRaw: raw + 1,
		CapturedAt: "display-only", Observer: "inst",
	}); err != nil {
		t.Fatal(err)
	}
	var gotCreation, gotExit int64
	if err := st.db.QueryRow(`SELECT creation_filetime_raw FROM spawn_baselines WHERE baseline_id = 'base-subms'`).Scan(&gotCreation); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRow(`SELECT exit_time_filetime_raw FROM process_readings WHERE baseline_id = 'base-subms'`).Scan(&gotExit); err != nil {
		t.Fatal(err)
	}
	if uint64(gotCreation) != raw || uint64(gotExit) != raw+1 {
		t.Fatalf("亚毫秒位型被改动: creation=0x%016x exit=0x%016x", uint64(gotCreation), uint64(gotExit))
	}
}

func TestAppendOnlyReadingsKeepOldRows(t *testing.T) {
	st, _ := openTestStore(t)
	if err := st.AppendSpawnBaseline(SpawnBaseline{
		BaselineID: "b1", Work: "w", CallID: "c", JobID: "job-1", ShellInstanceID: "inst",
		PID: 100, CreationFiletimeRaw: 0x01DC5B8C00000001, CapturedAt: "t0", JobMemberRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}
	id1, err := st.AppendProcessReading(ProcessReading{
		BaselineID: "b1", ExitCode: 7, ExitTimeFiletimeRaw: 0x01DC5B8C00000010, CapturedAt: "t1", Observer: "inst",
	})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.AppendProcessReading(ProcessReading{
		BaselineID: "b1", ExitCode: 259, ExitTimeFiletimeRaw: 0x01DC5B8C00000020, CapturedAt: "t2", Observer: "inst",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id2 <= id1 {
		t.Fatalf("自增主键应递增: id1=%d id2=%d", id1, id2)
	}
	var code1, raw1 int64
	if err := st.db.QueryRow(`SELECT exit_code, exit_time_filetime_raw FROM process_readings WHERE id = ?`, id1).Scan(&code1, &raw1); err != nil {
		t.Fatal(err)
	}
	if code1 != 7 || uint64(raw1) != 0x01DC5B8C00000010 {
		t.Fatalf("追加新读数后旧读数被改写: code=%d raw=0x%016x", code1, uint64(raw1))
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM process_readings WHERE baseline_id = 'b1'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应保留两条追加读数，实际 %d", n)
	}
}

func TestRejectInvalidRows(t *testing.T) {
	st, _ := openTestStore(t)
	valid := SpawnBaseline{
		BaselineID: "b-ok", JobID: "job", ShellInstanceID: "inst",
		PID: 10, CreationFiletimeRaw: 1, CapturedAt: "t", JobMemberRecorded: true,
	}
	if err := st.AppendSpawnBaseline(valid); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		mut  func(*SpawnBaseline)
	}{
		{"缺 baseline_id", func(b *SpawnBaseline) { b.BaselineID = "" }},
		{"缺作业标识", func(b *SpawnBaseline) { b.JobID = "" }},
		{"缺 shell_instance_id", func(b *SpawnBaseline) { b.ShellInstanceID = "" }},
		{"pid 为 0", func(b *SpawnBaseline) { b.PID = 0 }},
		{"creation 为 0", func(b *SpawnBaseline) { b.CreationFiletimeRaw = 0 }},
		{"缺 captured_at", func(b *SpawnBaseline) { b.CapturedAt = "" }},
		{"未确认入 Job", func(b *SpawnBaseline) { b.JobMemberRecorded = false }},
	}
	for _, tc := range cases {
		b := valid
		b.BaselineID = "bad-" + tc.name
		tc.mut(&b)
		if err := st.AppendSpawnBaseline(b); err == nil {
			t.Fatalf("%s 应被拒绝", tc.name)
		}
	}
	if err := st.AppendSpawnBaseline(valid); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("重复 baseline_id 应被主键拒绝，实际 err=%v", err)
	}
	if _, err := st.AppendProcessReading(ProcessReading{
		BaselineID: "b-ok", ExitCode: 0, ExitTimeFiletimeRaw: 0, CapturedAt: "t", Observer: "inst",
	}); err == nil {
		t.Fatal("未确认退出（退出时间为 0）的读数应被拒绝")
	}
	if _, err := st.AppendProcessReading(ProcessReading{
		BaselineID: "no-such-baseline", ExitCode: 0, ExitTimeFiletimeRaw: 5, CapturedAt: "t", Observer: "inst",
	}); err == nil {
		t.Fatal("基线不存在时读数应被外键拒绝")
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM process_readings`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("拒绝的读数不应落盘，实际 %d 行", n)
	}
}

func TestSchemaColumnsAndTypes(t *testing.T) {
	st, _ := openTestStore(t)
	want := map[string]map[string]bool{
		"spawn_baselines": {
			"baseline_id": true, "work": true, "call_id": true, "job_id": true, "shell_instance_id": true,
			"pid": true, "creation_filetime_raw": true, "captured_at": true, "job_member_recorded": true,
		},
		"process_readings": {
			"id": true, "baseline_id": true, "exit_code": true, "exit_time_filetime_raw": true,
			"captured_at": true, "observer": true,
		},
	}
	for table, cols := range want {
		rows, err := st.db.Query(`PRAGMA table_info(` + table + `)`)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for rows.Next() {
			var cid, notnull, pk int
			var name, typ string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
				t.Fatal(err)
			}
			got[name] = true
			if name == "creation_filetime_raw" || name == "exit_time_filetime_raw" || name == "pid" || name == "exit_code" {
				if typ != "INTEGER" {
					t.Fatalf("%s.%s 应为 INTEGER，实际 %q", table, name, typ)
				}
			}
		}
		_ = rows.Close()
		for col := range cols {
			if !got[col] {
				t.Fatalf("表 %s 缺列 %s，实际列=%v", table, col, got)
			}
		}
	}
	if err := st.AppendSpawnBaseline(SpawnBaseline{
		BaselineID: "b-check", JobID: "job-check", ShellInstanceID: "inst",
		PID: 5, CreationFiletimeRaw: 1, CapturedAt: "t", JobMemberRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE spawn_baselines SET job_member_recorded = 0 WHERE baseline_id = 'b-check'`); err == nil {
		t.Fatal("job_member_recorded=0 应被 CHECK 拒绝")
	}
}
