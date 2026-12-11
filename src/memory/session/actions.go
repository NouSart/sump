package session

// 会话私有数据的读写动作：记录 / 历史 / 会话 / 任务。
// 这一层只做"账本"的事——不碰长期记忆，也不组装上下文。

import (
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/memory/session/payloads"
	"github.com/NouSart/sump/memory/session/store"
	"github.com/NouSart/sump/protocol"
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
func (s *Server) history(body []byte) (any, error) {
	var p payloads.HistoryPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := p.ConversationID
	if cid == "" {
		cid = "default"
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
func (s *Server) conversationList(body []byte) (any, error) {
	var p payloads.ConversationListPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	list, err := s.cfg.Store.ListConversations(p.Limit, p.IncludeArchived)
	if err != nil {
		return nil, fmt.Errorf("查询会话列表失败: %w", err)
	}
	return payloads.ConversationListResult{Conversations: list}, nil
}

// conversationRename 改会话名（空标题 = 清掉名字）。不暴露给模型：起名是人的事。
func (s *Server) conversationRename(body []byte) (any, error) {
	var p payloads.ConversationRenamePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	c, err := s.cfg.Store.RenameConversation(p.ID, strings.TrimSpace(p.Title))
	if err != nil {
		return nil, err
	}
	return payloads.ConversationResult{Conversation: c}, nil
}

// conversationOpen 幂等建会话（门户按会话号打开旧对话时用；不暴露给模型）。
func (s *Server) conversationOpen(body []byte) (any, error) {
	var p protocol.ConversationOpenPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		return nil, errors.New("conversation_open: id 必填")
	}
	entry := strings.TrimSpace(p.Entry)
	if entry == "" {
		entry = entryOf(id)
	}
	if err := s.cfg.Store.EnsureConversation(id, p.Title, entry); err != nil {
		return nil, fmt.Errorf("conversation_open: %w", err)
	}
	c, err := s.cfg.Store.ConversationByID(id)
	if err != nil {
		return nil, fmt.Errorf("conversation_open: %w", err)
	}
	return payloads.ConversationResult{Conversation: c}, nil
}

// conversationArchive 归档 / 取消归档（归档 = 移出默认列表，不拦写入）。
func (s *Server) conversationArchive(body []byte) (any, error) {
	var p payloads.ConversationArchivePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	c, err := s.cfg.Store.SetConversationStatus(p.ID, p.Archived)
	if err != nil {
		return nil, fmt.Errorf("conversation_archive: %w", err)
	}
	return payloads.ConversationResult{Conversation: c}, nil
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
func (s *Server) taskCurrent(body []byte) (any, error) {
	var p payloads.TaskCurrentPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := p.ConversationID
	if cid == "" {
		cid = "default"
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
func (s *Server) taskOpen(body []byte) (any, error) {
	var p payloads.TaskOpenPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := p.ConversationID
	if cid == "" {
		cid = "default"
	}
	t, err := s.cfg.Store.OpenTask(cid, p.Name)
	if err != nil {
		return nil, fmt.Errorf("新建任务失败: %w", err)
	}
	s.logger.Printf("任务新建: %s「%s」", t.ID, t.Name)
	return payloads.TaskResult{Task: &t}, nil
}

// taskFinish 完结任务（判定权在 reasoner，这里只记账）。
func (s *Server) taskFinish(body []byte) (any, error) {
	var p protocol.TaskFinishPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.TaskID == "" {
		return nil, errors.New("task_finish: task_id 必填")
	}
	t, err := s.cfg.Store.FinishTask(p.TaskID, p.Name)
	if err != nil {
		return nil, fmt.Errorf("完结任务失败: %w", err)
	}
	s.logger.Printf("任务完结: %s「%s」", t.ID, t.Name)
	return payloads.TaskResult{Task: &t}, nil
}

// taskResume 恢复一个未完结任务：顶成当前任务，并把它这一段的记录一并带走。
func (s *Server) taskResume(body []byte) (any, error) {
	var p payloads.TaskResumePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.TaskID == "" {
		return nil, errors.New("task_resume: task_id 必填")
	}
	t, err := s.cfg.Store.TaskByID(p.TaskID)
	if err != nil {
		return nil, fmt.Errorf("任务不存在: %w", err)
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
func (s *Server) taskRename(body []byte) (any, error) {
	var p protocol.TaskRenamePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.TaskID == "" {
		return nil, errors.New("task_rename: task_id 必填")
	}
	t, err := s.cfg.Store.RenameTask(p.TaskID, p.Name)
	if err != nil {
		return nil, fmt.Errorf("改任务名失败: %w", err)
	}
	s.logger.Printf("任务改名: %s「%s」", t.ID, t.Name)
	return payloads.TaskResult{Task: &t}, nil
}

// taskList 列出会话的任务（最近活跃在前）。
func (s *Server) taskList(body []byte) (any, error) {
	var p payloads.TaskListPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	cid := p.ConversationID
	if cid == "" {
		cid = "default"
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
