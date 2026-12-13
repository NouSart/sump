package store

import (
	"testing"
	"time"
)

// seedConversation 建一条会话行，并给它铺上各表里以会话号为键 / 外键的数据，
// 用来验证改名时这些行都跟着走，而不是只改主表。
func seedConversation(t *testing.T, s *Store, id, entry string, withRows bool) {
	t.Helper()
	if err := s.EnsureConversation(id, "", entry); err != nil {
		t.Fatalf("建会话 %s（entry=%s）失败: %v", id, entry, err)
	}
	if !withRows {
		return
	}
	now := time.Now().Format(time.RFC3339Nano)
	stmts := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO messages(conversation_id, role, content, created_at) VALUES(?,?,?,?)`, []any{id, "user", "旧消息", now}},
		{`INSERT INTO tasks(id, conversation_id, name, status, created_at, updated_at) VALUES(?,?,?,?,?,?)`, []any{"task-" + id, id, "旧任务", "done", now, now}},
		{`INSERT INTO memory_staging(conversation_id, content, created_at, updated_at) VALUES(?,?,?,?)`, []any{id, "待提炼", now, now}},
		{`INSERT INTO seq_counters(conversation_id, last_seq) VALUES(?,?)`, []any{id, 7}},
	}
	for _, st := range stmts {
		if _, err := s.db.Exec(st.query, st.args...); err != nil {
			t.Fatalf("给会话 %s 铺数据（%s）失败: %v", id, st.query, err)
		}
	}
}

func countRows(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("计数失败（%s）: %v", query, err)
	}
	return n
}

// TestMigrateLegacyPortal 覆盖默认会话号改名：
//   - 旧默认会话在 conversations / messages / tasks / memory_staging / seq_counters
//     里的行都改到新会话号下（不然改名后的会话看起来是空的）；
//   - 其余 web: 前缀会话不改名，只订正 entry；qq: 的行原样不动；
//   - 没有匹配行时零写入，再次启动（第二次调用）不重复处理。
func TestMigrateLegacyPortal(t *testing.T) {
	s := openTestStore(t)
	seedConversation(t, s, LegacyPortalConversationID, LegacyPortalEntry, true)
	seedConversation(t, s, "web:private:owner-old", LegacyPortalEntry, false)
	seedConversation(t, s, "qq:private:42", "qq", true)
	seedConversation(t, s, "frontend:already", PortalEntry, false)

	mig, err := s.MigrateLegacyPortal()
	if err != nil {
		t.Fatalf("门户会话迁移失败: %v", err)
	}
	if mig.Conflict || !mig.Renamed {
		t.Fatalf("应改名、不冲突，实际 %+v", mig)
	}
	want := PortalMigrationRows{Conversations: 1, Messages: 1, Tasks: 1, MemoryStaging: 1, SeqCounters: 1}
	if mig.Rows != want {
		t.Fatalf("逐表改名行数 = %+v，want %+v", mig.Rows, want)
	}
	if mig.EntryFixed != 2 {
		t.Fatalf("应订正 2 条 entry=%q 的会话（默认会话 + 旧后缀会话），实际 %d 条", LegacyPortalEntry, mig.EntryFixed)
	}

	// 主表：旧号没了，新号有且 entry=frontend。
	if n := countRows(t, s, `SELECT COUNT(*) FROM conversations WHERE id=?`, LegacyPortalConversationID); n != 0 {
		t.Fatalf("旧默认会话号 %s 应已不存在，实际 %d 行", LegacyPortalConversationID, n)
	}
	conv, err := s.ConversationByID(PortalConversationID)
	if err != nil {
		t.Fatalf("读改名后的默认会话失败: %v", err)
	}
	if conv.Entry != PortalEntry {
		t.Fatalf("改名后默认会话 entry = %q，want %q", conv.Entry, PortalEntry)
	}

	// 引用表：消息 / 任务 / 待提炼 / 序号都跟着到新会话号下。
	if n := countRows(t, s, `SELECT COUNT(*) FROM messages WHERE conversation_id=?`, PortalConversationID); n != 1 {
		t.Fatalf("messages 应跟到新会话号下，实际 %d 行", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM tasks WHERE conversation_id=?`, PortalConversationID); n != 1 {
		t.Fatalf("tasks 应跟到新会话号下，实际 %d 行", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM memory_staging WHERE conversation_id=?`, PortalConversationID); n != 1 {
		t.Fatalf("memory_staging 应跟到新会话号下，实际 %d 行", n)
	}
	if got := countRows(t, s, `SELECT last_seq FROM seq_counters WHERE conversation_id=?`, PortalConversationID); got != 7 {
		t.Fatalf("seq_counters 应跟到新会话号下且保留旧值，实际 last_seq=%d", got)
	}
	for _, table := range []string{"messages", "tasks", "memory_staging", "seq_counters"} {
		if n := countRows(t, s, `SELECT COUNT(*) FROM `+table+` WHERE conversation_id=?`, LegacyPortalConversationID); n != 0 {
			t.Fatalf("%s 里还留着旧默认会话号 %d 行", table, n)
		}
	}

	// 其余 web: 前缀会话：只订正 entry，id 不变。
	old, err := s.ConversationByID("web:private:owner-old")
	if err != nil {
		t.Fatalf("读 web: 后缀会话失败: %v", err)
	}
	if old.Entry != PortalEntry {
		t.Fatalf("web: 后缀会话 entry = %q，want %q", old.Entry, PortalEntry)
	}
	// qq: 的行原样不动（会话行与它的消息都在）。
	if n := countRows(t, s, `SELECT COUNT(*) FROM conversations WHERE id='qq:private:42' AND entry='qq'`); n != 1 {
		t.Fatalf("qq 会话应原样保留，实际 %d 行", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM messages WHERE conversation_id='qq:private:42'`); n != 1 {
		t.Fatalf("qq 会话的消息不该动，实际 %d 行", n)
	}

	// 第二次启动：已经没有旧默认会话号 / 旧 entry，必须零写入。
	mig, err = s.MigrateLegacyPortal()
	if err != nil {
		t.Fatalf("重复迁移失败: %v", err)
	}
	if mig.Renamed || mig.Conflict || mig.EntryFixed != 0 || mig.Rows.Total() != 0 {
		t.Fatalf("重复迁移应零写入，实际 %+v", mig)
	}
}

