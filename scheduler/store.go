package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// claimedRun 是一次认领成功后的内部描述。
//
// 对 handler 只暴露 LeaseClaim 三元组 (RunID, Attempt, WorkerID)；TaskKey 与
// ScheduledFor 只用于日志/路由，不属于 fencing 凭证。
type claimedRun struct {
	Claim        LeaseClaim
	TaskKey      string
	ScheduledFor time.Time
}

// takeoverOutcome 是一次"处理过期 running 行"的结果，三选一：
//   - Claim != nil：接管成功（attempt+1），调用方应执行该 claim 的 handler；
//   - Terminalized：过期行被直接标 failed（attempt 用尽或槽超过 5m），不执行业务；
//   - 全零值：没有过期行（或锁后重判不再满足过期条件）。
type takeoverOutcome struct {
	Claim         *claimedRun
	Terminalized  bool
	TerminalError string
	RunID         string
	TaskKey       string
}

// 过期接管直接终态化时写入 error 列的固定原因（设计冻结值）。
const (
	TakeoverErrorMaxAttempts = "max_attempts"
	TakeoverErrorSlotTooOld  = "slot_too_old"
)

// runStore 是调度循环依赖的最小持久化面。
//
// 生产实现是 pgStore（原生 SQL、PostgreSQL clock_timestamp()）；单测可用 fake store
// 验证循环编排与状态机，但 fake 不能替代 PG 集成测试对真实 SQL 语义（行锁、事务、
// clock_timestamp()）的验证。
type runStore interface {
	// ClaimSlot 尝试认领 taskKey 的当前周期槽。返回 nil 表示槽已被其它实例认领
	// 或已终态（本轮不执行业务）。
	ClaimSlot(ctx context.Context, taskKey string, interval, lease time.Duration, workerID string) (*claimedRun, error)
	// TakeoverExpired 处理一条最早的过期 running 行：要么接管并返回 Claim，
	// 要么直接终态化（Terminalized），要么返回 nil（没有可接管的行）。
	TakeoverExpired(ctx context.Context, taskKeys []string, workerID string, lease time.Duration, maxAttempts int, maxSlotAge time.Duration) (*takeoverOutcome, error)
	// Finish 写终态：先锁 run 行、再用 clock_timestamp() 复核，通过才更新；
	// 失租/0 行/条件不符返回 ErrLeaseLost，绝不覆盖新 owner 的结果。
	Finish(ctx context.Context, claim LeaseClaim, status RunStatus, summaryJSON []byte, errMsg string) error
	// Cleanup 删除超过 retention 的终态行（只删 succeeded/failed，不动 running）。
	Cleanup(ctx context.Context, retention time.Duration) (int64, error)
}

// pgStore 是 runStore 的 PostgreSQL 实现（原生 SQL，通过 gorm 的 Raw/Rows/Exec 执行）。
type pgStore struct {
	db *gorm.DB
}

var _ runStore = (*pgStore)(nil)

// ClaimSlot 执行唯一的当前槽认领 INSERT ... ON CONFLICT DO NOTHING RETURNING。
//
// 所有时间表达式都在数据库侧：scheduled_for 由 clock_timestamp() 取整，lease_until
// = clock_timestamp() + lease，started_at = clock_timestamp()。返回 nil 表示冲突
// （别的实例已占领该槽，或该槽已终态不再认领）。
func (s *pgStore) ClaimSlot(ctx context.Context, taskKey string, interval, lease time.Duration, workerID string) (*claimedRun, error) {
	runID := uuid.NewString()
	var (
		id           string
		gotTaskKey   string
		scheduledFor time.Time
		attempt      int
		gotWorker    string
	)
	found, err := withOneRow(
		s.db.WithContext(ctx).Raw(claimSlotSQL,
			runID, taskKey, interval.Seconds(), interval.Seconds(),
			string(StatusRunning), workerID, lease.Seconds(),
		),
		func(rows *sql.Rows) error {
			return rows.Scan(&id, &gotTaskKey, &scheduledFor, &attempt, &gotWorker)
		},
	)
	if err != nil {
		return nil, fmt.Errorf("scheduler: claim slot: %w", err)
	}
	if !found {
		return nil, nil
	}
	return &claimedRun{
		Claim:        LeaseClaim{RunID: id, Attempt: attempt, WorkerID: gotWorker},
		TaskKey:      gotTaskKey,
		ScheduledFor: scheduledFor,
	}, nil
}

