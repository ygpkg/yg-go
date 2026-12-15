package prompt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/ygpkg/yg-go/prompt/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Store 是 prompt 包唯一的公开数据入口：事务、行锁与 CAS 都在这里完成。
// 调用方不需要感知 gormdao、驱动错误或方言差异。
type Store struct {
	db *gorm.DB
}

// NewStore 用给定连接构造 Store；db 可以是 PostgreSQL / MySQL / SQLite。
func NewStore(db *gorm.DB) *Store {
	return &Store{db: db}
}

// CreatePromptInput 是 CreatePrompt 的入参。
type CreatePromptInput struct {
	App          string
	Group        string
	Key          string
	Name         string
	Describe     string
	Content      string
	VariableKeys []model.VarKey
	CreatedByUin uint
}

// CreateVersionInput 是 CreateVersion 的入参。
type CreateVersionInput struct {
	Content      string
	VariableKeys []model.VarKey
	CreatedByUin uint
}

// MetaPatch 是 UpdateMeta 的入参；指针为 nil 表示不修改该字段。
// app / group / key 建后不可改，因此不在此结构体中。
type MetaPatch struct {
	Name         *string
	Describe     *string
	Enabled      *bool
	UpdatedByUin uint
}

// ListFilter 是 List 的查询条件。
//
//	App / Group: 精确筛选
//	Keyword:    name 前缀匹配
//	Enabled:    nil 不筛选；否则按 true/false 筛选
//	Deleted:    false 列未删记录（默认）；true 只列已软删记录（用于恢复）
//	Offset/Limit: 分页；Limit<=0 表示不分页（gormdao 上限 1000）
//	Sort:       <field> [asc|desc]，field 限于 id|created_at|updated_at|name|enabled|app|group|key；
//	            缺省或非法时回退 id desc 并打 WARN
type ListFilter struct {
	App     string
	Group   string
	Keyword string
	Enabled *bool
	Deleted bool
	Offset  int
	Limit   int
	Sort    string
}

var metaKeyPattern = regexp.MustCompile("^[a-z][a-z0-9_.-]{1,63}$")

func validateMetaKeys(app, group, key string) error {
	if !metaKeyPattern.MatchString(app) {
		return model.NewValidationError("app", model.CodeInvalidApp,
			"app 格式不合法：需匹配 ^[a-z][a-z0-9_.-]{1,63}$", nil)
	}
	if !metaKeyPattern.MatchString(group) {
		return model.NewValidationError("group", model.CodeInvalidGroup,
			"group 格式不合法：需匹配 ^[a-z][a-z0-9_.-]{1,63}$", nil)
	}
	if !metaKeyPattern.MatchString(key) {
		return model.NewValidationError("key", model.CodeInvalidKey,
			"key 格式不合法：需匹配 ^[a-z][a-z0-9_.-]{1,63}$", nil)
	}
	return nil
}

func validateName(name string) error {
	n := utf8.RuneCountInString(name)
	if n < 1 || n > model.MaxNameRunes {
		return model.NewValidationError("name", model.CodeInvalidName,
			fmt.Sprintf("name 长度需为 1–%d 个字符", model.MaxNameRunes), nil)
	}
	return nil
}

func validateDescribe(describe string) error {
	if utf8.RuneCountInString(describe) > model.MaxDescribeRunes {
		return model.NewValidationError("describe", model.CodeInvalidDescribe,
			fmt.Sprintf("describe 不能超过 %d 个字符", model.MaxDescribeRunes), nil)
	}
	return nil
}

// normalizeVarKeys 复制声明切片并规范空值：无变量序列化为 []，enum_values 规范为 [] 而非 null。
func normalizeVarKeys(keys []model.VarKey) []model.VarKey {
	out := make([]model.VarKey, len(keys))
	copy(out, keys)
	for i := range out {
		if out[i].EnumValues == nil {
			out[i].EnumValues = []string{}
		}
	}
	return out
}

func firstUin(uins []uint) uint {
	if len(uins) == 0 {
		return 0
	}
	return uins[0]
}

