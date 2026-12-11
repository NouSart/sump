package shared

// 红线回归共享测试助手：常量、样本值与断言函数。
// 本文件不 import 任何业务模块（只依赖标准库与 experience 自己的子包），
// 供 shared 包内所有红线测试复用。

import (
	"strings"
	"testing"

	"github.com/NouSart/sump/experience/redact"
)

// mustOpaque 把会话 id 收成库里实际存放的形状（测试拿它比对键）。
func mustOpaque(t *testing.T, raw string) string {
	t.Helper()
	v, err := redact.SessionID(raw)
	if err != nil {
		t.Fatalf("SessionID(%q) 出错: %v", raw, err)
	}
	return v
}

// 造的样本值：形状与事故里那几行同类，值本身不对应任何真实账号 / 机器 / 密钥。
const (
	fakeQQ        = "987654321"
	fakeWinPath   = `D:\srv\app\data\x.db`
	fakeWinFwd    = `C:/Windows/x`
	fakePosix     = `/srv/app/logs/app.log`
	fakeURL       = `ws://127.0.0.1:3000`
	fakeToken     = `sk-abcdefgh12345678`
	fakeTokenBare = `a1b2c3d4e5f6g7`
	fakePhone     = "13812345678"
	fakeEmail     = "someone@example.com"
	fakeTaskID    = "t20261101T170150-de9fa74c9a53"
	fakeCIDPlain  = "qq:private:" + fakeQQ
)

// leaky 是"绝不能进共享库"的样本值清单。
var leaky = []string{fakeQQ, fakeWinPath, fakeWinFwd, fakePosix, fakeURL, fakeToken, fakeTokenBare, fakePhone, fakeEmail}

// assertNoLeak 断言一批文本里不含任何一个样本原值。
func assertNoLeak(t *testing.T, what string, texts ...string) {
	t.Helper()
	joined := strings.Join(texts, "\n")
	for _, bad := range leaky {
		if strings.Contains(joined, bad) {
			t.Errorf("%s 里泄露了 %q", what, bad)
		}
	}
}
