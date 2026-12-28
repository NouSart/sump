// Package hub 是设置中心的核心：服务注册表、全局清单与广播。
package hub

import (
	"errors"
	"log"
	"math"
	"reflect"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/NouSart/sump/protocol"
)

// Conn 是 hub 对一条已连接服务的抽象：只接受 SPv2 原生事件。
type Conn interface {
	SendEvent(typ string, payload any) error
	Close() error
	// 同一底层连接的所有调用返回同一个关闭信号。此方法不做 I/O。
	ConnectionDone() <-chan struct{}
}

// 心跳与注册是同一连接上的不同调用，不能比较调用指针或只比较服务名。
func sameConnection(a, b Conn) bool {
	return a != nil && b != nil && a.ConnectionDone() != nil && a.ConnectionDone() == b.ConnectionDone()
}

func connected(c Conn) bool {
	if c == nil || c.ConnectionDone() == nil {
		return false
	}
	select {
	case <-c.ConnectionDone():
		return false
	default:
		return true
	}
}

// 名册是全量快照，可以合并。设置事件是增量，按投递次序保留并限制每条连接的积压。
const maxPendingEvents = 64

type outboundEvent struct {
	typ  string
	body any
}

// 每个订阅只有一个发送协程。队列和名册快照均由 Hub.mu 保护。
type subscriber struct {
	conn        Conn
	revision    int64
	pending     *protocol.RosterPayload
	events      []outboundEvent
	writing     bool
	registering bool
	generation  uint64 // 同一连接多次注册时，只认最后一次回执
}

// 仅心跳超时保留一次恢复窗口。等待期间不列入名册，不接收广播。
type timedOut struct {
	card    protocol.ServiceCard
	sub     *subscriber
	expires time.Time
	missed  map[string]MissedSetting
}

// MissedSetting 只标记在心跳恢复窗口内从未发出的普通项，不保留设置值。
type MissedSetting struct {
	cause    string
	revision uint64
	attempt  uint64
}

// Hub 维护已注册服务的名片、连接与心跳时间。
type Hub struct {
	mu      sync.Mutex
	stopped bool
	cards   map[string]protocol.ServiceCard
	offline map[string]timedOut
	conns   map[string]*subscriber
	// 键为登记过的连接信号，值为是否已决定关闭。只保留信号，扫描时移除已关闭者。
	registered map[<-chan struct{}]bool
	lastSeen   map[string]time.Time
	static     map[string]bool // 静态名片（设置中心自身）：不参与离线扫描
	revision   int64
	log        *log.Logger
}

// Stop 停止接受注册，释放内存中的订阅及待恢复记录。连接统一由 SPv2 关闭。
// 在途回执即使稍后返回，finishRegistration 也不会再启动名册推送。
func (h *Hub) Stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = true
	clear(h.conns)
	clear(h.registered)
	clear(h.offline)
	clear(h.lastSeen)
	clear(h.cards)
	clear(h.static)
}

// New 创建空的 Hub。
func New(logger *log.Logger) *Hub {
	return &Hub{
		cards:      make(map[string]protocol.ServiceCard),
		offline:    make(map[string]timedOut),
		conns:      make(map[string]*subscriber),
		registered: make(map[<-chan struct{}]bool),
		lastSeen:   make(map[string]time.Time),
		static:     make(map[string]bool),
		log:        logger,
	}
}

// Register 记录 / 更新一个服务的名片与连接。
// 名片内容无变化时只更新连接与心跳（重连去重）：不推进 revision、不广播。
// 返回最新快照与“名册是否变化”。
func (h *Hub) Register(card protocol.ServiceCard, conn Conn) (protocol.RosterPayload, bool) {
	h.mu.Lock()
	if h.stopped || (conn != nil && h.registered[conn.ConnectionDone()]) {
		defer h.mu.Unlock()
		return h.snapshotLocked(), false
	}
	h.connectLocked(card.Name, conn)
	roster, changed, retired := h.registerLocked(card, conn)
	h.mu.Unlock()
	if retired != nil {
		_ = retired.Close()
	}
	return roster, changed
}

