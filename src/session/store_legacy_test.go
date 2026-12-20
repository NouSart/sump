package session

// store 是包内历史单测使用的直调入口，仅存在于测试构建：生产路径只认 storeCall
// （无 Report → storeV2；携带 Report → admitStoreReport），编译期杜绝生产代码绕过补报准入。

import "github.com/NouSart/sump/protocol"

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
