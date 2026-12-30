package store

// v2 落库的唯一原子入口（S-001 §3.0 / §4.3 / INV-13）。
//
// 一条 store 请求可能同时牵动四处事实：消息行、store 幂等回执、补报回执、call 账本。
// 它们必须在**同一个 SQLite 事务**里落地——任何一步失败就整体回滚，调用方的 ACK 只在
// 提交之后返回。分开写会留下「消息进了、回执没进」的窗口：重放时同一条补报再落一条
// 消息，回执却指向旧消息，幂等承诺当场失效（冲突载荷同理：先写消息再判冲突，等于
// 用一个错误 ACK 换一行脏数据）。
//
// 判定顺序（规则来自 S-001 §3.0 规则 3 / 规则 6；补报层按批 B §4.4 完整身份）：
//  1. 普通 store（Report == nil）：(work, client_item_id) 命中且同 hash、且已带 item_id
//     → 重放，回既有回执；
//     补报（Report != nil）：第一层命中只作线索（hash 异 → conflict；item 非空 → 继续；
//     item 空 → fillPlaceholder 继续），不得早退成功；
//  2. (work, source_service, report_id) 命中且档位、原始字段、原始 Data 与签名逐项全同
//     → 重放，回既有回执——**换 client_item_id 也算重放**：补报身份是 report_id，不是前端键；
//     任一项不同、或补报层无同键而第一层已有非空 item、或两表 item 不一致 → conflict；
//  3. 同 (work, source_service, call_id, report_seq) 被别的 report_id 占了 → conflict，
//     且必须在写任何消息之前判出来；
//  4. 载荷不同（同键不同 hash）→ conflict，不写任何东西；
//  5. 以上都不命中 → 取号、写消息、写回执、按补报推进 call 账本，一次提交。
//     补报带 SkipLedger=true 时只写消息与回执，calls 行保持原值（账本词汇外的
//     进展类补报仍要能被模型看到，但不写半真半假的状态）。
//
// seq 只由 seq_counters 在本事务内分配（S-001 §4.7）：调用方传来的序号不参与落库，
// 否则两个写入方可以约定同一个号。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrPayloadConflict 表示同一个幂等键已经用**不同**的载荷落过库。
//
// 这不是可重试的竞态，而是调用方两次说了不一样的话（S-001 §3.0 规则 3、§6.2）：
// 同 client_item_id 不同载荷 / 同 report_id 不同载荷 / 同 (call_id, report_seq) 换了
// report_id 都归到这里，交人工处置。
var ErrPayloadConflict = errors.New("幂等键已存在但载荷不同")

// V2ReportInput 是一次补报的入账元数据（protocol.StoreReport 的持久化形态）。
//
// Phase / Final / Data 都要落库：它们是 call 账本的唯一驱动依据，只在 hash 里出现
// 等于没记住——对账和展示都读不回来。Payload 的 hash 由调用方算好传入（V2RecordInput）。
type V2ReportInput struct {
	// WakePolicy 取自调用行。普通 store 入账留空，不创建唤醒触发。
	WakePolicy    string
	SourceService string // 发起补报的 owner 服务名，必须等于 call 的 service
	ReportID      string // 补报幂等键
	ReportSeq     int64  // 同一次调用的补报序号，从 1 开始
	CallID        string // call_open 分配的 call_id
	Phase         string // accepted / approved / done / failed / timeout / cancelled / outcome_unknown
	Final         bool   // 终态报告才为 true
	Data          []byte // owner 自定的结构化补充，原样透传
	// RemoteItemID 是 owner 的受理句柄（R-030 加法字段）：只在首次非空时回填
	// calls.remote_item_id；空值忽略，与既有值不同则保留既有值（见 V2RecordResult）。
	RemoteItemID string
	// SkipLedger 表示这条补报只入消息与 report_receipts，不驱动 call 账本：
	// 用于 phase 不在账本词汇内的进展类补报（如 progress），以及 phase/final 不自洽的
	// 补报。此时 Phase 原样落库（不翻译），calls 行（observe / exec / phase /
	// remote_item_id / result_ref）一个字段都不动。零值 = 走账本，与既有路径一致。
	SkipLedger bool

	// 以下为批 B 加法字段（S-01～S-09）：补报的档位、原始值与签名/目击快照。
	// Provenance 为空表示直调存储的旧调用，按低档 unsigned_self_report 落库并补齐
	// 可由现有字段推导的原始值；显式 signed_verified 必须给全签名组合。
	Provenance         string
	SourceKind         string
	RawPhase           string // 发送方原始相位，trim/小写/映射前的精确值
	RawItemID          string // 报告原始 ItemID 精确值（不 trim），落 report_receipts.remote_item_id
	RawTextSHA256      string // 完整原始正文哈希（截断前）
	SigAlg             string
	Sig                []byte // 原始 64 字节签名，原样落库
	SignerKeyFP        string
	InboundWitnessJSON string // 当次入站章的只读快照 JSON
}