// 在解锁前登记关停决定，避免 Close 执行期间同一底层连接再次注册。
func (h *Hub) markClosingLocked(conn Conn) {
	if !h.stopped && conn != nil && conn.ConnectionDone() != nil {
		h.registered[conn.ConnectionDone()] = true
	}
}

// 重新注册取代超时记录。只退役旧连接，原连接重注册时不能把它关掉。
func (h *Hub) registerLocked(card protocol.ServiceCard, conn Conn) (protocol.RosterPayload, bool, Conn) {
	var retired Conn
	if conn != nil && conn.ConnectionDone() != nil {
		h.registered[conn.ConnectionDone()] = false
	}
	if wait, ok := h.offline[card.Name]; ok {
		if !sameConnection(wait.sub.conn, conn) {
			retired = wait.sub.conn
			h.markClosingLocked(retired)
		}
		delete(h.offline, card.Name)
	}
	old, existed := h.cards[card.Name]
	changed := !existed || !reflect.DeepEqual(old, card)
	h.cards[card.Name] = card
	h.lastSeen[card.Name] = time.Now()
	if changed {
		h.revision++
	}
	return h.snapshotLocked(), changed, retired
}

// RegisterAndReply 让已注册者立即获知变更。新连接先收到注册回执，再追上期间的新名册。
// 写入不持有名册锁。回执失败只清理本次连接，名片由超时扫描或后续注册更新。
func (h *Hub) RegisterAndReply(card protocol.ServiceCard, conn Conn, reply func(protocol.RosterPayload) error) (bool, error) {
	result, err := h.RegisterService(card, conn, nil, nil, reply)
	return result.CardChanged, err
}

// Registration 是一次已接受注册的变更及其下发计划，只在设置中心内使用。
type Registration struct {
	CardChanged     bool
	SettingsChanged bool
	Plan            []Push
}

func (h *Hub) canRegisterLocked(conn Conn) error {
	if h.stopped {
		return errors.New("设置中心已停止接入")
	}
	if !connected(conn) || h.registered[conn.ConnectionDone()] {
		return errors.New("连接正在关闭，不能注册")
	}
	return nil
}

type registrationReceipt struct {
	Registration
	roster     protocol.RosterPayload
	sub        *subscriber
	retired    Conn
	generation uint64
}

