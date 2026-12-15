package prompt_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ygpkg/yg-go/prompt"
	"github.com/ygpkg/yg-go/prompt/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openSQLiteDB(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prompt.db")
	db, err := gorm.Open(sqlite.Open(path+"?_busy_timeout=5000&_journal_mode=WAL"), &gorm.Config{
		Logger: logger.Discard,
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite db handle: %v", err)
	}
	// SQLite 单测串行执行（设计约定：SQLite 不依赖行锁）。
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func newSQLiteStore(t *testing.T) (*prompt.Store, *gorm.DB) {
	t.Helper()
	db := openSQLiteDB(t)
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel: %v", err)
	}
	return prompt.NewStore(db), db
}

func mustCreatePrompt(t *testing.T, s *prompt.Store, app, group, key, name, content string, keys []prompt.VarKey) (*prompt.Prompt, *prompt.PromptVersion) {
	t.Helper()
	p, v, err := s.CreatePrompt(context.Background(), prompt.CreatePromptInput{
		App: app, Group: group, Key: key, Name: name,
		Content: content, VariableKeys: keys, CreatedByUin: 1001,
	})
	if err != nil {
		t.Fatalf("CreatePrompt(%s/%s/%s): %v", app, group, key, err)
	}
	return p, v
}

func mustCreateVersion(t *testing.T, s *prompt.Store, promptID uint, content string, keys []prompt.VarKey) *prompt.PromptVersion {
	t.Helper()
	v, err := s.CreateVersion(context.Background(), promptID, prompt.CreateVersionInput{
		Content: content, VariableKeys: keys, CreatedByUin: 1002,
	})
	if err != nil {
		t.Fatalf("CreateVersion(prompt=%d): %v", promptID, err)
	}
	return v
}

func mustActivate(t *testing.T, s *prompt.Store, promptID, versionID, expected uint, uin uint) {
	t.Helper()
	if err := s.ActivateVersion(context.Background(), promptID, versionID, expected, uin); err != nil {
		t.Fatalf("ActivateVersion(prompt=%d version=%d expected=%d): %v", promptID, versionID, expected, err)
	}
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

func assertFieldError(t *testing.T, err error, wantIs error, wantField, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error, got nil (field=%q code=%q)", wantField, wantCode)
	}
	if wantIs != nil && !errors.Is(err, wantIs) {
		t.Fatalf("errors.Is(%v, %v)=false; err=%v", err, wantIs, err)
	}
	var ve *prompt.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *prompt.ValidationError, got %T: %v", err, err)
	}
	if wantField != "" && ve.Field != wantField {
		t.Errorf("Field=%q, want %q (err=%v)", ve.Field, wantField, err)
	}
	if wantCode != "" && ve.Code != wantCode {
		t.Errorf("Code=%q, want %q (err=%v)", ve.Code, wantCode, err)
	}
}

