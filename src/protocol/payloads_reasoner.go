package protocol

// payloads_reasoner.go — reasoner 服务单归属的 Payload 类型。下一步迁回 src/reasoner。

// A2AClaimResult 是 message_claim 的回执。
type A2AClaimResult struct {
	Message A2AMessage `msgpack:"message" json:"message"`
}

// StorePayload 是 store 的 payload：向记忆服务记一条会话记录。
// Kind 区分记录类型（空 = 按 Role 推断）：user / assistant / reasoning / tool_call / tool_result。
// Seq 是**会话内单调序号**（由写入方给）：让并发写（Fire 是 goroutine）也能按真实先后落库与排序。
// Meta 是给人看的附加信息（JSON 字符串，如工具名、命令、call_id、是否截断）。
// TaskID 是这条记录属于哪个任务（空 = 由记忆服务归到当前任务）。
// Boss 是这条记录所属会话的入口服务（门户 / qq）：记忆服务只在会话第一次落记录时记下它，
// 用来在历史记录里分清"这段对话是从哪扇门进来的"。空值不改已有入口。

// ProgressPayload 是 progress 的 payload：任务进行中的一条实况（思考 / 命令 / 输出），
// 推给**名册里声明了 progress 且 tool 为 false** 的入口方（门户）。收到即渲染，不必等最终答复。
// 与 store 同源同 seq：落库是真相，progress 只是让界面不必等到最后。
type ProgressPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	TaskID         string `msgpack:"task_id,omitempty"`
	Seq            int64  `msgpack:"seq"`
	Kind           string `msgpack:"kind"` // reasoning / tool_call / tool_result
	Content        string `msgpack:"content"`
	Meta           string `msgpack:"meta,omitempty"`
	At             string `msgpack:"at,omitempty"`
}

// ---------- 任务链入口 ----------

// Sender 是"这句话是谁说的"：入口服务把接入侧的事实交给推理侧，模型据此判断该不该听、
// 该不该答、以及这句话的**扩散面**（Channel 是私聊还是群聊、群里多少人能看见）。
//
// 规矩：
//   - 只有入口服务填（门户不填 = 单用户私聊，与今天一致）；字段全是接入侧事实，不是推断；
//   - 空字段表示"这一项不清楚"，不造假值（群名 / 人数取不到就留空）；
//   - ID 是**入口服务自己的** id（QQ 号、群号），与其他服务的 id 不同源，别混用。
//
// 这是附加信息不是权限判定：授权与否由模型按主人设置在上下文里判断，
// 协议只保证它看到的事实是对的。
//
// json tag 与 msgpack 线路键保持一致：这条结构会原样落进记忆记录的 meta
// （`protocol.MessageMeta`），两种编码用两套键名，读的人就得猜哪种是哪种。

// ---------- 重试（门户对失败的一轮再跑一次） ----------

// RetryPayload 是 reasoner.retry 的 payload：只带会话号，任务由黑板里那个进行中的实例决定。
type RetryPayload struct {
	ConversationID string `msgpack:"conversation_id"`
}

// RetryResult 是重试被受理的回执。真正是否跑起来由后续 progress/deliver 体现。
type RetryResult struct {
	Retried        bool   `msgpack:"retried"`
	ConversationID string `msgpack:"conversation_id"`
}
