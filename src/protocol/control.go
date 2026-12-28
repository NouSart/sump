// control.go — SPv2 控制面类型：名册、握手、心跳、设置下发与错误上报。
package protocol

import (
	"fmt"
	"math"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/spv2"
)

// SchemaDescription 取 JSON Schema 顶层的 description（没有就留空）。
func SchemaDescription(schema map[string]any) string {
	if schema == nil {
		return ""
	}
	desc, _ := schema["description"].(string)
	return desc
}

// Setting 是服务的一个可设置项。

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
	Methods     []spv2.Method `msgpack:"methods,omitempty"` // 完整 method 声明（含 input/output JSON Schema）；只增不改
	Settings    []Setting     `msgpack:"settings,omitempty"`
	HeartbeatMS int64         `msgpack:"heartbeat_ms,omitempty"` // 心跳间隔（毫秒；0 = 未声明，中心用默认）
	// EnrollToken 是注册令牌明文（内容来自引导生成的 data/bootstrap/<服务名>.token）。
	// 鉴权严格时，设置中心用它和登记的哈希做常量时间比对；off 模式下忽略。
	// 它只出现在注册帧里，**不进名册**（Card 不带它）。
	EnrollToken string `msgpack:"enroll_token,omitempty"`
	// Pubkey 是本服务的 Ed25519 验签公钥：32 字节、无填充 base64url（RFC 8032）。
	// 鉴权严格（默认）时注册必须提供：设置中心用它验这条连接的 hello 签名并写进名册条目；
	// 空 = 未提供，只有 off 调试模式的注册会被接受。
	Pubkey string `msgpack:"pubkey,omitempty"`
	// Capabilities 是服务的公开能力标签（字符串数组，只增不改；没有声明时线上不出现该键）。
	// 第四步 D 起，"portal" 表示「可以替自己的主体签发能力令牌」（门户 / qq）：
	// 不带 work 的直调（例如网页终端直调 shell）只认这种服务自签的令牌，
	// 普通服务自签的令牌不构成能力（见 service.RequireCap）。
	Capabilities []string `msgpack:"capabilities,omitempty"`

	// 支持按注册和设置键识别下发版本。仅由内置 configure 处理器声明。
	SettingOrder bool `msgpack:"setting_order,omitempty"`
}

// ServiceCard 是 roster 中一个服务的公开部分。
type ServiceCard struct {
	Name        string        `msgpack:"name"`
	Addr        string        `msgpack:"addr"`
	Title       string        `msgpack:"title,omitempty"` // 中文短名（面板导航用）
	Description string        `msgpack:"description,omitempty"`
	Methods     []spv2.Method `msgpack:"methods,omitempty"`      // 完整 method 声明（含 input/output JSON Schema）
	HeartbeatMS int64         `msgpack:"heartbeat_ms,omitempty"` // 心跳间隔（毫秒；离线判定用）
	// Pubkey 是该服务的 Ed25519 验签公钥（32 字节、无填充 base64url）；空 = 未登记。
	// 名册公开这一项，供各服务校验 hello 签名与能力令牌的签发者。
	Pubkey string `msgpack:"pubkey,omitempty"`
	// Capabilities 是该服务的公开能力标签（见 RegisterPayload.Capabilities）。
	Capabilities []string `msgpack:"capabilities,omitempty"`
}

// Card 返回名片去掉私有部分（settings）后的公开视图。
func (r RegisterPayload) Card() ServiceCard {
	return ServiceCard{
		Name:         r.Name,
		Addr:         r.Addr,
		Title:        r.Title,
		Description:  r.Description,
		Methods:      r.Methods,
		HeartbeatMS:  r.HeartbeatMS,
		Pubkey:       r.Pubkey,
		Capabilities: r.Capabilities,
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

	// 注册回执专用。标识本次设置下发范围，不随名册广播，也不授予权限。
	SettingRegistration string `msgpack:"setting_registration,omitempty"`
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

// ---------- 设置中心：设置存取 ----------

// 设置操作的进度与实际值是两个独立事实。未协商顺序的服务也可展示下发进度。
const (
	SettingPending     = "pending"     // 已受理，等待下发结果
	SettingApplied     = "applied"     // 服务确认执行成功
	SettingRejected    = "rejected"    // 服务明确拒绝
	SettingUnconfirmed = "unconfirmed" // 可能已执行，等待服务核对
	SettingUndelivered = "undelivered" // 在发送调用前失败
	SettingNotApplied  = "not_applied" // 服务确认未执行，并且以后也不执行这次操作
)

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

	Registration string `msgpack:"registration,omitempty"`
	Revision     uint64 `msgpack:"revision,omitempty"`
	State        string `msgpack:"state,omitempty"`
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

	Registration string `msgpack:"registration,omitempty"`
	Revision     uint64 `msgpack:"revision,omitempty"`
}

// ConfigureResult 成功时附上本次操作的实际值快照。业务拒绝沿用错误响应，
// 确定的快照放在错误详情的 report 中。秘密项只说明有没有值。
type ConfigureResult struct {
	Status string         `msgpack:"status"`
	Report *SettingReport `msgpack:"report,omitempty"`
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

// SettingReport 是已协商的直连回执和 report_setting 共用的实际值快照。
// 普通项必须明确给 value（包括空串），秘密项只给 set（包括 false）。
// 接收未协商的 ReportSettingPayload 时，仍按原约定解释省略的零值。
type SettingReport struct {
	Service string  `msgpack:"service"`
	Key     string  `msgpack:"key"`
	Value   *string `msgpack:"value,omitempty"`
	Set     *bool   `msgpack:"set,omitempty"`
	Seq     int64   `msgpack:"seq,omitempty"`

	// 只有本次注册连接可证明具体操作的结果。普通自报仍仅说明实际值。
	Registration string `msgpack:"registration,omitempty"`
	Revision     uint64 `msgpack:"revision,omitempty"`
	State        string `msgpack:"state,omitempty"`
}

// HasSnapshot 检查本次报告是否包含对应类型的实际值。
func (r SettingReport) HasSnapshot(secret bool) bool {
	if secret {
		return r.Set != nil && r.Value == nil
	}
	return r.Value != nil && r.Set == nil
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

	Registration string `msgpack:"registration,omitempty"`
	Revision     uint64 `msgpack:"revision,omitempty"`
	State        string `msgpack:"state,omitempty"`
}

// SettingsEventPayload 是 settings 事件的载荷：中心广播某服务的设置变更与下发结果。
// Cause 复用触发的动作名（register / set_setting / reset_setting / report_setting）。
// heartbeat 仅通知复归的原连接核对结果，不携带设置值。
type SettingsEventPayload struct {
	Cause   string          `msgpack:"cause"`
	Service string          `msgpack:"service"`
	Results []SettingResult `msgpack:"results,omitempty"`
}

// ---------- embedding（文本 → 向量） ----------

// EmbedPayload 是 embed 的输入：一批文本；Query 标记查询侧（服务按模型建议决定是否加指令前缀）。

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
