// 跨服务 e2e 用的线载荷最小本地投影。
//
// 这些类型原先住在 protocol 包里，现在已迁回各自的服务（memory / experience），
// 而规则不允许测试夹具新增对业务服务模块的依赖——所以这里按**线协议**各定义一份
// 只含本模块用例真正会读的字段的最小结构体，由 protocol.DecodeRaw 解码。
// 字段名、类型与 msgpack 标签必须与线上定义一致；线上形状以名册 methods 上的
// Schema 为准，这里只是消费侧投影，不是契约本身。
package tests

// ---------- memory.lineheads（experience 的线头列表） ----------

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

// ---------- memory.conversation_list（会话清单） ----------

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

// ---------- memory.dig / memory.prune ----------

// digResultMini 是 dig 的回执（只取本模块断言会用到的字段）。
type digResultMini struct {
	EntryID string `msgpack:"entry_id,omitempty"`
	Content string `msgpack:"content"`
}

// pruneResultMini 是维护结果的计数。
type pruneResultMini struct {
	Entries int `msgpack:"entries"`
}

// ---------- memory.history（会话记录） ----------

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

// ---------- memory.shared_sessions（共享目录） ----------

// sharedSessionsResultMini 是 shared_sessions 回执的最小本地投影（本模块只断言空 / 非空）。
type sharedSessionsResultMini struct {
	Sessions []map[string]any `msgpack:"sessions"`
}