// 先持设置锁准备变更，再持名册锁复查连接、替换文件并发布注册。
// 编码和临时文件写入不占用名册锁。只有需清理旧覆盖值时才执行改名。
func (h *Hub) commitRegistration(card protocol.ServiceCard, conn Conn, settings *Settings, items []protocol.Setting, registration string) (registrationReceipt, error) {
	var r registrationReceipt
	var d *declaration
	if settings != nil {
		settings.mu.Lock()
		defer settings.mu.Unlock()
		h.mu.Lock()
		err := h.canRegisterLocked(conn)
		h.mu.Unlock()
		if err != nil {
			return r, err
		}
		d, err = settings.prepareDeclarationLocked(card.Name, items)
		if err != nil {
			return r, err
		}
		d.registration = registration
		defer d.discard()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.canRegisterLocked(conn); err != nil {
		return r, err
	}
	if d != nil {
		var err error
		prev := h.conns[card.Name]
		if prev == nil {
			prev = h.offline[card.Name].sub
		}
		replaced := prev == nil || !sameConnection(prev.conn, conn)
		r.SettingsChanged, r.Plan, err = settings.commitDeclarationLocked(d, replaced)
		if err != nil {
			return registrationReceipt{}, err
		}
	}
	h.connectLocked(card.Name, conn)
	r.roster, r.CardChanged, r.retired = h.registerLocked(card, conn)
	// 注册回执覆盖之前的名册，但不能替代已排队的设置增量。
	r.sub = h.conns[card.Name]
	r.sub.registering = true
	r.sub.revision, r.sub.pending = r.roster.Revision, nil
	r.sub.generation++
	r.generation = r.sub.generation
	return r, nil
}

// RegisterService 同步提交名片与声明，网络回执不持锁。回执不确定时不回滚已发布的状态。
func (h *Hub) RegisterService(card protocol.ServiceCard, conn Conn, settings *Settings, items []protocol.Setting, reply func(protocol.RosterPayload) error) (result Registration, err error) {
	return h.RegisterWithSettings(card, conn, settings, items, "", reply)
}

// RegisterWithSettings 在提交声明时同时绑定这次注册的设置作用域。未协商时 registration 为空。
func (h *Hub) RegisterWithSettings(card protocol.ServiceCard, conn Conn, settings *Settings, items []protocol.Setting, registration string, reply func(protocol.RosterPayload) error) (result Registration, err error) {
	if conn == nil || reply == nil {
		return Registration{}, errors.New("注册需要连接和回执")
	}
	r, err := h.commitRegistration(card, conn, settings, items, registration)
	if err != nil {
		return Registration{}, err
	}
	if r.retired != nil {
		defer r.retired.Close()
	}
	if r.CardChanged {
		h.Broadcast(r.roster)
	}
	delivered := false
	defer func() {
		if !h.finishRegistration(card.Name, r, delivered) {
			// 新注册已接管或回执未送达，旧声明不再触发下发。
			result.SettingsChanged = false
			result.Plan = nil
		}
	}()
	r.roster.SettingRegistration = registration
	err = reply(r.roster)
	delivered = err == nil
	return r.Registration, err
}

func (h *Hub) finishRegistration(name string, r registrationReceipt, delivered bool) bool {
	h.mu.Lock()
	sub := r.sub
	if h.conns[name] != sub || sub.generation != r.generation {
		h.mu.Unlock()
		return false
	}
	if !delivered {
		delete(h.conns, name)
		h.markClosingLocked(sub.conn)
		h.mu.Unlock()
		_ = sub.conn.Close()
		return false
	}
	sub.registering = false
	h.startWriterLocked(name, sub)
	h.mu.Unlock()
	return true
}

// 原连接的重注册沿用同一发送者及尚未交付的增量。超时恢复时沿用在途发送者。
func (h *Hub) connectLocked(name string, c Conn) {
	if c == nil {
		delete(h.conns, name)
		return
	}
	sub := h.conns[name]
	if sub == nil {
		sub = h.offline[name].sub
	}
	if sub == nil || !sameConnection(sub.conn, c) {
		sub = &subscriber{}
	}
	sub.conn = c
	h.conns[name] = sub
}

// Conn 按服务名取当前连接。
func (h *Hub) Conn(name string) (Conn, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sub := h.conns[name]; sub != nil {
		return sub.conn, true
	}
	return nil, false
}

// 仅当前注册连接代表服务自身。独立连接和观察者可以代报，沿用原有的序号比较。
func (h *Hub) reportOwner(from, target string, source Conn) (<-chan struct{}, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped || !connected(source) {
		return nil, ErrRetiredReporter
	}
	done := source.ConnectionDone()
	if _, registered := h.registered[done]; !registered {
		return nil, nil
	}
	if sub := h.conns[from]; sub == nil || !sameConnection(sub.conn, source) {
		return nil, ErrRetiredReporter
	}
	if from == target {
		return done, nil
	}
	return nil, nil
}

// Lookup 按服务名取名片（不在名册返回 false）。
func (h *Hub) Lookup(name string) (protocol.ServiceCard, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	card, ok := h.cards[name]
	return card, ok
}

// LookupForPush 最后一次寻址与记录漏送共用名册锁。已恢复时直接发送，
// 尚未恢复时由原连接领走标记。新注册本来就会全量下发，不继承旧标记。
func (h *Hub) LookupForPush(name string, items []Push, remaining []int, cause string) (protocol.ServiceCard, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if card, ok := h.cards[name]; ok {
		return card, true
	}
	wait, ok := h.offline[name]
	if !ok || !time.Now().Before(wait.expires) || !connected(wait.sub.conn) {
		return protocol.ServiceCard{}, false
	}
	for _, i := range remaining {
		p := items[i]
		old := wait.missed[p.Key]
		if p.Secret || p.ReadOnly || p.attempted || p.Revision < old.revision || p.Revision == old.revision && p.attempt <= old.attempt {
			continue
		}
		if wait.missed == nil {
			wait.missed = make(map[string]MissedSetting)
		}
		wait.missed[p.Key] = MissedSetting{cause: cause, revision: p.Revision, attempt: p.attempt}
	}
	h.offline[name] = wait
	return protocol.ServiceCard{}, false
}

// PutSelf 把设置中心自身作为一张名片放进名册（无连接、仅信息），
// 使各服务可以访问设置中心（如 jump ping）。静态名片不参与离线扫描。
func (h *Hub) PutSelf(card protocol.ServiceCard) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return
	}
	h.cards[card.Name] = card
	h.static[card.Name] = true
	h.revision++
}

