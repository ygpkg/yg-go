# prompt

提示词（Prompt）模板管理包：按 `app + group + key` 定位一条 prompt，正文与变量声明按**不可变版本**保存，显式发布（激活）后才生效；支持 PostgreSQL / MySQL / SQLite 三方言。

本包只负责：实体、方言无关的 `Store`、模板校验/渲染、三份参考 DDL。
**不负责**：app 白名单、权限、审计、HTTP 动作（都在 mutistitchadmin 后台的 domain/service 层）。

> 破坏性变更：`v1.27.15` 重做了本包，与 `v1.23.x` 的旧表结构、旧 DAO、旧 `Renderer` 不兼容，见文末「v1.23 → v1.27 破坏性变更」。

## 目录

```
prompt/
  store.go           Store 与入参/查询条件（唯一公开数据入口）
  render.go          包级 RenderByKey（走 dbtools.Core()）
  alias.go           实体 / VarKey / 错误 / 校验函数的便捷别名
  init.go            InitDB / InitModel / Schema（go:embed schema/*.sql）
  dialect.go         唯一方言判断：IsDuplicate / IsMissingTable / SupportsRowLock
  schema/            postgres.sql / mysql.sql / sqlite.sql 参考 DDL
  model/
    entity.go        Prompt / PromptVersion / VarKey
    errors.go        哨兵错误 + ValidationError
    render.go        模板解析/变量提取/声明校验/取值校验/渲染
    dao.go           gormdao 泛型 Dao + ListFilter（实现 gormdao.Cond）
```

## 快速开始

```go
import (
    "context"

    "github.com/ygpkg/yg-go/prompt"
    "gorm.io/gorm"
)

store := prompt.NewStore(db) // db 可以是 PG / MySQL / SQLite

// 新建 prompt（首版不激活，latest_version_id=0）
p, v1, err := store.CreatePrompt(ctx, prompt.CreatePromptInput{
    App:      "mutistitch",
    Group:    "image_generation",
    Key:      "pattern",
    Name:     "图案生成提示词",
    Describe: "默认提示词",
    Content:  "请为 {{.Topic}} 生成图案，风格 {{.Style | Upper}}",
    VariableKeys: []prompt.VarKey{
        {Name: "Topic", Type: prompt.VarKeyTypeString, Required: true, MaxLength: 100},
        {Name: "Style", Type: prompt.VarKeyTypeString, Default: "flat"},
    },
    CreatedByUin: operatorUin,
})

// 再建一版（仍不生效）
v2, err := store.CreateVersion(ctx, p.ID, prompt.CreateVersionInput{
    Content:      "新正文 {{.Topic}}",
    VariableKeys: v1.VariableKeys, // 复用声明
    CreatedByUin: operatorUin,
})

// 发布 v2：expectedLatest 是前端打开详情时看到的 latest_version_id
err = store.ActivateVersion(ctx, p.ID, v2.ID, p.LatestVersionID, operatorUin)

// 运行时读取并渲染
text, err := store.RenderByKey(ctx, "mutistitch", "image_generation", "pattern", map[string]any{"Topic": "猫"})

// 或使用 dbtools.Core() 默认连接（settings 风格）
text, err = prompt.RenderByKey(ctx, "mutistitch", "image_generation", "pattern", values)
```

### 初始化（只建不改）

```go
// 服务自己的 DB；逐表 Migrator().HasTable 检查，只有缺失的表才执行参考 DDL
err := prompt.InitModel(db)

// 或使用 dbtools.Core() 默认连接
err := prompt.InitDB()

// 只取某方言的 DDL 语句切片（go:embed 的参考 DDL）
stmts, err := prompt.Schema("postgres") // postgres / mysql / sqlite（兼容 pg / postgresql / sqlite3）
```

