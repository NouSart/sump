// 跨服务 e2e 用的线载荷最小本地投影。
//
// 这些类型原先住在 protocol 包里，现在已迁回各自的服务（session / experience），
// 而规则不允许测试夹具新增对业务服务模块的依赖——所以这里按**线协议**各定义一份
// 只含本模块用例真正会读的字段的最小结构体，由 protocol.DecodeRaw 解码。
// 字段名、类型与 msgpack 标签必须与线上定义一致；线上形状以名册 methods 上的
// Schema 为准，这里只是消费侧投影，不是契约本身。
package tests

import "github.com/NouSart/sump/protocol"

// ---------- experience.lineheads（线头列表） ----------

// lineHeadsPayloadMini 是 lineheads 的请求载荷。
type lineHeadsPayloadMini struct {
	Query string `msgpack:"query"`
	Limit int    `msgpack:"limit,omitempty"`
}

// lineHeadViewMini 是一条线头：一行代表句 + 条数 + 来自哪个任务。
type lineHeadViewMini struct {
	NodeID  string   `msgpack:"node_id"`
	Text    string   `msgpack:"text"`
	Count   int      `msgpack:"count"`
	Score   float64  `msgpack:"score"`
	TaskID  string   `msgpack:"task_id,omitempty"`
	Members []string `msgpack:"members,omitempty"`
}

// lineHeadsResultMini 是线头列表。
type lineHeadsResultMini struct {
	Heads []lineHeadViewMini `msgpack:"heads"`
}

// ---------- session.conversation_list（会话清单） ----------

// conversationMini 是一个会话的元信息（只取本模块断言会用到的列）。
type conversationMini struct {
	ID        string `msgpack:"id"`
	Title     string `msgpack:"title,omitempty"`
	Entry     string `msgpack:"entry,omitempty"`
	Status    string `msgpack:"status"`
	CreatedAt string `msgpack:"created_at"`
	UpdatedAt string `msgpack:"updated_at"`
}

// conversationListPayloadMini 是 conversation_list 的请求载荷。
type conversationListPayloadMini struct {
	Limit           int  `msgpack:"limit,omitempty"`
	IncludeArchived bool `msgpack:"include_archived,omitempty"`
}

// conversationListResultMini 是会话清单。
type conversationListResultMini struct {
	Conversations []conversationMini `msgpack:"conversations"`
}

// ---------- experience.dig / experience.prune ----------

// digResultMini 是 dig 的回执（只取本模块断言会用到的字段）。
type digResultMini struct {
	EntryID string `msgpack:"entry_id,omitempty"`
	Content string `msgpack:"content"`
}

// pruneResultMini 是维护结果的计数。
type pruneResultMini struct {
	Entries int `msgpack:"entries"`
}

// ---------- session.history（会话记录） ----------

// historyEntryMini 是一条落库记录（只取本模块断言会用到的字段）。
type historyEntryMini struct {
	Content string `msgpack:"content"`
}

// historyResultMini 是 history 的回执：按时间正序。
type historyResultMini struct {
	Messages []historyEntryMini `msgpack:"messages"`
}

// ---------- shell.report_result 的 data ----------

// shellEventDataMini 是 shell 补报的结构化补充（本模块只断言拒绝原因）。
type shellEventDataMini struct {
	Error string `msgpack:"error,omitempty"`
}

// ---------- experience.shared_sessions（共享目录） ----------

// sharedSessionsResultMini 是 shared_sessions 回执的最小本地投影（本模块只断言空 / 非空）。
type sharedSessionsResultMini struct {
	Sessions []map[string]any `msgpack:"sessions"`
}

// ---------- experience.payloads 本地最小投影 ----------
// 字段名、类型与 msgpack 标签照抄 src/experience/payloads/payloads.go。

// rememberPayloadMini 是 remember 的请求载荷。
type rememberPayloadMini struct {
	Kind           string  `msgpack:"kind"`
	Content        string  `msgpack:"content"`
	Priority       int     `msgpack:"priority,omitempty"`
	Salience       float64 `msgpack:"salience,omitempty"`
	ConversationID string  `msgpack:"conversation_id,omitempty"`
}

// rememberResultMini 是 remember 的回执。
type rememberResultMini struct {
	ID      int64 `msgpack:"id"`
	Created bool  `msgpack:"created"`
}

// forgetPayloadMini 是 forget 的请求载荷。
type forgetPayloadMini struct {
	ID int64 `msgpack:"id"`
}

// sharedSessionsPayloadMini 是 shared_sessions 的请求载荷。
type sharedSessionsPayloadMini struct {
	Limit   int    `msgpack:"limit,omitempty"`
	Exclude string `msgpack:"exclude,omitempty"`
	Query   string `msgpack:"query,omitempty"`
}

// sharedTaskViewMini 是共享目录里的一条任务摘要。
type sharedTaskViewMini struct {
	Title        string   `msgpack:"title,omitempty"`
	Goal         string   `msgpack:"goal,omitempty"`
	Outcome      string   `msgpack:"outcome,omitempty"`
	Capabilities []string `msgpack:"capabilities,omitempty"`
	CreatedAt    string   `msgpack:"created_at,omitempty"`
}

