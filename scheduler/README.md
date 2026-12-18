# scheduler

`yg-go` 的**轻量 DB 周期执行器**：按固定周期槽 `(task_key, scheduled_for)` 唯一认领、租约与过期接管、执行权 fencing、运行记录 `core_scheduled_run`、保留期清理。

它只解决「多实例下每周期的任务有人执行、可观测、崩溃可恢复」，不接收 cron 表达式、不做 DAG/手工重放/管理页面，不依赖 Redis 或 leader 选举，也不使用 AutoMigrate。首个且当前唯一消费者是 mutistitch 的针色定时刷新（`device.needle_color.refresh`：60s 周期、45s handler 超时、15s tick、120s 租约、attempt 上限 3、槽超过 5m 不补跑）。

- 模块路径：`github.com/ygpkg/yg-go`（go 1.27），import 路径 `github.com/ygpkg/yg-go/scheduler`
- DDL：`scheduler/ddl/postgres.sql`；Go 导出 `github.com/ygpkg/yg-go/scheduler/ddl` → `ddl.Postgres()`
- 依赖：仅 `gorm.io/gorm` + `github.com/google/uuid`（均已在 yg-go `go.mod`）；**不 import 任何 mutistitch 包**，不使用旧 `job.RegistryCronFunc`、Redis、`core_jobs`

## 目录

```
scheduler/
├── scheduler.go    公共 API：Config/New/Register/Start/Stop/Handler/LeaseClaim/RunSummary/循环/摘要/panic/timeout
├── status.go       RunStatus 状态机（running/succeeded/failed；白名单 + 迁移）
├── sql.go          全部运行期原生 SQL（PostgreSQL，clock_timestamp()；拿锁与复核分两条语句）
├── store.go        pgStore（认领/接管/终态/清理）+ runStore 接缝 + withOneRow
├── verify.go       VerifyLease(ctx, tx, claim) 与 lockAndVerifyClaim
├── clock.go        Clock 接缝（仅循环节拍/清理间隔；槽位与租约永远用 DB 时间）
├── logger.go       Logger 接缝（默认委托 yg-go logs）
├── ddl/
│   ├── postgres.sql  core_scheduled_run DDL 真源（幂等、含注释、无业务枚举 CHECK、无物理外键）
│   ├── ddl.go        //go:embed postgres.sql + func Postgres() string
│   └── ddl_test.go   embed ↔ 文件逐字一致
├── status_test.go  状态白名单与迁移矩阵穷举
├── sql_test.go     SQL 契约：clock_timestamp()、无 now()、拿锁/复核分步、占位符个数、摘要/截断
├── ddl_contract_test.go  字段/索引/注释/幂等/无 CHECK/无外键 与设计逐项对账
├── scheduler_test.go      fake store + 手动 Clock 的循环/认领/接管/panic/timeout/Stop/清理单测
├── pgstore_mock_test.go  假 database/sql 驱动 + 真实 gorm postgres dialector：pgStore 的 SQL 组装/参数/扫描（非 PG，不触网）
├── pg_test.go           真 PG 集成测试（需显式 YGG_SCHEDULER_PG_DSN；默认全部 Skip）
└── fake_store_test.go   仅测试用 fakeClock/fakeStore（不依赖数据库）
```

## 公共 API（冻结签名）

```go
import "github.com/ygpkg/yg-go/scheduler"

// 构造：DB 必填（*gorm.DB，可传 dbtools.Core()）；其余零值走默认。
s, err := scheduler.New(scheduler.Config{
    DB:       db,
    WorkerID: "", // 空 → host:pid:随机；每实例唯一即可
    // 其余可选，见下表
})

// 注册固定周期任务（task_key 唯一；interval 必须是 >=1s 的整秒；timeout > 0）
err = s.Register("device.needle_color.refresh", 60*time.Second, 45*time.Second, handler)

// 启动（非阻塞；立即 tick 一次，之后每 TickInterval tick 一次）；至少先注册一个任务
err = s.Start(ctx)

// 优雅停止（幂等；取消在途 handler 并等待终态写完；ctx 到期返回 ctx.Err()）
err = s.Stop(ctx)
```