- `InitModel` 绝不 `AutoMigrate`、绝不 `ALTER` 存量表：已存在的表直接跳过，不新增列、不改列类型、不改索引。
- 只创建缺失的表；缺哪张补哪张。所有 DDL 带 `IF NOT EXISTS`，可重复执行。
- 运行期不调用 `InitModel`：生产表由主仓 `script/pg` 建，本包仅提供参考 DDL。
- `InitModel` 不创建数据库/schema；PG/MySQL 的 `prompt_v2_test` 等一次性测试库需提前建好。

## 公开 API

### `Store`（`NewStore(db *gorm.DB) *Store`）

| 方法 | 说明 |
| --- | --- |
| `CreatePrompt(ctx, CreatePromptInput) (*Prompt, *PromptVersion, error)` | 事务内插入主行 + 首版；**不激活**（`latest_version_id=0`）；同 `app+group+key`（含已软删行）重复 → `ErrPromptConflict` |
| `CreateVersion(ctx, promptID uint, CreateVersionInput) (*PromptVersion, error)` | 事务内校验主行存在且未删（PG/MySQL 用 `SELECT ... FOR UPDATE`）→ 插入版本；**不碰 latest**；prompt 不存在/已删 → `ErrPromptNotFound` |
| `ActivateVersion(ctx, promptID, versionID, expectedLatest uint, operatorUin ...uint) error` | CAS 发布；`enabled=false` → 包装 `ErrPromptDisabled` 的 `ValidationError`；同版本重复/并发幂等成功；不同版本并发 1 胜 1 `ErrPromptConflict` |
| `UpdateMeta(ctx, promptID uint, MetaPatch) (*Prompt, error)` | 只改 `name` / `describe` / `enabled`（指针缺省不改）；`app/group/key` 不可改 |
| `Delete(ctx, promptID uint, operatorUin ...uint) error` | 要求已停用（`enabled=false`），否则 `ValidationError{Field:"enabled",Code:"prompt_enabled"}`；单条 CAS 软删；0 行 → `ErrPromptConflict` |
| `Restore(ctx, promptID uint, operatorUin ...uint) (*Prompt, error)` | 只接受已软删行：清 `deleted_at`、保持/置 `enabled=false`；未删除 → `ValidationError{Code:"prompt_not_deleted"}`；不存在 → `ErrPromptNotFound` |
| `Get(ctx, id uint) (*Prompt, error)` | 未删 prompt；不存在/已删 → `ErrPromptNotFound` |
| `GetByKey(ctx, app, group, key string) (*Prompt, error)` | 未删 prompt；不存在 → `ErrPromptNotFound` |
| `List(ctx, ListFilter) ([]Prompt, int64, error)` | 分页列表；`Deleted=true` 只列已软删记录 |
| `ListVersions(ctx, promptID uint, offset, limit int) ([]PromptVersion, int64, error)` | 版本列表，`id DESC`；prompt 不存在/已删 → `ErrPromptNotFound` |
| `GetVersion(ctx, promptID, versionID uint) (*PromptVersion, error)` | 版本不存在或不属于该 prompt → `ErrVersionNotFound`；prompt 不存在/已删 → `ErrPromptNotFound` |
| `RenderByKey(ctx, app, group, key string, values map[string]any) (string, error)` | 按 key 读取生效版本并校验渲染；未删、已启用、`latest_version_id != 0` 才可渲染 |
| `RenderVersion(ctx, versionID uint, values map[string]any) (string, error)` | 渲染指定版本（不要求当前生效） |
| `Preview(ctx, content string, keys []VarKey, values map[string]any) (string, error)` | 草稿校验+渲染，不读写 DB；预览值 >64 KiB → `ErrPromptTooLarge` |

`operatorUin` 是**可选变参**：传入（非 0）时写入 `updated_by_uin`；省略或为 0 时不覆盖原审计字段（兼容契约里的三参/两参调用）。
`ActivateVersion` 的 `expectedLatest` 是前端打开详情时记录的 `latest_version_id`；未发布过传 0。

