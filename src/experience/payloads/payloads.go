// Package payloads 是 experience 服务的线载荷（长期记忆 / 经验网 / 共享目录）。
//
// 这是本服务的线载荷，契约以名册 methods 上的 Schema 为准。
package payloads

// ---------- embedding（文本 → 向量） ----------

// EmbedPayload 是 embed 的输入：一批文本；Query 标记查询侧（服务按模型建议决定是否加指令前缀）。
type EmbedPayload struct {
	Texts []string `msgpack:"texts"`
	Query bool     `msgpack:"query,omitempty"`
}

// EmbedResult 是 embed 的输出：与 texts 一一对应的向量（L2 归一化）+ 维度 + 模型标识
// （模型标识用于判定已存向量是否失效）。向量在线路上是 float64（Python/JS 原生数字），
// Go 消费侧按需转 float32。
type EmbedResult struct {
	Vectors [][]float64 `msgpack:"vectors"`
	Dim     int         `msgpack:"dim"`
	Model   string      `msgpack:"model"`
}

// ---------- 长期记忆（memory） ----------

// RememberPayload 是 remember 的 payload：写入一条长期记忆条目。
type RememberPayload struct {
	Kind           string  `msgpack:"kind"`                      // 分类（自由文本：偏好 / 身份 / 知识 / 事件……）
	Content        string  `msgpack:"content"`                   // 条目正文
	Priority       int     `msgpack:"priority,omitempty"`        // >0 = 核心记忆（每次对话都注入，不看相关性）
	Salience       float64 `msgpack:"salience,omitempty"`        // 0..1 重要性：越大遗忘越慢（缺省 0）
	ConversationID string  `msgpack:"conversation_id,omitempty"` // 可空 = 全局条目
}

// RememberResult 是 remember 的结果：条目 id 与是否新建（重复内容幂等跳过）。
type RememberResult struct {
	ID      int64 `msgpack:"id"`
	Created bool  `msgpack:"created"`
}

// ConsolidateResult 是一次记忆整理的结果（整理池的计数，不含原文）。
type ConsolidateResult struct {
	Processed    int `msgpack:"processed"`
	Archived     int `msgpack:"archived"`
	Skipped      int `msgpack:"skipped"`
	Failed       int `msgpack:"failed"`
	MemnetFailed int `msgpack:"memnet_failed,omitempty"`
	Conflicts    int `msgpack:"conflicts,omitempty"`
	Superseded   int `msgpack:"superseded,omitempty"`
	Unresolved   int `msgpack:"unresolved,omitempty"`
}

// ForgetPayload 是 forget 的 payload：软删一条长期记忆（method 的 tool 为 false——不给 LLM 删记忆的按钮）。
type ForgetPayload struct {
	ID int64 `msgpack:"id"`
}

// ForgetResult 是 forget 的结果。
type ForgetResult struct {
	ID int64 `msgpack:"id"`
}

// LineHeadsPayload 直接要线头（门户 / 调试用；recall 里是自动带的）。
type LineHeadsPayload struct {
	Query string `msgpack:"query"`
	Limit int    `msgpack:"limit,omitempty"`
}

// LineHeadView 是一条线头：一行代表句 + 条数 + 来自哪个任务。
type LineHeadView struct {
	NodeID  string   `msgpack:"node_id"`
	Text    string   `msgpack:"text"`
	Count   int      `msgpack:"count"`
	Score   float64  `msgpack:"score"`
	TaskID  string   `msgpack:"task_id,omitempty"`
	Members []string `msgpack:"members,omitempty"`
}

// LineHeadsResult 是线头列表。
type LineHeadsResult struct {
	Heads []LineHeadView `msgpack:"heads"`
}

// DigPayload 顺着线头往下扒：entry_id = 翻同簇兄弟，node_id = 展开整个大类。
type DigPayload struct {
	EntryID string `msgpack:"entry_id,omitempty"`
	NodeID  string `msgpack:"node_id,omitempty"`
	Limit   int    `msgpack:"limit,omitempty"`
}

// NoteView 是一条经验的只读视图。
type NoteView struct {
	ID         string `msgpack:"id"`
	Content    string `msgpack:"content"`
	TaskID     string `msgpack:"task_id,omitempty"`
	Source     string `msgpack:"source,omitempty"`
	Durability string `msgpack:"durability,omitempty"`
	Hits       int    `msgpack:"hits"`
}

