package protocol

import (
	"fmt"
	"math"
	"strings"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/spv2"
)

// Provide 描述服务对外提供的一个动作（“接受什么输入、有什么输出”）。
type Provide struct {
	Action string `msgpack:"action"`
	Input  string `msgpack:"input,omitempty"`
	Output string `msgpack:"output,omitempty"`
	// Tool 显式声明该动作是否作为 LLM 工具暴露给模型（默认 false）。
	// 工具名 = <service>__<action>；链机制保留动作与调试动作即便声明也不暴露（第二道闸）。
	Tool bool `msgpack:"tool,omitempty"`
	// LongRunning 显式声明该动作是“受理即回执”：响应只表示已受理（带回句柄 item_id），
	// 后续进展由该服务以 report_result 补报送达（可能晚于调用方收尾）。
	LongRunning bool `msgpack:"long_running,omitempty"`
	// Batchable 显式声明该动作可被 batch 服务批量调用（默认 false）。
	// 与 Tool 同一套哲学：能力由服务自己表态，不由调度方猜。
	Batchable bool `msgpack:"batchable,omitempty"`
}

// ProvidesFromMethods 由已注册的 method 声明派生名册的 provides 列表。
//
// 名册迁移后 method 是**唯一**声明：Action = method 名；Tool / LongRunning / Batchable
// 取 method 上的同名标志；Input / Output 取各自 JSON Schema 顶层的 description
// （散文迁进 Schema 后的家，没有就留空）。
//
// 骨架（service.Config.Provides == nil）与设置中心自己的名册条目都调用它——
// 派生规则只有这一份实现，避免两处漂移。
func ProvidesFromMethods(methods []spv2.Method) []Provide {
	out := make([]Provide, 0, len(methods))
	for _, m := range methods {
		out = append(out, Provide{
			Action:      m.Name,
			Input:       SchemaDescription(m.Input),
			Output:      SchemaDescription(m.Output),
			Tool:        m.Tool,
			LongRunning: m.LongRunning,
			Batchable:   m.Batchable,
		})
	}
	return out
}

// SchemaDescription 取 JSON Schema 顶层的 description（没有就留空）。
func SchemaDescription(schema map[string]any) string {
	if schema == nil {
		return ""
	}
	desc, _ := schema["description"].(string)
	return desc
}

// Setting 是服务的一个可设置项。
// 三种声明（互斥）：
//   - 普通项：值由设置中心保管（覆盖值落盘于中心），注册时全量对齐下发；
//   - Secret（`Secret`）：值**不进设置中心**（不落盘、不回显、list 恒回空串）——
//     中心只转发一次，由**用它服务自己**持久化（见 service 骨架的 HandleSecret）；
//     `Set` 表示该服务当前是否已有值（面板据此显示「已设置」，值本身永不上线）；
//   - ReadOnly（`ReadOnly`）：启动参数带起来的只读值，进面板可见但不可改（`Default` 即启动值）。
type Setting struct {
	Key      string `msgpack:"key"`
	Default  string `msgpack:"default,omitempty"`
	Secret   bool   `msgpack:"secret,omitempty"`
	ReadOnly bool   `msgpack:"readonly,omitempty"`
	Set      bool   `msgpack:"set,omitempty"` // 仅 Secret 有意义：服务侧当前是否已有值
	// 以下是给**人**看的部分（可选；缺省时面板退回显示 Key）。
	Label   string   `msgpack:"label,omitempty"`   // 中文名，如「单文件大小上限」
	Hint    string   `msgpack:"hint,omitempty"`    // 一句话：改它会发生什么
	Kind    string   `msgpack:"kind,omitempty"`    // bool | number | enum | textarea | text | service | optional-service（缺省 text）
	Options []string `msgpack:"options,omitempty"` // Kind=enum 的候选值
	Unit    string   `msgpack:"unit,omitempty"`    // Kind=number 的单位符号（ms/MB/KB/chars/count），面板翻成人话
}

// RegisterPayload 是 register 请求的 payload：服务名片。
type RegisterPayload struct {
	Name        string        `msgpack:"name"`
	Addr        string        `msgpack:"addr"`
	Title       string        `msgpack:"title,omitempty"` // 中文短名（面板导航用），如「审批」
	Description string        `msgpack:"description,omitempty"`
	Provides    []Provide     `msgpack:"provides,omitempty"`
	Methods     []spv2.Method `msgpack:"methods,omitempty"` // 完整 method 声明（含 input/output JSON Schema）；只增不改
	Settings    []Setting     `msgpack:"settings,omitempty"`
	HeartbeatMS int64         `msgpack:"heartbeat_ms,omitempty"` // 心跳间隔（毫秒；0 = 未声明，中心用默认）
}

// ServiceCard 是 roster 中一个服务的公开部分。
type ServiceCard struct {
	Name        string        `msgpack:"name"`
	Addr        string        `msgpack:"addr"`
	Title       string        `msgpack:"title,omitempty"` // 中文短名（面板导航用）
	Description string        `msgpack:"description,omitempty"`
	Provides    []Provide     `msgpack:"provides,omitempty"`     // 过渡期兼容字段；新消费方应优先读 Methods
	Methods     []spv2.Method `msgpack:"methods,omitempty"`      // 完整 method 声明（含 input/output JSON Schema）
	HeartbeatMS int64         `msgpack:"heartbeat_ms,omitempty"` // 心跳间隔（毫秒；离线判定用）
}

// Card 返回名片去掉私有部分（settings）后的公开视图。
func (r RegisterPayload) Card() ServiceCard {
	return ServiceCard{
		Name:        r.Name,
		Addr:        r.Addr,
		Title:       r.Title,
		Description: r.Description,
		Provides:    r.Provides,
		Methods:     r.Methods,
		HeartbeatMS: r.HeartbeatMS,
	}
}

// 名册 methods 的体积上限：register 时校验，超限拒绝注册（不静默截断）。
const (
	// MaxMethodSchemaBytes 是单个 method 的 input + output Schema 按 MessagePack 编码后的上限。
	MaxMethodSchemaBytes = 16 << 10
	// MaxCardMethodsBytes 是整张名片全部 methods 按 MessagePack 编码后的上限。
	MaxCardMethodsBytes = 256 << 10
)

