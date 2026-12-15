package prompt_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/ygpkg/yg-go/prompt"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 方言测试使用 PROMPT_TEST_PG_DSN / PROMPT_TEST_MYSQL_DSN 指向一次性测试库：
// 测试会 DROP/CREATE core_prompts 与 core_prompt_versions，切勿指向业务库。
// 未设置对应环境变量时 t.Skip（PR 验收要求两个变量都有值并真跑）。

func dialectDSN(dialect string) (string, string) {
	switch dialect {
	case "postgres":
		return "PROMPT_TEST_PG_DSN", os.Getenv("PROMPT_TEST_PG_DSN")
	case "mysql":
		return "PROMPT_TEST_MYSQL_DSN", os.Getenv("PROMPT_TEST_MYSQL_DSN")
	default:
		return "", ""
	}
}

func dropPromptTables(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS core_prompt_versions",
		"DROP TABLE IF EXISTS core_prompts",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("cleanup %q: %v", stmt, err)
		}
	}
}

func openDialectDB(t *testing.T, dialect string, init bool) *gorm.DB {
	t.Helper()
	env, dsn := dialectDSN(dialect)
	if dsn == "" {
		t.Skipf("%s not set; skip %s dialect test", env, dialect)
	}
	var dialector gorm.Dialector
	switch dialect {
	case "postgres":
		dialector = postgres.Open(dsn)
	case "mysql":
		dialector = mysql.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open %s: %v", dialect, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("%s db handle: %v", dialect, err)
	}
	sqlDB.SetMaxOpenConns(16)
	t.Cleanup(func() { _ = sqlDB.Close() })

	dropPromptTables(t, db)
	if init {
		if err := prompt.InitModel(db); err != nil {
			t.Fatalf("InitModel(%s): %v", dialect, err)
		}
	}
	t.Cleanup(func() { dropPromptTables(t, db) })
	return db
}

func TestDialectPostgres(t *testing.T) {
	runDialectSuite(t, "postgres")
}

func TestDialectMySQL(t *testing.T) {
	runDialectSuite(t, "mysql")
}

func runDialectSuite(t *testing.T, dialect string) {
	t.Run("lifecycle", func(t *testing.T) {
		db := openDialectDB(t, dialect, true)
		runDialectLifecycle(t, db)
	})
	t.Run("reserved-words-and-sort", func(t *testing.T) {
		db := openDialectDB(t, dialect, true)
		runDialectReservedWords(t, db)
	})
	t.Run("init-model-no-alter", func(t *testing.T) {
		db := openDialectDB(t, dialect, false)
		runDialectInitNoAlter(t, db)
	})
	t.Run("table-missing", func(t *testing.T) {
		db := openDialectDB(t, dialect, false)
		runDialectTableMissing(t, db)
	})
	t.Run("concurrent-same-version", func(t *testing.T) {
		db := openDialectDB(t, dialect, true)
		runDialectConcurrentSame(t, db)
	})
	t.Run("concurrent-different-versions", func(t *testing.T) {
		db := openDialectDB(t, dialect, true)
		runDialectConcurrentDifferent(t, db)
	})
}

func parseKey(t *testing.T, content string) []prompt.VarKey {
	t.Helper()
	_ = content
	return []prompt.VarKey{{Name: "Name", Type: prompt.VarKeyTypeString, Required: true}}
}

