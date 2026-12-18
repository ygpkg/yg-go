package scheduler

import (
	"strings"
	"testing"
	"time"
)

// allRuntimeSQL 是运行期会执行的全部 SQL 文本（不含 DDL：DDL 的 now() 默认值允许）。
func allRuntimeSQL() map[string]string {
	return map[string]string{
		"claimSlot":         claimSlotSQL,
		"takeoverSelect":    takeoverSelectSQL(2),
		"takeoverRecheck":   takeoverRecheckSQL,
		"markExpiredFailed": markExpiredFailedSQL,
		"takeoverUpdate":    takeoverUpdateSQL,
		"lockClaimRow":      lockClaimRowSQL,
		"checkClaim":        checkClaimSQL,
		"finishRun":         finishRunSQL,
		"cleanupTerminal":   cleanupTerminalSQL,
	}
}

// TestRuntimeSQLNeverUsesNow 是所有租约/槽位 SQL 的底线：
// 时间比较与写入必须用数据库 clock_timestamp()，绝不出现事务冻结的 now()。
func TestRuntimeSQLNeverUsesNow(t *testing.T) {
	for name, sql := range allRuntimeSQL() {
		if strings.Contains(strings.ToLower(sql), "now()") {
			t.Errorf("%s SQL uses now(); lease/slot timing must use clock_timestamp():\n%s", name, sql)
		}
		// lockClaimRowSQL 是纯行锁语句（不比较时间）；其余每条运行期 SQL 都必须用
		// clock_timestamp() 取当前数据库时间。
		if name != "lockClaimRow" && !strings.Contains(sql, "clock_timestamp()") {
			t.Errorf("%s SQL does not use clock_timestamp()", name)
		}
	}
}

// TestClaimSlotSQL 钉住唯一认领的关键语义：
// 同一条 INSERT 内用 DB 时间取整当前槽 + 写 lease/started_at；冲突 DO NOTHING + RETURNING。
func TestClaimSlotSQL(t *testing.T) {
	sql := claimSlotSQL
	checks := []string{
		"INSERT INTO core_scheduled_run",
		"ON CONFLICT (task_key, scheduled_for) DO NOTHING",
		"RETURNING id::text, task_key, scheduled_for, attempt, worker_id",
		"to_timestamp(floor(extract(epoch from clock_timestamp())",
		"clock_timestamp() + make_interval(secs => ?::double precision)",
		"clock_timestamp(), '{}'::jsonb",
	}
	for _, want := range checks {
		if !strings.Contains(sql, want) {
			t.Errorf("claimSlotSQL missing %q", want)
		}
	}
	// attempt 固定从 1 开始；ID 由调用方传入（uuid）。
	if !strings.Contains(sql, "?, 1, ?") {
		t.Errorf("claimSlotSQL should set attempt=1 for the initial claim:\n%s", sql)
	}
	if strings.Contains(sql, "FOR UPDATE") {
		t.Errorf("claimSlotSQL should rely on ON CONFLICT, not FOR UPDATE:\n%s", sql)
	}
}

// TestTakeoverSQL 钉住"先拿行锁、再用 clock_timestamp() 重判"的分步语义。
func TestTakeoverSQL(t *testing.T) {
	sel := takeoverSelectSQL(3)
	for _, want := range []string{
		"WHERE status = ?",
		"lease_until < clock_timestamp()",
		"task_key IN (?, ?, ?)",
		"ORDER BY lease_until",
		"LIMIT 1",
		"FOR UPDATE SKIP LOCKED",
	} {
		if !strings.Contains(sel, want) {
			t.Errorf("takeoverSelectSQL(3) missing %q:\n%s", want, sel)
		}
	}
	// 不能把单条 UPDATE ... WHERE lease_until < clock_timestamp() 当接管；
	// 这里必须是 SELECT ... FOR UPDATE SKIP LOCKED 先锁。
	if !strings.HasPrefix(strings.TrimSpace(sel), "SELECT id::text") {
		t.Errorf("takeover select should be a SELECT ... FOR UPDATE SKIP LOCKED, got:\n%s", sel)
	}

	re := takeoverRecheckSQL
	for _, want := range []string{
		"(lease_until < clock_timestamp()) AS still_expired",
		"(clock_timestamp() - scheduled_for > make_interval(secs => ?::double precision)) AS too_old",
		"WHERE id = ?",
		"FOR UPDATE",
	} {
		if !strings.Contains(re, want) {
			t.Errorf("takeoverRecheckSQL missing %q:\n%s", want, re)
		}
	}
	if strings.Contains(re, "lease_until < clock_timestamp()\n") && strings.Contains(re, "WHERE id = ?\nFOR UPDATE") {
		// 仅提示：重判时间必须作为投影在拿锁后的第二条语句里算，而不是 WHERE 筛选条件。
		if !strings.Contains(re, "AS still_expired") || !strings.Contains(re, "AS too_old") {
			t.Errorf("takeoverRecheckSQL must compute still_expired/too_old as projections after the row lock")
		}
	}

	// 接管更新：attempt+1，并重置本次 attempt 的所有运行字段。
	upd := takeoverUpdateSQL
	for _, want := range []string{
		"attempt = attempt + 1",
		"worker_id = ?",
		"lease_until = clock_timestamp() + make_interval(secs => ?::double precision)",
		"started_at = clock_timestamp()",
		"finished_at = NULL",
		"duration_ms = NULL",
		"error = NULL",
		"summary_json = '{}'::jsonb",
		"updated_at = clock_timestamp()",
		"WHERE id = ?",
		"RETURNING attempt, worker_id, task_key, scheduled_for",
	} {
		if !strings.Contains(upd, want) {
			t.Errorf("takeoverUpdateSQL missing %q:\n%s", want, upd)
		}
	}

	// 直接失败：写 finished_at/duration_ms/error，不执行业务。
	fail := markExpiredFailedSQL
	for _, want := range []string{
		"SET status = ?",
		"finished_at = clock_timestamp()",
		"duration_ms = (extract(epoch from (clock_timestamp() - started_at)) * 1000)::bigint",
		"error = ?",
		"updated_at = clock_timestamp()",
		"WHERE id = ?",
		"AND status = ?",
		"AND attempt = ?",
		"AND worker_id = ?",
	} {
		if !strings.Contains(fail, want) {
			t.Errorf("markExpiredFailedSQL missing %q:\n%s", want, fail)
		}
	}
}

