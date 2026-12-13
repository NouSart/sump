package integration_test

// capabilities 必须真的能从 WS 动作入口调到，而不只是直接调处理器。
// 之前的能力测试直接调 s.capabilities，注册漏了也照样绿——这里补上真实链路。
//
// 严格鉴权：起一套 strict 设置中心，approval 用登记的令牌与密钥注册；
// 测试客户端用 DialAs 以登记身份 `observer` 连接（不再裸拨号 + 帧里自称 from）。

import (
	"context"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/approval/analysis"
	"github.com/NouSart/sump/approval/engine"
	"github.com/NouSart/sump/approval/policy"
	approval "github.com/NouSart/sump/approval/server"
	"github.com/NouSart/sump/spv2"
)

func TestCapabilitiesActionOverWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	logger := log.New(io.Discard, "", 0)

	f := &fixture{ctx: ctx, logger: logger}
	f.startStrictCenter(t, nil)

	e, err := engine.New(analysis.Bash{}, policy.DefaultJSON)
	if err != nil {
		t.Fatal(err)
	}
	enrollFile, keyFile, authMode := f.auth(t, "approval")
	a, err := approval.New(approval.Config{
		Name: "approval", Listen: "127.0.0.1:0", Center: f.center,
		Engine: e, PolicyJSON: policy.DefaultJSON, Logger: logger,
		EnrollFile: enrollFile, KeyFile: keyFile, AuthMode: authMode,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.start(t, a.Service)

	client := f.dialAs(t, "observer", a.WsURL())
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("observer"), spv2.ServiceRef("approval"), "capabilities", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		SchemaVersion int      `msgpack:"schema_version"`
		Dialects      []string `msgpack:"dialects"`
		AutoApprove   string   `msgpack:"auto_approve"`
	}
	if err := client.CallDecode(ctx, call, &got); err != nil {
		t.Fatalf("capabilities 经动作入口调用失败: %v", err)
	}
	if got.SchemaVersion != 1 || got.AutoApprove != "low" {
		t.Fatalf("capabilities 回执不符: %+v", got)
	}
	if len(got.Dialects) != 2 || got.Dialects[0] != "powershell" || got.Dialects[1] != "bash" {
		t.Fatalf("方言声明不符: %+v", got.Dialects)
	}

	// 对照：strict 真的生效——裸连接（不带 hello.auth）拿不到身份，连调用前就被拒。
	// 没有这条，「登记身份后调用成功」也可能只是服务落在过渡期 off 模式（那种模式下
	// 帧里自称的 from 照样能调通），迁移后的绿就不能证明鉴权口径真的改严了。
	bare, err := spv2.Dial(ctx, a.WsURL())
	if err != nil {
		t.Fatal(err)
	}
	defer bare.Close()
	hctx, hcancel := context.WithTimeout(ctx, 5*time.Second)
	_, herr := bare.Hello(hctx, spv2.ServiceRef("observer"), spv2.ServiceRef("approval"))
	hcancel()
	if !spv2.IsCode(herr, spv2.CodePermissionDenied) || !strings.Contains(herr.Error(), "hello.auth") {
		t.Fatalf("strict 下裸连接应被拒（permission_denied / hello.auth），实际: %v", herr)
	}
}