// mapStoreError 把方言相关的驱动错误归一为包级哨兵错误。
func mapStoreError(err error) error {
	if err == nil {
		return nil
	}
	if IsDuplicate(err) {
		return fmt.Errorf("%w: %v", model.ErrPromptConflict, err)
	}
	if IsMissingTable(err) {
		return fmt.Errorf("%w: %v", model.ErrPromptTableMissing, err)
	}
	return err
}

func promptDisabledError() error {
	return model.NewValidationError("enabled", model.CodePromptDisabled, "请先启用", model.ErrPromptDisabled)
}

func promptEnabledError() error {
	return model.NewValidationError("enabled", model.CodePromptEnabled, "请先停用", nil)
}

func promptNotDeletedError() error {
	return model.NewValidationError("id", model.CodePromptNotDeleted, "prompt 未删除，无需恢复", nil)
}

func (s *Store) lookupPrompt(ctx context.Context, repo *model.PromptRepo, id uint) (*model.Prompt, error) {
	p, err := repo.GetPrompt(ctx, id)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if p == nil {
		return nil, model.ErrPromptNotFound
	}
	return p, nil
}

// CreatePrompt 在事务内插入主记录与首版：首版不激活（latest_version_id=0）。
// 同一 app+group+key（含已软删行）已存在时返回 ErrPromptConflict。
func (s *Store) CreatePrompt(ctx context.Context, in CreatePromptInput) (*model.Prompt, *model.PromptVersion, error) {
	if err := validateMetaKeys(in.App, in.Group, in.Key); err != nil {
		return nil, nil, err
	}
	if err := validateName(in.Name); err != nil {
		return nil, nil, err
	}
	if err := validateDescribe(in.Describe); err != nil {
		return nil, nil, err
	}
	keys := normalizeVarKeys(in.VariableKeys)
	if err := model.ValidateVariableKeys(ctx, in.Content, keys); err != nil {
		return nil, nil, err
	}

	var (
		outPrompt  *model.Prompt
		outVersion *model.PromptVersion
	)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		repo := model.NewPromptRepo(tx)
		p := &model.Prompt{
			App:             in.App,
			Group:           in.Group,
			Key:             in.Key,
			Name:            in.Name,
			Describe:        in.Describe,
			LatestVersionID: 0,
			Enabled:         true,
			CreatedByUin:    in.CreatedByUin,
			UpdatedByUin:    in.CreatedByUin,
		}
		if err := repo.InsertPrompt(ctx, p); err != nil {
			return err
		}
		v := &model.PromptVersion{
			PromptID:     p.ID,
			Content:      in.Content,
			VariableKeys: keys,
			CreatedByUin: in.CreatedByUin,
		}
		if err := repo.InsertVersion(ctx, v); err != nil {
			return err
		}
		outPrompt, outVersion = p, v
		return nil
	})
	if err != nil {
		return nil, nil, mapStoreError(err)
	}
	return outPrompt, outVersion, nil
}

// CreateVersion 在事务内校验主行存在（未删）并插入新版本，不修改 latest_version_id。
// 支持行锁的方言（PG/MySQL）使用 SELECT ... FOR UPDATE；SQLite 不加锁。
func (s *Store) CreateVersion(ctx context.Context, promptID uint, in CreateVersionInput) (*model.PromptVersion, error) {
	keys := normalizeVarKeys(in.VariableKeys)
	if err := model.ValidateVariableKeys(ctx, in.Content, keys); err != nil {
		return nil, err
	}

	var out *model.PromptVersion
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current model.Prompt
		q := tx.Model(&model.Prompt{}).Where(map[string]any{"id": promptID})
		if SupportsRowLock(tx) {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Take(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return model.ErrPromptNotFound
			}
			return err
		}
		repo := model.NewPromptRepo(tx)
		v := &model.PromptVersion{
			PromptID:     promptID,
			Content:      in.Content,
			VariableKeys: keys,
			CreatedByUin: in.CreatedByUin,
		}
		if err := repo.InsertVersion(ctx, v); err != nil {
			return err
		}
		out = v
		return nil
	})
	if err != nil {
		return nil, mapStoreError(err)
	}
	return out, nil
}

