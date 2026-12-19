package server

import (
	"fmt"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/vmihailenco/msgpack/v5"
)

func defaultReportSigner(raw reportsig.RawFields, role string, seed []byte) (reportsig.Envelope, error) {
	return reportsig.Sign(raw, role, seed)
}

// syncTerminalRawFields 只从即将发出的终态补报取值，签署的原始字段必须与最终线上字段逐项一致。
func syncTerminalRawFields(work, callID, sourceService string, payload protocol.AsyncResultPayload) reportsig.RawFields {
	return reportsig.RawFields{
		Work:          work,
		CallID:        callID,
		SourceService: sourceService,
		ReportID:      payload.ReportID,
		ReportSeq:     int64(payload.ReportSeq),
		RemoteItemID:  payload.ItemID,
		RawPhase:      payload.Phase,
		Final:         payload.Final,
		Text:          payload.Text,
		Data:          append([]byte(nil), payload.Data...),
	}
}

// signSyncTerminalReport 用骨架密钥的种子副本签发同步终态补报，角色固定 work_agent；副本签后即清。
func (s *Server) signSyncTerminalReport(raw reportsig.RawFields) (reportsig.Envelope, error) {
	seed, err := s.PrivateKeySeed()
	if err != nil {
		return reportsig.Envelope{}, fmt.Errorf("读取服务签名密钥失败: %w", err)
	}
	defer clear(seed)
	env, err := defaultReportSigner(raw, reportsig.RoleWorkAgent, seed)
	if err != nil {
		return reportsig.Envelope{}, err
	}
	if err := env.ValidateShape(); err != nil {
		return reportsig.Envelope{}, err
	}
	return env, nil
}

// sealSyncTerminalReport 先对最终原始字段签一次，再把完整载荷一次性编码为固定 MessagePack 字节；
// 发送路径只透传这串字节，不重签、不重编。
func sealSyncTerminalReport(work, callID, sourceService string, payload protocol.AsyncResultPayload, sign func(reportsig.RawFields) (reportsig.Envelope, error)) (msgpack.RawMessage, error) {
	if payload.ReportSeq != 1 || !payload.Final {
		return nil, fmt.Errorf("同步终态补报必须 report_seq=1 且 final=true（收到 report_seq=%d final=%v）", payload.ReportSeq, payload.Final)
	}
	if sign == nil {
		return nil, fmt.Errorf("同步终态补报缺少签名器")
	}
	payload.Data = append(msgpack.RawMessage(nil), payload.Data...)
	raw := syncTerminalRawFields(work, callID, sourceService, payload)
	env, err := sign(raw)
	if err != nil {
		return nil, err
	}
	if err := env.ValidateShape(); err != nil {
		return nil, err
	}
	payload.SigAlg, payload.SignerKeyFP, payload.Sig = env.SigAlg, env.SignerKeyFP, append([]byte(nil), env.Sig...)
	wire, err := protocol.EncodePayload(payload)
	if err != nil {
		return nil, fmt.Errorf("编码同步终态补报失败: %w", err)
	}
	return append(msgpack.RawMessage(nil), wire...), nil
}

func (s *Server) prepareSyncTerminalReport(work, callID string, payload protocol.AsyncResultPayload) (msgpack.RawMessage, error) {
	wire, err := sealSyncTerminalReport(work, callID, s.cfg.Name, payload, s.signSyncTerminalReport)
	if err != nil {
		return nil, fmt.Errorf("同步调用 %s 的补报 %s（report_id=%s, report_seq=%d）签发失败: %w", callID, payload.Phase, payload.ReportID, payload.ReportSeq, err)
	}
	return wire, nil
}
