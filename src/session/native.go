package session

// SPv2.1 原生入口：/spv2 的 call 直接解 body。
//
// 每个 handler 只做三件事：把 call.Frame.Body 交给共享实现、把帧元信息翻成 callMeta、
// 用 call.Reply / call.ReplyError 回应。业务语义全在共享实现里。
//
// 注册分两档：对外 method（对调用方承诺的动作）与内部 method（work / A2A /
// context / staged_* / settings_schema：同样注册进名片，但不作为模型工具、只做内部调用）。

import (
	"context"
	"errors"

	"github.com/NouSart/sump/spv2"
)

// registerNative 注册全部动作的原生 method（New 里调用）。
func (s *Server) registerNative() {
	// ---------- 对外 method ----------
	s.HandleNative(spv2.Method{
		Name:        "store",
		Description: "记一条会话记录（同一任务下与上一条完全相同则幂等跳过）",
		Input: withDesc(objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"work":            stringSchema(),
			"boss":            stringSchema(),
			"role":            stringSchema(),
			"content":         stringSchema(),
			"kind":            stringSchema(),
			"meta":            stringSchema(),
			"seq":             integerSchema(),
			"task_id":         stringSchema(),
			"task_name":       stringSchema(),
			"client_item_id":  stringSchema(),
			"visibility":      stringSchema(),
			"wake":            booleanSchema(),
			"report": objectSchema(map[string]any{
				"source_service": stringSchema(),
				"report_id":      stringSchema(),
				"report_seq":     integerSchema(),
				"call_id":        stringSchema(),
				"phase":          stringSchema(),
				"final":          booleanSchema(),
				"data":           map[string]any{"type": "object"},
				"remote_item_id": stringSchema(),
			}, "source_service", "report_id", "report_seq", "call_id"),
			"report_sig": objectSchema(map[string]any{
				"sig_alg":       stringSchema(),
				"signer_key_fp": stringSchema(),
				"sig":           map[string]any{},
			}),
		}, "work"), "{work, conversation_id, role, content, boss?, kind?, meta?, seq?, task_id?, client_item_id?, visibility?, wake?, report?, report_sig?}（work 必填；client_item_id 是幂等键；report 只走补报路径；report_sig 仅在 report 非空时作为补报签名信封；wake=true 且 kind=user 时落库后创建 user 触发并唤醒）"),
		Output: withDesc(objectSchema(map[string]any{
			"item_id": stringSchema(),
			"seq":     integerSchema(),
			"deduped": booleanSchema(),
		}, "item_id", "seq", "deduped"), "{item_id, seq, deduped}（落库回执；同 work + client_item_id 同内容重放不重复写入）"),
	}, s.nativeStore)
	s.HandleNative(spv2.Method{
		Name:        "history",
		Description: "取某会话最近的记录（按时间正序；供界面回填）",
		Input: withDesc(objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"limit":           integerSchema(),
			"after_seq":       integerSchema(),
			"task_id":         stringSchema(),
			"all_tasks":       booleanSchema(),
		}), "{conversation_id, limit}"),
		Output: withDesc(objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"messages":        map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "conversation_id", "messages"), "{conversation_id, messages:[{role, content, at}]}（按时间正序；供界面回填，不做记忆组装）"),
	}, s.nativeHistory)
	s.HandleNative(spv2.Method{
		Name:        "conversation_list",
		Description: "列会话（按最近活跃排序；不暴露给模型）",
		Input: withDesc(objectSchema(map[string]any{
			"limit":            integerSchema(),
			"include_archived": booleanSchema(),
		}), "{limit?, include_archived?}"),
		Output: withDesc(objectSchema(map[string]any{
			"conversations": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "conversations"), "{conversations:[{id, title, entry, status, created_at, updated_at}]}（按最近活跃排序；不暴露给模型 — 给界面列会话，不是给模型的工具）"),
	}, s.nativeConversationList)
	s.HandleNative(spv2.Method{
		Name:        "conversation_rename",
		Description: "改会话名（空标题 = 清掉名字；不暴露给模型）",
		Input: withDesc(objectSchema(map[string]any{
			"id":    stringSchema(),
			"title": stringSchema(),
		}, "id"), "{id, title}（空标题 = 清掉名字）"),
		Output: withDesc(objectSchema(map[string]any{
			"conversation": map[string]any{"type": "object"},
		}, "conversation"), "{conversation}（不暴露给模型）"),
	}, s.nativeConversationRename)
	s.HandleNative(spv2.Method{
		Name:        "conversation_open",
		Description: "幂等建会话（不暴露给模型）",
		Input: withDesc(objectSchema(map[string]any{
			"id":    stringSchema(),
			"title": stringSchema(),
			"entry": stringSchema(),
		}, "id"), "{id, title?, entry?}（幂等建会话；不暴露给模型）"),
		Output: withDesc(objectSchema(map[string]any{
			"conversation": map[string]any{"type": "object"},
		}, "conversation"), "{conversation}"),
	}, s.nativeConversationOpen)
	s.HandleNative(spv2.Method{
		Name:        "conversation_archive",
		Description: "归档 / 取消归档会话（归档 = 不进默认列表，不拦写入；不暴露给模型）",
		Input: withDesc(objectSchema(map[string]any{
			"id":       stringSchema(),
			"archived": booleanSchema(),
		}, "id"), "{id, archived}（归档 = 不进默认列表，不拦写入；不暴露给模型）"),
		Output: withDesc(objectSchema(map[string]any{
			"conversation": map[string]any{"type": "object"},
		}, "conversation"), "{conversation}"),
	}, s.nativeConversationArchive)
	s.HandleNative(spv2.Method{
		Name:        "task_current",
		Description: "取当前任务（没有就是空）",
		Input: withDesc(objectSchema(map[string]any{
			"conversation_id": stringSchema(),
		}), "{conversation_id}"),
		Output: withDesc(objectSchema(map[string]any{
			"task": map[string]any{"type": "object"},
		}), "{task?}（最近活跃的 active 任务；没有就是空）"),
	}, s.nativeTaskCurrent)
	s.HandleNative(spv2.Method{
		Name:        "task_open",
		Description: "新开一个进行中的任务",
		Input: withDesc(objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"name":            stringSchema(),
		}), "{conversation_id, name}"),
		Output: withDesc(objectSchema(map[string]any{
			"task": map[string]any{"type": "object"},
		}, "task"), "{task}"),
	}, s.nativeTaskOpen)
	s.HandleNative(spv2.Method{
		Name:        "task_finish",
		Description: "完结任务（可顺带把名字改准）",
		Input: withDesc(objectSchema(map[string]any{
			"task_id": stringSchema(),
			"name":    stringSchema(),
		}, "task_id"), "{task_id, name?}"),
		Output: withDesc(objectSchema(map[string]any{
			"task": map[string]any{"type": "object"},
		}, "task"), "{task}（status=done，之后只读）"),
	}, s.nativeTaskFinish)
	s.HandleNative(spv2.Method{
		Name:        "task_resume",
		Description: "恢复一个未完结任务：顶成当前任务，并把这一段记录一并带走",
		Input: withDesc(objectSchema(map[string]any{
			"task_id": stringSchema(),
		}, "task_id"), "{task_id}"),
		Output: withDesc(objectSchema(map[string]any{
			"task":     map[string]any{"type": "object"},
			"messages": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "task", "messages"), "{task, messages[]}（把未完结任务顶成当前，记录一并带走）"),
	}, s.nativeTaskResume)
	s.HandleNative(spv2.Method{
		Name:        "task_rename",
		Description: "改任务名（不改状态）",
		Input: withDesc(objectSchema(map[string]any{
			"task_id": stringSchema(),
			"name":    stringSchema(),
		}, "task_id"), "{task_id, name}"),
		Output: withDesc(objectSchema(map[string]any{
			"task": map[string]any{"type": "object"},
		}, "task"), "{task}"),
	}, s.nativeTaskRename)
	s.HandleNative(spv2.Method{
		Name:        "task_list",
		Description: "列出会话的任务（最近活跃在前）",
		Input: withDesc(objectSchema(map[string]any{
			"conversation_id": stringSchema(),
			"limit":           integerSchema(),
		}), "{conversation_id, limit?}"),
		Output: withDesc(objectSchema(map[string]any{
			"tasks": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "tasks"), "{tasks[]}（最近活跃在前）"),
	}, s.nativeTaskList)

	// ---------- 对外 method：v2 上下文四态（都不是工具） ----------
	s.registerContextBase()

	// ---------- 对外 method：单步认领与提交（M2 S1a；都不是工具） ----------
	s.registerSteps()

	// ---------- 对外 method：唤醒（M2 S1b；不是工具） ----------
	s.registerWake()

	// ---------- 对外 method：transcript（只读重放；不是工具） ----------
	s.registerTranscript()

	// ---------- 对外 method：调用账本 / 常驻目录（都不是工具） ----------
	s.registerCallsV2()

	// ---------- 内部 method：work 账本（spec §6.8） ----------
	s.HandleNative(spv2.Method{
		Name:        "work_get",
		Description: "读 work 行与租约余额（内部）",
		Input: objectSchema(map[string]any{
			"work": stringSchema(),
		}),
		Output: objectSchema(nil),
	}, s.nativeWorkGet)
	s.HandleNative(spv2.Method{
		Name:        "work_latest",
		Description: "按会话解析最近更新的 work 与其最近一条消息 id（内部；retry/user_hold 用）",
		Input: withDesc(objectSchema(map[string]any{
			"conversation_id": stringSchema(),
		}, "conversation_id"), "{conversation_id}"),
		Output: withDesc(objectSchema(map[string]any{
			"work": stringSchema(),
			"item": stringSchema(),
		}, "work"), "{work, item}（item 为该 work 最近一条消息 id，可作触发条目；无消息时为空）"),
		Tool: false,
	}, s.nativeWorkLatest)
	s.HandleNative(spv2.Method{
		Name:        "lease_charge",
		Description: "原子扣减 work 租约。帧头含 call_id 时仅 agent 可取得工具派发许可。恢复时带本次 claim_id，复用已扣的幂等异步额度",
		Input: objectSchema(map[string]any{
			"claim_id": stringSchema(),
			"work":     stringSchema(),
			"delta": objectSchema(map[string]any{
				"tool_calls": integerSchema(),
				"tokens":     integerSchema(),
				"approvals":  integerSchema(),
				"children":   integerSchema(),
				"depth":      integerSchema(),
			}),
		}),
		Output: objectSchema(map[string]any{
			"remaining": objectSchema(nil),
			"call_id":   stringSchema(),
		}),
	}, s.nativeLeaseCharge)
	s.HandleNative(spv2.Method{
		Name:        "lease_release",
		Description: "归还 work 租约（内部；不超过初始上限）",
		Input: objectSchema(map[string]any{
			"work": stringSchema(),
			"delta": objectSchema(map[string]any{
				"tool_calls": integerSchema(),
				"tokens":     integerSchema(),
				"approvals":  integerSchema(),
				"children":   integerSchema(),
				"depth":      integerSchema(),
			}),
		}),
		Output: objectSchema(nil),
	}, s.nativeLeaseRelease)
	s.HandleNative(spv2.Method{
		Name:        "work_update",
		Description: "推进 work 状态（内部；按 §6.3 状态机，非法转移回 conflict）",
		Input: objectSchema(map[string]any{
			"work":   stringSchema(),
			"status": stringSchema(),
		}, "status"),
		Output: objectSchema(nil),
	}, s.nativeWorkUpdate)
	s.HandleNative(spv2.Method{
		Name:        "work_sweep",
		Description: "手动执行一次 work sweep（内部/运维用；周期 sweep 默认 30s）",
		Input:       objectSchema(nil),
		Output:      objectSchema(nil),
	}, s.nativeWorkSweep)

	// ---------- 内部 method：work 生命周期与 A2A 队列（spec §6.8/§7.4/§7.5） ----------
	s.HandleNative(spv2.Method{
		Name:        "work_cancel",
		Description: "取消 work（owner/runtime）；终态回 conflict",
		Input: objectSchema(map[string]any{
			"work":   stringSchema(),
			"reason": stringSchema(),
		}, "work"),
		Output: objectSchema(nil),
	}, s.nativeWorkCancel)
	s.HandleNative(spv2.Method{
		Name:        "work_renew",
		Description: "续租 work（owner/runtime）：刷新 deadline/budget，stalled 拉回 running",
		Input: objectSchema(map[string]any{
			"work":  stringSchema(),
			"lease": map[string]any{"type": "object"},
		}, "work"),
		Output: objectSchema(nil),
	}, s.nativeWorkRenew)
	s.HandleNative(spv2.Method{
		Name:        "message_post",
		Description: "A2A 入队一条消息（正文只存一份，work_messages 存 body_ref）",
		Input: objectSchema(map[string]any{
			"work":   stringSchema(),
			"to":     map[string]any{"type": "object"},
			"method": stringSchema(),
			"body":   stringSchema(),
		}, "to", "body"),
		Output: objectSchema(nil),
	}, s.nativeMessagePost)
	s.HandleNative(spv2.Method{
		Name:        "message_claim",
		Description: "领取一条 A2A 消息（pending/租约过期的 claimed；to 不匹配的领不到）",
		Input: objectSchema(map[string]any{
			"work": stringSchema(),
		}, "work"),
		Output: objectSchema(nil),
	}, s.nativeMessageClaim)
	s.HandleNative(spv2.Method{
		Name:        "message_ack",
		Description: "确认 A2A 消息（claimed→delivered；状态不对回 conflict）",
		Input: objectSchema(map[string]any{
			"id": stringSchema(),
		}, "id"),
		Output: objectSchema(nil),
	}, s.nativeMessageAck)
	s.HandleNative(spv2.Method{
		Name:        "message_nack",
		Description: "A2A 消息处理失败：未超上限回 pending，超过进 failed（dead-letter）",
		Input: objectSchema(map[string]any{
			"id":           stringSchema(),
			"error":        stringSchema(),
			"max_attempts": integerSchema(),
		}, "id"),
		Output: objectSchema(nil),
	}, s.nativeMessageNack)

	// ---------- 公开 method：work / task 登记（reasoner 建链前调用） ----------
	s.HandleNative(workOpenMethod(), s.nativeWorkOpen)

	// ---------- 内部 method：能力令牌的账本裁定（第四步 D 收口） ----------
	s.HandleNative(capVerifyMethod(), s.nativeCapVerify)

	// ---------- 内部 method：上下文原材料 / 整理池 / 设置声明 ----------
	s.HandleNative(spv2.Method{
		Name:        "staged_pending",
		Description: "取一批待整理观察（内部）",
		Input:       objectSchema(map[string]any{"limit": integerSchema()}),
		Output:      objectSchema(nil),
	}, s.nativeStagedPending)
	s.HandleNative(spv2.Method{
		Name:        "staged_mark",
		Description: "标记整理池状态（内部）",
		Input:       objectSchema(map[string]any{"id": integerSchema(), "status": stringSchema(), "last_error": stringSchema()}),
		Output:      objectSchema(nil),
	}, s.nativeStagedMark)
	s.HandleNative(spv2.Method{
		Name:        "staged_retry",
		Description: "重试整理池条目（内部）",
		Input:       objectSchema(map[string]any{"id": integerSchema(), "last_error": stringSchema()}),
		Output:      objectSchema(nil),
	}, s.nativeStagedRetry)
	s.HandleNative(spv2.Method{
		Name:        "settings_schema",
		Description: "本进程负责的设置项声明（内部：门面聚合与冲突检查）",
		Input:       objectSchema(nil),
		Output:      objectSchema(nil),
	}, func(_ context.Context, call *spv2.Call) error {
		if err := s.authorizeSettingsSchema("settings_schema", call.Frame.From.Kind, s.callerOf(call).identity()); err != nil {
			return replyWorkError(call, err)
		}
		return call.Reply(s.Settings())
	})
}

// ---------- 原生 handler ----------

func (s *Server) nativeStore(ctx context.Context, call *spv2.Call) error {
	out, notify, err := s.prepareStoreCall(ctx, call)
	if err != nil {
		// v2 路径用 spv2.ErrCode 区分 conflict / not_found / invalid_argument；
		// 旧路径的错误保持原样（一律 invalid_argument），线上行为不变。
		var e *spv2.Error
		if errors.As(err, &e) {
			return call.ReplyError(e.Code, e.Message, e.Retryable, e.Details)
		}
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return replyBeforeNotify(call, out, notify)
}

func (s *Server) nativeHistory(_ context.Context, call *spv2.Call) error {
	c := s.callerOf(call)
	out, err := s.history(call.Frame.Body, c)
	if err != nil {
		var e *spv2.Error
		if errors.As(err, &e) {
			return call.ReplyError(e.Code, e.Message, e.Retryable, e.Details)
		}
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return call.Reply(out)
}

func (s *Server) nativeConversationList(_ context.Context, call *spv2.Call) error {
	out, err := s.conversationList(call.Frame.Body, s.callerOf(call))
	if err != nil {
		var e *spv2.Error
		if errors.As(err, &e) {
			return call.ReplyError(e.Code, e.Message, e.Retryable, e.Details)
		}
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return call.Reply(out)
}

// replyActionError 把共享实现的错误翻成线上错误码：*spv2.Error（含 permission_denied /
// not_found / conflict）原样保留，其余按 invalid_argument（与旧路径一致）。
func replyActionError(call *spv2.Call, err error) error {
	var e *spv2.Error
	if errors.As(err, &e) {
		return call.ReplyError(e.Code, e.Message, e.Retryable, e.Details)
	}
	return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
}

func (s *Server) nativeConversationRename(_ context.Context, call *spv2.Call) error {
	out, err := s.conversationRename(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeConversationOpen(_ context.Context, call *spv2.Call) error {
	out, err := s.conversationOpen(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeConversationArchive(_ context.Context, call *spv2.Call) error {
	out, err := s.conversationArchive(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeTaskCurrent(_ context.Context, call *spv2.Call) error {
	out, err := s.taskCurrent(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeTaskOpen(_ context.Context, call *spv2.Call) error {
	out, err := s.taskOpen(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeTaskFinish(_ context.Context, call *spv2.Call) error {
	out, err := s.taskFinish(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeTaskResume(_ context.Context, call *spv2.Call) error {
	out, err := s.taskResume(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeTaskRename(_ context.Context, call *spv2.Call) error {
	out, err := s.taskRename(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeTaskList(_ context.Context, call *spv2.Call) error {
	out, err := s.taskList(call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyActionError(call, err)
	}
	return call.Reply(out)
}

// ---------- JSON Schema 小工具 ----------

func objectSchema(props map[string]any, required ...any) map[string]any {
	out := map[string]any{"type": "object"}
	if len(props) > 0 {
		out["properties"] = props
	}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

func withDesc(schema map[string]any, desc string) map[string]any {
	if desc != "" {
		schema["description"] = desc
	}
	return schema
}

func stringSchema() map[string]any  { return map[string]any{"type": "string"} }
func integerSchema() map[string]any { return map[string]any{"type": "integer"} }
func booleanSchema() map[string]any { return map[string]any{"type": "boolean"} }
