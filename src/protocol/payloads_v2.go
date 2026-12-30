package protocol

// 记忆中心 v2（S-001）的载荷类型——P1 子集：store 的幂等 / 补报（§3.0 / §3.0.1 / §4.3）；
// P2 子集：context 组装的四态与 trigger_complete（§3.1 / §3.1.1）、transcript（§3.2）；
// P3 子集：调用生命周期（call_open / call_control / call_status）与常驻目录（resident_list，
// §3.0.2 / §3.4 / §3.5 / §3.6）；R-029：执行服务侧的对账 / 控制面（owner_status / owner_control）。
// 命名一律按 S-001 §3.9 词汇表；线上键名是 snake_case，且**只增不改**。
// 没有写入方的字段不预留：pending / task_blockers / image 相关类型都没有搬。
//
// 词汇取值见 Spec：observe = waiting/not_waiting/closed；
// exec = created/running/paused/done/failed/cancelled/unknown；
// phase = done/failed/timeout/cancelled/orphaned/unknown。

import "github.com/vmihailenco/msgpack/v5"

// ---------- store 幂等与补报（S-001 §3.0 / §3.0.1 / §4.3） ----------

// StoreReport 是 store 走补报路径时携带的入账元数据（S-001 §3.0）。
// 它是 report_receipts 的幂等键来源：同一 (source_service, report_id) 重放只入账一次；
// (call_id, report_seq) 的唯一约束防止“换 report_id 重放”。
// Phase / Final / Data 一并持久化；Data 原样透传 owner_service 自定的结构化补充（msgpack 字节不改写）。
//
// RemoteItemID 是 owner 自己的受理句柄（R-030 加法字段）：owner 的补报经 agent 中转，
// agent 从受理回执的 item_id 拿到它，随补报带回 memory，用于回填 calls.remote_item_id。
// 省略 / 空串 = 本次补报不携带句柄（memory 保持原值，不回填空值）。
type StoreReport struct {
	SourceService string             `msgpack:"source_service" json:"source_service"`
	ReportID      string             `msgpack:"report_id" json:"report_id"`
	ReportSeq     int64              `msgpack:"report_seq" json:"report_seq"`
	CallID        string             `msgpack:"call_id" json:"call_id"`
	Phase         string             `msgpack:"phase,omitempty" json:"phase,omitempty"`
	Final         bool               `msgpack:"final,omitempty" json:"final,omitempty"`
	Data          msgpack.RawMessage `msgpack:"data,omitempty" json:"data,omitempty"`
	RemoteItemID  string             `msgpack:"remote_item_id,omitempty" json:"remote_item_id,omitempty"`
}

// StoreResult 是 store 的回执（S-001 §3.0）：item_id 是落库记录 id，seq 是会话内单调序号。
// Deduped = true 表示同 (work, client_item_id) 同 payload_hash 的重放命中，未重复写入。
type StoreResult struct {
	ItemID  string `msgpack:"item_id" json:"item_id"`
	Seq     int64  `msgpack:"seq" json:"seq"`
	Deduped bool   `msgpack:"deduped,omitempty" json:"deduped,omitempty"`
}

// ---------- work_open（R-026 P2c） ----------

// WorkOpenPayload 是 work_open 的入参：登记执行单元，并按会话解析 / 创建它所属的任务。
// Work 必填；ConversationID / TaskName 是首次建任务所需（省略时只登记 work，回既有 task id 或空）。
// Boss 是结果归属方（入口服务），落进 works.entry；省略时用帧头 from。
// 幂等：同一 work 重复调用不重建（已关联别的 task 时由会话库回 conflict）。
type WorkOpenPayload struct {
	Work           string `msgpack:"work" json:"work"`
	ConversationID string `msgpack:"conversation_id,omitempty" json:"conversation_id,omitempty"`
	TaskName       string `msgpack:"task_name,omitempty" json:"task_name,omitempty"`
	Boss           string `msgpack:"boss,omitempty" json:"boss,omitempty"`
}

// WorkOpenResult 是 work_open 的回执：这次 work 归属的任务 id（没有任务时为空）。
type WorkOpenResult struct {
	TaskID string `msgpack:"task_id" json:"task_id"`
}

// ---------- context 组装（S-001 §3.1 / §3.1.1） ----------

// Trigger 是一次 context 组装的触发源（S-001 §3.1）。
// Kind 取 user / tool_result / timer / resume / spawn / report（report 是第三步 M1
// 新增的补报唤醒触发，见 ResumePayload）；M2 S1b 起 wake / step_open 还接受
// retry / reflect / reminder 等账本触发词汇；judgment 是本地判断唤醒触发（PB-01），
// Item 是 session 自有的 judgment_id。Item 是已落库的触发条目 id。
type Trigger struct {
	Kind string `msgpack:"kind" json:"kind"`
	Item string `msgpack:"item" json:"item"`
}

