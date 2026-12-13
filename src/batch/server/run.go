package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/batch/payloads"
	"github.com/NouSart/sump/batch/store"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// queued 是一项待开始的工作（还没被 worker 领走）。
type queued struct {
	seq int
	key bool
	tag string
	// input 必须是 msgpack.RawMessage（不是 []byte）：service.encodeInput 只对这个类型
	// 走"原样透传"，[]byte 会被当成 bin 再包一层。
	input msgpack.RawMessage
}

// runningJob 是内存里的活动任务。终态即从 s.jobs 删除（历史仍在账本里）。
type runningJob struct {
	id      string
	service string
	action  string
	caller  string
	trace   string
	kind    string

	// 派发帧头的补报路由（第三步 M1）：目标由 report_to 决定，call_id 随补报帧头回传。
	// 落库同值（store.Route），重启恢复后补报仍发往原目标。
	callID   string
	reportTo spv2.Ref
	ledger   bool // 帧头带 report_to：受理后先补 accepted，补报带 report_id/report_seq

	wakeMode    string
	onError     string
	timeout     time.Duration
	concurrency int
	reserved    int // 预留给全局的槽位数（= concurrency，admission 时一次扣）

	mu             sync.Mutex
	items          []queued // 未开始的项（任务内可以等，这是调用方自己声明的）
	inflight       int
	paused         bool
	cancelled      bool
	stopped        bool // on_error=stop 触发：不再开始新项
	finished       bool
	schedRunning   bool
	ok             int
	failed         int
	skipped        int
	keyTotal       int
	keyDone        int
	woken          bool
	failedNotified bool
	failures       map[string][]string // 错误原文 → 样例 tag
	failOrder      []string            // 错误首次出现的顺序（汇总按它排）

	// 补报序号：同一 call_id 内单调（accepted 占 1，之后从 2 起）。进度、终态与
	// 控制面取消可能并发调用 report，所以用锁而不是「调用顺序」保证单调。
	reportMu  sync.Mutex
	reportSeq int
}

// nextReportSeq 取本调用的下一个补报序号（从 1 起单调递增）。
func (j *runningJob) nextReportSeq() int {
	j.reportMu.Lock()
	defer j.reportMu.Unlock()
	j.reportSeq++
	return j.reportSeq
}

// jobSnapshot 是加锁拷出来的只读快照（不能直接拷 runningJob：它带 mutex）。
type jobSnapshot struct {
	id        string
	ok        int
	failed    int
	skipped   int
	keyTotal  int
	keyDone   int
	pending   int // 未开始
	inflight  int
	failures  map[string][]string
	failOrder []string
}

// snapshotLocked 在持锁状态下取快照。
func (j *runningJob) snapshotLocked() jobSnapshot {
	failures := make(map[string][]string, len(j.failures))
	for k, v := range j.failures {
		failures[k] = append([]string(nil), v...)
	}
	return jobSnapshot{
		id: j.id, ok: j.ok, failed: j.failed, skipped: j.skipped,
		keyTotal: j.keyTotal, keyDone: j.keyDone,
		pending: len(j.items), inflight: j.inflight,
		failures: failures, failOrder: append([]string(nil), j.failOrder...),
	}
}

// total 是这项任务的总项数（已完成 + 未开始 + 在飞）。
func (s jobSnapshot) total() int { return s.ok + s.failed + s.skipped + s.pending + s.inflight }

// tagOf 给一项一个可读标识（汇总里用）。
func tagOf(q queued) string {
	if strings.TrimSpace(q.tag) != "" {
		return q.tag
	}
	return fmt.Sprintf("#%d", q.seq+1)
}

// dispatchRequest 是一次 run 受理里与补报相关的入站元数据（取自帧头与帧 body）。
type dispatchRequest struct {
	caller   string   // 受理时的调用方（帧头 from；归属与旧调用方的补报目标）
	reportTo spv2.Ref // 补报目标：帧头 report_to 优先，否则回退原调用方（service.ReportTarget）
	callID   string   // 帧头 call_id（调用账本标识）
	ledger   bool     // 帧头带 report_to：受理后先补 accepted，补报带 report_id/report_seq
	trace    string   // 链路 id（帧头 work）
	body     []byte   // run 的 body（BatchRunPayload）
}

