package session

// 测试用的调用方构造：身份取帧头 from.id。
//
// 生产里身份只来自骨架的 service.Caller（严格模式 = hello 验签得到的连接身份；
// 关闭认证时 Caller 返回的正是 from.id）。测试直构 caller 时按同一口径填 id，
// 想表达「帧头自称与连接身份不一致」时直接写 caller{work, from, id}。

import "github.com/NouSart/sump/spv2"

func testCaller(work string, from spv2.Ref) caller {
	return caller{work: work, from: from, id: from.ID}
}