// Disconnect 处理连接断开：仅移除连接映射，不视为离线
// （离线判定由心跳超时负责——适配“默认短连接”的连接模型）。
func (h *Hub) Disconnect(name string, conn Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur := h.conns[name]; cur != nil && sameConnection(cur.conn, conn) {
		delete(h.conns, name)
	}
	if wait, ok := h.offline[name]; ok && sameConnection(wait.sub.conn, conn) {
		delete(h.offline, name)
	}
}

// NoteSeen 只有当心跳来自本次注册的连接才续期。超时摘除后的一个心跳周期内，
// 原连接仍可复归，此时返回新名册及 true。主动告别只能重新注册。
func (h *Hub) NoteSeen(name string, conn Conn) (protocol.RosterPayload, bool) {
	roster, _, resumed := h.Heartbeat(name, conn)
	return roster, resumed
}

// Heartbeat 在原连接复归时一次性交还漏送标记。普通心跳不触发补发。
func (h *Hub) Heartbeat(name string, conn Conn) (protocol.RosterPayload, map[string]MissedSetting, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !connected(conn) {
		return protocol.RosterPayload{}, nil, false
	}
	now := time.Now()
	if sub := h.conns[name]; sub != nil {
		if sameConnection(sub.conn, conn) {
			h.lastSeen[name] = now
		}
		return protocol.RosterPayload{}, nil, false
	}
	wait, ok := h.offline[name]
	if !ok || !sameConnection(wait.sub.conn, conn) || !now.Before(wait.expires) {
		return protocol.RosterPayload{}, nil, false
	}
	h.cards[name] = wait.card
	h.conns[name] = wait.sub
	h.lastSeen[name] = now
	delete(h.offline, name)
	h.revision++
	h.log.Printf("服务复归（心跳晚到）: %s", name)
	return h.snapshotLocked(), wait.missed, true
}

// MarkOffline 由中心主动摘除一个服务。收到网络告别时必须用 Bye 校验连接。
func (h *Hub) MarkOffline(name string) (protocol.RosterPayload, bool) {
	return h.leave(name, nil)
}

// Bye 只接受注册该服务的连接。归属检查和摘除在同一把锁内完成。
// 返回值表示是否接受告别。已超时的服务告别时只终止恢复窗口，不再加版本。
func (h *Hub) Bye(name string, source Conn) (protocol.RosterPayload, bool) {
	if source == nil {
		return protocol.RosterPayload{}, false
	}
	return h.leave(name, source)
}

