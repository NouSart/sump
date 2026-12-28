package service

import (
	"context"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// checkSetting 在注册连接的读循环里只排队。从未声明的键不会分配任务，
// 也不能等待回调、网络回复或该连接的下一帧。
func (e *centerEvents) checkSetting(r protocol.SettingResult) {
	if r.Registration == "" || r.Revision == 0 || r.Revision > 1<<53-1 {
		return
	}
	s := e.s
	s.mu.Lock()
	c, ctx := s.centerNative, s.lifeCtx
	current := e.seq == s.centerSeq && c != nil && ctx != nil && !s.closed && r.Registration == s.settingRegistration
	s.mu.Unlock()
	if !current {
		return
	}
	entry, err := s.writableSetting(r.Key)
	if err != nil || s.trackSetting(entry.lane, r.Registration, r.Revision) != nil {
		return
	}
	e.mu.Lock()
	if e.checks == nil {
		e.checks = make(map[string]uint64)
	}
	prev := e.checks[r.Key]
	e.checks[r.Key] = max(prev, r.Revision)
	e.mu.Unlock()
	if prev == 0 {
		s.goBackground(func() { e.checkLoop(ctx, c, entry, r.Registration) })
	}
}

func (e *centerEvents) checkLoop(ctx context.Context, c *spv2.Client, entry settingEntry, registration string) {
	for {
		// 合并短时间的连续通知，避免丢包时密集反查；回调没结束就等同键锁。
		if !waitSettingCheck(ctx, c, 250*time.Millisecond) {
			return
		}
		if !entry.lane.acquire(ctx, c.Done()) {
			return
		}
		e.mu.Lock()
		revision := e.checks[entry.key]
		e.mu.Unlock()
		report := e.s.checkDecision(entry, registration, revision)
		entry.lane.release()

		if report != nil {
			// 只允许重报同一份只读快照，序号不变。即使回复丢失也不会再次调用业务。
			if err := sendSettingReport(ctx, c, *report); err != nil && waitSettingCheck(ctx, c, time.Second) {
				if err = sendSettingReport(ctx, c, *report); err != nil && ctx.Err() == nil {
					e.s.logger.Printf("核对设置未获确认: %s", entry.key)
				}
			}
		}
		e.mu.Lock()
		if revision == e.checks[entry.key] {
			delete(e.checks, entry.key)
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
	}
}

func waitSettingCheck(ctx context.Context, c *spv2.Client, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
	case <-c.Done():
	}
	return false
}

// checkDecision 在同键锁内区分三种情况。已执行则复用决定；未见过则先封住该版本，
// 再报告未执行；执行异常没有结论时保持未知。不比较值来猜测结果。
func (s *Service) checkDecision(entry settingEntry, registration string, revision uint64) *protocol.ReportSettingPayload {
	if s.trackSetting(entry.lane, registration, revision) != nil {
		return nil
	}
	last := &entry.lane.last
	if last.registration != registration || last.revision < revision {
		*last = settingDecision{registration: registration, revision: revision, state: protocol.SettingNotApplied}
	}
	if last.revision != revision || last.state == "" {
		return nil
	}
	return s.settingReport(entry, *last)
}

func sendSettingReport(ctx context.Context, c *spv2.Client, p protocol.ReportSettingPayload) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(p.Service), spv2.ServiceRef(settingsCenterName), "report_setting", p)
	if err == nil {
		_, err = c.Call(ctx, f)
	}
	return err
}