// ActivateVersion 以 expectedLatest 为 CAS 条件把 prompt 的生效版本切到 versionID。
//
//   - prompt 不存在/已删：ErrPromptNotFound
//   - enabled=false：ValidationError(code=prompt_disabled) 包装 ErrPromptDisabled（映射 40001「请先启用」）
//   - expectedLatest == versionID 且 latest == versionID：幂等成功（不写库）
//   - CAS 0 行后事务内重读：已删/禁用返回对应错误；latest == versionID 幂等成功；否则 ErrPromptConflict
//
// 可选 operatorUin：传入时写入 updated_by_uin；省略（0）时不覆盖原值。
func (s *Store) ActivateVersion(ctx context.Context, promptID, versionID, expectedLatest uint, operatorUin ...uint) error {
	if promptID == 0 {
		return model.ErrPromptNotFound
	}
	uin := firstUin(operatorUin)

	repo := model.NewPromptRepo(s.db)
	current, err := s.lookupPrompt(ctx, repo, promptID)
	if err != nil {
		return err
	}
	if !current.Enabled {
		return promptDisabledError()
	}
	if versionID == 0 {
		return model.ErrVersionNotFound
	}
	if expectedLatest == versionID && current.LatestVersionID == versionID {
		return nil
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		txRepo := model.NewPromptRepo(tx)
		version, err := txRepo.GetVersion(ctx, versionID)
		if err != nil {
			return err
		}
		if version == nil || version.PromptID != promptID {
			return model.ErrVersionNotFound
		}

		updates := map[string]any{
			"latest_version_id": versionID,
			"updated_at":        time.Now(),
		}
		if uin != 0 {
			updates["updated_by_uin"] = uin
		}
		res := tx.Model(&model.Prompt{}).
			Where(map[string]any{
				"id":                promptID,
				"latest_version_id": expectedLatest,
				"enabled":           true,
			}).
			Where(clause.Eq{Column: clause.Column{Name: "deleted_at"}, Value: nil}).
			Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			return nil
		}

		// CAS 0 行：事务内重读（支持行锁的方言加 FOR UPDATE）。
		var latest model.Prompt
		read := tx.Unscoped().Model(&model.Prompt{}).Where(map[string]any{"id": promptID})
		if SupportsRowLock(tx) {
			read = read.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := read.Take(&latest).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return model.ErrPromptNotFound
			}
			return err
		}
		if latest.DeletedAt.Valid {
			return model.ErrPromptNotFound
		}
		if !latest.Enabled {
			return promptDisabledError()
		}
		if latest.LatestVersionID == versionID {
			return nil
		}
		return model.ErrPromptConflict
	})
	return mapStoreError(err)
}

// UpdateMeta 只允许修改 name / describe / enabled（指针为 nil 表示不改）。
// app / group / key 建后不可改。
func (s *Store) UpdateMeta(ctx context.Context, promptID uint, patch MetaPatch) (*model.Prompt, error) {
	repo := model.NewPromptRepo(s.db)
	current, err := s.lookupPrompt(ctx, repo, promptID)
	if err != nil {
		return nil, err
	}
	if patch.Name == nil && patch.Describe == nil && patch.Enabled == nil {
		return current, nil
	}

	updates := map[string]any{"updated_at": time.Now()}
	if patch.Name != nil {
		if err := validateName(*patch.Name); err != nil {
			return nil, err
		}
		updates["name"] = *patch.Name
	}
	if patch.Describe != nil {
		if err := validateDescribe(*patch.Describe); err != nil {
			return nil, err
		}
		updates["describe"] = *patch.Describe
	}
	if patch.Enabled != nil {
		updates["enabled"] = *patch.Enabled
	}
	if patch.UpdatedByUin != 0 {
		updates["updated_by_uin"] = patch.UpdatedByUin
	}

	res := s.db.WithContext(ctx).Model(&model.Prompt{}).
		Where(map[string]any{"id": promptID}).
		Updates(updates)
	if res.Error != nil {
		return nil, mapStoreError(res.Error)
	}
	if res.RowsAffected == 0 {
		latest, e := repo.GetPromptUnscoped(ctx, promptID)
		if e != nil {
			return nil, mapStoreError(e)
		}
		if latest == nil || latest.DeletedAt.Valid {
			return nil, model.ErrPromptNotFound
		}
		return nil, model.ErrPromptConflict
	}

	out, err := repo.GetPrompt(ctx, promptID)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if out == nil {
		return nil, model.ErrPromptNotFound
	}
	return out, nil
}

