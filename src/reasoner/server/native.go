package server

// 原生 SPv2.1 method。这里只做三件事：
//   - 声明 method（名字 / Tool / LongRunning / Batchable / Input / Output JSON Schema）；
//   - 直接解 call.Frame.Body，调共享实现；
//   - 用 call.Reply / call.ReplyError 回应。
//
// 这张 method 表是**唯一**声明：注册名片时原样带上这些 method（action = 名字，
// tool / long_running / batchable = 同名标志，input/output 就是这里的 JSON Schema）。
// 所以这里没有第二份手写名片可漂移；改动作语义只改这里。
//
// 信封里曾经的元信息改从帧头取：from = Frame.From.ID、trace = Frame.Work、
// boss = Frame.From.ID（SPv2 没有 boss 字段，from 就是结果的归属方）。

import (
	"context"
	"errors"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// permissionError 是来源校验失败的领域错误：v1 只透出错误文本，
// 原生入口据此回 permission_denied（而不是把“没权限”说成“参数不对”）。
type permissionError struct{ msg string }

func (e *permissionError) Error() string { return e.msg }

// replyNativeError 把共享实现的错误映射成 SPv2 错误码并回应。
func replyNativeError(call *spv2.Call, err error) error {
	code := spv2.CodeInvalidArgument
	var perm *permissionError
	if errors.As(err, &perm) {
		code = spv2.CodePermissionDenied
	}
	return call.ReplyError(code, err.Error(), false, nil)
}

// registerNativeMethods 注册 8 个原生 method（M1 新增 resume：session 的账本唤醒）。
//
// 标志一律显式写出来（不靠零值）：它们就是名册 method 上的 tool / long_running /
// batchable，读名片的人只该看到一处答案。
//   - Tool：只有 message 按 spec §7.9 是模型工具；其余是服务间链路的控制面/调试面。
//   - LongRunning：reasoner 的动作都当场回应（受理即开轮），没有「受理后再补报」的动作；
//     补报是入站方向的 report_result，不属于本服务的对外承诺。
//   - Batchable：reasoner 的动作没有一件可以攒批重放（重放一次 message = 重开一轮），
//     所以也全是 false。
func (s *Server) registerNativeMethods() {
	s.HandleNative(spv2.Method{
		Name:        "echo",
		Tool:        false,
		LongRunning: false,
		Batchable:   false,
		Description: "回显：原样返回收到的输入（测试 / 调试用）",
		Input: map[string]any{
			"type":        "object",
			"description": "任意",
		},
		Output: map[string]any{
			"type":        "object",
			"description": "原样返回（测试用）",
			"properties": map[string]any{
				"who":  map[string]any{"type": "string", "description": "服务名（恒为 reasoner）"},
				"echo": map[string]any{"description": "原样返回的输入"},
			},
		},
	}, s.nativeEcho)
	s.HandleNative(spv2.Method{
		Name:        "debug_call",
		Tool:        false,
		LongRunning: false,
		Batchable:   false,
		Description: "调试：替调用方向目标服务发起一次跳转（to=self 或服务名）",
		Input: map[string]any{
			"type":        "object",
			"description": "{to, action, input}",
			"properties": map[string]any{
				"to":     map[string]any{"type": "string"},
				"action": map[string]any{"type": "string"},
				"input":  map[string]any{"description": "目标动作的载荷"},
			},
			"required": []any{"to", "action"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "目标服务的响应数据（调试用）",
		},
	}, s.nativeDebugJump)
	s.HandleNative(spv2.Method{
		Name:        "think",
		Tool:        false,
		LongRunning: false,
		Batchable:   false,
		Description: "单步推理：一次补全，不带工具、不开任务、不进黑板",
		Input: map[string]any{
			"type":        "object",
			"description": "单步推理 {prompt, system?, model?, max_tokens?}",
			"properties": map[string]any{
				"system":     map[string]any{"type": "string"},
				"prompt":     map[string]any{"type": "string"},
				"model":      map[string]any{"type": "string"},
				"max_tokens": map[string]any{"type": "integer"},
			},
			"required": []any{"prompt"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "{text}（一次补全：不带工具、不开任务、不进黑板；所有非任务型模型调用的统一出口）",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
		},
	}, s.nativeThink)
	s.HandleNative(spv2.Method{
		Name:        "message",
		Tool:        true,
		LongRunning: false,
		Batchable:   false,
		Description: "统一消息入口（human/service 只能是该链路入口身份；agent 只能回复进行中的任务）",
		Input: map[string]any{
			"type":        "object",
			"description": "统一消息 {text, sender?, intent?, reply_to?, conversation?}（入口身份由连接认证给出，帧里的 authority 不参与判定）",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
				"sender": map[string]any{
					"type":        "object",
					"description": "这句话是谁说的（入口服务填的接入侧事实；门户不填 = 单用户私聊）",
					"properties": map[string]any{
						"channel":    map[string]any{"type": "string", "description": "private / group"},
						"id":         map[string]any{"type": "string", "description": "发送者 id（入口服务自己的 id，如 QQ 号）"},
						"name":       map[string]any{"type": "string", "description": "昵称或群名片（取不到就空）"},
						"group_id":   map[string]any{"type": "string"},
						"group_name": map[string]any{"type": "string", "description": "群名（取不到就空）"},
						"group_size": map[string]any{"type": "integer", "description": "扩散面：多少人看得见（0 = 未知）"},
						"owner":      map[string]any{"type": "boolean", "description": "发送者是不是主人本人"},
						"mentioned":  map[string]any{"type": "boolean", "description": "有没有点到智能体（私聊恒为真）"},
					},
				},
				"intent":       map[string]any{"type": "string"},
				"reply_to":     map[string]any{"type": "string"},
				"conversation": map[string]any{"type": "string", "description": "会话标识；空 = default"},
				"work":         map[string]any{"type": "string", "description": "A2A 目标 work（agent 发给另一个 work 时用；空 = 当前会话任务）"},
				"stream":       map[string]any{"type": "boolean", "description": "流式答复（暂不可用：内存流式管道已随无状态化删除，为真时回 not_supported；待按账本链路另行设计）"},
				"images":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "随消息投递的图片 id"},
				"files":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "随消息投递的文件 id"},
				"notes":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "入口服务附带的停手/操作附注"},
			},
			"required": []any{"text"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "受理回执（最终结果由 deliver 另行送达）",
			"properties": map[string]any{
				"status": map[string]any{"type": "string", "description": "恒为 accepted（未受理一律回错误）"},
				"queued": map[string]any{"type": "boolean", "description": "A2A 消息已入队时为 true"},
			},
		},
	}, s.nativeMessage)
	s.HandleNative(spv2.Method{
		Name:        "report_result",
		Tool:        false,
		LongRunning: false,
		Batchable:   false,
		Description: "补报（入站保留 method）：无状态单步不持有在途受理登记，一律回 ignored；工具补报请按帧头 report_to 直报会话服务",
		Input: map[string]any{
			"type":        "object",
			"description": "补报载荷 {item_id, phase, text?, data?, final?, report_id?, report_seq?, sig_alg?, signer_key_fp?, sig?}（异步动作受理之后的进展与终态；sig_alg / signer_key_fp / sig 是发送方账本补报的可选签名信封）",
			"properties": map[string]any{
				"item_id": map[string]any{"type": "string", "description": "受理回执里给出的句柄"},
				"phase":   map[string]any{"type": "string", "description": "进展阶段（服务自定，如 done / failed）"},
				"text":    map[string]any{"type": "string"},
				"data":    map[string]any{"description": "服务自定的结构化补充"},
				"final":   map[string]any{"type": "boolean", "description": "这是该次受理的最后一条"},
				// M1 加法字段：工具直报 session 时生成（入站保留 method 不消费它们）。
				"report_id":  map[string]any{"type": "string", "description": "补报幂等标识（重试间稳定；直报账本时由工具生成）"},
				"report_seq": map[string]any{"type": "integer", "description": "同一 call_id 内单调的补报序号（从 1 开始）"},
				// PA-01 加法字段：发送方账本补报的可选签名信封（入站保留 method 不消费它们）。
				"sig_alg":       map[string]any{"type": "string", "description": "发送方报告签名算法（ed25519）"},
				"signer_key_fp": map[string]any{"type": "string", "description": "发送方 Ed25519 公钥的 SHA-256 指纹（64 位小写十六进制）"},
				"sig":           map[string]any{"description": "64 字节 Ed25519 原始签名（MessagePack bytes / JSON base64）"},
			},
			"required": []any{"item_id", "phase"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "回执 {status}：无状态单步没有在途登记可对上，恒为 ignored（delivery 为历史字段，不再返回）",
			"properties": map[string]any{
				"status":   map[string]any{"type": "string", "description": "恒为 ignored（没有可对上的在途受理）"},
				"delivery": map[string]any{"type": "string", "description": "历史字段：旧内存衔接的交付去向；无状态单步不再返回"},
			},
		},
	}, s.nativeReportResult)
	// resume：session 的账本唤醒（第三步 M1 新增；M2 S2-2 切换为无状态单步）。
	// 只认会话服务来源，不暴露给模型。收到后走 stepRun：step_open 认领 → 单步推理 →
	// step_commit → 派发 / 交付。trigger.kind 不限于 report（user/retry/reflect/reminder/judgment…）；
	// judgment 不携带判断正文，只经 step_open 回执的可选只读投影进入模型上下文。
	s.HandleNative(spv2.Method{
		Name:        "resume",
		Tool:        false,
		LongRunning: false,
		Batchable:   false,
		Description: "账本唤醒：session 通知继续推进（只认会话服务来源）；校验通过即回受理回执 accepted，完整一步在后台走无状态单步、结局以账本为准",
		Input: map[string]any{
			"type":        "object",
			"description": "账本唤醒 {work, trigger:{kind, item}, report?, phase?}（帧头 work 须与载荷一致；report/phase 仅为提示，权威上下文与阶段由 step_open 回执给出）",
			"properties": map[string]any{
				"work": map[string]any{"type": "string", "description": "执行单元 id（与帧头 work 一致）"},
				"trigger": map[string]any{
					"type":        "object",
					"description": "触发源（kind=report/user/retry/reflect/reminder/continue/judgment…；item=已落库的账本消息 id，judgment 时为 judgment_id）",
					"properties": map[string]any{
						"kind": map[string]any{"type": "string", "description": "触发词汇（report=补报入账；user=用户消息；retry=重试；judgment=本地判断唤醒…）"},
						"item": map[string]any{"type": "string", "description": "账本消息 id；judgment 时为 judgment_id（判断正文由 step_open 回执的可选只读投影提供）"},
					},
				},
				"report": map[string]any{
					"type":        "object",
					"description": "补报摘要（可选提示；无状态单步不消费它，上下文由 step_open 组装）",
					"properties": map[string]any{
						"source_service": map[string]any{"type": "string", "description": "补报的工具服务名"},
						"remote_item_id": map[string]any{"type": "string", "description": "owner 的受理句柄"},
						"call_id":        map[string]any{"type": "string", "description": "调用账本标识"},
						"phase":          map[string]any{"type": "string", "description": "账本词汇或 owner 原样 phase"},
						"text":           map[string]any{"type": "string"},
						"data":           map[string]any{"type": "object", "description": "owner 自定结构化补充的对象摘要"},
						"final":          map[string]any{"type": "boolean", "description": "终态标记"},
					},
				},
				// M2 S1b 协议加法字段（protocol.ResumePayload.Phase）：本帧通知 agent 去做什么。
				// Schema 随协议同步补齐（schemacheck 门禁要求覆盖 handler 解码的载荷）。
				"phase": map[string]any{"type": "string", "description": "本帧通知 agent 去做什么（reason=单步推理；提示性，权威阶段由 step_open 回执给出）"},
			},
			"required": []any{"work", "trigger"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "受理回执 {status}：校验通过恒为 accepted；本步结局（step_commit / stepFail）只体现在账本，不随回执返回",
			"properties": map[string]any{
				"status": map[string]any{"type": "string", "description": "恒为 accepted（校验未通过一律回错误）"},
			},
		},
	}, s.nativeResume)
	s.HandleNative(spv2.Method{
		Name:        "user_hold",
		Tool:        false,
		LongRunning: false,
		Batchable:   false,
		Description: "用户停手：入口服务把界面上的暂停 / 停止告诉推理侧",
		Input: map[string]any{
			"type":        "object",
			"description": "停手 {conversation_id, hold?, paused_items?, notes?}（入口服务的控制面，不是模型工具）",
			"properties": map[string]any{
				"conversation_id": map[string]any{"type": "string"},
				"hold":            map[string]any{"type": "string", "enum": []any{"none", "secondary", "primary"}},
				"paused_items":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "被暂停/停止的异步句柄"},
				"notes":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "随之投递的附注"},
			},
			"required": []any{"conversation_id"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "回执 {status, level}：level 是生效后的停手级别",
			"properties": map[string]any{
				"status": map[string]any{"type": "string", "description": "恒为 accepted"},
				"level":  map[string]any{"type": "string", "description": "none / secondary / primary"},
			},
		},
	}, s.nativeUserHold)
	s.HandleNative(spv2.Method{
		Name:        "retry",
		Tool:        false,
		LongRunning: false,
		Batchable:   false,
		Description: "重试：入口对上一轮失败、任务还开着的 work 再跑一轮（来源按账本 entry/owner 校验，经 wake{kind:retry} 唤醒）",
		Input: map[string]any{
			"type":        "object",
			"description": "{conversation_id, work?}（对上一轮失败、任务还开着的 work 再跑一轮；work 省略时按会话经 work_latest 解析）",
			"properties": map[string]any{
				"conversation_id": map[string]any{"type": "string"},
				"work":            map[string]any{"type": "string", "description": "可选：直接指定目标 work（省略时按 conversation_id 解析）"},
			},
			"required": []any{"conversation_id"},
		},
		Output: map[string]any{
			"type":        "object",
			"description": "{retried, conversation_id}",
			"properties": map[string]any{
				"retried":         map[string]any{"type": "boolean"},
				"conversation_id": map[string]any{"type": "string"},
			},
		},
	}, s.nativeRetry)
}

// ---------- 原生入口（直接解 body，不经过 v1 跳转载荷） ----------

func (s *Server) nativeEcho(_ context.Context, call *spv2.Call) error {
	out, err := s.echo(call.Frame.Body)
	if err != nil {
		return replyNativeError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeDebugJump(ctx context.Context, call *spv2.Call) error {
	out, err := s.debugCall(ctx, call.Frame.Work, call.Frame.Body)
	if err != nil {
		return replyNativeError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeThink(ctx context.Context, call *spv2.Call) error {
	out, err := s.think(ctx, call.Frame.Body)
	if err != nil {
		return replyNativeError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeMessage(ctx context.Context, call *spv2.Call) error {
	var probe protocol.MessagePayload
	if err := call.Frame.DecodeBody(&probe); err != nil {
		return replyNativeError(call, err)
	}
	if probe.Stream {
		// M2 S2-3：内存流式管道（streamSink）已随黑板删除；token 级流式不在 M2 范围
		// （出口标准「不在 M2 范围」）。如实回 not_supported，不假装受理。
		return call.ReplyError(spv2.CodeNotSupported, "message: stream 流式答复暂不可用（无状态单步下待另行设计）", false, nil)
	}
	// 调用方身份取骨架的 Caller（严格模式 = hello 验签得到的连接身份）；帧里的
	// authority 不参与判定，kind 仍按协议既有的「代谁发言」规则读帧头。
	// 令牌（Caller.Token）只由入口写会话的那几跳原样转发，见 message.go 的说明。
	caller := s.Caller(call)
	out, err := s.message(ctx, call.Frame.From, caller.ID, caller.Token, call.Frame.Work, call.Frame.Body)
	if err != nil {
		return replyNativeError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeReportResult(_ context.Context, call *spv2.Call) error {
	out, err := s.reportResult(call.Frame.From.ID, call.Frame.To.ID, call.Frame.Work, call.Frame.Body)
	if err != nil {
		return replyNativeError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeResume(ctx context.Context, call *spv2.Call) error {
	out, err := s.resumeStep(ctx, call.Frame.From.ID, call.Frame.Work, call.Frame.Body)
	if err != nil {
		return replyNativeError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeUserHold(ctx context.Context, call *spv2.Call) error {
	out, err := s.userHold(ctx, call.Frame.Body)
	if err != nil {
		return replyNativeError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeRetry(ctx context.Context, call *spv2.Call) error {
	out, err := s.retry(ctx, call.Frame.From.ID, call.Frame.Body)
	if err != nil {
		return replyNativeError(call, err)
	}
	return call.Reply(out)
}
