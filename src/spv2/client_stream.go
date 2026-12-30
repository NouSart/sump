package spv2

import "context"

// 读循环不能等某一条流的消费者。每条流另留一个位置交付终态。
const (
	maxQueuedParts = 256
	maxStreamBytes = 1 << 20
)

type incomingStream struct {
	replyRoute
	parts      chan Frame
	last       map[string]int64  // 各流已连续交付的最大序号
	waiting    map[partKey]Frame // 只为尚未补齐的间隙分配，和 parts 共用容量
	bytes      int
	stop       func() bool
	cancelling int // 正在等待对端确认的本地取消请求数
}

type partKey struct {
	id  string
	seq int64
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
	if err := c.checkRequestLocked(f); err != nil {
		c.pendingMu.Unlock()
		return nil, err
	}
	s := &incomingStream{replyRoute: c.routeFor(f), parts: make(chan Frame, maxQueuedParts+1), last: make(map[string]int64)}
	c.streams[f.ID] = s
	id := f.ID
	c.pendingMu.Unlock()
	err := c.writeFrame(ctx, f)
	c.pendingMu.Lock()
	if c.streams[id] == s {
		if err != nil {
			c.discardStreamLocked(id, s)
		} else {
			s.stop = context.AfterFunc(ctx, func() { c.detachStream(id, s) })
		}
	}
	c.pendingMu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.parts, nil
}

func (c *Client) detachStream(id string, s *incomingStream) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if c.streams[id] == s {
		c.abandonLocked(id, s.replyRoute)
		c.discardStreamLocked(id, s)
	}
}

func (c *Client) discardStreamLocked(id string, s *incomingStream) {
	c.closeStreamLocked(id)
	// 消费方已主动放弃这条流。先关闭再清空缓冲，读循环不会再投递。
	for range s.parts {
	}
}

func (c *Client) closeStreamLocked(id string) {
	s := c.streams[id]
	delete(c.streams, id)
	if s.stop != nil {
		s.stop()
	}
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
	if target != nil {
		target.cancelling++
		defer func() {
			c.pendingMu.Lock()
			target.cancelling--
			c.pendingMu.Unlock()
		}()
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
	if target != nil && out.Cancelled == 1 {
		c.detachStream(id, target)
	}
	return out.Cancelled, nil
}

func (c *Client) receiveStreamLocked(s *incomingStream, f Frame) {
	if f.Type == TypeReply {
		// 对端可能在 cancel 回执之前先结束原调用。主动放弃的流不再投递，
		// 其他来源的取消仍作为普通错误交给调用方。
		if s.cancelling > 0 && f.Error != nil && f.Error.Code == CodeCancelled {
			c.discardStreamLocked(f.ReplyTo, s)
			return
		}
		if len(s.waiting) != 0 && f.Status == StatusOK {
			c.failStreamLocked(s, f, CodeInvalidArgument, "流式回复结束时仍有缺块")
			return
		}
		s.parts <- f
		c.closeStreamLocked(f.ReplyTo)
		return
	}
	if f.Stream == nil {
		return
	}
	part := f.Stream
	last, seen := s.last[part.ID]
	key := partKey{part.ID, part.Seq}
	_, pending := s.waiting[key]
	duplicate := pending || part.Seq <= last
	if c.metrics != nil && (duplicate || part.Seq != last+1) {
		kind := "missing"
		if duplicate {
			kind = "duplicate"
		}
		c.metrics.Counter("sump_stream_gap_total", "Stream sequence gaps", map[string]string{"outcome": kind}, 1)
	}
	s.bytes += len(f.Body)
	if s.bytes > maxStreamBytes || (!seen && len(s.last) >= maxQueuedParts) {
		c.failStreamLocked(s, f, CodeResourceExhausted, "本地接收流超出容量，已停止接收")
		return
	}
	// 终态结束整个调用。此时不能再等补块，也不能把不完整的结果当成成功。
	if part.End {
		if f.Status == StatusOK && (part.Seq != last+1 || len(s.waiting) != 0) {
			c.failStreamLocked(s, f, CodeInvalidArgument, "流式回复结束时序号不连续")
			return
		}
		s.parts <- f
		c.closeStreamLocked(f.ReplyTo)
		return
	}
	if duplicate {
		return
	}
	if len(s.parts)+len(s.waiting) >= maxQueuedParts {
		c.failStreamLocked(s, f, CodeResourceExhausted, "本地接收流超出容量，已停止接收")
		return
	}
	if part.Seq != last+1 {
		if s.waiting == nil {
			s.waiting = make(map[partKey]Frame)
		}
		s.last[part.ID] = last // 首块迟到时也要能按流编号取消
		s.waiting[key] = f
		return
	}
	// 读循环是唯一生产者。前面的总量检查为本块和所有待交付块留足空间。
	s.parts <- f
	for {
		last++
		next := partKey{part.ID, last + 1}
		frame, ok := s.waiting[next]
		if !ok {
			break
		}
		delete(s.waiting, next)
		s.parts <- frame
	}
	s.last[part.ID] = last
}

func (c *Client) failStreamLocked(s *incomingStream, f Frame, code, msg string) {
	// 本地容量失败会生成一个终态，远端原请求仍可能继续发送。
	if !terminalReply(f) {
		c.abandonLocked(f.ReplyTo, s.replyRoute)
	}
	f.Body = nil
	if part := f.Stream; part != nil {
		f.Stream = &Stream{ID: part.ID, Seq: part.Seq, End: true}
	}
	f.Status = StatusError
	f.Error = ErrCode(code, msg, false, nil)
	s.parts <- f
	c.closeStreamLocked(f.ReplyTo)
}
