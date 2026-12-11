package store

import "testing"

// TestMigrateLegacyPortalEntry：门户入口名对齐的一次性订正。
// 只改 entry="web" 的行（其余入口如 qq 原样），没有匹配行时零写入，
// 再次启动（第二次调用）不会重复处理。
func TestMigrateLegacyPortalEntry(t *testing.T) {
	s := openTestStore(t)
	for _, c := range []struct{ id, entry string }{
		{"web:private:owner", LegacyPortalEntry},
		{"web:private:owner-old", LegacyPortalEntry},
		{"qq:private:42", "qq"},
		{"frontend:already", PortalEntry},
	} {
		if err := s.EnsureConversation(c.id, "", c.entry); err != nil {
			t.Fatalf("建会话 %s（entry=%s）失败: %v", c.id, c.entry, err)
		}
	}

	n, err := s.MigrateLegacyPortalEntry()
	if err != nil {
		t.Fatalf("订正遗留入口失败: %v", err)
	}
	if n != 2 {
		t.Fatalf("应只订正 2 条 entry=%q 的会话，实际 %d 条", LegacyPortalEntry, n)
	}
	for id, want := range map[string]string{
		"web:private:owner":     PortalEntry,
		"web:private:owner-old": PortalEntry,
		"qq:private:42":         "qq",
		"frontend:already":      PortalEntry,
	} {
		got, err := s.ConversationByID(id)
		if err != nil {
			t.Fatalf("读会话 %s 失败: %v", id, err)
		}
		if got.Entry != want {
			t.Fatalf("会话 %s 的 entry = %q，want %q", id, got.Entry, want)
		}
	}

	// 第二次启动：已经没有 entry="web" 的行，必须零写入、返回 0。
	n, err = s.MigrateLegacyPortalEntry()
	if err != nil {
		t.Fatalf("重复订正失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("重复订正应处理 0 行，实际 %d 行", n)
	}
}
