package prompt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	dbtools "github.com/ygpkg/yg-go/dbtools/v2"
	"github.com/ygpkg/yg-go/prompt"
)

func TestSchemaDialects(t *testing.T) {
	pg, err := prompt.Schema("postgres")
	if err != nil {
		t.Fatalf("Schema(postgres): %v", err)
	}
	joinedPG := strings.Join(pg, "\n;\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS core_prompts",
		"bigserial",
		"timestamptz",
		`"group"           varchar(64)  NOT NULL`,
		`"key"             varchar(64)  NOT NULL`,
		"latest_version_id bigint       NOT NULL DEFAULT 0",
		"enabled           boolean      NOT NULL DEFAULT true",
		"CREATE UNIQUE INDEX IF NOT EXISTS uk_core_prompts_app_group_key ON core_prompts (app, \"group\", \"key\")",
		"CREATE INDEX IF NOT EXISTS idx_core_prompts_enabled ON core_prompts (enabled)",
		"CREATE TABLE IF NOT EXISTS core_prompt_versions",
		"variable_keys  json        NOT NULL",
		"CREATE INDEX IF NOT EXISTS idx_core_prompt_versions_prompt ON core_prompt_versions (prompt_id, id DESC)",
	} {
		if !strings.Contains(joinedPG, want) {
			t.Errorf("postgres schema missing %q\n%s", want, joinedPG)
		}
	}

	my, err := prompt.Schema("mysql")
	if err != nil {
		t.Fatalf("Schema(mysql): %v", err)
	}
	joinedMy := strings.Join(my, "\n;\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS `core_prompts`",
		"`id`                bigint       NOT NULL AUTO_INCREMENT",
		"datetime(3)",
		"`enabled`           tinyint(1)   NOT NULL DEFAULT 1",
		"UNIQUE KEY `uk_core_prompts_app_group_key` (`app`, `group`, `key`)",
		"KEY `idx_core_prompts_enabled` (`enabled`)",
		"`group`",
		"`key`",
		"`describe`",
		"CREATE TABLE IF NOT EXISTS `core_prompt_versions`",
		"`variable_keys`  json        NOT NULL",
		"KEY `idx_core_prompt_versions_prompt` (`prompt_id`, `id` DESC)",
	} {
		if !strings.Contains(joinedMy, want) {
			t.Errorf("mysql schema missing %q\n%s", want, joinedMy)
		}
	}
	if len(my) != 2 {
		t.Errorf("mysql schema should be 2 CREATE TABLE statements (indexes inline), got %d", len(my))
	}

	sq, err := prompt.Schema("sqlite")
	if err != nil {
		t.Fatalf("Schema(sqlite): %v", err)
	}
	joinedSq := strings.Join(sq, "\n;\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS core_prompts",
		"id                INTEGER PRIMARY KEY AUTOINCREMENT",
		"datetime",
		"CREATE UNIQUE INDEX IF NOT EXISTS uk_core_prompts_app_group_key ON core_prompts (app, \"group\", \"key\")",
		"CREATE TABLE IF NOT EXISTS core_prompt_versions",
		"id             INTEGER PRIMARY KEY AUTOINCREMENT",
		"CREATE INDEX IF NOT EXISTS idx_core_prompt_versions_prompt ON core_prompt_versions (prompt_id, id DESC)",
	} {
		if !strings.Contains(joinedSq, want) {
			t.Errorf("sqlite schema missing %q\n%s", want, joinedSq)
		}
	}

	// 三方言都只建不改：不允许 DROP TABLE / ALTER TABLE，语句已去掉分号与注释。
	for name, stmts := range map[string][]string{"postgres": pg, "mysql": my, "sqlite": sq} {
		if len(stmts) == 0 {
			t.Fatalf("%s schema has no statements", name)
		}
		for _, stmt := range stmts {
			lower := strings.ToLower(stmt)
			if strings.Contains(lower, "drop table") || strings.Contains(lower, "alter table") {
				t.Errorf("%s schema contains mutating DDL: %s", name, stmt)
			}
			if strings.HasSuffix(strings.TrimSpace(stmt), ";") {
				t.Errorf("%s statement should not end with semicolon: %q", name, stmt)
			}
			if strings.Contains(stmt, "--") {
				t.Errorf("%s statement should not contain comment text: %q", name, stmt)
			}
		}
	}

	// 方言别名。
	for _, alias := range []string{"pg", "postgresql", " POSTGRES "} {
		got, err := prompt.Schema(alias)
		if err != nil || len(got) != len(pg) {
			t.Errorf("Schema(%q) alias failed: len=%d err=%v", alias, len(got), err)
		}
	}
	for _, alias := range []string{"sqlite3", "SQLite"} {
		if got, err := prompt.Schema(alias); err != nil || len(got) != len(sq) {
			t.Errorf("Schema(%q) alias failed: len=%d err=%v", alias, len(got), err)
		}
	}
	if _, err := prompt.Schema("oracle"); err == nil {
		t.Errorf("Schema(oracle) should fail")
	}
}

