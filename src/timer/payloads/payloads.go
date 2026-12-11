// Package payloads 是 timer 服务的线载荷：只在本进程内构造与解码。
// 契约以名册 methods 上的 Schema 为准；不是跨服务契约，其它服务不应 import 本包。

package payloads

// TimerItem 是一条在计时器的对外描述（list 与门户快照共用）。
type TimerItem struct {
	ItemID string `msgpack:"item_id"`
	Caller string `msgpack:"caller"`  // 到点补报回谁
	MS     int64  `msgpack:"ms"`      // 时长（毫秒）
	FireAt string `msgpack:"fire_at"` // 到点时刻（RFC3339；门户据此倒计时）
	Note   string `msgpack:"note,omitempty"`
}

// TimerListResult 是 timer.list 的输出：当前所有在计时器。
// 门户冷启动时拉一次（之后的变动由 timer 主动推 timer_state 快照）。
type TimerListResult struct {
	Seq    int64       `msgpack:"seq"` // 快照序号（单调递增；门户据此丢弃乱序到达的旧快照）
	Timers []TimerItem `msgpack:"timers"`
}

// TimerStatePayload 是 timer 主动推给门户的快照（门户据此展示倒计时）。
// Boss 指明这批计时属于谁（调用方帧头 from 原样带来）——门户据此认领该给哪个会话展示；
// 空 Boss 表示无主的计时，门户可自行归到默认会话。
// Seq 单调递增：骨架的 Fire 各自成 goroutine 投递、**到达顺序无保证**，
// 门户只接受比已见序号大的快照，旧的自然丢弃。
type TimerStatePayload struct {
	Boss   string      `msgpack:"boss,omitempty"`
	Seq    int64       `msgpack:"seq"`
	Timers []TimerItem `msgpack:"timers"` // 空数组 = 该 boss 的计时已清空
}
