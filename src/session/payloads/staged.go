// 跨服务线载荷：整理池候选项（内部 method：session → experience）。
// 原文只在 session 库与 experience 的整理提示词里出现，不落共享库。
package payloads

// StagedItem 是整理池候选的跨服务视图。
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
