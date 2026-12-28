package session

import "github.com/NouSart/sump/protocol"

// 包内单测直调普通消息。生产入口 prepareStoreCall 另对补报做准入检查。
func (s *Server) store(body []byte, c caller) (any, error) {
	var p protocol.StorePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	return finishReceipt(s.prepareStore(&p, c))
}
