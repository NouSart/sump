package session

// 入口展示名的唯一来源：名册名片上的 title（第 4 条防退化硬约束）。
//
// 会话服务不维护「哪个服务叫什么名字」的名单——那正是「接第二个门户就要改通用服务」。
// 门户在自己注册的名片里声明展示名（`ServiceCard.title`），本服务只按入口服务名去名册里
// 查一次，组装时把结果投影成一张查表（assemble.Input.EntryTitles）交给纯函数渲染。
// 名册里查不到、或名片没声明 title 时，组装原样显示服务名（显示退化，不是错误）。
//
// 名册是骨架持有的那一份（`s.Roster()`），这里每次现算，不留缓存：名册一变，
// 下一次组装就跟着变，不产生第二份真相。

import "strings"

// entryTitles 把当前名册投影成「入口服务名（小写）→ 名片声明的展示名」。
// 键按 ToLower 归一：入口名来自历史数据（例如共享库里别的会话的 entry），大小写不保证。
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
		name := strings.ToLower(strings.TrimSpace(card.Name))
		title := strings.TrimSpace(card.Title)
		if name == "" || title == "" {
			continue
		}
		titles[name] = title
	}
	if len(titles) == 0 {
		return nil
	}
	return titles
}
