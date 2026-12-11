package session

// 会话私有数据的读写动作：记录 / 历史 / 会话 / 任务。
// 这一层只做"账本"的事——不碰长期记忆，也不组装上下文。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// callMeta 是动作需要的调用元信息：SPv2 从帧取。
type callMeta struct {
	from  string // 调用方（work 的 agent 记它）
	trace string // 链路 id（= frame.work，work 账本的主键）
}

// store 记一条会话记录：唯一路径是 storeV2 的幂等单事务（R-026 P2c 删除旧分叉）。
// 载荷必须带 work；work / task 由 work_open 事先登记，这里不做 EnsureTask。
// client_item_id 是幂等键（可空 = 纯追加）；帧头 work / from 与载荷 work 的授权在 storeV2 内。
func (s *Server) store(body []byte, c caller) (any, error) {
	var p protocol.StorePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	return s.storeV2(&p, c)
}

// history 把某会话最近的记录原样交还（界面回填用：不做记忆组装、不碰长期记忆、不改上下文）。
// TaskID 为空时给"当前任务"的记录；连进行中的任务都没有时退回最近一个任务。
func (s *Server) history(body []byte, c caller) (any, error) {
	var p payloads.HistoryPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := p.ConversationID
	if cid == "" {
		cid = "default"
	}
	taskFilter := p.TaskID
	if p.AllTasks {
		taskFilter = ""
	}
	if err := s.authorizeHistory(context.TODO(), cid, taskFilter, c, "history"); err != nil {
		return nil, err
	}
	taskID := p.TaskID
	if p.AllTasks {
		// 整段会话（按任务分段的视图要的就是这个）：不做任务过滤。
		taskID = ""
	} else if taskID == "" {
		if t, ok, err := s.cfg.Store.CurrentTask(cid); err != nil {
			return nil, fmt.Errorf("查询任务失败: %w", err)
		} else if ok {
			taskID = t.ID
		} else if t, ok, err := s.cfg.Store.LatestTask(cid); err != nil {
			return nil, fmt.Errorf("查询任务失败: %w", err)
		} else if ok {
			taskID = t.ID
		}
	}
	msgs, err := s.cfg.Store.History(cid, p.Limit, p.AfterSeq, taskID)
	if err != nil {
		return nil, fmt.Errorf("查询历史失败: %w", err)
	}
	return payloads.HistoryResult{ConversationID: cid, Messages: msgs}, nil
}

// conversationList 列会话（给门户的历史记录页分行）。
// 不暴露给模型：这是界面导航，不是模型该自己调的决策。
// owner/runtime 可看全部；普通入口只列本入口（entry == from.ID）的会话。
func (s *Server) conversationList(body []byte, c caller) (any, error) {
	var p payloads.ConversationListPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if c.anonymous() {
		return nil, authDenied("conversation_list", "调用方身份为空，拒绝操作")
	}
	fromID := strings.TrimSpace(c.from.ID)
	// owner/runtime 看全部。
	all := c.from.Authority == spv2.AuthorityOwner || c.from.Authority == spv2.AuthorityRuntime
	list, err := s.cfg.Store.ListConversations(p.Limit, p.IncludeArchived, all, fromID)
	if err != nil {
		return nil, fmt.Errorf("查询会话列表失败: %w", err)
	}
	return payloads.ConversationListResult{Conversations: list}, nil
}

// conversationRename 改会话名（空标题 = 清掉名字）。不暴露给模型：起名是人的事。
// 归属：authorizeConversationAccess（work 绑定 / 入口隔离），拒绝时不改标题。
func (s *Server) conversationRename(body []byte, c caller) (any, error) {
	var p payloads.ConversationRenamePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if err := s.authorizeConversationAccess(context.TODO(), p.ID, "conversation_rename", c); err != nil {
		return nil, err
	}
	conv, err := s.cfg.Store.RenameConversation(p.ID, strings.TrimSpace(p.Title))
	if err != nil {
		return nil, err
	}
	return payloads.ConversationResult{Conversation: conv}, nil
}