// V2RecordInput 是一次 v2 store 请求的全部事实。
type V2RecordInput struct {
	UserWake       bool
	UserCap        string
	ConversationID string
	Role           string
	Kind           string
	Content        string
	Meta           string
	TaskID         string
	WorkID         string
	Visibility     string
	ClientItemID   string // 空 = 不走前端幂等键（只走补报或纯追加）
	PayloadHash    string // sha256(JCS(载荷))，store 与 report 回执共用
	Report         *V2ReportInput
}

// V2RecordResult 是落库回执。Deduped=true 表示本次没有新行，ItemID / Seq 是既有那条。
//
// RemoteMismatch=true 表示补报带的 remote_item_id 与 calls 已回填的句柄不同（或该句柄
// 已被同一 service/work 的另一条 call 占用）：账本保留首个句柄，补报本身照常入账。
// 这是给调用方记日志的可见标记，不是失败——回滚补报会让账本丢掉一条真实进展。
type V2RecordResult struct {
	Ledgered       bool // 重放时复用原回执与账本的关联。
	NotifyAgent    bool // 本事务已登记触发，提交成功后才能通知。
	Correction     bool // 一次性调用已有最终观察。本次仅更新账本，不重复触发或推送实况。
	ItemID         string
	Seq            int64
	Deduped        bool
	RemoteMismatch bool
}