func runDialectLifecycle(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel second call: %v", err)
	}
	s := prompt.NewStore(db)
	keys := parseKey(t, "")

	p, v1 := mustCreatePrompt(t, s, "mutistitch", "image_generation", "pattern", "Pattern", "Hello {{.Name}}", keys)
	if p.ID == 0 || p.LatestVersionID != 0 || !p.Enabled {
		t.Fatalf("unexpected created prompt: %#v", p)
	}

	// 唯一键冲突经方言映射为 ErrPromptConflict。
	_, _, err := s.CreatePrompt(ctx, prompt.CreatePromptInput{
		App: "mutistitch", Group: "image_generation", Key: "pattern", Name: "Dup", Content: "x",
	})
	if !errors.Is(err, prompt.ErrPromptConflict) {
		t.Fatalf("duplicate err=%v, want ErrPromptConflict", err)
	}

	v2 := mustCreateVersion(t, s, p.ID, "Hi {{.Name}}", keys)
	got, err := s.Get(ctx, p.ID)
	if err != nil || got.LatestVersionID != 0 {
		t.Fatalf("CreateVersion changed latest? prompt=%#v err=%v", got, err)
	}
	mustActivate(t, s, p.ID, v1.ID, 0, 1003)
	out, err := s.RenderByKey(ctx, "mutistitch", "image_generation", "pattern", map[string]any{"Name": "Ada"})
	if err != nil || out != "Hello Ada" {
		t.Fatalf("RenderByKey = %q err=%v", out, err)
	}
	// 同版本重复发布幂等。
	mustActivate(t, s, p.ID, v1.ID, v1.ID, 1004)
	mustActivate(t, s, p.ID, v1.ID, 0, 1004)
	// 激活 v2 后回滚 v1。
	mustActivate(t, s, p.ID, v2.ID, v1.ID, 1005)
	out, _ = s.RenderVersion(ctx, v2.ID, map[string]any{"Name": "Ada"})
	if out != "Hi Ada" {
		t.Fatalf("RenderVersion = %q", out)
	}
	out, err = s.RenderByKey(ctx, "mutistitch", "image_generation", "pattern", map[string]any{"Name": "Ada"})
	if err != nil || out != "Hi Ada" {
		t.Fatalf("RenderByKey after activate v2 = %q err=%v", out, err)
	}
	mustActivate(t, s, p.ID, v1.ID, v2.ID, 1006)

	// 陈旧 expected → CAS 冲突。
	v3 := mustCreateVersion(t, s, p.ID, "Yo {{.Name}}", keys)
	if err := s.ActivateVersion(ctx, p.ID, v3.ID, 0); !errors.Is(err, prompt.ErrPromptConflict) {
		t.Fatalf("stale expected err=%v, want ErrPromptConflict", err)
	}

	// 软删：先停用再删；deleted=true 只列已删。
	if _, err := s.UpdateMeta(ctx, p.ID, prompt.MetaPatch{Enabled: boolPtr(false), UpdatedByUin: 1007}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := s.Delete(ctx, p.ID, 1008); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, p.ID); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("Get after delete err=%v", err)
	}
	items, total, err := s.List(ctx, prompt.ListFilter{Deleted: true})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != p.ID {
		t.Fatalf("List deleted=true: total=%d items=%v err=%v", total, items, err)
	}
	items, total, err = s.List(ctx, prompt.ListFilter{})
	if err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("List default after delete: total=%d err=%v", total, err)
	}
	// 全量唯一：软删后同键不能新建。
	_, _, err = s.CreatePrompt(ctx, prompt.CreatePromptInput{
		App: "mutistitch", Group: "image_generation", Key: "pattern", Name: "Again", Content: "x",
	})
	if !errors.Is(err, prompt.ErrPromptConflict) {
		t.Fatalf("recreate after delete err=%v, want ErrPromptConflict", err)
	}
	restored, err := s.Restore(ctx, p.ID, 1009)
	if err != nil || restored.Enabled || restored.DeletedAt.Valid {
		t.Fatalf("Restore: %#v err=%v", restored, err)
	}
}

