package scheduler

// PostgreSQL 集成测试（真实行锁、事务、clock_timestamp() 语义）。
//
// ⚠️ 默认全部 t.Skip：用户尚未授权任何可写的 PG 测试库。只有显式设置
// YGG_SCHEDULER_PG_DSN 指向「已获授权的隔离测试库」时才会连接、建表并写数据。
// 不得在未获授权时设置该环境变量，也不得把本机共享业务库/开发库填进来。
//
// 运行（需 lead 先取得用户明确授权并指定隔离测试库）：
//
//	YGG_SCHEDULER_PG_DSN='postgres://user:pass@host:5432/isolated_test_db?sslmode=disable' \
//	  go test ./scheduler/... -run '^TestPG' -count=1 -v
//
// 测试只执行本包 DDL（CREATE TABLE/INDEX IF NOT EXISTS，幂等），并按随机 task_key
// 清理自己写入的行；不 DROP 表、不动其它表。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ygpkg/yg-go/scheduler/ddl"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const pgTestDSNEnv = "YGG_SCHEDULER_PG_DSN"

// pgRun 是 core_scheduled_run 的一行（summary_json 以文本读出避免 jsonb 反序列化歧义）。
type pgRun struct {
	ID           string
	TaskKey      string
	ScheduledFor time.Time
	Status       string
	Attempt      int
	WorkerID     string
	LeaseUntil   time.Time
	StartedAt    time.Time
	FinishedAt   sql.NullTime
	DurationMs   sql.NullInt64
	Error        sql.NullString
	Summary      string
}

const pgRunColumns = `id::text AS id, task_key, scheduled_for, status, attempt, worker_id, ` +
	`lease_until, started_at, finished_at, duration_ms, error, summary_json::text AS summary_json`

// pgTestDB 打开被显式授权的隔离 PG 测试库并应用本包 DDL；未设置 YGG_SCHEDULER_PG_DSN
// 时跳过一切（不连接、不建表、不写任何行）。
func pgTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(pgTestDSNEnv))
	if dsn == "" {
		t.Skipf("PG 集成测试跳过：未设置 %s。需 lead 取得用户明确授权并指定隔离测试库后才能执行；"+
			"当前不会连接/写入任何 PostgreSQL（见 scheduler/README.md「测试」）", pgTestDSNEnv)
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open PG test db (授权隔离库): %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("PG test db.DB(): %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		t.Fatalf("ping PG test db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	// 仅创建调度器自己的表（幂等 DDL）；不执行 AutoMigrate。
	for i, stmt := range pgStatements(ddl.Postgres()) {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("apply scheduler DDL statement #%d: %v\n%s", i, err, stmt)
		}
	}
	return db
}

