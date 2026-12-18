// Package ddl 提供 core_scheduled_run 的建表语句（PostgreSQL 12+）。
//
// 本包不执行任何 DDL：真源是 postgres.sql，由应用统一迁移流程执行（mutistitch 侧镜像到
// script/pg/）；调度器不使用 AutoMigrate。Postgres 返回嵌入的 DDL 原文（含注释），
// 供上游逐字对账（例如 mutistitch 的 layerguard DDL 上游测试）。
//
// 用法：
//
//	import "github.com/ygpkg/yg-go/scheduler/ddl"
//	text := ddl.Postgres()
package ddl

import _ "embed"

//go:embed postgres.sql
var postgresSQL string

// Postgres 返回 PostgreSQL 12+ 的完整建表 DDL 原文（幂等；含注释，与 postgres.sql 逐字一致）。
func Postgres() string { return postgresSQL }
