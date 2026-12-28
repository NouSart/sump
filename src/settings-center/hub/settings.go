package hub

// 设置保管：各服务注册时声明自己的可设置项（默认值），调用方（前端 / 其他服务）
// 通过设置中心的动作写入覆盖值。生效值 = 覆盖值 ?? 声明默认值。
// 只有覆盖值落盘——默认值随服务的声明变化，不重复保存。

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/NouSart/sump/protocol"
)

// Settings 保管各服务的可设置项与覆盖值。
type Settings struct {
	mu        sync.Mutex
	next      uint64
	delivery  map[string]map[string]*delivery     // 只保存各项当前操作，重注册时整体替换
	declared  map[string][]protocol.Setting       // 服务 → 注册时声明的设置项
	overrides map[string]map[string]string        // 服务 → key → 覆盖值
	reported  map[string]map[string]reportedValue // 服务 → key → 服务侧自报的实际值（运行时态，不落盘）
	path      string                              // 覆盖值文件路径（空 = 不落盘）
	log       *log.Logger
}

type delivery struct {
	registration string // 空表示对端未协商顺序
	revision     uint64
	attempt      uint64 // 同一受理版本在心跳恢复窗口内可重新领取未发送的尝试
	state        string
	seq          int64 // 此注册下最后一次已接受的服务快照序号，跨本键多次提交保留
}

func (op *delivery) decided() bool {
	return op.state == protocol.SettingApplied || op.state == protocol.SettingRejected || op.state == protocol.SettingNotApplied
}

// Push 是一次下发的本地快照。注册标识和序号不写入设置文件。
type Push struct {
	protocol.SettingView
	Unconfirmed bool                    // 已尝试下发，无法确认是否执行
	Report      *protocol.SettingReport // 本次直连回执附带的服务快照
	reports     uint64                  // 计划下发或实际发送前已接收的自报次数
	attempt     uint64
	attempted   bool // 一旦准备发送过，就不能按「离线未发出」补发
}

// 序号用于过滤迟报，不能充当实际值已确认的标志。换实例时只撤下
// 上一实例的确认，独立连接代报没有这一归属，保留原有语义。
type actualSource uint8

const (
	actualUnknown  actualSource = iota
	actualInstance              // 注册连接自报或向当前服务下发成功
	actualExternal              // 独立连接代报
)

// 代报与独立连接沿用已知最高序号。注册连接的自报只与本连接对该项的历史比较。
type reportedValue struct {
	value    string
	source   actualSource
	seq      int64
	owner    <-chan struct{}
	ownerSeq int64
	reports  uint64
}

// settingsFile 是落盘结构。
type settingsFile struct {
	Version   int                          `json:"version"`
	Overrides map[string]map[string]string `json:"overrides"`
}

// NewSettings 创建设置保管：path 为覆盖值文件（不存在视为空；path 为空则不落盘）。
func NewSettings(path string, logger *log.Logger) (*Settings, error) {
	s := &Settings{
		delivery:  map[string]map[string]*delivery{},
		declared:  map[string][]protocol.Setting{},
		overrides: map[string]map[string]string{},
		reported:  map[string]map[string]reportedValue{},
		path:      path,
		log:       logger,
	}
	if path == "" {
		return s, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("读取设置文件失败: %w", err)
	}
	var f settingsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("解析设置文件失败: %w", err)
	}
	for svc, kv := range f.Overrides {
		s.overrides[svc] = kv
	}
	if n := len(s.overrides); n > 0 && logger != nil {
		logger.Printf("已载入设置覆盖: %d 个服务（%s）", n, path)
	}
	return s, nil
}

// Declare 记录某服务声明的设置项（注册时调用）。
// 未再声明的项其覆盖值会被清除——保管内容始终与服务声明一致。
// 返回声明是否发生变化（含清理覆盖；调用方据此决定是否广播 settings 事件）。
func (s *Settings) Declare(service string, items []protocol.Setting) bool {
	changed, _ := s.DeclareAndPlan(service, items)
	return changed
}