```go
// Handler：ctx 带任务级 timeout（45s）；summary 写 summary_json；err 非 nil → failed。
type Handler func(ctx context.Context, claim LeaseClaim) (RunSummary, error)

// 执行凭证 = fencing 条件；RunID 即调度派发 params 的 schedule_run_id。
type LeaseClaim struct {
    RunID    string // core_scheduled_run.id（uuid 字符串）
    Attempt  int    // 新建=1；租约过期接管时 +1
    WorkerID string // 当前持有租约的实例（Config.WorkerID）
}

// 单轮业务统计，原样序列化为 summary_json。键名由业务方决定，调度器不解释：
// scanned / due / enqueued / reused / error / skipped（如 skipped: "disabled" 或按原因计数）…
// nil 或空 map → "{}"；失败时也写 summary。
type RunSummary map[string]any
```

### Fencing：在业务事务里调用 `VerifyLease`

```go
// 必须在调用方的同一个业务事务里调用；tx 必须是 *gorm.DB 的事务句柄。
func VerifyLease(ctx context.Context, tx *gorm.DB, claim LeaseClaim) error

// 失租（行不存在 / 已终态 / worker_id 或 attempt 不符 / lease_until 已过期）→ ErrLeaseLost
// DB 错误 → 包装后的普通错误（不是 ErrLeaseLost）；传普通 *gorm.DB / nil → ErrNotTransaction
```

推荐用法（锁序：**先设备 advisory lock，再 VerifyLease**；不要反过来，避免与其它路径的锁序不一致）：

```go
err := db.Transaction(func(tx *gorm.DB) error {
    // 1) 业务自己的锁（设备级 advisory xact lock；可选）
    if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, key).Error; err != nil {
        return err
    }
    // 2) 执行权 fencing：锁 run 行 → clock_timestamp() 复核；失租返回 ErrLeaseLost
    if err := scheduler.VerifyLease(ctx, tx, claim); err != nil {
        return err // 整个事务回滚，不做后续业务写入
    }
    // 3) 通过后才做业务写入（插入派发等）
    return insertDispatch(tx)
})
if errors.Is(err, scheduler.ErrLeaseLost) {
    // 失租：旧 attempt 的结果被丢弃；调度器终态写入也不会覆盖新 owner
}
```

`VerifyLease` 内部严格两步（**不能合并成单条 SQL**）：

1. `SELECT id FROM core_scheduled_run WHERE id = ? FOR UPDATE` —— 仅按 id 拿行锁，不带任何时间/租约条件；
2. **已持有行锁之后**，另起一条语句：
   `SELECT (status = 'running' AND worker_id = ? AND attempt = ? AND lease_until > clock_timestamp()) ...`

原因：PostgreSQL 里单条 `SELECT ... WHERE lease_until > clock_timestamp() ... FOR UPDATE` 的投影/`WHERE` 可能在**等锁之前**求值；事务开始时的 `now()` 更是冻结在事务开始时刻。若业务事务在租约有效时开始、等 run 行锁期间租约到期（或租约到期但尚未被接管），这两种写法都会错误放行。两步写法保证复核用的是**拿到行锁之后**的数据库当前 `clock_timestamp()`。测试覆盖这条陷阱的两条路径：

- 业务写入路径：`TestPGVerifyLeaseWaitsForRowLockPastLeaseExpiry`（同事务里的业务写入随失租回滚）；
- 终态写入路径：`TestPGFinishWaitsForRowLockPastLeaseExpiry`（handler 已返回，终态事务等锁等到租约过期 → 必须失租，不写 succeeded）。

`VerifyLease` 锁住的 run 行会保持到该事务提交/回滚；期间调度器的终态写入会等这把锁，拿到后再用 `clock_timestamp()` 复核，不会覆盖已提交的业务结果。

## Config 与默认值

