package scheduler

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ygpkg/yg-go/scheduler/ddl"
)

// ddlColumnOrder 是设计 §数据模型 冻结的字段顺序（README 同步列出）。
var ddlColumnOrder = []string{
	"id", "task_key", "scheduled_for", "status", "attempt", "worker_id",
	"lease_until", "started_at", "finished_at", "duration_ms", "error",
	"summary_json", "created_at", "updated_at",
}

// ddlColumnDefs 是每列去掉多余空白后的定义（设计冻结类型/可空/默认）。
var ddlColumnDefs = map[string]string{
	"id":            "uuid PRIMARY KEY",
	"task_key":      "text NOT NULL",
	"scheduled_for": "timestamptz NOT NULL",
	"status":        "text NOT NULL",
	"attempt":       "integer NOT NULL DEFAULT 1",
	"worker_id":     "text NOT NULL",
	"lease_until":   "timestamptz NOT NULL",
	"started_at":    "timestamptz NOT NULL",
	"finished_at":   "timestamptz",
	"duration_ms":   "bigint",
	"error":         "text",
	"summary_json":  "jsonb NOT NULL DEFAULT '{}'::jsonb",
	"created_at":    "timestamptz NOT NULL DEFAULT now()",
	"updated_at":    "timestamptz NOT NULL DEFAULT now()",
}

// TestDDLFieldsMatchDesign 逐个字段对账设计 §数据模型：名字、顺序、类型、可空、默认值。
func TestDDLFieldsMatchDesign(t *testing.T) {
	text := ddl.Postgres()
	body, ok := extractCreateTableBody(text, "core_scheduled_run")
	if !ok {
		t.Fatalf("ddl.Postgres() missing CREATE TABLE core_scheduled_run:\n%s", text)
	}
	var gotOrder []string
	gotDefs := map[string]string{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}
		line = strings.TrimSuffix(line, ",")
		fields := strings.Fields(line)
		if len(fields) < 2 {
			t.Fatalf("unparsable column line %q", line)
		}
		name := fields[0]
		gotOrder = append(gotOrder, name)
		gotDefs[name] = strings.Join(fields[1:], " ")
	}
	if strings.Join(gotOrder, ",") != strings.Join(ddlColumnOrder, ",") {
		t.Errorf("DDL column order = %v\nwant %v", gotOrder, ddlColumnOrder)
	}
	if len(gotDefs) != len(ddlColumnDefs) {
		t.Errorf("DDL has %d columns, want %d", len(gotDefs), len(ddlColumnDefs))
	}
	for name, want := range ddlColumnDefs {
		got, exists := gotDefs[name]
		if !exists {
			t.Errorf("DDL missing column %q", name)
			continue
		}
		if got != want {
			t.Errorf("column %q definition = %q, want %q", name, got, want)
		}
	}
	for name := range gotDefs {
		if _, want := ddlColumnDefs[name]; !want {
			t.Errorf("unexpected extra DDL column %q", name)
		}
	}
}

// TestDDLIndexesMatchDesign 钉住三条索引与查询一一对应：
// 唯一槽 (task_key, scheduled_for)、接管查询 (status, lease_until)、保留清理 (scheduled_for)。
func TestDDLIndexesMatchDesign(t *testing.T) {
	text := normalizeSQL(ddl.Postgres())
	checks := []string{
		"CREATE UNIQUE INDEX IF NOT EXISTS uk_core_scheduled_run_slot ON core_scheduled_run (task_key, scheduled_for)",
		"CREATE INDEX IF NOT EXISTS idx_core_scheduled_run_lease ON core_scheduled_run (status, lease_until)",
		"CREATE INDEX IF NOT EXISTS idx_core_scheduled_run_retention ON core_scheduled_run (scheduled_for)",
	}
	for _, want := range checks {
		if !strings.Contains(text, want) {
			t.Errorf("DDL missing index statement:\n%s", want)
		}
	}
}

// TestDDLComments 要求表与每列都有注释（设计 §数据模型 的字段含义落表注释）。
func TestDDLComments(t *testing.T) {
	text := ddl.Postgres()
	if !strings.Contains(text, "COMMENT ON TABLE core_scheduled_run IS") {
		t.Error("DDL missing COMMENT ON TABLE core_scheduled_run")
	}
	for _, col := range ddlColumnOrder {
		want := "COMMENT ON COLUMN core_scheduled_run." + col + " IS"
		if !strings.Contains(text, want) {
			t.Errorf("DDL missing %s", want)
		}
	}
}