// TriggerKindJudgment 是 trigger.kind 的判断唤醒词表值；判断类别在 local_judgments.kind，
// 是另一套词表（LocalJudgmentKind*），不得写进 trigger.kind。
const TriggerKindJudgment = "judgment"

// LocalJudgmentKind* 是 local_judgments.kind 的判断类别词表（与 trigger.kind 分开）。
const (
	LocalJudgmentKindWaitExpired      = "wait_expired"
	LocalJudgmentKindExecutionUnknown = "execution_unknown"
)

// LocalJudgmentView 是 session 本地判断（local_judgments 一行）的只读投影。
// 它只随 judgment 触发的 step_open / context 回执活组装返回，是 session 的判断与建议，
// 不是工具终态或工具报告，也不进入 tool_results / ResumeReport / report_result。
// 所有字段零值不上线；Kind 是判断类别（LocalJudgmentKind*），不是 trigger.kind。
type LocalJudgmentView struct {
	JudgmentID        string               `msgpack:"judgment_id,omitempty" json:"judgment_id,omitempty"`
	Work              string               `msgpack:"work,omitempty" json:"work,omitempty"`
	CallID            string               `msgpack:"call_id,omitempty" json:"call_id,omitempty"`
	Kind              string               `msgpack:"kind,omitempty" json:"kind,omitempty"`
	Producer          string               `msgpack:"producer,omitempty" json:"producer,omitempty"`
	PolicyKey         string               `msgpack:"policy_key,omitempty" json:"policy_key,omitempty"`
	PolicyValue       string               `msgpack:"policy_value,omitempty" json:"policy_value,omitempty"`
	Basis             []LocalJudgmentBasis `msgpack:"basis,omitempty" json:"basis,omitempty"`
	Uncertainty       string               `msgpack:"uncertainty,omitempty" json:"uncertainty,omitempty"`
	RecommendedAction string               `msgpack:"recommended_action,omitempty" json:"recommended_action,omitempty"`
	RevisesID         string               `msgpack:"revises_id,omitempty" json:"revises_id,omitempty"`
	CreatedAt         string               `msgpack:"created_at,omitempty" json:"created_at,omitempty"`
}

// LocalJudgmentBasis 是带类别的判断依据条目：Category 保留证据档位/类别标签
// （如 signed_verified / unsigned_self_report / unknown_attempt / legacy_history），
// Summary 是说明，Ref 是被引用条目标识，At 是该依据的观察时间或基线。
type LocalJudgmentBasis struct {
	Category string `msgpack:"category,omitempty" json:"category,omitempty"`
	Summary  string `msgpack:"summary,omitempty" json:"summary,omitempty"`
	Ref      string `msgpack:"ref,omitempty" json:"ref,omitempty"`
	At       string `msgpack:"at,omitempty" json:"at,omitempty"`
}

// Degraded 是依赖降级说明（S-001 §3.1 / §8）：level 取 fatal / severe / warn。
// Since 是降级开始时间；RepairHint 是给人看的修复提示，均可选。
type Degraded struct {
	Level      string `msgpack:"level" json:"level"`
	Reason     string `msgpack:"reason" json:"reason"`
	Since      string `msgpack:"since,omitempty" json:"since,omitempty"`
	RepairHint string `msgpack:"repair_hint,omitempty" json:"repair_hint,omitempty"`
}

// LLMToolCall 是 assembled context 里 assistant 发起的一次工具调用（S-001 §3.1）。
// 与旧 Message 的 ToolCall 同形但更扁平：模型侧只需要 id / name / arguments。
//
// Wake / Sync / Input 是 M2 S1b 的加法字段，只在 step_commit 的
// outcome.calls.tool_calls 里由 agent 填写（开账时随 calls 行落库）；
// context 组装的回灌消息不填它们，零值不上线，旧载荷形状不变。
type LLMToolCall struct {
	ID        string `msgpack:"id" json:"id"`
	Name      string `msgpack:"name" json:"name"`
	Arguments string `msgpack:"arguments" json:"arguments"`
	// Wake 是补报唤醒策略：each（每条非重复补报即唤醒，缺省）/ batch
	// （该 work 的在途调用全部终态才唤醒）。
	Wake string `msgpack:"wake,omitempty" json:"wake,omitempty"`
	// Sync 标记同步调用（agent 在本步内执行并用 report_result 补报）。
	Sync bool `msgpack:"sync,omitempty" json:"sync,omitempty"`
	// Input 是派发载荷原样（msgpack 字节），供对账补派发时按原幂等键重发。
	Input msgpack.RawMessage `msgpack:"input,omitempty" json:"input,omitempty"`
}

