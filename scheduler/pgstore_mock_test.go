package scheduler

// 本文件用一个最小 database/sql 假驱动 + 真实 gorm postgres dialector，验证 pgStore
// 生成的 SQL 交给 gorm 后的真实形态（$n 占位符、绑定参数顺序/类型）、Rows 扫描与事务编排。
//
// 它不是 PostgreSQL：不验证行锁、READ COMMITTED / EvalPlanQual、clock_timestamp() 在
// 等锁前后的求值等真库语义——这些由 pg_test.go（需授权 PG 测试库）覆盖。本文件的
// 价值是在无 PG 授权时也能覆盖 pgStore 的 gorm Raw/Rows/Exec 路径（默认单测里
// pgStore 其余部分覆盖不到的 SQL 组装与参数错位）。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var fakePGDriverSeq int64

type fakeSQLCall struct {
	query string
	args  []any
}

type fakePGDriver struct {
	mu      sync.Mutex
	queries []fakeSQLCall
	execs   []fakeSQLCall

	queryFn func(query string, args []any) (cols []string, rows [][]driver.Value, err error)
	execFn  func(query string, args []any) (rowsAffected int64, err error)
}

func (d *fakePGDriver) Open(string) (driver.Conn, error) { return &fakePGConn{d: d}, nil }

type fakePGConn struct{ d *fakePGDriver }

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("fakePG: Prepare should not be called (QueryerContext/ExecerContext are implemented)")
}

func (c *fakePGConn) Close() error              { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error) { return fakePGTx{}, nil }

func (c *fakePGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return fakePGTx{}, nil
}

func (c *fakePGConn) QueryContext(_ context.Context, query string, named []driver.NamedValue) (driver.Rows, error) {
	args := namedValues(named)
	c.d.mu.Lock()
	c.d.queries = append(c.d.queries, fakeSQLCall{query: query, args: args})
	fn := c.d.queryFn
	c.d.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("fakePG: unexpected query: %s", query)
	}
	cols, rows, err := fn(query, args)
	if err != nil {
		return nil, err
	}
	return &fakePGRows{cols: cols, rows: rows}, nil
}

func (c *fakePGConn) ExecContext(_ context.Context, query string, named []driver.NamedValue) (driver.Result, error) {
	args := namedValues(named)
	c.d.mu.Lock()
	c.d.execs = append(c.d.execs, fakeSQLCall{query: query, args: args})
	fn := c.d.execFn
	c.d.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("fakePG: unexpected exec: %s", query)
	}
	n, err := fn(query, args)
	if err != nil {
		return nil, err
	}
	return fakePGResult(n), nil
}

type fakePGTx struct{}

func (fakePGTx) Commit() error   { return nil }
func (fakePGTx) Rollback() error { return nil }

type fakePGResult int64

func (r fakePGResult) LastInsertId() (int64, error) { return 0, errors.New("not supported") }
func (r fakePGResult) RowsAffected() (int64, error) { return int64(r), nil }

type fakePGRows struct {
	cols []string
	rows [][]driver.Value
	i    int
}

func (r *fakePGRows) Columns() []string { return r.cols }
func (r *fakePGRows) Close() error      { return nil }

func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.i]
	r.i++
	if len(row) != len(dest) {
		return fmt.Errorf("fakePG: row has %d values, want %d", len(row), len(dest))
	}
	copy(dest, row)
	return nil
}

func namedValues(named []driver.NamedValue) []any {
	out := make([]any, len(named))
	for i, nv := range named {
		out[i] = nv.Value
	}
	return out
}

