package spv2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// spec §3.5/§10：流式必须有界——并发流上限、单流字节上限、seq 从 1 递增。

func TestServerStreamConcurrentLimit(t *testing.T) {
	card := wsTestCard(wsTestMethod("stream"))
	card.Limits.MaxStream = 1
	srv, url := wsStartServer(t, card)
	errCh := make(chan error, 4)
	srv.Handle("stream", func(_ context.Context, c *Call) error {
		if err := c.SendStream("s1", 1, false, "a", ""); err != nil {
			return err
		}
		errCh <- c.SendStream("s2", 1, false, "b", "") // 第二个流必须被拒
		if err := c.SendStream("s1", 2, true, "a", StatusOK); err != nil {
			return err
		}
		// 结束的是整次请求。名额只供下一次请求使用。
		errCh <- c.SendStream("s2", 1, false, "b", "")
		return nil
	})
	c := wsDialClient(t, url)
	for i := 1; i <= 2; i++ {
		ch, err := c.Stream(wsCtx(t), wsCall(t, AgentRef("client"), "stream", nil))
		if err != nil {
			t.Fatal(err)
		}
		first, last := nextPart(t, ch), nextPart(t, ch)
		if first.Stream == nil || first.Stream.Seq != 1 || last.Stream == nil || !last.Stream.End || last.Status != StatusOK {
			t.Fatalf("第 %d 次请求的流不完整，首块 %+v，尾块 %+v", i, first, last)
		}
		for _, want := range []string{CodeResourceExhausted, CodeConflict} {
			select {
			case err := <-errCh:
				if !IsCode(err, want) {
					t.Fatalf("额外流错误 = %v，期望 %s", err, want)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("没有收到 %s", want)
			}
		}
	}
}

func TestServerStreamBufferLimit(t *testing.T) {
	card := wsTestCard(wsTestMethod("stream"))
	srv, url := wsStartServer(t, card, WithMaxStreamBuffer(4))
	errCh := make(chan error, 1)
	srv.Handle("stream", func(_ context.Context, c *Call) error {
		errCh <- c.SendStream("s", 1, false, "0123456789", "")
		return c.SendStream("s", 1, true, "x", StatusOK)
	})
	c := wsDialClient(t, url)
	ch, err := c.Stream(wsCtx(t), wsCall(t, AgentRef("client"), "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	select {
	case err := <-errCh:
		if !IsCode(err, CodeResourceExhausted) {
			t.Fatalf("超 buffer err = %v, want resource_exhausted", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有拿到超 buffer 的拒绝错误")
	}
}

func TestServerStreamRejectedChunkKeepsProgress(t *testing.T) {
	card := wsTestCard(wsTestMethod("produce"))
	call := wsCall(t, AgentRef("client"), "produce", nil)
	first, err := NewStreamFrame(call, card.Actor, "s", 1, false, "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	// 两个单块各自可以发送，合起来超限。只拒绝后一个，保留第一个的位置。
	limit := int64(2*len(first.Body) - 1)
	srv, url := wsStartServer(t, card, WithMaxStreamBuffer(limit), WithMaxStreams(1))
	results := make(chan [4]error, 1)
	srv.Handle("produce", func(_ context.Context, c *Call) error {
		if err := c.SendStream("s", 1, false, "abc", ""); err != nil {
			return err
		}
		results <- [4]error{
			c.SendStream("s", 2, false, "abc", ""),
			c.SendStream("other", 1, false, "x", ""),
			c.SendStream("s", 1, false, "x", ""),
			c.SendStream("s", 2, false, "abc", ""),
		}
		return c.SendStream("s", 2, true, "x", StatusOK)
	})
	client := wsDialClient(t, url)
	ch, err := client.Stream(wsCtx(t), call)
	if err != nil {
		t.Fatal(err)
	}
	nextPart(t, ch)
	select {
	case got := <-results:
		for i, want := range []string{CodeResourceExhausted, CodeResourceExhausted, CodeInvalidArgument, CodeResourceExhausted} {
			if !IsCode(got[i], want) {
				t.Errorf("第 %d 次发送应返回 %s，得到 %v", i+1, want, got[i])
			}
		}
	case <-time.After(time.Second):
		t.Fatal("发送端没有返回超限结果")
	}
	if end := nextPart(t, ch); end.Stream == nil || !end.Stream.End || end.Stream.Seq != 2 || end.Status != StatusOK {
		t.Fatalf("第二块缩小后应能正常结束，得到 %+v", end)
	}
}

func TestServerStreamSeqMustIncrement(t *testing.T) {
	card := wsTestCard(wsTestMethod("stream"))
	srv, url := wsStartServer(t, card)
	errCh := make(chan error, 1)
	srv.Handle("stream", func(_ context.Context, c *Call) error {
		if err := c.SendStream("s", 1, false, "a", ""); err != nil {
			return err
		}
		errCh <- c.SendStream("s", 3, false, "b", "") // 跳号必须被拒
		return c.SendStream("s", 2, true, "c", StatusOK)
	})
	c := wsDialClient(t, url)
	ch, err := c.Stream(wsCtx(t), wsCall(t, AgentRef("client"), "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	select {
	case err := <-errCh:
		if !IsCode(err, CodeInvalidArgument) {
			t.Fatalf("跳号 err = %v, want invalid_argument", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有拿到跳号的拒绝错误")
	}
}

// 客户端必须能从线上帧发现 seq 缺口/重复并记账（spec §10 的接收侧义务）。
func TestClientStreamGapCounted(t *testing.T) {
	frames, reg := receiveSequence(t, []int64{1, 3, 3, 4})
	missing, duplicate := 0.0, 0.0
	for _, m := range reg.Snapshot() {
		if m.Name != "sump_stream_gap_total" {
			continue
		}
		switch m.Labels["outcome"] {
		case "missing":
			missing += m.Value
		case "duplicate":
			duplicate += m.Value
		}
	}
	if missing < 1 || duplicate < 1 {
		t.Fatalf("gap 记账 missing=%v duplicate=%v, want both >=1", missing, duplicate)
	}
	if len(frames) != 2 || frames[0].Stream == nil || frames[0].Stream.Seq != 1 || frames[1].Status != StatusError || !IsCode(frames[1].Error, CodeInvalidArgument) || len(frames[1].Body) != 0 {
		t.Fatalf("缺第二块时只能交付第一块和错误终态，得到 %d 帧，末帧状态 %s", len(frames), frames[len(frames)-1].Status)
	}
}

func TestStreamOrdersWithBoundedBuffer(t *testing.T) {
	overflow := make([]int64, maxQueuedParts+2)
	for i := range overflow {
		overflow[i] = int64(i + 2)
	}
	for _, tc := range []struct {
		name        string
		input, want []int64
		code        string
	}{
		{"reorder", []int64{1, 3, 3, 2, 2, 4}, []int64{1, 2, 3, 4}, ""},
		{"first-late", []int64{3, 2, 1, 4}, []int64{1, 2, 3, 4}, ""},
		{"duplicate-end", []int64{1, 1}, []int64{1, 1}, CodeInvalidArgument},
		{"early-end", []int64{1, 4, 2}, []int64{1, 2}, CodeInvalidArgument},
		{"missing-before-reply", []int64{1, 3, 0}, []int64{1, 0}, CodeInvalidArgument},
		{"capacity", overflow, []int64{int64(maxQueuedParts + 2)}, CodeResourceExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames, _ := receiveSequence(t, tc.input)
			var got []int64
			for _, f := range frames {
				if f.Stream == nil {
					got = append(got, 0)
				} else {
					got = append(got, f.Stream.Seq)
					if f.Status != StatusError {
						var value int64
						if err := f.DecodeBody(&value); err != nil || value != f.Stream.Seq {
							t.Fatalf("分块内容与序号不符: %d / %d，%v", value, f.Stream.Seq, err)
						}
					}
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("交付序号 %v，期望 %v", got, tc.want)
			}
			last := frames[len(frames)-1]
			if tc.code == "" {
				if last.Status != StatusOK || last.Error != nil {
					t.Fatalf("合法乱序未恢复: %v", last.Error)
				}
			} else if last.Status != StatusError || !IsCode(last.Error, tc.code) || len(last.Body) != 0 {
				t.Fatalf("期望空载荷错误终态 %s，实际 %+v", tc.code, last)
			}
		})
	}
}

// 通过本机 WebSocket 按给定顺序发帧。最后一个序号代表终态，0 代表普通成功回复。
func receiveSequence(t *testing.T, sequence []int64) ([]Frame, *Registry) {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		// 先完成 §5.1 握手：客户端在第一次 Stream 前会自动发 hello。
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		hello, err := Unmarshal(data)
		if err != nil {
			return
		}
		card := testCard()
		card.Name = "fake"
		card.Actor = ServiceRef("fake")
		reply, err := NewReply(hello, ServiceRef("fake"), HelloResponse{Card: card})
		if err != nil {
			return
		}
		if raw, err := Marshal(reply); err == nil {
			_ = ws.WriteMessage(websocket.BinaryMessage, raw)
		}
		_, data, err = ws.ReadMessage()
		if err != nil {
			return
		}
		call, err := Unmarshal(data)
		if err != nil {
			return
		}
		from := ServiceRef("fake")
		send := func(seq int64, end bool) {
			fr, err := NewStreamFrame(call, from, "s1", seq, end, seq, "")
			if err != nil {
				return
			}
			data, err := Marshal(fr)
			if err != nil {
				return
			}
			_ = ws.WriteMessage(websocket.BinaryMessage, data)
		}
		for i, seq := range sequence {
			if seq == 0 {
				if reply, err := NewReply(call, from, "ok"); err == nil {
					if raw, err := Marshal(reply); err == nil {
						_ = ws.WriteMessage(websocket.BinaryMessage, raw)
					}
				}
				return
			}
			send(seq, i == len(sequence)-1)
		}
	}))
	defer ts.Close()
	reg := NewRegistry()
	c, err := Dial(context.Background(), "ws"+strings.TrimPrefix(ts.URL, "http"), WithClientMetrics(reg))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f, err := NewCall("w1", AgentRef("client"), ServiceRef("fake"), "stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := c.Stream(wsCtx(t), f)
	if err != nil {
		t.Fatal(err)
	}
	var frames []Frame
	for frame := range ch {
		frames = append(frames, frame)
	}
	if len(frames) == 0 {
		t.Fatal("没有收到任何分块")
	}
	return frames, reg
}
