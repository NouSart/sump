package payloads

// 线格式回归：本用例原在 src/protocol/shared_test.go 的 TestConversationOpenAndArchivePayload
// 里（归档那半边），类型迁到本包后随类型一起搬来，断言与原用例一致，不减弱。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
)

func TestConversationArchivePayloadRoundTrip(t *testing.T) {
	raw, err := protocol.EncodePayload(ConversationArchivePayload{ID: "frontend:private:owner-x", Archived: true})
	if err != nil {
		t.Fatal(err)
	}
	var archived ConversationArchivePayload
	if err := protocol.DecodeRaw(raw, &archived); err != nil {
		t.Fatal(err)
	}
	if !archived.Archived {
		t.Fatalf("archived 丢了: %+v", archived)
	}
}