| 字段 | 默认 | 说明 |
|---|---|---|
| `DB` | 必填 | `*gorm.DB`；所有 SQL 通过它执行（原生 PostgreSQL） |
| `WorkerID` | `host:pid:随机8位` | 写入 `worker_id`，每实例唯一 |
| `Clock` | `systemClock` | **只**用于循环 `After(TickInterval)` 与清理间隔 `Now()`；槽位/租约永不用它 |
| `Logger` | yg-go `logs` 默认 logger | 最小接口 `Debugw/Infow/Warnw/Errorw/With(ctx,…)` |
| `TickInterval` | `15s` | 循环 tick 间隔 |
| `LeaseDuration` | `120s` | 每次认领/接管的租约时长（`lease_until = clock_timestamp() + lease`） |
| `MaxAttempts` | `3` | 同一周期槽最多认领次数；过期时 `attempt >= MaxAttempts` → failed |
| `MaxSlotAge` | `5m` | 过期 running 行 `clock_timestamp()-scheduled_for > MaxSlotAge` → failed，不补跑 |
| `Retention` | `30 * 24h` | 终态行保留期（按 `scheduled_for`；running 永不清理） |
| `CleanupInterval` | `1h` | 清理最小间隔 |
| `FinishTimeout` | `10s` | handler 被取消/超时后写终态的独立短超时上下文 |

`Register` 的 `interval`/`timeout` 由任务显式传入（本需求：`60s` / `45s`）；`interval` 必须为整秒（槽位 = 对数据库 `clock_timestamp()` 的 epoch 向下取整到 interval 秒）。建议 `timeout < LeaseDuration`（45s < 120s）；框架不强制，便于测试小租约接管。

单测可注入 `fakeClock`（实现 `Clock`）；`New` 之外另有内部 `newScheduler(cfg, runStore)` 供同包 fake 单测使用，不导出。

## 状态机

`core_scheduled_run.status` 白名单与迁移只在 `status.go`；DDL 不写业务枚举 CHECK。

```
running ──▶ succeeded
   └─────▶ failed
```

- `StatusRunning` / `StatusSucceeded` / `StatusFailed`（字面值 `running` / `succeeded` / `failed`）
- `RunStatus.Valid()`：白名单；`Terminal()`：仅 succeeded/failed；`CanTransitTo(next)`：仅 `running→succeeded`、`running→failed`
- `ValidateTransition(from, to)`：未知状态 → `ErrInvalidStatus`；白名单内非法迁移 → `ErrInvalidTransition`（`running→running`、终态再迁移都非法）
- 过期接管只是同一 `running` 行的 `attempt+1` 并重置运行字段，**不是**状态迁移
- 终态行不再被认领、不再被覆盖（`Finish` 用 `ValidateTransition(running, status)` 校验）
- 状态机单测 `status_test.go` 穷举 6×6 端点矩阵与点名非法迁移

## 认领、租约与接管语义

一轮 tick（`runTick`）顺序：

1. **过期租约接管**（每 tick 都跑，不只当前分钟）：
   - 短事务语句 A：`SELECT id FROM core_scheduled_run WHERE status='running' AND lease_until < clock_timestamp() AND task_key IN (…) ORDER BY lease_until LIMIT 1 FOR UPDATE SKIP LOCKED`（只挑本实例已注册任务；锁不到的行跳过、不等待）。
   - **拿到行锁后**，语句 B 单独再读该行并用当前 `clock_timestamp()` 计算 `still_expired` / `too_old`；不再满足过期条件就什么都不做。
   - `attempt >= MaxAttempts`（默认 3）→ `status=failed, error='max_attempts'`、`finished_at=clock_timestamp()`、`duration_ms=clock_timestamp()-started_at`，**不执行业务**。
   - 否则 `clock_timestamp()-scheduled_for > MaxSlotAge`（默认 5m）→ 同上，`error='slot_too_old'`。
   - 两者同时满足时**固定先报 `max_attempts`**（`attempt` 判定在前）。
   - 否则接管：`attempt=attempt+1`、`worker_id=本实例`、`lease_until=clock_timestamp()+LeaseDuration`、`started_at=clock_timestamp()`，并重置 `finished_at=NULL`、`duration_ms=NULL`、`error=NULL`、`summary_json='{}'`；随后执行该行 handler。
   - 单 tick 最多排空 100 条过期行（`maxTakeoversPerTick`），超出留到下个 tick。