// DeclareLocal 在启动时加载设置中心自己的声明，清理落盘失败须向启动方报告。
func (s *Settings) DeclareLocal(service string, items []protocol.Setting) ([]Push, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, plan, err := s.declareAndPlanLocked(service, items)
	return plan, err
}

// DeclareAndPlan 在同一把锁下记录声明并取注册快照，避免混入稍后提交的修改。
func (s *Settings) DeclareAndPlan(service string, items []protocol.Setting) (bool, []Push) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed, plan, err := s.declareAndPlanLocked(service, items)
	if err != nil {
		s.logf("无法更新 %s 的声明: %v", service, err)
	}
	return changed, plan
}

// 声明无效及清理旧覆盖失败必须在修改名册、实际值、版本号之前返回。
var (
	ErrInvalidSettings = errors.New("设置键为空、重复、类型冲突或秘密项携带默认值")
	ErrSaveSettings    = errors.New("无法保存设置，已保留原配置")
)

func (s *Settings) declareAndPlanLocked(service string, items []protocol.Setting) (bool, []Push, error) {
	d, err := s.prepareDeclarationLocked(service, items)
	if err != nil {
		return false, nil, err
	}
	defer d.discard()
	return s.commitDeclarationLocked(d, false)
}

// declaration 只在 Settings.mu 内使用。准备阶段不改变当前服务、覆盖值和下发版本。
type declaration struct {
	registration string
	service      string
	items        []protocol.Setting
	next         map[string]protocol.Setting
	overrides    map[string]map[string]string
	tmp          string
}

func (d *declaration) discard() {
	if d.tmp != "" {
		_ = os.Remove(d.tmp)
	}
}

func (s *Settings) prepareDeclarationLocked(service string, items []protocol.Setting) (*declaration, error) {
	next := make(map[string]protocol.Setting, len(items))
	for _, it := range items {
		if _, dup := next[it.Key]; dup || strings.TrimSpace(it.Key) == "" || it.Secret && (it.ReadOnly || it.Default != "") {
			return nil, ErrInvalidSettings
		}
		next[it.Key] = it
	}
	d := &declaration{service: service, items: items, next: next}
	// 只有普通项允许保留覆盖值。先在副本上清理，持久化成功才替换原状态。
	ov := s.overrides[service]
	kept := maps.Clone(ov)
	for k := range ov {
		if it, ok := next[k]; !ok || it.Secret || it.ReadOnly {
			delete(kept, k)
		}
	}
	if len(kept) == len(ov) {
		return d, nil
	}
	d.overrides = maps.Clone(s.overrides)
	if len(kept) == 0 {
		delete(d.overrides, service)
	} else {
		d.overrides[service] = kept
	}
	tmp, err := s.stageLocked(d.overrides)
	if err != nil {
		s.logf("清理 %s 的覆盖值失败: %v", service, err)
		return nil, ErrSaveSettings
	}
	d.tmp = tmp
	return d, nil
}