### 入参 / 查询条件字段

```go
type CreatePromptInput struct {
    App          string   // ^[a-z][a-z0-9_.-]{1,63}$
    Group        string   // 同上；SQL 保留字，查询由 GORM 引用
    Key          string   // 同上
    Name         string   // 1–128 rune
    Describe     string   // ≤255 rune
    Content      string   // ≤64 KiB；模板正文
    VariableKeys []VarKey // ≤50 个；JSON ≤32 KiB；无变量写 []（不写 NULL）
    CreatedByUin uint
}

type CreateVersionInput struct {
    Content      string
    VariableKeys []VarKey
    CreatedByUin uint
}

type MetaPatch struct {
    Name         *string // nil 不改；"" 非法
    Describe     *string // nil 不改；允许置空
    Enabled      *bool   // nil 不改
    UpdatedByUin uint    // 非 0 时写入 updated_by_uin
}

type ListFilter struct {
    App      string  // 精确
    Group    string  // 精确
    Keyword  string  // name 前缀匹配（LIKE 'kw%'）
    Enabled  *bool   // nil 不筛
    Deleted  bool    // false 列未删；true 只列已软删（恢复用）
    Offset   int
    Limit    int     // <=0 不分页；gormdao 上限 1000
    Sort     string  // <field> [asc|desc]、<field>:asc|desc 或 -<field>
}
```

`Sort` 字段白名单：`id | created_at | updated_at | name | enabled | app | group | key`。缺省 `id desc`；非法字段/方向忽略并打 WARN、回退 `id desc`。`List` 返回的切片保证非 nil（空结果 `[]`）。

### 实体与 `VarKey`

```go
type Prompt struct {
    ID              uint
    CreatedAt       time.Time
    UpdatedAt       time.Time
    DeletedAt       gorm.DeletedAt
    App             string
    Group           string
    Key             string
    Name            string
    Describe        string
    LatestVersionID uint   // 0 = 未发布
    Enabled         bool
    CreatedByUin    uint
    UpdatedByUin    uint
}

type PromptVersion struct {
    ID           uint
    CreatedAt    time.Time
    PromptID     uint
    Content      string
    VariableKeys []VarKey // JSON 列；空写 []
    CreatedByUin uint
}
```

表名：`core_prompts` / `core_prompt_versions`（复数）。`group` / `key` 是 SQL 保留字，DDL 与一切查询都显式引用（GORM map / clause）。

`VarKey`：`name / type / desc / required / enum_values / default / max_length / min / max / max_items`。
类型：`string | int | enum | bool | float | list`（常量 `VarKeyTypeString` 等）。

`prompt` 包通过类型别名暴露 `Prompt` / `PromptVersion` / `VarKey` / `ValidationError`，也保留 `prompt/model` 子包路径（两者是同一类型）。

### 校验 / 渲染函数

`prompt` 与 `prompt/model` 同时导出（别名转发）：
`ValidateVariableKeys`、`ValidatePromptValue`、`ValidateAndRender`、`ExtractVariableNames`、`ParseVariableKeys`，以及 `DefaultFuncMap`（在 `model` 包）。

- `ExtractVariableNames(content)`：挂 `DefaultFuncMap` 解析，遍历 `t.Templates()`（覆盖 `define/template`），按字典序返回去重后的根变量名。
- `ValidateVariableKeys(ctx, content, keys)`：保存时声明级校验（不取值）。
- `ValidatePromptValue(ctx, keys, values)`：取值校验，返回补齐默认值/零值后的 map。
- `ValidateAndRender(ctx, content, keys, values)`：声明校验 → 取值校验 → 渲染。
- `ParseVariableKeys(ctx, content, keys)`：保持旧签名，内部走 `ValidateVariableKeys`，返回原 `keys`。

#### 保存时校验规则

