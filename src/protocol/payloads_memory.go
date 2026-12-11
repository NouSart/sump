package protocol

// payloads_memory.go — memory 服务单归属的 Payload 类型。下一步迁回 src/memory。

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

// Task 是一个任务：每条会话记录都归属某个任务。
// Status：active = 进行中（保留全部上下文，可恢复）；done = 已完结（只读，不可继续）。
// 任务**只存事实**：谁在什么时候叫什么名字、什么状态。完成判定由 reasoner 负责，
// 记忆服务不解释任务语义（只给出"当前是哪个任务"）。
type Task struct {
	ID             string `msgpack:"id"`
	ConversationID string `msgpack:"conversation_id"`
	Name           string `msgpack:"name"`
	Status         string `msgpack:"status"`
	CreatedAt      string `msgpack:"created_at"`
	UpdatedAt      string `msgpack:"updated_at"`
}

// TaskCurrentPayload 取当前任务（最近活跃的 active 任务；没有就是空）。
type TaskCurrentPayload struct {
	ConversationID string `msgpack:"conversation_id"`
}

// TaskOpenPayload 新开一个任务（调用方保证此刻没有进行中的任务）。
type TaskOpenPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	Name           string `msgpack:"name"`
}

// TaskFinishPayload 完结一个任务（可顺带把名字改准）。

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
	Task *Task `msgpack:"task,omitempty"`
}

// TaskListResult 是任务清单。
type TaskListResult struct {
	Tasks []Task `msgpack:"tasks"`
}

// TaskResumeResult 是恢复任务的结果：任务本身 + 该任务的记录。
type TaskResumeResult struct {
	Task     Task           `msgpack:"task"`
	Messages []HistoryEntry `msgpack:"messages"`
}

// ---------- 记忆往返（完全启动链） ----------

// TaskContext 是 LLM 服务的任务上下文：随“记忆往返”托管给记忆服务。
// Messages 是推理中的完整消息链；Boss 是原任务发起者（不可丢失，由记忆服务原样带回）。
// Task 是这次工作所属的任务：由记忆服务在 recall 时确定（没有进行中的任务就地新建），
// 随 resume 带回 reasoner——**没有任务这条链就走不起来**。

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

// ProgressPayload 是 progress 的 payload：任务进行中的一条实况（思考 / 命令 / 输出），
// 推给**名册里声明了 progress 且 tool 为 false** 的入口方（门户）。收到即渲染，不必等最终答复。
// 与 store 同源同 seq：落库是真相，progress 只是让界面不必等到最后。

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

// ---------- 异步受理的补报（report_result） ----------

// AsyncResultPayload 是 report_result 的载荷：一个“受理即回执”（Method.LongRunning）的动作
// 在受理之后发回的后续消息（补报）。方向与服务 → 调用方（信封 to = 原先的调用方）。
// ItemID 是受理回执里给出的句柄（调用方据此把补报配回自己的记账）；
// Phase 是进展阶段（服务自定，如 approved / rejected / done / failed）；
// Text 是可直接阅读的文本（调用方注入模型上下文 / 呈现给用户）；Data 是服务自定的结构化补充；
// Final 标记这是该次受理的最后一条（调用方收到后释放记账）。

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

// InjectPayload 是 memory 门面 → experience 的内部请求：只带查询与来源，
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

// ForgetPayload 是 forget 的 payload：软删一条长期记忆（method 的 tool 为 false——不给 LLM 删记忆的按钮）。
type ForgetPayload struct {
	ID int64 `msgpack:"id"`
}

// ForgetResult 是 forget 的结果。
type ForgetResult struct {
	ID int64 `msgpack:"id"`
}

// ---------- timer（计时器服务） ----------

// TimerSleepPayload 是 timer.sleep 的输入：多久之后把一条补报跳回调用方。
// Note 会原样带回到点补报里（给调用方自己看的备注，长度有上限，超出截断）。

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

// PublishSessionPayload 发布一次任务的摘要（由复盘在交付后调用）。
// Private 为真 = 只写经验、不进会话目录（任务里有不适合给别人看的东西）。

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

// ---------- 会话开合（多会话用） ----------

// ConversationOpenPayload 幂等建会话（已有就只补空标题）。
type ConversationOpenPayload struct {
	ID    string `msgpack:"id"`
	Title string `msgpack:"title,omitempty"`
	Entry string `msgpack:"entry,omitempty"`
}

// ConversationArchivePayload 归档 / 取消归档一个会话（归档 = 只读，不进默认列表）。
type ConversationArchivePayload struct {
	ID       string `msgpack:"id"`
	Archived bool   `msgpack:"archived"`
}

// ---------- 重试（门户对失败的一轮再跑一次） ----------

// RetryPayload 是 reasoner.retry 的 payload：只带会话号，任务由黑板里那个进行中的实例决定。