func runDialectReservedWords(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	s := prompt.NewStore(db)

	p1, _ := mustCreatePrompt(t, s, "a1", "group_one", "key_one", "Alpha", "x", nil)
	_, _ = mustCreatePrompt(t, s, "a1", "group_two", "key_two", "Beta", "x", nil)
	_, _ = mustCreatePrompt(t, s, "a2", "group_one", "key_one", "Gamma", "x", nil)
	if _, err := s.UpdateMeta(ctx, p1.ID, prompt.MetaPatch{Enabled: boolPtr(false)}); err != nil {
		t.Fatalf("disable: %v", err)
	}

	// 保留字列 group / key 作为筛选与排序列，必须在 PG / MySQL 正常引用。
	got, err := s.GetByKey(ctx, "a1", "group_one", "key_one")
	if err != nil || got.ID != p1.ID {
		t.Fatalf("GetByKey reserved words: %#v err=%v", got, err)
	}
	items, total, err := s.List(ctx, prompt.ListFilter{Group: "group_one"})
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("List group reserved word: total=%d items=%v err=%v", total, items, err)
	}
	items, total, err = s.List(ctx, prompt.ListFilter{Sort: "group asc"})
	if err != nil || total != 3 || len(items) != 3 {
		t.Fatalf("sort group asc: total=%d err=%v", total, err)
	}
	for i := 1; i < len(items); i++ {
		if items[i-1].Group > items[i].Group {
			t.Fatalf("sort group asc wrong order: %v", groups(items))
		}
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Sort: "key desc"})
	if err != nil || len(items) != 3 {
		t.Fatalf("sort key desc: len=%d err=%v", len(items), err)
	}
	for i := 1; i < len(items); i++ {
		if items[i-1].Key < items[i].Key {
			t.Fatalf("sort key desc wrong order: %v", keysOf(items))
		}
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Keyword: "Al"})
	if err != nil || len(items) != 1 || items[0].Name != "Alpha" {
		t.Fatalf("keyword prefix Al: items=%v err=%v", names(items), err)
	}
	items, _, err = s.List(ctx, prompt.ListFilter{Keyword: "zzz"})
	if err != nil || len(items) != 0 {
		t.Fatalf("keyword prefix zzz: len=%d err=%v", len(items), err)
	}

	// UpdateMeta 修改 name/describe/enabled（map 更新）在保留字表上也正常。
	upd, err := s.UpdateMeta(ctx, p1.ID, prompt.MetaPatch{Name: strPtr("Alpha2"), Describe: strPtr("d"), Enabled: boolPtr(true), UpdatedByUin: 1002})
	if err != nil || upd.Name != "Alpha2" || upd.Describe != "d" || !upd.Enabled {
		t.Fatalf("UpdateMeta: %#v err=%v", upd, err)
	}
}

func runDialectInitNoAlter(t *testing.T, db *gorm.DB) {
	t.Helper()
	// 正常 InitModel 后追加一列，再次 InitModel 不得改动它。
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel: %v", err)
	}
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel second: %v", err)
	}
	if err := db.Exec("ALTER TABLE core_prompts ADD COLUMN extra_col varchar(16)").Error; err != nil {
		t.Fatalf("add extra col: %v", err)
	}
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel after extra col: %v", err)
	}
	if !db.Migrator().HasColumn("core_prompts", "extra_col") {
		t.Fatalf("existing extra column was altered")
	}

	// 仅存在极简 core_prompts 时：只建缺失的 versions 表，不 ALTER 既有表。
	dropPromptTables(t, db)
	if err := db.Exec("CREATE TABLE core_prompts (id bigint PRIMARY KEY)").Error; err != nil {
		t.Fatalf("create minimal prompt table: %v", err)
	}
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel with minimal existing prompt table: %v", err)
	}
	if !db.Migrator().HasTable("core_prompt_versions") {
		t.Fatalf("versions table was not created")
	}
	if db.Migrator().HasColumn("core_prompts", "name") {
		t.Fatalf("InitModel ALTERed existing core_prompts (name column appeared)")
	}
	if db.Migrator().HasColumn("core_prompts", "group") || db.Migrator().HasColumn("core_prompts", "key") {
		t.Fatalf("InitModel ALTERed existing core_prompts (group/key column appeared)")
	}
}

func runDialectTableMissing(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	s := prompt.NewStore(db) // 表已被 dropPromptTables 清空
	if _, err := s.Get(ctx, 1); !errors.Is(err, prompt.ErrPromptTableMissing) {
		t.Fatalf("Get err=%v, want ErrPromptTableMissing", err)
	}
	if _, _, err := s.List(ctx, prompt.ListFilter{}); !errors.Is(err, prompt.ErrPromptTableMissing) {
		t.Fatalf("List err=%v, want ErrPromptTableMissing", err)
	}
	if _, _, err := s.CreatePrompt(ctx, prompt.CreatePromptInput{App: "app1", Group: "group", Key: "key", Name: "n", Content: "x"}); !errors.Is(err, prompt.ErrPromptTableMissing) {
		t.Fatalf("CreatePrompt err=%v, want ErrPromptTableMissing", err)
	}
	if _, err := s.RenderByKey(ctx, "app", "group", "key", nil); !errors.Is(err, prompt.ErrPromptTableMissing) {
		t.Fatalf("RenderByKey err=%v, want ErrPromptTableMissing", err)
	}
	// InitModel 后正常。
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel: %v", err)
	}
	if _, err := s.Get(ctx, 1); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("Get after InitModel err=%v, want ErrPromptNotFound", err)
	}
}