2. **认领当前周期槽**：对每个已注册任务执行
   `INSERT … (task_key, scheduled_for=DB 当前槽, status='running', attempt=1, worker_id, lease_until=DB now+lease, started_at=DB now, summary_json='{}') ON CONFLICT (task_key, scheduled_for) DO NOTHING RETURNING id::text, task_key, scheduled_for, attempt, worker_id`。
   - 插入与初始租约在同一语句/同一事务自动提交；**只有 RETURNING 到行的实例执行 handler**，其余冲突方直接跳过。
   - 槽位由数据库 `clock_timestamp()` 按 epoch 向下取整到 interval 秒（60s 即整分钟）。所有实例只看数据库时钟：本机时钟相差 5s 仍落同一槽（`TestPGTwoInstancesSameSlotSingleHandler` 用两个相差 5s 的注入 Clock 验证）。
3. **保留期清理**：首个 tick 及之后每 `CleanupInterval`（默认 1h）执行一次
   `DELETE FROM core_scheduled_run WHERE status IN ('succeeded','failed') AND scheduled_for < clock_timestamp() - Retention`；**只删终态**，`running` 无论多老都不删。

关键规则：

- **已终态不再认领**：`ON CONFLICT DO NOTHING` 对已存在（running/succeeded/failed）的槽都返回 0 行；不会重跑已成功/失败的周期。
- **漏槽不补跑**：永远只插入"当前"槽，不事后补建停机期间缺失的 `scheduled_for`；恢复后只处理当前槽与仍在 5m 内、租约过期的 `running` 行。超过 5m 的历史 running 行只标 failed。
- **允许不同周期重叠**：tick 只负责认领并 `go execute`；handler 在独立 goroutine 跑，慢 sweep 不会阻塞下一分钟的槽认领/执行。
- **同一周期槽只有一个 handler**（并发实例由唯一索引 + `ON CONFLICT DO NOTHING RETURNING` 裁决）。
- **至少一次（at-least-once）**：进程崩溃/租约过期后同一 run 可能被接管重跑（attempt+1）。业务副作用必须由 `VerifyLease` + 自身幂等键（如 `(schedule_run_id, device_id)` 派生的确定性 `request_id`）兜住。
- **不用 Redis / leader / AutoMigrate**；多个 API 副本共享同一张 `core_scheduled_run` 表即可。
- `attempt` 语义：新建=1；每次"过期且未到上限"的接管 +1；当 `attempt >= MaxAttempts` 的行再次过期时，不再接管执行，直接 failed。因此默认配置下同一槽最多 3 次 attempt（第 1 次 + 2 次接管），第 3 次 attempt 的租约到期后标 `max_attempts`。
- **execution 摘要**：`summary_json` 是本次 attempt 的统计而非累计真相；接管时重置 `{}`；失败时保留 handler 返回的 summary（若可序列化）。

## handler 执行、panic、超时、Stop

