package experience

// 共享经验库的接缝：发布会话摘要 / 读会话目录 / 删共享物。
//
// 边界（写在代码里，也写在文档里）：
//   - 共享库只有提炼物（一句话在做什么、做到哪、用过的能力族），**没有原文**；
//   - 会话流水（messages / tasks）只在 session 服务，模型没有任何动作能读别的会话；
//   - 目录给模型看的是"入口 + 标题 + 摘要"，会话 id 只在归并时用；
//   - 本服务没有会话库：publish_session 的会话标题只认请求里给的内容，缺失就空。

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/experience/payloads"
	"github.com/NouSart/sump/experience/shared"
	"github.com/NouSart/sump/protocol"
)

// otherSessionLines 把"别的会话在干什么"渲染成几行（排除当前会话）。
// 读失败只省略本节：目录是背景信息，不能挡住这一轮推理。
func (s *Server) otherSessionLines(cid string) []string {
	if s.cfg.Shared == nil {
		return nil
	}
	limit, chars := s.shareLimits()
	if limit <= 0 {
		return nil
	}
	sessions, err := s.cfg.Shared.List(limit, cid, "")
	if err != nil {
		s.logger.Printf("会话目录读取失败（本节忽略）: %v", err)
		return nil
	}
	return sessionLines(sessions, chars, s.entryTitles())
}

// sessionLines 是纯渲染（测试直接调它，不必起服务）。
// entryTitles 是「入口服务名（小写）→ 名册名片声明的展示名」，由调用方从名册投影；
// 查不到入口时原样显示服务名（见 entryLabel）。
func sessionLines(sessions []shared.Session, digestChars int, entryTitles map[string]string) []string {
	out := make([]string, 0, len(sessions))
	for _, sess := range sessions {
		if len(sess.Tasks) == 0 {
			continue
		}
		latest := sess.Tasks[0]
		name := sess.Title
		if name == "" {
			name = latest.Title
		}
		if name == "" {
			name = "未命名会话"
		}
		body := joinDigest(latest.Goal, latest.Outcome)
		line := fmt.Sprintf("- %s「%s」：%s", entryLabel(sess.Entry, entryTitles), name, shared.Truncate(body, digestChars))

		var extras []string
		if len(sess.Tasks) > 1 {
			extras = append(extras, fmt.Sprintf("另有 %d 条任务摘要", len(sess.Tasks)-1))
		}
		if len(latest.Capabilities) > 0 {
			extras = append(extras, "用到 "+strings.Join(latest.Capabilities, "/"))
		}
		if ago := agoText(sess.UpdatedAt, time.Now()); ago != "" {
			extras = append(extras, ago)
		}
		if len(extras) > 0 {
			line += "（" + strings.Join(extras, "；") + "）"
		}
		out = append(out, line)
	}
	return out
}

// joinDigest 把"在做什么"与"做到哪了"接成一句（去重、去空）。
func joinDigest(goal, outcome string) string {
	g := strings.TrimSpace(goal)
	o := strings.TrimSpace(outcome)
	switch {
	case g == "":
		return o
	case o == "" || g == o:
		return g
	case strings.Contains(g, o):
		return g
	default:
		return g + "；" + o
	}
}

// entryLabel 决定入口怎么显示，与 session/assemble/render.go 同口径：
//   - 先查名册名片声明的展示名（entryTitles 由调用方从名册投影，本服务不缓存名单）；
//   - 名册里没有这个入口、或名片没声明 title 时，原样显示服务名（不编名字、不猜）；
//   - 空入口没有名片可查，仍显示「会话」。
//
// shell 是通用的入口类别（终端），不是某个门户的名字，保留兜底；它注册后名片上的
// title 优先于这条兜底。
func entryLabel(entry string, titles map[string]string) string {
	name := strings.ToLower(strings.TrimSpace(entry))
	if name == "" {
		return "会话"
	}
	if title := strings.TrimSpace(titles[name]); title != "" {
		return title
	}
	if name == "shell" {
		return "终端"
	}
	return entry
}

