package protocol

// payloads_shell.go — shell 服务单归属的 Payload 类型。下一步迁回 src/shell。

// ---------- shell（命令执行服务） ----------

// ShellRunPayload 是 shell.run 的输入：一条待执行的命令。
//
// 这里**没有**"窗口"或"队列"字段：并行还是串行由调用方决定——一次派发几条就是几条，
// 要串行就等上一条的补报再发下一条。执行器不替调用方做调度决定。
type ShellRunPayload struct {
	Command string `msgpack:"command"`            // 命令行（交给服务选定的 shell 解释）
	WorkDir string `msgpack:"work_dir,omitempty"` // 工作目录（默认服务根目录；越界即拒）
}

// ShellRunResult 是 shell.run 的受理回执：命令已开始走审批，执行结果由 report_result 补报送达。
// Phase 与补报（AsyncResultPayload.Phase）用同一词汇：受理回执就是这条命令的第一个阶段（queued）。
type ShellRunResult struct {
	ItemID string `msgpack:"item_id"` // 受理句柄（补报原样带回）
	Phase  string `msgpack:"phase"`   // 阶段：queued
}

// ShellEventData 是 shell 补报的结构化补充（report_result 的 data）。
type ShellEventData struct {
	Approval    *CommandApprovalResult `msgpack:"approval,omitempty"` // 第一层裁决及完整 LLM 反馈
	Command     string                 `msgpack:"command,omitempty"`
	WorkDir     string                 `msgpack:"work_dir,omitempty"`
	Shell       string                 `msgpack:"shell,omitempty"` // 实际使用的 shell 可执行文件
	ExitCode    int                    `msgpack:"exit_code"`       // 退出码（未执行 / 超时终止时为 0 / -1）
	Stdout      string                 `msgpack:"stdout,omitempty"`
	Stderr      string                 `msgpack:"stderr,omitempty"`
	StdoutBytes int64                  `msgpack:"stdout_bytes,omitempty"` // 实际收到多少字节（截断前的总数）
	StderrBytes int64                  `msgpack:"stderr_bytes,omitempty"`
	TimedOut    bool                   `msgpack:"timed_out,omitempty"`
	Truncated   bool                   `msgpack:"truncated,omitempty"` // 输出超过上限被截断
	DurationMS  int64                  `msgpack:"duration_ms,omitempty"`
	Error       string                 `msgpack:"error,omitempty"` // 未执行 / 未能执行完的原因
}

// ---------- 长期记忆（memory） ----------

// RememberPayload 是 remember 的 payload：写入一条长期记忆条目。
