package model

import (
	"context"
	"strings"

	"github.com/ygpkg/yg-go/dbtools/gormdao"
	"github.com/ygpkg/yg-go/logs"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 本文件是 core_prompts / core_prompt_versions 的 DAO 基座说明（保留为注释禁忌）：
//
//   - 使用 gormdao 泛型 Dao 做 CRUD / 分页 / 软删 / WithTx。
//   - 禁止使用 gormdao.BaseCond.OrderField 与 BaseCond.OrConditions：它们把字段名/条件
//     直接拼进 SQL，group / key 是 SQL 保留字，在 PostgreSQL 会直接语法报错。
//   - 所有 WHERE 条件只用 db.Where(map[string]any{...})、clause.Eq、clause.Like；
//     排序列只用 clause.OrderByColumn（由 GORM 负责方言引用）。
//   - DAO 代码不得出现手写反引号标识符、Raw / Exec 裸 SQL、MySQL 专属实体类型；
//     DDL 只在 prompt/schema/*.sql 与 prompt.InitModel 中执行。
//   - 版本表没有 deleted_at，用 gormdao.WithoutSoftDelete 构造 Dao；
//     prompt 表使用默认软删 Dao，deleted=true 通过 BaseCond.IsDelete 走 Unscoped。

// PromptRepo 封装两表的 gormdao 访问。它只在 prompt/model 内部使用，
// 业务方通过 prompt.Store 调用，不直接接触 gormdao 类型。
type PromptRepo struct {
	db       *gorm.DB
	prompts  *gormdao.Dao[Prompt, []Prompt, uint]
	versions *gormdao.Dao[PromptVersion, []PromptVersion, uint]
}

// NewPromptRepo 构造 PromptRepo。
func NewPromptRepo(db *gorm.DB) *PromptRepo {
	return &PromptRepo{
		db:       db,
		prompts:  gormdao.NewDao[Prompt, []Prompt, uint](TableNamePrompt, "core_prompts", db),
		versions: gormdao.NewDao[PromptVersion, []PromptVersion, uint](TableNamePromptVersion, "core_prompt_versions", db, gormdao.WithoutSoftDelete()),
	}
}

// WithTx 返回绑定到指定事务的新 PromptRepo。
func (r *PromptRepo) WithTx(tx *gorm.DB) *PromptRepo {
	return &PromptRepo{
		db:       tx,
		prompts:  r.prompts.WithTx(tx),
		versions: r.versions.WithTx(tx),
	}
}

// DB 返回带上下文的 gorm.DB，供 CAS 等显式条件更新使用。
func (r *PromptRepo) DB(ctx context.Context) *gorm.DB {
	return r.db.WithContext(ctx)
}

// InsertPrompt 插入主记录。唯一键冲突由调用方通过方言错误判定映射。
func (r *PromptRepo) InsertPrompt(ctx context.Context, entity *Prompt) error {
	return r.prompts.Insert(ctx, entity)
}

// InsertVersion 插入不可变版本记录。
func (r *PromptRepo) InsertVersion(ctx context.Context, entity *PromptVersion) error {
	return r.versions.Insert(ctx, entity)
}

// GetPrompt 按主键查询未删除的 prompt；不存在返回 (nil, nil)。
func (r *PromptRepo) GetPrompt(ctx context.Context, id uint) (*Prompt, error) {
	return r.prompts.GetByID(ctx, id)
}

// GetPromptUnscoped 按主键查询，包含已软删记录；不存在返回 (nil, nil)。
func (r *PromptRepo) GetPromptUnscoped(ctx context.Context, id uint) (*Prompt, error) {
	return r.prompts.GetByCond(ctx, &promptByIDCond{
		BaseCond: gormdao.BaseCond{IsDelete: true},
		id:       id,
	})
}

// GetPromptByKey 按 app + group + key 查询未删除的 prompt；不存在返回 (nil, nil)。
func (r *PromptRepo) GetPromptByKey(ctx context.Context, app, group, key string) (*Prompt, error) {
	return r.prompts.GetByCond(ctx, &promptByKeyCond{app: app, group: group, key: key})
}

// ListPrompts 分页查询 prompt。
func (r *PromptRepo) ListPrompts(ctx context.Context, filter *ListFilter) ([]Prompt, int64, error) {
	return r.prompts.GetPageListByCond(ctx, filter)
}

// GetVersion 按主键查询版本；不存在返回 (nil, nil)。
func (r *PromptRepo) GetVersion(ctx context.Context, id uint) (*PromptVersion, error) {
	return r.versions.GetByID(ctx, id)
}

// ListVersions 分页查询某 prompt 的版本，按 id DESC 倒序。
func (r *PromptRepo) ListVersions(ctx context.Context, promptID uint, offset, limit int) ([]PromptVersion, int64, error) {
	cond := &versionListCond{
		BaseCond: gormdao.BaseCond{Offset: offset, Limit: limit},
		promptID: promptID,
	}
	return r.versions.GetPageListByCond(ctx, cond)
}

// promptByIDCond 按主键查询（Unscoped）。
type promptByIDCond struct {
	gormdao.BaseCond
	id uint
}

// BuildCondition 只使用 clause.Eq 引用主键列。
func (c *promptByIDCond) BuildCondition(db *gorm.DB, tableName string) {
	db.Where(clause.Eq{Column: clause.Column{Table: tableName, Name: "id"}, Value: c.id})
}

// promptByKeyCond 按 app + group + key 查询；map 条件由 GORM 负责引用保留字列名。
type promptByKeyCond struct {
	app   string
	group string
	key   string
}

// BuildCondition 只使用 map 条件。
func (c *promptByKeyCond) BuildCondition(db *gorm.DB, _ string) {
	db.Where(map[string]any{"app": c.app, "group": c.group, "key": c.key})
}

// GetOffsetInfo 实现 gormdao.Cond（无分页）。
func (c *promptByKeyCond) GetOffsetInfo() (int, int) { return 0, 0 }

// ListFilter 是 core_prompts 的查询条件，实现 gormdao.Cond。
//
// 分页与软删复用 gormdao.BaseCond：IsDelete=true 时 gormdao 通过 Unscoped 取消
// deleted_at IS NULL 过滤；此时 BuildCondition 额外加上 deleted_at IS NOT NULL，
// 使 deleted=true 只列出已软删记录。deleted=false 时由 gormdao 默认的
// deleted_at IS NULL 过滤已删记录。
type ListFilter struct {
	gormdao.BaseCond
	App     string
	Group   string
	Keyword string
	Enabled *bool
	Sort    string
}

// NewListFilter 构造 ListFilter。deleted=true 设置 BaseCond.IsDelete。
func NewListFilter(app, group, keyword string, enabled *bool, deleted bool, offset, limit int, sort string) *ListFilter {
	return &ListFilter{
		BaseCond: gormdao.BaseCond{
			IsDelete: deleted,
			Offset:   offset,
			Limit:    limit,
		},
		App:     app,
		Group:   group,
		Keyword: keyword,
		Enabled: enabled,
		Sort:    sort,
	}
}

// IncludeDeleted 实现 gormdao 的软删判定接口：deleted=true 时包含已删记录。
func (f *ListFilter) IncludeDeleted() bool {
	return f != nil && f.BaseCond.IsDelete
}

// BuildCondition 只使用 map / clause.Like / clause.OrderByColumn，绝不设置
// BaseCond.OrderField 或 BaseCond.OrConditions（裸 SQL 字段拼接）。
func (f *ListFilter) BuildCondition(db *gorm.DB, tableName string) {
	if f == nil {
		return
	}
	conds := make(map[string]any, 3)
	if f.App != "" {
		conds["app"] = f.App
	}
	if f.Group != "" {
		conds["group"] = f.Group
	}
	if f.Enabled != nil {
		conds["enabled"] = *f.Enabled
	}
	if len(conds) > 0 {
		db.Where(conds)
	}
	if f.Keyword != "" {
		// name 前缀匹配。clause.Like 的列名由 GORM 按方言引用。
		db.Where(clause.Like{
			Column: clause.Column{Table: tableName, Name: "name"},
			Value:  f.Keyword + "%",
		})
	}
	if f.BaseCond.IsDelete {
		// deleted=true：只列已软删记录（gormdao 已根据 IncludeDeleted 取消默认软删过滤）。
		db.Where(clause.Neq{
			Column: clause.Column{Table: tableName, Name: "deleted_at"},
			Value:  nil,
		})
	}
	field, desc, ok := parseSort(f.Sort)
	if !ok {
		logs.Warnf("[prompt] invalid sort %q, fallback to id desc", f.Sort)
		field, desc = "id", true
	}
	db.Order(clause.OrderByColumn{
		Column: clause.Column{Table: tableName, Name: field},
		Desc:   desc,
	})
}

// allowedSortFields 是排序字段白名单；只允许这些列名进入 clause.OrderByColumn。
var allowedSortFields = map[string]struct{}{
	"id":         {},
	"created_at": {},
	"updated_at": {},
	"name":       {},
	"enabled":    {},
	"app":        {},
	"group":      {},
	"key":        {},
}

// parseSort 解析排序表达式：<field>、<field> asc|desc、<field>:asc|desc 或 -<field>。
// 空字符串默认 id desc；非法字段或方向返回 ok=false，由调用方忽略并打 WARN。
func parseSort(sort string) (field string, desc bool, ok bool) {
	s := strings.ToLower(strings.TrimSpace(sort))
	if s == "" {
		return "id", true, true
	}
	if strings.HasPrefix(s, "-") {
		desc = true
		s = strings.TrimSpace(strings.TrimPrefix(s, "-"))
	}
	parts := strings.Fields(s)
	switch len(parts) {
	case 1:
		if field, dir, found := strings.Cut(parts[0], ":"); found {
			if dir != "asc" && dir != "desc" {
				return "", false, false
			}
			desc = desc || dir == "desc"
			parts[0] = field
		}
	case 2:
		if parts[1] != "asc" && parts[1] != "desc" {
			return "", false, false
		}
		desc = desc || parts[1] == "desc"
	default:
		return "", false, false
	}
	if _, allowed := allowedSortFields[parts[0]]; !allowed {
		return "", false, false
	}
	return parts[0], desc, true
}

// versionListCond 是版本列表条件；版本表无 deleted_at，Dao 已关闭软删。
type versionListCond struct {
	gormdao.BaseCond
	promptID uint
}

// BuildCondition 只使用 map 条件，按 id DESC 排序（对应 idx_core_prompt_versions_prompt）。
func (c *versionListCond) BuildCondition(db *gorm.DB, tableName string) {
	db.Where(map[string]any{"prompt_id": c.promptID})
	db.Order(clause.OrderByColumn{
		Column: clause.Column{Table: tableName, Name: "id"},
		Desc:   true,
	})
}
