// Package protocol 是 SUMP 的跨服务业务协议。
//
// 本包只允许存在以下几类导出：
//
//   - A 控制面 / 线协议：注册、名册、心跳、设置下发与查询、错误上报（control.go）
//   - B 跨服务契约：在生产代码里被两个及以上其它模块引用的类型（payloads_contracts.go）
//   - C 受理 / 补报 / 调用账本一族：payloads_v2.go 全部类型（等 WP-3.1 契约定稿后一次搬迁）
//
// 单归属类型（D）已被拆分到 payloads_<模块名>.go，下一步将迁回所属服务。
// 无引用类型（E）在 payloads_unused.go 列出，是否删除由主代理决定。
//
// 判断规则：被两个以上服务在生产代码里共用的载荷才叫契约。
// 任何新增导出类型必须经 exports_*_test.go 显式归类登记，多一个少一个都编译失败。
package protocol