// run 受理一批：校验 → 预留槽位 → 落库 → 立即回执 → 后台开跑。
//
// caller/trace 是任务的归属与链路（原生 SPv2 来自 call.Frame）；body 是 BatchRunPayload。
// 原生入口只调它，不另写一份校验。走账本的调用受理后先补一条 accepted，其余补报一律
// 发往 report_to 并在帧头回传 call_id；没有 report_to 的旧调用方不期望 accepted，也不发。
func (s *Server) run(req dispatchRequest) (any, error) {
	var p payloads.BatchRunPayload
	if err := protocol.DecodeRaw(req.body, &p); err != nil {
		return nil, err
	}
	if len(p.Items) == 0 {
		return nil, fmt.Errorf("BATCH_ITEMS: items 不能为空")
	}
	if n := s.maxItemsValue(); len(p.Items) > n {
		return nil, fmt.Errorf("BATCH_ITEMS: 一次最多 %d 项，收到 %d", n, len(p.Items))
	}
	service := strings.TrimSpace(p.Service)
	action := strings.TrimSpace(p.Action)
	if service == "" || action == "" {
		return nil, fmt.Errorf("BATCH_TARGET_UNKNOWN: service 与 action 都必填")
	}
	if service == s.cfg.Name {
		return nil, fmt.Errorf("BATCH_NESTED: 不允许批量调用 batch 自己（深度固定为 1）")
	}
	found, batchable := s.resolveTarget(service, action)
	if !found {
		return nil, fmt.Errorf("BATCH_TARGET_UNKNOWN: 名册里没有服务 %q", service)
	}
	if !batchable {
		return nil, fmt.Errorf("BATCH_NOT_BATCHABLE: %s.%s 没有声明可批量（Batchable）", service, action)
	}

	conc := p.Concurrency
	if conc == 0 {
		conc = s.concValue()
	}
	if conc < 1 || conc > s.maxConcValue() {
		return nil, fmt.Errorf("BATCH_CONCURRENCY: concurrency 需在 1..%d，收到 %d", s.maxConcValue(), conc)
	}
	if conc > len(p.Items) {
		conc = len(p.Items)
	}

	onError := strings.ToLower(strings.TrimSpace(p.OnError))
	switch onError {
	case "", payloads.BatchOnErrorContinue:
		onError = payloads.BatchOnErrorContinue
	case payloads.BatchOnErrorStop:
	default:
		return nil, fmt.Errorf("BATCH_ONERROR: on_error 只能是 continue 或 stop，收到 %q", p.OnError)
	}

	wakeMode := strings.ToLower(strings.TrimSpace(p.Wake.Mode))
	switch wakeMode {
	case "", payloads.BatchWakeAll:
		wakeMode = payloads.BatchWakeAll
	case payloads.BatchWakeKey:
		keyTotal := 0
		for _, it := range p.Items {
			if it.Key {
				keyTotal++
			}
		}
		if keyTotal == 0 {
			return nil, fmt.Errorf("BATCH_WAKE: wake.mode=key 但没有任何项标了 key")
		}
	default:
		return nil, fmt.Errorf("BATCH_WAKE: wake.mode 只能是 all 或 key，收到 %q", p.Wake.Mode)
	}

	timeout := s.timeoutValue()
	if p.TimeoutMS > 0 {
		timeout = time.Duration(p.TimeoutMS) * time.Millisecond
	}

	// 预留全局槽位：不够就同步拒绝（不排队）。
	if !s.reserve(conc) {
		s.setMu.Lock()
		max := s.maxInflight
		s.setMu.Unlock()
		return nil, fmt.Errorf("BATCH_BUSY: 全局在飞槽位已满（上限 %d，当前已用 %d），本次未受理", max, s.inflightNow())
	}

	id := protocol.NewID()
	job := &runningJob{
		id: id, service: service, action: action,
		caller: req.caller, trace: req.trace,
		kind:     kindOf(p.Kind),
		wakeMode: wakeMode, onError: onError, timeout: timeout,
		concurrency: conc, reserved: conc,
		keyTotal: countKeys(p.Items),
		failures: map[string][]string{},

		callID:   req.callID,
		reportTo: req.reportTo,
		ledger:   req.ledger,
	}
	for i, it := range p.Items {
		job.items = append(job.items, queued{seq: i, key: it.Key, tag: it.Tag, input: it.Input})
	}

	// 补报路由随任务落库：重启恢复后补报仍发往原目标、帧头仍回传原 call_id。
	// 旧调用方（没有 report_to）存零值路由，补报照旧回 frame.from。
	route := store.Route{}
	if req.ledger {
		route = store.Route{CallID: req.callID, ReportKind: req.reportTo.Kind, ReportID: req.reportTo.ID}
	}

	if err := s.store.CreateJob(id, service, action, req.caller, req.trace, job.kind, route,
		store.Policy{
			Concurrency: conc,
			TimeoutMS:   int(timeout / time.Millisecond),
			OnError:     onError,
			WakeMode:    wakeMode,
		}, p.Items, time.Now()); err != nil {
		s.release(conc)
		return nil, fmt.Errorf("落库失败: %w", err)
	}

	s.mu.Lock()
	s.jobs[id] = job
	s.mu.Unlock()

	total := len(p.Items)
	if !s.startBackground(func() {
		// 走账本的调用：受理后先补一条 accepted（回填句柄），再开跑——保证它排在
		// 这一轮的所有进展 / 终态补报之前。没有 report_to 的旧调用方不期望这条，也不发。
		if job.ledger {
			s.report(job, payloads.BatchPhaseAccepted,
				fmt.Sprintf("已受理：%d 项，目标 %s.%s。", total, job.service, job.action), false)
		}
		s.runJob(job)
	}) {
		s.release(conc)
		s.mu.Lock()
		delete(s.jobs, id)
		s.mu.Unlock()
		return nil, fmt.Errorf("BATCH_BUSY: 服务正在关闭")
	}

	return payloads.BatchRunResult{ItemID: id, Total: len(p.Items), Phase: payloads.BatchPhaseAccepted, Kind: job.kind}, nil
}

