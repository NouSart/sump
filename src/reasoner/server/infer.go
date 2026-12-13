package server

// 工具暴露与消息入口：roster → LLM 工具（名册 method 的 tool 标志是唯一来源）、
// 人类消息入口 humanMessage（work_open + store(wake:true) 即返回，推理在账本唤醒的
// 无状态单步里进行，见 step_run.go）。旧的工具派发 / fetchContext / startTask 已随
// 内存黑板删除（M2 S2-3）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// 内置工具名（不来自名册，由 reasoner 自己执行）。
const taskStatusToolName = "task_status"

// taskStatusTool 是给模型用的任务判定工具：交付前必须调一次。
var taskStatusTool = llm.Tool{
	Type: "function",
	Function: llm.ToolFunction{
		Name:        taskStatusToolName,
		Description: "判定当前任务是否完成（输出最终答复前必须调用一次）。done=任务达成、可以收尾；continue=只是阶段性结果、任务还没完。silent=true 表示这次不必发出去（群里不该插话、或没什么可说的）。",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"status": map[string]any{
					"type": "string",
					"enum": []string{"done", "continue"},
				},
				"title": map[string]any{
					"type":        "string",
					"description": "这个任务的标题（≤24 字）。会显示在历史列表里；拿不准就原样沿用当前任务名。",
				},
				"note": map[string]any{
					"type":        "string",
					"description": "判定理由（一句话，给人看）。",
				},
				"silent": map[string]any{
					"type":        "boolean",
					"description": "这次不发出去：消息留在记录里，但不送回对话（群聊里判断不该插话时用）。与 status 无关，可以 done+silent。",
				},
			},
			"required": []string{"status"},
		},
	},
}

// taskJudgeReminder 是"还没判定"时注入的提醒（最多催两次）。
const taskJudgeReminder = "【系统】你还没有调用 task_status 判定这个任务是否完成。请先调用 task_status（status=done 或 continue，title 填任务标题），再输出最终答复。"

// 工具暴露的两道闸（protocol.md §5.3）：
//  1. 服务自己显式声明 tool:true（名册 method 上的 tool 标志是唯一来源）；
//  2. 链机制保留 method 与调试 / 测试 method 即便被误标成工具也不暴露。
//
// 判据只有这一份：广告面（rosterTools）与执行面（toolAdvertised）都走 toolExposed。
//
// 这里曾经有一张 `structuralActions` 黑名单，按**裸动作名**否决（save / fetch / echo …）。
// 它有三个问题：① 与「协议是唯一共享物、扩展不改别人」冲突——第三方动作一度叫 save 就被
// 悄悄关掉；② 与 README/各服务测试的声明互相矛盾（同一件事三处说法不同）；③ 无法表达
// 「结果太大不适合进上下文」这种真正该由**提供方**说明的信息。
// 现在把那件事交给提供方：结果会不会撑爆上下文，由动作自己用参数/输出说明（例如
// images.fetch 默认返回缩略图、按矩形取局部原图），reasoner 不再认识任何具体动作名。
// 唯一的例外是协议级保留 / 调试动作（见 reservedToolAction），那不是第三方能力。
func toolExposed(action string, declared bool) bool {
	if !declared {
		return false
	}
	return !reservedToolAction(action)
}

// reservedToolAction 是「即便声明也不给模型看」的动作名：链机制保留 method（protocol.md §5.1）
// 与调试 / 测试 method。
//
// **不含** message / save / fetch：
//   - message 是 spec §7.9 唯一 tool:true 的链入口（agent 之间用它说话）；
//   - save / fetch 是 files / images 自己的业务动作，迁移前就显式 tool:true。
//
// 按裸动作名封杀它们正是旧黑名单被删除的原因（扩展不该改别人）。文档口径不一致
// （protocol.md §5.1 把 message 也列为保留）已登记在执行记录里，不在本包顺手改行为。
func reservedToolAction(action string) bool {
	switch action {
	case "context", "deliver", "store", "report_result", // 链机制保留 method
		"configure", "hello", "health", "metrics", // 骨架控制面
		"echo", "debug_call", "debug_jump": // 调试 / 测试 method
		return true
	}
	return false
}

