package service

import (
	"context"

	"github.com/NouSart/sump/spv2"
)

// nativeConfigure 承接设置中心下发的单个设置项。
//
// 第四步 C 的入口守卫：只有「设置中心身份」或「持 admin 能力的调用方」能改配置
// （见 configure_auth.go 的 mayConfigure）。拒绝发生在解码 / 校验 / 应用之前：
// 配置不变、OnSetting 回调不触发、没有任何副作用。
func (s *Service) nativeConfigure(_ context.Context, call *spv2.Call) error {
	c := s.Caller(call)
	if !s.mayConfigure(c) {
		return s.denyConfigure(call, c)
	}
	out, err := s.configure(call.Frame.Body)
	if err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return call.Reply(out)
}