func (s *Settings) commitDeclarationLocked(d *declaration, replaced bool) (bool, []Push, error) {
	if d.tmp != "" {
		if err := os.Rename(d.tmp, s.path); err != nil {
			s.logf("替换设置文件失败: %v", err)
			return false, nil, ErrSaveSettings
		}
		d.tmp = ""
	}
	service, items := d.service, d.items
	old := s.declared[service]
	changed := d.overrides != nil || !sameSettings(old, items)
	if d.overrides != nil {
		s.overrides = d.overrides
	}
	// 键名未变但声明类型已变时，旧实际值和旧序号都不能沿用。
	if rep := s.reported[service]; rep != nil {
		for _, previous := range old {
			it, ok := d.next[previous.Key]
			if !ok || it.Secret != previous.Secret || it.ReadOnly != previous.ReadOnly {
				delete(rep, previous.Key)
				continue
			}
			if rv, ok := rep[previous.Key]; ok && replaced {
				rv.owner, rv.ownerSeq = nil, 0
				if rv.source == actualInstance {
					rv.source, rv.value = actualUnknown, ""
					changed = changed || !it.Secret
				}
				rep[previous.Key] = rv
			}
		}
		if len(rep) == 0 {
			delete(s.reported, service)
		}
	}
	s.declared[service] = items
	s.next++
	s.delivery[service] = make(map[string]*delivery, len(items))
	for _, it := range items {
		delivery := &delivery{registration: d.registration, revision: s.next}
		if d.registration != "" && !it.Secret && !it.ReadOnly {
			delivery.state = protocol.SettingPending
		}
		s.delivery[service][it.Key] = delivery
	}
	ss, _ := s.viewLocked(service)
	var out []Push
	for _, v := range ss.Settings {
		// 注册不下发秘密项的空值，也不写入启动时确定的只读项。
		if !v.Secret && !v.ReadOnly {
			out = append(out, s.planLocked(service, v))
		}
	}
	return changed, out, nil
}

// Items 返回某服务的生效值清单（未声明返回 nil）。
func (s *Settings) Items(service string) []protocol.SettingView {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.viewLocked(service)
	if !ok {
		return nil
	}
	return ss.Settings
}

// sameSettings 比较两份设置声明（nil 与空视为相同）。
// Options 是切片，所以逐字段比而不是整体比较（结构体已不再可比较）。
func sameSettings(a, b []protocol.Setting) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Key != y.Key || x.Default != y.Default || x.Secret != y.Secret ||
			x.ReadOnly != y.ReadOnly || x.Set != y.Set ||
			x.Label != y.Label || x.Hint != y.Hint || x.Kind != y.Kind || x.Unit != y.Unit {
			return false
		}
		if len(x.Options) != len(y.Options) {
			return false
		}
		for j := range x.Options {
			if x.Options[j] != y.Options[j] {
				return false
			}
		}
	}
	return true
}

// List 返回设置清单：service 为空 = 全部（只含声明了设置项的服务，按服务名排序）。
func (s *Settings) List(service string) []protocol.ServiceSettings {
	s.mu.Lock()
	defer s.mu.Unlock()

	var names []string
	if service != "" {
		if _, ok := s.declared[service]; !ok {
			return nil
		}
		names = []string{service}
	} else {
		for n, items := range s.declared {
			if len(items) > 0 {
				names = append(names, n)
			}
		}
		sort.Strings(names)
	}

	out := make([]protocol.ServiceSettings, 0, len(names))
	for _, n := range names {
		if ss, ok := s.viewLocked(n); ok {
			out = append(out, ss)
		}
	}
	return out
}

// Set 写入覆盖值（服务与设置项都必须已声明），返回该服务的最新设置。
// 秘密项**不落盘**：值只作为一次性下发参数交给服务（中心这边不留），谁消费谁持有；
// 只读项直接拒绝——它的值来自启动参数，改它要重启。
func (s *Settings) Set(service, key, value string) (protocol.ServiceSettings, error) {
	ss, _, err := s.Change(service, key, &value)
	return ss, err
}

// Reset 清除覆盖值，回落到声明的默认值。
func (s *Settings) Reset(service, key string) (protocol.ServiceSettings, error) {
	ss, _, err := s.Change(service, key, nil)
	return ss, err
}