// pgStatements 把嵌入的 DDL 拆成可逐条执行的语句（去 -- 注释行、按 ; 切分）。
func pgStatements(text string) []string {
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	var out []string
	for _, raw := range strings.Split(b.String(), ";") {
		if stmt := strings.TrimSpace(raw); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// pgTaskKey 为每个测试生成唯一 task_key，并注册清理：测试结束只删这个 task_key 的行。
func pgTaskKey(t *testing.T, db *gorm.DB) string {
	t.Helper()
	key := "scheduler.pgtest." + strings.ToLower(strings.ReplaceAll(t.Name(), "/", ".")) + "." + uuid.NewString()[:8]
	t.Cleanup(func() {
		if err := db.Exec(`DELETE FROM core_scheduled_run WHERE task_key = ?`, key).Error; err != nil {
			t.Logf("pg test cleanup rows for %s: %v", key, err)
		}
	})
	return key
}

// pgNewScheduler 用 New(Config{DB: db,...}) 构造真实调度器（生产 store 路径）。
func pgNewScheduler(t *testing.T, db *gorm.DB, workerID string, mutate func(*Config)) *Scheduler {
	t.Helper()
	cfg := Config{DB: db, WorkerID: workerID, Logger: discardLogger{}}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func pgLoadRow(t *testing.T, db *gorm.DB, id string) pgRun {
	t.Helper()
	rows, err := db.Raw(`SELECT `+pgRunColumns+` FROM core_scheduled_run WHERE id = ?`, id).Rows()
	if err != nil {
		t.Fatalf("load run %s: %v", id, err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("load run %s: not found (err=%v)", id, rows.Err())
	}
	var r pgRun
	if err := rows.Scan(&r.ID, &r.TaskKey, &r.ScheduledFor, &r.Status, &r.Attempt,
		&r.WorkerID, &r.LeaseUntil, &r.StartedAt, &r.FinishedAt, &r.DurationMs, &r.Error, &r.Summary); err != nil {
		t.Fatalf("scan run %s: %v", id, err)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate run %s: %v", id, err)
	}
	return r
}

// pgSummaryEqual 按 JSON 语义比较 core_scheduled_run.summary_json 的文本与期望字面量。
//
// PostgreSQL 的 jsonb 输出会规范化空白与键序（{"owner":"new"} 读出来是 {"owner": "new"}），
// 不能按字符串直接相等；这里把两边都解成 any 后比较，避免对 jsonb 的格式化细节做断言。
func pgSummaryEqual(t *testing.T, got, want string) bool {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal([]byte(got), &gotValue); err != nil {
		t.Errorf("summary_json 不是合法 JSON: %q: %v", got, err)
		return false
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("测试期望的 summary JSON 非法: %q: %v", want, err)
	}
	return reflect.DeepEqual(gotValue, wantValue)
}

func pgRowsForTask(t *testing.T, db *gorm.DB, taskKey string) []pgRun {
	t.Helper()
	rows, err := db.Raw(`SELECT `+pgRunColumns+` FROM core_scheduled_run WHERE task_key = ? ORDER BY scheduled_for, id`, taskKey).Rows()
	if err != nil {
		t.Fatalf("query runs for %s: %v", taskKey, err)
	}
	defer rows.Close()
	var out []pgRun
	for rows.Next() {
		var r pgRun
		if err := rows.Scan(&r.ID, &r.TaskKey, &r.ScheduledFor, &r.Status, &r.Attempt,
			&r.WorkerID, &r.LeaseUntil, &r.StartedAt, &r.FinishedAt, &r.DurationMs, &r.Error, &r.Summary); err != nil {
			t.Fatalf("scan run for %s: %v", taskKey, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate runs for %s: %v", taskKey, err)
	}
	return out
}

func pgCountRows(t *testing.T, db *gorm.DB, taskKey string) int {
	t.Helper()
	var n int
	if err := db.Raw(`SELECT count(*) FROM core_scheduled_run WHERE task_key = ?`, taskKey).Scan(&n).Error; err != nil {
		t.Fatalf("count rows for %s: %v", taskKey, err)
	}
	return n
}

// pgNow 返回数据库当前时间（clock_timestamp()）。
func pgNow(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var ts time.Time
	if err := db.Raw(`SELECT clock_timestamp()`).Scan(&ts).Error; err != nil {
		t.Fatalf("db now: %v", err)
	}
	return ts
}

// pgMinute 返回数据库当前 60s 周期槽（epoch 向下取整到分钟）。
func pgMinute(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var ts time.Time
	if err := db.Raw(`SELECT to_timestamp(floor(extract(epoch from clock_timestamp()) / 60.0) * 60.0)`).Scan(&ts).Error; err != nil {
		t.Fatalf("db minute slot: %v", err)
	}
	return ts
}

// pgWaitFor 用真实时间轮询 DB 状态直到条件成立。
func pgWaitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout after %s waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// pgWaitFreshMinute 等到 DB 时钟进入分钟前段，避免断言"同一分钟槽"时恰好跨分钟。
func pgWaitFreshMinute(t *testing.T, db *gorm.DB) {
	t.Helper()
	for i := 0; i < 3; i++ {
		var sec float64
		if err := db.Raw(`SELECT extract(second from clock_timestamp())::double precision`).Scan(&sec).Error; err != nil {
			t.Fatalf("db seconds: %v", err)
		}
		if sec < 50 {
			return
		}
		wait := time.Duration(61-sec)*time.Second + 100*time.Millisecond
		t.Logf("PG test: waiting %s for a fresh minute boundary", wait.Round(time.Millisecond))
		time.Sleep(wait)
	}
	t.Fatal("could not reach a fresh minute boundary")
}

// pgWaitUntilAfter 等到数据库 clock_timestamp() 严格晚于 ts。
func pgWaitUntilAfter(t *testing.T, db *gorm.DB, ts time.Time, what string) {
	t.Helper()
	pgWaitFor(t, 10*time.Second, what, func() bool {
		var ok bool
		if err := db.Raw(`SELECT clock_timestamp() > ?::timestamptz`, ts).Scan(&ok).Error; err != nil {
			return false
		}
		return ok
	})
}

// pgWaitWG 等待直接调 runTick 启动的 execute goroutine 全部结束（不通过 Start 循环）。
func pgWaitWG(t *testing.T, s *Scheduler, timeout time.Duration, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("timeout after %s waiting for %s", timeout, what)
	}
}

// TestPGTwoInstancesSameSlotSingleHandler 覆盖验收核心：两实例（本地时钟刻意相差 5s）
// 并发 tick 同一 task_key+scheduled_for，只能插入 1 行且只有 1 个 handler 进入；
// 槽位由数据库 clock_timestamp() 决定；租约 = started_at + 120s（默认值）。
func TestPGTwoInstancesSameSlotSingleHandler(t *testing.T) {
	db := pgTestDB(t)
	taskKey := pgTaskKey(t, db)
	pgWaitFreshMinute(t, db)

	// 两个实例的本地 Clock 相差 5s；槽位/租约都不看它，只看 DB clock_timestamp()。
	clkA := newFakeClock(time.Now())
	clkB := newFakeClock(time.Now().Add(5 * time.Second))
	sa := pgNewScheduler(t, db, "pg-a", func(c *Config) { c.Clock = clkA })
	sb := pgNewScheduler(t, db, "pg-b", func(c *Config) { c.Clock = clkB })

	entered := make(chan LeaseClaim, 2)
	release := make(chan struct{})
	var once sync.Once
	releaseAll := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseAll)
	h := func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
		entered <- claim
		<-release
		return RunSummary{"owner": claim.WorkerID}, nil
	}
	mustRegister(t, sa, taskKey, 60*time.Second, 10*time.Second, h)
	mustRegister(t, sb, taskKey, 60*time.Second, 10*time.Second, h)

	expectedSlot := pgMinute(t, db)
	ctx := context.Background()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, s := range []*Scheduler{sa, sb} {
		wg.Add(1)
		go func(s *Scheduler) {
			defer wg.Done()
			<-start
			s.runTick(ctx)
		}(s)
	}
	close(start)
	wg.Wait()

	var claim LeaseClaim
	select {
	case claim = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no handler entered within 5s")
	}
	time.Sleep(150 * time.Millisecond)
	if extra := len(entered); extra != 0 {
		t.Errorf("more than one handler entered same slot (extra=%d)", extra)
	}
	if n := pgCountRows(t, db, taskKey); n != 1 {
		t.Fatalf("rows for same slot = %d, want 1", n)
	}
	r := pgLoadRow(t, db, claim.RunID)
	if r.Status != string(StatusRunning) || r.Attempt != 1 {
		t.Errorf("row after claim = %+v, want running attempt=1", r)
	}
	if r.WorkerID != "pg-a" && r.WorkerID != "pg-b" {
		t.Errorf("worker_id = %q, want pg-a or pg-b", r.WorkerID)
	}
	if r.WorkerID != claim.WorkerID || r.ID != claim.RunID {
		t.Errorf("handler claim %+v inconsistent with row %+v", claim, r)
	}
	if got := r.ScheduledFor.Unix(); got != expectedSlot.Unix() {
		t.Errorf("scheduled_for = %s (unix %d), want DB minute slot %s (unix %d)",
			r.ScheduledFor, got, expectedSlot, expectedSlot.Unix())
	}
	if d := r.LeaseUntil.Sub(r.StartedAt); d < 119*time.Second || d > 121*time.Second {
		t.Errorf("lease_until - started_at = %s, want ~120s (default lease)", d)
	}

	releaseAll()
	pgWaitFor(t, 10*time.Second, "single run succeeded", func() bool {
		return pgLoadRow(t, db, claim.RunID).Status == string(StatusSucceeded)
	})
	time.Sleep(100 * time.Millisecond)
	if extra := len(entered); extra != 0 {
		t.Errorf("second handler entered after release (extra=%d), want only one execution", extra)
	}
	if n := pgCountRows(t, db, taskKey); n != 1 {
		t.Errorf("rows after success = %d, want 1", n)
	}
	r = pgLoadRow(t, db, claim.RunID)
	if r.Attempt != 1 || !r.FinishedAt.Valid || !r.DurationMs.Valid {
		t.Errorf("terminal row fields = %+v, want attempt1 + finished_at + duration_ms", r)
	}
	if r.Error.Valid {
		t.Errorf("success error = %q, want NULL", r.Error.String)
	}
	if want := `{"owner":"` + r.WorkerID + `"}`; !pgSummaryEqual(t, r.Summary, want) {
		t.Errorf("summary_json = %q, want %q", r.Summary, want)
	}
}

// TestPGTakeoverLeaseExpiryAndOldAttemptFencing 覆盖：租约过期被另一实例接管
// （attempt+1、started_at/摘要等重置）、旧 attempt 的 VerifyLease 与终态写入均失租、
// 新 owner 结果不被覆盖（包括新 owner 成功后的迟到旧终态更新）。
func TestPGTakeoverLeaseExpiryAndOldAttemptFencing(t *testing.T) {
	db := pgTestDB(t)
	taskKey := pgTaskKey(t, db)
	pgWaitFreshMinute(t, db)

	const lease = 600 * time.Millisecond
	old := pgNewScheduler(t, db, "pg-old", func(c *Config) { c.LeaseDuration = lease })
	fresh := pgNewScheduler(t, db, "pg-fresh", nil) // 默认 120s 租约

	enteredOld := make(chan LeaseClaim, 1)
	releaseOld := make(chan struct{})
	var onceOld sync.Once
	relOld := func() { onceOld.Do(func() { close(releaseOld) }) }
	t.Cleanup(relOld)
	mustRegister(t, old, taskKey, 60*time.Second, 30*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			enteredOld <- claim
			<-releaseOld
			return RunSummary{"owner": "old"}, nil
		})

	enteredNew := make(chan LeaseClaim, 1)
	releaseNew := make(chan struct{})
	var onceNew sync.Once
	relNew := func() { onceNew.Do(func() { close(releaseNew) }) }
	t.Cleanup(relNew)
	mustRegister(t, fresh, taskKey, 60*time.Second, 30*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			enteredNew <- claim
			<-releaseNew
			return RunSummary{"owner": "new"}, nil
		})

	ctx := context.Background()
	old.runTick(ctx)
	var claimOld LeaseClaim
	select {
	case claimOld = <-enteredOld:
	case <-time.After(5 * time.Second):
		t.Fatal("old instance handler not entered")
	}
	row0 := pgLoadRow(t, db, claimOld.RunID)
	if row0.Status != string(StatusRunning) || row0.Attempt != 1 || row0.WorkerID != "pg-old" {
		t.Fatalf("old claim row = %+v, want running attempt1 worker pg-old", row0)
	}

	// 人为留下旧 attempt 的脏字段，验证接管 SQL 会重置它们。
	if err := db.Exec(`UPDATE core_scheduled_run
		SET error = 'stale_error', summary_json = '{"old":1}'::jsonb,
		    finished_at = clock_timestamp(), duration_ms = 123
		WHERE id = ?`, claimOld.RunID).Error; err != nil {
		t.Fatalf("dirty old row: %v", err)
	}

	// 等数据库时钟越过旧租约到期时间。
	pgWaitUntilAfter(t, db, row0.LeaseUntil, "old lease expiry")
	fresh.runTakeovers(ctx)

	var claimNew LeaseClaim
	select {
	case claimNew = <-enteredNew:
	case <-time.After(5 * time.Second):
		t.Fatal("new instance did not take over the expired run")
	}
	if claimNew.RunID != claimOld.RunID {
		t.Errorf("takeover RunID = %q, want %q", claimNew.RunID, claimOld.RunID)
	}
	if claimNew.Attempt != 2 || claimNew.WorkerID != "pg-fresh" {
		t.Errorf("takeover claim = %+v, want attempt=2 worker=pg-fresh", claimNew)
	}

	var row1 pgRun
	pgWaitFor(t, 5*time.Second, "takeover reset fields", func() bool {
		row1 = pgLoadRow(t, db, claimOld.RunID)
		return row1.Attempt == 2 && row1.WorkerID == "pg-fresh"
	})
	if row1.Status != string(StatusRunning) {
		t.Errorf("after takeover status = %s, want running (attempt 2 still executing)", row1.Status)
	}
	if row1.FinishedAt.Valid || row1.DurationMs.Valid || row1.Error.Valid {
		t.Errorf("takeover must reset finished_at/duration_ms/error: %+v", row1)
	}
	if row1.Summary != "{}" {
		t.Errorf("takeover must reset summary_json to {}: got %q", row1.Summary)
	}
	if !row1.StartedAt.After(row0.StartedAt) {
		t.Errorf("takeover started_at = %s, want after old %s", row1.StartedAt, row0.StartedAt)
	}
	if d := row1.LeaseUntil.Sub(row1.StartedAt); d < 119*time.Second || d > 121*time.Second {
		t.Errorf("new lease span = %s, want ~120s", d)
	}

	// 旧 attempt 的 fencing：VerifyLease 必须 ErrLeaseLost（attempt 已变化）。
	oldVerifyErr := db.Transaction(func(tx *gorm.DB) error {
		return VerifyLease(ctx, tx, claimOld)
	})
	if !errors.Is(oldVerifyErr, ErrLeaseLost) {
		t.Errorf("VerifyLease(old claim after takeover) = %v, want ErrLeaseLost", oldVerifyErr)
	}
	// 新 owner 的 VerifyLease 通过（锁 run 行后复核成功），事务正常提交。
	if err := db.Transaction(func(tx *gorm.DB) error {
		return VerifyLease(ctx, tx, claimNew)
	}); err != nil {
		t.Errorf("VerifyLease(new claim) = %v, want nil", err)
	}

	// 旧 handler 恢复：其终态写入（attempt=1）必须失租，不得修改新 owner 正在跑的行。
	relOld()
	pgWaitWG(t, old, 10*time.Second, "old execute/finish after lease lost")
	rowStill := pgLoadRow(t, db, claimOld.RunID)
	if rowStill.Status != string(StatusRunning) || rowStill.Attempt != 2 || rowStill.WorkerID != "pg-fresh" {
		t.Errorf("old attempt terminal write modified new owner's row: %+v", rowStill)
	}
	if rowStill.Summary != "{}" || rowStill.Error.Valid {
		t.Errorf("old attempt wrote summary/error into new owner's row: %+v", rowStill)
	}

	// 新 owner 正常成功。
	relNew()
	pgWaitFor(t, 10*time.Second, "new owner run succeeded", func() bool {
		return pgLoadRow(t, db, claimOld.RunID).Status == string(StatusSucceeded)
	})
	row2 := pgLoadRow(t, db, claimOld.RunID)
	if row2.Attempt != 2 || row2.WorkerID != "pg-fresh" || !pgSummaryEqual(t, row2.Summary, `{"owner":"new"}`) || row2.Error.Valid {
		t.Errorf("new owner terminal row = %+v", row2)
	}
	if !row2.FinishedAt.Valid || !row2.DurationMs.Valid {
		t.Errorf("new owner terminal row missing finished_at/duration_ms: %+v", row2)
	}

	// 新 owner 成功后，旧 attempt 再晚到的终态写入也必须 0 行 / ErrLeaseLost，不覆盖结果。
	if err := old.store.Finish(ctx, claimOld, StatusSucceeded, []byte(`{"owner":"old"}`), ""); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("late old Finish after new owner success = %v, want ErrLeaseLost", err)
	}
	row3 := pgLoadRow(t, db, claimOld.RunID)
	if row3.Status != string(StatusSucceeded) || row3.Attempt != 2 ||
		row3.WorkerID != "pg-fresh" || !pgSummaryEqual(t, row3.Summary, `{"owner":"new"}`) {
		t.Errorf("late old terminal write overwrote new owner's result: %+v", row3)
	}
}

