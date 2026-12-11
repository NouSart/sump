// 工具参数边界：LLM 给的 JSON 数字必须先归一成整数，否则服务侧整数字段解码会失败
// （实测故障：timer.sleep 的 ms、memory.remember 的 priority 都报 msgpack invalid code=cb）。
package server

import (
	"testing"

	"github.com/NouSart/sump/protocol"
)

func TestArgsToRawNormalizesNumbers(t *testing.T) {
	raw, err := argsToRaw(`{"kind":"身份","content":"我叫测试者","priority":3}`)
	if err != nil {
		t.Fatal(err)
	}
	// 用 map 验证数字归一效果：不依赖 memory 的 RememberPayload 结构体，
	// 因为 reasoner 不 import 其他业务服务的包。
	var v map[string]any
	if err := protocol.DecodeRaw(raw, &v); err != nil {
		t.Fatalf("工具参数应能被解码为 map（整数字段归一后应通过 msgpack 解码）: %v", err)
	}
	if v["priority"] != any(int64(3)) {
		t.Fatalf("priority 应归一成 int64，得到 %T(%v)", v["priority"], v["priority"])
	}
	if v["kind"] != any("身份") || v["content"] != any("我叫测试者") {
		t.Fatalf("载荷字段不符: %+v", v)
	}

	// 嵌套数字同样归一（例如 {ms: 8000} 这类）
	raw, err = argsToRaw(`{"ms":8000,"note":"测试","extra":{"priority":0}}`)
	if err != nil {
		t.Fatal(err)
	}
	var v2 map[string]any
	if err := protocol.DecodeRaw(raw, &v2); err != nil {
		t.Fatalf("嵌套结构应能解码: %v", err)
	}
	if v2["ms"] != any(int64(8000)) {
		t.Fatalf("ms 应归一成 int64，得到 %T(%v)", v2["ms"], v2["ms"])
	}
}