// newFakePG 返回一个 scripted 假驱动与一个真实的 *gorm.DB（postgres dialector，连接
// 到假驱动；DisableAutomaticPing，不触网、不写库）。MaxOpenConns=1 保证事务内复用同一连接。
func newFakePG(t *testing.T) (*fakePGDriver, *gorm.DB) {
	t.Helper()
	d := &fakePGDriver{}
	name := fmt.Sprintf("scheduler-fake-pg-%d", atomic.AddInt64(&fakePGDriverSeq, 1))
	sql.Register(name, d)
	sqlDB, err := sql.Open(name, "")
	if err != nil {
		t.Fatalf("sql.Open fake driver: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("gorm.Open(fake PG): %v", err)
	}
	return d, db
}

func (d *fakePGDriver) queryCalls() []fakeSQLCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]fakeSQLCall(nil), d.queries...)
}

func (d *fakePGDriver) execCalls() []fakeSQLCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]fakeSQLCall(nil), d.execs...)
}

func fakeArgStr(v any) string { return fmt.Sprintf("%v", v) }

func requireArgs(t *testing.T, what string, got []any, want ...any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d args %v, want %d args %v", what, len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s: arg[%d] = %#v (%T), want %#v (%T)", what, i, got[i], got[i], want[i], want[i])
		}
	}
}

// TestStoreClaimSlotThroughGormRaw 用真实 gorm Raw/Rows 路径验证 ClaimSlot：
// gorm 把 ? 转成 $n；参数顺序/类型正确；RETURNING 行被扫描为 claimedRun；0 行 → nil,nil。
func TestStoreClaimSlotThroughGormRaw(t *testing.T) {
	d, db := newFakePG(t)
	store := &pgStore{db: db}
	taskKey := "device.needle_color.refresh"
	slot := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	d.queryFn = func(q string, args []any) ([]string, [][]driver.Value, error) {
		if !strings.Contains(q, "INSERT INTO core_scheduled_run") {
			return nil, nil, fmt.Errorf("unexpected query: %s", q)
		}
		if strings.Contains(q, "?") {
			return nil, nil, errors.New("gorm left ? placeholder in claim SQL")
		}
		return []string{"id", "task_key", "scheduled_for", "attempt", "worker_id"},
			[][]driver.Value{{"11111111-1111-4111-8111-111111111111", taskKey, slot, int64(1), "worker-1"}}, nil
	}

	got, err := store.ClaimSlot(context.Background(), taskKey, 60*time.Second, 120*time.Second, "worker-1")
	if err != nil {
		t.Fatalf("ClaimSlot: %v", err)
	}
	if got == nil {
		t.Fatal("ClaimSlot returned nil claim for RETURNING row")
	}
	if got.Claim.RunID != "11111111-1111-4111-8111-111111111111" ||
		got.Claim.Attempt != 1 || got.Claim.WorkerID != "worker-1" ||
		got.TaskKey != taskKey || !got.ScheduledFor.Equal(slot) {
		t.Errorf("claimedRun = %+v", got)
	}
	calls := d.queryCalls()
	if len(calls) != 1 {
		t.Fatalf("query calls = %d, want 1", len(calls))
	}
	q := calls[0].query
	for _, want := range []string{
		"ON CONFLICT (task_key, scheduled_for) DO NOTHING",
		"RETURNING id::text, task_key, scheduled_for, attempt, worker_id",
		"$3::double precision", "$4::double precision",
		"clock_timestamp() + make_interval(secs => $7::double precision)",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("gorm-built claim SQL missing %q:\n%s", want, q)
		}
	}
	args := calls[0].args
	if len(args) != 7 {
		t.Fatalf("claim args = %d, want 7: %v", len(args), args)
	}
	if _, err := uuid.Parse(fakeArgStr(args[0])); err != nil {
		t.Errorf("arg[0] (id) = %v, want a uuid string: %v", args[0], err)
	}
	requireArgs(t, "claim args[1:]", args[1:], taskKey, float64(60), float64(60), "running", "worker-1", float64(120))

	// ON CONFLICT DO NOTHING → 0 行：必须是 (nil, nil)，不能当错误。
	d.mu.Lock()
	d.queries = nil
	d.queryFn = func(string, []any) ([]string, [][]driver.Value, error) {
		return []string{"id", "task_key", "scheduled_for", "attempt", "worker_id"}, nil, nil
	}
	d.mu.Unlock()
	conflict, err := store.ClaimSlot(context.Background(), taskKey, 60*time.Second, 120*time.Second, "worker-2")
	if err != nil {
		t.Fatalf("ClaimSlot conflict: %v", err)
	}
	if conflict != nil {
		t.Errorf("ClaimSlot conflict = %+v, want nil", conflict)
	}
}

