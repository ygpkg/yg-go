package prompt

import (
	"strings"

	"gorm.io/gorm"
)

// 本文件是 prompt 包唯一的方言判断入口。
// Store / InitModel 不直接判断驱动名或错误码；所有方言差异集中在这里。

// IsDuplicate 判断错误是否为唯一键冲突：
// PostgreSQL 23505、MySQL 1062、SQLite UNIQUE constraint failed。
func IsDuplicate(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "23505") ||
		strings.Contains(msg, "1062") ||
		strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "duplicate key value violates unique constraint")
}

// IsMissingTable 判断错误是否为表不存在：
// PostgreSQL 42P01、MySQL 1146、SQLite no such table。
func IsMissingTable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "42p01") || strings.Contains(msg, "1146") || strings.Contains(msg, "no such table") {
		return true
	}
	// 兜底：部分驱动错误文本不含 SQLSTATE，只保留「relation ... does not exist」形态。
	return strings.Contains(msg, "relation") && strings.Contains(msg, "does not exist")
}

// SupportsRowLock 判断当前方言是否支持 SELECT ... FOR UPDATE。
// PostgreSQL / MySQL 支持；SQLite 不支持（写事务天然串行）。
func SupportsRowLock(db *gorm.DB) bool {
	switch dialectName(db) {
	case "postgres", "mysql":
		return true
	default:
		return false
	}
}

// dialectName 返回 GORM 方言名（postgres / mysql / sqlite）。
func dialectName(db *gorm.DB) string {
	if db == nil || db.Dialector == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(db.Dialector.Name()))
}