func runDialectConcurrentSame(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	s := prompt.NewStore(db)
	p, v1 := mustCreatePrompt(t, s, "mutistitch", "concurrent", "same", "Same", "v1", nil)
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
			t.Errorf("same-version worker %d err=%v, want nil", i, err)
		}
	}
	after, err := s.Get(ctx, p.ID)
	if err != nil || after.LatestVersionID != v2.ID {
		t.Fatalf("latest=%d, want %d (err=%v)", after.LatestVersionID, v2.ID, err)
	}
}

func runDialectConcurrentDifferent(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	s := prompt.NewStore(db)

	// 2 个不同目标并发：严格 1 胜 1 冲突，重复多轮。
	for round := 0; round < 5; round++ {
		p, v1 := mustCreatePrompt(t, s, "mutistitch", fmt.Sprintf("round%d", round), "diff", fmt.Sprintf("P%d", round), "v1", nil)
		v2 := mustCreateVersion(t, s, p.ID, "v2", nil)
		v3 := mustCreateVersion(t, s, p.ID, "v3", nil)
		mustActivate(t, s, p.ID, v1.ID, 0, 1001)

		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, target := range []uint{v2.ID, v3.ID} {
			wg.Add(1)
			go func(idx int, target uint) {
				defer wg.Done()
				<-start
				errs[idx] = s.ActivateVersion(ctx, p.ID, target, v1.ID, uint(5000+idx))
			}(i, target)
		}
		close(start)
		wg.Wait()

		winner := -1
		for i, err := range errs {
			switch {
			case err == nil:
				if winner != -1 {
					t.Fatalf("round %d: both different-version activations succeeded", round)
				}
				winner = i
			case errors.Is(err, prompt.ErrPromptConflict):
			default:
				t.Fatalf("round %d worker %d unexpected err=%v", round, i, err)
			}
		}
		if winner == -1 {
			t.Fatalf("round %d: no winner, errs=%v", round, errs)
		}
		after, err := s.Get(ctx, p.ID)
		if err != nil {
			t.Fatalf("round %d Get: %v", round, err)
		}
		wantLatest := v2.ID
		if winner == 1 {
			wantLatest = v3.ID
		}
		if after.LatestVersionID != wantLatest {
			t.Fatalf("round %d latest=%d, want winner %d", round, after.LatestVersionID, wantLatest)
		}
	}

	// 8 个并发（4 个打 v2、4 个打 v3）：最终只有其中一个版本获胜，失败方全部 ErrPromptConflict。
	p, v1 := mustCreatePrompt(t, s, "mutistitch", "concurrent", "many", "Many", "v1", nil)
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
			errs[idx] = s.ActivateVersion(ctx, p.ID, target, v1.ID, uint(6000+idx))
		}(i, target)
	}
	close(start)
	wg.Wait()

	after, err := s.Get(ctx, p.ID)
	if err != nil {
		t.Fatalf("Get after many-way race: %v", err)
	}
	if after.LatestVersionID != v2.ID && after.LatestVersionID != v3.ID {
		t.Fatalf("unexpected latest=%d", after.LatestVersionID)
	}
	for i, err := range errs {
		target := v2.ID
		if i%2 == 1 {
			target = v3.ID
		}
		if target == after.LatestVersionID {
			if err != nil {
				t.Errorf("winner worker %d err=%v, want nil", i, err)
			}
			continue
		}
		if !errors.Is(err, prompt.ErrPromptConflict) {
			t.Errorf("losing worker %d err=%v, want ErrPromptConflict", i, err)
		}
	}
}
