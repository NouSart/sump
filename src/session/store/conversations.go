package store

// 会话表：把"会话"从散落在 messages/tasks 里的一个字符串，变成有身份的一行。
//
// 为什么要这张表：没有它，历史记录页只能靠 `GROUP BY conversation_id` 现凑一个列表——
// 起不了名、分不出入口、收不进归档，多会话也就无从谈起。它**只存元信息**：
// 消息数、任务数、最后一条说什么，全部现算（冗余字段迟早和真相打架）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/session/payloads"
)

const (
	// ConversationActive 是正常可用的会话；ConversationArchived 是收起来的（不进默认列表）。
	// 归档**不是只读**：写入那条边界写在 Record 的注释里。
	ConversationActive   = "active"
	ConversationArchived = "archived"

	// conversationTouchInterval 是 updated_at 的最小刷新间隔：每条消息都写一次 updated_at
	// 会让热路径多一次写（同一毫秒内尤其浪费）；差这么点时间，列表排序看不出区别。
	conversationTouchInterval = 30 * time.Second
)

// ErrConversationNotFound 表示 conversations 行不存在（鉴权层用它区分「冷启动空会话」
// 与「读库失败」：migrate 保证存量消息 / 任务必有会话行，缺行即无数据）。
var ErrConversationNotFound = errors.New("会话不存在")

// 门户命名空间统一（一次性迁移存量数据）：门户注册到名册的服务名是 frontend，会话号前缀
// 必须等于调用方的服务名（session 按前缀授权新会话）。旧版门户把入口写死成 "web"、默认会话号
// 也写死成 "web:private:owner"，于是已有会话订正 entry 后能读，却开不出新的默认会话。
// 这里一次事务里做两件事：把旧默认会话号改名成新的，并把遗留 entry="web" 订正为 "frontend"。
// 表结构不变，只改值；幂等：没有匹配行时零写入。
const (
	// PortalEntry 是门户（frontend）的服务名，也是它建会话时写的 entry。
	PortalEntry = "frontend"
	// LegacyPortalEntry 是入口名对齐之前门户写死的旧值。
	LegacyPortalEntry = "web"

	// PortalConversationID 是门户的默认会话号（命名空间 = 服务名）。
	PortalConversationID = PortalEntry + ":private:owner"
	// LegacyPortalConversationID 是旧版门户写死的默认会话号。
	LegacyPortalConversationID = LegacyPortalEntry + ":private:owner"
)

// PortalMigration 是一次门户命名空间迁移的结果（给启动日志与测试用）。
type PortalMigration struct {
	// Renamed 为 true 表示默认会话号已由旧值改成新值（Rows 记录各表改了多少行）。
	Renamed bool
	// Conflict 为 true 表示新旧两个默认会话号同时存在：不改名（保留两条），只订正 entry。
	Conflict bool
	// Rows 是改名在各表里影响的行数。
	Rows PortalMigrationRows
	// EntryFixed 是 entry 由 "web" 订正为 "frontend" 的会话数。
	EntryFixed int64
}

// PortalMigrationRows 是会话号改名逐表影响的行数。
type PortalMigrationRows struct {
	Conversations int64 // conversations.id
	Messages      int64 // messages.conversation_id
	Tasks         int64 // tasks.conversation_id
	MemoryStaging int64 // memory_staging.conversation_id
	SeqCounters   int64 // seq_counters.conversation_id
}

// Total 返回改名总共影响的行数。
func (r PortalMigrationRows) Total() int64 {
	return r.Conversations + r.Messages + r.Tasks + r.MemoryStaging + r.SeqCounters
}