// MethodSizeError 是一次 methods 体积校验失败的机器可读描述。
// Scope=method 时 Actual 是该 method 的 input+output 字节数、Method 是它的名字；
// Scope=card 时 Actual 是整张名片全部 methods 的字节数，Method 是其中最大的一个（便于定位）。
type MethodSizeError struct {
	Scope  string
	Method string
	Actual int
	Limit  int
}

func (e *MethodSizeError) Error() string {
	if e.Scope == "method" {
		return fmt.Sprintf("method %q 的 input+output Schema 共 %d 字节，超过上限 %d 字节", e.Method, e.Actual, e.Limit)
	}
	return fmt.Sprintf("名片全部 methods 共 %d 字节，超过上限 %d 字节（最大的是 method %q）", e.Actual, e.Limit, e.Method)
}

// Details 返回注册拒绝回执里要带的细节（方法名、实际字节数、上限）。
func (e *MethodSizeError) Details() map[string]any {
	d := map[string]any{
		"scope":        e.Scope,
		"actual_bytes": e.Actual,
		"limit_bytes":  e.Limit,
	}
	if e.Method != "" {
		d["method"] = e.Method
	}
	return d
}

// ValidateMethodsSize 按名册注册上限校验 methods：单个 method 的 input+output
// Schema ≤ 16 KiB，整张名片全部 methods ≤ 256 KiB（均为 MessagePack 编码后的字节数）。
// 超限返回 *MethodSizeError，调用方把它翻成 invalid_argument 并带上 Details。
func ValidateMethodsSize(methods []spv2.Method) error {
	largest, largestBytes := "", 0
	for _, m := range methods {
		n, err := methodSchemaBytes(m)
		if err != nil {
			return err
		}
		if n > largestBytes {
			largest, largestBytes = m.Name, n
		}
		if n > MaxMethodSchemaBytes {
			return &MethodSizeError{Scope: "method", Method: m.Name, Actual: n, Limit: MaxMethodSchemaBytes}
		}
	}
	total, err := EncodedMethodsBytes(methods)
	if err != nil {
		return err
	}
	if total > MaxCardMethodsBytes {
		return &MethodSizeError{Scope: "card", Method: largest, Actual: total, Limit: MaxCardMethodsBytes}
	}
	return nil
}

// EncodedMethodsBytes 返回 methods 按 MessagePack 编码后的字节数（注册上限的度量口径）。
func EncodedMethodsBytes(methods []spv2.Method) (int, error) {
	raw, err := msgpack.Marshal(methods)
	if err != nil {
		return 0, fmt.Errorf("methods 无法按 MessagePack 编码: %w", err)
	}
	return len(raw), nil
}

// methodSchemaBytes 返回单个 method 的 input+output Schema 编码后的字节数。
func methodSchemaBytes(m spv2.Method) (int, error) {
	raw, err := msgpack.Marshal(map[string]any{"input": m.Input, "output": m.Output})
	if err != nil {
		return 0, fmt.Errorf("method %q 的 Schema 无法按 MessagePack 编码: %w", m.Name, err)
	}
	return len(raw), nil
}

// RosterPayload 是全局服务清单（register 响应与 roster 事件共用）。
type RosterPayload struct {
	Services []ServiceCard `msgpack:"services"`
	Revision int64         `msgpack:"revision"`
}

// HeartbeatPayload 是报活 payload。
type HeartbeatPayload struct {
	Status string `msgpack:"status,omitempty"`
}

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
type TaskFinishPayload struct {
	TaskID string `msgpack:"task_id"`
	Name   string `msgpack:"name,omitempty"`
}

// TaskRenamePayload 改任务名（进行中的任务也可以改：模型判定时顺手把标题写准）。
type TaskRenamePayload struct {
	TaskID string `msgpack:"task_id"`
	Name   string `msgpack:"name"`
}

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
type TaskContext struct {
	ConversationID string    `msgpack:"conversation_id,omitempty"`
	Messages       []Message `msgpack:"messages"`
	Boss           string    `msgpack:"boss,omitempty"`
	Task           *Task     `msgpack:"task,omitempty"`
	// TaskName 是入口服务给"这一轮该开什么任务"想的名字（可选）。
	// 为什么不在记忆侧从正文推：上下文里的用户消息可能带来源标注前缀（Sender.Label），
	// 取第一行会取出一串标签，而任务名会显示在界面的会话树里。为空则沿用旧规则。
	TaskName string `msgpack:"task_name,omitempty"`
}

