package scheduler

import "strings"

// 本文件集中定义 scheduler 用到的全部 SQL（PostgreSQL 12+）。
//
// gorm 的 Raw 使用 `?` 占位符，由 postgres dialector 绑定成 $n；不要在这里手写 $1。
//
// 两条不可退让的并发硬约束（详见 README「租约与 fencing」）：
//
//  1. 周期槽与所有租约判定/写入的"现在"一律是数据库 clock_timestamp()。
//     不能用 now()：now() 等于事务开始时刻，等行锁期间会冻结成旧值；租约在等锁期间
//     过期时，now() 仍显示"未过期"，旧执行者就会错误地通过复核。
//
//  2. 先拿行锁、后复核必须分成两条语句：
//     PostgreSQL 中投影（SELECT 列表）与 WHERE 可能在等锁前求值，单条
//     `SELECT ... WHERE lease_until > clock_timestamp() ... FOR UPDATE` 或
//     `UPDATE ... WHERE lease_until > clock_timestamp()` 都不能保证是在拿到行锁
//     之后才用当前时间复核。因此：
//       - 接管：语句 A `SELECT id ... FOR UPDATE SKIP LOCKED` 拿锁；
//               语句 B 再单独读行并用 clock_timestamp() 重判是否仍过期。
//       - fencing / 终态：语句 A 仅按 id `SELECT ... FOR UPDATE` 拿锁；
//               语句 B 再单独用 clock_timestamp() 复核 status/worker_id/attempt/lease_until。
//
// 测试（sql_test.go）锁死：运行期 SQL 不含 now()；拿锁语句不含时间/租约条件；
// 复核语句用 clock_timestamp() 且条件为 status=running、worker_id、attempt 与
// lease_until > clock_timestamp()。

const scheduledRunTable = "core_scheduled_run"

// claimSlotSQL 在当前 60s（或任务 interval）周期槽上尝试唯一认领。
//
// scheduled_for 由数据库 clock_timestamp() 向下取整到 interval 秒的整数倍
// （epoch 取整，与 date_trunc('minute', ...) 对 60s 等价），所有实例都用数据库时间，
// 本机时钟差几秒也落同一个槽。`ON CONFLICT (task_key, scheduled_for) DO NOTHING`
// 让并发实例只有一个能 RETURNING 到行；冲突方得到 0 行（不执行 handler）。
// 插入与 initial lease 在同一语句/同一事务里完成；handler 运行期间不持有长事务。
//
// 参数（gorm `?` 顺序）：
// 1 id, 2 task_key, 3 interval 秒, 4 interval 秒, 5 status, 6 worker_id, 7 lease 秒。
const claimSlotSQL = `INSERT INTO core_scheduled_run
    (id, task_key, scheduled_for, status, attempt, worker_id, lease_until, started_at, summary_json)
VALUES
    (?, ?, to_timestamp(floor(extract(epoch from clock_timestamp())::double precision / ?::double precision) * ?::double precision),
     ?, 1, ?, clock_timestamp() + make_interval(secs => ?::double precision), clock_timestamp(), '{}'::jsonb)
ON CONFLICT (task_key, scheduled_for) DO NOTHING
RETURNING id::text, task_key, scheduled_for, attempt, worker_id`

// takeoverSelectPrefix / Suffix 组成"找一条过期 running 行并锁住"的语句。
//
// 只挑本实例已注册 task_key 的过期 running 行（不会替未注册任务执行 handler），
// 按 lease_until 最早优先、LIMIT 1；FOR UPDATE SKIP LOCKED 不等待其它实例正拿着
// 的行锁。这里 WHERE 里的 clock_timestamp() 只用于筛选候选，真正的"锁后重判"在
// takeoverRecheckSQL 里再做一次。
const (
	takeoverSelectPrefix = `SELECT id::text
FROM core_scheduled_run
WHERE status = ?
  AND lease_until < clock_timestamp()
  AND task_key IN (`
	takeoverSelectSuffix = `)
ORDER BY lease_until
LIMIT 1
FOR UPDATE SKIP LOCKED`
)

// takeoverSelectSQL 拼出带 n 个 task_key 占位符的过期认领查询。
// 参数：1 status，其后 n 个 task_key。
func takeoverSelectSQL(n int) string {
	return takeoverSelectPrefix + placeholders(n) + takeoverSelectSuffix
}

// takeoverRecheckSQL 在已持有行锁后，再用当前 clock_timestamp() 重判。
//
// 语句 A 已经锁住该行；这里不再等待任何锁，所以 still_expired / too_old 两个布尔值
// 是"拿到行锁之后"用最新 clock_timestamp() 算出来的。
// 参数：1 maxSlotAge 秒，2 id。
const takeoverRecheckSQL = `SELECT task_key, scheduled_for, attempt, status, worker_id, started_at,
       (lease_until < clock_timestamp()) AS still_expired,
       (clock_timestamp() - scheduled_for > make_interval(secs => ?::double precision)) AS too_old
FROM core_scheduled_run
WHERE id = ?
FOR UPDATE`

