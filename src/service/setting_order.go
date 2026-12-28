package service

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/NouSart/sump/protocol"
)

// 每个已声明的键只有一条执行通道和一个最近决定。网络读写不占用它。
// 只有同一键的回调需要互斥。已开始的回调可以完成，排队中的旧请求让位给新版本。
type settingLane struct {
	gate chan struct{}
	last settingDecision // 由 gate 保护

	// 由 Service.mu 保护。在等待 gate 之前就能登记新版本。
	registration string
	seen         uint64
}

type settingDecision struct {
	registration string
	revision     uint64
	digest       [sha256.Size]byte // 同版本不同参数必须拒绝，不能把秘密值留在回执缓存
	state        string
	reason       error
}

func (l *settingLane) acquire(ctx context.Context, disconnected <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return false
	case <-disconnected:
		return false
	case l.gate <- struct{}{}:
	}
	select {
	case <-ctx.Done():
	case <-disconnected:
	default:
		return true
	}
	l.release()
	return false
}

func (l *settingLane) release() { <-l.gate }

var (
	errSettingScope    = errors.New("设置注册已失效或下发版本不匹配")
	errSettingStale    = errors.New("已有更新的设置版本")
	errSettingConflict = errors.New("同一设置版本的参数发生变化")
	errNoDecision      = errors.New("设置执行结果尚未确认")
)

// 只有注册连接已就绪且仍存活，才能接受对应中心的下发。
// 注册回执和 configure 走不同连接，重连时也要等本地装好回执。
func (s *Service) settingScope(ctx context.Context) (string, <-chan struct{}, error) {
	for {
		s.mu.Lock()
		wait, c, id, closed := s.registering, s.centerNative, s.settingRegistration, s.closed
		s.mu.Unlock()
		if closed {
			return "", nil, errSettingScope
		}
		if wait != nil {
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return "", nil, ctx.Err()
			}
		}
		if c == nil {
			return "", nil, errSettingScope
		}
		select {
		case <-c.Done():
			return "", nil, errSettingScope
		default:
			return id, c.Done(), nil
		}
	}
}

// trackSetting 在完成身份和参数校验后调用。排队前登记，进入回调前再核对一次。
// 新请求等锁时即使超时，旧请求也不能在它之后重新生效。
func (s *Service) trackSetting(lane *settingLane, registration string, revision uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || registration == "" || registration != s.settingRegistration || revision == 0 || revision > 1<<53-1 {
		return errSettingScope
	}
	if lane.registration == registration && revision < lane.seen {
		return errSettingStale
	}
	lane.registration, lane.seen = registration, revision
	return nil
}

// applyOrdered 在同键锁内执行。拉取和下发使用同一判断，包括重置、重复、业务拒绝。
// 返回是否进入回调、当时的实际值和决定。版本只在一次注册内比较。
func (s *Service) applyOrdered(entry settingEntry, p protocol.ConfigurePayload) (bool, *protocol.ReportSettingPayload, error) {
	raw, err := protocol.EncodePayload(p)
	if err != nil {
		return false, nil, err
	}
	digest := sha256.Sum256(raw)
	if err := s.trackSetting(entry.lane, p.Registration, p.Revision); err != nil {
		return false, nil, err
	}
	last := &entry.lane.last
	if last.registration == p.Registration {
		if p.Revision < last.revision {
			return false, nil, errSettingStale
		}
		if p.Revision == last.revision {
			if last.state == protocol.SettingNotApplied {
				return false, nil, errSettingStale
			}
			if last.digest != digest {
				return false, nil, errSettingConflict
			}
			if last.state == "" {
				return false, nil, errNoDecision
			}
			if last.state == protocol.SettingRejected {
				err = last.reason
			}
			return false, s.settingReport(entry, *last), err
		}
	}
	// 在业务校验前记下已见版本。即便拒绝或回调异常，也不能让旧值随后生效。
	*last = settingDecision{registration: p.Registration, revision: p.Revision, digest: digest}
	err = s.applyEntry(entry, p.Value, 0)
	if errors.Is(err, errNoDecision) {
		return true, nil, errNoDecision
	}
	if err == nil {
		last.state = protocol.SettingApplied
	} else {
		if entry.kind == settingSecret {
			err = publicSecretError(err)
		} else {
			err = errors.New(err.Error())
		}
		last.state, last.reason = protocol.SettingRejected, err
	}
	return true, s.settingReport(entry, *last), err
}

func (s *Service) settingReport(entry settingEntry, last settingDecision) *protocol.ReportSettingPayload {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	p := s.snapshotReportLocked(entry)
	p.Registration, p.Revision, p.State = last.registration, last.revision, last.state
	return &p
}

// 同一套本地序号涵盖直连回执、主动自报和核对，取值与分配序号不可分开。
func (s *Service) snapshotReportLocked(entry settingEntry) protocol.ReportSettingPayload {
	s.announceSeq++
	p := protocol.ReportSettingPayload{Service: s.cfg.Name, Key: entry.key, Seq: s.announceSeq}
	if entry.kind == settingSecret {
		p.Set = s.secrets[entry.key] != ""
	} else {
		p.Value = s.settingValues[entry.key]
	}
	return p
}