// RecordV2Atomic 在一个事务里完成「幂等判定 + 落消息 + 落回执 + 推进 call + 按需登记触发」。
//
// 错误语义（调用方据此翻错误码）：
//   - ErrPayloadConflict：幂等键冲突（同键不同载荷，或换 report_id 抢占 report_seq）；
//   - ErrCallNotFound：补报引用了本地账本里没有的 call；
//   - ErrCallConflict：补报与 call 账本对不上（work / service 不符，或状态机不允许该转移）；
//   - 其余：数据库错误。
//
// 任何错误都不留下部分写入。
func (s *Store) RecordV2Atomic(ctx context.Context, in V2RecordInput) (V2RecordResult, error) {
	work := strings.TrimSpace(in.WorkID)
	conv := strings.TrimSpace(in.ConversationID)
	if work == "" {
		return V2RecordResult{}, errors.New("RecordV2Atomic: work 必填")
	}
	if conv == "" {
		return V2RecordResult{}, errors.New("RecordV2Atomic: conversation_id 必填")
	}
	if in.ClientItemID != "" || in.Report != nil {
		if strings.TrimSpace(in.PayloadHash) == "" {
			return V2RecordResult{}, errors.New("RecordV2Atomic: 走幂等路径时 payload_hash 必填")
		}
	}
	var reportNorm normalizedReportInput
	if in.Report != nil {
		if err := checkReportShape(in.Report); err != nil {
			return V2RecordResult{}, err
		}
		norm, err := normalizeReportInput(work, in.Content, in.Report)
		if err != nil {
			return V2RecordResult{}, err
		}
		reportNorm = norm
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return V2RecordResult{}, fmt.Errorf("开始 v2 落库事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 1) 第一层 (work, client_item_id)。
	//    普通 store（Report == nil）保持原语义：同 hash 且已有 item 直接重放。
	//    补报（Report != nil）第一层不得以同 hash 早退成功：已有 item 只是别名/一致性线索，
	//    必须继续进入补报层按完整身份判定（§4.4 / H2）。
	var fillPlaceholder bool
	var storeAliasItem string
	if in.ClientItemID != "" {
		var storedHash, storedItem string
		err := tx.QueryRowContext(ctx,
			`SELECT payload_hash, item_id FROM store_receipts WHERE work = ? AND client_item_id = ?`,
			work, in.ClientItemID).Scan(&storedHash, &storedItem)
		switch {
		case err == nil:
			if storedHash != in.PayloadHash {
				return V2RecordResult{}, ErrPayloadConflict
			}
			if in.Report == nil && storedItem != "" {
				seq, err := seqOfItem(ctx, tx, storedItem)
				if err != nil {
					return V2RecordResult{}, err
				}
				if err := tx.Commit(); err != nil {
					return V2RecordResult{}, fmt.Errorf("提交 store 重放回执: %w", err)
				}
				return V2RecordResult{ItemID: storedItem, Seq: seq, Deduped: true}, nil
			}
			if storedItem != "" {
				storeAliasItem = storedItem
			} else {
				fillPlaceholder = true
			}
		case !errors.Is(err, sql.ErrNoRows):
			return V2RecordResult{}, fmt.Errorf("查询 store 幂等记录: %w", err)
		}
	}

	// 2) 补报层 (work, source_service, report_id)：完整身份比较通过才重放原回执。
	//    report_seq 被别的 report_id 占用要在写消息之前判出来（规则 3）。
	if in.Report != nil {
		stored, found, err := getReportReceiptTx(ctx, tx, work, in.Report.SourceService, in.Report.ReportID)
		if err != nil {
			return V2RecordResult{}, fmt.Errorf("查询补报幂等记录: %w", err)
		}
		if found {
			if storeAliasItem != "" && storeAliasItem != stored.ItemID {
				return V2RecordResult{}, ErrPayloadConflict
			}
			if !sameReportIdentity(stored, work, in.Report.SourceService, in.Report.ReportID, in.PayloadHash, in.Report, reportNorm) {
				return V2RecordResult{}, ErrPayloadConflict
			}
			if fillPlaceholder {
				if _, err := tx.ExecContext(ctx,
					`UPDATE store_receipts SET item_id = ? WHERE work = ? AND client_item_id = ? AND item_id = ''`,
					stored.ItemID, work, in.ClientItemID); err != nil {
					return V2RecordResult{}, fmt.Errorf("回填 store 幂等记录的 item_id: %w", err)
				}
			}
			// 新增映射的终态按当前结果引用回答。仅存消息或已被更正时，不误报为当前结果。
			linked := !in.Report.SkipLedger
			if in.Report.Final && (in.Report.Phase == CallReasonOutcomeUnknown ||
				strings.EqualFold(strings.TrimSpace(in.Report.RawPhase), "completed")) {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM calls WHERE work=? AND id=? AND result_ref=?)`,
					work, in.Report.CallID, stored.ItemID).Scan(&linked); err != nil {
					return V2RecordResult{}, fmt.Errorf("核对已存观察: %w", err)
				}
			}
			seq, err := seqOfItem(ctx, tx, stored.ItemID)
			if err != nil {
				return V2RecordResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return V2RecordResult{}, fmt.Errorf("提交补报重放回执: %w", err)
			}
			return V2RecordResult{ItemID: stored.ItemID, Seq: seq, Deduped: true, Ledgered: linked}, nil
		}
		if storeAliasItem != "" {
			return V2RecordResult{}, ErrPayloadConflict
		}
		var other string
		err = tx.QueryRowContext(ctx,
			`SELECT report_id FROM report_receipts
			 WHERE work = ? AND source_service = ? AND call_id = ? AND report_seq = ?`,
			work, in.Report.SourceService, in.Report.CallID, in.Report.ReportSeq).Scan(&other)
		if err == nil {
			// 查到了却是另一个 report_id：换 ID 重放同一个 (call_id, report_seq)。
			return V2RecordResult{}, ErrPayloadConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return V2RecordResult{}, fmt.Errorf("检查补报 report_seq 占用: %w", err)
		}
	}

	// 3) 落消息（会话内连续相同的 user/assistant 仍按老规则去重，回执指向保留那条；
	//    去重命中不取号，否则白烧一个序号）。
	itemID, seqOut, dedupedMsg, err := insertMessageV2(ctx, tx, in)
	if err != nil {
		return V2RecordResult{}, err
	}
	// 真正新写一条时才推会话活跃时间；去重命中不推（没有新事实）。
	if !dedupedMsg {
		if err := touchConversationVia(ctx, tx, conv, time.Now()); err != nil {
			return V2RecordResult{}, fmt.Errorf("刷新会话 %s 的活跃时间: %w", conv, err)
		}
	}

	// 4) 落回执（与消息同一事务，所以不会再出现「有回执没消息」或反之）。
	res := V2RecordResult{ItemID: itemID, Seq: seqOut, Deduped: dedupedMsg, Ledgered: in.Report != nil && !in.Report.SkipLedger}
	if in.ClientItemID != "" {
		if fillPlaceholder {
			if _, err := tx.ExecContext(ctx,
				`UPDATE store_receipts SET item_id = ? WHERE work = ? AND client_item_id = ? AND item_id = ''`,
				itemID, work, in.ClientItemID); err != nil {
				return V2RecordResult{}, fmt.Errorf("回填 store 幂等记录的 item_id: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO store_receipts(work, client_item_id, payload_hash, item_id, created_at) VALUES(?,?,?,?,?)`,
				work, in.ClientItemID, in.PayloadHash, itemID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				return V2RecordResult{}, fmt.Errorf("写入 store 幂等记录: %w", mapReceiptConflict(err))
			}
		}
	}
	if in.Report != nil {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO report_receipts(work, source_service, report_id, payload_hash, item_id,
			   call_id, report_seq, phase, final, data, created_at,
			   provenance, source_kind, raw_phase, remote_item_id, raw_text_sha256,
			   sig_alg, sig, signer_key_fp, inbound_witness_json)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			work, in.Report.SourceService, in.Report.ReportID, in.PayloadHash, itemID,
			in.Report.CallID, in.Report.ReportSeq, in.Report.Phase, btoi(in.Report.Final),
			reportDataArg(in.Report.Data), time.Now().UTC().Format(time.RFC3339Nano),
			reportNorm.Provenance, reportNorm.SourceKind, reportNorm.RawPhase, reportNorm.RawItemID,
			reportNorm.RawTextSHA256, reportNorm.SigAlg, reportSigArg(reportNorm.Sig),
			reportNorm.SignerKeyFP, reportNorm.InboundWitnessJSON); err != nil {
			return V2RecordResult{}, fmt.Errorf("写入补报幂等记录: %w", mapReceiptConflict(err))
		}
		if !in.Report.SkipLedger {
			if err := applyReportToCall(ctx, tx, work, in.Report, &res, reportNorm.Provenance); err != nil {
				return V2RecordResult{}, err
			}
		}
		if in.Report.WakePolicy != "" && !dedupedMsg && !res.Correction {
			res.NotifyAgent, err = prepareWake(ctx, tx, work, "report", itemID, in.Report.WakePolicy)
			if err != nil {
				return V2RecordResult{}, err
			}
		}
		// SkipLedger：消息与回执已落，calls 行保持原值。进展类补报（progress 等）
		// 不是账本事实，不能借它把调用推进成 accepted / 终态，也不回填受理句柄。
		if err := verifyStoredReportProvenance(ctx, tx, work, in.Report.SourceService, in.Report.ReportID, reportNorm.Provenance); err != nil {
			return V2RecordResult{}, err
		}
		// 批 B F15：已签真实终态回执与既有判断的修订同事务；修订失败则整笔回滚。
		if err := reviseJudgmentForSignedReportVia(ctx, tx, work, in.Report, reportNorm.Provenance, time.Now().UTC()); err != nil {
			return V2RecordResult{}, err
		}
	}
	if !dedupedMsg {
		// 只在新消息入账时刷新授权，重放不得覆盖较新的令牌。
		if err := setWorkCapTokenVia(ctx, tx, work, in.UserCap); err != nil {
			return V2RecordResult{}, err
		}
		if in.UserWake {
			res.NotifyAgent, err = prepareWake(ctx, tx, work, "user", itemID, "")
			if err != nil {
				return V2RecordResult{}, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return V2RecordResult{}, fmt.Errorf("提交 v2 落库: %w", err)
	}
	return res, nil
}

// checkReportShape 校验补报的最小自洽性（词汇表见 S-001 §3.9）。
// SkipLedger=true 的补报不翻译 phase、也不驱动状态机：词汇与 final 的自洽性归 owner
// （进展类 phase 如 progress 本来就不在账本词汇里），这里只校验幂等键。
func checkReportShape(r *V2ReportInput) error {
	if strings.TrimSpace(r.SourceService) == "" || strings.TrimSpace(r.ReportID) == "" || strings.TrimSpace(r.CallID) == "" {
		return errors.New("RecordV2Atomic: 补报 source_service / report_id / call_id 必填")
	}
	if r.ReportSeq <= 0 {
		return fmt.Errorf("RecordV2Atomic: 补报 report_seq 必须从 1 开始，收到 %d", r.ReportSeq)
	}
	if r.SkipLedger {
		return nil
	}
	switch r.Phase {
	case "accepted", "approved":
		if r.Final {
			return fmt.Errorf("RecordV2Atomic: 补报 phase=%s 不能同时 final=true", r.Phase)
		}
	case "done", "failed", "timeout", "cancelled", CallReasonOutcomeUnknown:
		if !r.Final {
			return fmt.Errorf("RecordV2Atomic: 补报 phase=%s 必须 final=true", r.Phase)
		}
	default:
		return fmt.Errorf("RecordV2Atomic: 补报 phase %q 非法（accepted|approved|done|failed|timeout|cancelled|outcome_unknown）", r.Phase)
	}
	return nil
}

// seqOfItem 取既有回执指向消息的会话内 seq（重放路径必须回原值，不能回本次请求的号）。
func seqOfItem(ctx context.Context, tx *sql.Tx, itemID string) (int64, error) {
	id, err := strconv.ParseInt(itemID, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("RecordV2Atomic: 回执里的 item_id %q 不是消息 id: %w", itemID, err)
	}
	var seq int64
	err = tx.QueryRowContext(ctx, `SELECT seq FROM messages WHERE id = ?`, id).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: 幂等回执指向的消息 %s 不存在", ErrPayloadConflict, itemID)
	}
	if err != nil {
		return 0, fmt.Errorf("读取既有回执的消息 seq: %w", err)
	}
	return seq, nil
}

// insertMessageV2 在事务里落一条 v2 消息并返回回执。
//
// 与老 Record 路径的差别只有两点：显式写 work_id / visibility，且 seq **恒由
// seq_counters 分配**（调用方传来的序号不参与，§4.7）。「连续完全相同的
// user/assistant 跳过」仍按既有语义生效，去重命中时不取号、回被保留那一条的 id / seq。
func insertMessageV2(ctx context.Context, tx *sql.Tx, in V2RecordInput) (string, int64, bool, error) {
	kind := in.Kind
	if kind == "" {
		kind = kindOfRole(in.Role)
	}
	if kind == "user" || kind == "assistant" {
		var (
			lastID  int64
			lastSeq int64
			r, c, k string
		)
		err := tx.QueryRowContext(ctx,
			`SELECT id, seq, role, content, kind FROM messages
			 WHERE conversation_id=? AND kind IN ('', 'user', 'assistant')
			 ORDER BY seq DESC, id DESC LIMIT 1`,
			in.ConversationID,
		).Scan(&lastID, &lastSeq, &r, &c, &k)
		if err == nil && r == in.Role && c == in.Content && (k == kind || k == "") {
			return strconv.FormatInt(lastID, 10), lastSeq, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", 0, false, err
		}
	}
	seq, err := allocSeqVia(ctx, tx, in.ConversationID)
	if err != nil {
		return "", 0, false, err
	}
	// 未标注的 visibility 归一为 "work"：与老路径 recordVia 的默认一致（INV-14）。
	visibility := in.Visibility
	if visibility == "" {
		visibility = "work"
	}
	var id int64
	err = tx.QueryRowContext(ctx,
		`INSERT INTO messages(conversation_id, role, content, kind, meta, seq, created_at, task_id, work_id, visibility)
		 VALUES(?,?,?,?,?,?,?,?,?,?) RETURNING id`,
		in.ConversationID, in.Role, in.Content, kind, in.Meta, seq,
		time.Now().Format(time.RFC3339Nano), in.TaskID, in.WorkID, visibility,
	).Scan(&id)
	if err != nil {
		return "", 0, false, err
	}
	return strconv.FormatInt(id, 10), seq, false, nil
}

// loadCallForReport 仅读取补报所需的归属、两维状态、模式、原因与已回填的
// owner 受理句柄（补报入账前核对用）。remote_item_id 为空表示 owner 尚未受理 / 句柄未回填。
func loadCallForReport(ctx context.Context, tx *sql.Tx, callID string) (CallRow, error) {
	var c CallRow
	err := tx.QueryRowContext(ctx,
		`SELECT work, service, observe_state, exec_state, COALESCE(remote_item_id, ''), sync, mode, reason, result_ref
		   FROM calls WHERE id = ?`,
		callID).Scan(&c.Work, &c.Service, &c.Observe, &c.Exec, &c.RemoteItemID, &c.Sync, &c.Mode, &c.Reason, &c.ResultRef)
	if errors.Is(err, sql.ErrNoRows) {
		return CallRow{}, fmt.Errorf("%w: %s", ErrCallNotFound, callID)
	}
	if err != nil {
		return CallRow{}, fmt.Errorf("读取 call %s: %w", callID, err)
	}
	return c, nil
}

// applyReportToCall 按补报的 phase 推进 call 账本（S-001 §5.1 两维状态机）。
//
//   - accepted / approved：owner 已受理 / 审批通过，只是「结果还没来」——
//     推进 exec=running、observe 回 waiting，**不写终态 phase**；
//   - done / failed / timeout / cancelled：终态报告，exec 落对应值、phase 落报告值、
//     observe=closed，result_ref 指向刚落库的消息（结果先落库、同一事务里关闭）。
//   - paused 是临时控制态：只有经准入验签的 provenance=signed_verified final
//     终态报告（done / failed / timeout / cancelled）是执行已恢复并收口的权威证据，
//     先经合法跳 paused→running 再走终态；未签/unsigned_self_report、进度和仅
//     accepted/approved 的报告不能关闭 paused，转移表不放宽。
//   - outcome_unknown：仅关闭本地观察，执行维保留为 unknown，关联最终观察消息。
//
// 补报若带 remote_item_id（R-030），在本事务里首次回填 calls.remote_item_id：
// 空值忽略、同值幂等；已有值与新值不同（或句柄已被同 service/work 的另一条 call
// 占用）时**保留原值**并把 RemoteMismatch 置真，由上层记日志——补报本身照常入账，
// 不因为一个句柄对不上就丢掉真实进展。
//
// 非法转移一律 ErrCallConflict，整笔回滚：补报不能让已取消的调用「复活成完成」。
func applyReportToCall(ctx context.Context, tx *sql.Tx, work string, r *V2ReportInput, res *V2RecordResult, provenance string) error {
	c, err := loadCallForReport(ctx, tx, r.CallID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(c.Work) != work {
		return fmt.Errorf("%w: call %s 属于 work %s，补报却按 work %s 入账",
			ErrCallConflict, r.CallID, c.Work, work)
	}
	if strings.TrimSpace(c.Service) != strings.TrimSpace(r.SourceService) {
		// M2 S1c-1：同步调用（sync=true）允许该 work 的 agent 补报——agent 身份
		// 从 works 行取（账本事实），不信补报自报；异步调用仍只认受理方工具。
		allowed := false
		if c.Sync {
			var agentID string
			if err := tx.QueryRowContext(ctx, `SELECT agent_id FROM works WHERE id = ?`, work).Scan(&agentID); err != nil {
				return fmt.Errorf("读取 work %s 的 agent: %w", work, err)
			}
			allowed = strings.TrimSpace(agentID) == strings.TrimSpace(r.SourceService)
		}
		if !allowed {
			return fmt.Errorf("%w: call %s 的 owner 是 %s，补报却来自 %s",
				ErrCallConflict, r.CallID, c.Service, r.SourceService)
		}
	}
	res.RemoteMismatch, err = applyRemoteItem(ctx, tx, r.CallID, r.RemoteItemID, c.RemoteItemID)
	if err != nil {
		return err
	}

	// 只有一次性异步调用需要补齐取消后的最终观察。普通进展沿用原有句柄回填规则。
	onceAsync := c.Mode == CallModeOnce && !c.Sync
	correcting := onceAsync && c.Observe == CallObserveClosed && c.Exec == CallExecUnknown &&
		(c.Reason == "cancel_unconfirmed" || c.Reason == "cancelled_local" || c.Reason == "remote_may_continue" || c.Reason == CallReasonOutcomeUnknown)
	if onceAsync && r.Final {
		if err := checkControlReport(ctx, tx, c, r, provenance, res.RemoteMismatch, correcting); err != nil {
			return err
		}
	}

	observe, exec := c.Observe, c.Exec
	toObserve, toExec := observe, exec
	reason := ""
	toPhase := "" // 只有终态报告才把 result_ref 指向本次消息
	if exec == CallExecCreated {
		// created 是「本地意图、派发未确认」。owner 自己的补报（来源服务已核对一致）
		// 就是「已受理」的证据，按 S-001 §3.0.2 对账表第二行「owner 回答已受理 →
		// 按真实状态更新」先把它推进到 running，再走结果入账的常规转移。
		// 状态机本身没有放宽：SetCallState 仍然拒绝 created → 终态，
		// 少这一跳的话，任何「owner 第一次报告就是终态」的补报都会被误判成非法。
		if !canExec(CallExecCreated, CallExecRunning) {
			return fmt.Errorf("%w: call %s exec %s → %s", ErrCallConflict, r.CallID, exec, CallExecRunning)
		}
		exec = CallExecRunning
	}
	if exec == CallExecPaused && r.Final &&
		(r.Phase == "done" || r.Phase == "failed" || r.Phase == "timeout" || r.Phase == "cancelled") {
		if provenance != ProvenanceSignedVerified {
			return fmt.Errorf("%w: call %s 的 paused 只能由已签 final 终态报告收口（收到 provenance=%q phase=%s）",
				ErrCallConflict, r.CallID, provenance, r.Phase)
		}
		if !canExec(CallExecPaused, CallExecRunning) {
			return fmt.Errorf("%w: call %s exec %s → %s", ErrCallConflict, r.CallID, exec, CallExecRunning)
		}
		exec = CallExecRunning
	}
	switch r.Phase {
	case "accepted", "approved":
		toObserve, toExec = CallObserveWaiting, CallExecRunning
	case "done":
		toObserve, toExec, toPhase = CallObserveClosed, CallExecDone, CallPhaseDone
	case "failed":
		toObserve, toExec, toPhase = CallObserveClosed, CallExecFailed, CallPhaseFailed
	case "timeout":
		toObserve, toExec, toPhase = CallObserveClosed, CallExecFailed, CallPhaseTimeout
	case "cancelled":
		toObserve, toExec, toPhase = CallObserveClosed, CallExecCancelled, CallPhaseCancelled
	case CallReasonOutcomeUnknown:
		// 只补一次尚未收到的最终观察。完成补报仍可在之后纠正结果，但不能再唤醒。
		missingObservation := correcting && c.Reason == "cancel_unconfirmed" && c.ResultRef == "" && c.RemoteItemID != ""
		if c.Mode != CallModeOnce || c.Sync || (observe == CallObserveClosed && !missingObservation) ||
			(exec != CallExecRunning && exec != CallExecUnknown) {
			return fmt.Errorf("%w: call %s 不能以结果未知结束当前观察", ErrCallConflict, r.CallID)
		}
		toObserve, toExec, toPhase = CallObserveClosed, CallExecUnknown, CallPhaseUnknown
		reason = CallReasonOutcomeUnknown
	default:
		return fmt.Errorf("%w: 补报 phase %q 不驱动 call 账本", ErrCallConflict, r.Phase)
	}
	if !canObserve(observe, toObserve) {
		return fmt.Errorf("%w: call %s observe %s → %s", ErrCallConflict, r.CallID, observe, toObserve)
	}
	if !canExec(exec, toExec) {
		return fmt.Errorf("%w: call %s exec %s → %s", ErrCallConflict, r.CallID, exec, toExec)
	}

	now := callTimestamp()
	if toPhase == "" {
		// 受理或审批回执已证明执行端认识该调用。只撤销过期判断，保留控制原因和历史记录。
		if _, err := tx.ExecContext(ctx,
			`UPDATE calls SET observe_state = ?, exec_state = ?, phase = NULLIF(phase, ?),
			 reason = CASE WHEN reason IN (?, ?) THEN '' ELSE reason END, updated_at = ? WHERE id = ?`,
			toObserve, toExec, CallPhaseOrphaned, CallPhaseOrphaned, CallReasonDispatchUnconfirmed, now, r.CallID); err != nil {
			return fmt.Errorf("推进 call %s（%s）: %w", r.CallID, r.Phase, err)
		}
		return nil
	}
	// 已有最终观察时只更新账本。若等待到期已经触发判断，补齐已知状态的正文
	// 或再次报告结果未知均不重复唤醒。活跃工作仍可接收首次确定的执行结果。
	if c.Mode == CallModeOnce && !c.Sync {
		res.Correction = c.ResultRef != ""
		if !res.Correction && (c.Reason == CallReasonReportPending || reason == CallReasonOutcomeUnknown) {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM local_judgments
				WHERE work=? AND call_id=? AND kind=?)`, work, r.CallID, JudgmentKindWaitExpired).Scan(&res.Correction); err != nil {
				return fmt.Errorf("核对先前的等待判断: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE calls SET observe_state = ?, exec_state = ?, phase = ?, reason = ?, result_ref = ?, updated_at = ?,
		   remote_may_continue = CASE WHEN ? THEN 1 WHEN ? THEN 0 ELSE remote_may_continue END
		 WHERE id = ?`,
		toObserve, toExec, toPhase, reason, res.ItemID, now, reason == CallReasonOutcomeUnknown,
		correcting || c.Reason == CallReasonOutcomeUnknown, r.CallID); err != nil {
		return fmt.Errorf("关闭 call %s（%s）: %w", r.CallID, r.Phase, err)
	}
	return nil
}

// checkControlReport 保护发出取消到确定结果归档的整个时段。原始句柄参与签名，不能去掉空白后再匹配。
// 允许确定终报首次回填尚未绑定的句柄，结果未知的补报则必须已有关联。
func checkControlReport(ctx context.Context, tx *sql.Tx, c CallRow, r *V2ReportInput, provenance string, mismatch, correcting bool) error {
	if provenance == ProvenanceSignedVerified && r.SourceKind == SourceKindOwnerTool && !mismatch &&
		r.RawItemID != "" && strings.TrimSpace(r.RawItemID) == r.RawItemID && r.RawItemID == r.RemoteItemID &&
		(r.RawItemID == c.RemoteItemID || (c.RemoteItemID == "" && r.Phase != CallReasonOutcomeUnknown)) {
		return nil
	}
	// 仅在证据不足时额外检查是否已有取消，普通补报仍按 R-030 处理。
	if !correcting {
		var issued bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM call_controls
			WHERE work = ? AND call_id = ? AND op = 'cancel')`, c.Work, r.CallID).Scan(&issued); err != nil {
			return err
		}
		if !issued {
			return nil
		}
	}
	return fmt.Errorf("%w: call %s 的后续结果需要原执行端和匹配句柄的已签终报", ErrCallConflict, r.CallID)
}

// applyRemoteItem 首次回填 owner 受理句柄（R-030）。返回 mismatch=true 表示
// 补报带来的句柄与账本里已有的值不一致（或撞上同 service/work 的另一条 call）：
// 保留账本原值，不覆盖；补报本身不因此失败。
func applyRemoteItem(ctx context.Context, tx *sql.Tx, callID, provided, stored string) (bool, error) {
	provided = strings.TrimSpace(provided)
	stored = strings.TrimSpace(stored)
	switch {
	case provided == "":
		return false, nil
	case stored == provided:
		return false, nil
	case stored != "":
		// 已经有了另一个句柄：账本只认首次回填，差异交给上层记日志。
		return true, nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE calls SET remote_item_id = ? WHERE id = ? AND (remote_item_id IS NULL OR remote_item_id = '')`,
		provided, callID)
	if err != nil {
		if isUniqueViolation(err) {
			// 句柄已被同一 (service, work) 的另一条 call 占用（部分唯一索引）：
			// 不覆盖、不换绑，标记差异；补报仍按 phase 推进本条 call。
			return true, nil
		}
		return false, fmt.Errorf("回填 call %s 的 remote_item_id: %w", callID, err)
	}
	return false, nil
}

// reportDataArg 把空的补报 data 落成 NULL（区分「没有补充」与「补充是空 msgpack」）。
func reportDataArg(data []byte) any {
	if len(data) == 0 {
		return nil
	}
	return data
}

// mapReceiptConflict 把回执表上的唯一约束错误翻成幂等冲突：
// 走到这里说明同一事务内的判定与写入之间被别的写入方插队（SQLite 单写者下几乎不可能，
// 但约束是真的，不能当 internal 糊过去）。
func mapReceiptConflict(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return ErrPayloadConflict
	}
	return err
}