// TestDDLIdempotentAndNoBusinessChecksOrFKs 钉住仓库硬约束：
// 全部 DDL 幂等可重放；不写业务枚举 CHECK；不建物理外键；不执行 DML/ALTER/DROP。
func TestDDLIdempotentAndNoBusinessChecksOrFKs(t *testing.T) {
	text := ddl.Postgres()
	upper := strings.ToUpper(text)

	// 幂等：CREATE TABLE / 每条 CREATE [UNIQUE] INDEX 都带 IF NOT EXISTS。
	if n := strings.Count(upper, "CREATE TABLE"); n != 1 {
		t.Errorf("expected exactly 1 CREATE TABLE, got %d", n)
	}
	if !strings.Contains(upper, "CREATE TABLE IF NOT EXISTS CORE_SCHEDULED_RUN") {
		t.Error("CREATE TABLE must be IF NOT EXISTS for idempotent replay")
	}
	idxRe := regexp.MustCompile(`(?i)CREATE\s+(UNIQUE\s+)?INDEX\s+([^\n]*)`)
	idxMatches := idxRe.FindAllStringSubmatch(text, -1)
	if len(idxMatches) != 3 {
		t.Errorf("expected 3 CREATE INDEX statements, got %d", len(idxMatches))
	}
	for _, m := range idxMatches {
		if !strings.Contains(strings.ToUpper(m[0]), "IF NOT EXISTS") {
			t.Errorf("index statement is not idempotent: %s", m[0])
		}
	}

	// 业务枚举 CHECK：任何形式都不要（状态白名单在 scheduler 状态机）。
	checkRe := regexp.MustCompile(`(?i)\bCHECK\b`)
	if checkRe.MatchString(text) {
		t.Errorf("DDL must not contain business-enum CHECK constraints:\n%s", text)
	}
	// 无物理外键。
	fkRe := regexp.MustCompile(`(?i)\bREFERENCES\b|\bFOREIGN\s+KEY\b`)
	if fkRe.MatchString(text) {
		t.Errorf("DDL must not contain physical foreign keys:\n%s", text)
	}
	// 纯 DDL：不混入 DML / 破坏性语句。
	for _, forbidden := range []string{"ALTER TABLE", "DROP TABLE", "DROP INDEX", "TRUNCATE", "INSERT INTO", "UPDATE ", "DELETE FROM"} {
		if strings.Contains(upper, forbidden) {
			t.Errorf("DDL contains non-idempotent/destructive statement %q", forbidden)
		}
	}
	// 禁止把状态枚举写进列默认值或 DDL 约束（默认只有 {} 的 summary_json 等结构默认）。
	if strings.Contains(text, "DEFAULT 'running'") || strings.Contains(text, "status IN (") {
		t.Error("DDL must not encode the status whitelist")
	}
}

// TestDDLEmbedMatchesFile 钉住 Go 导出包与文件同源：ddl.Postgres() 必须逐字等于
// scheduler/ddl/postgres.sql（W4 用 ddl.Postgres() 与 mutistitch script/pg/ 逐字对账）。
func TestDDLEmbedMatchesFile(t *testing.T) {
	file, err := os.ReadFile("ddl/postgres.sql")
	if err != nil {
		t.Fatalf("read ddl/postgres.sql: %v", err)
	}
	if file[len(file)-1] != '\n' {
		t.Error("ddl/postgres.sql should end with a newline")
	}
	if ddl.Postgres() != string(file) {
		t.Error("ddl.Postgres() differs from scheduler/ddl/postgres.sql")
	}
}

// extractCreateTableBody 取 `CREATE TABLE [IF NOT EXISTS] <name> ( ... );` 括号内的列定义。
func extractCreateTableBody(text, name string) (string, bool) {
	re := regexp.MustCompile(`(?is)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + regexp.QuoteMeta(name) + `\s*\((.*?)\)\s*;`)
	m := re.FindStringSubmatch(text)
	if len(m) != 2 {
		return "", false
	}
	return m[1], true
}

// normalizeSQL 把连续空白折叠成单空格并去掉注释行，便于对索引语句做子串断言。
func normalizeSQL(sql string) string {
	var lines []string
	for _, line := range strings.Split(sql, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "--") {
			continue
		}
		lines = append(lines, l)
	}
	return strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
}