// Change 返回受理视图及唯一对应的下发快照。nil 表示重置，空串仍为显式设置。
func (s *Settings) Change(service, key string, value *string) (protocol.ServiceSettings, Push, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, err := s.findLocked(service, key)
	if err != nil {
		return protocol.ServiceSettings{}, Push{}, err
	}
	if it.ReadOnly {
		return protocol.ServiceSettings{}, Push{}, fmt.Errorf("%s.%s 是只读项（启动参数带起来的，改它需要重启）", service, key)
	}
	if !it.Secret && value != nil {
		ov := s.overrides[service]
		old, existed := ov[key]
		if ov == nil {
			s.overrides[service] = map[string]string{}
		}
		s.overrides[service][key] = *value
		if err := s.saveLocked(); err != nil {
			switch {
			case ov == nil:
				delete(s.overrides, service)
			case existed:
				ov[key] = old
			default:
				delete(ov, key)
			}
			s.logf("写入设置失败: %v", err)
			return protocol.ServiceSettings{}, Push{}, ErrSaveSettings
		}
	} else if !it.Secret {
		ov := s.overrides[service]
		if old, existed := ov[key]; existed {
			delete(ov, key)
			if len(ov) == 0 {
				delete(s.overrides, service)
			}
			if err := s.saveLocked(); err != nil {
				ov[key] = old
				s.overrides[service] = ov
				s.logf("重置设置失败: %v", err)
				return protocol.ServiceSettings{}, Push{}, ErrSaveSettings
			}
		}
	}
	s.next++
	op := s.delivery[service][key]
	op.revision, op.attempt, op.state = s.next, 0, protocol.SettingPending
	ss, _ := s.viewLocked(service)
	for _, v := range ss.Settings {
		if v.Key == key {
			if v.Secret && value != nil {
				v.Value = *value // 只放在一次性下发副本中，不能写回受理视图。
			}
			return ss, s.planLocked(service, v), nil
		}
	}
	return protocol.ServiceSettings{}, Push{}, fmt.Errorf("缺少设置视图: %s.%s", service, key)
}

// 建立下发连接之前，服务也可能主动拉取。记录此时的自报次数，
// 以便拨号失败时区分旧值与更新的实际值。
func (s *Settings) planLocked(service string, v protocol.SettingView) Push {
	return Push{SettingView: v, reports: s.reported[service][v.Key].reports, attempt: s.delivery[service][v.Key].attempt}
}

// BeginPush 在握手后、发送前检查版本，并记下本次尝试开始时的自报次数。
func (s *Settings) BeginPush(service string, p *Push) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.currentLocked(service, *p) {
		return false
	}
	p.reports = s.reported[service][p.Key].reports
	p.attempted = true
	return true
}

// RecoveryPlan 只补仍是当前版本的普通项，沿用原动作名。按声明顺序取值，
// 只更换本地尝试编号，服务可能已从拉取拿到这次操作，必须沿用原受理版本。
func (s *Settings) RecoveryPlan(service string, missed map[string]MissedSetting) map[string][]Push {
	if len(missed) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	plans := make(map[string][]Push)
	ss, _ := s.viewLocked(service)
	for _, v := range ss.Settings {
		m, ok := missed[v.Key]
		op := s.delivery[service][v.Key]
		if !ok || v.Secret || v.ReadOnly || m.revision == 0 || op.revision != m.revision || op.attempt != m.attempt {
			continue
		}
		if op.decided() {
			continue
		}
		op.attempt++
		op.state, v.State = protocol.SettingPending, protocol.SettingPending
		plans[m.cause] = append(plans[m.cause], s.planLocked(service, v))
	}
	return plans
}

// Current 在批量结果汇总时筛掉等待其他键期间已过期的结果。
func (s *Settings) Current(service string, p Push) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentLocked(service, p)
}

func (s *Settings) currentLocked(service string, p Push) bool {
	op := s.delivery[service][p.Key]
	return op != nil && p.Revision != 0 && op.revision == p.Revision && op.registration == p.Registration && op.attempt == p.attempt
}

// markSecretSetLocked 只更新有无值的标记。
func (s *Settings) markSecretSetLocked(service, key string, set bool) {
	items := s.declared[service]
	for i := range items {
		if items[i].Key == key && items[i].Secret {
			items[i].Set = set
			return
		}
	}
}