// TestFencingSQL 钉住 fencing/终态的“两条语句”结构，防回归到单条带时间条件的 SELECT/UPDATE。
func TestFencingSQL(t *testing.T) {
	// ① 仅按 id 取行锁：不能带 lease/time 条件（条件可能等锁前求值）。
	lock := lockClaimRowSQL
	if !strings.Contains(lock, "WHERE id = ? FOR UPDATE") {
		t.Errorf("lockClaimRowSQL must lock by id only: %s", lock)
	}
	for _, forbidden := range []string{"lease_until", "clock_timestamp", "status", "worker_id", "attempt"} {
		if strings.Contains(lock, forbidden) {
			t.Errorf("lockClaimRowSQL must not contain %q (predicate could be evaluated before the lock wait): %s", forbidden, lock)
		}
	}

	// ② 已持锁后单独一条语句复核四条件，租约比较用 clock_timestamp()。
	check := checkClaimSQL
	for _, want := range []string{
		"status = ?",
		"worker_id = ?",
		"attempt = ?",
		"lease_until > clock_timestamp()",
		"WHERE id = ?",
	} {
		if !strings.Contains(check, want) {
			t.Errorf("checkClaimSQL missing %q: %s", want, check)
		}
	}

	// 终态 UPDATE 必须带防御性 WHERE：id + status=running + attempt + worker_id。
	fin := finishRunSQL
	for _, want := range []string{
		"SET status = ?",
		"finished_at = clock_timestamp()",
		"duration_ms = (extract(epoch from (clock_timestamp() - started_at)) * 1000)::bigint",
		"error = ?",
		"summary_json = ?::jsonb",
		"updated_at = clock_timestamp()",
		"WHERE id = ?",
		"AND status = ?",
		"AND attempt = ?",
		"AND worker_id = ?",
	} {
		if !strings.Contains(fin, want) {
			t.Errorf("finishRunSQL missing %q:\n%s", want, fin)
		}
	}
	if lock == check {
		t.Fatal("locking and lease recheck must be two separate statements")
	}
}

// TestCleanupSQL 钉住保留期清理只删终态、30 天按 scheduled_for、DB 时钟。
func TestCleanupSQL(t *testing.T) {
	sql := cleanupTerminalSQL
	for _, want := range []string{
		"DELETE FROM core_scheduled_run",
		"status IN (?, ?)",
		"scheduled_for < clock_timestamp() - make_interval(secs => ?::double precision)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("cleanupTerminalSQL missing %q:\n%s", want, sql)
		}
	}
	// 绝不能出现 running（只能删终态行）。
	if strings.Contains(sql, string(StatusRunning)) || strings.Contains(strings.ToLower(sql), "'running'") {
		t.Errorf("cleanupTerminalSQL must never target running rows:\n%s", sql)
	}
	args := cleanupTerminalArgs(DefaultRetention)
	if len(args) != 3 {
		t.Fatalf("cleanupTerminalArgs len = %d, want 3", len(args))
	}
	if args[0] != string(StatusSucceeded) || args[1] != string(StatusFailed) {
		t.Errorf("cleanup status args = %v, want succeeded,failed", args[:2])
	}
	if args[2] != DefaultRetention.Seconds() {
		t.Errorf("cleanup retention arg = %v, want %v", args[2], DefaultRetention.Seconds())
	}
}

