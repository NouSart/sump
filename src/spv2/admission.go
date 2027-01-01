package spv2

const defaultMaxInflight = 64

// 服务端普通预算不切减。每类保留至多两个位置，专用位置用尽可借用普通预算，
// 同时为普通调用留出相同的下限。只分配位置，不排队或跨请求持锁。
type callReserve struct {
	hello, control, report chan struct{}
	borrow                 chan struct{}
}

func newCallReserve(limit int) callReserve {
	n := min(2, limit)
	return callReserve{
		hello:   make(chan struct{}, n),
		control: make(chan struct{}, n),
		report:  make(chan struct{}, n),
		borrow:  make(chan struct{}, limit-n),
	}
}

func (s *Server) reservedSlots(method string) chan struct{} {
	var slots chan struct{}
	switch method {
	case "hello":
		return s.reserve.hello
	case "owner_control", "call_control", "work_cancel":
		slots = s.reserve.control
	case "report_result":
		slots = s.reserve.report
	default:
		return nil
	}
	// 服务自定义的同名工具或未声明的方法不能占用控制预算。
	m, ok := s.card.Method(method)
	if !ok || m.Shape != ShapeCall || m.Tool || m.LongRunning || m.Streaming {
		return nil
	}
	return slots
}

func trySlot(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// acquireCall 仅在入站校验、分派目标和 handler 均已确定后调用。
// 服务端的保留名额不能抬高单连接的在途上限（SPv2.1 第 3.5 节）。
func (s *Server) acquireCall(c *conn, method string) (slot chan struct{}, borrowed bool) {
	if c.inflight.Add(1) > int64(max(defaultMaxInflight, cap(s.sem))) {
		c.inflight.Add(-1)
		return nil, false
	}
	if special := s.reservedSlots(method); special != nil {
		if trySlot(special) {
			return special, false
		}
		if trySlot(s.reserve.borrow) {
			if trySlot(s.sem) {
				return s.sem, true
			}
			<-s.reserve.borrow
		}
	} else if trySlot(s.sem) {
		return s.sem, false
	}
	c.inflight.Add(-1)
	return nil, false
}