// TestPGVerifyLeaseWaitsForRowLockPastLeaseExpiry 是 "clock_timestamp 复核 vs now() 陷阱"
// 的业务写入路径：业务事务在租约仍有效时开始（now() 冻结在到期前），同事务先写一条
// 标记行（模拟"插派发"），再 VerifyLease —— VerifyLease 的 SELECT ... FOR UPDATE 阻塞
// 在 blocker 的行锁上，直到租约过期后才拿到锁。拿到锁后必须用当前 clock_timestamp()
// 复核并返回 ErrLeaseLost（now() 或等锁前求值会错误放行），同事务标记行随回滚消失。
func TestPGVerifyLeaseWaitsForRowLockPastLeaseExpiry(t *testing.T) {
	db := pgTestDB(t)
	taskKey := pgTaskKey(t, db)
	markerKey := pgTaskKey(t, db) // 同事务“业务写入”的标记行用独立 task_key，便于断言/清理
	const lease = 1500 * time.Millisecond
	s := pgNewScheduler(t, db, "pg-verify", func(c *Config) { c.LeaseDuration = lease })

	goVerify := make(chan struct{})
	txStarted := make(chan struct{})
	verifyStarted := make(chan struct{})
	verifyDone := make(chan error, 1)
	entered := make(chan LeaseClaim, 1)
	mustRegister(t, s, taskKey, 60*time.Second, 20*time.Second,
		func(ctx context.Context, claim LeaseClaim) (RunSummary, error) {
			entered <- claim
			<-goVerify

			tx := db.Begin()
			if tx.Error != nil {
				verifyDone <- tx.Error
				return nil, tx.Error
			}
			close(txStarted) // 事务已开始：now() 固定在此刻（租约仍有效）
			// 同事务“业务写入”：一条标记行（模拟插入派发），失租时必须随事务回滚消失。
			if err := tx.Exec(`INSERT INTO core_scheduled_run
				(id, task_key, scheduled_for, status, attempt, worker_id, lease_until, started_at, summary_json)
				VALUES (?, ?, clock_timestamp() + interval '100 years', 'running', 1, 'marker',
				        clock_timestamp() + interval '100 years', clock_timestamp(), '{}'::jsonb)`,
				uuid.NewString(), markerKey).Error; err != nil {
				_ = tx.Rollback()
				verifyDone <- err
				return nil, err
			}
			close(verifyStarted)
			// VerifyLease 第一条 SELECT ... FOR UPDATE 会阻塞在 blocker 的行锁上，
			// 直到租约过期后 blocker 回滚才拿到锁；第二条语句用 clock_timestamp() 复核。
			if err := VerifyLease(ctx, tx, claim); err != nil {
				_ = tx.Rollback()
				verifyDone <- err
				return nil, err
			}
			if err := tx.Commit().Error; err != nil {
				verifyDone <- err
				return nil, err
			}
			verifyDone <- nil
			return RunSummary{"verify": "ok"}, nil
		})

	ctx := context.Background()
	s.runTick(ctx)
	var claim LeaseClaim
	select {
	case claim = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("verify handler not entered")
	}
	row := pgLoadRow(t, db, claim.RunID)

	// blocker 在租约有效时拿到 run 行锁（只锁不改）。
	blocker := db.Begin()
	if blocker.Error != nil {
		t.Fatalf("begin blocker tx: %v", blocker.Error)
	}
	var lockedID string
	if err := blocker.Raw(`SELECT id::text FROM core_scheduled_run WHERE id = ? FOR UPDATE`, claim.RunID).Row().Scan(&lockedID); err != nil {
		_ = blocker.Rollback()
		t.Fatalf("blocker lock run row: %v", err)
	}
	var leaseValidAtLock bool
	if err := db.Raw(`SELECT clock_timestamp() < ?::timestamptz`, row.LeaseUntil).Scan(&leaseValidAtLock).Error; err != nil {
		_ = blocker.Rollback()
		t.Fatalf("check lease at blocker lock: %v", err)
	}
	if !leaseValidAtLock {
		_ = blocker.Rollback()
		t.Fatal("test setup too slow: lease already expired when blocker took the row lock")
	}

	// 在租约仍有效时让 handler 开始业务事务（now() 冻结在到期前）。
	close(goVerify)
	select {
	case <-txStarted:
	case <-time.After(5 * time.Second):
		_ = blocker.Rollback()
		t.Fatal("handler business tx did not start")
	}
	select {
	case <-verifyStarted:
	case <-time.After(5 * time.Second):
		_ = blocker.Rollback()
		t.Fatal("VerifyLease did not start")
	}
	var leaseValidAtTxStart bool
	if err := db.Raw(`SELECT clock_timestamp() < ?::timestamptz`, row.LeaseUntil).Scan(&leaseValidAtTxStart).Error; err != nil {
		_ = blocker.Rollback()
		t.Fatalf("check lease at tx start: %v", err)
	}
	if !leaseValidAtTxStart {
		_ = blocker.Rollback()
		t.Fatal("test setup too slow: lease expired before handler transaction started")
	}

	// 保持 blocker 持锁，等 DB 时钟越过租约到期时间；此时 handler 的 VerifyLease
	// 仍阻塞在第一条 SELECT ... FOR UPDATE 上（事务 now() 早已冻结在到期前）。
	pgWaitUntilAfter(t, db, row.LeaseUntil, "lease expiry while VerifyLease waits for row lock")
	time.Sleep(150 * time.Millisecond)
	if err := blocker.Rollback().Error; err != nil {
		t.Fatalf("rollback blocker: %v", err)
	}

	var verifyErr error
	select {
	case verifyErr = <-verifyDone:
	case <-time.After(5 * time.Second):
		t.Fatal("VerifyLease did not return after blocker released the row lock")
	}
	if !errors.Is(verifyErr, ErrLeaseLost) {
		t.Fatalf("VerifyLease after waiting on the row lock past lease expiry = %v, want ErrLeaseLost "+
			"(now()-based or pre-lock check would wrongly pass; post-lock clock_timestamp must fail)", verifyErr)
	}

	// 等 handler/终态路径收尾（execute 的 Finish 同样应失租）。
	pgWaitWG(t, s, 10*time.Second, "handler + terminal write after lease lost")

	// 同事务的“业务写入”必须随回滚消失。
	if markerRows := pgRowsForTask(t, db, markerKey); len(markerRows) != 0 {
		t.Errorf("business write in lost-lease transaction leaked: %d marker rows committed, want 0", len(markerRows))
	}
	row = pgLoadRow(t, db, claim.RunID)
	if row.Status != string(StatusRunning) || row.Attempt != 1 {
		t.Errorf("row after lost-lease business tx = %+v, want running attempt1 (no terminal overwrite)", row)
	}
	if row.Summary != "{}" {
		t.Errorf("row summary_json = %q, want {} (no terminal write)", row.Summary)
	}
	if row.FinishedAt.Valid || row.DurationMs.Valid || row.Error.Valid {
		t.Errorf("lost-lease path must not write terminal fields: %+v", row)
	}
}