// conversationOpen 幂等建会话（门户按会话号打开旧对话时用；不暴露给模型）。
// 归属：已有会话按 entry / work 绑定校验，entry 不可被别的入口改写（EnsureConversation
// 也不覆盖非空 entry）；新建会话 entry 取调用方（work 绑定调用方取 work.entry），
// 普通调用方不得替别的入口建会话。
func (s *Server) conversationOpen(body []byte, c caller) (any, error) {
	var p protocol.ConversationOpenPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		return nil, errors.New("conversation_open: id 必填")
	}
	if err := s.authorizeConversationAccess(context.TODO(), id, "conversation_open", c); err != nil {
		return nil, err
	}
	entry := strings.TrimSpace(p.Entry)
	if c.from.Authority == spv2.AuthorityOwner || c.from.Authority == spv2.AuthorityRuntime {
		// owner/runtime 替入口开会话：沿用载荷 / 会话号前缀的入口约定。
		if entry == "" {
			entry = entryOf(id)
		}
	} else {
		owned := strings.TrimSpace(c.from.ID)
		if w, ok, err := s.callerWorkRow(context.TODO(), c); err != nil {
			return nil, err
		} else if ok && strings.TrimSpace(w.Entry.ID) != "" {
			owned = strings.TrimSpace(w.Entry.ID)
		}
		if entry != "" && entry != owned {
			return nil, authDenied("conversation_open", "不能替其它入口新建或改写会话入口")
		}
		entry = owned
	}
	if err := s.cfg.Store.EnsureConversation(id, p.Title, entry); err != nil {
		return nil, fmt.Errorf("conversation_open: %w", err)
	}
	conv, err := s.cfg.Store.ConversationByID(id)
	if err != nil {
		return nil, fmt.Errorf("conversation_open: %w", err)
	}
	return payloads.ConversationResult{Conversation: conv}, nil
}

// conversationArchive 归档 / 取消归档（归档 = 移出默认列表，不拦写入）。
// 归属：authorizeConversationAccess，拒绝时不改状态。
func (s *Server) conversationArchive(body []byte, c caller) (any, error) {
	var p payloads.ConversationArchivePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if err := s.authorizeConversationAccess(context.TODO(), p.ID, "conversation_archive", c); err != nil {
		return nil, err
	}
	conv, err := s.cfg.Store.SetConversationStatus(p.ID, p.Archived)
	if err != nil {
		return nil, fmt.Errorf("conversation_archive: %w", err)
	}
	return payloads.ConversationResult{Conversation: conv}, nil
}

// entryOf 从会话号里取入口前缀（"portal:xxx" → "portal"）：会话号带门是入口约定。
func entryOf(id string) string {
	if i := strings.IndexByte(id, ':'); i > 0 {
		return id[:i]
	}
	return ""
}

// ---------- 任务 ----------

// taskCurrent 取当前任务（没有就返回 nil——调用方据此决定要不要建）。
// 归属：authorizeConversationAccess（work 绑定 / 入口隔离）。
func (s *Server) taskCurrent(body []byte, c caller) (any, error) {
	var p payloads.TaskCurrentPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := p.ConversationID
	if cid == "" {
		cid = "default"
	}
	if err := s.authorizeConversationAccess(context.TODO(), cid, "task_current", c); err != nil {
		return nil, err
	}
	t, ok, err := s.cfg.Store.CurrentTask(cid)
	if err != nil {
		return nil, fmt.Errorf("查询当前任务失败: %w", err)
	}
	if !ok {
		return payloads.TaskResult{}, nil
	}
	return payloads.TaskResult{Task: &t}, nil
}

// taskOpen 新开一个进行中的任务。
// 归属：authorizeConversationAccess；会话行缺失时顺带幂等建行（entry 取调用方 /
// work.entry），保证新任务从诞生起就有可核对的入口归属。拒绝时零写入。
func (s *Server) taskOpen(body []byte, c caller) (any, error) {
	var p payloads.TaskOpenPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := p.ConversationID
	if cid == "" {
		cid = "default"
	}
	if err := s.authorizeConversationAccess(context.TODO(), cid, "task_open", c); err != nil {
		return nil, err
	}
	entry := entryOf(cid)
	if c.from.Authority != spv2.AuthorityOwner && c.from.Authority != spv2.AuthorityRuntime {
		entry = strings.TrimSpace(c.from.ID)
		if w, ok, err := s.callerWorkRow(context.TODO(), c); err != nil {
			return nil, err
		} else if ok && strings.TrimSpace(w.Entry.ID) != "" {
			entry = strings.TrimSpace(w.Entry.ID)
		}
	}
	if err := s.cfg.Store.EnsureConversation(cid, "", entry); err != nil {
		return nil, fmt.Errorf("新建任务失败: %w", err)
	}
	t, err := s.cfg.Store.OpenTask(cid, p.Name)
	if err != nil {
		return nil, fmt.Errorf("新建任务失败: %w", err)
	}
	s.logger.Printf("任务新建: %s「%s」", t.ID, t.Name)
	return payloads.TaskResult{Task: &t}, nil
}

