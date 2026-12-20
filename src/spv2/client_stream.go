package spv2

import "context"

// 读循环不能等某一条流的消费者。每条流另留一个位置交付终态。
const (
	maxQueuedParts = 256
	maxStreamBytes = 1 << 20
)

type incomingStream struct {
	replyRoute
	parts chan Frame
	last  map[string]int64
	bytes int
	stop  func() bool
}

// Stream 发送一次调用。结束、断连、取消或本地缓冲已满时关闭通道。
func (c *Client) Stream(ctx context.Context, f Frame) (<-chan Frame, error) {
	if f.Type != TypeCall {
		return nil, ErrCode(CodeInvalidArgument, "Stream 只接受 call", false, nil)
	}
	if err := c.prepare(ctx, &f); err != nil {
		return nil, err
	}
	c.pendingMu.Lock()
	select {
	case <-c.closed:
		c.pendingMu.Unlock()
		return nil, ErrConnClosed
	default:
	}
	if c.pending[f.ID] != nil || c.streams[f.ID] != nil {
		c.pendingMu.Unlock()
		return nil, ErrCode(CodeConflict, "该请求编号仍在等待回复", false, nil)
	}
	s := &incomingStream{replyRoute: c.routeFor(f), parts: make(chan Frame, maxQueuedParts+1), last: make(map[string]int64)}
	c.streams[f.ID] = s
	id := f.ID
	s.stop = context.AfterFunc(ctx, func() { c.detachStream(id, s) })
	c.pendingMu.Unlock()
	if err := c.writeFrame(ctx, f); err != nil {
		c.detachStream(id, s)
		return nil, err
	}
	return s.parts, nil
}

func (c *Client) detachStream(id string, s *incomingStream) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if c.streams[id] == s {
		c.closeStreamLocked(id)
		// 消费方已主动放弃这条流。先关闭再清空缓冲，读循环不会再投递。
		for range s.parts {
		}
	}
}

func (c *Client) closeStreamLocked(id string) {
	s := c.streams[id]
	delete(c.streams, id)
	s.stop()
	close(s.parts)
}

// CancelStream 用工作和流编号定位目标。只关闭发起取消时已匹配的本地通道。
func (c *Client) CancelStream(ctx context.Context, from, to Ref, work, streamID string) (int, error) {
	if streamID == "" {
		return 0, ErrCode(CodeInvalidArgument, "取消流需要流编号", false, nil)
	}
	c.pendingMu.Lock()
	var target *incomingStream
	var id string
	for key, s := range c.streams {
		if _, ok := s.last[streamID]; s.work == work && ok {
			if target != nil {
				c.pendingMu.Unlock()
				return 0, ErrCode(CodeConflict, "该工作有多条同名流，无法确定取消目标", false, nil)
			}
			id, target = key, s
		}
	}
	c.pendingMu.Unlock()
	f, err := NewCall(work, from, to, "cancel", map[string]any{"stream": streamID})
	if err != nil {
		return 0, err
	}
	var out struct {
		Cancelled int `msgpack:"cancelled"`
	}
	if err := c.CallDecode(ctx, f, &out); err != nil {
		return 0, err
	}
	if target != nil {
		c.detachStream(id, target)
	}
	return out.Cancelled, nil
}

func (c *Client) receiveStreamLocked(s *incomingStream, f Frame) {
	if f.Type == TypeReply {
		s.parts <- f
		c.closeStreamLocked(f.ReplyTo)
		return
	}
	if f.Stream == nil {
		return
	}
	part := f.Stream
	last := s.last[part.ID]
	if c.metrics != nil && part.Seq != last+1 {
		kind := "missing"
		if part.Seq <= last {
			kind = "duplicate"
		}
		c.metrics.Counter("sump_stream_gap_total", "Stream sequence gaps", map[string]string{"outcome": kind}, 1)
	}
	s.last[part.ID] = max(last, part.Seq)
	s.bytes += len(f.Body)
	if s.bytes > maxStreamBytes || len(s.last) > maxQueuedParts || (!part.End && len(s.parts) >= maxQueuedParts) {
		f.Body = nil
		f.Stream = &Stream{ID: part.ID, Seq: part.Seq, End: true}
		f.Status = StatusError
		f.Error = ErrCode(CodeResourceExhausted, "本地接收流超出容量，已停止接收", false, nil)
	}
	s.parts <- f
	if f.Stream.End {
		c.closeStreamLocked(f.ReplyTo)
	}
}