func TestInitModelSQLiteIdempotentAndIndexes(t *testing.T) {
	db := openSQLiteDB(t)
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel first: %v", err)
	}
	for _, table := range []string{"core_prompts", "core_prompt_versions"} {
		if !db.Migrator().HasTable(table) {
			t.Fatalf("table %s not created", table)
		}
	}
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel second: %v", err)
	}
	for _, idx := range []string{"uk_core_prompts_app_group_key", "idx_core_prompts_enabled"} {
		if !db.Migrator().HasIndex("core_prompts", idx) {
			t.Errorf("index %s not created", idx)
		}
	}
	if !db.Migrator().HasIndex("core_prompt_versions", "idx_core_prompt_versions_prompt") {
		t.Errorf("index idx_core_prompt_versions_prompt not created")
	}

	// 已存在表不被 ALTER：额外列保留，重复 InitModel 不报错。
	if err := db.Exec("ALTER TABLE core_prompts ADD COLUMN extra_col varchar(16)").Error; err != nil {
		t.Fatalf("add extra column: %v", err)
	}
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel with extra column: %v", err)
	}
	if !db.Migrator().HasColumn("core_prompts", "extra_col") {
		t.Errorf("existing extra column was dropped/altered")
	}

	// 缺一张表时只补缺失的那张。
	if err := db.Exec("DROP TABLE core_prompt_versions").Error; err != nil {
		t.Fatalf("drop versions: %v", err)
	}
	if db.Migrator().HasTable("core_prompt_versions") {
		t.Fatalf("versions table still exists after drop")
	}
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel after dropping one table: %v", err)
	}
	if !db.Migrator().HasTable("core_prompt_versions") {
		t.Errorf("versions table not recreated")
	}
	if !db.Migrator().HasColumn("core_prompts", "extra_col") {
		t.Errorf("existing prompt table was altered during partial init")
	}
}

func TestInitModelSkipsExistingTablesWithoutAlter(t *testing.T) {
	db := openSQLiteDB(t)
	// 故意只建一个极简的 core_prompts（缺 name/group/key 等列）。
	if err := db.Exec("CREATE TABLE core_prompts (id INTEGER PRIMARY KEY)").Error; err != nil {
		t.Fatalf("create partial table: %v", err)
	}
	if err := prompt.InitModel(db); err != nil {
		t.Fatalf("InitModel with partial existing table should only create missing table: %v", err)
	}
	if !db.Migrator().HasTable("core_prompt_versions") {
		t.Errorf("missing versions table should be created")
	}
	if db.Migrator().HasColumn("core_prompts", "name") {
		t.Errorf("InitModel must not ALTER existing core_prompts to add columns")
	}
	if db.Migrator().HasColumn("core_prompts", "group") || db.Migrator().HasColumn("core_prompts", "key") {
		t.Errorf("InitModel must not ALTER existing core_prompts")
	}

	// 空库：InitModel 两次都成功。
	db2 := openSQLiteDB(t)
	if err := prompt.InitModel(db2); err != nil {
		t.Fatalf("InitModel empty: %v", err)
	}
	if err := prompt.InitModel(db2); err != nil {
		t.Fatalf("InitModel empty second: %v", err)
	}

	// nil db 返回错误而非 panic。
	if err := prompt.InitModel(nil); err == nil {
		t.Errorf("InitModel(nil) should return error")
	}
}

func TestInitDBUsesCoreConnection(t *testing.T) {
	if dbtools.DBExists("core") {
		t.Skip("core db already registered by another test")
	}
	db := openSQLiteDB(t)
	dbtools.RegistryDB("core", db)
	if err := prompt.InitDB(); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	if !db.Migrator().HasTable("core_prompts") || !db.Migrator().HasTable("core_prompt_versions") {
		t.Fatalf("InitDB did not create tables on core connection")
	}
	if err := prompt.InitDB(); err != nil {
		t.Fatalf("InitDB second: %v", err)
	}

	// 包级 prompt.RenderByKey 走 dbtools.Core() 默认连接（settings 风格）。
	ctx := context.Background()
	s := prompt.NewStore(db)
	p, v := mustCreatePrompt(t, s, "mutistitch", "g1", "k1", "P", "Hello {{.Name}}",
		[]prompt.VarKey{{Name: "Name", Type: prompt.VarKeyTypeString, Required: true}})
	mustActivate(t, s, p.ID, v.ID, 0, 1001)
	got, err := prompt.RenderByKey(ctx, "mutistitch", "g1", "k1", map[string]any{"Name": "Ada"})
	if err != nil || got != "Hello Ada" {
		t.Fatalf("package RenderByKey = %q err=%v", got, err)
	}
	if _, err := prompt.RenderByKey(ctx, "mutistitch", "g1", "missing", nil); !errors.Is(err, prompt.ErrPromptNotFound) {
		t.Fatalf("package RenderByKey missing err=%v", err)
	}
}