// Outcome 只描述本次调用的结果，实际值还可能被更新的自报修正。
func (p Push) Outcome(delivered bool) string {
	switch {
	case delivered:
		return protocol.SettingApplied
	case p.Unconfirmed || (p.Registration != "" && !p.Secret && !p.attempted):
		// 反向连接没有建立时，普通项仍可能经注册后的主动拉取生效。
		return protocol.SettingUnconfirmed
	case p.attempted:
		return protocol.SettingRejected
	default:
		return protocol.SettingUndelivered
	}
}

// Matches 核实回执的业务归属，连接层的请求编号不能代替设置版本。
func (p Push) Matches(service, state string, r *protocol.SettingReport) bool {
	return r != nil && p.Registration != "" && r.Service == service && r.Key == p.Key &&
		r.Registration == p.Registration && r.Revision == p.Revision && r.State == state &&
		r.Seq > 0 && r.HasSnapshot(p.Secret)
}

// FinishPush 仅采纳当前下发的结果。回执中携带的实际值与该次操作的成败分开判断。
func (s *Settings) FinishPush(service string, p Push, delivered bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.currentLocked(service, p) {
		return false
	}
	op := s.delivery[service][p.Key]
	// 同一操作的核对结果可能比直连回执先到。迟到的超时不能推翻已确认的结果。
	if op.decided() {
		return false
	}
	state := p.Outcome(delivered)
	rv := s.reported[service][p.Key]
	if r := p.Report; r != nil {
		if !p.Matches(service, state, r) {
			return false
		}
		// 独立代报与本次注册使用不同的序号。保留在途代报，仍记下回执的水位。
		if rv.source == actualExternal && rv.reports != p.reports {
			op.state, op.seq = state, max(op.seq, r.Seq)
		} else {
			s.observeLocked(op, *r)
		}
		return true
	}
	op.state = state
	// 下发期间收到的自报优先，丢失回执也不能撤下这条自报。
	if rv.reports != p.reports {
		return true
	}
	if !delivered {
		if state == protocol.SettingUnconfirmed && !p.Secret && rv.source != actualUnknown {
			// 撤下旧确认，保留自报序号以拦截迟到的报告。
			rv.source, rv.value = actualUnknown, ""
			s.reported[service][p.Key] = rv
		}
		return true
	}
	if p.Secret {
		s.markSecretSetLocked(service, p.Key, p.Value != "")
		return true
	}
	s.recordActualLocked(service, p.Key, p.Value)
	return true
}

// FinishLocal 从本进程读回实际值。新目标被拒绝时，运行中的值可能是上一次
// 已执行、但因版本更新而没能写回面板的值，不能从新目标或旧面板推断。
func (s *Settings) FinishLocal(service string, p Push, applied bool, actual string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !p.attempted || p.Registration != "" || p.ReadOnly || p.Secret || !s.currentLocked(service, p) {
		return false
	}
	op := s.delivery[service][p.Key]
	if op.decided() {
		return false
	}
	op.state = p.Outcome(applied)
	s.recordActualLocked(service, p.Key, actual)
	return true
}

func (s *Settings) recordActualLocked(service, key, value string) {
	rep := s.reported[service]
	if rep == nil {
		rep = map[string]reportedValue{}
		s.reported[service] = rep
	}
	rv := rep[key]
	rv.value, rv.source = value, actualInstance
	rep[key] = rv
}

// Report 记下一次「服务自报的实际值」（服务侧自己变了）：只更新服务侧那一列，
// **不动**中心手里的覆盖值（谁的值是谁的）。秘密项只认「有没有值」，值永不上线。
// seq 是服务内单调序号：比已记下的小 = 乱序旧报，丢弃。
func (s *Settings) Report(service, key, value string, set bool, seq int64) (protocol.ServiceSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, _, err := s.reportLocked(service, key, value, set, seq, nil)
	return ss, err
}

