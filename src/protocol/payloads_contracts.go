package protocol

import (
	"fmt"
	"strings"

	"github.com/vmihailenco/msgpack/v5"
)

// =============================================================================
// 协议机制契约：控制面（注册/名册/心跳/设置/错误上报）与链机制载荷。
// 这些是协议不可分割的一部分——任何语言实现都必须理解的载荷形状。
// =============================================================================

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

type ReportSignature struct {
	SigAlg      string `msgpack:"sig_alg,omitempty" json:"sig_alg,omitempty"`
	SignerKeyFP string `msgpack:"signer_key_fp,omitempty" json:"signer_key_fp,omitempty"`
	Sig         []byte `msgpack:"sig,omitempty" json:"sig,omitempty"`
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
	// Wake 是 M2 S1b 的加法字段：写入 kind=user 的消息时带 true，表示落库后在同一事务
	// 之后创建 user 触发并尽力唤醒 work.agent（入口投递用户消息用）。不参与 payload_hash
	// （它是投递指令，不是消息内容）；其它 kind 带 true 不生效。
	Wake bool `msgpack:"wake,omitempty" json:"wake,omitempty"`
	// ReportSig 是 store 携 Report 补报路径的发送方签名信封；无 Report 的普通 store 不得携带。
	ReportSig *ReportSignature `msgpack:"report_sig,omitempty" json:"report_sig,omitempty"`
}

// HistoryPayload 是 history 的 payload：向记忆服务要某会话最近的消息（供门户回填对话视图）。
// AfterSeq > 0 时只取序号更大的记录（增量拉取，避免每次全量重拉）。
// TaskID 非空时只取该任务的记录；为空时取**当前任务**（门户默认看到的那段）。
// AllTasks 为真时取整个会话（门户按任务分段展示时要的就是这一段）。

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

// ---------- 异步受理的补报（report_result） ----------

// AsyncResultPayload 是 report_result 的载荷：一个"受理即回执"（Method.LongRunning）的动作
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
	// ReportID / ReportSeq 是直报账本（第三步 M1）的可选加法字段：工具直报 session 的
	// report_result 时由工具生成——report_id 在重试间保持稳定，report_seq 在同一 call_id
	// 内单调（从 1 开始）。call_id 走帧头（spv2.Frame.CallID），不在载荷里重复。
	// 旧调用方（补报发回原调用方）不填，线上形状不变。
	ReportID    string `msgpack:"report_id,omitempty" json:"report_id,omitempty"`
	ReportSeq   int    `msgpack:"report_seq,omitempty" json:"report_seq,omitempty"`
	SigAlg      string `msgpack:"sig_alg,omitempty" json:"sig_alg,omitempty"`
	SignerKeyFP string `msgpack:"signer_key_fp,omitempty" json:"signer_key_fp,omitempty"`
	Sig         []byte `msgpack:"sig,omitempty" json:"sig,omitempty"`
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

// =============================================================================
// 遗留业务 DTO（待按服务解耦）：仅仅因为调用方与被调方共用 Go 结构体而暂时留在协议包里。
// 这些 DTO 待各服务的调用方改用本地最小结构体或按 Schema 编解码后，再迁回所属服务。
// =============================================================================

// ---------- files / images ----------
//
// FileSave* / FileRead* 同时被 src/qq（入口把用户发的文件转存并读回占位）与 src/mcp
// （files__read 工具的入参构造与结果解码）的生产代码引用；ImageSave* 被 src/qq 引用，
// ImageFetch* 被 src/reasoner（把用户刚发的图内联给 LLM）引用。
// 按「被两个及以上服务在生产代码里共用」的判据，它们属于跨服务契约，留在协议包。

// FileSavePayload 是 files.save 的 payload：URL 与 base64 二选一；filename 必填。
type FileSavePayload struct {
	URL      string `msgpack:"url,omitempty"`
	Data     string `msgpack:"data,omitempty"` // base64（不含 data: 前缀）
	Filename string `msgpack:"filename"`
	Mime     string `msgpack:"mime,omitempty"`
}

// FileSaveResult 是 files.save 的结果。
type FileSaveResult struct {
	ID       string `msgpack:"id"`
	Filename string `msgpack:"filename"`
	Mime     string `msgpack:"mime"`
	Size     int64  `msgpack:"size"`
}

// FileReadPayload 是 files.read 的 payload。
type FileReadPayload struct {
	ID     string `msgpack:"id"`
	Offset int    `msgpack:"offset,omitempty"`
	Limit  int    `msgpack:"limit,omitempty"`
}

// FileReadResult 是 files.read 的结果。
type FileReadResult struct {
	ID        string   `msgpack:"id"`
	Filename  string   `msgpack:"filename"`
	Text      string   `msgpack:"text"`
	Truncated bool     `msgpack:"truncated"`
	Total     int      `msgpack:"total,omitempty"`
	Next      int      `msgpack:"next,omitempty"`
	Warnings  []string `msgpack:"warnings,omitempty"`
}