// rosterTools 把名册里各服务**显式声明 tool:true** 的动作映射为 LLM 工具。
// 工具的 Parameters 就是服务自己声明的 input JSON Schema（深拷贝）。
func (s *Server) rosterTools() []llm.Tool {
	var out []llm.Tool
	for _, card := range s.Roster() {
		tools, missing := s.toolsForCard(card)
		// 缺 Schema 不是「没有参数」：如实记日志与计数，再回退通用对象（不静默）。
		for _, name := range missing {
			if s.logger != nil {
				s.logger.Printf("工具 %s 没有可用的 input Schema，回退为通用对象（服务应补 Schema）", name)
			}
			if m := s.metricsRegistry(); m != nil {
				m.Counter("sump_tools_without_schema_total", "Tools advertised without input schema", nil, 1)
			}
		}
		out = append(out, tools...)
	}
	// 内置工具：task_status——交付前必须调一次的任务判定。
	// （M2 S2-3：内置 wait 已删除——无状态单步不在进程内等待，异步结果由后续步骤送达。）
	out = append(out, taskStatusTool)
	return out
}

// toolsForCard 把一张名册卡映射成 LLM 工具。
//
// `methods` 是唯一声明：没有 methods 的卡不产生任何工具（不猜测、不报错）。
// 返回值 missing 是「声明为工具但 input Schema 为空、已回退通用对象」的工具名——
// 调用方统一记日志与指标。
func (s *Server) toolsForCard(card protocol.ServiceCard) (tools []llm.Tool, missing []string) {
	for _, m := range card.Methods {
		if !toolExposed(m.Name, m.Tool) {
			continue
		}
		params, ok := toolParameters(m.Input)
		if !ok {
			missing = append(missing, card.Name+"__"+m.Name)
		}
		tools = append(tools, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        card.Name + "__" + m.Name,
				Description: methodToolDescription(card, m),
				Parameters:  params,
			},
		})
	}
	return tools, missing
}

// toolParameters 返回给模型看的参数 Schema：服务自己声明的 input 的**深拷贝**
// （不与名册里的 map 共享底层，后续改写名册不会污染工具定义）。
//
// 空 Schema 回退 {"type":"object"} 并返回 false（调用方据此计数告警）；顶层缺 type 时补 object。
func toolParameters(schema map[string]any) (map[string]any, bool) {
	if len(schema) == 0 {
		return map[string]any{"type": "object"}, false
	}
	params := deepCopySchema(schema)
	if t, ok := params["type"]; !ok || t == nil {
		params["type"] = "object"
	}
	return params, true
}

// methodToolDescription 是给模型看的工具说明：method 自己的 Description 在前，
// 后面保留迁移前就有的「服务 / 动作 / 输入散文 / 输出散文」，信息不比迁移前少。
func methodToolDescription(card protocol.ServiceCard, m spv2.Method) string {
	head := m.Description
	if head == "" {
		head = fmt.Sprintf("服务 %s 的动作 %s", card.Name, m.Name)
	}
	in, out := protocol.SchemaDescription(m.Input), protocol.SchemaDescription(m.Output)
	if in == "" {
		in = "（未说明）"
	}
	if out == "" {
		out = "（未说明）"
	}
	return fmt.Sprintf("%s\n服务 %s（%s）的动作 %s：输入 %s；输出 %s", head, card.Name, card.Description, m.Name, in, out)
}

// deepCopySchema 递归复制 Schema：名册里的 map / 切片与工具定义不共享底层。
func deepCopySchema(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		out[k] = deepCopySchemaValue(v)
	}
	return out
}

func deepCopySchemaValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return deepCopySchema(t)
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = deepCopySchemaValue(item)
		}
		return out
	case []string:
		return append([]string(nil), t...)
	case map[string]string:
		out := make(map[string]string, len(t))
		for k, item := range t {
			out[k] = item
		}
		return out
	default:
		return v
	}
}

