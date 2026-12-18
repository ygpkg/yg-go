-- core_scheduled_run：yg-go 轻量周期调度器的运行记录表（PostgreSQL 12+）。
--
-- 谁建表：应用统一迁移流程（mutistitch 侧按仓库规则镜像到 script/pg/）；调度器本身
-- 不执行 DDL，也不使用 AutoMigrate。
-- 幂等性：全部语句可重复重放（CREATE ... IF NOT EXISTS / COMMENT ON）。
-- 约束口径：status 的取值（running / succeeded / failed）与状态迁移由 scheduler 的
-- 状态机校验，表上不写业务枚举约束；不建物理外键（id 仅被业务侧逻辑引用）。
-- 字段与索引语义见 scheduler/README.md「数据模型」。

CREATE TABLE IF NOT EXISTS core_scheduled_run (
    id            uuid        PRIMARY KEY,
    task_key      text        NOT NULL,
    scheduled_for timestamptz NOT NULL,
    status        text        NOT NULL,
    attempt       integer     NOT NULL DEFAULT 1,
    worker_id     text        NOT NULL,
    lease_until   timestamptz NOT NULL,
    started_at    timestamptz NOT NULL,
    finished_at   timestamptz,
    duration_ms   bigint,
    error         text,
    summary_json  jsonb       NOT NULL DEFAULT '{}'::jsonb,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE core_scheduled_run IS 'yg-go 轻量周期调度器运行记录：一个 (task_key, scheduled_for) 周期槽一行，记录认领、租约、attempt、耗时、错误与业务摘要';
COMMENT ON COLUMN core_scheduled_run.id IS '运行 id（uuid）；即调度派发 params 中的 schedule_run_id';
COMMENT ON COLUMN core_scheduled_run.task_key IS '任务键，例如 device.needle_color.refresh';
COMMENT ON COLUMN core_scheduled_run.scheduled_for IS '周期槽：按任务周期对数据库 clock_timestamp() 向下取整';
COMMENT ON COLUMN core_scheduled_run.status IS '运行状态：running / succeeded / failed；白名单与迁移由 scheduler 状态机校验，无 DB 枚举约束';
COMMENT ON COLUMN core_scheduled_run.attempt IS '同一周期槽的认领次数；创建为 1，过期接管时 +1，上限默认 3';
COMMENT ON COLUMN core_scheduled_run.worker_id IS '当前持有租约的实例标识';
COMMENT ON COLUMN core_scheduled_run.lease_until IS '租约到期时刻；租约过期的 running 行可被其它实例接管（clock_timestamp() 判定）';
COMMENT ON COLUMN core_scheduled_run.started_at IS '本次 attempt 的开始时刻；接管时重置为 clock_timestamp()';
COMMENT ON COLUMN core_scheduled_run.finished_at IS '终态时刻（succeeded / failed）；running 时为 NULL';
COMMENT ON COLUMN core_scheduled_run.duration_ms IS '本次 attempt 耗时（毫秒，数据库时钟计）；running 时为 NULL';
COMMENT ON COLUMN core_scheduled_run.error IS '失败原因（安全长度内截断）；成功时为 NULL';
COMMENT ON COLUMN core_scheduled_run.summary_json IS '本次 attempt 的业务统计 JSON（scanned/due/enqueued/reused/error/skipped 等）；接管时重置为 {}';
COMMENT ON COLUMN core_scheduled_run.created_at IS '创建时间（审计）';
COMMENT ON COLUMN core_scheduled_run.updated_at IS '更新时间（审计）';

CREATE UNIQUE INDEX IF NOT EXISTS uk_core_scheduled_run_slot
    ON core_scheduled_run (task_key, scheduled_for);

CREATE INDEX IF NOT EXISTS idx_core_scheduled_run_lease
    ON core_scheduled_run (status, lease_until);

CREATE INDEX IF NOT EXISTS idx_core_scheduled_run_retention
    ON core_scheduled_run (scheduled_for);