func TestStoreCreatePromptAndVersionLifecycle(t *testing.T) {
	ctx := context.Background()
	s, _ := newSQLiteStore(t)
	keys := []prompt.VarKey{{Name: "Name", Type: prompt.VarKeyTypeString, Required: true}}

	p, v1 := mustCreatePrompt(t, s, "mutistitch", "image_generation", "pattern", "Pattern Prompt", "Hello {{.Name}}", keys)
	if p.ID == 0 || v1.ID == 0 {
		t.Fatalf("expected non-zero ids, got prompt=%d version=%d", p.ID, v1.ID)
	}
	if p.LatestVersionID != 0 {
		t.Fatalf("CreatePrompt must not activate first version, latest=%d", p.LatestVersionID)
	}
	if !p.Enabled {
		t.Fatalf("new prompt should be enabled")
	}
	if p.CreatedByUin != 1001 || p.UpdatedByUin != 1001 {
		t.Fatalf("unexpected creator uins: %d/%d", p.CreatedByUin, p.UpdatedByUin)
	}
	if v1.PromptID != p.ID || v1.Content != "Hello {{.Name}}" || len(v1.VariableKeys) != 1 || v1.CreatedByUin != 1001 {
		t.Fatalf("unexpected version: %#v", v1)
	}
	if v1.CreatedAt.IsZero() {
		t.Fatalf("version CreatedAt not populated")
	}

	got, err := s.Get(ctx, p.ID)
	if err != nil || got.ID != p.ID {
		t.Fatalf("Get: got=%v err=%v", got, err)
	}
	gotByKey, err := s.GetByKey(ctx, "mutistitch", "image_generation", "pattern")
	if err != nil || gotByKey.ID != p.ID {
		t.Fatalf("GetByKey: got=%v err=%v", gotByKey, err)
	}
	if _, err := s.GetByKey(ctx, "mutistitch", "image_generation", "missing"); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("GetByKey missing err=%v, want ErrPromptNotFound", err)
	}
	if _, err := s.Get(ctx, 99999); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("Get missing err=%v, want ErrPromptNotFound", err)
	}

	items, total, err := s.List(ctx, prompt.ListFilter{})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != p.ID {
		t.Fatalf("List: items=%v total=%d err=%v", items, total, err)
	}

	versions, vtotal, err := s.ListVersions(ctx, p.ID, 0, 10)
	if err != nil || vtotal != 1 || len(versions) != 1 || versions[0].ID != v1.ID {
		t.Fatalf("ListVersions: versions=%v total=%d err=%v", versions, vtotal, err)
	}
	if _, err := s.GetVersion(ctx, p.ID, v1.ID); err != nil {
		t.Fatalf("GetVersion: %v", err)
	}
	if _, err := s.GetVersion(ctx, p.ID, 99999); !errors.Is(err, prompt.ErrVersionNotFound) {
		t.Fatalf("GetVersion missing err=%v", err)
	}

	// 未发布时 RenderByKey 返回 ErrVersionNotFound。
	if _, err := s.RenderByKey(ctx, "mutistitch", "image_generation", "pattern", map[string]any{"Name": "Ada"}); !errors.Is(err, prompt.ErrVersionNotFound) {
		t.Fatalf("RenderByKey before activate err=%v, want ErrVersionNotFound", err)
	}

	// 新建版本不切换 latest。
	v2 := mustCreateVersion(t, s, p.ID, "Hi {{.Name}}", keys)
	after, _ := s.Get(ctx, p.ID)
	if after.LatestVersionID != 0 {
		t.Fatalf("CreateVersion must not touch latest, got %d", after.LatestVersionID)
	}
	versions, vtotal, err = s.ListVersions(ctx, p.ID, 0, 10)
	if err != nil || vtotal != 2 || len(versions) != 2 {
		t.Fatalf("ListVersions after create: %v total=%d err=%v", versions, vtotal, err)
	}
	if versions[0].ID != v2.ID || versions[1].ID != v1.ID {
		t.Fatalf("ListVersions should be id DESC: got ids %d,%d", versions[0].ID, versions[1].ID)
	}

	// 激活 v1。
	mustActivate(t, s, p.ID, v1.ID, 0, 1003)
	after, _ = s.Get(ctx, p.ID)
	if after.LatestVersionID != v1.ID || after.UpdatedByUin != 1003 {
		t.Fatalf("after activate: latest=%d updated_by=%d", after.LatestVersionID, after.UpdatedByUin)
	}
	rendered, err := s.RenderByKey(ctx, "mutistitch", "image_generation", "pattern", map[string]any{"Name": "Ada"})
	if err != nil || rendered != "Hello Ada" {
		t.Fatalf("RenderByKey = %q err=%v", rendered, err)
	}
	rendered, err = s.RenderVersion(ctx, v2.ID, map[string]any{"Name": "Ada"})
	if err != nil || rendered != "Hi Ada" {
		t.Fatalf("RenderVersion = %q err=%v", rendered, err)
	}
	if _, err := s.RenderVersion(ctx, 99999, nil); !errors.Is(err, prompt.ErrVersionNotFound) {
		t.Fatalf("RenderVersion missing err=%v", err)
	}

	// 同一版本重复发布幂等（expected==versionID；以及陈旧 expected 但 latest==versionID）。
	mustActivate(t, s, p.ID, v1.ID, v1.ID, 1004)
	mustActivate(t, s, p.ID, v1.ID, 0, 1004)

	// 激活 v2，再回滚 v1。
	mustActivate(t, s, p.ID, v2.ID, v1.ID, 1005)
	rendered, _ = s.RenderByKey(ctx, "mutistitch", "image_generation", "pattern", map[string]any{"Name": "Ada"})
	if rendered != "Hi Ada" {
		t.Fatalf("after activate v2 render=%q", rendered)
	}
	mustActivate(t, s, p.ID, v1.ID, v2.ID, 1006)
	rendered, _ = s.RenderByKey(ctx, "mutistitch", "image_generation", "pattern", map[string]any{"Name": "Ada"})
	if rendered != "Hello Ada" {
		t.Fatalf("after rollback render=%q", rendered)
	}

	// 不同版本 + 陈旧 expected → CAS 冲突。
	v3 := mustCreateVersion(t, s, p.ID, "Yo {{.Name}}", keys)
	err = s.ActivateVersion(ctx, p.ID, v3.ID, 0, 1007)
	if !errors.Is(err, prompt.ErrPromptConflict) {
		t.Fatalf("stale expected err=%v, want ErrPromptConflict", err)
	}

	// 版本不存在 / 不属于该 prompt。
	other, otherV1 := mustCreatePrompt(t, s, "mutistitch", "other", "other", "Other", "x", nil)
	_ = other
	if err := s.ActivateVersion(ctx, p.ID, otherV1.ID, v1.ID); !errors.Is(err, prompt.ErrVersionNotFound) {
		t.Fatalf("cross-prompt version err=%v, want ErrVersionNotFound", err)
	}
	if err := s.ActivateVersion(ctx, p.ID, 0, v1.ID); !errors.Is(err, prompt.ErrVersionNotFound) {
		t.Fatalf("versionID=0 err=%v, want ErrVersionNotFound", err)
	}
	if err := s.ActivateVersion(ctx, 99999, v1.ID, 0); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("missing prompt err=%v, want ErrPromptNotFound", err)
	}

	// Preview 不依赖数据库状态。
	rendered, err = s.Preview(ctx, "{{.A}}", []prompt.VarKey{{Name: "A", Type: prompt.VarKeyTypeString, Default: "x"}}, nil)
	if err != nil || rendered != "x" {
		t.Fatalf("Preview = %q err=%v", rendered, err)
	}
	if _, err := s.Preview(ctx, "{{.}}", nil, nil); !errors.Is(err, prompt.ErrUnsupportedTemplate) {
		t.Fatalf("Preview invalid err=%v", err)
	}
}

func TestStoreCreateValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := newSQLiteStore(t)

	base := prompt.CreatePromptInput{
		App: "mutistitch", Group: "image_generation", Key: "pattern", Name: "Pattern",
		Content:      "Hello {{.Name}}",
		VariableKeys: []prompt.VarKey{{Name: "Name", Type: prompt.VarKeyTypeString, Required: true}},
	}
	cases := []struct {
		name  string
		patch func(*prompt.CreatePromptInput)
		field string
		code  string
	}{
		{"invalid-app-uppercase", func(in *prompt.CreatePromptInput) { in.App = "Mutistitch" }, "app", prompt.CodeInvalidApp},
		{"invalid-app-too-short", func(in *prompt.CreatePromptInput) { in.App = "a" }, "app", prompt.CodeInvalidApp},
		{"invalid-group", func(in *prompt.CreatePromptInput) { in.Group = "Bad Group" }, "group", prompt.CodeInvalidGroup},
		{"invalid-key", func(in *prompt.CreatePromptInput) { in.Key = "k" }, "key", prompt.CodeInvalidKey},
		{"empty-name", func(in *prompt.CreatePromptInput) { in.Name = "" }, "name", prompt.CodeInvalidName},
		{"name-too-long", func(in *prompt.CreatePromptInput) { in.Name = strings.Repeat("名", 129) }, "name", prompt.CodeInvalidName},
		{"describe-too-long", func(in *prompt.CreatePromptInput) { in.Describe = strings.Repeat("d", 256) }, "describe", prompt.CodeInvalidDescribe},
		{"empty-content", func(in *prompt.CreatePromptInput) { in.Content = ""; in.VariableKeys = nil }, "content", prompt.CodeInvalidContent},
		{"undeclared-variable", func(in *prompt.CreatePromptInput) { in.VariableKeys = nil }, "content", prompt.CodeUndeclaredVariable},
		{"required-and-default", func(in *prompt.CreatePromptInput) {
			in.Content = "{{.Name}}"
			in.VariableKeys = []prompt.VarKey{{Name: "Name", Type: prompt.VarKeyTypeString, Required: true, Default: "x"}}
		}, "Name", prompt.CodeRequiredAndDefault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			tc.patch(&in)
			_, _, err := s.CreatePrompt(ctx, in)
			assertFieldError(t, err, nil, tc.field, tc.code)
			items, total, lerr := s.List(ctx, prompt.ListFilter{})
			if lerr != nil || total != 0 || len(items) != 0 {
				t.Fatalf("invalid create must not persist anything: total=%d items=%v err=%v", total, items, lerr)
			}
		})
	}

	// 边界值应通过：name 128 rune、describe 255 rune、key 最小合法长度 2。
	p, _, err := s.CreatePrompt(ctx, prompt.CreatePromptInput{
		App: "a1", Group: "g1", Key: "k1", Name: strings.Repeat("名", 128), Describe: strings.Repeat("d", 255),
		Content: "plain",
	})
	if err != nil {
		t.Fatalf("boundary metadata should pass: %v", err)
	}
	if p.Name == "" || p.Describe == "" {
		t.Fatalf("unexpected prompt: %#v", p)
	}
}