// LLMMessage 是 context 响应里的模型消息（S-001 §3.1）：只承载模型输入所需字段。
// Role 取 system / user / assistant / tool；ToolCalls 仅 assistant 用；ToolCallID 仅 tool 用，指回对应调用。
// ImageIDs 是 M2 S2-2 的加法字段：用户消息随附的图片 id（来自落库 meta.images），
// 供 agent 取原图内联给模型；省略 = 无图。
type LLMMessage struct {
	Role       string        `msgpack:"role" json:"role"`
	Content    string        `msgpack:"content,omitempty" json:"content,omitempty"`
	ToolCalls  []LLMToolCall `msgpack:"tool_calls,omitempty" json:"tool_calls,omitempty"`
	ToolCallID string        `msgpack:"tool_call_id,omitempty" json:"tool_call_id,omitempty"`
	Name       string        `msgpack:"name,omitempty" json:"name,omitempty"`
	ImageIDs   []string      `msgpack:"image_ids,omitempty" json:"image_ids,omitempty"`
}

// WorkView 是 context 响应里当前 work 的投影（S-001 §2.1 / §3.1 / §3.9）。
// Class 取 request / thread / spawn；Owner / Agent 是归属；Entry 是入口服务；Goal 是目标（可选）。
type WorkView struct {
	ID        string `msgpack:"id" json:"id"`
	Task      string `msgpack:"task" json:"task"`
	Class     string `msgpack:"class" json:"class"`
	Status    string `msgpack:"status" json:"status"`
	Owner     string `msgpack:"owner" json:"owner"`
	Agent     string `msgpack:"agent" json:"agent"`
	Entry     string `msgpack:"entry,omitempty" json:"entry,omitempty"`
	Goal      string `msgpack:"goal,omitempty" json:"goal,omitempty"`
	CreatedAt string `msgpack:"created_at" json:"created_at"`
	UpdatedAt string `msgpack:"updated_at" json:"updated_at"`
}

// ContextRequest 是 context 的入参（S-001 §3.1）：按 work + 触发源组装。
// Schema 是调用方期望的载荷版本（如 context/2）；省略时按服务端默认处理。
type ContextRequest struct {
	Work    string  `msgpack:"work" json:"work"`
	Trigger Trigger `msgpack:"trigger" json:"trigger"`
	Schema  string  `msgpack:"schema,omitempty" json:"schema,omitempty"`
}

// ContextResponse 是 context 的响应（S-001 §3.1）。
// A 切片核心承诺：messages / task / work / snapshot_id / expires_at / degraded / warnings。
// pending / task_blockers 是可选扩展（C 切片）：P2 没有写入方，因此这里不出现，
// 要加时按「只增不改」补字段。
//
// TriggerState / Completed 是 v4 评审补上的加法字段：本轮触发走到哪一步要随响应一起回去。
// Completed=true 表示这轮已经 trigger_complete 过，响应**只补 ACK**、不再带消息
// （§3.1.1：完成之后重复取上下文不该重开推理，也不该把历史再灌一遍）。
type ContextResponse struct {
	Schema       string       `msgpack:"schema" json:"schema"`
	SnapshotID   string       `msgpack:"snapshot_id" json:"snapshot_id"`
	ExpiresAt    string       `msgpack:"expires_at" json:"expires_at"`
	Messages     []LLMMessage `msgpack:"messages" json:"messages"`
	Task         Task         `msgpack:"task" json:"task"`
	Work         WorkView     `msgpack:"work" json:"work"`
	Degraded     *Degraded    `msgpack:"degraded,omitempty" json:"degraded,omitempty"`
	Warnings     []string     `msgpack:"warnings,omitempty" json:"warnings,omitempty"`
	AssembledAt  string       `msgpack:"assembled_at" json:"assembled_at"`
	TriggerState string       `msgpack:"trigger_state,omitempty" json:"trigger_state,omitempty"`
	Completed    bool         `msgpack:"completed,omitempty" json:"completed,omitempty"`
	// Judgment 是直接 context 回执的本地判断只读投影；仅 judgment 触发活组装填入，
	// 其余触发及嵌套在 step_open 里的 Context 不填（零值省略）。
	Judgment *LocalJudgmentView `msgpack:"judgment,omitempty" json:"judgment,omitempty"`
}

// TriggerCompletePayload / TriggerCompleteResult：agent 在模型输出与后续动作安全落库后
// 显式标记本轮 trigger 已完成（S-001 §3.1.1）。幂等；对 pending 触发调用必须回 conflict。
type TriggerCompletePayload struct {
	Work    string  `msgpack:"work" json:"work"`
	Trigger Trigger `msgpack:"trigger" json:"trigger"`
}

// TriggerCompleteResult 是 trigger_complete 的回执。
type TriggerCompleteResult struct {
	Completed bool `msgpack:"completed" json:"completed"`
}

// ---------- transcript（S-001 §3.2，A 切片） ----------