// ImageSavePayload 是 images.save 的 payload。
type ImageSavePayload struct {
	URL  string `msgpack:"url,omitempty"`
	Data string `msgpack:"data,omitempty"`
	Mime string `msgpack:"mime,omitempty"`
}

// ImageSaveResult 是 images.save 的结果。
type ImageSaveResult struct {
	ID   string `msgpack:"id"`
	Mime string `msgpack:"mime"`
	Size int64  `msgpack:"size"`
}

// ImageFetchPayload 是 images.fetch 的 payload。
type ImageFetchPayload struct {
	ID      string `msgpack:"id"`
	X1      int    `msgpack:"x1,omitempty"`
	Y1      int    `msgpack:"y1,omitempty"`
	X2      int    `msgpack:"x2,omitempty"`
	Y2      int    `msgpack:"y2,omitempty"`
	MaxSide int    `msgpack:"max_side,omitempty"`
}

// ImageFetchResult 是 images.fetch / images.fetch_full 的结果。
type ImageFetchResult struct {
	ID             string `msgpack:"id"`
	Mime           string `msgpack:"mime"`
	Data           string `msgpack:"data"`
	Size           int64  `msgpack:"size"`
	OriginalWidth  int    `msgpack:"original_width,omitempty"`
	OriginalHeight int    `msgpack:"original_height,omitempty"`
	Width          int    `msgpack:"width,omitempty"`
	Height         int    `msgpack:"height,omitempty"`
	X1             int    `msgpack:"x1,omitempty"`
	Y1             int    `msgpack:"y1,omitempty"`
	X2             int    `msgpack:"x2,omitempty"`
	Y2             int    `msgpack:"y2,omitempty"`
	Downscaled     bool   `msgpack:"downscaled,omitempty"`
	DataBytes      int    `msgpack:"data_bytes,omitempty"`
}

// ---------- shell 受理契约 ----------
// ShellRunPayload / ShellRunResult 同时被 shell（命令执行）与 approval
//（approval send 子命令）的生产代码引用，属跨服务契约。

// ShellRunPayload 是 shell.run 的输入。
type ShellRunPayload struct {
	Command string `msgpack:"command"`
	WorkDir string `msgpack:"work_dir,omitempty"`
}

// ShellRunResult 是 shell.run 的受理回执。
type ShellRunResult struct {
	ItemID string `msgpack:"item_id"`
	Phase  string `msgpack:"phase"`
}

// ---------- timer 受理契约 ----------
// TimerSleep* / TimerCancel* 同时被 timer 与 mcp 的生产代码引用，属跨服务契约。

// TimerSleepPayload 是 timer.sleep 的输入。
type TimerSleepPayload struct {
	MS   int64  `msgpack:"ms"`
	Note string `msgpack:"note,omitempty"`
}

// TimerSleepResult 是 timer.sleep 的受理回执。
type TimerSleepResult struct {
	ItemID string `msgpack:"item_id"`
	Phase  string `msgpack:"phase"`
	FireAt string `msgpack:"fire_at"`
}

// TimerCancelPayload 是 timer.cancel 的输入。
type TimerCancelPayload struct {
	ItemID string `msgpack:"item_id"`
}

// TimerCancelResult 是 timer.cancel 的回执。
type TimerCancelResult struct {
	ItemID string `msgpack:"item_id"`
	Status string `msgpack:"status"`
}

// ---------- memory 跨服务契约 ----------
// Task 被 reasoner 生产代码直接读取；ConversationOpenPayload 被 qq 生产代码构造，
// 属跨服务契约。

// Task 是一个任务。
type Task struct {
	ID             string `msgpack:"id"`
	ConversationID string `msgpack:"conversation_id"`
	Name           string `msgpack:"name"`
	Status         string `msgpack:"status"`
	CreatedAt      string `msgpack:"created_at"`
	UpdatedAt      string `msgpack:"updated_at"`
}

// ConversationOpenPayload 幂等建会话。
type ConversationOpenPayload struct {
	ID    string `msgpack:"id"`
	Title string `msgpack:"title,omitempty"`
	Entry string `msgpack:"entry,omitempty"`
}

// ---------- batch 跨服务契约 ----------
// UserHoldPayload 只被 reasoner 使用，不是 batch 的线载荷，留在协议包。
// BatchKind* 被 reasoner 生产代码直接读取（判断"还有没有可执行的异步任务"）。

// UserHoldPayload 是入口服务把"用户停手"告诉推理侧。
type UserHoldPayload struct {
	ConversationID string   `msgpack:"conversation_id"`
	Hold           string   `msgpack:"hold,omitempty"`
	PausedItems    []string `msgpack:"paused_items,omitempty"`
	Notes          []string `msgpack:"notes,omitempty"`
}

// 停手级别的取值。
const (
	UserHoldNone      = "none"
	UserHoldSecondary = "secondary"
	UserHoldPrimary   = "primary"
)

// BatchKindOnce / BatchKindResident 是 batch 运行模型的取值。
const (
	BatchKindOnce     = "once"
	BatchKindResident = "resident"
)