func (h *Hub) leave(name string, source Conn) (protocol.RosterPayload, bool) {
	h.mu.Lock()
	sub := h.conns[name]
	_, online := h.cards[name]
	if !online {
		sub = h.offline[name].sub
	}
	if (!online && sub == nil) || (source != nil && (sub == nil || !sameConnection(sub.conn, source))) {
		h.mu.Unlock()
		return protocol.RosterPayload{}, false
	}
	if online {
		h.removeLocked(name)
	} else {
		delete(h.offline, name)
	}
	if sub != nil {
		h.markClosingLocked(sub.conn)
	}
	roster := h.snapshotLocked()
	h.mu.Unlock()
	if sub != nil {
		_ = sub.conn.Close()
	}
	return roster, true
}

func (h *Hub) removeLocked(name string) {
	delete(h.cards, name)
	delete(h.lastSeen, name)
	delete(h.conns, name)
	h.revision++
}

// MaxHeartbeatMS 保证摘除和恢复窗口的三个心跳周期都能表示成 time.Duration。
const MaxHeartbeatMS = math.MaxInt64 / int64(3*time.Millisecond)

// Sweep 扫描心跳超时：累计未心跳超过 2 ×（名片声明的心跳间隔；未声明用 fallback）
// 的服务判离线。返回最新快照与是否有服务被摘除。
func (h *Hub) Sweep(now time.Time, fallback time.Duration) (protocol.RosterPayload, bool) {
	h.mu.Lock()
	for done := range h.registered {
		select {
		case <-done:
			delete(h.registered, done)
		default:
		}
	}
	var closing []Conn
	changed := false
	for name, wait := range h.offline {
		if !now.Before(wait.expires) || !connected(wait.sub.conn) {
			h.markClosingLocked(wait.sub.conn)
			closing = append(closing, wait.sub.conn)
			delete(h.offline, name)
		}
	}
	for name, card := range h.cards {
		if h.static[name] {
			continue
		}
		hb := min(fallback, time.Duration(math.MaxInt64/3))
		if card.HeartbeatMS > 0 && card.HeartbeatMS <= MaxHeartbeatMS {
			hb = time.Duration(card.HeartbeatMS) * time.Millisecond
		}
		seen := h.lastSeen[name]
		if seen.IsZero() || now.Sub(seen) <= 2*hb {
			continue
		}

		h.log.Printf("判定离线: %s（心跳超时，间隔 %v）", name, hb)
		sub := h.conns[name]
		h.removeLocked(name)
		if sub != nil {
			expires := seen.Add(3 * hb)
			if !sub.registering && now.Before(expires) && connected(sub.conn) {
				sub.pending = nil
				sub.events = nil
				h.offline[name] = timedOut{card: card, sub: sub, expires: expires}
			} else {
				h.markClosingLocked(sub.conn)
				closing = append(closing, sub.conn)
			}
		}
		changed = true
	}
	var roster protocol.RosterPayload
	if changed {
		roster = h.snapshotLocked()
	}
	h.mu.Unlock()
	for _, c := range closing {
		_ = c.Close()
	}
	return roster, changed
}

// Snapshot 返回当前清单。
func (h *Hub) Snapshot() protocol.RosterPayload {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshotLocked()
}

// Broadcast 只投递当前版本。发送期间若又有变更，只需补发最新全量名册。
// 注册和扫描不等待网络写入。调用方交出的快照必须保持只读。
func (h *Hub) Broadcast(roster protocol.RosterPayload) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if roster.Revision != h.revision {
		return
	}
	for name, sub := range h.conns {
		if roster.Revision <= sub.revision {
			continue
		}
		sub.revision = roster.Revision
		sub.pending = &roster
		h.startWriterLocked(name, sub)
	}
}

func (h *Hub) startWriterLocked(name string, sub *subscriber) {
	if !sub.registering && !sub.writing && (sub.pending != nil || len(sub.events) > 0) {
		sub.writing = true
		go h.sendEvents(name, sub)
	}
}