// TranscriptPayload 是 transcript 的入参（S-001 §3.2）：把一份已组装好的上下文快照
// 渲染成文本。SnapshotID 必填——文本必须对应一份确定的历史投影，服务端不猜「最新那份」；
// Budget 是可选的裁剪预算，省略 / MaxChars=0 表示不额外限制（仍有 1 MiB 硬顶）。
// S-001 §3.2 没有定义 budget 形状，这里的默认口径写在 docs 与 session/transcript.go 文件头。
type TranscriptPayload struct {
	Work       string           `msgpack:"work" json:"work"`
	SnapshotID string           `msgpack:"snapshot_id" json:"snapshot_id"`
	Budget     TranscriptBudget `msgpack:"budget" json:"budget"`
}

// TranscriptBudget 是 transcript 的裁剪预算：MaxChars 按字符（rune）计，负数非法。
// 不叫 limit / max_length：单位是「字」不是字节，字段名要把这件事说清楚。
type TranscriptBudget struct {
	MaxChars int `msgpack:"max_chars,omitempty" json:"max_chars,omitempty"`
}

// TranscriptResult 是 transcript 的回执（S-001 §3.2）：Text 是按消息顺序渲染的文本；
// Truncated=true 表示末尾被预算截断；Omitted 是因预算整条丢弃的消息条数。
// 后两个字段没有 omitempty：false / 0 是「完整给出」的显式回答，不是缺省。
type TranscriptResult struct {
	Text      string `msgpack:"text" json:"text"`
	Truncated bool   `msgpack:"truncated" json:"truncated"`
	Omitted   int    `msgpack:"omitted" json:"omitted"`
}

// ---------- 调用生命周期：call_open / call_control / call_status（S-001 §3.0.2、§3.4、§3.5） ----------

// CallOpenPayload 是 call_open 的入参（S-001 §3.0.2）：memory 在派发前分配全局唯一的 call_id。
// Mode 取 once / resident；Pausable 是 owner 对可暂停能力的声明；
// TTLMS 约束等待时长，ExecDeadlineMS 只约束 owner 已受理之后的执行（不能用来判断派发成功）。
type CallOpenPayload struct {
	Work           string `msgpack:"work" json:"work"`
	Service        string `msgpack:"service" json:"service"`
	Action         string `msgpack:"action" json:"action"`
	Mode           string `msgpack:"mode" json:"mode"`
	Pausable       bool   `msgpack:"pausable,omitempty" json:"pausable,omitempty"`
	TTLMS          int64  `msgpack:"ttl_ms,omitempty" json:"ttl_ms,omitempty"`
	ExecDeadlineMS int64  `msgpack:"exec_deadline_ms,omitempty" json:"exec_deadline_ms,omitempty"`
	// Wake 是补报唤醒策略（M2 S1b 加法字段）：each（每条非重复补报即唤醒，缺省）/
	// batch（该 work 的在途调用全部终态才唤醒）。随 calls 行落库，report_result 入账后据此评估。
	Wake string `msgpack:"wake,omitempty" json:"wake,omitempty"`
	// Sync 标记同步调用（M2 S1b 加法字段）：agent 在本步内执行并用 report_result 补报。
	// 本小块只落库；「允许 agent 为同步调用补报」的鉴权放宽随后续小块接入。
	Sync bool `msgpack:"sync,omitempty" json:"sync,omitempty"`
	// Input 是派发载荷原样（M2 S1b 加法字段，msgpack 字节不改写）：
	// 供对账补派发时按原幂等键重发（RedispatchItem.Input 的来源）。
	Input msgpack.RawMessage `msgpack:"input,omitempty" json:"input,omitempty"`
}

// CallOpenResult 是 call_open 的回执：memory 分配并持有的 call_id。
type CallOpenResult struct {
	CallID string `msgpack:"call_id" json:"call_id"`
}

// CallControlPayload 是 call_control 的入参（S-001 §3.4）：Op 取 pause / resume / cancel；
// ControlID 幂等（call_controls 表），TTLMS 约束本次控制等待 owner 确认的时长。
type CallControlPayload struct {
	ID        string `msgpack:"id" json:"id"`
	ControlID string `msgpack:"control_id" json:"control_id"`
	Op        string `msgpack:"op" json:"op"`
	TTLMS     int64  `msgpack:"ttl_ms,omitempty" json:"ttl_ms,omitempty"`
}

// CallControlResult 是 call_control 的回执（S-001 §3.4）：两维状态 + 原因。
// ACK 丢失时 exec=unknown、observe=not_waiting，且不写 phase。
type CallControlResult struct {
	ID        string `msgpack:"id" json:"id"`
	ControlID string `msgpack:"control_id" json:"control_id"`
	Observe   string `msgpack:"observe" json:"observe"`
	Exec      string `msgpack:"exec" json:"exec"`
	Reason    string `msgpack:"reason,omitempty" json:"reason,omitempty"`
}

// CallStatusPayload 是 call_status 对账的入参（S-001 §3.5）：一批待核对的 call id。
type CallStatusPayload struct {
	IDs []string `msgpack:"ids" json:"ids"`
}