// MigrateLegacyPortal 把旧门户的默认会话号改成新值，并订正遗留的 entry="web"。
//
// 规则：
//   - 旧默认会话号存在、新默认会话号不存在：在**同一个事务**里把 conversations.id 以及
//     messages / tasks / memory_staging / seq_counters 的 conversation_id 逐表改名；
//   - 新旧两个默认会话号同时存在：不覆盖、不改名，保留两条，只把旧的 entry 订正为 frontend
//     （调用方据此写日志说明存在新旧两个默认会话）；
//   - 其余 web: 前缀的会话：不改名，只沿用 entry 订正。
//
// 幂等：没有匹配行时不做任何写入；再次调用不会重复处理。
func (s *Store) MigrateLegacyPortal() (PortalMigration, error) {
	var out PortalMigration
	tx, err := s.db.Begin()
	if err != nil {
		return out, fmt.Errorf("开始门户会话迁移事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var hasOld, hasNew int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM conversations WHERE id=?`, LegacyPortalConversationID).Scan(&hasOld); err != nil {
		return out, fmt.Errorf("查旧默认会话 %q: %w", LegacyPortalConversationID, err)
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM conversations WHERE id=?`, PortalConversationID).Scan(&hasNew); err != nil {
		return out, fmt.Errorf("查新默认会话 %q: %w", PortalConversationID, err)
	}
	if hasOld > 0 && hasNew > 0 {
		out.Conflict = true
	} else if err := renamePortalConversation(tx, &out.Rows); err != nil {
		return out, err
	} else {
		out.Renamed = out.Rows.Total() > 0
	}

	res, err := tx.Exec(`UPDATE conversations SET entry=? WHERE entry=?`, PortalEntry, LegacyPortalEntry)
	if err != nil {
		return out, fmt.Errorf("订正遗留会话入口 %q → %q: %w", LegacyPortalEntry, PortalEntry, err)
	}
	if out.EntryFixed, err = res.RowsAffected(); err != nil {
		return out, fmt.Errorf("统计遗留会话入口 %q → %q: %w", LegacyPortalEntry, PortalEntry, err)
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("提交门户会话迁移: %w", err)
	}
	return out, nil
}

// renamePortalConversation 在事务里把旧默认会话号逐表改成新值。
// 表清单来自建表语句（store.go / schema_v2.go）：以会话号为键或外键的都要跟上，
// 否则消息、任务会留在旧会话号下面，改名后的会话看起来是空的。
func renamePortalConversation(tx *sql.Tx, rows *PortalMigrationRows) error {
	for _, step := range []struct {
		table  string
		column string
		n      *int64
	}{
		{"conversations", "id", &rows.Conversations},
		{"messages", "conversation_id", &rows.Messages},
		{"tasks", "conversation_id", &rows.Tasks},
		{"memory_staging", "conversation_id", &rows.MemoryStaging},
		{"seq_counters", "conversation_id", &rows.SeqCounters},
	} {
		res, err := tx.Exec(
			"UPDATE "+step.table+" SET "+step.column+"=? WHERE "+step.column+"=?",
			PortalConversationID, LegacyPortalConversationID,
		)
		if err != nil {
			return fmt.Errorf("默认会话改名 %s.%s: %w", step.table, step.column, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("统计默认会话改名 %s.%s: %w", step.table, step.column, err)
		}
		*step.n = n
	}
	return nil
}

// EnsureConversation 保证会话存在（幂等），并记下它的入口。
//
// 显式建会话（带名字 / 入口）走这里；`Record` 落库时也会顺带幂等建行（见 touchConversation），
// 所以列表里不会出现有消息却没有会话的孤儿。title 非空且当前为空时填上（不覆盖已有的名字——
// 起名是件明确的事，不能靠"顺带"）。
func (s *Store) EnsureConversation(id, title, entry string) error {
	if id == "" {
		return errors.New("会话 id 不能为空")
	}
	now := time.Now().Format(time.RFC3339Nano)
	_, err := s.db.Exec(
		`INSERT INTO conversations(id, title, entry, status, created_at, updated_at)
		 VALUES(?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		   title = CASE WHEN conversations.title = '' THEN excluded.title ELSE conversations.title END,
		   entry = CASE WHEN conversations.entry = '' THEN excluded.entry ELSE conversations.entry END`,
		id, title, entry, ConversationActive, now, now,
	)
	return err
}

// execer 是库句柄与事务句柄的公共子集：同一段 SQL 必须能在两种句柄上跑，
// 否则「v2 原子落库」只能复制一份老写入逻辑，两份就迟早不一致。
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// touchConversation 把会话的 updated_at 推到此刻（不存在就先建）。
// 由 Record 在**真正写入一条记录之后**调用：只有落库成功才算"活跃"。
func (s *Store) touchConversation(id string) error {
	return touchConversationVia(context.Background(), s.db, id, time.Now())
}

// touchConversationVia 是 touchConversation 的实现，ex 可以是库句柄或事务句柄。
// v2 的原子落库（RecordV2Atomic）必须传事务句柄：会话活跃时间与消息同进同退，
// 不允许出现「消息回滚了、会话却标记成刚活跃过」。
func touchConversationVia(ctx context.Context, ex execer, id string, now time.Time) error {
	stamp := now.Format(time.RFC3339Nano)
	// 先看它是不是刚活跃过（省一次写）；查不到才 insert，查到且够旧才 update。
	var last string
	err := ex.QueryRowContext(ctx, `SELECT updated_at FROM conversations WHERE id=?`, id).Scan(&last)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// 查询与插入之间可能被另一个写入方抢先建会话：用幂等插入收尾，
		// 不能把「并发首次写同一会话」变成唯一约束错误（Record 的消息此时已经落库了）。
		_, err = ex.ExecContext(ctx,
			`INSERT INTO conversations(id, title, entry, status, created_at, updated_at) VALUES(?,?,?,?,?,?)
			 ON CONFLICT(id) DO NOTHING`,
			id, "", "", ConversationActive, stamp, stamp,
		)
		return err
	case err != nil:
		return err
	}
	if t, perr := time.Parse(time.RFC3339Nano, last); perr == nil && now.Sub(t) < conversationTouchInterval {
		return nil
	}
	_, err = ex.ExecContext(ctx, `UPDATE conversations SET updated_at=? WHERE id=?`, stamp, id)
	return err
}

// ListConversations 列出会话（按最近活跃排序）。零会话时返回空切片，不是 nil。
// all 为 true 时（owner/runtime）返回全部会话；否则只返回 entry 匹配 entryFilter 的会话。
func (s *Store) ListConversations(limit int, includeArchived bool, all bool, entryFilter string) ([]payloads.Conversation, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var q string
	var args []any
	if all {
		q = `SELECT id, title, entry, status, created_at, updated_at FROM conversations`
		if !includeArchived {
			q += ` WHERE status = 'active'`
		}
		q += ` ORDER BY updated_at DESC LIMIT ?`
		args = append(args, limit)
	} else {
		q = `SELECT id, title, entry, status, created_at, updated_at FROM conversations WHERE entry = ?`
		args = append(args, entryFilter)
		if !includeArchived {
			q += ` AND status = 'active'`
		}
		q += ` ORDER BY updated_at DESC LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []payloads.Conversation{}
	for rows.Next() {
		var c payloads.Conversation
		if err := rows.Scan(&c.ID, &c.Title, &c.Entry, &c.Status, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListConversationsForActor 列出「该身份能看的会话」（按最近活跃排序）：
//   - 身份就是会话的 entry（门户自己的房间）；
//   - 或该会话里某个 work 的 agent / owner / entry 就是该身份（work 沿 works.task →
//     tasks.conversation_id 归属会话）。
//
// 不再有「owner / runtime 看全部」的旁路（第四步 B4）：可见性只来自账本事实。
func (s *Store) ListConversationsForActor(limit int, includeArchived bool, actor string) ([]payloads.Conversation, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	q := `SELECT id, title, entry, status, created_at, updated_at FROM conversations c
		WHERE (c.entry = ? OR EXISTS (
			SELECT 1 FROM works w JOIN tasks t ON t.id = w.task
			WHERE t.conversation_id = c.id
			  AND (w.agent_id = ? OR w.owner_id = ? OR w.entry_id = ?)))`
	args := []any{actor, actor, actor, actor}
	if !includeArchived {
		q += ` AND status = 'active'`
	}
	q += ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []payloads.Conversation{}
	for rows.Next() {
		var c payloads.Conversation
		if err := rows.Scan(&c.ID, &c.Title, &c.Entry, &c.Status, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// WorkMemberOfConversation 判断身份是否是该会话里某个 work 的 agent / owner / entry
// （work 沿 works.task → tasks.conversation_id 归属会话）。会话 / 任务域的第二条归属口径。
func (s *Store) WorkMemberOfConversation(ctx context.Context, conversationID, actor string) (bool, error) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM works w JOIN tasks t ON t.id = w.task
		 WHERE t.conversation_id = ? AND (w.agent_id = ? OR w.owner_id = ? OR w.entry_id = ?) LIMIT 1`,
		conversationID, actor, actor, actor).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("按会话查 work 成员: %w", err)
	}
	return true, nil
}

// ConversationByID 取一个会话（不存在时报错——调用方给错了 id，别悄悄造一个）。
func (s *Store) ConversationByID(id string) (payloads.Conversation, error) {
	var c payloads.Conversation
	err := s.db.QueryRow(
		`SELECT id, title, entry, status, created_at, updated_at FROM conversations WHERE id=?`, id,
	).Scan(&c.ID, &c.Title, &c.Entry, &c.Status, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return c, fmt.Errorf("%w: %q", ErrConversationNotFound, id)
	}
	return c, err
}

// SetConversationStatus 归档 / 取消归档（只把它移出 / 放回默认列表，不拦写入）。
func (s *Store) SetConversationStatus(id string, archived bool) (payloads.Conversation, error) {
	status := ConversationActive
	if archived {
		status = ConversationArchived
	}
	res, err := s.db.Exec(`UPDATE conversations SET status=? WHERE id=?`, status, id)
	if err != nil {
		return payloads.Conversation{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return payloads.Conversation{}, fmt.Errorf("会话 %q 不存在", id)
	}
	return s.ConversationByID(id)
}

// RenameConversation 改会话名（空串 = 清掉名字）。会话不存在时报错。
func (s *Store) RenameConversation(id, title string) (payloads.Conversation, error) {
	res, err := s.db.Exec(`UPDATE conversations SET title=? WHERE id=?`, title, id)
	if err != nil {
		return payloads.Conversation{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return payloads.Conversation{}, fmt.Errorf("会话 %q 不存在", id)
	}
	return s.ConversationByID(id)
}