func TestStoreUniqueAndSoftDeleteRestore(t *testing.T) {
	ctx := context.Background()
	s, db := newSQLiteStore(t)
	p, v1 := mustCreatePrompt(t, s, "mutistitch", "g1", "k1", "Prompt", "Hello", nil)

	// 同 app+group+key 重复创建 → ErrPromptConflict，且不产生孤儿版本。
	_, _, err := s.CreatePrompt(ctx, prompt.CreatePromptInput{
		App: "mutistitch", Group: "g1", Key: "k1", Name: "Dup", Content: "x",
	})
	if !errors.Is(err, prompt.ErrPromptConflict) {
		t.Fatalf("duplicate create err=%v, want ErrPromptConflict", err)
	}
	var versionCount int64
	if err := db.Model(&model.PromptVersion{}).Count(&versionCount).Error; err != nil {
		t.Fatalf("count versions: %v", err)
	}
	if versionCount != 1 {
		t.Fatalf("duplicate create created orphan version? count=%d", versionCount)
	}

	// enabled=true 不允许删除（40001「请先停用」语义：ValidationError）。
	err = s.Delete(ctx, p.ID)
	assertFieldError(t, err, nil, "enabled", prompt.CodePromptEnabled)
	if _, getErr := s.Get(ctx, p.ID); getErr != nil {
		t.Fatalf("prompt should still exist after rejected delete: %v", getErr)
	}

	// 停用后删除。
	disabled, err := s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Enabled: boolPtr(false), UpdatedByUin: 1002})
	if err != nil || disabled.Enabled {
		t.Fatalf("disable failed: %#v err=%v", disabled, err)
	}
	if err := s.Delete(ctx, p.ID, 1003); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, p.ID); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("Get after delete err=%v", err)
	}
	if _, err := s.GetByKey(ctx, "mutistitch", "g1", "k1"); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("GetByKey after delete err=%v", err)
	}
	items, total, err := s.List(ctx, prompt.ListFilter{})
	if err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("List default after delete: total=%d items=%v err=%v", total, items, err)
	}
	items, total, err = s.List(ctx, prompt.ListFilter{Deleted: true})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != p.ID || !items[0].DeletedAt.Valid {
		t.Fatalf("List deleted=true: total=%d items=%v err=%v", total, items, err)
	}
	if _, _, err := s.ListVersions(ctx, p.ID, 0, 10); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("ListVersions on deleted prompt err=%v, want ErrPromptNotFound", err)
	}
	if _, err := s.GetVersion(ctx, p.ID, v1.ID); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("GetVersion on deleted prompt err=%v, want ErrPromptNotFound", err)
	}

	// 全量唯一：软删后同键仍不能新建，只能 Restore。
	_, _, err = s.CreatePrompt(ctx, prompt.CreatePromptInput{
		App: "mutistitch", Group: "g1", Key: "k1", Name: "Again", Content: "x",
	})
	if !errors.Is(err, prompt.ErrPromptConflict) {
		t.Fatalf("recreate after soft delete err=%v, want ErrPromptConflict", err)
	}

	// Restore：清 deleted_at、保持 enabled=false。
	restored, err := s.Restore(ctx, p.ID, 1004)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if restored.DeletedAt.Valid || restored.Enabled {
		t.Fatalf("Restore should clear deleted_at and keep enabled=false: deleted=%v enabled=%v", restored.DeletedAt.Valid, restored.Enabled)
	}
	if restored.UpdatedByUin != 1004 {
		t.Fatalf("Restore updated_by_uin=%d, want 1004", restored.UpdatedByUin)
	}
	items, total, err = s.List(ctx, prompt.ListFilter{})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("List after restore: total=%d err=%v", total, err)
	}
	_, total, _ = s.List(ctx, prompt.ListFilter{Deleted: true})
	if total != 0 {
		t.Fatalf("deleted list after restore total=%d, want 0", total)
	}

	// 未删除行 Restore → 40001「未删除」语义。
	_, err = s.Restore(ctx, p.ID)
	assertFieldError(t, err, nil, "id", prompt.CodePromptNotDeleted)
	if _, err := s.Restore(ctx, 99999); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("Restore missing err=%v", err)
	}

	// 恢复后为停用态：不能激活；停用态可再次删除。
	if err := s.ActivateVersion(ctx, p.ID, v1.ID, 0); !errors.Is(err, prompt.ErrPromptDisabled) {
		t.Fatalf("activate disabled err=%v, want ErrPromptDisabled", err)
	}
	if err := s.Delete(ctx, p.ID); err != nil {
		t.Fatalf("Delete after restore (disabled): %v", err)
	}
	restored2, err := s.Restore(ctx, p.ID)
	if err != nil || restored2.Enabled || restored2.DeletedAt.Valid {
		t.Fatalf("second Restore: %#v err=%v", restored2, err)
	}
	// 启用后可激活；启用状态仍不能删除（40001「请先停用」）。
	if _, err := s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Enabled: boolPtr(true)}); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	mustActivate(t, s, p.ID, v1.ID, 0, 1005)
	err = s.Delete(ctx, p.ID)
	assertFieldError(t, err, nil, "enabled", prompt.CodePromptEnabled)
	if _, err := s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Enabled: boolPtr(false)}); err != nil {
		t.Fatalf("disable again: %v", err)
	}
	if err := s.Delete(ctx, p.ID); err != nil {
		t.Fatalf("Delete after re-disable: %v", err)
	}
	if err := s.Delete(ctx, 99999); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("Delete missing err=%v", err)
	}
}