// taskFinish 完结任务（判定权在 reasoner，这里只记账）。
// 归属：authorizeTaskAccess（work 绑定 / 入口隔离），拒绝时不改状态与名字。
func (s *Server) taskFinish(body []byte, c caller) (any, error) {
	var p protocol.TaskFinishPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.TaskID == "" {
		return nil, errors.New("task_finish: task_id 必填")
	}
	if _, err := s.authorizeTaskAccess(context.TODO(), p.TaskID, "task_finish", c); err != nil {
		return nil, err
	}
	t, err := s.cfg.Store.FinishTask(p.TaskID, p.Name)
	if err != nil {
		return nil, fmt.Errorf("完结任务失败: %w", err)
	}
	s.logger.Printf("任务完结: %s「%s」", t.ID, t.Name)
	return payloads.TaskResult{Task: &t}, nil
}

// taskResume 恢复一个未完结任务：顶成当前任务，并把它这一段的记录一并带走。
// 归属：authorizeTaskAccess，拒绝时不改活跃时间、不带出记录。
func (s *Server) taskResume(body []byte, c caller) (any, error) {
	var p payloads.TaskResumePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.TaskID == "" {
		return nil, errors.New("task_resume: task_id 必填")
	}
	t, err := s.authorizeTaskAccess(context.TODO(), p.TaskID, "task_resume", c)
	if err != nil {
		return nil, err
	}
	if t.Status != store.TaskActive {
		return nil, fmt.Errorf("任务「%s」已完结，只能看不能继续", t.Name)
	}
	t, err = s.cfg.Store.ResumeTask(t.ID)
	if err != nil {
		return nil, fmt.Errorf("恢复任务失败: %w", err)
	}
	msgs, err := s.cfg.Store.History(t.ConversationID, 200, 0, t.ID)
	if err != nil {
		return nil, fmt.Errorf("读取任务记录失败: %w", err)
	}
	s.logger.Printf("任务恢复: %s「%s」", t.ID, t.Name)
	return payloads.TaskResumeResult{Task: t, Messages: msgs}, nil
}

// taskRename 改任务名（判定时顺手把标题写准；不改状态）。
// 归属：authorizeTaskAccess，拒绝时不改名字。
func (s *Server) taskRename(body []byte, c caller) (any, error) {
	var p protocol.TaskRenamePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.TaskID == "" {
		return nil, errors.New("task_rename: task_id 必填")
	}
	if _, err := s.authorizeTaskAccess(context.TODO(), p.TaskID, "task_rename", c); err != nil {
		return nil, err
	}
	t, err := s.cfg.Store.RenameTask(p.TaskID, p.Name)
	if err != nil {
		return nil, fmt.Errorf("改任务名失败: %w", err)
	}
	s.logger.Printf("任务改名: %s「%s」", t.ID, t.Name)
	return payloads.TaskResult{Task: &t}, nil
}

// taskList 列出会话的任务（最近活跃在前）。
// 归属：authorizeConversationAccess（work 绑定 / 入口隔离）。
func (s *Server) taskList(body []byte, c caller) (any, error) {
	var p payloads.TaskListPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := p.ConversationID
	if cid == "" {
		cid = "default"
	}
	if err := s.authorizeConversationAccess(context.TODO(), cid, "task_list", c); err != nil {
		return nil, err
	}
	tasks, err := s.cfg.Store.ListTasks(cid, p.Limit)
	if err != nil {
		return nil, fmt.Errorf("查询任务列表失败: %w", err)
	}
	return payloads.TaskListResult{Tasks: tasks}, nil
}

// metaOfCall 把 SPv2 帧翻成动作需要的调用元信息。
func metaOfCall(call *spv2.Call) callMeta {
	return callMeta{from: call.Frame.From.ID, trace: call.Frame.Work}
}