1. 正文非空、`≤64 KiB`；变量声明 JSON `≤32 KiB`；变量数 `≤50`（超限返回 `ErrPromptTooLarge`）。
2. 模板可解析（白名单函数 `Upper / Lower / Trunct / JoinComma`）。
3. 拒绝 `{{.}}`（未绑定变量）与 `{{.A.B}}` 等嵌套字段 → `ErrUnsupportedTemplate`。
   `{{template "x" .}}` 的 `.` 是上下文传递，允许；`{{define}}` 里的所有模板都会被遍历提取。
4. 模板引用但未声明的变量 → `ErrUndeclaredVariable`；允许声明多于实际引用。
5. 变量名 `^[A-Za-z_][A-Za-z0-9_]{0,63}$`，同名去重。
6. 类型合法；`enum` 必须提供非空 `enum_values`；`default` 必须通过该类型的全部校验（含枚举/范围/长度/元素数）。
7. `required=true` 与 `default` 互斥 → `ErrInvalidDefault`。
8. `min ≤ max`；`max_length` 按 **rune** 计；`max_length` / `max_items` 不可为负。

元数据（`Store` 入口也会校验）：`app/group/key` 匹配 `^[a-z][a-z0-9_.-]{1,63}$`；`name` 1–128 rune；`describe` ≤255 rune。

#### 渲染时取值规则

- 必填缺失或显式为 `nil` → `ErrMissingRequiredVar`。
- 可选缺失：有 `default` 用 default；否则按类型补零值（`""` / `0` / `0.0` / `false` / `[]`），**不出现 `<no value>`**。
- `int` 只接受整数值：`3`、`3.0` 可；`3.9` 报错（不截断）；接受 int 系列、float64 整值、`json.Number`。
- `float` 接受 float 与整数类型；拒绝 NaN / Inf。
- `string` 长度按 rune 计；`enum` 必须命中 `enum_values`。
- `list` 接受 `[]any` 与 `[]string`（规范化为 `[]any`），按 `max_items` 校验。
- 渲染使用 `Option("missingkey=error")`，配合已声明变量补齐保证不会输出 `<no value>`。

### 错误与 `ValidationError`

哨兵错误（`errors.Is` 可用，`prompt` 与 `prompt/model` 均可引用）：

| 错误 | 含义 | 后台映射建议 |
| --- | --- | --- |
| `ErrPromptConflict` | `app+group+key` 唯一冲突，或 CAS 0 行冲突 | Create → 40902（`field=app_group_key`）；Activate/Delete → 40901 |
| `ErrPromptNotFound` | prompt 不存在或已软删 | 40401 |
| `ErrVersionNotFound` | 版本不存在或不属于该 prompt | 40401 |
| `ErrPromptDisabled` | prompt 已停用（`ActivateVersion` / `RenderByKey`） | 40001「请先启用」 |
| `ErrPromptTableMissing` | 表不存在（驱动错误已归一） | 50001 |
| `ErrUnsupportedTemplate` | `{{.}}` / 嵌套字段 / 链式字段 / 不支持的语法 | 40001 |
| `ErrInvalidDefault` | 默认值不合法，或 required+default | 40001 |
| `ErrPromptTooLarge` | 正文/声明/变量数/预览值超限 | 40001 |
| `ErrUndeclaredVariable` / `ErrInvalidVarKeyType` / `ErrMissingRequiredVar` / `ErrEnumValueMismatch` / `ErrIntRangeExceeded` / `ErrFloatRangeExceeded` / `ErrStringLengthExceeded` / `ErrListTooManyItems` / `ErrInvalidValueType` / `ErrEmptyContent` / `ErrTemplateParseFailed` / `ErrTemplateRenderFailed` | 校验/渲染细分原因（通常同时包装在 `ValidationError` 中） | 40001 |

`ValidationError`（`prompt.ValidationError` = `model.ValidationError`）：

