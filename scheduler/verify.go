package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// ErrNotTransaction 表示 VerifyLease 拿到的不是 gorm 事务句柄（而是普通 *gorm.DB）。
//
// 这不是租约问题而是调用错误：只有事务句柄才能把行锁保持到业务写入/回滚结束；
// 传普通 *gorm.DB 时两条语句可能落在不同连接、锁在语句结束即释放，fencing 失效。
var ErrNotTransaction = errors.New("scheduler: VerifyLease requires a *gorm.DB transaction handle")

// VerifyLease 在调用方的业务事务里做执行权 fencing。
//
// 调用方必须把同一个 *gorm.DB 事务句柄传进来（db.Transaction(func(tx *gorm.DB) error {...})
// 或 db.Begin() 得到的 tx），并且按下面的顺序使用：
//
//	err := db.Transaction(func(tx *gorm.DB) error {
//	    // 1) 先取业务自己的锁（例如设备级 pg_advisory_xact_lock）
//	    // 2) 再 VerifyLease：锁 run 行并用 clock_timestamp() 复核
//	    if err := scheduler.VerifyLease(ctx, tx, claim); err != nil {
//	        return err // 失租 → 整个事务回滚，不做后续写入
//	    }
//	    // 3) 通过后才做业务写入（插入派发等）
//	    return nil
//	})
//
// 语义：先 `SELECT ... WHERE id=? FOR UPDATE` 拿到 core_scheduled_run 行锁，然后
// **另起一条语句**用数据库当前 clock_timestamp() 复核：
//
//	status = 'running' AND worker_id = ? AND attempt = ? AND lease_until > clock_timestamp()
//
// 不成立（含 0 行）返回 ErrLeaseLost；DB 错误原样包装返回（不是 ErrLeaseLost）。
//
// 关键点：复核用的是拿到行锁之后的 clock_timestamp()，不是事务开始时的 now()，也不是
// 单条 `SELECT ... WHERE lease_until > clock_timestamp() FOR UPDATE` 的提前求值。
// 所以"事务在租约未过期时开始、随后等行锁等到租约过期"也会失租——即使租约过期后
// 还没有任何实例接管这一行（接管后 attempt 变化，同样会失租）。
//
// 这是业务事务里唯一需要的 fencing 调用；它锁住 run 行直到本次事务提交/回滚。
// 持有该行锁期间，调度器的终态写入会等待本事务结束，之后再以 clock_timestamp()
// 复核并失租，不会覆盖本事务已提交的业务结果。
func VerifyLease(ctx context.Context, tx *gorm.DB, claim LeaseClaim) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if !isGormTransaction(tx) {
		return ErrNotTransaction
	}
	ok, err := lockAndVerifyClaim(tx.WithContext(ctx), claim)
	if err != nil {
		return fmt.Errorf("scheduler: verify lease: %w", err)
	}
	if !ok {
		return ErrLeaseLost
	}
	return nil
}

// isGormTransaction 判断 *gorm.DB 是否为事务句柄。
//
// gorm 在 Begin / Transaction 后把 Statement.ConnPool 换成实现了 TxCommitter 的
// *sql.Tx（PreparedStmt 模式下是 *PreparedStmtTX，也实现 TxCommitter）；普通
// *sql.DB 只有 Begin，没有 Commit/Rollback，因此不算事务。
func isGormTransaction(tx *gorm.DB) bool {
	if tx == nil || tx.Statement == nil || tx.Statement.ConnPool == nil {
		return false
	}
	switch tx.Statement.ConnPool.(type) {
	case *sql.Tx:
		return true
	case gorm.TxCommitter:
		return true
	default:
		return false
	}
}

// lockAndVerifyClaim 是 fencing 与终态写入共用的一条事务内复核序列：
//
//	① SELECT id FROM core_scheduled_run WHERE id = ? FOR UPDATE   （只按 id 拿锁）
//	② SELECT (status = ? AND worker_id = ? AND attempt = ?
//	          AND lease_until > clock_timestamp())
//	  FROM core_scheduled_run WHERE id = ?
//
// 必须分两条语句：PostgreSQL 的投影/WHERE 可能在等锁前求值；如果租约在等锁期间
// 过期，单条 SELECT 的 `clock_timestamp()` 可能还是拿锁前的旧时间（now() 更是冻结在
// 事务开始时刻）。先拿锁、再单独一条语句取 clock_timestamp()，才能保证复核发生在
// 真正持有行锁之后。
//
// 返回 (false, nil) 表示行不存在或复核不通过（调用方映射为 ErrLeaseLost）；
// 返回 error 表示数据库/驱动错误。
func lockAndVerifyClaim(tx *gorm.DB, claim LeaseClaim) (bool, error) {
	var lockedID string
	found, err := withOneRow(
		tx.Raw(lockClaimRowSQL, claim.RunID),
		func(rows *sql.Rows) error { return rows.Scan(&lockedID) },
	)
	if err != nil {
		return false, fmt.Errorf("lock run row: %w", err)
	}
	if !found {
		return false, nil
	}

	var ok bool
	found, err = withOneRow(
		tx.Raw(checkClaimSQL, string(StatusRunning), claim.WorkerID, claim.Attempt, claim.RunID),
		func(rows *sql.Rows) error { return rows.Scan(&ok) },
	)
	if err != nil {
		return false, fmt.Errorf("recheck lease: %w", err)
	}
	if !found {
		return false, nil
	}
	return ok, nil
}