// countKeys 数关键项。
func countKeys(items []payloads.BatchItem) int {
	n := 0
	for _, it := range items {
		if it.Key {
			n++
		}
	}
	return n
}

// resolveTarget 查名册里的目标服务与动作：名册条目以 methods 为唯一声明面，
// 可批量标志从该动作对应的 method 上读。
//
// 分两种"不行"：服务根本没注册（BATCH_TARGET_UNKNOWN），还是动作没声明可批量
// （BATCH_NOT_BATCHABLE）——报错要能让人知道该改哪儿。
func (s *Server) resolveTarget(service, action string) (found, batchable bool) {
	for _, c := range s.Roster() {
		if c.Name != service {
			continue
		}
		for _, m := range c.Methods {
			if m.Name == action {
				return true, m.Batchable
			}
		}
		return true, false
	}
	return false, false
}

// reserve 预留全局槽位；不够返回 false。
func (s *Server) reserve(n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setMu.Lock()
	max := s.maxInflight
	s.setMu.Unlock()
	if s.inflight+n > max {
		return false
	}
	s.inflight += n
	return true
}

// release 归还槽位。
func (s *Server) release(n int) {
	s.mu.Lock()
	s.inflight -= n
	if s.inflight < 0 {
		s.inflight = 0
	}
	s.mu.Unlock()
}

// inflightNow 返回当前已预留的槽位数。
func (s *Server) inflightNow() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inflight
}

// runJob 起一次调度循环（暂停后恢复会再起一次）。
func (s *Server) runJob(j *runningJob) {
	j.mu.Lock()
	done := j.finished
	j.mu.Unlock()
	if done {
		return
	}
	if err := s.store.MarkStarted(j.id, time.Now()); err != nil {
		s.logger.Printf("任务 %s 标记开始失败: %v", j.id, err)
	}
	s.runScheduler(j)
}