func TestStoreUpdateMetaAndDisable(t *testing.T) {
	ctx := context.Background()
	s, _ := newSQLiteStore(t)
	p, v1 := mustCreatePrompt(t, s, "mutistitch", "g1", "k1", "Old", "Hello {{.Name}}",
		[]prompt.VarKey{{Name: "Name", Type: prompt.VarKeyTypeString, Required: true}})
	mustActivate(t, s, p.ID, v1.ID, 0, 1001)

	// 只改 name，其余字段保持。
	got, err := s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Name: strPtr("New"), UpdatedByUin: 1002})
	if err != nil {
		t.Fatalf("UpdateMeta name: %v", err)
	}
	if got.Name != "New" || got.Describe != p.Describe || got.Enabled != p.Enabled {
		t.Fatalf("only name should change: %#v", got)
	}
	if got.App != p.App || got.Group != p.Group || got.Key != p.Key {
		t.Fatalf("identity fields must not change: %#v", got)
	}
	if got.UpdatedByUin != 1002 {
		t.Fatalf("updated_by_uin=%d, want 1002", got.UpdatedByUin)
	}

	// 只改 describe（允许置空）。
	got, err = s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Describe: strPtr(""), UpdatedByUin: 1003})
	if err != nil || got.Describe != "" || got.Name != "New" {
		t.Fatalf("UpdateMeta describe: %#v err=%v", got, err)
	}
	if got.UpdatedByUin != 1003 {
		t.Fatalf("updated_by_uin=%d, want 1003", got.UpdatedByUin)
	}

	// 空 patch 不写库。
	got, err = s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{UpdatedByUin: 9999})
	if err != nil || got.UpdatedByUin != 1003 {
		t.Fatalf("empty patch should be no-op: %#v err=%v", got, err)
	}

	// 不传/传 0 的 UpdatedByUin 不覆盖已有审计字段。
	got, err = s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Name: strPtr("New2")})
	if err != nil || got.UpdatedByUin != 1003 {
		t.Fatalf("zero uin should not overwrite updated_by_uin: %#v err=%v", got, err)
	}

	// 校验失败。
	_, err = s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Name: strPtr("")})
	assertFieldError(t, err, nil, "name", prompt.CodeInvalidName)
	_, err = s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Name: strPtr(strings.Repeat("x", 129))})
	assertFieldError(t, err, nil, "name", prompt.CodeInvalidName)
	_, err = s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Describe: strPtr(strings.Repeat("x", 256))})
	assertFieldError(t, err, nil, "describe", prompt.CodeInvalidDescribe)
	_, err = s.UpdateMeta(ctx, 99999, prompt.MetaPatch{Name: strPtr("x")})
	if !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("UpdateMeta missing err=%v", err)
	}

	// 停用：RenderByKey 返回 ErrPromptDisabled + ValidationError；可继续读/列表。
	got, err = s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Enabled: boolPtr(false), UpdatedByUin: 1004})
	if err != nil || got.Enabled {
		t.Fatalf("disable: %#v err=%v", got, err)
	}
	_, err = s.RenderByKey(ctx, "mutistitch", "g1", "k1", map[string]any{"Name": "Ada"})
	assertFieldError(t, err, prompt.ErrPromptDisabled, "enabled", prompt.CodePromptDisabled)
	err = s.ActivateVersion(ctx, p.ID, v1.ID, 0)
	assertFieldError(t, err, prompt.ErrPromptDisabled, "enabled", prompt.CodePromptDisabled)
	if _, err := s.Get(ctx, p.ID); err != nil {
		t.Fatalf("Get disabled prompt: %v", err)
	}
}