// CallStatusItem 是单个 call 的对账结果（S-001 §3.5）。owner 恢复未完成 / 不可判定时
// 只回能确认的字段：phase 允许为空（不得把"不认识"写成 orphaned）。
type CallStatusItem struct {
	ID           string `msgpack:"id" json:"id"`
	Observe      string `msgpack:"observe,omitempty" json:"observe,omitempty"`
	Exec         string `msgpack:"exec,omitempty" json:"exec,omitempty"`
	Phase        string `msgpack:"phase,omitempty" json:"phase,omitempty"`
	OwnerService string `msgpack:"owner_service,omitempty" json:"owner_service,omitempty"`
	UpdatedAt    string `msgpack:"updated_at,omitempty" json:"updated_at,omitempty"`
}

// CallStatusResult 是 call_status 的对账结果（S-001 §3.5）。
// OwnerRecoveryComplete 必须显式上线（false 也有意义）：为 false 时不得把"不认识该 call"判为 orphaned。
type CallStatusResult struct {
	OwnerRecoveryComplete bool             `msgpack:"owner_recovery_complete" json:"owner_recovery_complete"`
	Items                 []CallStatusItem `msgpack:"items" json:"items"`
}

// ---------- owner 侧对账 / 控制面（R-029；call_status / call_control 的执行服务对端） ----------

// owner_control 的 op 取值：与 S-001 §3.4 的 pause / resume / cancel 是同一套动作。
const (
	OwnerOpPause  = "pause"
	OwnerOpResume = "resume"
	OwnerOpCancel = "cancel"
)

// owner_status 回的执行维 / owner_control 确认后的执行维：S-001 §3.9 的 exec 词汇
// （owner 与 memory 共用同一套值，串一个都不行）。owner_control 的成功值只有
// paused / running / cancelled；其余值出现在 owner_status 里表示调用已终结或尚未开跑。
const (
	OwnerExecCreated   = "created"
	OwnerExecRunning   = "running"
	OwnerExecPaused    = "paused"
	OwnerExecDone      = "done"
	OwnerExecFailed    = "failed"
	OwnerExecCancelled = "cancelled"
	OwnerExecUnknown   = "unknown"
)

// OwnerStatusPayload 是 owner_status 的入参（R-029）：一批待对账的 call id。
// memory 的 call_status 按 owner_service 分组后问到这里；id 是 owner 自己发过的受理句柄。
type OwnerStatusPayload struct {
	IDs []string `msgpack:"ids" json:"ids"`
}

// OwnerStatusResult 是 owner_status 的结果（R-029）。
//
// States 只包含本服务认识的 call（call_id → 执行维）；不认识的 id 不出现，也不猜一个值。
// RecoveryComplete 必须显式上线（false 也有意义）：为 false（启动早期，持久受理记录尚未
// 恢复完）时，「不认识」不能判成 orphaned（S-001 §3.5 规则 1）。
type OwnerStatusResult struct {
	RecoveryComplete bool              `msgpack:"recovery_complete" json:"recovery_complete"`
	States           map[string]string `msgpack:"states" json:"states"`
}

// OwnerControlPayload 是 owner_control 的入参（R-029）：对一次已受理的执行做控制。
// Op 取 OwnerOp*；TTLMS 是本轮控制等待 owner 确认的上限（省略 = 不额外限制，
// 仍受服务 action timeout 约束）。
type OwnerControlPayload struct {
	ID    string `msgpack:"id" json:"id"`
	Op    string `msgpack:"op" json:"op"`
	TTLMS int64  `msgpack:"ttl_ms,omitempty" json:"ttl_ms,omitempty"`
}

// OwnerControlResult 是 owner_control 的回执（R-029）。
//
// Exec 是 owner 确认后的执行维：成功时分别为 paused / running / cancelled；
// 空串 = 已确认但未带状态维（调用方按约定值处理）；其它值 = 未确认（Reason 说明为什么，
// 例如「取消已受理，但在飞项还要跑完」）。失败必须走错误码（not_found / not_supported /
// deadline_exceeded …），不用结果字段假装成功。
type OwnerControlResult struct {
	ID     string `msgpack:"id" json:"id"`
	Exec   string `msgpack:"exec" json:"exec"`
	Reason string `msgpack:"reason,omitempty" json:"reason,omitempty"`
}

// ---------- 常驻目录（S-001 §3.6，同 v4） ----------

// ResidentItem 是常驻调用目录的一行（S-001 §3.6）：origin_session 是不透明会话 ID。
type ResidentItem struct {
	ID            string `msgpack:"id" json:"id"`
	Kind          string `msgpack:"kind" json:"kind"`
	Title         string `msgpack:"title,omitempty" json:"title,omitempty"`
	Observe       string `msgpack:"observe" json:"observe"`
	Exec          string `msgpack:"exec" json:"exec"`
	Phase         string `msgpack:"phase,omitempty" json:"phase,omitempty"`
	OwnerService  string `msgpack:"owner_service" json:"owner_service"`
	OriginSession string `msgpack:"origin_session,omitempty" json:"origin_session,omitempty"`
	CreatedAt     string `msgpack:"created_at" json:"created_at"`
	UpdatedAt     string `msgpack:"updated_at" json:"updated_at"`
}