// TestSQLPlaceholderCounts 钉住每条运行期 SQL 的 `?` 占位符数量与调用方传参数量一致
// （没有 PG 授权时无法执行真 SQL，这层静态检查能挡住参数顺序/个数错位这一类低级错）。
func TestSQLPlaceholderCounts(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want int
	}{
		{"claimSlot", claimSlotSQL, 7},
		{"takeoverSelect(3)", takeoverSelectSQL(3), 4},
		{"takeoverRecheck", takeoverRecheckSQL, 2},
		{"markExpiredFailed", markExpiredFailedSQL, 6},
		{"takeoverUpdate", takeoverUpdateSQL, 6},
		{"lockClaimRow", lockClaimRowSQL, 1},
		{"checkClaim", checkClaimSQL, 4},
		{"finishRun", finishRunSQL, 7},
		{"cleanupTerminal", cleanupTerminalSQL, 3},
	}
	for _, c := range cases {
		if got := strings.Count(c.sql, "?"); got != c.want {
			t.Errorf("%s has %d placeholders, want %d", c.name, got, c.want)
		}
	}
}

// TestPlaceholders 覆盖动态 IN 占位符生成。
func TestPlaceholders(t *testing.T) {
	cases := map[int]string{0: "", 1: "?", 2: "?, ?", 3: "?, ?, ?"}
	for n, want := range cases {
		if got := placeholders(n); got != want {
			t.Errorf("placeholders(%d) = %q, want %q", n, got, want)
		}
	}
}

// TestEncodeSummary 覆盖摘要序列化：nil/空 → {}；普通 map 原样；不可序列化值报错。
func TestEncodeSummary(t *testing.T) {
	if got, err := encodeSummary(nil); err != nil || string(got) != "{}" {
		t.Errorf("encodeSummary(nil) = %s, %v; want {}", got, err)
	}
	if got, err := encodeSummary(RunSummary{}); err != nil || string(got) != "{}" {
		t.Errorf("encodeSummary(empty) = %s, %v; want {}", got, err)
	}
	got, err := encodeSummary(RunSummary{"scanned": 3, "skipped": "disabled"})
	if err != nil {
		t.Fatalf("encodeSummary(valid) error: %v", err)
	}
	if string(got) != `{"scanned":3,"skipped":"disabled"}` {
		t.Errorf("encodeSummary(valid) = %s", got)
	}
	// func 值无法 JSON 序列化 → 必须报错（由 execute 转成 failed + summary_error）。
	if _, err := encodeSummary(RunSummary{"bad": func() {}}); err == nil {
		t.Error("encodeSummary(unmarshalable) = nil error, want error")
	}
}

// TestTruncateError 覆盖安全截断：不超长原样返回；超长按 UTF-8 边界截断并加省略号。
func TestTruncateError(t *testing.T) {
	short := "boom"
	if got := truncateError(short); got != short {
		t.Errorf("truncateError(short) = %q, want %q", got, short)
	}
	exact := strings.Repeat("x", maxErrorBytes)
	if got := truncateError(exact); got != exact {
		t.Errorf("truncateError(exact len) changed input")
	}
	long := strings.Repeat("y", maxErrorBytes+500)
	got := truncateError(long)
	if len(got) > maxErrorBytes+len("…") {
		t.Errorf("truncated error len = %d, want <= %d", len(got), maxErrorBytes+len("…"))
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("truncated error should end with ellipsis")
	}
	// 中文 3 字节 + 多字节边界：不能产生非法 UTF-8。
	multi := strings.Repeat("错", maxErrorBytes)
	got = truncateError(multi)
	if !strings.HasSuffix(got, "…") {
		t.Errorf("multi-byte truncated error missing ellipsis")
	}
	for _, r := range got {
		if r == '\uFFFD' {
			t.Errorf("truncateError produced invalid UTF-8 replacement rune")
			break
		}
	}
}

// TestDefaultTimings 钉住设计冻结的默认节奏：15s tick / 120s 租约 / attempt 3 /
// 5m 槽上限 / 30 天保留。
func TestDefaultTimings(t *testing.T) {
	if DefaultTickInterval != 15*time.Second {
		t.Errorf("DefaultTickInterval = %s, want 15s", DefaultTickInterval)
	}
	if DefaultLeaseDuration != 120*time.Second {
		t.Errorf("DefaultLeaseDuration = %s, want 120s", DefaultLeaseDuration)
	}
	if DefaultMaxAttempts != 3 {
		t.Errorf("DefaultMaxAttempts = %d, want 3", DefaultMaxAttempts)
	}
	if DefaultMaxSlotAge != 5*time.Minute {
		t.Errorf("DefaultMaxSlotAge = %s, want 5m", DefaultMaxSlotAge)
	}
	if DefaultRetention != 30*24*time.Hour {
		t.Errorf("DefaultRetention = %s, want 720h", DefaultRetention)
	}
}
