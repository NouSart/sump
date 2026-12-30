// 面板视图类型：与前端服务 /api/* 的 JSON 形状对应。

// MethodView 是名册里一条 method 声明在面板上要用的部分：名字、人话说明、是否作为
// LLM 工具暴露。完整 Schema 在名册里（面板不重复解析）。
export interface MethodView {
  name: string;
  description?: string;
  tool?: boolean;
}

export interface ServiceCardView {
  name: string;
  addr: string;
  /** 中文短名（服务自己报的，面板导航用）。 */
  title?: string;
  description?: string;
  /** 服务对外声明的 method（名册里唯一的能力清单）。 */
  methods?: MethodView[];
  heartbeat_ms?: number;
}

// 受理序号只在同一次注册内比较。state 是本次下发的结果，reported 单独说明实际值是否已知。
interface SettingDelivery {
  registration?: string;
  revision?: number;
  state?: 'pending' | 'applied' | 'rejected' | 'undelivered' | 'unconfirmed' | 'not_applied';
}

export interface SettingViewData extends SettingDelivery {
  key: string;
  value: string;
  default: string;
  overridden: boolean;
  // 秘密项：值由服务自己持有，中心只回「有没有值」（secret/set），Value 恒空；
  // 只读项：值来自服务启动参数，面板只展示不可改（readonly）；
  // actual：服务自报的实际值（与 value 不一致 = 服务侧自己变了）；reported 区分"没报过"与"报了空值"。
  secret?: boolean;
  set?: boolean;
  readonly?: boolean;
  actual?: string;
  reported?: boolean;
  // 人话元数据（服务声明时给出）：中文名、说明、控件类型、枚举候选、数字单位。
  // 面板优先用语言包里的 setting.<service>.<key>.label/hint，其次用这里的兜底。
  label?: string;
  hint?: string;
  kind?: string;
  options?: string[];
  unit?: string;
}

// SettingResultViewData 是一次下发中单个设置项的结果（settings 事件）。
export interface SettingResultViewData extends SettingDelivery {
  key: string;
  value?: string;
  ok?: boolean;
  error?: string;
}

// SettingsEventViewData 是中心广播的 settings 事件（面板经 SSE 接收）。
export interface SettingsEventViewData {
  cause?: string;
  service?: string;
  results?: SettingResultViewData[];
}

// ConversationView 是一个会话：门户侧栏的第一层。
// status：active = 在列表中；archived = 收起了（默认不列；服务端不拦写入，不是只读）。
// readonly：这扇门不归门户管（如 qq:private / qq:group）——能看，不能在这里说话或改名。
export interface ConversationView {
  id: string;
  title: string;
  entry: string;
  status: 'active' | 'archived';
  created_at: string;
  updated_at: string;
  readonly?: boolean;
}

// TaskView 是一个任务（历史列表的标题就是任务名）。
// status：active = 进行中（可继续 / 可恢复）；done = 已完结（只读）。
export interface TaskView {
  id: string;
  conversation_id: string;
  name: string;
  status: 'active' | 'done';
  created_at: string;
  updated_at: string;
}

// ProgressEventView 是 reasoner 推来的任务实况（经门户 SSE 转发）：思考 / 命令 / 输出。
export interface ProgressEventView {
  conversationId: string;
  taskId: string;
  seq: number;
  kind: string;
  content: string;
  meta?: string;
  at: string;
}

// RowStatus 是设置行的会话内瞬态状态（写入待确认 / 未送达）。
export interface RowStatus {
  state: 'pending' | 'failed';
  error?: string;
}

// TerminalRunUpdate 是终端一条命令的运行状态（门户 SSE 'terminal' 事件）：
// phase 走 shell 的词汇（queued / approved / rejected / done / failed），final 表示终态。
export interface TerminalRunUpdate {
  itemId: string;
  /** 这条命令属于哪个会话（门户在发起时记下并随事件带出）。 */
  conversationId?: string;
  phase: string;
  command: string;
  text: string;
  exitCode: number;
  stdout: string;
  stderr: string;
  error: string;
  truncated: boolean;
  timedOut: boolean;
  durationMs: number;
  final: boolean;
  at: string;
}
export interface ServiceSettingsView {
  service: string;
  settings?: SettingViewData[];
}

export interface RosterView {
  services: ServiceCardView[];
  revision: number;
}

export interface Overview {
  connected: boolean;
  center: string;
  self: { name: string; ws: string; http: string };
  roster: RosterView | null;
  settings: { services: ServiceSettingsView[] } | null;
  error?: string;
  fetchedAt: string;
}

// 轨迹条目的附加信息（落库时由 reasoner 写的 meta JSON，门户只取自己认识的字段）。
export interface TraceMeta {
  tool?: string;
  callId?: string;
  truncated?: boolean;
  fullChars?: number;
}

// 附件引用：别的入口（QQ）带来的图片 / 文件在记录 meta 里只有 id——门户按 id 惰性取，
// 不把 base64 塞进历史（那会把每条消息都撑大）。
export interface AttachmentRef {
  kind: 'image' | 'file';
  id: string;
}

// PortalMessage 是门户对话里的一条消息：
//  - user/assistant 是**对话**（用户发的本地回显 / 智能体经 deliver 送来的）；
//  - reasoning / tool_call / tool_result 是**过程轨迹**（深度思考 / 终端命令 / 终端输出），
//    由 reasoner 记进 session，经 progress 实时推来、或在回填历史时一起取回。
export interface PortalMessage {
  /** 实时交付事件的编号，和历史记录的 seq 分开。 */
  deliveryId?: string;
  author: 'user' | 'agent';
  text: string;
  at: string;
  /** 记录类型；缺省按 author 推断（老数据没有这个字段）。 */
  kind?: 'user' | 'assistant' | 'reasoning' | 'tool_call' | 'tool_result';
  /** 会话内单调序号：并发写也能按真实先后排序与去重。 */
  seq?: number;
  /** 轨迹条目的附加信息。 */
  meta?: TraceMeta;
  /** 消息附带的图片 / 文件（别的入口带来的，只有 id；界面按 id 惰性取）。 */
  attachments?: AttachmentRef[];
  /** 这条消息属于哪个任务（面板按任务分节展示）。 */
  taskId?: string;
  /** 客户端本地标识：无 seq 的消息（本地回显 / deliver）用它当 React key，避免按下标做 key。 */
  id?: string;
}

// DashboardView 是一条在计时器（timer 经 timer_state 快照推来）：门户据此画倒计时。
export interface TimerView {
  itemId: string;
  caller: string;
  ms: number;
  fireAt: string; // RFC3339：门户拿它与本地时间算剩余
  note: string;
  /** 开发模式注入的示例数据；真实快照不会带这个字段。 */
  mock?: boolean;
}

// PendingApprovalView 是一条等用户裁决的命令（approval 经 approval_pending 推来）。
export interface PendingApprovalView {
  itemId: string;
  command: string;
  workDir: string;
  requestedBy: string;
  reasonCode: string;
  summary: string;
  unknowns: string[];
  ruleIds: string[];
  createdMs: number;
  expiresMs: number;
}
