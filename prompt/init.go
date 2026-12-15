package prompt

import (
	"embed"
	"fmt"
	"strings"

	dbtools "github.com/ygpkg/yg-go/dbtools/v2"
	"github.com/ygpkg/yg-go/prompt/model"
	"gorm.io/gorm"
)

//go:embed schema/*.sql
var schemaFS embed.FS

// Schema 返回指定方言的参考 DDL 语句切片。
// dialect 支持 postgres（含 pg / postgresql）、mysql、sqlite（含 sqlite3）。
func Schema(dialect string) ([]string, error) {
	file, err := schemaFile(dialect)
	if err != nil {
		return nil, err
	}
	raw, err := schemaFS.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("prompt: read embedded schema %s failed: %w", file, err)
	}
	return splitSQLStatements(string(raw)), nil
}

func schemaFile(dialect string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case "postgres", "postgresql", "pg":
		return "schema/postgres.sql", nil
	case "mysql":
		return "schema/mysql.sql", nil
	case "sqlite", "sqlite3":
		return "schema/sqlite.sql", nil
	default:
		return "", fmt.Errorf("prompt: unsupported dialect %q", dialect)
	}
}

// InitDB 使用 dbtools.Core() 的默认连接初始化表。
// 只在表缺失时建表，表已存在时跳过；绝不 AutoMigrate / ALTER 存量表。
func InitDB() error {
	return InitModel(dbtools.Core())
}

// InitModel 逐表用 Migrator().HasTable 检查：缺失才执行该表的参考 DDL，存在则跳过。
// 它只建不改，不会修改存量列、索引或数据。
func InitModel(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("prompt: InitModel requires a non-nil db")
	}

	missingTables := make([]string, 0, 2)
	for _, table := range []string{model.TableNamePrompt, model.TableNamePromptVersion} {
		if !db.Migrator().HasTable(table) {
			missingTables = append(missingTables, table)
		}
	}
	if len(missingTables) == 0 {
		return nil
	}

	stmts, err := Schema(dialectName(db))
	if err != nil {
		return err
	}
	for _, table := range missingTables {
		for _, stmt := range stmts {
			// 参考 DDL 中每条语句只属于一张表（表名互不为子串），按表名归属执行。
			if !strings.Contains(stmt, table) {
				continue
			}
			if err := db.Exec(stmt).Error; err != nil {
				return fmt.Errorf("prompt: init table %s failed: %w", table, err)
			}
		}
	}
	return nil
}

// splitSQLStatements 把 .sql 文件拆成单条语句：忽略 -- 行注释与引号内的分号。
func splitSQLStatements(raw string) []string {
	var (
		stmts []string
		b     strings.Builder
		quote byte
	)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == quote {
				if i+1 < len(raw) && raw[i+1] == quote {
					b.WriteByte(raw[i+1])
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			b.WriteByte(c)
			continue
		}
		if c == '-' && i+1 < len(raw) && raw[i+1] == '-' {
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			b.WriteByte('\n')
			continue
		}
		if c == ';' {
			if stmt := strings.TrimSpace(b.String()); stmt != "" {
				stmts = append(stmts, stmt)
			}
			b.Reset()
			continue
		}
		b.WriteByte(c)
	}
	if stmt := strings.TrimSpace(b.String()); stmt != "" {
		stmts = append(stmts, stmt)
	}
	return stmts
}