- `execute` 用 `context.WithTimeout(ctx, timeout)` 调 handler；`timeout` 来自 `Register`（本需求 45s）。
- handler 返回 `nil` → `status=succeeded`、`error=NULL`、写 `summary_json`、`duration_ms=clock_timestamp()-started_at`、`finished_at=clock_timestamp()`。
- handler 返回非 nil error → `status=failed`、`error=err.Error()`（UTF-8 安全截断到 1024 字节 + `…`）、仍写 summary。
- handler **panic** → recover，`status=failed`、`error="panic: <value>"`、summary `{}`；堆栈只进日志（`scheduler.stack`），不写 DB；不打崩进程。
- **超时**：handler ctx 到期后调度器不再等它，直接 `status=failed`、`error="handler_timeout: context deadline exceeded"`（handler 自己尊重 ctx 并返回 `ctx.Err()` 时也接受 `context deadline exceeded` 文本）；Go 无法强杀 goroutine，忽略 ctx 的 handler 可能继续运行，但其结果被丢弃（buffered channel），且一旦终态写入，后续 `VerifyLease` 会失租。**handler 应尊重 ctx**。
- handler 返回的 summary 不可 JSON 序列化 → `summary_error: …`，并把本次记为 failed（不静默丢摘要）。
- **Stop(ctx)**：取消 loop ctx（在途 handler ctx 随之取消）→ 等待全部 `execute` goroutine（含用 `context.WithoutCancel + FinishTimeout` 完成的终态写入）→ 返回。handler 被停机取消时写 `failed`、`error="context canceled"`。`Stop` 幂等、未 Start 时 no-op；ctx 到期返回 `ctx.Err()`（后台仍会自行收尾）。**一个实例只 Start 一次**（重复 Start → `ErrAlreadyStarted`；Stop 后不可重启，需重新 `New`）。
- **单轮失败不退出循环**：`runTakeovers` / `runClaims` / cleanup 的 DB 错误只记日志，不退出 loop；handler 错误/panic/超时也只影响该 run，下一 tick 照常。
- 日志字段：`scheduler.task`、`scheduler.run_id`、`scheduler.attempt`、`scheduler.error`、`scheduler.status` 等；默认经 yg-go `logs`。

## 公共错误

| 错误 | 含义 |
|---|---|
| `ErrLeaseLost` | 执行权已丢失（`VerifyLease` / 终态写入）；`errors.Is` 可判 |
| `ErrNotTransaction` | `VerifyLease` 收到的不是 gorm 事务句柄（nil / 普通 `*gorm.DB`） |
| `ErrNilDB` | `New` 未提供 `*gorm.DB` |
| `ErrInvalidTask` | `Register` 参数非法（空 key / interval 非整秒 / timeout<=0 / handler nil） |
| `ErrDuplicateTask` | 同一 `task_key` 重复注册 |
| `ErrNoTasks` | 未注册任何任务就 `Start` |
| `ErrAlreadyStarted` | 同一实例重复 `Start` |
| `ErrInvalidStatus` / `ErrInvalidTransition` | 状态机校验失败（`ValidateTransition` / `Finish` 非法状态） |

## 数据模型：`core_scheduled_run`

一个 `(task_key, scheduled_for)` 周期槽一行；DDL 真源见 [`ddl/postgres.sql`](ddl/postgres.sql)（幂等、含 `COMMENT ON`、无业务枚举 CHECK、无物理外键；状态白名单/迁移在状态机）。

| 字段 | 类型 | 可空 | 默认 | 含义 |
|---|---|---|---|---|
| `id` | uuid | 否 | — | 主键；运行 id，即调度派发 params 的 `schedule_run_id` |
| `task_key` | text | 否 | — | 任务键，如 `device.needle_color.refresh` |
| `scheduled_for` | timestamptz | 否 | — | 周期槽（对数据库 `clock_timestamp()` 取整） |
| `status` | text | 否 | — | `running` / `succeeded` / `failed`；白名单与迁移在状态机 |
| `attempt` | integer | 否 | 1 | 同槽认领次数；过期接管 +1，上限默认 3 |
| `worker_id` | text | 否 | — | 当前持有租约的实例 |
| `lease_until` | timestamptz | 否 | — | 租约到期时间（接管唯一依据） |
| `started_at` | timestamptz | 否 | — | 本次 attempt 开始时间（接管时重置） |
| `finished_at` | timestamptz | 是 | — | 终态时间 |
| `duration_ms` | bigint | 是 | — | 本次 attempt 耗时（毫秒，数据库时钟计） |
| `error` | text | 是 | — | 失败原因（截断到安全长度）；成功为 NULL |
| `summary_json` | jsonb | 否 | `'{}'::jsonb` | 本次 attempt 的业务统计；接管时重置 `{}` |
| `created_at` | timestamptz | 否 | now() | 审计 |
| `updated_at` | timestamptz | 否 | now() | 审计（接管/终态/失败时写 `clock_timestamp()`） |