// TestStoreTakeoverExpiredThroughGormRaw 验证 TakeoverExpired 的真实 gorm SQL 路径：
// ① 拿到过期行 id → ② 锁后重判 → ③ 接管 UPDATE ... RETURNING 或 直接终态化 Exec。
func TestStoreTakeoverExpiredThroughGormRaw(t *testing.T) {
	ctx := context.Background()
	taskKey := "task.take"
	slot := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	startedAt := time.Date(2026, 12, 18, 11, 59, 30, 0, time.UTC)
	runID := "22222222-2222-4222-8222-222222222222"

	baseQuery := func(t *testing.T, d *fakePGDriver, attempt int64, tooOld bool) {
		t.Helper()
		d.queryFn = func(q string, args []any) ([]string, [][]driver.Value, error) {
			switch {
			case strings.Contains(q, "FOR UPDATE SKIP LOCKED"):
				if strings.Contains(q, "?") {
					return nil, nil, errors.New("gorm left ? in takeover select")
				}
				requireArgs(t, "takeover select args", args, "running", taskKey)
				return []string{"id"}, [][]driver.Value{{runID}}, nil
			case strings.Contains(q, "still_expired"):
				if strings.Contains(q, "?") {
					return nil, nil, errors.New("gorm left ? in takeover recheck")
				}
				if !strings.Contains(q, "make_interval(secs => $1::double precision)") || !strings.Contains(q, "WHERE id = $2") {
					return nil, nil, fmt.Errorf("unexpected recheck SQL: %s", q)
				}
				requireArgs(t, "takeover recheck args", args, float64(300), runID)
				return []string{"task_key", "scheduled_for", "attempt", "status", "worker_id", "started_at", "still_expired", "too_old"},
					[][]driver.Value{{taskKey, slot, attempt, "running", "old-worker", startedAt, true, tooOld}}, nil
			case strings.Contains(q, "RETURNING attempt, worker_id, task_key, scheduled_for"):
				if !strings.Contains(q, "attempt = attempt + 1") {
					return nil, nil, fmt.Errorf("unexpected takeover update SQL: %s", q)
				}
				requireArgs(t, "takeover update args", args,
					"new-worker", float64(120), runID, "running", attempt, "old-worker")
				return []string{"attempt", "worker_id", "task_key", "scheduled_for"},
					[][]driver.Value{{attempt + 1, "new-worker", taskKey, slot}}, nil
			default:
				return nil, nil, fmt.Errorf("unexpected takeover query: %s", q)
			}
		}
	}

	t.Run("takeover", func(t *testing.T) {
		d, db := newFakePG(t)
		baseQuery(t, d, 1, false)
		out, err := (&pgStore{db: db}).TakeoverExpired(ctx, []string{taskKey}, "new-worker", 120*time.Second, 3, 5*time.Minute)
		if err != nil {
			t.Fatalf("TakeoverExpired: %v", err)
		}
		if out == nil || out.Claim == nil || out.Terminalized {
			t.Fatalf("outcome = %+v, want Claim", out)
		}
		if out.Claim.Claim.RunID != runID || out.Claim.Claim.Attempt != 2 ||
			out.Claim.Claim.WorkerID != "new-worker" || out.Claim.TaskKey != taskKey ||
			!out.Claim.ScheduledFor.Equal(slot) {
			t.Errorf("takeover claim = %+v", out.Claim)
		}
		if qs := d.queryCalls(); len(qs) != 3 {
			t.Errorf("takeover query calls = %d, want 3 (select, recheck, update)", len(qs))
		}
		if es := d.execCalls(); len(es) != 0 {
			t.Errorf("takeover should not Exec, got %d", len(es))
		}
	})

	for _, tc := range []struct {
		name    string
		attempt int64
		tooOld  bool
		wantErr string
	}{
		{"max_attempts", 3, false, TakeoverErrorMaxAttempts},
		{"slot_too_old", 1, true, TakeoverErrorSlotTooOld},
		{"max_attempts_wins_over_slot_too_old", 3, true, TakeoverErrorMaxAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, db := newFakePG(t)
			baseQuery(t, d, tc.attempt, tc.tooOld)
			d.execFn = func(q string, args []any) (int64, error) {
				if !strings.Contains(q, "SET status = $1") || strings.Contains(q, "?") {
					return 0, fmt.Errorf("unexpected terminalize SQL: %s", q)
				}
				if !strings.Contains(q, "error = $2") || !strings.Contains(q, "WHERE id = $3") ||
					!strings.Contains(q, "AND status = $4") || !strings.Contains(q, "AND attempt = $5") ||
					!strings.Contains(q, "AND worker_id = $6") {
					return 0, fmt.Errorf("terminalize SQL placeholders unexpected: %s", q)
				}
				requireArgs(t, "terminalize args", args,
					"failed", tc.wantErr, runID, "running", tc.attempt, "old-worker")
				return 1, nil
			}
			out, err := (&pgStore{db: db}).TakeoverExpired(ctx, []string{taskKey}, "new-worker", 120*time.Second, 3, 5*time.Minute)
			if err != nil {
				t.Fatalf("TakeoverExpired: %v", err)
			}
			if out == nil || !out.Terminalized || out.TerminalError != tc.wantErr || out.RunID != runID || out.TaskKey != taskKey {
				t.Errorf("outcome = %+v, want terminalized %s", out, tc.wantErr)
			}
			if es := d.execCalls(); len(es) != 1 {
				t.Errorf("terminalize exec calls = %d, want 1", len(es))
			}
			if qs := d.queryCalls(); len(qs) != 2 {
				t.Errorf("terminalize query calls = %d, want 2 (select, recheck; no update)", len(qs))
			}
		})
	}

	t.Run("recheck_not_expired", func(t *testing.T) {
		d, db := newFakePG(t)
		d.queryFn = func(q string, args []any) ([]string, [][]driver.Value, error) {
			switch {
			case strings.Contains(q, "FOR UPDATE SKIP LOCKED"):
				return []string{"id"}, [][]driver.Value{{runID}}, nil
			case strings.Contains(q, "still_expired"):
				return []string{"task_key", "scheduled_for", "attempt", "status", "worker_id", "started_at", "still_expired", "too_old"},
					[][]driver.Value{{taskKey, slot, int64(1), "running", "old-worker", startedAt, false, false}}, nil
			default:
				return nil, nil, fmt.Errorf("unexpected query: %s", q)
			}
		}
		out, err := (&pgStore{db: db}).TakeoverExpired(ctx, []string{taskKey}, "new-worker", 120*time.Second, 3, 5*time.Minute)
		if err != nil {
			t.Fatalf("TakeoverExpired: %v", err)
		}
		if out != nil {
			t.Errorf("outcome = %+v, want nil when recheck says not expired", out)
		}
		if n := len(d.execCalls()); n != 0 {
			t.Errorf("exec calls = %d, want 0 after failed recheck", n)
		}
	})
}