func (h *Hub) sendEvents(name string, sub *subscriber) {
	lastRoster := false
	for {
		h.mu.Lock()
		if h.conns[name] != sub || sub.registering || (sub.pending == nil && len(sub.events) == 0) {
			sub.writing = false
			h.mu.Unlock()
			return
		}
		// 两类消息都积压时轮流取，防止持续更新名册饿死设置事件，反之亦然。
		var next outboundEvent
		if sub.pending != nil && (!lastRoster || len(sub.events) == 0) {
			next = outboundEvent{protocol.TypeRoster, *sub.pending}
			sub.pending = nil
			lastRoster = true
		} else {
			next = sub.events[0]
			sub.events[0] = outboundEvent{}
			sub.events = sub.events[1:]
			lastRoster = false
		}
		sender := sub.conn
		h.mu.Unlock()
		if err := sender.SendEvent(next.typ, next.body); err != nil {
			h.mu.Lock()
			cur := h.conns[name]
			if cur == sub {
				delete(h.conns, name)
			}
			shouldClose := cur == sub || (cur != nil && !sameConnection(cur.conn, sender))
			if shouldClose {
				h.markClosingLocked(sender)
			}
			sub.writing = false
			sub.pending, sub.events = nil, nil
			h.mu.Unlock()
			if shouldClose {
				_ = sender.Close()
			}
			h.log.Printf("%s 推送失败 (%s): %v", next.typ, name, err)
			return
		}
	}
}

// BroadcastEvent 只排队，不等待网络写入。设置结果复制一次供各订阅读取。
// 其他自定义载荷和名册快照由调用方保证只读。
func (h *Hub) BroadcastEvent(typ string, payload any) {
	if roster, ok := payload.(protocol.RosterPayload); typ == protocol.TypeRoster && ok {
		h.Broadcast(roster)
		return
	}
	if settings, ok := payload.(protocol.SettingsEventPayload); ok {
		settings.Results = slices.Clone(settings.Results)
		payload = settings
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, sub := range h.conns {
		h.enqueueLocked(name, sub, outboundEvent{typ, payload})
	}
}

// RecheckSettings 只提醒刚恢复的原连接核对在摘牌期间可能错过的结果。
// 与普通事件共用有界队列，不能另起写入者或阻塞心跳。
func (h *Hub) RecheckSettings(name string, source Conn, results []protocol.SettingResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sub := h.conns[name]; sub != nil && sameConnection(sub.conn, source) {
		event := protocol.SettingsEventPayload{Cause: "heartbeat", Service: name, Results: slices.Clone(results)}
		h.enqueueLocked(name, sub, outboundEvent{protocol.TypeSettings, event})
	}
}

func (h *Hub) enqueueLocked(name string, sub *subscriber, event outboundEvent) {
	if len(sub.events) >= maxPendingEvents {
		// 增量中途丢失会产生错误视图。让该订阅断线并重新同步，其他订阅照常接收。
		delete(h.conns, name)
		sub.pending, sub.events = nil, nil
		h.markClosingLocked(sub.conn)
		go h.closeBacklog(name, sub.conn)
		return
	}
	sub.events = append(sub.events, event)
	h.startWriterLocked(name, sub)
}

func (h *Hub) closeBacklog(name string, conn Conn) {
	_ = conn.Close()
	h.log.Printf("事件积压达到 %d 条，已断开订阅 (%s)", maxPendingEvents, name)
}

func (h *Hub) snapshotLocked() protocol.RosterPayload {
	names := make([]string, 0, len(h.cards))
	for n := range h.cards {
		names = append(names, n)
	}
	sort.Strings(names)
	services := make([]protocol.ServiceCard, 0, len(names))
	for _, n := range names {
		services = append(services, h.cards[n])
	}
	return protocol.RosterPayload{Services: services, Revision: h.revision}
}
