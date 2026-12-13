// Package payloads 是 session 服务的线载荷（会话 / 任务 / 历史记录）。
//
// 这是本服务的线载荷，契约以名册 methods 上的 Schema 为准。
package payloads

import "github.com/NouSart/sump/protocol"

// ---------- 会话（一段能起名字、能归档的上下文） ----------

// Conversation 是一个会话的元信息：历史记录页按它分行列出。
// 消息与任务是它的**内容**，这里只存"这一行怎么被列出来"——不给消息数、任务数做冗余，
// 派生数据一律现算（否则两处真相迟早对不上）。
// Title 为空 = 还没起名（界面自己回退一个占位，别在库里造假名字）。
// Entry 是入口服务名（门户 / qq / shell）：同一套记忆，进来的门不同。
// Status：active = 可在用；archived = 收起了（默认列表不显示；不拦写入，不是只读）。
type Conversation struct {
	ID        string `msgpack:"id"`
	Title     string `msgpack:"title,omitempty"`
	Entry     string `msgpack:"entry,omitempty"`
	Status    string `msgpack:"status"`
	CreatedAt string `msgpack:"created_at"`
	UpdatedAt string `msgpack:"updated_at"`
}

// ConversationListPayload 列出会话（按最近活跃排序）。
type ConversationListPayload struct {
	Limit int `msgpack:"limit,omitempty"`
	// IncludeArchived 为真时连归档的一起列（默认只列 active）。
	IncludeArchived bool `msgpack:"include_archived,omitempty"`
}

// ConversationListResult 是会话清单。
type ConversationListResult struct {
	Conversations []Conversation `msgpack:"conversations"`
}

// ConversationRenamePayload 改会话名（空标题 = 清掉名字，回到未命名）。
type ConversationRenamePayload struct {
	ID    string `msgpack:"id"`
	Title string `msgpack:"title"`
}

// ConversationResult 是单个会话查询/变更的结果。
type ConversationResult struct {
	Conversation Conversation `msgpack:"conversation"`
}

// ---------- 任务（一段有名字、有始有终的工作） ----------

// TaskCurrentPayload 取当前任务（最近活跃的 active 任务；没有就是空）。
type TaskCurrentPayload struct {
	ConversationID string `msgpack:"conversation_id"`
}

// TaskOpenPayload 新开一个任务（调用方保证此刻没有进行中的任务）。
type TaskOpenPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	Name           string `msgpack:"name"`
}

// TaskResumePayload 恢复一个未完结任务（把它顶成当前任务）。
type TaskResumePayload struct {
	TaskID string `msgpack:"task_id"`
}

// TaskListPayload 列出某会话的任务（按最近活跃排序）。
type TaskListPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	Limit          int    `msgpack:"limit,omitempty"`
}

// TaskResult 是单个任务查询/变更的结果（Task 为 nil = 没有当前任务）。
type TaskResult struct {
	Task *protocol.Task `msgpack:"task,omitempty"`
}

// TaskListResult 是任务清单。
type TaskListResult struct {
	Tasks []protocol.Task `msgpack:"tasks"`
}

// TaskResumeResult 是恢复任务的结果：任务本身 + 该任务的记录。
type TaskResumeResult struct {
	Task     protocol.Task  `msgpack:"task"`
	Messages []HistoryEntry `msgpack:"messages"`
}

// ---------- 记忆往返（完全启动链） ----------

// HistoryPayload 是 history 的 payload：向记忆服务要某会话最近的消息（供门户回填对话视图）。
// AfterSeq > 0 时只取序号更大的记录（增量拉取，避免每次全量重拉）。
// TaskID 非空时只取该任务的记录；为空时取**当前任务**（门户默认看到的那段）。
// AllTasks 为真时取整个会话（门户按任务分段展示时要的就是这一段）。
type HistoryPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	Limit          int    `msgpack:"limit,omitempty"`
	AfterSeq       int64  `msgpack:"after_seq,omitempty"`
	TaskID         string `msgpack:"task_id,omitempty"`
	AllTasks       bool   `msgpack:"all_tasks,omitempty"`
}

// HistoryEntry 是一条落库的会话记录（带落库时间，供界面按时间排序）。
type HistoryEntry struct {
	ID      int64  `msgpack:"id"`
	Seq     int64  `msgpack:"seq,omitempty"`
	Role    string `msgpack:"role"`
	Kind    string `msgpack:"kind,omitempty"`
	Content string `msgpack:"content"`
	Meta    string `msgpack:"meta,omitempty"`
	At      string `msgpack:"at"`
	TaskID  string `msgpack:"task_id,omitempty"`
}

// HistoryResult 是 history 的结果：按时间正序。
type HistoryResult struct {
	ConversationID string         `msgpack:"conversation_id"`
	Messages       []HistoryEntry `msgpack:"messages"`
}

// ---------- 会话开合（多会话用） ----------

// ConversationArchivePayload 归档 / 取消归档一个会话（归档 = 只读，不进默认列表）。
type ConversationArchivePayload struct {
	ID       string `msgpack:"id"`
	Archived bool   `msgpack:"archived"`
}