// TestStoreFinishVerifyLeaseThroughGormRaw 验证 gorm 事务中的 VerifyLease 与 Finish：
// 两条查询（锁 id → clock_timestamp 复核）真的由 gorm 事务连接发出；Finish 的 UPDATE
// 参数/WHERE 防御条件正确；复核 false → ErrLeaseLost 且无 UPDATE；非法状态在 SQL 前拒绝。
func TestStoreFinishVerifyLeaseThroughGormRaw(t *testing.T) {
	ctx := context.Background()
	runID := "33333333-3333-4333-8333-333333333333"
	claim := LeaseClaim{RunID: runID, Attempt: 2, WorkerID: "worker-1"}

	// scriptVerifies 让假驱动按顺序回应：锁行（id）→ 复核（bool）。
	scriptVerifies := func(t *testing.T, d *fakePGDriver, lockFound, checkOK bool) {
		t.Helper()
		step := 0
		d.queryFn = func(q string, args []any) ([]string, [][]driver.Value, error) {
			step++
			switch step {
			case 1:
				if !strings.Contains(q, "SELECT id::text FROM core_scheduled_run WHERE id = $1 FOR UPDATE") {
					return nil, nil, fmt.Errorf("unexpected lock SQL: %s", q)
				}
				if strings.Contains(q, "LEASE") || strings.Contains(q, "clock_timestamp") {
					return nil, nil, fmt.Errorf("lock SQL must not compare time/lease: %s", q)
				}
				requireArgs(t, "lock args", args, runID)
				if !lockFound {
					return []string{"id"}, nil, nil
				}
				return []string{"id"}, [][]driver.Value{{runID}}, nil
			case 2:
				if !strings.Contains(q, "status = $1 AND worker_id = $2 AND attempt = $3 AND lease_until > clock_timestamp()") {
					return nil, nil, fmt.Errorf("unexpected recheck SQL: %s", q)
				}
				requireArgs(t, "recheck args", args, "running", "worker-1", int64(2), runID)
				return []string{"?column?"}, [][]driver.Value{{checkOK}}, nil
			default:
				return nil, nil, fmt.Errorf("unexpected extra query: %s", q)
			}
		}
	}

	t.Run("VerifyLease_ok", func(t *testing.T) {
		d, db := newFakePG(t)
		scriptVerifies(t, d, true, true)
		err := db.Transaction(func(tx *gorm.DB) error { return VerifyLease(ctx, tx, claim) })
		if err != nil {
			t.Fatalf("VerifyLease in gorm transaction: %v", err)
		}
		if n := len(d.queryCalls()); n != 2 {
			t.Errorf("VerifyLease queries = %d, want 2 (lock then recheck)", n)
		}
	})

	t.Run("VerifyLease_lease_lost", func(t *testing.T) {
		d, db := newFakePG(t)
		scriptVerifies(t, d, true, false)
		err := db.Transaction(func(tx *gorm.DB) error { return VerifyLease(ctx, tx, claim) })
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("VerifyLease = %v, want ErrLeaseLost", err)
		}
	})

	t.Run("VerifyLease_row_missing", func(t *testing.T) {
		d, db := newFakePG(t)
		scriptVerifies(t, d, false, false)
		err := db.Transaction(func(tx *gorm.DB) error { return VerifyLease(ctx, tx, claim) })
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("VerifyLease = %v, want ErrLeaseLost", err)
		}
		if n := len(d.queryCalls()); n != 1 {
			t.Errorf("row-missing VerifyLease queries = %d, want 1 (stop after lock miss)", n)
		}
	})

	t.Run("Finish_ok", func(t *testing.T) {
		d, db := newFakePG(t)
		scriptVerifies(t, d, true, true)
		d.execFn = func(q string, args []any) (int64, error) {
			if strings.Contains(q, "?") {
				return 0, errors.New("gorm left ? in finish SQL")
			}
			if !strings.Contains(q, "SET status = $1") || !strings.Contains(q, "summary_json = $3::jsonb") ||
				!strings.Contains(q, "WHERE id = $4") || !strings.Contains(q, "AND status = $5") ||
				!strings.Contains(q, "AND attempt = $6") || !strings.Contains(q, "AND worker_id = $7") {
				return 0, fmt.Errorf("unexpected finish SQL: %s", q)
			}
			// error 列在成功时必须是 NULL（nil），不是空串。
			requireArgs(t, "finish args", args,
				"succeeded", nil, `{"a":1}`, runID, "running", int64(2), "worker-1")
			return 1, nil
		}
		if err := (&pgStore{db: db}).Finish(ctx, claim, StatusSucceeded, []byte(`{"a":1}`), ""); err != nil {
			t.Fatalf("Finish: %v", err)
		}
		if n := len(d.execCalls()); n != 1 {
			t.Errorf("finish exec calls = %d, want 1", n)
		}
		if n := len(d.queryCalls()); n != 2 {
			t.Errorf("finish queries = %d, want 2 (lock then recheck)", n)
		}
	})

	t.Run("Finish_failed_writes_error", func(t *testing.T) {
		d, db := newFakePG(t)
		scriptVerifies(t, d, true, true)
		d.execFn = func(q string, args []any) (int64, error) {
			requireArgs(t, "finish failed args", args,
				"failed", "boom", `{"scanned":1}`, runID, "running", int64(2), "worker-1")
			return 1, nil
		}
		if err := (&pgStore{db: db}).Finish(ctx, claim, StatusFailed, []byte(`{"scanned":1}`), "boom"); err != nil {
			t.Fatalf("Finish failed: %v", err)
		}
	})

	t.Run("Finish_lease_lost", func(t *testing.T) {
		d, db := newFakePG(t)
		scriptVerifies(t, d, true, false)
		err := (&pgStore{db: db}).Finish(ctx, claim, StatusSucceeded, []byte(`{}`), "")
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("Finish = %v, want ErrLeaseLost", err)
		}
		if n := len(d.execCalls()); n != 0 {
			t.Errorf("exec calls = %d, want 0 when recheck fails", n)
		}
	})

	t.Run("Finish_rows_affected_zero_is_lease_lost", func(t *testing.T) {
		d, db := newFakePG(t)
		scriptVerifies(t, d, true, true)
		d.execFn = func(string, []any) (int64, error) { return 0, nil }
		err := (&pgStore{db: db}).Finish(ctx, claim, StatusSucceeded, []byte(`{}`), "")
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("Finish (0 rows) = %v, want ErrLeaseLost", err)
		}
	})

	t.Run("Finish_rejects_running_before_sql", func(t *testing.T) {
		d, db := newFakePG(t)
		err := (&pgStore{db: db}).Finish(ctx, claim, StatusRunning, []byte(`{}`), "")
		if !errors.Is(err, ErrInvalidTransition) {
			t.Fatalf("Finish(running) = %v, want ErrInvalidTransition", err)
		}
		if len(d.queryCalls()) != 0 || len(d.execCalls()) != 0 {
			t.Error("Finish(running) must not execute SQL")
		}
	})
}