// sharedSessionViewMini 是共享目录里的一条会话视图。
type sharedSessionViewMini struct {
	SessionID string               `msgpack:"session_id,omitempty"`
	Entry     string               `msgpack:"entry,omitempty"`
	Title     string               `msgpack:"title,omitempty"`
	Tasks     []sharedTaskViewMini `msgpack:"tasks,omitempty"`
	UpdatedAt string               `msgpack:"updated_at,omitempty"`
}

// sharedSessionsFullResult 是 shared_sessions 的完整回执（与线上形状一致）。
type sharedSessionsFullResult struct {
	Sessions []sharedSessionViewMini `msgpack:"sessions"`
}

// sharedForgetPayloadMini 是 shared_forget 的请求载荷。
type sharedForgetPayloadMini struct {
	SessionID string `msgpack:"session_id,omitempty"`
	TaskID    string `msgpack:"task_id,omitempty"`
}

// digPayloadMini 是 dig 的请求载荷。
type digPayloadMini struct {
	EntryID string `msgpack:"entry_id,omitempty"`
	NodeID  string `msgpack:"node_id,omitempty"`
	Limit   int    `msgpack:"limit,omitempty"`
}

// lineHeadsPayloadMiniFull 是 lineheads 的请求载荷（与线上形状一致）。
type lineHeadsPayloadMiniFull struct {
	Query string `msgpack:"query"`
	Limit int    `msgpack:"limit,omitempty"`
}

// ---------- session.payloads 本地最小投影 ----------
// 字段名、类型与 msgpack 标签照抄 src/session/payloads/payloads.go。

// conversationMiniFull 是 session 会话元信息（含全部字段）。
type conversationMiniFull struct {
	ID        string `msgpack:"id"`
	Title     string `msgpack:"title,omitempty"`
	Entry     string `msgpack:"entry,omitempty"`
	Status    string `msgpack:"status"`
	CreatedAt string `msgpack:"created_at"`
	UpdatedAt string `msgpack:"updated_at"`
}

// conversationResultMiniLocal 是 conversation_open / conversation_rename / conversation_archive 的回执。
type conversationResultMiniLocal struct {
	Conversation conversationMiniFull `msgpack:"conversation"`
}

// conversationRenamePayloadMini 是 conversation_rename 的请求载荷。
type conversationRenamePayloadMini struct {
	ID    string `msgpack:"id"`
	Title string `msgpack:"title"`
}

// conversationArchivePayloadMini 是 conversation_archive 的请求载荷。
type conversationArchivePayloadMini struct {
	ID       string `msgpack:"id"`
	Archived bool   `msgpack:"archived"`
}

// historyPayloadMini 是 history 的请求载荷。
type historyPayloadMini struct {
	ConversationID string `msgpack:"conversation_id"`
	Limit          int    `msgpack:"limit,omitempty"`
	AfterSeq       int64  `msgpack:"after_seq,omitempty"`
	TaskID         string `msgpack:"task_id,omitempty"`
	AllTasks       bool   `msgpack:"all_tasks,omitempty"`
}

// historyEntryMiniFull 是一条落库记录（含全部字段）。
type historyEntryMiniFull struct {
	ID      int64  `msgpack:"id"`
	Seq     int64  `msgpack:"seq,omitempty"`
	Role    string `msgpack:"role"`
	Kind    string `msgpack:"kind,omitempty"`
	Content string `msgpack:"content"`
	Meta    string `msgpack:"meta,omitempty"`
	At      string `msgpack:"at"`
	TaskID  string `msgpack:"task_id,omitempty"`
}

// historyResultMiniFull 是 history 的回执。
type historyResultMiniFull struct {
	ConversationID string                 `msgpack:"conversation_id"`
	Messages       []historyEntryMiniFull `msgpack:"messages"`
}

// conversationListPayloadMiniFull 是 conversation_list 的请求载荷。
type conversationListPayloadMiniFull struct {
	Limit           int  `msgpack:"limit,omitempty"`
	IncludeArchived bool `msgpack:"include_archived,omitempty"`
}

// conversationListResultMiniFull 是 conversation_list 的回执。
type conversationListResultMiniFull struct {
	Conversations []conversationMiniFull `msgpack:"conversations"`
}

// taskCurrentPayloadMini 是 task_current 的请求载荷。
type taskCurrentPayloadMini struct {
	ConversationID string `msgpack:"conversation_id"`
}

// taskOpenPayloadMini 是 task_open 的请求载荷。
type taskOpenPayloadMini struct {
	ConversationID string `msgpack:"conversation_id"`
	Name           string `msgpack:"name"`
}

// taskListPayloadMini 是 task_list 的请求载荷。
type taskListPayloadMini struct {
	ConversationID string `msgpack:"conversation_id"`
	Limit          int    `msgpack:"limit,omitempty"`
}

// taskResumePayloadMini 是 task_resume 的请求载荷。
type taskResumePayloadMini struct {
	TaskID string `msgpack:"task_id"`
}

// taskResumeResultMini 是 task_resume 的回执。
type taskResumeResultMini struct {
	Task     protocol.Task          `msgpack:"task"`
	Messages []historyEntryMiniFull `msgpack:"messages"`
}

// taskResultMini 是 task_current / task_rename / task_finish 等方法的回执。
type taskResultMini struct {
	Task *protocol.Task `msgpack:"task,omitempty"`
}

// taskListResultMini 是 task_list 的回执。
type taskListResultMini struct {
	Tasks []protocol.Task `msgpack:"tasks"`
}