// TakeoverExpired 在一个短事务里处理一条最早的过期 running 行。
//
// 步骤（每一步都在同一事务里）：
//  1. SELECT ... WHERE status='running' AND lease_until < clock_timestamp()
//     AND task_key IN (...) ORDER BY lease_until LIMIT 1 FOR UPDATE SKIP LOCKED
//     —— 拿到行锁（遇到别的实例已锁的行直接跳过，不等待）。
//  2. 拿到行锁之后，第二条 SELECT 再用当前 clock_timestamp() 重判 still_expired /
//     too_old；条件不再成立就不动它（防御在等锁/重判之间发生的状态变化）。
//  3. 若 attempt >= maxAttempts → status=failed, error=max_attempts；
//     否则若 clock_timestamp()-scheduled_for > maxSlotAge → status=failed,
//     error=slot_too_old。两种都写 finished_at/duration_ms，不执行业务。
//  4. 否则 attempt+1、worker_id=当前实例、lease_until=DB now+lease、
//     started_at=DB now，finished_at/duration_ms/error 置 NULL、summary_json='{}'。
//
// 行锁 + 条件更新在同一事务提交；事务里没有任何业务调用，不会持有长事务。
func (s *pgStore) TakeoverExpired(ctx context.Context, taskKeys []string, workerID string, lease time.Duration, maxAttempts int, maxSlotAge time.Duration) (*takeoverOutcome, error) {
	if len(taskKeys) == 0 {
		return nil, nil
	}
	var outcome *takeoverOutcome
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// ── 语句 A：拿到过期 running 行的行锁（不等待被锁住的行）─────────────
		args := make([]any, 0, len(taskKeys)+1)
		args = append(args, string(StatusRunning))
		for _, k := range taskKeys {
			args = append(args, k)
		}
		var id string
		found, err := withOneRow(
			tx.Raw(takeoverSelectSQL(len(taskKeys)), args...),
			func(rows *sql.Rows) error { return rows.Scan(&id) },
		)
		if err != nil {
			return fmt.Errorf("scheduler: takeover: select expired run: %w", err)
		}
		if !found {
			return nil // 没有过期 running 行
		}

		// ── 语句 B：已经持有行锁，用当前 clock_timestamp() 重判 ──────────────
		var (
			taskKey      string
			scheduledFor time.Time
			startedAt    time.Time
			attempt      int
			status       string
			lockedWorker string
			stillExpired bool
			tooOld       bool
		)
		found, err = withOneRow(
			tx.Raw(takeoverRecheckSQL, maxSlotAge.Seconds(), id),
			func(rows *sql.Rows) error {
				return rows.Scan(&taskKey, &scheduledFor, &attempt, &status, &lockedWorker,
					&startedAt, &stillExpired, &tooOld)
			},
		)
		if err != nil {
			return fmt.Errorf("scheduler: takeover: recheck locked run: %w", err)
		}
		if !found || RunStatus(status) != StatusRunning || !stillExpired {
			// 锁后重判不成立：不接管、不执行业务、不写终态。
			return nil
		}

		// ── attempt 用尽 / 槽过旧：直接标 failed，不执行业务 ────────────────
		switch {
		case attempt >= maxAttempts:
			return markExpiredFailed(tx, id, taskKey, attempt, lockedWorker, TakeoverErrorMaxAttempts, &outcome)
		case tooOld:
			return markExpiredFailed(tx, id, taskKey, attempt, lockedWorker, TakeoverErrorSlotTooOld, &outcome)
		}

		// ── 接管：attempt+1 并重置本次 attempt 的全部运行字段 ────────────────
		var (
			newAttempt   int
			newWorker    string
			gotTaskKey   string
			gotScheduled time.Time
		)
		found, err = withOneRow(
			tx.Raw(takeoverUpdateSQL,
				workerID, lease.Seconds(), id, string(StatusRunning), attempt, lockedWorker,
			),
			func(rows *sql.Rows) error {
				return rows.Scan(&newAttempt, &newWorker, &gotTaskKey, &gotScheduled)
			},
		)
		if err != nil {
			return fmt.Errorf("scheduler: takeover: claim expired run: %w", err)
		}
		if !found {
			// 行锁已持有且刚复核通过，理论上不会 0 行；按失租处理更安全。
			return fmt.Errorf("scheduler: takeover: locked run disappeared: %w", ErrLeaseLost)
		}
		outcome = &takeoverOutcome{
			Claim: &claimedRun{
				Claim:        LeaseClaim{RunID: id, Attempt: newAttempt, WorkerID: newWorker},
				TaskKey:      gotTaskKey,
				ScheduledFor: gotScheduled,
			},
			RunID:   id,
			TaskKey: gotTaskKey,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return outcome, nil
}

// markExpiredFailed 把锁定的过期 running 行标 failed（max_attempts / slot_too_old）。
//
// 行已被本事务锁定并复核；WHERE 仍带 status/attempt/worker_id 是防御性条件，
// RowsAffected != 1 视为异常（返回 ErrLeaseLost）。
func markExpiredFailed(tx *gorm.DB, id, taskKey string, attempt int, lockedWorker, reason string, outcome **takeoverOutcome) error {
	res := tx.Exec(markExpiredFailedSQL,
		string(StatusFailed), reason, id, string(StatusRunning), attempt, lockedWorker,
	)
	if res.Error != nil {
		return fmt.Errorf("scheduler: takeover: mark failed (%s): %w", reason, res.Error)
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("scheduler: takeover: mark failed (%s): affected %d rows: %w", reason, res.RowsAffected, ErrLeaseLost)
	}
	*outcome = &takeoverOutcome{
		Terminalized:  true,
		TerminalError: reason,
		RunID:         id,
		TaskKey:       taskKey,
	}
	return nil
}

// Finish 在一个短事务里写终态（succeeded / failed）。
//
// 顺序：① 仅按 id 取行锁（lockClaimRowSQL）；② 已持锁，再用 clock_timestamp()
// 复核 status='running' AND worker_id AND attempt AND lease_until > clock_timestamp()
// （checkClaimSQL）；③ 通过才按 id 更新 finished_at / duration_ms / status / error /
// summary_json。①② 不通过或 UPDATE 影响 0 行 → 返回 ErrLeaseLost，绝不覆盖新 owner。
//
// 旧 attempt 在"租约已过期、但还没被接管"时也写不进去（② 的 clock_timestamp 判定）；
// "事务在租约未过期时开始、等行锁期间到期"同样在拿到锁后的 ② 里失租（不是用 now()）。
func (s *pgStore) Finish(ctx context.Context, claim LeaseClaim, status RunStatus, summaryJSON []byte, errMsg string) error {
	if err := ValidateTransition(StatusRunning, status); err != nil {
		return err
	}
	summary := string(summaryJSON)
	if summary == "" {
		summary = "{}"
	}
	var errValue any // 成功时 SQL NULL；失败时写 error 文本
	if errMsg != "" {
		errValue = errMsg
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ok, err := lockAndVerifyClaim(tx, claim)
		if err != nil {
			return fmt.Errorf("scheduler: finish run: %w", err)
		}
		if !ok {
			return ErrLeaseLost
		}
		res := tx.Exec(finishRunSQL,
			string(status), errValue, summary, claim.RunID,
			string(StatusRunning), claim.Attempt, claim.WorkerID,
		)
		if res.Error != nil {
			return fmt.Errorf("scheduler: finish run: %w", res.Error)
		}
		if res.RowsAffected != 1 {
			return ErrLeaseLost
		}
		return nil
	})
}