// runScheduler 循环领活直到队列空 / 暂停 / 取消 / 失败即停。
//
// 这里**不排队**：任务内最多 concurrency 个 worker 在跑，剩下的就是调用方自己声明的项在等
// 自己的槽位——不是执行器替别人保管意图。
//
// 外层循环是给"排空中途被恢复"留的：pause 后立刻 resume，老循环还在等 wg.Wait，新循环
// 又因 schedRunning 起不来；如果老循环收尾时一看 paused=false 就直接 finishJob，剩下的项
// 会被当成完成。所以收尾必须重新判断"还有没有活"。
func (s *Server) runScheduler(j *runningJob) {
	j.mu.Lock()
	if j.schedRunning || j.finished {
		j.mu.Unlock()
		return
	}
	j.schedRunning = true
	j.mu.Unlock()

	sem := make(chan struct{}, j.concurrency)
	var wg sync.WaitGroup
	// 任何出口（尤其是 isClosing 提前 return）都必须等在飞项收尾：
	// runWG 只跟踪调度循环本身，不等这些 item goroutine，账本就可能被提前关掉。
	defer wg.Wait()
	for {
		if s.isClosing() {
			return
		}
		for {
			sem <- struct{}{}
			if s.isClosing() {
				<-sem
				return
			}
			q, ok := j.claim()
			if !ok {
				<-sem
				break
			}
			wg.Add(1)
			go func(q queued) {
				defer wg.Done()
				defer func() { <-sem }()
				s.runItem(j, q)
			}(q)
		}
		// 必须等在飞的项全部收尾，再判断要不要终结——否则会把还在跑的项算漏。
		wg.Wait()
		if s.isClosing() {
			return
		}

		// paused 与 schedRunning 必须在同一把锁里一起读/清：resume 是先清 paused 再起
		// 循环，如果分开两次进锁，就可能出现"我读到 paused=true 就撤退、resume 那边看见
		// schedRunning=true 也撤退"，没人再干活。
		j.mu.Lock()
		paused, finished := j.paused, j.finished
		terminal := j.cancelled || j.stopped
		remain := len(j.items)
		j.schedRunning = false
		j.mu.Unlock()

		if finished {
			return
		}
		// 取消 / 失败即停要落终态：它和"暂停"同时为真时，取消优先（暂停只是等，取消是了结）。
		if terminal || remain == 0 {
			s.finishJob(j)
			return
		}
		if paused {
			// 暂停且已排空：把任务占的全局槽位一次性还掉，别的任务才能进来。
			// 必须等在这里之后还——在飞的项还占着真实并发，早还就等于放宽了上限。
			j.mu.Lock()
			drop := j.reserved
			j.reserved = 0
			j.mu.Unlock()
			s.release(drop)
			return
		}
		// 既没停也没取消、还有活没领，说明状态在两次读之间翻过面：再来一轮自己收敛。
	}
}

// claim 领走下一项；false 表示不再开始新项（队列空 / 暂停 / 取消 / 失败即停）。
func (j *runningJob) claim() (queued, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.paused || j.cancelled || j.stopped || j.finished || len(j.items) == 0 {
		return queued{}, false
	}
	q := j.items[0]
	j.items = j.items[1:]
	j.inflight++
	return q, true
}

// runItem 执行一项：调目标动作，落终态，然后按需唤醒。
func (s *Server) runItem(j *runningJob, q queued) {
	if err := s.store.SetItemStatus(j.id, q.seq, payloads.BatchItemRunning); err != nil {
		s.logger.Printf("任务 %s 第 %d 项置 running 落库失败: %v（重启后可能重跑）", j.id, q.seq, err)
	}

	base := s.lifeCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, j.timeout)
	defer cancel()
	start := time.Now()
	raw, err := s.Call(ctx, j.service, j.action, q.input, j.trace)
	ms := time.Since(start).Milliseconds()

	// 服务关闭导致的中断：不记失败、不落终态——留给下次启动的恢复流程
	// 标记 interrupted（在飞项结果未知）。
	if s.isClosing() && err != nil {
		return
	}

	it := store.Item{Seq: q.seq, Status: payloads.BatchItemOK, MS: ms}
	if err != nil {
		it.Status = payloads.BatchItemFailed
		it.Error = err.Error()
	} else {
		it.Size = len(raw)
		it.Preview = truncateBytes([]byte(previewText(raw)), s.previewValue())
	}
	if err := s.store.MarkItem(j.id, it); err != nil {
		s.logger.Printf("任务 %s 第 %d 项落库失败: %v", j.id, q.seq+1, err)
	}
	s.record(j, q, it)
}