// MessagePayload 是 message 的入参（spec §7.1）：统一的人类/agent 消息。
type MessagePayload struct {
	Text         string  `msgpack:"text" json:"text"`
	Sender       *Sender `msgpack:"sender,omitempty" json:"sender,omitempty"`
	Intent       string  `msgpack:"intent,omitempty" json:"intent,omitempty"`
	ReplyTo      string  `msgpack:"reply_to,omitempty" json:"reply_to,omitempty"`
	Conversation string  `msgpack:"conversation,omitempty" json:"conversation,omitempty"`
	// Work 是 A2A 目标 work（agent 发给另一个 work 时用；为空 = 当前会话任务）。
	Work string `msgpack:"work,omitempty" json:"work,omitempty"`
	// Images / Files / Notes 是链入口随消息投递的引用（入口把附件拼进 text 是另一条路，
	// 这里保留结构化引用给需要精确 id 的入口）。
	// Stream 请求把这一轮 LLM 的 token 增量与终态以 stream 帧回给调用方（spec §16.3 的生产实现；
	// 需要 LLM 客户端支持流式，Fake 与 DeepSeek 客户端都已实现）。
	Stream bool     `msgpack:"stream,omitempty" json:"stream,omitempty"`
	Images []string `msgpack:"images,omitempty" json:"images,omitempty"`
	Files  []string `msgpack:"files,omitempty" json:"files,omitempty"`
	Notes  []string `msgpack:"notes,omitempty" json:"notes,omitempty"`
}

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
type StorePayload struct {
	ConversationID string `msgpack:"conversation_id"`
	// Work 是 v2 契约里的执行单元 id（S-001 §4.2）；旧调用方为空时由 memory 按任务回填。
	Work    string `msgpack:"work,omitempty"`
	Boss    string `msgpack:"boss,omitempty"`
	Role    string `msgpack:"role"`
	Content string `msgpack:"content"`
	Kind    string `msgpack:"kind,omitempty"`
	Meta    string `msgpack:"meta,omitempty"`
	Seq     int64  `msgpack:"seq,omitempty"`
	TaskID  string `msgpack:"task_id,omitempty"`
	// TaskName 是入口服务给这条用户消息想的任务名（可选）。
	// 为什么需要它：正文可能带来源标注前缀（见 Sender.Label），从正文第一行推任务名会推出一串标签，
	// 而任务名会显示在界面的会话树里。入口服务知道人话标题是什么，就顺手给出；
	// 为空则沿用记忆侧"取正文第一行"的旧规则（保持老调用方行为不变）。
	//
	// 【deprecated：P2 起任务名只走 work_open（protocol.WorkOpenPayload.TaskName）；字段保留系协议只增不改，勿再填充】
	// memory 侧没有任何代码读 store 的这个字段；qq 的只记录路径已停填（reasoner 代写记忆时仍会带上，无害但不再是契约）。
	// 字段删除属协议破坏性变更，未批准前保留原样（线上仍可解析）。决定与理由见 TODO.md「文档残差」。
	TaskName string `msgpack:"task_name,omitempty"`
	// 以下是记忆中心 v2（S-001 §3.0）的可选字段（只增不改；老调用方不填即保持旧行为）：
	// ClientItemID 是调用方生成的幂等键，形成规则见 S-001 §3.0 规则 5
	// （用户/助手 = <entry_service>:<entry_item_id>；补报 = report:<source_service>:<report_id>；其它 = 复用的 ULID）。
	ClientItemID string `msgpack:"client_item_id,omitempty" json:"client_item_id,omitempty"`
	// Visibility 是消息可见性：work（默认）/ thread / task；跨 work 读取默认不可见（INV-14）。
	Visibility string `msgpack:"visibility,omitempty" json:"visibility,omitempty"`
	// Report 只在补报路径携带：report_receipts 的幂等元数据与 phase/final/data（S-001 §4.3）。
	Report *StoreReport `msgpack:"report,omitempty" json:"report,omitempty"`
}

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
// 推给**声明了 provides=progress** 的入口方（门户）。收到即渲染，不必等最终答复。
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
type Sender struct {
	Channel   string `msgpack:"channel,omitempty" json:"channel,omitempty"`       // private / group
	ID        string `msgpack:"id,omitempty" json:"id,omitempty"`                 // 发送者 id（QQ 号）
	Name      string `msgpack:"name,omitempty" json:"name,omitempty"`             // 昵称或群名片（取不到就空）
	GroupID   string `msgpack:"group_id,omitempty" json:"group_id,omitempty"`     // 群号（Channel=group 时有）
	GroupName string `msgpack:"group_name,omitempty" json:"group_name,omitempty"` // 群名（取不到就空）
	GroupSize int    `msgpack:"group_size,omitempty" json:"group_size,omitempty"` // 扩散面：这条消息多少人能看见（0 = 未知）
	Owner     bool   `msgpack:"owner,omitempty" json:"owner,omitempty"`           // 发送者是不是主人本人
	Mentioned bool   `msgpack:"mentioned,omitempty" json:"mentioned,omitempty"`   // 这条有没有点到智能体（群里的 @；私聊恒为真）
}