// Cleanup 删除超过 retention 的终态行；running 永不被清理。
//
// 截止时间用数据库 clock_timestamp() 计算；只匹配 status IN (succeeded, failed)。
func (s *pgStore) Cleanup(ctx context.Context, retention time.Duration) (int64, error) {
	res := s.db.WithContext(ctx).Exec(cleanupTerminalSQL, cleanupTerminalArgs(retention)...)
	if res.Error != nil {
		return 0, fmt.Errorf("scheduler: cleanup terminal runs: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// cleanupTerminalArgs 返回 cleanupTerminalSQL 的绑定参数：仅 succeeded / failed 两个终态
// 加保留秒数（running 永远不会作为清理目标）。
func cleanupTerminalArgs(retention time.Duration) []any {
	return []any{string(StatusSucceeded), string(StatusFailed), retention.Seconds()}
}

// withOneRow 执行一条返回 0..1 行的语句（gorm Raw 的 Rows 模式，能拿到真实执行错误）。
//
// found=false 且 err=nil 表示 0 行（ON CONFLICT DO NOTHING / 行不存在），不是错误。
// 注意：不用 gorm 的 *sql.Row 路径——Raw 构造失败时 Row() 返回 nil 且拿不到错误。
func withOneRow(tx *gorm.DB, scan func(*sql.Rows) error) (found bool, err error) {
	rows, err := tx.Rows()
	if err != nil {
		return false, err
	}
	if rows == nil {
		return false, errors.New("scheduler: query returned nil rows")
	}
	defer func() {
		if cerr := rows.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}()
	if !rows.Next() {
		return false, rows.Err()
	}
	if err := scan(rows); err != nil {
		return false, err
	}
	return true, rows.Err()
}