func TestStoreListFiltersSortAndReservedWords(t *testing.T) {
	ctx := context.Background()
	s, _ := newSQLiteStore(t)

	p1, _ := mustCreatePrompt(t, s, "a1", "g1", "k1", "Apple", "x", nil)
	p2, _ := mustCreatePrompt(t, s, "a1", "g2", "k2", "Banana", "x", nil)
	p3, _ := mustCreatePrompt(t, s, "a2", "g1", "k1", "Apricot", "x", nil)
	p4, _ := mustCreatePrompt(t, s, "a2", "g2", "k2", "Cherry", "x", nil)
	if _, err := s.UpdateMeta(ctx, p2.ID, prompt.MetaPatch{Enabled: boolPtr(false)}); err != nil {
		t.Fatalf("disable p2: %v", err)
	}
	if _, err := s.UpdateMeta(ctx, p4.ID, prompt.MetaPatch{Enabled: boolPtr(false)}); err != nil {
		t.Fatalf("disable p4: %v", err)
	}
	if err := s.Delete(ctx, p4.ID); err != nil {
		t.Fatalf("delete p4: %v", err)
	}
	_ = p1
	_ = p3

	ids := func(items []prompt.Prompt) []uint {
		out := make([]uint, len(items))
		for i, it := range items {
			out[i] = it.ID
		}
		return out
	}

	items, total, err := s.List(ctx, prompt.ListFilter{})
	if err != nil || total != 3 || len(items) != 3 {
		t.Fatalf("all: total=%d ids=%v err=%v", total, ids(items), err)
	}
	items, total, _ = s.List(ctx, prompt.ListFilter{App: "a1"})
	if total != 2 || len(items) != 2 {
		t.Fatalf("app=a1: total=%d ids=%v", total, ids(items))
	}
	items, total, _ = s.List(ctx, prompt.ListFilter{Group: "g1"})
	if total != 2 || len(items) != 2 {
		t.Fatalf("group=g1: total=%d ids=%v", total, ids(items))
	}
	for _, it := range items {
		if it.Group != "g1" {
			t.Fatalf("group filter leaked: %#v", it)
		}
	}
	items, total, _ = s.List(ctx, prompt.ListFilter{Keyword: "Ap"})
	if total != 2 || len(items) != 2 {
		t.Fatalf("keyword prefix Ap: total=%d ids=%v", total, ids(items))
	}
	items, total, _ = s.List(ctx, prompt.ListFilter{Keyword: "pp"})
	if total != 0 || len(items) != 0 {
		t.Fatalf("keyword must be prefix only: total=%d ids=%v", total, ids(items))
	}
	items, total, _ = s.List(ctx, prompt.ListFilter{Enabled: boolPtr(true)})
	if total != 2 || len(items) != 2 {
		t.Fatalf("enabled=true: total=%d ids=%v", total, ids(items))
	}
	for _, it := range items {
		if !it.Enabled {
			t.Fatalf("enabled=true filter leaked: %#v", it)
		}
	}
	items, total, _ = s.List(ctx, prompt.ListFilter{Enabled: boolPtr(false)})
	if total != 1 || len(items) != 1 || items[0].ID != p2.ID {
		t.Fatalf("enabled=false: total=%d ids=%v", total, ids(items))
	}
	items, total, _ = s.List(ctx, prompt.ListFilter{Deleted: true})
	if total != 1 || len(items) != 1 || items[0].ID != p4.ID {
		t.Fatalf("deleted=true: total=%d ids=%v", total, ids(items))
	}
	items, total, _ = s.List(ctx, prompt.ListFilter{Deleted: true, App: "a1"})
	if total != 0 || len(items) != 0 {
		t.Fatalf("deleted=true app=a1: total=%d", total)
	}

	// 默认排序 id desc；分页。
	items, total, err = s.List(ctx, prompt.ListFilter{Offset: 1, Limit: 2})
	if err != nil || total != 3 || len(items) != 2 {
		t.Fatalf("pagination: total=%d len=%d err=%v", total, len(items), err)
	}
	if items[0].ID != p2.ID || items[1].ID != p1.ID {
		t.Fatalf("pagination order got %v, want [%d %d]", ids(items), p2.ID, p1.ID)
	}

	// 排序：保留字列 group / key 也必须在 SQLite 正常引用。
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "name asc"})
	if err != nil || len(items) != 3 || items[0].Name != "Apple" || items[1].Name != "Apricot" || items[2].Name != "Banana" {
		t.Fatalf("sort name asc: %v err=%v", names(items), err)
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "name desc"})
	if err != nil || items[0].Name != "Banana" || items[1].Name != "Apricot" || items[2].Name != "Apple" {
		t.Fatalf("sort name desc: %v err=%v", names(items), err)
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "group asc"})
	if err != nil || len(items) != 3 {
		t.Fatalf("sort group asc: len=%d err=%v", len(items), err)
	}
	if items[0].Group != "g1" || items[1].Group != "g1" || items[2].Group != "g2" {
		t.Fatalf("sort group asc order: %v", groups(items))
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "key desc"})
	if err != nil || len(items) != 3 || items[0].Key != "k2" || items[2].Key != "k1" {
		t.Fatalf("sort key desc: %v err=%v", keysOf(items), err)
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "app:asc"})
	if err != nil || len(items) != 3 || items[0].App != "a1" || items[2].App != "a2" {
		t.Fatalf("sort app:asc: %v err=%v", apps(items), err)
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "-id"})
	if err != nil || items[0].ID != p3.ID {
		t.Fatalf("sort -id: ids=%v err=%v", ids(items), err)
	}

	// 非法排序字段/方向：忽略并回退 id desc。
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "password desc"})
	if err != nil || len(items) != 3 || items[0].ID != p3.ID || items[1].ID != p2.ID || items[2].ID != p1.ID {
		t.Fatalf("invalid sort fallback: ids=%v err=%v", ids(items), err)
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "name sideways"})
	if err != nil || len(items) != 3 || items[0].ID != p3.ID {
		t.Fatalf("invalid sort direction fallback: ids=%v err=%v", ids(items), err)
	}

	// 组合筛选。
	items, total, err = s.List(ctx, prompt.ListFilter{App: "a1", Group: "g2", Enabled: boolPtr(false), Keyword: "Ban"})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != p2.ID {
		t.Fatalf("combined filter: total=%d ids=%v err=%v", total, ids(items), err)
	}
}