```go
type ValidationError struct {
    Field   string `json:"field"`   // content / variable_keys / 变量名 / app… / enabled / id / values
    Code    string `json:"code"`    // 稳定机器码，见下
    Message string `json:"message"` // 中文说明
}
// Unwrap() 返回对应哨兵错误；errors.As(err, *ValidationError) 取字段。
```

常用 `Code`：`invalid_content`、`too_large`、`unsupported_template`、`undeclared_variable`、`invalid_variable`、`duplicate_variable`、`invalid_type`、`invalid_enum`、`invalid_default`、`required_and_default`、`invalid_range`、`invalid_max_length`、`invalid_max_items`、`missing_required`、`invalid_value_type`、`enum_mismatch`、`out_of_range`、`max_length`、`max_items`、`prompt_disabled`、`prompt_enabled`、`prompt_not_deleted`、`invalid_app`、`invalid_group`、`invalid_key`、`invalid_name`、`invalid_describe`。
完整常量在 `model.Code*` / `prompt.Code*`。

两个状态类校验错误（`ValidationError`，可映射 `issues[]` → 40001）：
- `ActivateVersion` / `RenderByKey` 遇到 `enabled=false`：`Field="enabled", Code="prompt_disabled", Message="请先启用"`，`errors.Is(err, ErrPromptDisabled)` 为 true。
- `Delete` 遇到仍启用：`Field="enabled", Code="prompt_enabled", Message="请先停用"`。
- `Restore` 遇到未删除：`Field="id", Code="prompt_not_deleted", Message="prompt 未删除，无需恢复"`。

## 事务 / 并发语义

- `CreatePrompt`：tx 内 insert prompt → insert version（`latest_version_id=0` 不激活）。唯一冲突 → `ErrPromptConflict`。
- `CreateVersion`：tx 内 `SELECT ... FOR UPDATE`（仅 `SupportsRowLock` 的 PG/MySQL；SQLite 不加锁）读未删主行 → insert version；不碰 latest；不存在/已删 → `ErrPromptNotFound`。
- `ActivateVersion`：先预读（不存在/已删 404；`enabled=false` → 请先启用）；`expected==versionID && latest==versionID` 幂等成功不写库；tx 内校验版本存在且 `prompt_id` 匹配 → CAS `WHERE id=? AND latest_version_id=? AND enabled=true AND deleted_at IS NULL`；0 行时事务内 `FOR UPDATE` 重读：已删/禁用返回对应错误，`latest==versionID` 幂等成功，否则 `ErrPromptConflict`。
  - 不同版本并发：1 胜 1 `ErrPromptConflict`；同版本并发：全部幂等成功。
- `Delete`：预读（不存在/已删 404；`enabled=true` → 请先停用）；单条 CAS 软删 `WHERE id=? AND enabled=false AND deleted_at IS NULL`；0 行 → `ErrPromptConflict`。
- `Restore`：预读（Unscoped）必须已删；CAS 清 `deleted_at`、置 `enabled=false`；0 行区分未找到/未删除/并发 conflict。
- `UpdateMeta`：预读 → 校验指针字段 → map 更新（不 CAS）；若并发被删则 0 行 → 复查后 `ErrPromptNotFound`/`ErrPromptConflict`。
- 软删只作用于 `core_prompts`；`core_prompt_versions` 无 `deleted_at`（`gormdao.WithoutSoftDelete()`）。
- 唯一性 `(app, group, key)` 为**全量唯一**（含已软删行）：软删后不能同键新建，只能 `Restore`。

## 三方言与 DAO 约束

参考 DDL 在 `schema/`，通过 `go:embed` 内嵌，由 `Schema(dialect)` / `InitModel` 使用：