// TestStoreCleanupThroughGormRaw 验证 Cleanup 的 Exec 参数：只绑定两个终态 + 保留秒数。
func TestStoreCleanupThroughGormRaw(t *testing.T) {
	d, db := newFakePG(t)
	d.execFn = func(q string, args []any) (int64, error) {
		if strings.Contains(q, "?") {
			return 0, errors.New("gorm left ? in cleanup SQL")
		}
		if !strings.Contains(q, "status IN ($1, $2)") || !strings.Contains(q, "scheduled_for < clock_timestamp() - make_interval(secs => $3::double precision)") {
			return 0, fmt.Errorf("unexpected cleanup SQL: %s", q)
		}
		requireArgs(t, "cleanup args", args, "succeeded", "failed", float64(DefaultRetention.Seconds()))
		for _, a := range args {
			if a == "running" {
				t.Errorf("cleanup must not bind running status: %v", args)
			}
		}
		return 2, nil
	}
	n, err := (&pgStore{db: db}).Cleanup(context.Background(), DefaultRetention)
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if n != 2 {
		t.Errorf("Cleanup rows = %d, want 2", n)
	}
	if len(d.execCalls()) != 1 {
		t.Errorf("cleanup exec calls = %d, want 1", len(d.execCalls()))
	}
}