// entryTitles 把当前名册投影成「入口服务名（小写）→ 名片声明的展示名」。
// 名册是唯一来源（本服务不维护第二份名单）；每次现算、不留缓存。
// 键按 ToLower 归一：入口名来自共享库里的历史行，大小写不保证。
// 没有可用条目时返回 nil（查表结果一样，且不假装有一份名单）。
// 裸 Server（单测直接构造、没接骨架）没有名册可查：返回 nil，渲染回退为原样显示服务名。
func (s *Server) entryTitles() map[string]string {
	if s.Service == nil {
		return nil
	}
	roster := s.Roster()
	if len(roster) == 0 {
		return nil
	}
	titles := make(map[string]string, len(roster))
	for _, card := range roster {
		cardName := strings.ToLower(strings.TrimSpace(card.Name))
		title := strings.TrimSpace(card.Title)
		if cardName == "" || title == "" {
			continue
		}
		titles[cardName] = title
	}
	if len(titles) == 0 {
		return nil
	}
	return titles
}

// agoText 是给人看的时间距离（一天内给相对时间，更早给日期）。
func agoText(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	default:
		return t.Format("2006-01-02")
	}
}

// toSharedViews 把共享库的行转成协议视图（工具输出 / 门户调试用）。
func toSharedViews(sessions []shared.Session, digestChars int, entryTitles map[string]string) []payloads.SharedSessionView {
	out := make([]payloads.SharedSessionView, 0, len(sessions))
	for _, sess := range sessions {
		view := payloads.SharedSessionView{
			SessionID: sess.ID,
			Entry:     entryLabel(sess.Entry, entryTitles),
			Title:     sess.Title,
			UpdatedAt: sess.UpdatedAt.Format(time.RFC3339),
		}
		for _, t := range sess.Tasks {
			view.Tasks = append(view.Tasks, payloads.SharedTaskView{
				Title:        t.Title,
				Goal:         shared.Truncate(t.Goal, digestChars),
				Outcome:      shared.Truncate(t.Outcome, digestChars),
				Capabilities: t.Capabilities,
				CreatedAt:    t.CreatedAt.Format(time.RFC3339),
			})
		}
		out = append(out, view)
	}
	return out
}

// publishSession 写一条任务摘要（不暴露给模型）。
// 本服务没有会话库：会话标题只认请求里给的 title，缺失就空——不跨域读会话标题。
func (s *Server) publishSession(body []byte) (any, error) {
	var p protocol.PublishSessionPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if s.cfg.Shared == nil {
		// 没有共享库不是错误：复盘是尽力而为的事，不该惊动调用方。
		return map[string]any{"published": false, "reason": "共享经验库未启用"}, nil
	}
	published, err := s.cfg.Shared.Publish(time.Now(), shared.PublishInput{
		SessionID:    p.ConversationID,
		SessionTitle: "",
		TaskID:       p.TaskID,
		TaskTitle:    p.Title,
		Goal:         p.Goal,
		Outcome:      p.Outcome,
		Capabilities: p.Capabilities,
		Private:      p.Private,
	})
	if err != nil {
		return nil, fmt.Errorf("publish_session: %w", err)
	}
	return map[string]any{"published": published, "private": p.Private}, nil
}

// sharedSessions 按需再取一次会话目录（自动注入只有几条，模型想多看时才用）。
func (s *Server) sharedSessions(body []byte) (any, error) {
	var p payloads.SharedSessionsPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if s.cfg.Shared == nil {
		return nil, errors.New("共享经验库未启用")
	}
	limit := p.Limit
	if limit <= 0 {
		limit, _ = s.shareLimits()
	}
	_, chars := s.shareLimits()
	sessions, err := s.cfg.Shared.List(limit, p.Exclude, p.Query)
	if err != nil {
		return nil, fmt.Errorf("shared_sessions: %w", err)
	}
	return payloads.SharedSessionsResult{Sessions: toSharedViews(sessions, chars, s.entryTitles())}, nil
}

// sharedForget 删共享物（维护 / 门户删改用；不暴露给模型）。
func (s *Server) sharedForget(body []byte) (any, error) {
	var p payloads.SharedForgetPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if s.cfg.Shared == nil {
		return nil, errors.New("共享经验库未启用")
	}
	res, err := s.cfg.Shared.Forget(p.SessionID, p.TaskID)
	if err != nil {
		return nil, fmt.Errorf("shared_forget: %w", err)
	}
	return payloads.SharedForgetResult{Sessions: res.Sessions, Tasks: res.Tasks}, nil
}