| 方言 | 文件 | 要点 |
| --- | --- | --- |
| PostgreSQL | `schema/postgres.sql` | `bigserial` / `timestamptz` / `boolean`；`"group"`、`"key"` 双引号；索引 `CREATE ... IF NOT EXISTS`；`idx_core_prompt_versions_prompt (prompt_id, id DESC)` |
| MySQL | `schema/mysql.sql` | `bigint AUTO_INCREMENT` / `tinyint(1)` / `datetime(3)` / `json` / `text`；反引号包 `group`/`key`/`describe`；唯一键与普通索引写在 `CREATE TABLE` 内 |
| SQLite | `schema/sqlite.sql` | `INTEGER PRIMARY KEY AUTOINCREMENT` / `datetime`；`CREATE ... IF NOT EXISTS` |

索引：`uk_core_prompts_app_group_key (app, group, key)` 唯一、`idx_core_prompts_enabled (enabled)`、`idx_core_prompt_versions_prompt (prompt_id, id DESC)`。
不建物理外键、不写业务 CHECK。

DAO 基座：`dbtools/gormdao` 泛型 Dao（`WithoutSoftDelete` 用于版本表）。
- WHERE 只用 `db.Where(map[string]any{...})` / `clause.Eq` / `clause.Like`；排序列只用 `clause.OrderByColumn`。
- **禁用** `BaseCond.OrderField`、`BaseCond.OrConditions`（裸 SQL 字段/条件拼接，PG 保留字会报错）。
- DAO 代码无反引号手写标识符、无 `Raw`/`Exec`、无 MySQL 专属实体类型（`TestPromptStaticGuards` 静态门禁）。
- 方言判断集中在 `dialect.go`：
  - `IsDuplicate(err)`：PG `23505`、MySQL `1062`、SQLite `UNIQUE constraint failed`；
  - `IsMissingTable(err)`：PG `42P01`、MySQL `1146`、SQLite `no such table`；
  - `SupportsRowLock(db)`：PG / MySQL `true`，SQLite `false`。
- 业务方只感知 `ErrPromptConflict` / `ErrPromptTableMissing` 等哨兵，不感知驱动错误，也不要求开 `TranslateError`。

## 测试

```bash
# 仅 SQLite（PG/MySQL 用例自动 skip）
go test ./prompt/...

# 三方言真跑（本地示例；DSN 必须指向一次性测试库，测试会 DROP/CREATE 两张表）
PROMPT_TEST_PG_DSN='postgres://postgres:123456@127.0.0.1:5432/prompt_v2_test?sslmode=disable' \
PROMPT_TEST_MYSQL_DSN='root:123456@tcp(127.0.0.1:3306)/prompt_v2_test?charset=utf8mb4&parseTime=True&loc=Local' \
go test -count=1 -v ./prompt/...

go vet ./prompt/...
```

- 未设置 `PROMPT_TEST_PG_DSN` / `PROMPT_TEST_MYSQL_DSN` 时对应方言测试 `t.Skip`；CI `.github/workflows/ci.yml` 的 `prompt-tests` job 起 `postgres:18` + `mysql:8.4` service 并注入 DSN，且对 `--- SKIP` 判失败。
- 本地/CI 都需要提前创建 `prompt_test`（或 `prompt_v2_test`）库；测试不建数据库。
- 覆盖：校验/渲染边界（`define`/函数/`{{.}}`/嵌套/default/零值/int 严格/列表/rune 长度/required+default）、Store 建版/发布/回滚/幂等/陈旧 expected/并发（同版本全成功、不同版本 1 胜 1 冲突）/停用/删除/恢复/软删/全量唯一/排序与保留字、`InitModel` 不 ALTER、表缺失、三方言真跑。
- `prompt/guard_test.go` 是包内静态门禁（保留字 DAO 约束、禁止 AutoMigrate、禁止 MySQL 专属实体类型）。

## v1.23 → v1.27 破坏性变更清单

**表结构（重建，不提供自动迁移脚本）**