func names(items []prompt.Prompt) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].Name
	}
	return out
}
func groups(items []prompt.Prompt) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].Group
	}
	return out
}
func keysOf(items []prompt.Prompt) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].Key
	}
	return out
}
func apps(items []prompt.Prompt) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].App
	}
	return out
}

func TestStoreTableMissing(t *testing.T) {
	ctx := context.Background()
	db := openSQLiteDB(t) // 不调用 InitModel
	s := prompt.NewStore(db)

	validKeys := []prompt.VarKey{{Name: "Name", Type: prompt.VarKeyTypeString}}
	checks := []struct {
		name string
		call func() error
	}{
		{"Get", func() error { _, err := s.Get(ctx, 1); return err }},
		{"GetByKey", func() error { _, err := s.GetByKey(ctx, "app", "group", "key"); return err }},
		{"List", func() error { _, _, err := s.List(ctx, prompt.ListFilter{}); return err }},
		{"CreatePrompt", func() error {
			_, _, err := s.CreatePrompt(ctx, prompt.CreatePromptInput{App: "app1", Group: "group", Key: "key", Name: "n", Content: "{{.Name}}", VariableKeys: validKeys})
			return err
		}},
		{"CreateVersion", func() error {
			_, err := s.CreateVersion(ctx, 1, prompt.CreateVersionInput{Content: "{{.Name}}", VariableKeys: validKeys})
			return err
		}},
		{"ActivateVersion", func() error { return s.ActivateVersion(ctx, 1, 1, 0) }},
		{"UpdateMeta", func() error { _, err := s.UpdateMeta(ctx, 1, prompt.MetaPatch{Name: strPtr("n")}); return err }},
		{"Delete", func() error { return s.Delete(ctx, 1) }},
		{"Restore", func() error { _, err := s.Restore(ctx, 1); return err }},
		{"ListVersions", func() error { _, _, err := s.ListVersions(ctx, 1, 0, 10); return err }},
		{"GetVersion", func() error { _, err := s.GetVersion(ctx, 1, 1); return err }},
		{"RenderByKey", func() error { _, err := s.RenderByKey(ctx, "app", "group", "key", nil); return err }},
		{"RenderVersion", func() error { _, err := s.RenderVersion(ctx, 1, nil); return err }},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if !errors.Is(err, prompt.ErrPromptTableMissing) {
				t.Fatalf("%s err=%v, want ErrPromptTableMissing", tc.name, err)
			}
		})
	}
	// Preview 不访问 DB。
	if got, err := s.Preview(ctx, "hi", nil, nil); err != nil || got != "hi" {
		t.Fatalf("Preview without tables: %q err=%v", got, err)
	}
	// InitModel 之后不再是表缺失，而是记录不存在。
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel: %v", err)
	}
	if _, err := s.Get(ctx, 1); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("Get after InitModel err=%v, want ErrPromptNotFound", err)
	}
}

func TestStoreEmptyVariableKeysSerializedAsArray(t *testing.T) {
	ctx := context.Background()
	s, db := newSQLiteStore(t)
	p, v := mustCreatePrompt(t, s, "mutistitch", "g1", "k1", "NoVars", "plain text", nil)

	var raw string
	if err := db.Raw("SELECT variable_keys FROM core_prompt_versions WHERE id = ?", v.ID).Scan(&raw).Error; err != nil {
		t.Fatalf("read raw variable_keys: %v", err)
	}
	if strings.TrimSpace(raw) != "[]" {
		t.Fatalf("stored variable_keys = %q, want []", raw)
	}
	got, err := s.GetVersion(ctx, p.ID, v.ID)
	if err != nil {
		t.Fatalf("GetVersion: %v", err)
	}
	if got.VariableKeys == nil || len(got.VariableKeys) != 0 {
		t.Fatalf("VariableKeys should be non-nil empty slice, got %#v", got.VariableKeys)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal version: %v", err)
	}
	if !strings.Contains(string(encoded), `"variable_keys":[]`) {
		t.Fatalf("version JSON should contain [] variable_keys: %s", encoded)
	}
	// 嵌套的 VarKey enum_values 也不应序列化为 null。
	p2, v2 := mustCreatePrompt(t, s, "mutistitch", "g1", "k2", "Enum", "{{.E}}",
		[]prompt.VarKey{{Name: "E", Type: prompt.VarKeyTypeEnum, EnumValues: []string{"a"}}})
	_, _ = p2, v2
	got2, err := s.GetVersion(ctx, p2.ID, v2.ID)
	if err != nil {
		t.Fatalf("GetVersion enum: %v", err)
	}
	enc2, _ := json.Marshal(got2)
	if strings.Contains(string(enc2), `"enum_values":null`) {
		t.Fatalf("enum_values should serialize as [] not null: %s", enc2)
	}
}

