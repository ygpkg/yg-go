-- core_prompts: 提示词主表（MySQL 参考 DDL，可幂等重放；group / key / describe 为保留字，反引号引用）
CREATE TABLE IF NOT EXISTS `core_prompts` (
    `id`                bigint       NOT NULL AUTO_INCREMENT,
    `created_at`        datetime(3)  DEFAULT NULL,
    `updated_at`        datetime(3)  DEFAULT NULL,
    `deleted_at`        datetime(3)  DEFAULT NULL,
    `app`               varchar(64)  NOT NULL,
    `group`             varchar(64)  NOT NULL,
    `key`               varchar(64)  NOT NULL,
    `name`              varchar(128) NOT NULL,
    `describe`          varchar(255) NOT NULL DEFAULT '',
    `latest_version_id` bigint       NOT NULL DEFAULT 0,
    `enabled`           tinyint(1)   NOT NULL DEFAULT 1,
    `created_by_uin`    bigint       NOT NULL DEFAULT 0,
    `updated_by_uin`    bigint       NOT NULL DEFAULT 0,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uk_core_prompts_app_group_key` (`app`, `group`, `key`),
    KEY `idx_core_prompts_enabled` (`enabled`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- core_prompt_versions: 提示词版本快照表（不可变，无 deleted_at / updated_at）
CREATE TABLE IF NOT EXISTS `core_prompt_versions` (
    `id`             bigint      NOT NULL AUTO_INCREMENT,
    `created_at`     datetime(3) DEFAULT NULL,
    `prompt_id`      bigint      NOT NULL,
    `content`        text        NOT NULL,
    `variable_keys`  json        NOT NULL,
    `created_by_uin` bigint      NOT NULL DEFAULT 0,
    PRIMARY KEY (`id`),
    KEY `idx_core_prompt_versions_prompt` (`prompt_id`, `id` DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