// TestMigrateLegacyPortalConflict 覆盖新旧默认会话号同时存在的分支：
// 不覆盖、不改名，保留两条，只把旧的 entry 订正为 frontend；各自的消息不动。
func TestMigrateLegacyPortalConflict(t *testing.T) {
	s := openTestStore(t)
	seedConversation(t, s, LegacyPortalConversationID, LegacyPortalEntry, true)
	seedConversation(t, s, PortalConversationID, PortalEntry, true)

	mig, err := s.MigrateLegacyPortal()
	if err != nil {
		t.Fatalf("门户会话迁移失败: %v", err)
	}
	if !mig.Conflict || mig.Renamed || mig.Rows.Total() != 0 {
		t.Fatalf("新旧并存时应只报冲突、不改名，实际 %+v", mig)
	}
	if mig.EntryFixed != 1 {
		t.Fatalf("应只订正旧默认会话的 entry，实际 %d 条", mig.EntryFixed)
	}
	for _, id := range []string{LegacyPortalConversationID, PortalConversationID} {
		if n := countRows(t, s, `SELECT COUNT(*) FROM conversations WHERE id=? AND entry=?`, id, PortalEntry); n != 1 {
			t.Fatalf("会话 %s 应以 entry=frontend 保留，实际 %d 行", id, n)
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM messages WHERE conversation_id=?`, id); n != 1 {
			t.Fatalf("会话 %s 的消息不该被合并，实际 %d 行", id, n)
		}
	}

	// 冲突分支同样幂等：再次启动仍是冲突、零改名、零订正。
	mig, err = s.MigrateLegacyPortal()
	if err != nil {
		t.Fatalf("重复迁移失败: %v", err)
	}
	if !mig.Conflict || mig.Renamed || mig.Rows.Total() != 0 || mig.EntryFixed != 0 {
		t.Fatalf("重复迁移应只报冲突，实际 %+v", mig)
	}
}