// Label 把来源标注渲染成一行**给人也给模型看**的标签，例如：
//
//	[私聊 · 主人(2271917353)]
//	[群聊 · 群「编程交流」(67890) · 12 人可见 · 张三(12345) · 非主人 · 未@我]
//
// 为什么渲染放在协议包里：这段文本会被写进记忆（入口服务可能直接落库，推理侧也会落库），
// 同一件事只能有一份实现——否则同一个群的两条记录会带着两种标签，模型读到的历史自相矛盾。
// 标签是**事实**（谁/哪里/多少人看得见），不含任何策略判断。
//
// 缺失的项宁可不写也不编：群名没有就只写群号，人数不知道就写「人数未知」——
// 模型据此判断"能不能往外说"，猜错的方向必须是保守的。
func (s *Sender) Label() string {
	if s == nil {
		return ""
	}
	parts := make([]string, 0, 7)
	switch s.Channel {
	case "private":
		parts = append(parts, "私聊")
	case "group":
		parts = append(parts, "群聊")
	case "":
		// 没给渠道：只写知道的那几项（不写"未知渠道"这种废话）
	default:
		parts = append(parts, s.Channel)
	}
	if s.Channel == "group" {
		switch {
		case s.GroupName != "" && s.GroupID != "":
			parts = append(parts, fmt.Sprintf("群「%s」(%s)", s.GroupName, s.GroupID))
		case s.GroupName != "":
			parts = append(parts, "群「"+s.GroupName+"」")
		case s.GroupID != "":
			parts = append(parts, "群 "+s.GroupID)
		default:
			parts = append(parts, "群（未知）")
		}
		if s.GroupSize > 0 {
			parts = append(parts, fmt.Sprintf("%d 人可见", s.GroupSize))
		} else {
			parts = append(parts, "人数未知")
		}
	}
	switch {
	case s.Name != "" && s.ID != "":
		parts = append(parts, fmt.Sprintf("%s(%s)", s.Name, s.ID))
	case s.ID != "":
		parts = append(parts, s.ID)
	case s.Name != "":
		parts = append(parts, s.Name)
	}
	if s.Channel != "" {
		if s.Owner {
			parts = append(parts, "主人")
		} else {
			parts = append(parts, "非主人")
		}
	}
	if s.Channel == "group" {
		if s.Mentioned {
			parts = append(parts, "已@我")
		} else {
			parts = append(parts, "未@我")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "[" + strings.Join(parts, " · ") + "]"
}

// ClampTaskName 把任务名压成一行、截到 24 个字（超出补省略号）。空串 = 没有可用的名字。
//
// 为什么这条规则住在协议包里：任务名会显示在界面会话树里，而**谁都能建任务**——
// 入口服务（qq 的"只记录不推理"路径）直接落库，推理侧（reasoner）代写记忆，记忆服务自己
// 从正文兜底时也要用同一把尺子。三份实现迟早会分叉成三种长度，同一个任务在两处两个名字。
func ClampTaskName(name string) string {
	line := strings.Join(strings.Fields(name), " ")
	if line == "" {
		return ""
	}
	if runes := []rune(line); len(runes) > 24 {
		return string(runes[:24]) + "…"
	}
	return line
}

// MessageMeta 把「谁说的 + 附件 id」整理成落库记录的结构化 meta（无内容时返回 nil）。
//
// 正文里的标签（Sender.Label）给人也给模型看，meta 留给程序读：入口服务直接落库（qq 的
// 只记录路径）与推理侧代写记忆（reasoner）必须写出**同一个形状**——否则同一个群的两条记录
// 一条有结构化来源、一条没有，"谁说过话"就变成半份数据。附件 id 只在有时才写，空数组不占位置。
func MessageMeta(sender *Sender, images, files []string) map[string]any {
	if sender == nil && len(images) == 0 && len(files) == 0 {
		return nil
	}
	meta := map[string]any{}
	if sender != nil {
		meta["sender"] = sender
	}
	if len(images) > 0 {
		meta["images"] = images
	}
	if len(files) > 0 {
		meta["files"] = files
	}
	return meta
}

// ---------- 交付与图片 ----------

// DeliverPayload 是 deliver（链终点 → 结果归属方）的 payload：最终文本 + 会话标识（归属方据此路由回复）。
type DeliverPayload struct {
	Text           string `msgpack:"text"`
	ConversationID string `msgpack:"conversation_id,omitempty"`
	TaskID         string `msgpack:"task_id,omitempty"` // 这条答复属于哪个任务（门户据此刻画）
}

// ImageSavePayload 是 images.save 的 payload：URL 与 base64 二选一。
type ImageSavePayload struct {
	URL  string `msgpack:"url,omitempty"`
	Data string `msgpack:"data,omitempty"` // base64（不含 data: 前缀）
	Mime string `msgpack:"mime,omitempty"` // 可选，缺省时探测
}

// ImageSaveResult 是 images.save 的结果。
type ImageSaveResult struct {
	ID   string `msgpack:"id"`
	Mime string `msgpack:"mime"`
	Size int64  `msgpack:"size"`
}

// ImageFetchPayload 是 images.fetch 的 payload。
//
// 三种取法（坐标一律是**原图像素**）：
//   - 只给 id：返回原图（服务间调用用，例如 reasoner 把用户刚发的图内联给 LLM）
//   - 给 max_side：返回缩略图（长边不超过 max_side）
//   - 给 x1,y1,x2,y2：返回该矩形内的原图（超过上限会等比缩小，并由 downscaled 说明）
//
// 只给一半坐标（例如只有 x1,y1）时，右下角补成原图边界——方便模型只给左上角。
type ImageFetchPayload struct {
	ID string `msgpack:"id"`
	// X1/Y1/X2/Y2 是查看窗口（原图坐标，左闭右开）。全 0 = 不裁剪。
	X1 int `msgpack:"x1,omitempty"`
	Y1 int `msgpack:"y1,omitempty"`
	X2 int `msgpack:"x2,omitempty"`
	Y2 int `msgpack:"y2,omitempty"`
	// MaxSide 是返回图的长边上限（像素）；0 = 默认 768。
	MaxSide int `msgpack:"max_side,omitempty"`
}

// ImageFetchResult 是 images.fetch / images.fetch_full 的结果（存入时二进制，取时转 base64）。
type ImageFetchResult struct {
	ID   string `msgpack:"id"`
	Mime string `msgpack:"mime"`
	Data string `msgpack:"data"` // base64（不含 data: 前缀）
	Size int64  `msgpack:"size"` // 原图字节数（存储里的那份）
	// 下面这些让模型能「平移窗口」：原图多大、这次返回的是哪块、多大。
	OriginalWidth  int  `msgpack:"original_width,omitempty"`
	OriginalHeight int  `msgpack:"original_height,omitempty"`
	Width          int  `msgpack:"width,omitempty"`
	Height         int  `msgpack:"height,omitempty"`
	X1             int  `msgpack:"x1,omitempty"`
	Y1             int  `msgpack:"y1,omitempty"`
	X2             int  `msgpack:"x2,omitempty"`
	Y2             int  `msgpack:"y2,omitempty"`
	Downscaled     bool `msgpack:"downscaled,omitempty"`
	// DataBytes 是这次返回的二进制字节数（base64 之前的）。
	DataBytes int `msgpack:"data_bytes,omitempty"`
}

// ---------- 文件链（files 服务） ----------

// FileSavePayload 是 files.save 的 payload：URL 与 base64 二选一；filename 必填
// （占位展示与文本类判断用——文件与图片的结构差异就在名字）。
type FileSavePayload struct {
	URL      string `msgpack:"url,omitempty"`
	Data     string `msgpack:"data,omitempty"` // base64（不含 data: 前缀）
	Filename string `msgpack:"filename"`
	Mime     string `msgpack:"mime,omitempty"` // 可选，缺省时探测
}

// FileSaveResult 是 files.save 的结果。
type FileSaveResult struct {
	ID       string `msgpack:"id"`
	Filename string `msgpack:"filename"`
	Mime     string `msgpack:"mime"`
	Size     int64  `msgpack:"size"`
}

// FileFetchPayload 是 files.fetch 的 payload。
type FileFetchPayload struct {
	ID string `msgpack:"id"`
}

// FileFetchResult 是 files.fetch 的结果（存入时二进制，取时转 base64）。
type FileFetchResult struct {
	ID       string `msgpack:"id"`
	Filename string `msgpack:"filename"`
	Mime     string `msgpack:"mime"`
	Data     string `msgpack:"data"` // base64（不含 data: 前缀）
	Size     int64  `msgpack:"size"`
}

// FileReadPayload 是 files.read 的 payload：读取文件的文本内容（LLM 工具，凭 id 自取）。
// offset / limit 可选；省略时从开头读到 read_max_chars，与旧行为一致。
type FileReadPayload struct {
	ID     string `msgpack:"id"`
	Offset int    `msgpack:"offset,omitempty"` // 起始字符（rune）
	Limit  int    `msgpack:"limit,omitempty"`  // 本次最多返回多少字；0 = read_max_chars
}

// FileReadResult 是 files.read 的结果：文本类文件的内容（超长按 read.max_chars 截断）；
// 二进制文件不支持阅读——以错误形式回绝，不返回本结构。
type FileReadResult struct {
	ID        string `msgpack:"id"`
	Filename  string `msgpack:"filename"`
	Text      string `msgpack:"text"`
	Truncated bool   `msgpack:"truncated"` // true = 内容被截断，未给全（模型可据此决定后续动作）
	// Total 是完整可见文本的字符数（rune）；Next 非 0 表示还有下一块，续读时把它当 offset。
	Total int `msgpack:"total,omitempty"`
	Next  int `msgpack:"next,omitempty"`
	// Warnings 是“读到了但结果不完整/需注意”的事（例如某个工作表读取失败）。
	Warnings []string `msgpack:"warnings,omitempty"`
}

// FileWriteEdit 是一次单元格写入：A1 风格坐标 + 值（v0 统一字符串）。
type FileWriteEdit struct {
	Cell  string `msgpack:"cell"`
	Value string `msgpack:"value"`
}

// FileWritePayload 是 files.write 的 payload：编辑 xlsx 的单元格（就地修改权威副本）。
type FileWritePayload struct {
	ID    string          `msgpack:"id"`
	Sheet string          `msgpack:"sheet"`
	Edits []FileWriteEdit `msgpack:"edits"`
}

// FileWriteResult 是 files.write 的结果：实际写入的单元格数。
type FileWriteResult struct {
	ID      string `msgpack:"id"`
	Sheet   string `msgpack:"sheet"`
	Updated int    `msgpack:"updated"`
}

// WordEditOperation 是 files.edit_word 的一次操作。
// v0 仅支持 op="replace"；后续可通过新增 op 类型扩展复杂编辑能力。
type WordEditOperation struct {
	Op  string `msgpack:"op"`            // 操作类型：replace
	Old string `msgpack:"old,omitempty"` // replace 时被替换的文本
	New string `msgpack:"new,omitempty"` // replace 时的新文本
}

// FileWordEditPayload 是 files.edit_word 的 payload：就地修改 .docx 正文。
type FileWordEditPayload struct {
	ID         string              `msgpack:"id"`
	Operations []WordEditOperation `msgpack:"operations"`
}

// FileWordEditResult 是 files.edit_word 的结果：实际替换的条数。
type FileWordEditResult struct {
	ID       string `msgpack:"id"`
	Replaced int    `msgpack:"replaced"`
}

// ---------- 文档模型链（按节点地址读 / 改；P0 起为 .docx） ----------
//
// 与 edit_word 的差别：edit_word 是"整篇字符串替换"（命中几处改几处），
// 这一组是"先看结构 → 定位节点 → 只改那一处 → 能证明只改了那一处"。

// DocOutlinePayload 是 files.outline 的 payload：先看目录，再决定读哪段。
type DocOutlinePayload struct {
	ID    string `msgpack:"id"`
	Depth int    `msgpack:"depth,omitempty"` // 1（默认）= 只列正文块；2 = 展开表格到单元格段落
}

// DocNode 是结构树上的一个节点（与 docmodel.Node 一一对应的线上形态）。
type DocNode struct {
	ID          string    `msgpack:"id"`
	Type        string    `msgpack:"type"` // paragraph / table / row / cell
	Text        string    `msgpack:"text,omitempty"`
	Level       int       `msgpack:"level,omitempty"`
	Truncated   bool      `msgpack:"truncated,omitempty"`
	ExactAnchor string    `msgpack:"exact_anchor,omitempty"` // 原始文本指纹（range 编辑用）
	Children    []DocNode `msgpack:"children,omitempty"`
}

// DocOutlineResult 是 files.outline 的结果：结构树 + 规模 + 整篇指纹。
// digest 是整篇可见文本的指纹，后续 patch 可把它当 anchor 用（防止照着旧目录改）。
type DocOutlineResult struct {
	ID          string    `msgpack:"id"`
	DocKind     string    `msgpack:"doc_kind"`     // docx（未来 pdf / xlsx / pptx）
	Digest      string    `msgpack:"digest"`       // 规范化空白后的整篇指纹
	ExactDigest string    `msgpack:"exact_digest"` // 未折叠空白的整篇指纹（range 编辑乐观锁）
	Nodes       []DocNode `msgpack:"nodes"`
	NodeCount   int       `msgpack:"node_count"`
	Chars       int       `msgpack:"chars"`
	Tables      int       `msgpack:"tables,omitempty"`
	Parts       int       `msgpack:"parts,omitempty"`
	Warnings    []string  `msgpack:"warnings,omitempty"`
}

// DocReadPayload 是 files.read_range 的 payload：按节点分页读，绕开 read 的字数上限。
type DocReadPayload struct {
	ID     string `msgpack:"id"`
	Node   string `msgpack:"node,omitempty"`   // 空 = 整篇（段落以换行分隔）
	Offset int    `msgpack:"offset,omitempty"` // 起始字符（rune）
	Limit  int    `msgpack:"limit,omitempty"`  // 本次最多返回多少字；0 = 默认 4000
}

// DocReadResult 是 files.read_range 的结果：next 非 0 表示还有下一块，续读带上它当 offset。
type DocReadResult struct {
	ID          string `msgpack:"id"`
	DocKind     string `msgpack:"doc_kind"`
	Digest      string `msgpack:"digest"`
	ExactDigest string `msgpack:"exact_digest"`
	Node        string `msgpack:"node"`
	Text        string `msgpack:"text"`
	Total       int    `msgpack:"total"`
	Next        int    `msgpack:"next,omitempty"`
}

// DocFindPayload 是 files.find 的 payload：只找位置，不改文档。
type DocFindPayload struct {
	ID    string `msgpack:"id"`
	Text  string `msgpack:"text"`
	Node  string `msgpack:"node,omitempty"`  // 限定在某个节点内（空 = 全文）
	Regex bool   `msgpack:"regex,omitempty"` // text 按 Go 正则解释
	Limit int    `msgpack:"limit,omitempty"` // 默认 20，上限 200
}

// DocMatch 是一处命中：节点地址 + 字符区间（rune，左闭右开）+ 上下文。
type DocMatch struct {
	Node        string `msgpack:"node"`
	Run         string `msgpack:"run,omitempty"` // 命中起点所在的 run 地址（docx：body/p12/r3）
	Start       int    `msgpack:"start"`
	End         int    `msgpack:"end"`
	Context     string `msgpack:"context,omitempty"`
	ExactAnchor string `msgpack:"exact_anchor,omitempty"` // 命中节点的原始文本指纹
}

// DocFindResult 是 files.find 的结果：命中列表（同一个节点多处会各占一条）。
type DocFindResult struct {
	ID          string     `msgpack:"id"`
	Digest      string     `msgpack:"digest"`
	ExactDigest string     `msgpack:"exact_digest"`
	Matches     []DocMatch `msgpack:"matches"`
}

// DocRange 是节点文本投影上的字符区间（rune，左闭右开）。
type DocRange struct {
	Start int `msgpack:"start"`
	End   int `msgpack:"end"`
}

// DocPatchOp 是一次编辑操作。
type DocPatchOp struct {
	Op     string    `msgpack:"op"`               // replace_text / delete_node（P0）
	Node   string    `msgpack:"node"`             // 节点地址（body/p12、body/tbl1/r1/c1/p1）
	Range  *DocRange `msgpack:"range,omitempty"`  // replace_text 的区间；省略 = 整段
	Text   string    `msgpack:"text,omitempty"`   // replace_text 的新文本（\n / \t 按格式语义展开）
	Anchor string    `msgpack:"anchor,omitempty"` // 节点规范化文本指纹（见 docmodel.Fingerprint）
	// ExactAnchor 是节点原始文本指纹（见 docmodel.ExactFingerprint）。带 range 时应优先使用，
	// 因为空白变化也能让旧 rune 坐标失效。
	ExactAnchor string `msgpack:"exact_anchor,omitempty"`
}

// DocPatchPayload 是 files.patch 的 payload：一次调用里多条操作要么全生效，要么全不动。
// anchor 是整篇指纹（outline / read_range 返回的 digest）：非空且不匹配即整批拒绝。
type DocPatchPayload struct {
	ID     string `msgpack:"id"`
	Anchor string `msgpack:"anchor,omitempty"` // 规范化整篇指纹
	// ExactAnchor 是未折叠空白的整篇指纹；与 anchor 同时给出时两者都必须匹配。
	ExactAnchor string       `msgpack:"exact_anchor,omitempty"`
	Operations  []DocPatchOp `msgpack:"operations"`
}

// DocDiff 是一条可回放的变更（改前 / 改后截断成可读长度）。
type DocDiff struct {
	Op     string `msgpack:"op"`
	Node   string `msgpack:"node"`
	Before string `msgpack:"before,omitempty"`
	After  string `msgpack:"after,omitempty"`
}

// DocPatchResult 是 files.patch 的结果：diff 说明改了什么，digest 是改后的整篇指纹。
type DocPatchResult struct {
	ID          string    `msgpack:"id"`
	Applied     int       `msgpack:"applied"`
	Digest      string    `msgpack:"digest"`
	ExactDigest string    `msgpack:"exact_digest"`
	Diff        []DocDiff `msgpack:"diff,omitempty"`
	Warnings    []string  `msgpack:"warnings,omitempty"`
}

// DocVerifyPayload 是 files.verify 的 payload：改完自查。
// digest 是期望的整篇指纹；contains / not_contains 是必须出现 / 必须不出现的片段。
type DocVerifyPayload struct {
	ID          string   `msgpack:"id"`
	Digest      string   `msgpack:"digest,omitempty"`
	Contains    []string `msgpack:"contains,omitempty"`
	NotContains []string `msgpack:"not_contains,omitempty"`
}

// DocVerifyResult 是 files.verify 的结果：ok=false 时 failures 逐条说明哪项没通过。
type DocVerifyResult struct {
	ID       string   `msgpack:"id"`
	OK       bool     `msgpack:"ok"`
	Digest   string   `msgpack:"digest"`
	Failures []string `msgpack:"failures,omitempty"`
}

// PptEditOperation 是 files.edit_ppt 的一次操作。
// v0 仅支持 op="replace"；在所有幻灯片 XML 中替换出现的旧文本。
type PptEditOperation struct {
	Op  string `msgpack:"op"`            // 操作类型：replace
	Old string `msgpack:"old,omitempty"` // replace 时被替换的文本
	New string `msgpack:"new,omitempty"` // replace 时的新文本
}

// FilePptEditPayload 是 files.edit_ppt 的 payload：就地修改 .pptx 幻灯片文本。
type FilePptEditPayload struct {
	ID         string             `msgpack:"id"`
	Operations []PptEditOperation `msgpack:"operations"`
}

// FilePptEditResult 是 files.edit_ppt 的结果：实际替换的条数。
type FilePptEditResult struct {
	ID       string `msgpack:"id"`
	Replaced int    `msgpack:"replaced"`
}

// PdfEditOperation 是 files.edit_pdf 的一次操作。
// v0 支持 set_info / rotate / delete_pages / keep_pages；后续 op（watermark / merge / encrypt / form_fill …）
// 只以 omitempty 追加字段，不改动已有字段语义。
type PdfEditOperation struct {
	Op         string            `msgpack:"op"`                   // 操作类型：set_info / rotate / delete_pages / keep_pages
	Pages      string            `msgpack:"pages,omitempty"`      // 页选集（如 "1-3,5"），空=全部；仅页操作使用
	Degrees    int               `msgpack:"degrees,omitempty"`    // rotate 的顺时针角度：90 / 180 / 270
	Properties map[string]string `msgpack:"properties,omitempty"` // set_info 的元数据键值对（如 title / author）
}

// FilePdfEditPayload 是 files.edit_pdf 的 payload：就地修改 .pdf（元数据或页操作）。
type FilePdfEditPayload struct {
	ID         string             `msgpack:"id"`
	Operations []PdfEditOperation `msgpack:"operations"`
}

// FilePdfEditResult 是 files.edit_pdf 的结果：实际生效的操作数（全成则等于 len(operations)）。
type FilePdfEditResult struct {
	ID      string `msgpack:"id"`
	Applied int    `msgpack:"applied"`
}

// ---------- 设置中心：设置存取 ----------

// SettingView 是一个设置项的当前状态（设置中心对外呈现）。
// Secret 项的 Value 恒为空串（中心根本没有值可回：秘密由服务自己持有）；
// ReadOnly 项的 Value 是服务的启动值，不可改。
type SettingView struct {
	Key        string `msgpack:"key"`
	Value      string `msgpack:"value"`              // 当前生效值（中心口径：覆盖值 ?? 声明预设；Secret 恒空；ReadOnly 为启动值）
	Default    string `msgpack:"default"`            // 服务注册时声明的默认值（Secret 恒空）
	Overridden bool   `msgpack:"overridden"`         // 是否处于覆盖状态（Secret 恒 false）
	Secret     bool   `msgpack:"secret,omitempty"`   // 值由服务自己持有，不回显
	ReadOnly   bool   `msgpack:"readonly,omitempty"` // 不可改（需重启改启动参数）
	Set        bool   `msgpack:"set,omitempty"`      // 仅 Secret：服务侧当前是否已有值
	Actual     string `msgpack:"actual"`             // 服务侧自报的实际值（没回传过为空串）
	Reported   bool   `msgpack:"reported,omitempty"` // 服务是否回传过实际值（Actual 为空串时靠它区分"没报过"与"报了空值"）
	// 给**人**看的部分：由服务声明时给出，面板据此画中文名、说明与合适的控件。
	Label   string   `msgpack:"label,omitempty"`
	Hint    string   `msgpack:"hint,omitempty"`
	Kind    string   `msgpack:"kind,omitempty"`
	Options []string `msgpack:"options,omitempty"`
	Unit    string   `msgpack:"unit,omitempty"`
}

// ServiceSettings 是一个服务的设置清单（按声明顺序）。
type ServiceSettings struct {
	Service  string        `msgpack:"service"`
	Settings []SettingView `msgpack:"settings,omitempty"`
}

// SettingsListPayload 是 list_settings 的输入：可选按服务过滤（服务名）。
type SettingsListPayload struct {
	Service string `msgpack:"service,omitempty"`
}

// SettingsResult 是设置查询 / 变更的输出（list_settings / set_setting / reset_setting）：
// list 返回全部（或过滤后的）服务；set / reset 返回被改动的那个服务。
type SettingsResult struct {
	Services []ServiceSettings `msgpack:"services"`
}

// SetSettingPayload 是 set_setting 的输入：把某服务的某项设为某值（写覆盖值）。
type SetSettingPayload struct {
	Service string `msgpack:"service"`
	Key     string `msgpack:"key"`
	Value   string `msgpack:"value"`
}

// ResetSettingPayload 是 reset_setting 的输入：清除覆盖值，回落服务声明的默认值。
type ResetSettingPayload struct {
	Service string `msgpack:"service"`
	Key     string `msgpack:"key"`
}

// ConfigurePayload 是 configure 的输入：设置中心把生效值下发给所属服务
// （注册成功后全量逐键下发；set_setting / reset_setting 后单键下发）。
type ConfigurePayload struct {
	Key        string `msgpack:"key"`
	Value      string `msgpack:"value"`      // 生效值 = 覆盖值 ?? 声明默认值
	Default    string `msgpack:"default"`    // 服务声明的默认值
	Overridden bool   `msgpack:"overridden"` // 是否处于覆盖状态
}

// ReportSettingPayload 是「服务 → 设置中心」的设置回传（动作 report_setting）：
// 服务侧的值**自己变了**时主动报个事实，中心据此更新服务侧实际值（面板实时可见），
// 它**不改**中心手里的覆盖值（谁的值是谁的，两边都看得见）。
// Secret 项 Value 恒空（值永不上线：只回「有没有值」）；Seq 服务内单调递增，
// 中心丢弃乱序到达的旧报（补报与回传的到达顺序都没有保证）。
type ReportSettingPayload struct {
	Service string `msgpack:"service"`
	Key     string `msgpack:"key"`
	Value   string `msgpack:"value,omitempty"`
	Set     bool   `msgpack:"set,omitempty"`
	Seq     int64  `msgpack:"seq,omitempty"`
}

// NormalizeJSONNumbers 把 JSON 解出来的数字归一化：整数值的 float64 → int64，其余原样（递归）。
//
// 为什么需要它：LLM 给的工具参数是 JSON，`encoding/json` 把数字一律解成 float64，
// 直接 msgpack 编码会写成浮点（0xcb），而服务侧载荷里的整数字段（ms、priority…）解码会
// 直接失败（"msgpack: invalid code=cb decoding int64"）。凡是把 **LLM 给的 JSON 转成协议载荷**
// 的地方，都先过一遍这个函数。
func NormalizeJSONNumbers(v any) any {
	switch t := v.(type) {
	case float64:
		if t == math.Trunc(t) && !math.IsInf(t, 0) && t >= -9223372036854775808 && t < 9223372036854775808 {
			return int64(t)
		}
		return t
	case map[string]any:
		for k, val := range t {
			t[k] = NormalizeJSONNumbers(val)
		}
		return t
	case []any:
		for i, val := range t {
			t[i] = NormalizeJSONNumbers(val)
		}
		return t
	default:
		return v
	}
}

// SettingResult 是一次下发中单个设置项的结果（settings 事件用）。
type SettingResult struct {
	Key   string `msgpack:"key"`
	Value string `msgpack:"value,omitempty"` // 成功应用后的生效值
	OK    bool   `msgpack:"ok"`
	Error string `msgpack:"error,omitempty"`
}

// SettingsEventPayload 是 settings 事件的载荷：中心广播某服务的设置变更与下发结果。
// Cause 复用触发的动作名（register / set_setting / reset_setting）。
type SettingsEventPayload struct {
	Cause   string          `msgpack:"cause"`
	Service string          `msgpack:"service"`
	Results []SettingResult `msgpack:"results,omitempty"`
}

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

// AsyncResultPayload 是 report_result 的载荷：一个“受理即回执”（Provide.LongRunning）的动作
// 在受理之后发回的后续消息（补报）。方向与服务 → 调用方（信封 to = 原先的调用方）。
// ItemID 是受理回执里给出的句柄（调用方据此把补报配回自己的记账）；
// Phase 是进展阶段（服务自定，如 approved / rejected / done / failed）；
// Text 是可直接阅读的文本（调用方注入模型上下文 / 呈现给用户）；Data 是服务自定的结构化补充；
// Final 标记这是该次受理的最后一条（调用方收到后释放记账）。
type AsyncResultPayload struct {
	ItemID string             `msgpack:"item_id"`
	Phase  string             `msgpack:"phase"`
	Text   string             `msgpack:"text,omitempty"`
	Data   msgpack.RawMessage `msgpack:"data,omitempty"`
	Final  bool               `msgpack:"final,omitempty"`
}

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

// ForgetPayload 是 forget 的 payload：软删一条长期记忆（不在 provides 里——不给 LLM 删记忆的按钮）。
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
type TimerSleepPayload struct {
	MS   int64  `msgpack:"ms"`             // 时长（毫秒）
	Note string `msgpack:"note,omitempty"` // 到点补报里原样带回的一句话
}

// TimerSleepResult 是 timer.sleep 的受理回执：计时已登记，到点由 report_result 补报送达。
// Phase 与补报（AsyncResultPayload.Phase）用同一词汇：受理回执就是这次计时的第一个阶段（queued）。
type TimerSleepResult struct {
	ItemID string `msgpack:"item_id"` // 受理句柄（补报原样带回）
	Phase  string `msgpack:"phase"`   // 阶段：queued
	FireAt string `msgpack:"fire_at"` // 预计到点时刻（RFC3339，本地时区；仅供人看）
}

// TimerCancelPayload 是 timer.cancel 的输入：撤掉一次已受理、尚未到点的计时。
type TimerCancelPayload struct {
	ItemID string `msgpack:"item_id"`
}

// TimerCancelResult 是 timer.cancel 的回执。
// Status：canceled（已撤销，并已发出一条 final 补报）/ unknown（没有这个句柄——早就到点、已被撤销或从不存在）。
type TimerCancelResult struct {
	ItemID string `msgpack:"item_id"`
	Status string `msgpack:"status"`
}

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

// ---------- 错误上报（服务 → 设置中心） ----------

// ReportPayload 是 report 的 payload：一条错误上报。
// 不含链路编号（当前没有链路记录者，记了也无处可查）；时间以中心收到为准。
type ReportPayload struct {
	Kind    string `msgpack:"kind,omitempty"` // 错误类别（上报方自定，如 fire / deliver / tool）
	Message string `msgpack:"message"`        // 错误简述
}

// ---------- 单步推理（llm 服务的裸入口） ----------

// ThinkPayload 是一次"给提示词、要一段文本"的单步推理请求。
//
// 这是**所有非任务型模型调用**的统一出口（复盘写经验、给经验簇起短标签…）：
// 别的服务不配自己的 LLM 客户端，一律 jump 到 llm 服务。它不带工具、不开任务、
// 不进黑板——就是一次补全，来去干净。
//
// Model 非空时覆盖默认模型（"最小不思考"用非推理模型就填这里）；
// MaxTokens 上限 4096（防止误填一个天文数字把账单打飞）。
type ThinkPayload struct {
	System    string `msgpack:"system,omitempty"`
	Prompt    string `msgpack:"prompt"`
	Model     string `msgpack:"model,omitempty"`
	MaxTokens int    `msgpack:"max_tokens,omitempty"`
}

// ThinkResult 是单步推理的结果。
type ThinkResult struct {
	Text string `msgpack:"text"`
}

// ---------- 经验网（记忆服务内的独立包 memnet） ----------

// NotePayload 写一条经验。整理时机由调用方决定（收尾后 / 定时 / 手动）。
type NotePayload struct {
	Content        string `msgpack:"content"`
	ConversationID string `msgpack:"conversation_id,omitempty"`
	TaskID         string `msgpack:"task_id,omitempty"`
	// Durability：core（不衰减）| durable（遗忘曲线，默认）| transient（不进网）。
	Durability string `msgpack:"durability,omitempty"`
}

// NoteResult 是写入结果：Duplicate = 同一件事又说了一遍（只加了命中次数）。
type NoteResult struct {
	ID        string   `msgpack:"id"`
	NodeIDs   []string `msgpack:"node_ids,omitempty"`
	Duplicate bool     `msgpack:"duplicate,omitempty"`
	Skipped   bool     `msgpack:"skipped,omitempty"`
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

// PublishSessionPayload 发布一次任务的摘要（由复盘在交付后调用）。
// Private 为真 = 只写经验、不进会话目录（任务里有不适合给别人看的东西）。
type PublishSessionPayload struct {
	ConversationID string   `msgpack:"conversation_id"`
	TaskID         string   `msgpack:"task_id"`
	Title          string   `msgpack:"title,omitempty"`
	Goal           string   `msgpack:"goal,omitempty"`
	Outcome        string   `msgpack:"outcome,omitempty"`
	Capabilities   []string `msgpack:"capabilities,omitempty"`
	Private        bool     `msgpack:"private,omitempty"`
}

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
type RetryPayload struct {
	ConversationID string `msgpack:"conversation_id"`
}

// RetryResult 是重试被受理的回执。真正是否跑起来由后续 progress/deliver 体现。
type RetryResult struct {
	Retried        bool   `msgpack:"retried"`
	ConversationID string `msgpack:"conversation_id"`
}
