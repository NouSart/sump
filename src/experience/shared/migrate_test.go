package shared

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/experience/longterm"
	"github.com/NouSart/sump/experience/memnet"
)

// openLegacyMemoryDB 打开一个旧版会话库文件（memory.db）的裸句柄。
//
// 迁移的输入只是一个 *sql.DB 数据源，测试不需要（也不该）import 会话服务的包：
// 这里用本模块已依赖的 modernc.org/sqlite 直接开库，表由 longterm / memnet 建。
// 红线测试的迁移用例共用这个助手。
func openLegacyMemoryDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("打开旧库 %s 失败: %v", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout=5000;"); err != nil {
		_ = db.Close()
		t.Fatalf("旧库 %s 设置 busy_timeout 失败: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestMigrateFromLegacyMemoryDB 验证旧库（共享数据与会话流水同库）能整体搬过来：
// 数据在、向量字节没坏、旧表改名 legacy_*、重复调用不再搬。
func TestMigrateFromLegacyMemoryDB(t *testing.T) {
	dir := t.TempDir()
	priv := openLegacyMemoryDB(t, filepath.Join(dir, "memory.db"))

	lt, err := longterm.Open(priv)
	if err != nil {
		t.Fatal(err)
	}
	memID, _, err := lt.Add("偏好", "配色跟随本地时间", 1, "frontend:private:owner", "agent")
	if err != nil {
		t.Fatal(err)
	}
	if err := lt.SetEmbedding(memID, []float32{1, 0, 0, 0}, "fake"); err != nil {
		t.Fatal(err)
	}
	if _, err := memnet.Open(priv, time.Now()); err != nil {
		t.Fatal(err)
	}
	// 直接写一行旧经验（Attach 需要大类向量，迁移测试不需要那份几何）。
	if _, err := priv.Exec(
		`INSERT INTO mem_entries(id, content, conversation_id, task_id, source, durability, hits, status,
		   last_hit_at, created_at, embedding, embedding_model)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		"e-legacy", "进程内计数器做 seq，重启会倒流", "frontend:private:owner", "t-legacy", "agent", "durable",
		1, "active", time.Now().Format(time.RFC3339Nano), time.Now().Format(time.RFC3339Nano),
		[]byte{0, 0, 128, 63}, "fake",
	); err != nil {
		t.Fatal(err)
	}

	sh, err := Open(filepath.Join(dir, "experience.db"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sh.Close() })

	migrated, err := sh.MigrateFrom(priv)
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	if !migrated {
		t.Fatal("首次调用应真的搬了")
	}

	entries, err := sh.Longterm.ListActive()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Content != "配色跟随本地时间" {
		t.Fatalf("长期记忆没搬过来: %+v", entries)
	}
	if len(entries[0].Embedding) == 0 {
		t.Fatal("向量字节丢了")
	}

	var notes int
	// 键是收口后的会话 id：旧库里的 `frontend:private:owner` 不得原样搬进共享库（见 redline_test.go）。
	if err := sh.DB().QueryRow(`SELECT COUNT(*) FROM mem_entries WHERE conversation_id = ?`, mustOpaque(t, "frontend:private:owner")).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != 1 {
		t.Fatalf("经验条目数 = %d", notes)
	}

	for _, name := range []string{"memories", "mem_nodes", "mem_entries", "mem_links"} {
		if ok, err := tableExists(priv, name); err != nil || ok {
			t.Fatalf("旧表 %s 应已改名（ok=%v err=%v）", name, ok, err)
		}
		if ok, err := tableExists(priv, "legacy_"+name); err != nil || !ok {
			t.Fatalf("legacy_%s 应存在（ok=%v err=%v）", name, ok, err)
		}
	}

	migrated, err = sh.MigrateFrom(priv)
	if err != nil || migrated {
		t.Fatalf("重复迁移 = %v, %v（应跳过）", migrated, err)
	}
}

// TestMigrateWithoutLegacyTables 的全新部署：只落标记，不报错。
func TestMigrateWithoutLegacyTables(t *testing.T) {
	dir := t.TempDir()
	priv := openLegacyMemoryDB(t, filepath.Join(dir, "memory.db"))
	sh, err := Open(filepath.Join(dir, "experience.db"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sh.Close() })

	migrated, err := sh.MigrateFrom(priv)
	if err != nil {
		t.Fatal(err)
	}
	if migrated {
		t.Fatal("没有旧表时不该算迁移")
	}
	if v, err := sh.metaGet(migrateKey); err != nil || v == "" {
		t.Fatalf("应留下标记（v=%q err=%v）", v, err)
	}
}

// TestMigrateFromNilSource 允许没有会话库句柄（测试 / 只跑共享库时）。
func TestMigrateFromNilSource(t *testing.T) {
	sh := openTest(t)
	migrated, err := sh.MigrateFrom(nil)
	if err != nil || migrated {
		t.Fatalf("nil 源 = %v, %v", migrated, err)
	}
}