// TestPGFinishWaitsForRowLockPastLeaseExpiry 是同一陷阱的终态写入路径：handler 在租约
// 有效期内返回、execute 的终态事务也已开始（now() 冻结在到期前），但终态事务的第一条
// SELECT ... FOR UPDATE 阻塞在 blocker 的行锁上直到租约过期。拿到锁后必须用当前
// clock_timestamp() 复核失租，不能写 succeeded/duration/summary。
func TestPGFinishWaitsForRowLockPastLeaseExpiry(t *testing.T) {
	db := pgTestDB(t)
	taskKey := pgTaskKey(t, db)
	const lease = 1500 * time.Millisecond
	s := pgNewScheduler(t, db, "pg-finish", func(c *Config) { c.LeaseDuration = lease })

	entered := make(chan LeaseClaim, 1)
	releaseHandler := make(chan struct{})
	var once sync.Once
	rel := func() { once.Do(func() { close(releaseHandler) }) }
	t.Cleanup(rel)
	mustRegister(t, s, taskKey, 60*time.Second, 20*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			entered <- claim
			<-releaseHandler
			return RunSummary{"late": true}, nil
		})

	ctx := context.Background()
	s.runTick(ctx)
	var claim LeaseClaim
	select {
	case claim = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("finish handler not entered")
	}
	row := pgLoadRow(t, db, claim.RunID)

	// blocker 在租约有效时锁住 run 行。
	blocker := db.Begin()
	if blocker.Error != nil {
		t.Fatalf("begin blocker tx: %v", blocker.Error)
	}
	var lockedID string
	if err := blocker.Raw(`SELECT id::text FROM core_scheduled_run WHERE id = ? FOR UPDATE`, claim.RunID).Row().Scan(&lockedID); err != nil {
		_ = blocker.Rollback()
		t.Fatalf("blocker lock run row: %v", err)
	}
	var leaseValidAtLock bool
	if err := db.Raw(`SELECT clock_timestamp() < ?::timestamptz`, row.LeaseUntil).Scan(&leaseValidAtLock).Error; err != nil {
		_ = blocker.Rollback()
		t.Fatalf("check lease at blocker lock: %v", err)
	}
	if !leaseValidAtLock {
		_ = blocker.Rollback()
		t.Fatal("test setup too slow: lease already expired when blocker took the row lock")
	}

	// 租约仍有效时让 handler 返回：execute 随即开始终态事务（now() 冻结在到期前），
	// 其第一条 SELECT ... FOR UPDATE 阻塞在 blocker 上。
	rel()
	time.Sleep(100 * time.Millisecond)
	var leaseValidAtFinishStart bool
	if err := db.Raw(`SELECT clock_timestamp() < ?::timestamptz`, row.LeaseUntil).Scan(&leaseValidAtFinishStart).Error; err != nil {
		_ = blocker.Rollback()
		t.Fatalf("check lease after handler return: %v", err)
	}
	if !leaseValidAtFinishStart {
		_ = blocker.Rollback()
		t.Fatal("test setup too slow: lease expired before terminal transaction could start")
	}

	// 保持 blocker 持锁，等 DB 时钟越过租约到期时间，再放锁。
	pgWaitUntilAfter(t, db, row.LeaseUntil, "lease expiry while Finish waits for row lock")
	time.Sleep(150 * time.Millisecond)
	if err := blocker.Rollback().Error; err != nil {
		t.Fatalf("rollback blocker: %v", err)
	}

	// 等 execute（含 Finish）结束：拿到行锁后 clock_timestamp() 复核应失租、回滚终态写入。
	pgWaitWG(t, s, 10*time.Second, "execute/Finish after blocker release")
	row = pgLoadRow(t, db, claim.RunID)
	if row.Status != string(StatusRunning) {
		t.Errorf("status after blocked terminal write = %s, want running (lease was expired when lock was acquired)", row.Status)
	}
	if row.Attempt != 1 || row.WorkerID != "pg-finish" {
		t.Errorf("row ownership changed unexpectedly: %+v", row)
	}
	if row.FinishedAt.Valid || row.DurationMs.Valid || row.Error.Valid {
		t.Errorf("late terminal write partially applied: %+v", row)
	}
	if row.Summary != "{}" {
		t.Errorf("late terminal write applied summary_json = %q, want {}", row.Summary)
	}
}