// record 更新计数，并按三个触发点决定要不要中途推一条。
func (s *Server) record(j *runningJob, q queued, it store.Item) {
	now := time.Now()

	j.mu.Lock()
	j.inflight--
	switch it.Status {
	case payloads.BatchItemOK:
		j.ok++
	case payloads.BatchItemFailed:
		j.failed++
		if _, seen := j.failures[it.Error]; !seen {
			j.failOrder = append(j.failOrder, it.Error)
		}
		if len(j.failures[it.Error]) < 3 {
			j.failures[it.Error] = append(j.failures[it.Error], tagOf(q))
		}
	}
	if q.key && it.Status != payloads.BatchItemPending && it.Status != payloads.BatchItemRunning {
		j.keyDone++
	}
	keyDone := j.keyDone
	remaining := len(j.items) + j.inflight

	keyWake := j.wakeMode == payloads.BatchWakeKey && q.key &&
		j.keyDone >= j.keyTotal && j.keyTotal > 0 && !j.woken && remaining > 0
	if keyWake {
		j.woken = true
	}
	failWake := it.Status == payloads.BatchItemFailed && !j.failedNotified && remaining > 0
	if failWake {
		j.failedNotified = true
	}
	stopNow := it.Status == payloads.BatchItemFailed && j.onError == payloads.BatchOnErrorStop && !j.stopped
	var pendingDrop []queued
	if stopNow {
		j.stopped = true
		pendingDrop = j.items
		j.items = nil
		j.skipped += len(pendingDrop)
	}
	snapshot := j.snapshotLocked()
	j.mu.Unlock()

	if stopNow {
		if n, err := s.store.SkipPending(j.id); err != nil {
			s.logger.Printf("任务 %s 未开始项转跳过失败: %v", j.id, err)
		} else {
			s.logger.Printf("任务 %s：失败即停，%d 项转为跳过", j.id, n)
		}
	}
	// 每个关键项结束都落一次进度：否则任务结束后从账本读到的 KeyDone 会停在
	// "上次推送时的值"，甚至一直是 0——那是许愿，不是记账。
	if q.key {
		if err := s.store.SetKeyDone(j.id, keyDone); err != nil {
			s.logger.Printf("任务 %s 的关键项进度落库失败: %v（账本会停在旧值）", j.id, err)
		}
	}
	if keyWake {
		if err := s.store.SetWoken(j.id, true); err != nil {
			s.logger.Printf("任务 %s 的唤醒水位落库失败: %v（重启后可能重复唤醒）", j.id, err)
		}
		s.pushProgress(j, "key", keyWakeText(snapshot), now)
	}
	if failWake {
		s.pushProgress(j, "failed", firstFailureText(snapshot, q, it), now)
	}
}

// pushProgress 推一条非终态补报（key 唤醒 / 首次失败）。
func (s *Server) pushProgress(j *runningJob, kind, text string, _ time.Time) {
	s.report(j, payloads.BatchPhaseProgress, text, false)
	s.logger.Printf("任务 %s：推送 %s 进展", j.id, kind)
}

// finishJob 落终态并推最后一条。
func (s *Server) finishJob(j *runningJob) {
	now := time.Now()

	// 取消时把未开始的项一并转跳过（在飞的已经跑完）。
	j.mu.Lock()
	drop := j.items
	if j.cancelled && len(drop) > 0 {
		j.items = nil
		j.skipped += len(drop)
	}
	phase := payloads.BatchPhaseDone
	switch {
	case j.cancelled:
		phase = payloads.BatchPhaseCancelled
	case j.failed > 0:
		phase = payloads.BatchPhaseFailed
	}
	if j.finished {
		j.mu.Unlock()
		return
	}
	j.finished = true
	snapshot := j.snapshotLocked()
	// 槽位一次只能还一次：暂停出口与本函数可能先后跑（暂停中取消），先把手里的数取走归零，
	// 谁后到谁拿到 0。
	reserved := j.reserved
	j.reserved = 0
	j.mu.Unlock()

	if j.cancelled && len(drop) > 0 {
		if _, err := s.store.SkipPending(j.id); err != nil {
			s.logger.Printf("任务 %s 取消时跳过未开始项失败: %v", j.id, err)
		}
	}

	summary := summaryText(snapshot)
	if err := s.store.Finish(j.id, phase, snapshot.ok, snapshot.failed, snapshot.skipped, summary, now); err != nil {
		s.logger.Printf("任务 %s 落终态失败: %v", j.id, err)
	}
	s.release(reserved)
	s.mu.Lock()
	delete(s.jobs, j.id)
	s.mu.Unlock()

	s.report(j, phase, summary, true)
	s.logger.Printf("任务 %s 结束：%s（成功 %d / 失败 %d / 跳过 %d）", j.id, phase, snapshot.ok, snapshot.failed, snapshot.skipped)
}