// Delete 要求 prompt 已停用；单条 CAS 软删（deleted_at=now）。
// enabled=true 时返回 ValidationError(code=prompt_enabled)（映射 40001「请先停用」）。
func (s *Store) Delete(ctx context.Context, promptID uint, operatorUin ...uint) error {
	uin := firstUin(operatorUin)
	repo := model.NewPromptRepo(s.db)
	current, err := s.lookupPrompt(ctx, repo, promptID)
	if err != nil {
		return err
	}
	if current.Enabled {
		return promptEnabledError()
	}

	now := time.Now()
	updates := map[string]any{
		"deleted_at": now,
		"updated_at": now,
	}
	if uin != 0 {
		updates["updated_by_uin"] = uin
	}
	res := s.db.WithContext(ctx).Model(&model.Prompt{}).
		Where(map[string]any{"id": promptID, "enabled": false}).
		Where(clause.Eq{Column: clause.Column{Name: "deleted_at"}, Value: nil}).
		Updates(updates)
	if res.Error != nil {
		return mapStoreError(res.Error)
	}
	if res.RowsAffected == 0 {
		return model.ErrPromptConflict
	}
	return nil
}

// Restore 只接受已软删的 prompt：清 deleted_at 并保持 enabled=false。
// 未删除时返回 ValidationError(code=prompt_not_deleted)；不存在返回 ErrPromptNotFound。
func (s *Store) Restore(ctx context.Context, promptID uint, operatorUin ...uint) (*model.Prompt, error) {
	uin := firstUin(operatorUin)
	repo := model.NewPromptRepo(s.db)
	current, err := repo.GetPromptUnscoped(ctx, promptID)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if current == nil {
		return nil, model.ErrPromptNotFound
	}
	if !current.DeletedAt.Valid {
		return nil, promptNotDeletedError()
	}

	now := time.Now()
	updates := map[string]any{
		"deleted_at": nil,
		"enabled":    false,
		"updated_at": now,
	}
	if uin != 0 {
		updates["updated_by_uin"] = uin
	}
	res := s.db.WithContext(ctx).Unscoped().Model(&model.Prompt{}).
		Where(map[string]any{"id": promptID}).
		Where(clause.Neq{Column: clause.Column{Name: "deleted_at"}, Value: nil}).
		Updates(updates)
	if res.Error != nil {
		return nil, mapStoreError(res.Error)
	}
	if res.RowsAffected == 0 {
		latest, e := repo.GetPromptUnscoped(ctx, promptID)
		if e != nil {
			return nil, mapStoreError(e)
		}
		if latest == nil {
			return nil, model.ErrPromptNotFound
		}
		if !latest.DeletedAt.Valid {
			return nil, promptNotDeletedError()
		}
		return nil, model.ErrPromptConflict
	}

	out, err := repo.GetPrompt(ctx, promptID)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if out == nil {
		return nil, model.ErrPromptNotFound
	}
	return out, nil
}

// Get 按主键读取未删除的 prompt。
func (s *Store) Get(ctx context.Context, id uint) (*model.Prompt, error) {
	return s.lookupPrompt(ctx, model.NewPromptRepo(s.db), id)
}

// GetByKey 按 app + group + key 读取未删除、未禁用状态无关的 prompt。
func (s *Store) GetByKey(ctx context.Context, app, group, key string) (*model.Prompt, error) {
	if app == "" || group == "" || key == "" {
		return nil, model.ErrPromptNotFound
	}
	p, err := model.NewPromptRepo(s.db).GetPromptByKey(ctx, app, group, key)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if p == nil {
		return nil, model.ErrPromptNotFound
	}
	return p, nil
}

