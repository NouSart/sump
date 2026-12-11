package tests

// 名片里的 Schema 必须覆盖实现真正解码的载荷结构体（schemacheck 反射比对）。
//
// 名册迁移后 Input/Output 的散文与字段说明都只剩 Schema 这一个家：deliver 的 Schema 缺字段，
// 调用方（reasoner 的交付）就会按错的参数名发帧。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
)

// TestQQDeliverSchemaMatchesPayload：deliver 的 Input 覆盖 handler 解码的
// protocol.DeliverPayload；Output 是空回执（只表示"已发回 QQ"），不编造 properties。
func TestQQDeliverSchemaMatchesPayload(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	startQQ(t, sc, nc, "2271917353")
	card := qqCard(t, sc)

	var input, output map[string]any
	for _, m := range card.Methods {
		if m.Name == "deliver" {
			input, output = m.Input, m.Output
		}
	}
	if input == nil {
		t.Fatalf("名片里没有 deliver method: %+v", card.Methods)
	}

	// handler 解的就是 protocol.DeliverPayload（src/qq/server/server.go 的 deliver）。
	if err := schemacheck.Check(protocol.DeliverPayload{}, input); err != nil {
		t.Fatalf("deliver.input 与 handler 解码的载荷不符: %v", err)
	}

	// 回执是空对象（deliver 成功只表示已发回 QQ，没有结构化返回值）：
	// 这是显式豁免——无结构体可反射，也不编造 properties，只留一句说明。
	props, _ := output["properties"].(map[string]any)
	if len(props) != 0 {
		t.Fatalf("deliver.output 不该有 properties（回执是空对象）: %+v", props)
	}

	// 散文只剩 Schema 这一个家：两句都必须与迁移前 provides 的一致。
	if got := protocol.SchemaDescription(input); got != "{text, conversation_id}" {
		t.Fatalf("deliver.input 的顶层 description = %q, 期望迁移前 provides 的散文", got)
	}
	if got := protocol.SchemaDescription(output); got != "回执（已发回 QQ）" {
		t.Fatalf("deliver.output 的顶层 description = %q, 期望迁移前 provides 的散文", got)
	}
}