// parseToolName 解析“服务__动作”。
func parseToolName(name string) (service, action string, ok bool) {
	parts := strings.SplitN(name, "__", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// argsToRaw 把工具调用的 JSON 参数转为协议的 msgpack 输入。
func argsToRaw(args string) (msgpack.RawMessage, error) {
	if strings.TrimSpace(args) == "" {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal([]byte(args), &v); err != nil {
		return nil, fmt.Errorf("参数不是合法 JSON: %w", err)
	}
	// LLM 的 JSON 数字是 float64：先归一成整数，否则服务侧的整数字段解码会失败
	// （msgpack: invalid code=cb decoding int64 —— 实测 timer.sleep.ms / memory.remember.priority 都中过）。
	return protocol.EncodePayload(protocol.NormalizeJSONNumbers(v))
}

// rawToJSONText 把 msgpack 原始数据转为 JSON 文本（给 LLM 阅读）。
func rawToJSONText(raw msgpack.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	var v any
	if err := msgpack.Unmarshal(raw, &v); err != nil {
		return fmt.Sprintf("%v", []byte(raw))
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// toolAdvertised 判断某服务动作当前是否为“对 LLM 提供”的工具。
// 与 rosterTools 同一把尺子（名册 method 的 tool 标志，外加保留 / 调试闸门）——
// 执行侧复查，用于拒绝指名调用未提供的动作。
func (s *Server) toolAdvertised(service, action string) bool {
	m, ok := s.methodOf(service, action)
	return ok && toolExposed(action, m.Tool)
}

// methodOf 在名册里取某服务的方法声明：名册条目的 Methods 是唯一来源。
func (s *Server) methodOf(service, action string) (spv2.Method, bool) {
	for _, card := range s.Roster() {
		if card.Name != service {
			continue
		}
		return methodOfCard(card, action)
	}
	return spv2.Method{}, false
}

// methodOfCard 在一张卡的 Methods 里按名查找：没有就是没有，没有第二份回退。
func methodOfCard(card protocol.ServiceCard, action string) (spv2.Method, bool) {
	for _, m := range card.Methods {
		if m.Name == action {
			return m, true
		}
	}
	return spv2.Method{}, false
}

// resolveImages 取“最近一条带图消息”的图片数据（id → data URL），供 LLM 内联。
// 更早的图片引用保持文本占位（由 llm 序列化层处理）；失败仅记日志，不阻断推理。
func (s *Server) resolveImages(ctx context.Context, trace string, messages []llm.Message) map[string]string {
	var ids []string
	for i := len(messages) - 1; i >= 0; i-- {
		if len(messages[i].ImageIDs) > 0 {
			ids = messages[i].ImageIDs
			break
		}
	}
	if len(ids) == 0 {
		return nil
	}
	images := s.imagesName()
	if _, _, err := s.Resolve(images); err != nil {
		s.logger.Printf("取图失败（服务 %s）: %v", images, err)
		return nil
	}
	out := make(map[string]string, len(ids))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			// fetch_full：用户刚发的图要原图内联（模型看到的就是用户看到的）。
			// 走 fetch 会拿到缩略图——那是给模型「主动查看」用的；fetch_full 不在工具列表里。
			data, err := s.Call(ctx, images, "fetch_full", protocol.ImageFetchPayload{ID: id}, trace)
			if err != nil {
				s.logger.Printf("取图 %s 失败: %v", id, err)
				return
			}
			var fr protocol.ImageFetchResult
			if err := protocol.DecodeRaw(data, &fr); err != nil || fr.Data == "" {
				s.logger.Printf("取图 %s 结果无效", id)
				return
			}
			mu.Lock()
			out[id] = "data:" + fr.Mime + ";base64," + fr.Data
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	if len(out) > 0 {
		s.logger.Printf("已取图 %d/%d 张（内联给模型）", len(out), len(ids))
	}
	return out
}

// humanMessage 是链入口的共享实现（M2 S2-2 无状态入口）：boss 是结果归属方（SPv2 的帧头
// from），trace 是链路 id。只做三件事——work_open（登记 work + 任务）→ store 用户消息
// （载荷带 wake:true，由会话服务创建 user 触发并唤醒 work.agent）→ 立即返回。
// 不再调 fetchContext、不再开黑板、不再起任何后台协程：后续单步推理完全由账本唤醒驱动
// （session 的 resume → stepRun）。失败通知口径保持：任务没开起来 / 消息没落库时，先把
// 原因直达结果归属方，再把错误回给入口。
//
// token 是调用方（入口）入站帧 cap 的原文，只有这两跳（work_open / store）原样转发
// （第四步 D3-2 收口）：reasoner 在这里是**替调用方写会话**，会话据此把令牌落到
// works.cap_token，后续步骤的 step_open 回执再把它带回给派发。没有令牌就不带。
func (s *Server) humanMessage(parent context.Context, boss, trace, token string, p protocol.MessagePayload) (any, error) {
	if strings.TrimSpace(p.Text) == "" && len(p.Images) == 0 {
		return nil, errors.New("message: text 与 images 至少必填其一")
	}
	cid := p.Conversation
	if cid == "" {
		cid = "default"
	}

	// 来源标注在**入口处渲染一次**，之后记忆、模型上下文、门户看到的是同一句话——
	// 召回历史时标注也还在，模型不会把上一轮群里陌生人的话当成主人的指令。
	// 标注与正文同一行：任务名取第一行，不能取到标签。
	text := withSender(p.Sender, p.Text)
	taskName := taskNameOf(p.Text, p.Images, p.Files)
	// 入口随消息带来的附注拼成前缀块（用户的话与系统附注在数据层是分开的）。
	if len(p.Notes) > 0 {
		text = renderNotes(p.Notes) + "\n" + text
	}

	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	opened, err := s.openWork(ctx, boss, trace, cid, taskName, token)
	if err != nil {
		// 任务没开起来：先把原因直达结果归属方，再照旧把错误回给入口。
		s.notifyEntryFailure(boss, trace, cid, err)
		return nil, err
	}
	// 记一条用户消息（同步；失败就不启动本轮）。wake:true 让会话服务落库后创建 user
	// 触发并唤醒 agent——入口到此返回，推理在后续被唤醒的单步里进行。
	// 结构化来源与附件 id 一并落库：与 qq「只记录」路径同一个形状（protocol.MessageMeta）。
	itemID, err := s.recordNamedWake(cid, boss, trace, opened.TaskID, "user", "user", text,
		protocol.MessageMeta(p.Sender, p.Images, p.Files), true, token)
	if err != nil {
		cause := fmt.Errorf("记录用户消息失败（本轮不启动）: %w", err)
		s.notifyEntryFailure(boss, trace, cid, cause)
		return nil, cause
	}
	if itemID == "" {
		cause := errors.New("store 未返回 item_id（user 触发无法确定）")
		s.notifyEntryFailure(boss, trace, cid, cause)
		return nil, cause
	}
	return map[string]any{"status": "accepted"}, nil
}

// notifyEntryFailure 是「入口连任务都没开起来」时的失败通知（session 不在名册 / 记账失败 /
// 发送方不是这条链路的入口）。任务**从未开启**（没有可重试的对象）——入口已经当场明确失败，
// 这里只把「没有交付、原因是什么」直达结果归属方。单步内的模型失败由 stepFail 通知
// （work 置 stalled，可经 retry 重跑），两者分工不同。
// 参数直接给（boss / trace / cid / 原因）：这条路径发生时尚无账本状态可读。
// 送达失败只记日志：兜底通知本身失败，不该改变返回给调用方的错误回执。
func (s *Server) notifyEntryFailure(boss, trace, cid string, cause error) {
	if boss == "" || boss == "self" {
		return
	}
	text := fmt.Sprintf("⚠️ 本轮推理失败（未能开始）：%v。请稍后重试。", cause)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.CallWithRef(ctx, s.deliverRef(), boss, "deliver",
		protocol.DeliverPayload{Text: text, ConversationID: cid}, trace); err != nil {
		s.logger.Printf("会话 %s：入口失败说明没能送达 boss(%s): %v", cid, boss, err)
		return
	}
	s.logger.Printf("会话 %s：入口失败（%v），已把原因告知 boss(%s)", cid, cause, boss)
}

// openWork 在 session 里登记 work 与它所属的任务（建链前唯一登记点）。
// token 是调用方（入口）的令牌：原样放在帧头 cap 上——会话服务据此把令牌落到
// works.cap_token（works 上的授权属于「用户那一侧」，不是 reasoner 自己的）。空串不带。
func (s *Server) openWork(ctx context.Context, boss, trace, cid, taskName, token string) (protocol.WorkOpenResult, error) {
	data, err := s.CallWithHeader(ctx, s.sessionName(), "work_open", protocol.WorkOpenPayload{
		Work:           trace,
		ConversationID: cid,
		TaskName:       taskName,
		Boss:           boss,
	}, trace, service.CallHeader{Cap: token})
	if err != nil {
		return protocol.WorkOpenResult{}, fmt.Errorf("session work_open 失败（本轮不启动）: %w", err)
	}
	var res protocol.WorkOpenResult
	if err := protocol.DecodeRaw(data, &res); err != nil {
		return protocol.WorkOpenResult{}, fmt.Errorf("work_open 回执无法解码: %w", err)
	}
	return res, nil
}

// withSender 把来源标注拼到正文前面（同一行，空标注原样返回）。
// 渲染实现只有一份：protocol.Sender.Label（入口服务写记忆时用的是同一个）。
func withSender(sender *protocol.Sender, text string) string {
	label := sender.Label()
	if label == "" {
		return text
	}
	if strings.TrimSpace(text) == "" {
		return label
	}
	return label + " " + text
}

// clampTitle 把任务名压成一行、截到 24 个字（历史列表的标题要能一眼看完）。
// 规则本身住在协议包里（protocol.ClampTaskName）：qq 直接落库时用的是同一份。
func clampTitle(title string) string {
	return protocol.ClampTaskName(title)
}

// taskNameOf 从用户正文里取任务名：第一行、压掉空白、截到 24 个字（与记忆侧同口径）。
// 正文为空（只发了图 / 文件）时按附件类型兜底——否则任务名会退化成来源标注那一行。
func taskNameOf(text string, images, files []string) string {
	if line := clampTitle(strings.SplitN(strings.TrimSpace(text), "\n", 2)[0]); line != "" {
		return line
	}
	switch {
	case len(images) > 0:
		return "[图片]"
	case len(files) > 0:
		return "[文件]"
	}
	return ""
}