索引（与查询一一对应）：

- `uk_core_scheduled_run_slot` UNIQUE `(task_key, scheduled_for)`：唯一认领 + 按任务查最近周期；
- `idx_core_scheduled_run_lease` `(status, lease_until)`：查等待接管的过期 running 行；
- `idx_core_scheduled_run_retention` `(scheduled_for)`：按保留期清理终态行。

补充：

- 所有"现在"的比较/写入都是 PostgreSQL `clock_timestamp()`，不是 `now()`（`now()` 会冻结在事务开始时刻，等锁期间租约到期会漏判）。
- `TakeoverErrorMaxAttempts = "max_attempts"`、`TakeoverErrorSlotTooOld = "slot_too_old"` 是直接终态化写入 `error` 的两个固定值。
- 调度器**不执行 DDL**：应用按统一迁移流程执行 `ddl.Postgres()` 的原文（mutistitch 侧镜像为 `script/pg/v0.10.0_001_core_scheduled_run.sql`，由 W4 落盘；本仓不改 mutistitch）。
- `ddl` 包：`import "github.com/ygpkg/yg-go/scheduler/ddl"` → `ddl.Postgres()` 返回与 `scheduler/ddl/postgres.sql` **逐字一致**的原文（含注释），用于 mutistitch `layerguard` 的上游逐字对账；不提供 Apply/多方言。

### 只读排查 SQL（直接可复制）

```sql
-- 某任务最近 10 个周期
SELECT scheduled_for, status, attempt, worker_id, duration_ms, error, summary_json,
       finished_at - started_at AS wall
FROM core_scheduled_run
WHERE task_key = 'device.needle_color.refresh'
ORDER BY scheduled_for DESC
LIMIT 10;

-- 当前过期未接管的 running 行
SELECT id, task_key, scheduled_for, attempt, worker_id, lease_until
FROM core_scheduled_run
WHERE status = 'running' AND lease_until < clock_timestamp()
ORDER BY lease_until;

-- 最近成功周期（"最近成功距今 >3m" 告警；enabled=false 的 skipped 成功记录同样算心跳）
SELECT max(scheduled_for) AS last_success
FROM core_scheduled_run
WHERE task_key = 'device.needle_color.refresh' AND status = 'succeeded';
```

## 测试

### 本地单测（不需要数据库；已全绿）

```bash
cd <yg-go worktree>
go test ./scheduler/... -count=1
go test -race ./scheduler/... -count=1
go vet ./scheduler/...
go build ./...
```

覆盖（`fakeClock` + `fakeStore`；不碰任何数据库）：