// markExpiredFailedSQL 把过期 running 行直接标 failed（不执行业务）。
//
// 用于 attempt >= max_attempts（error=max_attempts）或
// clock_timestamp()-scheduled_for > maxSlotAge（error=slot_too_old）。
// duration_ms 用数据库时钟从本次 attempt 的 started_at 算到 now；只更新仍由锁定
// worker/attempt 持有的 running 行（行锁已持有，这里是防御性条件）。
//
// 参数：1 status(failed), 2 error, 3 id, 4 status(running), 5 attempt, 6 worker_id。
const markExpiredFailedSQL = `UPDATE core_scheduled_run
SET status = ?,
    finished_at = clock_timestamp(),
    duration_ms = (extract(epoch from (clock_timestamp() - started_at)) * 1000)::bigint,
    error = ?,
    updated_at = clock_timestamp()
WHERE id = ?
  AND status = ?
  AND attempt = ?
  AND worker_id = ?`

// takeoverUpdateSQL 接管一条仍过期、未到 attempt/年龄上限的 running 行。
//
// 重置本次 attempt 的全部运行字段：attempt+1、worker_id、lease_until=DB now+lease、
// started_at=DB now、finished_at/duration_ms/error=NULL、summary_json='{}'；
// 旧 attempt 的摘要不累计。参数：
// 1 worker_id, 2 lease 秒, 3 id, 4 status(running), 5 attempt, 6 worker_id。
const takeoverUpdateSQL = `UPDATE core_scheduled_run
SET worker_id = ?,
    lease_until = clock_timestamp() + make_interval(secs => ?::double precision),
    attempt = attempt + 1,
    started_at = clock_timestamp(),
    finished_at = NULL,
    duration_ms = NULL,
    error = NULL,
    summary_json = '{}'::jsonb,
    updated_at = clock_timestamp()
WHERE id = ?
  AND status = ?
  AND attempt = ?
  AND worker_id = ?
RETURNING attempt, worker_id, task_key, scheduled_for`

// lockClaimRowSQL 是 fencing / 终态的第一条语句：只按 id 取行锁，不带任何时间条件。
//
// 不要合并成单条带 lease_until > clock_timestamp() 的 SELECT/UPDATE：条件可能在等锁
// 之前求值，等锁期间租约过期也发现不了。拿锁之后由 checkClaimSQL 单独复核。
const lockClaimRowSQL = `SELECT id::text FROM core_scheduled_run WHERE id = ? FOR UPDATE`

// checkClaimSQL 是 fencing / 终态的第二条语句：在已持有行锁的前提下，用当前
// clock_timestamp() 复核 status='running'、worker_id、attempt 与 lease_until 未过期。
//
// 返回 true 才能继续业务写入/终态写入；false（或 0 行）一律 ErrLeaseLost。
// 参数：1 status(running), 2 worker_id, 3 attempt, 4 id。
const checkClaimSQL = `SELECT (status = ? AND worker_id = ? AND attempt = ? AND lease_until > clock_timestamp())
FROM core_scheduled_run
WHERE id = ?`

// finishRunSQL 写终态（只由持有租约的 attempt 写入）。
//
// 调用前 Finish 已在同一事务里依次执行 lockClaimRowSQL + checkClaimSQL 并通过；
// WHERE 再次带上 id/status/attempt/worker_id 是防御性双保险，RowsAffected != 1
// 一律按 ErrLeaseLost 处理，绝不覆盖新 owner 的结果。
// duration_ms 由数据库 clock_timestamp() - started_at 算（毫秒）。
// 参数：1 status, 2 error(NULL 或文本), 3 summary_json 文本, 4 id, 5 status(running),
// 6 attempt, 7 worker_id。
const finishRunSQL = `UPDATE core_scheduled_run
SET status = ?,
    finished_at = clock_timestamp(),
    duration_ms = (extract(epoch from (clock_timestamp() - started_at)) * 1000)::bigint,
    error = ?,
    summary_json = ?::jsonb,
    updated_at = clock_timestamp()
WHERE id = ?
  AND status = ?
  AND attempt = ?
  AND worker_id = ?`

// cleanupTerminalSQL 删除超过保留期的终态行；running（无论多老）一律保留。
//
// 参数：1 status(succeeded), 2 status(failed), 3 retention 秒。
const cleanupTerminalSQL = `DELETE FROM core_scheduled_run
WHERE status IN (?, ?)
  AND scheduled_for < clock_timestamp() - make_interval(secs => ?::double precision)`

// placeholders 返回 n 个以逗号分隔的 `?` 占位符（n <= 0 返回空串，调用方保证 n > 0）。
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