func TestStoreCreateVersionMissingPrompt(t *testing.T) {
	ctx := context.Background()
	s, _ := newSQLiteStore(t)
	_, err := s.CreateVersion(ctx, 99999, prompt.CreateVersionInput{Content: "x"})
	if !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("CreateVersion missing prompt err=%v, want ErrPromptNotFound", err)
	}
	// 内容校验先于事务：非法内容直接 ValidationError。
	_, err = s.CreateVersion(ctx, 99999, prompt.CreateVersionInput{Content: "{{.}}"})
	if !errors.Is(err, prompt.ErrUnsupportedTemplate) {
		t.Fatalf("CreateVersion invalid content err=%v, want ErrUnsupportedTemplate", err)
	}
}

func TestStoreConcurrentActivateSameVersion(t *testing.T) {
	ctx := context.Background()
	s, _ := newSQLiteStore(t)
	p, v1 := mustCreatePrompt(t, s, "mutistitch", "g1", "k1", "P", "v1", nil)
	v2 := mustCreateVersion(t, s, p.ID, "v2", nil)
	mustActivate(t, s, p.ID, v1.ID, 0, 1001)

	const workers = 8
	start := make(chan struct{})
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = s.ActivateVersion(ctx, p.ID, v2.ID, v1.ID, uint(2000+idx))
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("same-version concurrent activate worker %d err=%v, want nil (idempotent)", i, err)
		}
	}
	after, err := s.Get(ctx, p.ID)
	if err != nil || after.LatestVersionID != v2.ID {
		t.Fatalf("latest after same-version concurrency = %d, want %d (err=%v)", after.LatestVersionID, v2.ID, err)
	}
}

func TestStoreConcurrentActivateDifferentVersions(t *testing.T) {
	ctx := context.Background()
	s, _ := newSQLiteStore(t)
	p, v1 := mustCreatePrompt(t, s, "mutistitch", "g1", "k1", "P", "v1", nil)
	v2 := mustCreateVersion(t, s, p.ID, "v2", nil)
	v3 := mustCreateVersion(t, s, p.ID, "v3", nil)
	mustActivate(t, s, p.ID, v1.ID, 0, 1001)

	const workers = 8
	start := make(chan struct{})
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		target := v2.ID
		if i%2 == 1 {
			target = v3.ID
		}
		go func(idx int, target uint) {
			defer wg.Done()
			<-start
			errs[idx] = s.ActivateVersion(ctx, p.ID, target, v1.ID, uint(3000+idx))
		}(i, target)
	}
	close(start)
	wg.Wait()

	var success, conflict int
	for i, err := range errs {
		switch {
		case err == nil:
			success++
		case errors.Is(err, prompt.ErrPromptConflict):
			conflict++
		default:
			t.Errorf("worker %d unexpected err=%v", i, err)
		}
	}
	// 同一版本可能多个同时成功；目标不同版本时最终只有一个版本获胜。
	after, err := s.Get(ctx, p.ID)
	if err != nil {
		t.Fatalf("Get after concurrency: %v", err)
	}
	if after.LatestVersionID != v2.ID && after.LatestVersionID != v3.ID {
		t.Fatalf("latest after different-version concurrency = %d, want v2 or v3", after.LatestVersionID)
	}
	if success+conflict != workers {
		t.Fatalf("unexpected result accounting: success=%d conflict=%d", success, conflict)
	}
	// 获胜版本至少 1 个成功；另一个版本若有人成功则说明 CAS 失效。
	winner := after.LatestVersionID
	for i, err := range errs {
		if err != nil {
			continue
		}
		target := v2.ID
		if i%2 == 1 {
			target = v3.ID
		}
		if target != winner {
			t.Fatalf("worker %d claims success for losing version %d, final latest=%d", i, target, winner)
		}
	}
}

// TestStoreUniqueDoesNotReturnNonSentinelError ensures dialect mapping never leaks raw driver errors.
func TestStoreUniqueDoesNotReturnNonSentinelError(t *testing.T) {
	ctx := context.Background()
	s, _ := newSQLiteStore(t)
	_, _ = mustCreatePrompt(t, s, "mutistitch", "g1", "k1", "P", "x", nil)
	_, _, err := s.CreatePrompt(ctx, prompt.CreatePromptInput{App: "mutistitch", Group: "g1", Key: "k1", Name: "P2", Content: "x"})
	if err == nil || !errors.Is(err, prompt.ErrPromptConflict) {
		t.Fatalf("expected ErrPromptConflict, got %v", err)
	}
	if strings.Contains(err.Error(), "UNIQUE constraint failed") {
		// 原始驱动错误可以出现在包装文本里，但必须同时是 ErrPromptConflict；这里不强制文本。
		_ = err
	}
}