- `status_test.go`：状态白名单、终态、6×6 迁移矩阵穷举（含 `running→running`、终态再迁移、未知状态）；
- `sql_test.go`：运行期 SQL **不含 `now()`**、每条都用 `clock_timestamp()`；`INSERT … ON CONFLICT DO NOTHING RETURNING`；接管 `FOR UPDATE SKIP LOCKED` + 两条语句（拿锁 SQL 不含 lease/time 条件，复核 SQL 用 `lease_until > clock_timestamp()`）；`finish` 的防御性 WHERE；cleanup 仅终态；每条 SQL 的 `?` 占位符个数；摘要/错误截断；
- `scheduler_test.go`：默认配置（15s/120s/3/5m/30d/1h）；Register 校验与 Start/Stop 幂等；一槽一条/同槽不重复/漏槽不补建；两实例并发同槽只一个 handler；租约过期接管（attempt+1、started_at/summary 等重置、旧 attempt 终态失租不覆盖新 owner）；attempt=3 → `max_attempts`、槽 >5m → `slot_too_old`（`max_attempts` 优先）、终态化不改 attempt 不调 handler；终态不认领、handler error 不退出循环、下个周期继续；不同周期重叠执行；panic→failed；error 截断；handler timeout（忽略 ctx 也不阻塞调度器）；Stop 取消在途 handler 并等待；父 ctx 取消停止循环；循环按注入 Clock 的 `TickInterval` 等待且 claim/takeover 失败不退出；清理 30 天只删终态、超龄 running 保留、按 1h 节流；`VerifyLease` 拒绝非事务句柄（不发起网络）；
- `ddl_contract_test.go`：字段顺序/类型/可空/默认逐项对账设计；三条索引；表与每列注释；幂等（仅 `IF NOT EXISTS`、无 DROP/ALTER/DML）；无 `CHECK`、无 `REFERENCES`/`FOREIGN KEY`；`ddl.Postgres()` 与 `scheduler/ddl/postgres.sql` 逐字一致（`ddl/ddl_test.go` 也测 embed）；
- `pgstore_mock_test.go`：最小 `database/sql` 假驱动 + 真实 gorm postgres dialector（`DisableAutomaticPing`，不触网、不写任何库），覆盖 `pgStore` 的真实 gorm `Raw/Rows/Exec` 路径——`?`→`$n` 绑定、参数顺序/类型（uuid 字符串走 text、float64 秒、int64 attempt、成功时 error=NULL）、`RETURNING` 扫描、`ON CONFLICT` 0 行→`(nil,nil)`、锁 id→`clock_timestamp()` 复核→接管/终态化/终态 UPDATE 的参数与 SQL、`VerifyLease` 在 gorm 事务里两步查询、`Finish(0 行)`→`ErrLeaseLost`、`Cleanup` 只绑定 succeeded/failed。**它不是 PostgreSQL**：不验证行锁/事务隔离/`clock_timestamp()` 求值时机，这些仍只由 PG 集成测试证明。

### PostgreSQL 集成测试（**默认全部 Skip；当前 BLOCKED：未获用户写库授权**）

`pg_test.go` 用真实 PostgreSQL 验证行锁/事务/`clock_timestamp()` 语义；**唯一开关**是环境变量 `YGG_SCHEDULER_PG_DSN`：

- 未设置 → 每个 `TestPG*` 在打开连接之前 `t.Skip`，不连接、不建表、不写任何行；`go test ./scheduler/... -count=1` 里的 `SKIP` 即为常态。
- **只有 lead 先取得用户对某个隔离测试库的明确授权后**，才可以把它指向那个库执行；不得指向共享业务库/开发库，不得改任何 DSN 配置文件。测试会执行幂等 DDL（`CREATE TABLE/INDEX IF NOT EXISTS` + `COMMENT ON`），只按随机 `task_key` 清理自己写入的行，不 DROP 表、不动其它表。

```bash
# ⚠️ 仅在用户明确授权隔离测试库后执行（当前未授权 → 不要运行）
YGG_SCHEDULER_PG_DSN='postgres://USER:PASS@HOST:5432/ISOLATED_TEST_DB?sslmode=disable' \
  go test ./scheduler/... -run '^TestPG' -count=1 -v
```

`TestPG*` 清单（对应设计验收）：