| 旧（v1.23） | 新（v1.27.15） |
| --- | --- |
| 表 `core_prompt` / `core_prompt_version` | 复数表 `core_prompts` / `core_prompt_versions` |
| `company_id` / `uin` / `created_uin` / `updated_uin` | 全部删除；改 `created_by_uin` / `updated_by_uin` |
| 全局唯一 `code` | 删除；身份改 `app + group + key` 全量唯一（含软删行） |
| `status` tinyint（1/0） | `enabled` boolean（默认 true） |
| 无 `describe` | 新增 `describe varchar(255) NOT NULL DEFAULT ''` |
| `core_prompt_version.variable_keys` 可空 `json.RawMessage` | `variable_keys json NOT NULL`（实体为 `[]VarKey`） |
| 版本表 `deleted_at` / `updated_at` | 删除；版本不可变、不软删 |
| `core_prompt_version` 若干旧索引 | `idx_core_prompt_versions_prompt (prompt_id, id DESC)` |

**Go API**

- 删除：`Renderer` / `NewRenderer` / `Renderer.RenderByCode`；`PromptDao` / `PromptVersionDao` / `PromptCond` / `PromptVersionCond`；`CorePrompt` / `CorePromptVersion` / `CorePromptList` / `CorePromptVersionList`；`PromptStatus` 及常量；`TableNameCorePrompt*` 常量。
- 新增：`Store` 与 `NewStore(db)`（`CreatePrompt` / `CreateVersion` / `ActivateVersion` / `UpdateMeta` / `Delete` / `Restore` / `Get` / `GetByKey` / `List` / `ListVersions` / `GetVersion` / `RenderByKey` / `RenderVersion` / `Preview`）。
- 新增：实体 `Prompt` / `PromptVersion`；入参 `CreatePromptInput` / `CreateVersionInput` / `MetaPatch` / `ListFilter`；错误集 `ErrPromptConflict` / `ErrUnsupportedTemplate` / `ErrInvalidDefault` / `ErrPromptTooLarge` / `ErrPromptTableMissing` / `ErrPromptNotFound` / `ErrPromptDisabled` / `ErrVersionNotFound` 与 `ValidationError`。
- 新增：包级 `prompt.RenderByKey(ctx, app, group, key, values)`（走 `dbtools.Core()`）。
- 新增：`InitDB` / `InitModel` / `Schema`；`InitModel` 从 `AutoMigrate` 改为「缺失才执行参考 DDL」，只建不改。
- 行为变化：`ExtractVariableNames` / `ParseVariableKeys` / `ValidatePromptValue` / `ValidateAndRender` 保留签名但语义收紧（挂 `DefaultFuncMap`、遍历 `define`、拒绝 `{{.}}`/嵌套、rune 计长、int 不截断、可选变量补零值、`[]string` 列表、`ValidationError` 返回）。
- 未保留旧调用方兼容：`v1.23.x` 旧服务继续用旧版本；升级需另做数据迁移（旧表不再读写）。

## 实现口径补充

- `operatorUin` 变参（`ActivateVersion` / `Delete` / `Restore`）：契约的固定参数调用保持可用；传 0/不传不覆盖 `updated_by_uin`。
- `Delete` 在 `enabled=true` 时返回 `ValidationError`（而非新增哨兵错误）；`Restore` 未删除同理；两者都按 40001 处理。
- `ListVersions` / `GetVersion` 对已软删 prompt 返回 `ErrPromptNotFound`（审计/恢复场景按 id 读取已删 prompt 的版本不在本期范围；如需读取可先用 `List(Deleted:true)` 拿主行再 `Restore`）。
- `RenderByKey` 遇到 `latest_version_id=0` 或版本缺失返回 `ErrVersionNotFound`。
- `Trunct` 按 rune 截断；`maxLen<=3` 返回前 `maxLen` 个 rune，否则保留 `maxLen-3` 个 rune 后追加 `...`。`JoinComma` 同时支持 `[]string` 与 `[]any`。
