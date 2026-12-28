package spv2

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

// 直接编码样本，避免发帧器自动补齐待测的缺失字段。
func TestInboundFrames(t *testing.T) {
	data, err := os.ReadFile("testdata/inbound.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Want string
		Frame      map[string]any
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("缺少共用收帧样本")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			if s, ok := tc.Frame["stream"].(map[string]any); ok {
				if n, ok := s["seq"].(float64); ok && n == float64(int64(n)) {
					s["seq"] = int64(n)
				}
			}
			data, err := msgpack.Marshal(tc.Frame)
			if err != nil {
				t.Fatal(err)
			}
			f, err := Unmarshal(data)
			if err != nil {
				t.Fatal(err)
			}
			f.normalizeOptional()
			got := "ok"
			if err := f.Validate(); err != nil {
				got = codeOf(err)
			}
			if got != tc.Want {
				t.Fatalf("判定 %s，期望 %s", got, tc.Want)
			}
		})
	}
}
