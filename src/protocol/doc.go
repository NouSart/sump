// Package protocol 是 SUMP 的跨服务业务协议。
//
// 本包只保留以下导出：
//
//   - A 控制面 / 线协议：注册、名册、心跳、设置下发与查询、错误上报（control.go）
//   - B 协议机制契约：链机制载荷（payloads_contracts.go 上半部）
//   - C 受理 / 补报 / 调用账本一族：payloads_v2.go 全部类型（等 WP-3.1 契约定稿后一次搬迁）
//   - D 遗留业务 DTO：因为调用方与被调方共用 Go 结构体而暂时留在这里的类型
//     （payloads_contracts.go 下半部；待调用方改用本地最小结构体后再迁回所属服务）
//
// 各服务自己的线载荷（method 的入参与回执）定义在各自模块的 payloads 包。
// 任何新增导出类型必须经 exports_*_test.go 显式归类登记，多一个少一个都编译失败。
package protocol