// TestPGExpiredTakeoverMaxAttemptsAndSlotTooOld 覆盖：过期接管的直接终态化
// （attempt>=3 → max_attempts；clock_timestamp()-scheduled_for>5m → slot_too_old；
// 两者同时满足时固定 max_attempts 优先），都不执行 handler；attempt 未满且未超龄则
// 接管 attempt+1 并执行；终态化不改 attempt。
func TestPGExpiredTakeoverMaxAttemptsAndSlotTooOld(t *testing.T) {
	db := pgTestDB(t)
	taskKey := pgTaskKey(t, db)
	s := pgNewScheduler(t, db, "pg-expire", nil)
	var handlerCalls atomic.Int32
	mustRegister(t, s, taskKey, 60*time.Second, 10*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			handlerCalls.Add(1)
			return RunSummary{"ok": true}, nil
		})

	// 以数据库时钟为基准种入过期 running 行（slot 用 epoch 取整，避免会话时区偏移影响）：
	//   slotOffsetSec: 相对当前分钟槽的偏移（0=当前槽；-360=6 分钟前，超 5m）
	//   startedAgoSec / leaseAgoSec: started_at / lease_until 相对 now 的过去秒数
	seed := func(id string, attempt, slotOffsetSec, startedAgoSec, leaseAgoSec int) {
		q := `INSERT INTO core_scheduled_run
			(id, task_key, scheduled_for, status, attempt, worker_id, lease_until, started_at, summary_json)
			VALUES (?, ?,
			        to_timestamp(floor(extract(epoch from clock_timestamp()) / 60.0) * 60.0) + (?::double precision * interval '1 second'),
			        'running', ?, 'seed-worker',
			        clock_timestamp() - (?::double precision * interval '1 second'),
			        clock_timestamp() - (?::double precision * interval '1 second'),
			        '{}'::jsonb)`
		if err := db.Exec(q, id, taskKey, float64(slotOffsetSec), attempt, float64(leaseAgoSec), float64(startedAgoSec)).Error; err != nil {
			t.Fatalf("seed run %s: %v", id, err)
		}
	}
	idMax := uuid.NewString()
	idOld := uuid.NewString()
	idBoth := uuid.NewString()
	idTake := uuid.NewString()
	seed(idMax, 3, 0, 30, 1)     // attempt=3 → max_attempts
	seed(idOld, 1, -360, 5, 1)   // 6m 前、attempt=1 → slot_too_old
	seed(idBoth, 3, -420, 10, 1) // attempt=3 且超龄（7m 前；不能与 idOld 同槽，唯一键冲突）→ 固定 max_attempts 优先
	seed(idTake, 2, -240, 20, 1) // attempt=2、4m 前（未超 5m）→ 接管 attempt=3 并执行

	ctx := context.Background()
	s.runTakeovers(ctx) // 一次 tick 内的接管循环会排空全部过期行（上限 100）

	pgWaitFor(t, 10*time.Second, "takeover handler invoked for takeover target", func() bool {
		return handlerCalls.Load() == 1
	})
	pgWaitFor(t, 10*time.Second, "takeover target succeeded", func() bool {
		return pgLoadRow(t, db, idTake).Status == string(StatusSucceeded)
	})
	if got := handlerCalls.Load(); got != 1 {
		t.Errorf("handler calls = %d, want 1 (only the takeover target may execute)", got)
	}

	take := pgLoadRow(t, db, idTake)
	if take.Attempt != 3 || take.WorkerID != "pg-expire" || !pgSummaryEqual(t, take.Summary, `{"ok":true}`) {
		t.Errorf("takeover target = %+v, want succeeded attempt=3 worker=pg-expire summary ok", take)
	}
	if !take.FinishedAt.Valid || !take.DurationMs.Valid {
		t.Errorf("takeover target missing terminal fields: %+v", take)
	}

	checkFailed := func(id, wantErr string, wantAttempt int) {
		t.Helper()
		r := pgLoadRow(t, db, id)
		if r.Status != string(StatusFailed) {
			t.Errorf("%s status = %s, want failed", id, r.Status)
		}
		if !r.Error.Valid || r.Error.String != wantErr {
			t.Errorf("%s error = %v, want %q", id, r.Error, wantErr)
		}
		if r.Attempt != wantAttempt {
			t.Errorf("%s attempt = %d, want %d (terminalized rows must not increment)", id, r.Attempt, wantAttempt)
		}
		if !r.FinishedAt.Valid || !r.DurationMs.Valid {
			t.Errorf("%s missing finished_at/duration_ms: %+v", id, r)
		}
		if r.DurationMs.Valid && r.DurationMs.Int64 <= 0 {
			t.Errorf("%s duration_ms = %d, want > 0 (clock_timestamp() - started_at)", id, r.DurationMs.Int64)
		}
	}
	checkFailed(idMax, TakeoverErrorMaxAttempts, 3)
	checkFailed(idOld, TakeoverErrorSlotTooOld, 1)
	checkFailed(idBoth, TakeoverErrorMaxAttempts, 3)

	// 已终态（failed）不再被认领/接管；再次 takeovers 不增调 handler、不改行。
	s.runTakeovers(ctx)
	time.Sleep(150 * time.Millisecond)
	if got := handlerCalls.Load(); got != 1 {
		t.Errorf("handler calls after second takeovers = %d, want 1", got)
	}
	if r := pgLoadRow(t, db, idMax); r.Status != string(StatusFailed) || r.Attempt != 3 {
		t.Errorf("terminalized run changed after second takeovers: %+v", r)
	}
}