// ErrRetiredReporter 表示上报来自已关闭、已被接替或暂时离线的注册连接。
var ErrRetiredReporter = errors.New("上报连接已失效，请通过当前连接上报")

// ReportFrom 区分注册连接的自报和原有代报。先取设置锁，再短暂核对名册；
// 这样等待设置锁时若发生接替，旧报告不能在新实例之后写入。名册锁不跨网络或磁盘操作。
// 返回的布尔值表示是否采纳了本条报告，调用方只广播已采纳的更新。
func (s *Settings) ReportFrom(h *Hub, from string, source Conn, p protocol.SettingReport) (protocol.ServiceSettings, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	owner, err := h.reportOwner(from, p.Service, source)
	if err != nil {
		return protocol.ServiceSettings{}, false, err
	}
	op := s.delivery[p.Service][p.Key]
	if p.Registration != "" || p.Revision != 0 || p.State != "" {
		if owner == nil || op == nil || op.registration == "" || p.Registration != op.registration || p.Seq <= 0 {
			return protocol.ServiceSettings{}, false, ErrRetiredReporter
		}
		it, _ := s.findLocked(p.Service, p.Key)
		if (p.Revision == 0) != (p.State == "") || it.ReadOnly && p.State != "" ||
			!p.HasSnapshot(it.Secret) {
			return protocol.ServiceSettings{}, false, ErrInvalidSettings
		}
		if p.Revision != 0 && p.Revision != op.revision {
			ss, _ := s.viewLocked(p.Service)
			return ss, false, nil
		}
		if p.State != "" && p.State != protocol.SettingApplied && p.State != protocol.SettingRejected && p.State != protocol.SettingNotApplied {
			return protocol.ServiceSettings{}, false, ErrInvalidSettings
		}
		if p.State != "" && op.state != protocol.SettingUnconfirmed && op.state != p.State {
			return protocol.ServiceSettings{}, false, ErrInvalidSettings
		}
		accepted := s.observeLocked(op, p)
		ss, _ := s.viewLocked(p.Service)
		return ss, accepted, nil
	}
	if owner != nil && op != nil && op.registration != "" {
		return protocol.ServiceSettings{}, false, ErrRetiredReporter
	}
	// 未协商的报告可以省略空串和 false。
	var value string
	if p.Value != nil {
		value = *p.Value
	}
	return s.reportLocked(p.Service, p.Key, value, p.Set != nil && *p.Set, p.Seq, owner)
}

// observeLocked 仅接收已核实归属的服务快照。回执、核对及普通自报可以乱序到达。
// 有实际值不表示操作成功，只有与当前操作匹配的明确决定才可结束“待核实”。
func (s *Settings) observeLocked(op *delivery, p protocol.SettingReport) bool {
	// 新的自报可能比核对结果先到。只补上这次操作的结论，不回滚实际值。
	decided := p.State != "" && p.State != op.state
	if decided {
		op.state = p.State
	}
	if p.Seq <= op.seq {
		return decided
	}
	op.seq = p.Seq
	rep := s.reported[p.Service]
	if rep == nil {
		rep = make(map[string]reportedValue)
		s.reported[p.Service] = rep
	}
	rv := rep[p.Key]
	rv.source = actualInstance
	if p.Set != nil { // 调用方已经按声明校验两个字段有且只有一个。
		s.markSecretSetLocked(p.Service, p.Key, *p.Set)
		rv.value = ""
	} else {
		rv.value = *p.Value
	}
	// 只有普通自报沿用代报可见的水位。注册对齐和直连回执不能消耗代报序号。
	if p.State == "" {
		rv.seq = max(rv.seq, p.Seq)
	}
	rv.reports++
	rep[p.Key] = rv
	return true
}

