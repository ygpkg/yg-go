-- core_prompts: 提示词主表（SQLite 参考 DDL，可幂等重放）
CREATE TABLE IF NOT EXISTS core_prompts (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at        datetime,
    updated_at        datetime,
    deleted_at        datetime,
    app               varchar(64)  NOT NULL,
    "group"           varchar(64)  NOT NULL,
    "key"             varchar(64)  NOT NULL,
    name              varchar(128) NOT NULL,
    describe          varchar(255) NOT NULL DEFAULT '',
    latest_version_id bigint       NOT NULL DEFAULT 0,
    enabled           boolean      NOT NULL DEFAULT 1,
    created_by_uin    bigint       NOT NULL DEFAULT 0,
    updated_by_uin    bigint       NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_core_prompts_app_group_key ON core_prompts (app, "group", "key");
CREATE INDEX IF NOT EXISTS idx_core_prompts_enabled ON core_prompts (enabled);

-- core_prompt_versions: 提示词版本快照表（不可变，无 deleted_at / updated_at）
CREATE TABLE IF NOT EXISTS core_prompt_versions (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at     datetime,
    prompt_id      bigint NOT NULL,
    content        text   NOT NULL,
    variable_keys  json   NOT NULL,
    created_by_uin bigint NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_core_prompt_versions_prompt ON core_prompt_versions (prompt_id, id DESC);
