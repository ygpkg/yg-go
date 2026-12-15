package prompt_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 包内静态门禁（对应设计「包内 CI grep」）：
//   - DAO 代码（model/dao.go、store.go）不得出现反引号手写标识符与 Raw / Exec 裸 SQL；
//   - prompt 非测试 Go 代码不得复现 MySQL 专属实体类型（type:bigint unsigned）；
//   - 不得使用 AutoMigrate；
//   - dao.go 不得使用 gormdao.BaseCond.OrderField / OrConditions（裸 SQL 字段/条件拼接）。
//
// init.go 的 db.Exec 仅用于执行 prompt/schema/*.sql，是设计允许的例外。
func TestPromptStaticGuards(t *testing.T) {
	daoFiles := []string{"model/dao.go", "store.go"}
	for _, file := range daoFiles {
		src := readPromptFile(t, file)
		code := stripGoLineComments(src)
		for _, banned := range []string{"`", "Raw(", "Exec("} {
			if strings.Contains(code, banned) {
				t.Errorf("%s must not contain %q (reserved-word quoting and conditions must go through map / clause)", file, banned)
			}
		}
	}

	allFiles := []string{
		"init.go", "dialect.go", "render.go", "alias.go", "store.go",
		"model/dao.go", "model/entity.go", "model/errors.go", "model/render.go",
	}
	for _, file := range allFiles {
		code := stripGoLineComments(readPromptFile(t, file))
		if strings.Contains(code, "type:bigint unsigned") {
			t.Errorf("%s contains MySQL-specific entity type type:bigint unsigned", file)
		}
		if strings.Contains(code, "AutoMigrate(") {
			t.Errorf("%s calls AutoMigrate; InitModel must only create missing tables from reference DDL", file)
		}
		if file != "init.go" {
			if strings.Contains(code, "Raw(") {
				t.Errorf("%s contains raw SQL helper Raw(", file)
			}
			if strings.Contains(code, "Exec(") {
				t.Errorf("%s contains Exec( outside init.go DDL execution", file)
			}
		}
	}

	daoCode := stripGoLineComments(readPromptFile(t, "model/dao.go"))
	for _, banned := range []string{".OrderField", ".OrConditions", "OrderField:", "OrConditions:"} {
		if strings.Contains(daoCode, banned) {
			t.Errorf("model/dao.go must not use %q (BaseCond raw SQL order/or conditions)", banned)
		}
	}
	for _, want := range []string{"clause.OrderByColumn", "db.Where(map[string]any"} {
		if !strings.Contains(daoCode, want) {
			t.Errorf("model/dao.go should use %q for reserved-word-safe SQL", want)
		}
	}

	// 正向确认：schema 由 go:embed 提供三份文件（schema/*.sql 是唯一手写 SQL 位置）。
	for _, name := range []string{"postgres.sql", "mysql.sql", "sqlite.sql"} {
		if _, err := os.Stat(filepath.Join("schema", name)); err != nil {
			t.Errorf("missing schema/%s: %v", name, err)
		}
	}
}

func readPromptFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(rel)
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(raw)
}

// stripGoLineComments 去掉整行或行尾的 // 注释（测试用简化实现：忽略字符串内的 //）。
func stripGoLineComments(src string) string {
	var b strings.Builder
	for _, line := range strings.Split(src, "\n") {
		inQuote := byte(0)
		cut := -1
		for i := 0; i < len(line); i++ {
			c := line[i]
			if inQuote != 0 {
				if c == inQuote && (i == 0 || line[i-1] != '\\') {
					inQuote = 0
				}
				continue
			}
			if c == '"' || c == '\'' || c == '`' {
				inQuote = c
				continue
			}
			if c == '/' && i+1 < len(line) && line[i+1] == '/' {
				cut = i
				break
			}
		}
		if cut >= 0 {
			line = line[:cut]
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}