| 测试 | 覆盖 |
|---|---|
| `TestPGTwoInstancesSameSlotSingleHandler` | 两实例（注入本地 Clock 相差 5s）并发同槽：1 行、1 个 handler；槽 = DB 当前分钟；`lease_until - started_at ≈ 120s` |
| `TestPGTakeoverLeaseExpiryAndOldAttemptFencing` | 租约过期被另一实例接管：attempt=2、started_at/lease 更新、`finished_at/duration_ms/error=NULL`、`summary_json='{}'`；旧 claim `VerifyLease` → `ErrLeaseLost`；新 claim `VerifyLease` 通过；旧 attempt 迟到的终态写入不覆盖新 owner（含新 owner 成功后的再迟到写） |
| `TestPGVerifyLeaseWaitsForRowLockPastLeaseExpiry` | **业务写入路径陷阱**：事务在租约有效时开始、等 run 行锁到租约过期 → 拿锁后 `clock_timestamp()` 复核失租；同事务业务写入回滚（summary 仍 `{}`） |
| `TestPGFinishWaitsForRowLockPastLeaseExpiry` | **终态写入路径陷阱**：handler 已返回，终态事务等 run 行锁到租约过期 → 失租、不写 succeeded/duration/summary |
| `TestPGExpiredTakeoverMaxAttemptsAndSlotTooOld` | attempt>=3 → `max_attempts`；槽 >5m → `slot_too_old`；两者同时 → `max_attempts` 优先；终态化不调 handler、attempt 不变；attempt 未满且未超龄 → 接管 attempt+1 并执行；已终态不再接管 |
| `TestPGTerminalSlotNotReclaimedAndNoBackfill` | 终态（succeeded/failed）不再认领；重复 tick 不重复执行；无旧槽补跑行（`scheduled_for` 不早于当前分钟槽） |
| `TestPGRetentionCleansOnlyOldTerminalRuns` | 31 天前 succeeded/failed 被清理；31 天前 running 保留；1 天前终态保留；重复清理不删 running |
| `TestPGHandlerPanicAndTimeoutWriteFailed` | panic→failed (`panic: …`)、handler 超时→failed (`handler_timeout`/deadline)、finished_at/duration_ms |
| `TestPGLoopStartAndStop` | 真循环 Start→立即 tick→同槽多 tick 只执行一次→Stop 后不再写行 |

**当前状态（W0 交付时）**：以上 `TestPG*` 已写好并可编译，但因用户尚未授权任何可写 PG 测试库，**全部未运行（SKIP）**；本地只跑单测。未用 SQLite/内存库冒充 PostgreSQL 语义。授权后由 lead 指定隔离库执行上述命令，并回填结果。

## 与设计的对应 / 偏离说明

- **只支持 PostgreSQL 12+**（DDL 也只有 postgres）；`clock_timestamp()`、`ON CONFLICT … RETURNING`、`FOR UPDATE SKIP LOCKED`、`jsonb` 都是 PG 语义，不提供 MySQL/SQLite 方言。设计/本仓本期就是 PG。
- **依赖 gorm**：沿用 yg-go/mutistitch 现有 DB 访问方式（`*gorm.DB` + 原生 `Raw/Rows/Exec`）。`VerifyLease` 接受 `*gorm.DB` 事务句柄（与 api-owner W1-04/05 对齐），并拒绝非事务句柄（`ErrNotTransaction`）。
- **接管只处理本实例已注册的 `task_key`**（`task_key IN (…)`）：同一张表可被多个应用/任务共用，不能替未注册任务执行 handler。本需求只有一个 task_key。
- **`max_attempts` 优先于 `slot_too_old`**：两者同时满足时 `error=max_attempts`（设计未规定优先级，这里固定并测试）。
- **单实例只 Start 一次**：Stop 后不可重启（重新 `New` 即可）；Stop 幂等。
- **超时/停机的 error 文案**：`handler_timeout: context deadline exceeded` / `context canceled` / `panic: <v>` / `summary_error: …`；`max_attempts` 与 `slot_too_old` 是设计冻结值。文本用 `truncateError` 截到 1024 字节（UTF-8 边界）+ `…`。
- **清理时机**：首个 tick + 每 `CleanupInterval` 一次；截止时间由 SQL `clock_timestamp()` 计算，间隔判断用注入 Clock（仅用于节流）。
- **无 lease 续租**：设计固定 handler timeout 45s < lease 120s，不需要续租；超过租约的 handler 会被接管，旧 attempt 由 fencing 拒绝。
- **handler 超时后 Go 无法强杀 goroutine**：调度器按超时写 failed 并丢弃迟到结果；handler 必须尊重 ctx。终态一旦写入，迟到 handler 的 `VerifyLease` 会失败。