// ResidentListPayload 是 resident_list 的入参：limit + 不透明游标。
type ResidentListPayload struct {
	Limit  int    `msgpack:"limit,omitempty" json:"limit,omitempty"`
	Cursor string `msgpack:"cursor,omitempty" json:"cursor,omitempty"`
}

// ResidentListResult 是 resident_list 的结果：Next 为空表示没有下一页。
type ResidentListResult struct {
	Items []ResidentItem `msgpack:"items" json:"items"`
	Next  string         `msgpack:"next,omitempty" json:"next,omitempty"`
}

// ---------- session → agent 的补报唤醒（第三步 M1；M1 与 M2 共用同一份线协议） ----------

// ResumePayload 是 session 发给 work.agent 的 resume 帧载荷：
// 通知 agent「有新事实入账，该继续推进了」。补报唤醒（M1）的 Trigger.Kind 是 "report"，
// Trigger.Item 是刚落库的账本消息 id；wake / store(wake:true) 的唤醒（M2 S1b）
// 带对应的触发 kind/item 与 Phase="reason"，不带 Report。
// agent 据此经 step_open / context / history 取权威记录，通知本身不是第二份真相。
// judgment 触发的 Trigger.Item 是 session 自有的 judgment_id，Report 为空。
// Work 是执行单元 id（与帧头 work 一致）。
type ResumePayload struct {
	Work    string        `msgpack:"work" json:"work"`
	Trigger Trigger       `msgpack:"trigger" json:"trigger"`
	Report  *ResumeReport `msgpack:"report,omitempty" json:"report,omitempty"`
	// Phase 是本帧通知 agent 去做什么（M2 S1b 加法字段）：reason = 单步推理
	// （step_open 认领后按回执的 phase 行事）；deliver 预留给对账的交付重发。
	// 省略 = M1 的补报通知语义（旧 reasoner 不认识该字段，忽略即可）。
	Phase string `msgpack:"phase,omitempty" json:"phase,omitempty"`
}

// WakePayload 是 wake 的入参（M2 S1b）：把一次触发持久化为待处理并尽力通知 work.agent。
// 已存在的触发不重复建；completed 的触发不重新打开。Kind 取既有触发词汇
// （user / report / retry / reflect / reminder …），Item 是已落库的触发条目 id。
type WakePayload struct {
	Work    string  `msgpack:"work" json:"work"`
	Trigger Trigger `msgpack:"trigger" json:"trigger"`
}

// WakeResult 是 wake 的回执：Pending=true 表示触发已登记为待处理（新建或既有），
// 并已尽力通知 agent（通知失败不影响该事实，对账兜底）；
// Pending=false 表示触发已 completed，不重新打开、不再通知。
type WakeResult struct {
	Pending bool `msgpack:"pending" json:"pending"`
}

// ResumeReport 是唤醒帧携带的补报摘要（与 report_receipts 落库的那条一致）：
// Phase 用账本词汇（accepted / approved / done / failed / timeout / cancelled），
// Final 标记终态；Data 是 owner 自定结构化补充解出的对象（解不出对象时省略，
// 权威字节仍在 report_receipts.data）。RemoteItemID 是 owner 的受理句柄（可空）。
type ResumeReport struct {
	SourceService string         `msgpack:"source_service" json:"source_service"`
	RemoteItemID  string         `msgpack:"remote_item_id,omitempty" json:"remote_item_id,omitempty"`
	CallID        string         `msgpack:"call_id" json:"call_id"`
	Phase         string         `msgpack:"phase" json:"phase"`
	Text          string         `msgpack:"text,omitempty" json:"text,omitempty"`
	Data          map[string]any `msgpack:"data,omitempty" json:"data,omitempty"`
	Final         bool           `msgpack:"final,omitempty" json:"final,omitempty"`
}

// ---------- 单步认领与提交（第三步 M2 S1a：step_open / step_commit） ----------

// StepOpenRequest 是 step_open 的入参：agent 认领一次触发并按范围取上下文。
// 触发不存在时由 session 按 kind 建为待处理；completed 只回 ACK；
// 他人持有未过期租约回 conflict。
type StepOpenRequest struct {
	Work    string  `msgpack:"work" json:"work"`
	Trigger Trigger `msgpack:"trigger" json:"trigger"`
}