// TestPGTerminalSlotNotReclaimedAndNoBackfill 覆盖：终态槽（succeeded/failed）不再认领；
// 漏掉的旧槽不补跑（只可能有一行当前分钟槽）；重复 tick 不重复执行 handler。
func TestPGTerminalSlotNotReclaimedAndNoBackfill(t *testing.T) {
	db := pgTestDB(t)
	taskKey := pgTaskKey(t, db)
	pgWaitFreshMinute(t, db)
	s := pgNewScheduler(t, db, "pg-terminal", nil)
	var calls atomic.Int32
	mustRegister(t, s, taskKey, 60*time.Second, 10*time.Second,
		func(_ context.Context, _ LeaseClaim) (RunSummary, error) {
			calls.Add(1)
			return RunSummary{"ok": true}, nil
		})
	ctx := context.Background()

	s.runTick(ctx)
	pgWaitFor(t, 10*time.Second, "current slot run succeeded", func() bool {
		rows := pgRowsForTask(t, db, taskKey)
		return len(rows) == 1 && rows[0].Status == string(StatusSucceeded)
	})
	r1 := pgRowsForTask(t, db, taskKey)[0]
	if got := pgMinute(t, db); r1.ScheduledFor.Unix() != got.Unix() {
		t.Errorf("scheduled_for = %s, want current DB minute %s", r1.ScheduledFor, got)
	}

	// 同槽再 tick 多次：succeeded 终态不再认领/执行，也不多出行。
	s.runTick(ctx)
	s.runTick(ctx)
	time.Sleep(150 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Errorf("handler calls after re-ticks on succeeded slot = %d, want 1", got)
	}
	if n := pgCountRows(t, db, taskKey); n != 1 {
		t.Errorf("rows after re-ticks = %d, want 1", n)
	}

	// 不补跑旧槽：不存在 scheduled_for 早于当前分钟槽的行。
	var oldSlots int
	if err := db.Raw(`SELECT count(*) FROM core_scheduled_run
		WHERE task_key = ? AND scheduled_for < to_timestamp(floor(extract(epoch from clock_timestamp()) / 60.0) * 60.0)`, taskKey).Scan(&oldSlots).Error; err != nil {
		t.Fatalf("count old slots: %v", err)
	}
	if oldSlots != 0 {
		t.Errorf("found %d backfilled old-slot rows, want 0 (missed slots are never re-run)", oldSlots)
	}

	// 人为改成 failed 终态：同样不再认领（不执行 handler、不改行）。
	if err := db.Exec(`UPDATE core_scheduled_run SET status = 'failed', error = 'forced', finished_at = clock_timestamp() WHERE id = ?`, r1.ID).Error; err != nil {
		t.Fatalf("force failed status: %v", err)
	}
	s.runTick(ctx)
	time.Sleep(150 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Errorf("handler calls after re-tick on failed slot = %d, want 1", got)
	}
	r2 := pgLoadRow(t, db, r1.ID)
	if r2.Status != string(StatusFailed) || r2.Error.String != "forced" || r2.Attempt != 1 {
		t.Errorf("failed terminal row was changed by tick: %+v", r2)
	}
}