// List 分页查询 prompt 列表。
func (s *Store) List(ctx context.Context, filter ListFilter) ([]model.Prompt, int64, error) {
	cond := model.NewListFilter(
		filter.App, filter.Group, filter.Keyword, filter.Enabled,
		filter.Deleted, filter.Offset, filter.Limit, filter.Sort,
	)
	items, total, err := model.NewPromptRepo(s.db).ListPrompts(ctx, cond)
	if err != nil {
		return nil, 0, mapStoreError(err)
	}
	if items == nil {
		items = []model.Prompt{}
	}
	return items, total, nil
}

// ListVersions 分页列出某 prompt 的版本（按 id DESC，含正文；接口层可裁剪）。
func (s *Store) ListVersions(ctx context.Context, promptID uint, offset, limit int) ([]model.PromptVersion, int64, error) {
	repo := model.NewPromptRepo(s.db)
	current, err := s.lookupPrompt(ctx, repo, promptID)
	if err != nil {
		return nil, 0, err
	}
	_ = current
	items, total, err := repo.ListVersions(ctx, promptID, offset, limit)
	if err != nil {
		return nil, 0, mapStoreError(err)
	}
	if items == nil {
		items = []model.PromptVersion{}
	}
	return items, total, nil
}

// GetVersion 读取指定 prompt 下的某个版本；版本不存在或不属于该 prompt 返回 ErrVersionNotFound。
func (s *Store) GetVersion(ctx context.Context, promptID, versionID uint) (*model.PromptVersion, error) {
	repo := model.NewPromptRepo(s.db)
	if _, err := s.lookupPrompt(ctx, repo, promptID); err != nil {
		return nil, err
	}
	v, err := repo.GetVersion(ctx, versionID)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if v == nil || v.PromptID != promptID {
		return nil, model.ErrVersionNotFound
	}
	return v, nil
}

// RenderByKey 按 app + group + key 查找生效版本并校验渲染。
// 主表未找到返回 ErrPromptNotFound；停用返回包装 ErrPromptDisabled 的 ValidationError；
// 无生效版本或版本缺失返回 ErrVersionNotFound；表缺失返回 ErrPromptTableMissing。
func (s *Store) RenderByKey(ctx context.Context, app, group, key string, values map[string]any) (string, error) {
	p, err := s.GetByKey(ctx, app, group, key)
	if err != nil {
		return "", err
	}
	if !p.Enabled {
		return "", promptDisabledError()
	}
	if p.LatestVersionID == 0 {
		return "", fmt.Errorf("%w: prompt_id=%d latest_version_id=0", model.ErrVersionNotFound, p.ID)
	}
	v, err := model.NewPromptRepo(s.db).GetVersion(ctx, p.LatestVersionID)
	if err != nil {
		return "", mapStoreError(err)
	}
	if v == nil || v.PromptID != p.ID {
		return "", fmt.Errorf("%w: prompt_id=%d version_id=%d", model.ErrVersionNotFound, p.ID, p.LatestVersionID)
	}
	return model.ValidateAndRender(ctx, v.Content, v.VariableKeys, values)
}

// RenderVersion 渲染指定版本（不要求该版本当前生效）。
func (s *Store) RenderVersion(ctx context.Context, versionID uint, values map[string]any) (string, error) {
	v, err := model.NewPromptRepo(s.db).GetVersion(ctx, versionID)
	if err != nil {
		return "", mapStoreError(err)
	}
	if v == nil {
		return "", model.ErrVersionNotFound
	}
	return model.ValidateAndRender(ctx, v.Content, v.VariableKeys, values)
}

// Preview 校验草稿正文/变量声明并渲染，不读写数据库。
func (s *Store) Preview(ctx context.Context, content string, keys []model.VarKey, values map[string]any) (string, error) {
	normalized := normalizeVarKeys(keys)
	if values != nil {
		if raw, err := json.Marshal(values); err == nil && len(raw) > model.MaxPreviewValuesBytes {
			return "", model.NewValidationError("values", model.CodeTooLarge,
				fmt.Sprintf("预览值超过 %d 字节上限", model.MaxPreviewValuesBytes), model.ErrPromptTooLarge)
		}
	}
	return model.ValidateAndRender(ctx, content, normalized, values)
}
