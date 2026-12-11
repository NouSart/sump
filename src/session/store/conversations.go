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

// 门户入口名对齐（一次性订正存量数据）：门户注册到名册的服务名是 frontend，
// 但旧版门户把会话的 entry 写死成 "web"。读接口按「会话 entry == 调用方帧头 from.id」
// 做入口隔离，不订正的话这些历史会话在门户里读不到。表结构不变，只改这一列的值。
const (
	// PortalEntry 是门户（frontend）的服务名，也是它建会话时写的 entry。
	PortalEntry = "frontend"
	// LegacyPortalEntry 是入口名对齐之前门户写死的旧值。
	LegacyPortalEntry = "web"
)

// MigrateLegacyPortalEntry 把遗留的 entry="web" 会话行订正为 "frontend"。
// 幂等：没有匹配行时不做任何写入、返回 0；再次调用也不会重复处理。
func (s *Store) MigrateLegacyPortalEntry() (int64, error) {
	res, err := s.db.Exec(`UPDATE conversations SET entry=? WHERE entry=?`, PortalEntry, LegacyPortalEntry)
	if err != nil {
		return 0, fmt.Errorf("订正遗留会话入口 %q → %q: %w", LegacyPortalEntry, PortalEntry, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("统计遗留会话入口 %q → %q: %w", LegacyPortalEntry, PortalEntry, err)
	}
	return n, nil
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