func (s *Settings) reportLocked(service, key, value string, set bool, seq int64, owner <-chan struct{}) (protocol.ServiceSettings, bool, error) {
	it, err := s.findLocked(service, key)
	if err != nil {
		return protocol.ServiceSettings{}, false, err
	}
	rep := s.reported[service]
	if rep == nil {
		rep = map[string]reportedValue{}
		s.reported[service] = rep
	}
	rv := rep[key]
	watermark := rv.seq
	if owner != nil {
		if rv.owner != owner {
			rv.owner, rv.ownerSeq = owner, 0
		}
		watermark = rv.ownerSeq
	}
	if seq != 0 && seq < watermark {
		ss, _ := s.viewLocked(service)
		return ss, false, nil
	}
	if it.Secret {
		s.markSecretSetLocked(service, key, set)
		value = ""
	}
	rv.reports++
	rv.value = value
	rv.source = actualExternal
	rv.seq = max(rv.seq, seq)
	if owner != nil {
		rv.source = actualInstance
		rv.ownerSeq = max(rv.ownerSeq, seq)
	}
	rep[key] = rv
	ss, _ := s.viewLocked(service)
	return ss, true, nil
}

// findLocked 校验服务已注册且该项已被声明，并返回该声明。
func (s *Settings) findLocked(service, key string) (protocol.Setting, error) {
	items, ok := s.declared[service]
	if !ok {
		return protocol.Setting{}, fmt.Errorf("未注册的服务: %s", service)
	}
	for _, it := range items {
		if it.Key == key {
			return it, nil
		}
	}
	return protocol.Setting{}, fmt.Errorf("服务 %s 未声明设置项: %s", service, key)
}

// viewLocked 组装某服务的设置视图（保留声明顺序）。
// 秘密项只回「有没有值」（值永不上线）；只读项回启动值并标注不可改。
func (s *Settings) viewLocked(service string) (protocol.ServiceSettings, bool) {
	items := s.declared[service]
	if len(items) == 0 {
		return protocol.ServiceSettings{}, false
	}
	ov := s.overrides[service]
	rep := s.reported[service]
	views := make([]protocol.SettingView, 0, len(items))
	for _, it := range items {
		// 人话元数据跟着声明走（服务说它叫什么、怎么解释、用什么控件）。
		human := protocol.SettingView{Label: it.Label, Hint: it.Hint, Kind: it.Kind, Options: it.Options, Unit: it.Unit}
		if op := s.delivery[service][it.Key]; op != nil && !it.ReadOnly {
			human.Registration, human.Revision, human.State = op.registration, op.revision, op.state
		}
		switch {
		case it.Secret:
			v := human
			v.Key, v.Secret, v.Set = it.Key, true, it.Set
			views = append(views, v)
		case it.ReadOnly:
			rv := rep[it.Key]
			v := human
			v.Key, v.Value, v.Default, v.ReadOnly = it.Key, it.Default, it.Default, true
			v.Actual, v.Reported = rv.value, rv.source != actualUnknown
			views = append(views, v)
		default:
			v := human
			value := it.Default
			overridden := false
			if got, ok := ov[it.Key]; ok {
				value = got
				overridden = true
			}
			rv := rep[it.Key]
			v.Key, v.Value, v.Default, v.Overridden = it.Key, value, it.Default, overridden
			v.Actual, v.Reported = rv.value, rv.source != actualUnknown
			views = append(views, v)
		}
	}
	return protocol.ServiceSettings{Service: service, Settings: views}, true
}

// saveLocked 原子落盘：先写临时文件再改名，避免半个文件。
func (s *Settings) saveLocked() error {
	tmp, err := s.stageLocked(s.overrides)
	if err != nil || tmp == "" {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (s *Settings) stageLocked(overrides map[string]map[string]string) (string, error) {
	if s.path == "" {
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return "", err
	}
	raw, err := json.MarshalIndent(settingsFile{Version: 1, Overrides: overrides}, "", "  ")
	if err != nil {
		return "", err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func (s *Settings) logf(format string, args ...any) {
	if s.log != nil {
		s.log.Printf(format, args...)
	}
}
