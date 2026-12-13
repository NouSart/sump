package store

// A2A 并入触发（第三步 M2 S1b）：step_open 认领时原子领取该 work 可领的 A2A 消息
// 进上下文，并把领取记录写进 step_a2a（work, trigger_kind, trigger_item, message_id）。
//
//   - ClaimA2AForStep：单事务里按 message_claim 的同一份领取规则（claimWorkMessageVia）
//     逐条领取，每条领取即写一行 step_a2a；消息租约与单步租约同长——单步租约过期时
//     消息租约也过期，可被重新领取。
//   - AckA2AForTrigger：trigger_complete 时把本次领取的消息 ack（claimed → delivered），
//     并清掉领取记录。幂等：不在 claimed 的消息只清记录，不改状态。
//   - ReleaseA2AForTrigger：对账判定单步租约过期时把本次领取的消息回队
//     （claimed → pending，清租约），并清掉对应领取记录，供下一次认领重新领取。
//     只回队**租约已过期**的 claimed 消息：消息若已被别的触发在过期后重新领取
//     （新租约未到期），不抢别人的在途消息，该条记录保留不动。
//     attempts 不回退（领取已经消耗过一次投递尝试，与 nack 回队同口径）。
//
// step_a2a 不是第二份消息真相：正文与队列状态仍只在 messages / work_messages，
// 这里只记「哪个触发领了哪些消息」，ack / 回队后即可删除。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/NouSart/sump/spv2"
)

// StepA2AMessage 是一次单步认领领到的 A2A 消息：WorkMessage + 正文消息的会话内序号
// （组装上下文时按 Seq 排序用；正文本身只存一份，BodyRef 指向 messages.id）。
type StepA2AMessage struct {
	WorkMessage
	Seq int64
}

// ClaimA2AForStep 原子领取 work 可领的全部 A2A 消息并记录到本次触发名下。
// actorID 是消息可见性过滤的消费者（work 的 agent）；lease 与单步租约同长。
// 没有可领的消息返回空切片（不是错误）。
func (s *Store) ClaimA2AForStep(ctx context.Context, work, kind, item, actorID string, lease time.Duration, now time.Time) ([]StepA2AMessage, error) {
	if work == "" || kind == "" || item == "" {
		return nil, errors.New("ClaimA2AForStep: work / kind / item 必填")
	}
	if lease <= 0 {
		return nil, fmt.Errorf("ClaimA2AForStep: 租约时长必须为正，收到 %s", lease)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开始 A2A 领取事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stamp := now.UTC().Format(time.RFC3339Nano)
	var out []StepA2AMessage
	for {
		m, err := claimWorkMessageVia(ctx, tx, work, actorID, now, lease)
		if spv2.IsCode(err, spv2.CodeNotFound) {
			break // 没有可领的了
		}
		if err != nil {
			return nil, err
		}
		// 同一触发重新认领（租约过期后）会再领到同一条消息：领取记录幂等。
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO step_a2a(work, trigger_kind, trigger_item, message_id, created_at)
			 VALUES(?,?,?,?,?) ON CONFLICT(work, trigger_kind, trigger_item, message_id) DO NOTHING`,
			work, kind, item, m.ID, stamp); err != nil {
			return nil, fmt.Errorf("记录 A2A 领取（%s/%s/%s → %s）: %w", work, kind, item, m.ID, err)
		}
		var seq int64
		if err := tx.QueryRowContext(ctx, `SELECT seq FROM messages WHERE id = ?`, m.BodyRef).Scan(&seq); err != nil {
			return nil, fmt.Errorf("读取 A2A 正文 %d 的序号: %w", m.BodyRef, err)
		}
		out = append(out, StepA2AMessage{WorkMessage: m, Seq: seq})
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交 A2A 领取: %w", err)
	}
	return out, nil
}

// AckA2AForTrigger 把本次触发领取的消息 ack（claimed → delivered）并清掉领取记录。
// 返回实际 ack 的条数；不在 claimed 的消息（已回队 / 已投递 / 已失败）只清记录、
// 不改状态——不能替别的触发或队列的既有结论收口。幂等：无记录时返回 0。
func (s *Store) AckA2AForTrigger(ctx context.Context, work, kind, item string) (int, error) {
	if work == "" || kind == "" || item == "" {
		return 0, errors.New("AckA2AForTrigger: work / kind / item 必填")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开始 A2A ack 事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ids, err := listA2AClaimsVia(ctx, tx, work, kind, item)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		res, err := tx.ExecContext(ctx,
			`UPDATE work_messages SET state = ?, lease_until = '' WHERE id = ? AND state = ?`,
			WorkMsgDelivered, id, WorkMsgClaimed)
		if err != nil {
			return 0, fmt.Errorf("ack A2A 消息 %s: %w", id, err)
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			n++
		}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM step_a2a WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		work, kind, item); err != nil {
		return 0, fmt.Errorf("清理 A2A 领取记录: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交 A2A ack: %w", err)
	}
	return n, nil
}

// ReleaseA2AForTrigger 把本次触发领取的消息回队（claimed → pending，清租约）并清掉
// 对应领取记录，供对账在单步租约过期时调用。返回实际回队的条数；attempts 不回退。
//
// 逐条判定：
//   - claimed 且租约已过期（< now）→ 回队并删记录；
//   - claimed 且租约未过期 → 不动（可能是别的触发刚重领的在途消息，不抢），记录保留；
//   - 其它状态（pending / delivered / failed）→ 只删过期记录，不改消息。
func (s *Store) ReleaseA2AForTrigger(ctx context.Context, work, kind, item string, now time.Time) (int, error) {
	if work == "" || kind == "" || item == "" {
		return 0, errors.New("ReleaseA2AForTrigger: work / kind / item 必填")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开始 A2A 回队事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ids, err := listA2AClaimsVia(ctx, tx, work, kind, item)
	if err != nil {
		return 0, err
	}
	ts := now.UTC().Format(time.RFC3339Nano)
	n := 0
	for _, id := range ids {
		res, err := tx.ExecContext(ctx,
			`UPDATE work_messages SET state = ?, lease_until = ''
			 WHERE id = ? AND state = ? AND lease_until != '' AND lease_until < ?`,
			WorkMsgPending, id, WorkMsgClaimed, ts)
		if err != nil {
			return 0, fmt.Errorf("回队 A2A 消息 %s: %w", id, err)
		}
		affected, _ := res.RowsAffected()
		if affected > 0 {
			n++
		} else {
			// 没回队：活租约的 claimed 保留记录；其它状态只清过期记录。
			var state string
			if err := tx.QueryRowContext(ctx,
				`SELECT state FROM work_messages WHERE id = ?`, id).Scan(&state); err != nil {
				return 0, fmt.Errorf("读取 A2A 消息 %s 状态: %w", id, err)
			}
			if state == WorkMsgClaimed {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM step_a2a WHERE work = ? AND trigger_kind = ? AND trigger_item = ? AND message_id = ?`,
			work, kind, item, id); err != nil {
			return 0, fmt.Errorf("清理 A2A 领取记录 %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交 A2A 回队: %w", err)
	}
	return n, nil
}

// listA2AClaimsVia 列举本次触发的领取记录（事务内读）。
func listA2AClaimsVia(ctx context.Context, tx *sql.Tx, work, kind, item string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT message_id FROM step_a2a WHERE work = ? AND trigger_kind = ? AND trigger_item = ?`,
		work, kind, item)
	if err != nil {
		return nil, fmt.Errorf("列举 A2A 领取记录: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