// DigResult 是下探结果。
type DigResult struct {
	EntryID string     `msgpack:"entry_id,omitempty"`
	NodeID  string     `msgpack:"node_id,omitempty"`
	Content string     `msgpack:"content"`
	TaskID  string     `msgpack:"task_id,omitempty"`
	Notes   []NoteView `msgpack:"notes"`
	Total   int        `msgpack:"total"`
}

// PruneResult 是维护结果（软剪枝：只标状态，不删行）。
type PruneResult struct {
	Entries int `msgpack:"entries"`
	Links   int `msgpack:"links"`
}

// ---------- 共享经验库（跨会话的提炼物） ----------
//
// 会话库（messages / tasks）永远只在当事会话里；这里传的是**提炼后的摘要**。
// 载荷里没有任何承载原文的字段——这是边界，不是过滤器。

// SharedTaskView 是目录里的一条任务摘要。
type SharedTaskView struct {
	Title        string   `msgpack:"title,omitempty"`
	Goal         string   `msgpack:"goal,omitempty"`
	Outcome      string   `msgpack:"outcome,omitempty"`
	Capabilities []string `msgpack:"capabilities,omitempty"`
	CreatedAt    string   `msgpack:"created_at,omitempty"`
}

// SharedSessionView 是目录里的一条会话：叫什么、最近在做什么。
// SessionID 只在共享库内部用于归并，界面与模型都不必看见。
type SharedSessionView struct {
	SessionID string           `msgpack:"session_id,omitempty"`
	Entry     string           `msgpack:"entry,omitempty"`
	Title     string           `msgpack:"title,omitempty"`
	Tasks     []SharedTaskView `msgpack:"tasks,omitempty"`
	UpdatedAt string           `msgpack:"updated_at,omitempty"`
}

// SharedSessionsPayload 取会话目录（Exclude = 不列这个会话，通常是调用方自己）。
type SharedSessionsPayload struct {
	Limit   int    `msgpack:"limit,omitempty"`
	Exclude string `msgpack:"exclude,omitempty"`
	Query   string `msgpack:"query,omitempty"`
}

// SharedSessionsResult 是会话目录。
type SharedSessionsResult struct {
	Sessions []SharedSessionView `msgpack:"sessions"`
}

// SharedForgetPayload 删共享物：给 SessionID 删整个会话，给 TaskID 只删那一条。
type SharedForgetPayload struct {
	SessionID string `msgpack:"session_id,omitempty"`
	TaskID    string `msgpack:"task_id,omitempty"`
}

// SharedForgetResult 是删除结果的计数。
type SharedForgetResult struct {
	Sessions int `msgpack:"sessions"`
	Tasks    int `msgpack:"tasks"`
}

// ---------- 内部跨服务载荷（整理池 / 注入） ----------
//
// 这些类型在 session 与 experience 之间通过 SPv2 传递；本模块定义自己的本地最小结构体
// （字段与 msgpack 标签照抄），不 import session。

// StagedItem 是整理池候选的跨服务视图（内部 method：session → experience）。
// 原文只在 session 库与 experience 的整理提示词里出现，不落共享库。
type StagedItem struct {
	ID             int64  `msgpack:"id"`
	ConversationID string `msgpack:"conversation_id,omitempty"`
	Role           string `msgpack:"role,omitempty"`
	Content        string `msgpack:"content"`
	Status         string `msgpack:"status,omitempty"`
	Attempts       int    `msgpack:"attempts,omitempty"`
	LastError      string `msgpack:"last_error,omitempty"`
	CreatedAt      string `msgpack:"created_at,omitempty"`
}

// StagedPendingResult 是 session.staged_pending 的回执。
type StagedPendingResult struct {
	Items []StagedItem `msgpack:"items"`
}

// InjectPayload 是门面 → experience 的内部请求：只带查询与来源，
// 不带会话原文；viewer 预留给读取侧可见性过滤。
type InjectPayload struct {
	Viewer string `msgpack:"viewer,omitempty"`
	Origin string `msgpack:"origin,omitempty"`
	Query  string `msgpack:"query,omitempty"`
}

// InjectResult 是 experience 负责的四节记忆（不含最近对话）。
type InjectResult struct {
	Core       []string `msgpack:"core,omitempty"`
	Relevant   []string `msgpack:"relevant,omitempty"`
	Experience []string `msgpack:"experience,omitempty"`
	Others     []string `msgpack:"others,omitempty"`
}
