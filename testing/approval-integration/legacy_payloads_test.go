// 联调夹具用的线载荷最小本地投影。
//
// ShellEventData 原先住在 protocol 包里，现在已迁回 shell 服务自己的 payloads 包，
// 而规则不允许测试夹具新增对业务服务模块的依赖——所以这里按**线协议**定义一份
// 只含本模块用例真正会读的字段的最小结构体，由 protocol.DecodeRaw 解码。
// 字段名、类型与 msgpack 标签必须与线上定义一致；线上形状以名册 methods 上的
// Schema 为准，这里只是消费侧投影，不是契约本身。
package integration_test

import "github.com/NouSart/sump/protocol"

// shellEventDataMini 是 shell 补报的结构化补充（report_result 的 data）。
type shellEventDataMini struct {
	Approval    *protocol.CommandApprovalResult `msgpack:"approval,omitempty"` // 第一层裁决及完整 LLM 反馈
	Command     string                          `msgpack:"command,omitempty"`
	WorkDir     string                          `msgpack:"work_dir,omitempty"`
	Shell       string                          `msgpack:"shell,omitempty"` // 实际使用的 shell 可执行文件
	ExitCode    int                             `msgpack:"exit_code"`       // 退出码（未执行 / 超时终止时为 0 / -1）
	Stdout      string                          `msgpack:"stdout,omitempty"`
	Stderr      string                          `msgpack:"stderr,omitempty"`
	StdoutBytes int64                           `msgpack:"stdout_bytes,omitempty"` // 实际收到多少字节（截断前的总数）
	StderrBytes int64                           `msgpack:"stderr_bytes,omitempty"`
	TimedOut    bool                            `msgpack:"timed_out,omitempty"`
	Truncated   bool                            `msgpack:"truncated,omitempty"` // 输出超过上限被截断
	DurationMS  int64                           `msgpack:"duration_ms,omitempty"`
	Error       string                          `msgpack:"error,omitempty"` // 未执行 / 未能执行完的原因
}
