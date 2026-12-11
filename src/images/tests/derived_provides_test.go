package tests

// images 的名册 provides 不再手写：骨架据已注册 method 派生（WP-1.2b）。
//
// 迁移前的手写清单（d80fe83 的 src/images/server/server.go）作为显式期望钉在这里，
// 证明派生不改变既有公开动作的 Action / Tool / LongRunning / Batchable，且原来 provides
// 里的 Input/Output 散文原样来自对应 Schema 顶层的 description。

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/images/server"
	"github.com/NouSart/sump/images/store"
	"github.com/NouSart/sump/protocol"
)

// legacyImageProvides 是迁移前手写的 provides（一字未改，含散文与标志）。
var legacyImageProvides = []protocol.Provide{
	{Action: "save", Tool: true, Input: "{url} 或 {data(base64), mime}", Output: "{id, mime, size}"},
	{Action: "fetch", Tool: true, Input: "{id, x1?,y1?,x2?,y2?, max_side?}（不带坐标 = 缩略图，长边 ≤ max_side 默认 768；给矩形 = 该区域的原图，坐标是原图像素）", Output: "{id, mime, data(base64), size, original_width, original_height, width, height, x1,y1,x2,y2, downscaled, data_bytes}（原图尺寸与本次窗口都回传，方便平移）"},
	{Action: "fetch_full", Input: "{id}", Output: "{id, mime, data(base64), size}（原图，不做任何处理；服务间调用专用，不给模型）"},
}

// registeredImagesCard 取 images 的注册名片：派生 provides 与 methods 都来自这一份数据。
func registeredImagesCard(t *testing.T) protocol.RegisterPayload {
	t.Helper()
	sc := startStubCenter(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"), filepath.Join(t.TempDir(), "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := server.New(server.Config{Name: "images", Listen: "127.0.0.1:0", Center: sc.URL(),
		HeartbeatInterval: 200 * time.Millisecond, Store: st}, log.New(os.Stdout, "[images-test] ", log.LstdFlags))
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

// TestImagesProvidesDerivedFromMethods：派生 provides 与迁移前手写清单逐条相同（按动作名排序），
// 且 Action 集合等于 methods 的名字集合；派生额外带出的控制面 method 不是工具。
func TestImagesProvidesDerivedFromMethods(t *testing.T) {
	reg := registeredImagesCard(t)
	if len(reg.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}

	byAction := map[string]protocol.Provide{}
	for _, p := range reg.Provides {
		if _, dup := byAction[p.Action]; dup {
			t.Fatalf("provides 出现重复动作 %q: %+v", p.Action, reg.Provides)
		}
		byAction[p.Action] = p
	}

	// 1. 迁移前的手写清单逐项相同：四项标志 + Input/Output 散文。
	legacy := append([]protocol.Provide(nil), legacyImageProvides...)
	sort.Slice(legacy, func(i, j int) bool { return legacy[i].Action < legacy[j].Action })
	for _, want := range legacy {
		got, ok := byAction[want.Action]
		if !ok {
			t.Fatalf("派生 provides 丢了迁移前声明的动作 %q: %+v", want.Action, reg.Provides)
		}
		if got.Tool != want.Tool || got.LongRunning != want.LongRunning || got.Batchable != want.Batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.Action, got.Tool, got.LongRunning, got.Batchable, want.Tool, want.LongRunning, want.Batchable)
		}
		if got.Input != want.Input || got.Output != want.Output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.Action, got.Input, got.Output, want.Input, want.Output)
		}
	}

	// 2. provides 的 Action 集合等于 methods 的名字集合（名片即注册内容）。
	var methodNames, provideActions []string
	for _, m := range reg.Methods {
		methodNames = append(methodNames, m.Name)
	}
	for action := range byAction {
		provideActions = append(provideActions, action)
	}
	sort.Strings(methodNames)
	sort.Strings(provideActions)
	if strings.Join(methodNames, ",") != strings.Join(provideActions, ",") {
		t.Fatalf("provides 的 Action 集合应等于 methods 的名字集合:\n methods = %v\n provides = %v", methodNames, provideActions)
	}

	// 3. 派生额外带来的控制面 method（configure / hello / health / metrics）不是工具、
	//    不是长任务、不可批量——模型的工具集不因迁移而改变。
	legacySet := map[string]bool{}
	for _, p := range legacyImageProvides {
		legacySet[p.Action] = true
	}
	extra := 0
	for _, p := range reg.Provides {
		if legacySet[p.Action] {
			continue
		}
		extra++
		if p.Tool || p.LongRunning || p.Batchable {
			t.Fatalf("控制面动作 %q 不应作为工具/长任务/批量动作暴露: %+v", p.Action, p)
		}
	}
	if extra == 0 {
		t.Fatal("派生 provides 应额外覆盖名片里的控制面 method（configure/hello/health/metrics）")
	}
}