// TestPGRetentionCleansOnlyOldTerminalRuns 覆盖：30 天保留清理只删 scheduled_for 超期
// 的终态行（succeeded/failed）；超龄 running 行（哪怕 31 天前）必须保留。
func TestPGRetentionCleansOnlyOldTerminalRuns(t *testing.T) {
	db := pgTestDB(t)
	taskKey := pgTaskKey(t, db)
	s := pgNewScheduler(t, db, "pg-retention", nil)

	ids := map[string]string{}
	seed := func(name, scheduledExpr, statusLiteral, leaseExpr string) {
		id := uuid.NewString()
		ids[name] = id
		q := `INSERT INTO core_scheduled_run
			(id, task_key, scheduled_for, status, attempt, worker_id, lease_until, started_at, summary_json)
			VALUES (?, ?, ` + scheduledExpr + `, ` + statusLiteral + `, 1, 'seed-worker', ` + leaseExpr + `, ` + scheduledExpr + `, '{}'::jsonb)`
		if err := db.Exec(q, id, taskKey).Error; err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	seed("old-succeeded", "clock_timestamp() - interval '31 days'", "'succeeded'", "clock_timestamp() + interval '1 hour'")
	seed("old-failed", "clock_timestamp() - interval '31 days'", "'failed'", "clock_timestamp() + interval '1 hour'")
	// 超龄 running：租约在未来（不会过期被接管），保留期清理绝不能删它。
	seed("old-running", "clock_timestamp() - interval '31 days'", "'running'", "clock_timestamp() + interval '48 hours'")
	seed("recent-succeeded", "clock_timestamp() - interval '1 day'", "'succeeded'", "clock_timestamp() + interval '1 hour'")

	ctx := context.Background()
	n, err := s.store.Cleanup(ctx, DefaultRetention)
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if n < 2 {
		t.Errorf("cleanup deleted %d rows, want >= 2 (old succeeded + old failed; other leftover old terminal rows may add)", n)
	}

	exists := func(name string) bool {
		var c int
		if err := db.Raw(`SELECT count(*) FROM core_scheduled_run WHERE id = ?`, ids[name]).Scan(&c).Error; err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		return c == 1
	}
	if exists("old-succeeded") || exists("old-failed") {
		t.Error("old terminal rows must be deleted by 30d retention cleanup")
	}
	if !exists("old-running") {
		t.Error("old running row must NOT be deleted by retention cleanup")
	}
	if !exists("recent-succeeded") {
		t.Error("recent terminal row must be kept")
	}

	// 再清一次：running 仍然保留。
	if _, err := s.store.Cleanup(ctx, DefaultRetention); err != nil {
		t.Fatalf("second Cleanup: %v", err)
	}
	if !exists("old-running") {
		t.Error("old running row must survive repeated retention cleanup")
	}
	if !exists("recent-succeeded") {
		t.Error("recent terminal row must survive repeated retention cleanup")
	}
}

// TestPGHandlerPanicAndTimeoutWriteFailed 覆盖真 PG 下 panic→failed（error=panic: ...）
// 与 handler 超时→failed；终态都有 finished_at/duration_ms。
func TestPGHandlerPanicAndTimeoutWriteFailed(t *testing.T) {
	db := pgTestDB(t)
	panicKey := pgTaskKey(t, db)
	timeoutKey := pgTaskKey(t, db)
	s := pgNewScheduler(t, db, "pg-fail", nil)

	mustRegister(t, s, panicKey, 60*time.Second, 10*time.Second,
		func(context.Context, LeaseClaim) (RunSummary, error) {
			panic("pg boom")
		})
	mustRegister(t, s, timeoutKey, 60*time.Second, 200*time.Millisecond,
		func(ctx context.Context, _ LeaseClaim) (RunSummary, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})

	s.runTick(context.Background())
	pgWaitFor(t, 10*time.Second, "panic and timeout runs failed", func() bool {
		pr := pgRowsForTask(t, db, panicKey)
		tr := pgRowsForTask(t, db, timeoutKey)
		return len(pr) == 1 && pr[0].Status == string(StatusFailed) &&
			len(tr) == 1 && tr[0].Status == string(StatusFailed)
	})
	pr := pgRowsForTask(t, db, panicKey)[0]
	if !pr.Error.Valid || !strings.Contains(pr.Error.String, "panic: pg boom") {
		t.Errorf("panic run error = %v, want contains panic: pg boom", pr.Error)
	}
	if pr.Summary != "{}" {
		t.Errorf("panic run summary = %q, want {}", pr.Summary)
	}
	if !pr.FinishedAt.Valid || !pr.DurationMs.Valid {
		t.Errorf("panic run missing finished_at/duration_ms: %+v", pr)
	}

	tr := pgRowsForTask(t, db, timeoutKey)[0]
	if !tr.Error.Valid || tr.Error.String == "" {
		t.Errorf("timeout run error = %v, want non-empty", tr.Error)
	} else if !strings.Contains(tr.Error.String, "handler_timeout") && !strings.Contains(tr.Error.String, "deadline exceeded") {
		t.Errorf("timeout run error = %q, want handler_timeout/deadline exceeded", tr.Error.String)
	}
	if tr.Summary != "{}" {
		t.Errorf("timeout run summary = %q, want {}", tr.Summary)
	}
	if !tr.FinishedAt.Valid || !tr.DurationMs.Valid {
		t.Errorf("timeout run missing finished_at/duration_ms: %+v", tr)
	}
}

// TestPGLoopStartAndStop 覆盖真实循环端到端：Start 立即 tick → 当前槽执行成功 → 同一槽
// 后续 tick 不重复执行 → Stop 优雅退出后不再写新行。
func TestPGLoopStartAndStop(t *testing.T) {
	db := pgTestDB(t)
	taskKey := pgTaskKey(t, db)
	pgWaitFreshMinute(t, db)
	s := pgNewScheduler(t, db, "pg-loop", func(c *Config) { c.TickInterval = 25 * time.Millisecond })
	var calls atomic.Int32
	mustRegister(t, s, taskKey, 60*time.Second, 10*time.Second,
		func(_ context.Context, _ LeaseClaim) (RunSummary, error) {
			calls.Add(1)
			return RunSummary{"loop": true}, nil
		})
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	pgWaitFor(t, 10*time.Second, "loop current slot succeeded", func() bool {
		rows := pgRowsForTask(t, db, taskKey)
		return len(rows) == 1 && rows[0].Status == string(StatusSucceeded)
	})
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("handler calls = %d, want 1 (same slot across multiple ticks must not rerun)", got)
	}
	time.Sleep(100 * time.Millisecond)
	if n := pgCountRows(t, db, taskKey); n != 1 {
		t.Errorf("rows after Stop = %d, want 1", n)
	}
	r := pgRowsForTask(t, db, taskKey)[0]
	if !pgSummaryEqual(t, r.Summary, `{"loop":true}`) || !r.FinishedAt.Valid || r.Attempt != 1 {
		t.Errorf("loop run row = %+v, want succeeded attempt1 summary loop:true", r)
	}
}