// StepOpenResponse 是 step_open 的回执。
//   - Claimed=true：本次原子认领成功，ClaimID 是提交围栏（step_commit 必须原样带回），
//     LeaseUntil 是租约到期时间（RFC3339Nano）；
//   - Scope：上下文组装范围——入口根 work（无父 work）按任务（task），子 work 仍按 work；
//     Context 与 context 方法回执同类型（ContextResponse），来源范围说明在其 warnings 里；
//   - Phase：本步该做什么——reason（正常单步推理）/ redispatch（有已开账未受理的
//     调用，按原幂等键补派发，Redispatch 带原 call_id / 服务 / 动作 / input / sync）/
//     deliver（触发处于 completing，重发同一 deliver_id 的交付，Deliver 带原交付意图）；
//   - CompletedAck=true：触发已 completed，只补 ACK，不重新组装（Claimed=false）；
//   - Redispatch：已开账未受理、需要按原幂等键补派发的调用（原 call_id / 服务 /
//     动作 / 开账时保存的 input / sync；sync=true 的调用由 agent 本步内执行并补报）；
//   - Cap：这枚 work 当前保存的帧头能力令牌原文（第四步 D3-2）。reasoner 是无状态单步，
//     触发后续步骤的唤醒里没有令牌，只能由账本（work_open / 用户消息入账时存入）带回；
//     agent 派发工具、代表用户读写会话时按原样带上，自己不增权也不改写。省略 = 该 work
//     没有保存过令牌（帧头不带 cap，高危动作会在对端协议入口被拒）。
//     只在认领成功的回执里出现：completed-ack 没有要推进的步骤，也就不扩散令牌。
type StepOpenResponse struct {
	Claimed      bool             `msgpack:"claimed" json:"claimed"`
	ClaimID      string           `msgpack:"claim_id,omitempty" json:"claim_id,omitempty"`
	LeaseUntil   string           `msgpack:"lease_until,omitempty" json:"lease_until,omitempty"`
	Scope        string           `msgpack:"scope,omitempty" json:"scope,omitempty"`
	Context      *ContextResponse `msgpack:"context,omitempty" json:"context,omitempty"`
	Phase        string           `msgpack:"phase" json:"phase"`
	Redispatch   []RedispatchItem `msgpack:"redispatch,omitempty" json:"redispatch,omitempty"`
	CompletedAck bool             `msgpack:"completed_ack,omitempty" json:"completed_ack,omitempty"`
	Deliver      *DeliveryIntent  `msgpack:"deliver,omitempty" json:"deliver,omitempty"`
	Warnings     []string         `msgpack:"warnings,omitempty" json:"warnings,omitempty"`
	Cap          string           `msgpack:"cap,omitempty" json:"cap,omitempty"`
	// Judgment 是 judgment 触发的本地判断只读投影；只填顶层，不在内嵌 Context 重复
	// （零值省略，其余触发与旧响应语义不变）。
	Judgment *LocalJudgmentView `msgpack:"judgment,omitempty" json:"judgment,omitempty"`
}

// RedispatchItem 是一次需要补派发的调用：CallID 是原幂等键（重发不得换键），
// Input 是 call_open 时保存的派发载荷原样。
// Sync 是 M2 S2-2 的加法字段：该调用开账时保存的同步标志（calls.sync）。
// 执行端仍须逐项申请派发许可。同步调用只有尚未获过许可时才可执行，
// 结果用 report_result 补报。异步重发沿用原幂等键，由工具直接补报。
type RedispatchItem struct {
	// 重用已发许可的异步调用带开账时间和原截止时间。两个字段同时为零表示首次派发。
	RetrySinceMS int64              `msgpack:"retry_since_ms,omitempty" json:"retry_since_ms,omitempty"`
	RetryUntilMS int64              `msgpack:"retry_until_ms,omitempty" json:"retry_until_ms,omitempty"`
	CallID       string             `msgpack:"call_id" json:"call_id"`
	Service      string             `msgpack:"service" json:"service"`
	Action       string             `msgpack:"action,omitempty" json:"action,omitempty"`
	Input        msgpack.RawMessage `msgpack:"input,omitempty" json:"input,omitempty"`
	Sync         bool               `msgpack:"sync,omitempty" json:"sync,omitempty"`
}

// StepCommitRequest 是 step_commit 的入参：单事务落账本步结果并释放认领。
// ClaimID 必须等于该触发当前存活租约的 claim_id，否则 conflict 且零副作用。
// Reasoning 是模型的思考文本（可选，落为 reasoning 消息）；Outcome 三选一。
type StepCommitRequest struct {
	Work      string      `msgpack:"work" json:"work"`
	Trigger   Trigger     `msgpack:"trigger" json:"trigger"`
	ClaimID   string      `msgpack:"claim_id" json:"claim_id"`
	Reasoning *LLMMessage `msgpack:"reasoning,omitempty" json:"reasoning,omitempty"`
	Outcome   StepOutcome `msgpack:"outcome" json:"outcome"`
}

// StepOutcome 是本步结果，四选一（恰好一个非空，多填 / 全空都非法）：
// calls（还要派工具）/ final（最终交付）/ parked（停车，等后续事件）/
// failed（本步失败：失败原文落 reasoning、触发收口、work 置 stalled；只增字段）。
type StepOutcome struct {
	Calls  *StepCalls  `msgpack:"calls,omitempty" json:"calls,omitempty"`
	Final  *StepFinal  `msgpack:"final,omitempty" json:"final,omitempty"`
	Parked *StepParked `msgpack:"parked,omitempty" json:"parked,omitempty"`
	Failed *StepFailed `msgpack:"failed,omitempty" json:"failed,omitempty"`
}

