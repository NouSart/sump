package tests

// 名册 methods 的契约：迁移前的手写公开动作清单（d80fe83 的 src/images/server/server.go）
// 作为显式期望钉在这里，证明改成 method 声明后既有公开动作的 Tool / LongRunning / Batchable
// 与 Input/Output 散文（各自 Schema 顶层 description）逐条不变，且控制面 method 不会被当作
// 工具暴露——模型的工具集不因这次迁移而改变。

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/images/server"
	"github.com/NouSart/sump/images/store"
	"github.com/NouSart/sump/protocol"
)

// legacyDecl 是迁移前名片里一个动作的声明：名称 + 三个暴露标志 + 输入/输出散文。
// 迁移前它是手写能力清单里的一条；名片只剩 methods 后这些期望值原样保留，用来和
// 注册名片里的 method 逐条比对。
type legacyDecl struct {
	Name        string
	Tool        bool
	LongRunning bool
	Batchable   bool
	Input       string
	Output      string
}

// legacyImageDeclarations 是迁移前的公开动作清单（一字未改，含散文与标志）。
var legacyImageDeclarations = []legacyDecl{
	{Name: "save", Tool: true, Input: "{url} 或 {data(base64), mime}", Output: "{id, mime, size}"},
	{Name: "fetch", Tool: true, Input: "{id, x1?,y1?,x2?,y2?, max_side?}（不带坐标 = 缩略图，长边 ≤ max_side 默认 768；给矩形 = 该区域的原图，坐标是原图像素）", Output: "{id, mime, data(base64), size, original_width, original_height, width, height, x1,y1,x2,y2, downscaled, data_bytes}（原图尺寸与本次窗口都回传，方便平移）"},
	{Name: "fetch_full", Input: "{id}", Output: "{id, mime, data(base64), size}（原图，不做任何处理；服务间调用专用，不给模型）"},
}

// registeredImagesCard 取 images 的注册名片：method 声明是名册内容的唯一来源。
func registeredImagesCard(t *testing.T) protocol.RegisterPayload {
	t.Helper()
	sc := startStubCenter(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"), filepath.Join(t.TempDir(), "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := server.New(testAuthConfig(server.Config{Name: "images", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 200 * time.Millisecond, Store: st}), log.New(os.Stdout, "[images-test] ", log.LstdFlags))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)

	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, reg := range sc.Registers() {
			if reg.Name == "images" {
				return reg
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("images 没有在 5s 内向设置中心注册")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestImagesMethodsMatchMigratedDeclarations：注册名片里的 methods 与迁移前手写清单逐条相同
// （按动作名取），且多出来的只能是控制面 method（不暴露给模型）。
func TestImagesMethodsMatchMigratedDeclarations(t *testing.T) {
	reg := registeredImagesCard(t)
	if len(reg.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}
	seen := map[string]bool{}
	for _, m := range reg.Methods {
		if seen[m.Name] {
			t.Fatalf("名册 methods 出现重复 method %q: %+v", m.Name, reg.Methods)
		}
		seen[m.Name] = true
	}

	// 1. 迁移前的公开动作逐项相同：三个暴露标志 + Input/Output 散文（取 Schema 顶层 description）。
	for _, want := range legacyImageDeclarations {
		got := imageMethod(t, reg.Methods, want.Name)
		if got.Tool != want.Tool || got.LongRunning != want.LongRunning || got.Batchable != want.Batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.Name, got.Tool, got.LongRunning, got.Batchable, want.Tool, want.LongRunning, want.Batchable)
		}
		gotIn, gotOut := protocol.SchemaDescription(got.Input), protocol.SchemaDescription(got.Output)
		if gotIn != want.Input || gotOut != want.Output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.Name, gotIn, gotOut, want.Input, want.Output)
		}
	}

	// 2. 多出来的 method 只能是控制面（configure / hello / health / metrics）：不是工具、
	//    不是长任务、不可批量——模型的工具集不因迁移而改变。
	legacySet := map[string]bool{}
	for _, d := range legacyImageDeclarations {
		legacySet[d.Name] = true
	}
	extra := 0
	for _, m := range reg.Methods {
		if legacySet[m.Name] {
			continue
		}
		extra++
		if m.Tool || m.LongRunning || m.Batchable {
			t.Fatalf("控制面 method %q 不应作为工具/长任务/批量动作暴露: %+v", m.Name, m)
		}
	}
	if extra == 0 {
		t.Fatal("名册 methods 应额外覆盖名片里的控制面 method（configure/hello/health/metrics）")
	}
}
