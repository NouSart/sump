package service

import (
	"context"
	"errors"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// nativeConfigure 承接设置中心下发的单个设置项。
//
// 先核验中心身份或管理员权限，再校验目标、参数和版本。
// 权限校验失败时不会推进版本或触发设置回调。
func (s *Service) nativeConfigure(ctx context.Context, call *spv2.Call) error {
	c := s.Caller(call)
	fromCenter, allowed := s.mayConfigure(c)
	if !allowed {
		return s.denyConfigure(call, c)
	}
	if call.Frame.To.Kind != "service" || call.Frame.To.ID != s.cfg.Name {
		return call.ReplyError(spv2.CodePermissionDenied, "设置目标不匹配", false, nil)
	}
	var wire struct {
		Key          string  `msgpack:"key"`
		Value        *string `msgpack:"value"`
		Default      *string `msgpack:"default"`
		Overridden   *bool   `msgpack:"overridden"`
		Registration *string `msgpack:"registration"`
		Revision     *uint64 `msgpack:"revision"`
	}
	if err := call.Frame.DecodeBody(&wire); err != nil || wire.Value == nil || wire.Key == "" {
		return call.ReplyError(spv2.CodeInvalidArgument, "configure 需要 key 和 value，清空请传空串", false, nil)
	}
	entry, err := s.writableSetting(wire.Key)
	if err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	var registration string
	var done <-chan struct{}
	if fromCenter {
		registration, done, err = s.settingScope(ctx)
		if err != nil {
			return call.ReplyError(spv2.CodeConflict, err.Error(), false, nil)
		}
	}
	// 管理员直调只能改变当前值，不能伪造下发版本。已协商的中心也不能降级为无版本写入。
	if registration == "" {
		if wire.Registration != nil || wire.Revision != nil {
			return call.ReplyError(spv2.CodePermissionDenied, errSettingScope.Error(), false, nil)
		}
	} else if wire.Registration == nil || *wire.Registration != registration || wire.Revision == nil ||
		wire.Default == nil || wire.Overridden == nil ||
		*wire.Default != entry.preset || (entry.kind == settingNormal && !*wire.Overridden && *wire.Value != *wire.Default) {
		return call.ReplyError(spv2.CodeConflict, errSettingScope.Error(), false, nil)
	}

	report, err := func() (*protocol.ReportSettingPayload, error) {
		if registration != "" {
			if err := s.trackSetting(entry.lane, registration, *wire.Revision); err != nil {
				return nil, err
			}
		}
		if !entry.lane.acquire(ctx, done) {
			return nil, errNoDecision
		}
		defer entry.lane.release()
		if registration == "" {
			return nil, s.applyEntry(entry, *wire.Value, 0)
		}
		p := protocol.ConfigurePayload{Registration: registration, Revision: *wire.Revision,
			Key: wire.Key, Value: *wire.Value, Default: *wire.Default, Overridden: *wire.Overridden}
		_, r, err := s.applyOrdered(entry, p)
		return r, err
	}()
	if err != nil {
		if errors.Is(err, errNoDecision) {
			return call.ReplyError(spv2.CodeInternal, err.Error(), false, nil)
		}
		if errors.Is(err, errSettingStale) || errors.Is(err, errSettingConflict) || errors.Is(err, errSettingScope) {
			return call.ReplyError(spv2.CodeConflict, err.Error(), false, nil)
		}
		var details map[string]any
		if report != nil {
			details = map[string]any{"report": report}
		}
		if entry.kind == settingSecret {
			err = publicSecretError(err)
		}
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, details)
	}
	return call.Reply(protocol.ConfigureResult{Status: protocol.SettingApplied, Report: report})
}

func configureSchema() map[string]any {
	return map[string]any{
		"type": "object", "required": []string{"key", "value"},
		"properties": map[string]any{
			"key": map[string]any{"type": "string"}, "value": map[string]any{"type": "string"},
			"default": map[string]any{"type": "string"}, "overridden": map[string]any{"type": "boolean"},
			"registration": map[string]any{"type": "string"}, "revision": map[string]any{"type": "integer"},
		},
	}
}

func configureResultSchema() map[string]any {
	return map[string]any{
		"type": "object", "required": []string{"status"},
		"properties": map[string]any{"status": map[string]any{"type": "string"}, "report": genericSchema()},
	}
}
