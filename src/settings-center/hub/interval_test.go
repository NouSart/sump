package hub

import (
	"io"
	"log"
	"math"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// 三个周期必须都能用 time.Duration 表示。不能让乘法溢出把正常连接立即摘除。
func TestSweepIntervalDoesNotWrap(t *testing.T) {
	limit := int64(math.MaxInt64) / int64(time.Millisecond)
	for _, ms := range []int64{limit/2 + 1, limit/3 + 1, limit + 1, math.MaxInt64} {
		h := New(log.New(io.Discard, "", 0))
		card := protocol.ServiceCard{Name: "service", HeartbeatMS: ms}
		h.Register(card, newRecorder(t))
		now := h.lastSeen[card.Name]
		if _, changed := h.Sweep(now.Add(time.Millisecond), time.Second); changed {
			t.Errorf("心跳周期 %dms 在 1ms 内误摘牌", ms)
		}
	}
}
