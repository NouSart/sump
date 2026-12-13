package tests

// 名片与实现一致性：每个 method 的 Input/Output Schema 必须覆盖 handler 真正解码 / 回复的
// 结构体字段（schemacheck）。工具 method（save / fetch）与非工具 method（fetch_full）都查。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
)

func imageMethod(t *testing.T, methods []spv2.Method, name string) spv2.Method {
	t.Helper()
	for _, m := range methods {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("images 名片里没有 method %q: %+v", name, methods)
	return spv2.Method{}
}

// TestImageMethodSchemasMatchPayloads：3 个动作的 input/output Schema 覆盖实际解码 / 回复的结构体。
func TestImageMethodSchemasMatchPayloads(t *testing.T) {
	reg := registeredImagesCard(t)

	save := imageMethod(t, reg.Methods, "save")
	if err := schemacheck.Check(protocol.ImageSavePayload{}, save.Input); err != nil {
		t.Errorf("save.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.ImageSaveResult{}, save.Output); err != nil {
		t.Errorf("save.output 与实际回执不符: %v", err)
	}

	fetch := imageMethod(t, reg.Methods, "fetch")
	if err := schemacheck.Check(protocol.ImageFetchPayload{}, fetch.Input); err != nil {
		t.Errorf("fetch.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.ImageFetchResult{}, fetch.Output); err != nil {
		t.Errorf("fetch.output 与实际回执不符: %v", err)
	}

	// fetch_full 复用 ImageFetchPayload 解码（reasoner 发过来的就是这个类型），但 handler 只读 id：
	// 坐标与缩略参数在 fetch_full 上没有语义，不写进对外 Schema。豁免必须在这里显式列出。
	full := imageMethod(t, reg.Methods, "fetch_full")
	if err := schemacheck.Check(protocol.ImageFetchPayload{}, full.Input,
		schemacheck.Options{ExemptFields: []string{"x1", "y1", "x2", "y2", "max_side"}}); err != nil {
		t.Errorf("fetch_full.input 与实际解码不符（已豁免不使用的位置参数）: %v", err)
	}
	if err := schemacheck.Check(protocol.ImageFetchResult{}, full.Output); err != nil {
		t.Errorf("fetch_full.output 与实际回执不符: %v", err)
	}
}