// report 向补报目标发一条补报（受理回执已带走句柄，这里只送进展与终态）。
//
// 目标与标识由受理帧头决定，不做双发：
//   - 走账本（帧头带 report_to）：发往 report_to，帧头回传 call_id，载荷带 report_id
//     （只生成一次、重试复用）与同一 call_id 内单调的 report_seq；
//   - 旧调用方（没有 report_to）：单一路径发回原调用方，不带账本标识——与改动前一致。
//
// 每次调用只发一个目标；源码里不出现任何账本服务的名字。
func (s *Server) report(j *runningJob, phase, text string, final bool) {
	if strings.TrimSpace(j.reportTo.ID) == "" {
		s.logger.Printf("任务 %s 无补报目标，补报丢弃（phase=%s）", j.id, phase)
		return
	}
	p := protocol.AsyncResultPayload{
		ItemID: j.id,
		Phase:  phase,
		Text:   text,
		Final:  final,
	}
	if !j.ledger {
		s.Fire(j.reportTo.ID, "report_result", p, j.trace)
		return
	}
	p.ReportID = protocol.NewID()
	p.ReportSeq = j.nextReportSeq()
	s.logger.Printf("补报 %s（phase=%s, final=%v, seq=%d）→ %s（call_id=%q）",
		j.id, phase, final, p.ReportSeq, j.reportTo.ID, j.callID)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := s.CallWithHeader(ctx, j.reportTo.ID, "report_result", p, j.trace,
		service.CallHeader{CallID: j.callID}); err != nil {
		// 补报失败只记账：任务状态以账本里的 jobs/items 为准，不能因为账本暂时不可达就改口。
		s.logger.Printf("补报 %s（phase=%s）未确认送达: %v", j.id, phase, err)
	}
}

// keyWakeText 是 key 唤醒的文案。
func keyWakeText(j jobSnapshot) string {
	return fmt.Sprintf("关键项已全部完成（%d/%d）。其余 %d 项仍在跑，全部完成会再通知一次（item_id=%s）",
		j.keyDone, j.keyTotal, j.pending+j.inflight, j.id)
}

// firstFailureText 是首次失败通知的文案（带四个计数，供模型决定继续还是取消）。
func firstFailureText(j jobSnapshot, q queued, it store.Item) string {
	total := j.total()
	return fmt.Sprintf("批量进度：%d 项，完成 %d，失败 %d，在跑 %d，待跑 %d（item_id=%s）\n首次失败：%s — %s\n继续就等终态；要停：batch__control {\"op\":\"cancel\",\"item_id\":\"%s\"}",
		total, j.ok, j.failed, j.inflight, j.pending, j.id, tagOf(q), oneLine(it.Error), j.id)
}

// summaryText 是终态补报：失败按原因归组，文本硬上限 2 KiB。
func summaryText(j jobSnapshot) string {
	total := j.total()
	var b strings.Builder
	fmt.Fprintf(&b, "批量结束：%d 项，成功 %d，失败 %d，跳过 %d（item_id=%s）",
		total, j.ok, j.failed, j.skipped, j.id)
	if j.failed > 0 && len(j.failOrder) > 0 {
		fmt.Fprintf(&b, "\n失败集中在 %d 类：", len(j.failOrder))
		shown := 0
		for _, err := range j.failOrder {
			tags := j.failures[err]
			fmt.Fprintf(&b, "\n  · %s（%d 项）：%s", oneLine(err), len(tags), strings.Join(tags, ", "))
			shown++
			if shown >= 5 {
				rest := len(j.failOrder) - shown
				if rest > 0 {
					fmt.Fprintf(&b, "\n  … 另有 %d 类未列出", rest)
				}
				break
			}
		}
		fmt.Fprintf(&b, "\n明细：batch__result {\"item_id\":\"%s\",\"status\":\"failed\"}", j.id)
	}
	out := b.String()
	const maxChars = 2048
	if utf8.RuneCountInString(out) > maxChars {
		out = string([]rune(out)[:maxChars]) + "…（已截断）"
	}
	return out
}

// previewText 把目标返回的 msgpack 原始数据转成人能看懂的一行 JSON。
//
// 不能直接 string(raw)：那是 msgpack 二进制，落进明细就是乱码——"只存摘要"不能变成
// "只存看不懂的字节"。
func previewText(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := msgpack.Unmarshal(raw, &v); err != nil {
		return fmt.Sprintf("%v", raw)
	}
	b, err := json.Marshal(protocol.NormalizeJSONNumbers(v))
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// oneLine 把多行错误压成一行（汇总里别被换行撑爆）。
func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	const max = 160
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}

// truncateBytes 把响应摘要截到 n 字节（不切坏 UTF-8）。
func truncateBytes(raw []byte, n int) []byte {
	if len(raw) <= n {
		return raw
	}
	cut := raw[:n]
	for len(cut) > 0 && !utf8.Valid(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}