// StepCalls：assistant 消息 + 工具调用轨迹 + calls 行；触发置 completed，
// 后续由补报唤醒下一步。ToolCalls 里的 ID 由调用方给（模型侧配对位），
// 账本 call_id 由 session 在落账时分配并随回执返回。
type StepCalls struct {
	Text      string         `msgpack:"text,omitempty" json:"text,omitempty"`
	ToolCalls []LLMToolCall  `msgpack:"tool_calls" json:"tool_calls"`
	Judgement *StepJudgement `msgpack:"judgement,omitempty" json:"judgement,omitempty"`
}

// StepFinal：assistant 消息 + 交付意图行（deliver_id 由 (work, trigger) 确定），
// 触发置 completing 等入口确认；Silent=true 时不建交付意图，直接收口（completed）。
type StepFinal struct {
	Text      string         `msgpack:"text" json:"text"`
	Judgement *StepJudgement `msgpack:"judgement,omitempty" json:"judgement,omitempty"`
	Silent    bool           `msgpack:"silent,omitempty" json:"silent,omitempty"`
}

// StepParked：文本落为 reasoning 消息；缺判定时 session 登记催办触发
// （kind=reminder，同一 work 最多两次，超过后按「继续」记账）；触发置 completed。
type StepParked struct {
	Text      string         `msgpack:"text,omitempty" json:"text,omitempty"`
	Reason    string         `msgpack:"reason" json:"reason"`
	Judgement *StepJudgement `msgpack:"judgement,omitempty" json:"judgement,omitempty"`
}

// StepFailed：本步失败（模型调用失败等）的 outcome 分支（只增字段）。
// Text 是失败原文（必填，非空），session 以 kind=reasoning、meta.step_failed=true 落账，
// 同一事务里收口触发并把 work 合法迁移到 stalled；不自动重试、不建交付意图。
type StepFailed struct {
	Text string `msgpack:"text" json:"text"`
}

// StepJudgement 是模型对任务完成情况的判定（并入 outcome；形状参照 reasoner
// 现有 task_status 的参数：status 取 done / continue，title / note / silent 可选）。
type StepJudgement struct {
	Status string `msgpack:"status" json:"status"`
	Title  string `msgpack:"title,omitempty" json:"title,omitempty"`
	Note   string `msgpack:"note,omitempty" json:"note,omitempty"`
	Silent bool   `msgpack:"silent,omitempty" json:"silent,omitempty"`
}

// StepCommitResponse 是 step_commit 的回执：
// Calls 逐个工具调用给出账本 call_id 与状态（new=本次开账 / exists=同触发重放命中既有行）；
// Deliver 只在 final 且非静默时出现（reasoner 据此向入口 deliver，幂等键 = deliver_id）。
type StepCommitResponse struct {
	Calls   []CallCommitItem `msgpack:"calls,omitempty" json:"calls,omitempty"`
	Deliver *DeliveryIntent  `msgpack:"deliver,omitempty" json:"deliver,omitempty"`
}

// CallCommitItem 是一次工具调用的开账回执。Index 对应请求里 tool_calls 的下标；
// State 取 new / exists（去重键 (work, trigger, index)，同触发重放不重复开账）。
type CallCommitItem struct {
	Index  int    `msgpack:"index" json:"index"`
	CallID string `msgpack:"call_id" json:"call_id"`
	State  string `msgpack:"state" json:"state"`
}

// DeliveryIntent 是交付意图（deliveries 表的一行投影）：DeliverID 由
// (work, trigger) 确定，重发同一触发永远是同一个 id；Payload 是 deliver 的载荷。
type DeliveryIntent struct {
	DeliverID string         `msgpack:"deliver_id" json:"deliver_id"`
	Payload   DeliverPayload `msgpack:"payload" json:"payload"`
}

// ---------- A2A 消息（待 WP-3.1 账本契约定稿后随 C 类搬迁） ----------

// A2AMessage 是 memory work_messages 的一行（读取视图，正文来自 messages 表）。
type A2AMessage struct {
	ID     string   `msgpack:"id" json:"id"`
	WorkID string   `msgpack:"work_id,omitempty" json:"work_id,omitempty"`
	From   ActorRef `msgpack:"from,omitempty" json:"from,omitempty"`
	Body   string   `msgpack:"body,omitempty" json:"body,omitempty"`
}

// ActorRef 是线上的 actor 引用（与 spv2.Ref 同形，避免 protocol 依赖 spv2）。
type ActorRef struct {
	Kind string `msgpack:"kind,omitempty" json:"kind,omitempty"`
	ID   string `msgpack:"id,omitempty" json:"id,omitempty"`
}
