package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// fakeBase 是所有 fake 单测的固定时间：12:00:05 UTC，当前 60s 槽 = 12:00:00。
var fakeBase = time.Date(2026, 12, 18, 12, 0, 5, 0, time.UTC)

// discardLogger 让单测安静；需要断言日志时另行实现捕获 logger。
type discardLogger struct{}

func (discardLogger) Debugw(context.Context, string, ...any) {}
func (discardLogger) Infow(context.Context, string, ...any)  {}
func (discardLogger) Warnw(context.Context, string, ...any)  {}
func (discardLogger) Errorw(context.Context, string, ...any) {}
func (l discardLogger) With(...any) Logger                   { return l }

// claimRecorder 记录 handler 收到的凭证（并发安全）。
type claimRecorder struct {
	mu     sync.Mutex
	claims []LeaseClaim
}

func (r *claimRecorder) add(c LeaseClaim) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.claims = append(r.claims, c)
}

func (r *claimRecorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.claims)
}

func (r *claimRecorder) list() []LeaseClaim {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]LeaseClaim(nil), r.claims...)
}

// newFakeFixture 构造一套"假 store + 手动 Clock"的单测环境（不触碰任何数据库）。
func newFakeFixture(t *testing.T, mutate func(*Config)) (*Scheduler, *fakeStore, *fakeClock) {
	t.Helper()
	clk := newFakeClock(fakeBase)
	st := newFakeStore(clk.Now)
	cfg := Config{
		WorkerID: "worker-test",
		Clock:    clk,
		Logger:   discardLogger{},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := newScheduler(cfg, st)
	if err != nil {
		t.Fatalf("newScheduler: %v", err)
	}
	return s, st, clk
}

func mustRegister(t *testing.T, s *Scheduler, key string, interval, timeout time.Duration, h Handler) {
	t.Helper()
	if err := s.Register(key, interval, timeout, h); err != nil {
		t.Fatalf("Register(%q): %v", key, err)
	}
}

func noopHandler(context.Context, LeaseClaim) (RunSummary, error) { return nil, nil }

// TestNewDefaultsAndConfigValidation 钉住默认配置（15s tick / 120s 租约 / 3 attempts /
// 5m 槽上限 / 30d 保留 / 1h 清理）与负值校验、显式覆盖。
func TestNewDefaultsAndConfigValidation(t *testing.T) {
	db := &gorm.DB{}
	s, err := New(Config{DB: db})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"TickInterval", s.cfg.TickInterval, 15 * time.Second},
		{"LeaseDuration", s.cfg.LeaseDuration, 120 * time.Second},
		{"MaxAttempts", s.cfg.MaxAttempts, 3},
		{"MaxSlotAge", s.cfg.MaxSlotAge, 5 * time.Minute},
		{"Retention", s.cfg.Retention, 30 * 24 * time.Hour},
		{"CleanupInterval", s.cfg.CleanupInterval, time.Hour},
		{"FinishTimeout", s.cfg.FinishTimeout, 10 * time.Second},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("default %s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if s.workerID == "" {
		t.Error("default WorkerID is empty")
	}
	if s.clock == nil || s.logger == nil {
		t.Error("default clock/logger must be non-nil")
	}
	s2, err := New(Config{DB: db})
	if err != nil {
		t.Fatalf("New second: %v", err)
	}
	if s.workerID == s2.workerID {
		t.Errorf("two New() instances share default WorkerID %q", s.workerID)
	}

	if _, err := New(Config{}); !errors.Is(err, ErrNilDB) {
		t.Errorf("New(no DB) = %v, want ErrNilDB", err)
	}

	negatives := []struct {
		name string
		cfg  Config
	}{
		{"TickInterval", Config{DB: db, TickInterval: -time.Second}},
		{"LeaseDuration", Config{DB: db, LeaseDuration: -time.Second}},
		{"MaxAttempts", Config{DB: db, MaxAttempts: -1}},
		{"MaxSlotAge", Config{DB: db, MaxSlotAge: -time.Second}},
		{"Retention", Config{DB: db, Retention: -time.Second}},
		{"CleanupInterval", Config{DB: db, CleanupInterval: -time.Second}},
		{"FinishTimeout", Config{DB: db, FinishTimeout: -time.Second}},
	}
	for _, c := range negatives {
		if _, err := New(c.cfg); err == nil {
			t.Errorf("New with negative %s should error", c.name)
		}
	}

	custom, err := New(Config{
		DB:              db,
		WorkerID:        " worker-override ",
		TickInterval:    3 * time.Second,
		LeaseDuration:   7 * time.Second,
		MaxAttempts:     2,
		MaxSlotAge:      90 * time.Second,
		Retention:       48 * time.Hour,
		CleanupInterval: 5 * time.Minute,
		FinishTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("New custom: %v", err)
	}
	if custom.workerID != "worker-override" {
		t.Errorf("WorkerID = %q, want trimmed override", custom.workerID)
	}
	if custom.cfg.TickInterval != 3*time.Second || custom.cfg.LeaseDuration != 7*time.Second ||
		custom.cfg.MaxAttempts != 2 || custom.cfg.MaxSlotAge != 90*time.Second ||
		custom.cfg.Retention != 48*time.Hour || custom.cfg.CleanupInterval != 5*time.Minute ||
		custom.cfg.FinishTimeout != 2*time.Second {
		t.Errorf("custom config not preserved: %+v", custom.cfg)
	}
}

// TestRegisterValidationAndLifecycle 覆盖 Register 校验/重复、Start/Stop 生命周期幂等。
func TestRegisterValidationAndLifecycle(t *testing.T) {
	s, _, _ := newFakeFixture(t, nil)
	ctx := context.Background()
	h := noopHandler

	badRegs := []struct {
		name     string
		key      string
		interval time.Duration
		timeout  time.Duration
		h        Handler
		wantErr  error
	}{
		{"empty key", "", 60 * time.Second, 45 * time.Second, h, ErrInvalidTask},
		{"blank key", "   ", 60 * time.Second, 45 * time.Second, h, ErrInvalidTask},
		{"zero interval", "k", 0, 45 * time.Second, h, ErrInvalidTask},
		{"negative interval", "k", -time.Second, 45 * time.Second, h, ErrInvalidTask},
		{"sub-second interval", "k", 500 * time.Millisecond, 45 * time.Second, h, ErrInvalidTask},
		{"non-whole-second interval", "k", 1500 * time.Millisecond, 45 * time.Second, h, ErrInvalidTask},
		{"zero timeout", "k", 60 * time.Second, 0, h, ErrInvalidTask},
		{"negative timeout", "k", 60 * time.Second, -time.Second, h, ErrInvalidTask},
		{"nil handler", "k", 60 * time.Second, 45 * time.Second, nil, ErrInvalidTask},
	}
	for _, c := range badRegs {
		err := s.Register(c.key, c.interval, c.timeout, c.h)
		if !errors.Is(err, c.wantErr) {
			t.Errorf("%s: Register err = %v, want %v", c.name, err, c.wantErr)
		}
	}

	// 未注册任务不能 Start。
	if err := s.Start(ctx); !errors.Is(err, ErrNoTasks) {
		t.Errorf("Start without tasks = %v, want ErrNoTasks", err)
	}
	// Stop 在 Start 前是幂等的 no-op。
	if err := s.Stop(ctx); err != nil {
		t.Errorf("Stop before Start = %v, want nil", err)
	}

	if err := s.Register("task.ok", 60*time.Second, 45*time.Second, h); err != nil {
		t.Fatalf("Register valid: %v", err)
	}
	if err := s.Register("task.ok", 60*time.Second, 45*time.Second, h); !errors.Is(err, ErrDuplicateTask) {
		t.Errorf("duplicate Register = %v, want ErrDuplicateTask", err)
	}

	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := s.Start(ctx); !errors.Is(err, ErrAlreadyStarted) {
		t.Errorf("second Start = %v, want ErrAlreadyStarted", err)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := s.Stop(ctx); err != nil {
		t.Errorf("second Stop = %v, want nil", err)
	}
	if err := s.Start(ctx); !errors.Is(err, ErrAlreadyStarted) {
		t.Errorf("Start after Stop = %v, want ErrAlreadyStarted (single-use scheduler)", err)
	}
}

// TestOneRunPerSlotAndNoMissedSlotBackfill 覆盖：一槽一条、同槽重复 tick 不重复执行、
// 跨分钟新槽正常执行、停机/漏掉的槽不补建（只插当前槽）。
func TestOneRunPerSlotAndNoMissedSlotBackfill(t *testing.T) {
	s, st, clk := newFakeFixture(t, nil)
	rec := &claimRecorder{}
	mustRegister(t, s, "task.slot", 60*time.Second, 5*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			rec.add(claim)
			return RunSummary{"scanned": 1}, nil
		})
	ctx := context.Background()

	s.runTick(ctx)
	waitFor(t, "first run succeeded", func() bool {
		rows := st.rowsForTask("task.slot")
		return len(rows) == 1 && rows[0].Status == StatusSucceeded
	})
	rows := st.rowsForTask("task.slot")
	r := rows[0]
	wantSlot := fakeBase.Truncate(60 * time.Second)
	if !r.ScheduledFor.Equal(wantSlot) {
		t.Errorf("scheduled_for = %s, want %s", r.ScheduledFor, wantSlot)
	}
	if r.Attempt != 1 {
		t.Errorf("attempt = %d, want 1", r.Attempt)
	}
	if r.WorkerID != "worker-test" {
		t.Errorf("worker_id = %q, want worker-test", r.WorkerID)
	}
	if r.Summary != `{"scanned":1}` {
		t.Errorf("summary_json = %q, want scanned:1", r.Summary)
	}
	if r.Error != "" {
		t.Errorf("error = %q, want empty on success", r.Error)
	}
	if r.FinishedAt == nil || r.DurationMs == nil {
		t.Errorf("finished_at/duration_ms must be set on success: %+v", r)
	}
	if rec.list()[0].Attempt != 1 || rec.list()[0].RunID != r.ID || rec.list()[0].WorkerID != "worker-test" {
		t.Errorf("handler claim = %+v, row = %+v", rec.list()[0], r)
	}

	// 同一槽再次 tick：不新建、不重复执行。
	s.runTick(ctx)
	time.Sleep(20 * time.Millisecond)
	if n := rec.len(); n != 1 {
		t.Errorf("handler called %d times within same slot, want 1", n)
	}
	if n := st.totalRows(); n != 1 {
		t.Errorf("rows = %d within same slot, want 1", n)
	}

	// 下一个 60s 槽：新行、再执行一次。
	clk.Advance(60 * time.Second)
	s.runTick(ctx)
	waitFor(t, "second slot run succeeded", func() bool {
		rows := st.rowsForTask("task.slot")
		return len(rows) == 2 && rows[1].Status == StatusSucceeded
	})
	if rec.len() != 2 {
		t.Errorf("handler calls after second slot = %d, want 2", rec.len())
	}

	// 跳过 3 个槽（模拟停机/漏槽）再 tick：只认领当前槽，不补 12:02 / 12:03。
	clk.Advance(3 * time.Minute) // 12:04:05
	s.runTick(ctx)
	waitFor(t, "fourth run succeeded", func() bool {
		rows := st.rowsForTask("task.slot")
		return len(rows) == 3 && rows[2].Status == StatusSucceeded
	})
	rows = st.rowsForTask("task.slot")
	gotSlots := []time.Time{rows[0].ScheduledFor, rows[1].ScheduledFor, rows[2].ScheduledFor}
	wantSlots := []time.Time{
		fakeBase.Truncate(60 * time.Second),
		fakeBase.Add(60 * time.Second).Truncate(60 * time.Second),
		fakeBase.Add(4 * time.Minute).Truncate(60 * time.Second),
	}
	for i := range wantSlots {
		if !gotSlots[i].Equal(wantSlots[i]) {
			t.Errorf("slot[%d] = %s, want %s (missed slots must not be backfilled)", i, gotSlots[i], wantSlots[i])
		}
	}
	if rec.len() != 3 {
		t.Errorf("handler calls = %d, want 3 (no missed-slot replay)", rec.len())
	}
}

// TestTwoInstancesSameSlotOnlyOneHandler 覆盖两实例并发抢同一 task_key+scheduled_for：
// 只有一个 INSERT RETURNING 到行、只有一个 handler 进入，表里只有一条 run。
func TestTwoInstancesSameSlotOnlyOneHandler(t *testing.T) {
	clk := newFakeClock(fakeBase)
	st := newFakeStore(clk.Now)
	sa := newFakeSchedulerForTest(t, st, clk, "worker-a", nil)
	sb := newFakeSchedulerForTest(t, st, clk, "worker-b", nil)

	entered := make(chan LeaseClaim, 2)
	release := make(chan struct{})
	var once sync.Once
	releaseAll := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseAll)

	h := func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
		entered <- claim
		<-release
		return RunSummary{"ok": true}, nil
	}
	mustRegister(t, sa, "task.race", 60*time.Second, 10*time.Second, h)
	mustRegister(t, sb, "task.race", 60*time.Second, 10*time.Second, h)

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

	var first LeaseClaim
	select {
	case first = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no handler entered within 2s")
	}
	// 再等一会：若冲突处理有 bug（两个都认领成功），第二个 handler 会进入并往缓冲通道发。
	time.Sleep(50 * time.Millisecond)
	if extra := len(entered); extra != 0 {
		t.Errorf("more than one handler entered same slot (extra=%d)", extra)
	}
	if n := st.claimCallCount(); n != 2 {
		t.Errorf("claimCalls = %d, want 2 (both instances attempted)", n)
	}
	rows := st.rowsForTask("task.race")
	if len(rows) != 1 {
		t.Fatalf("rows for same slot = %d, want 1", len(rows))
	}
	r := rows[0]
	if r.Status != StatusRunning || r.Attempt != 1 {
		t.Errorf("row after claim = %+v, want running attempt=1", r)
	}
	if r.WorkerID != "worker-a" && r.WorkerID != "worker-b" {
		t.Errorf("worker_id = %q, want one of the two instances", r.WorkerID)
	}
	if r.ID != first.RunID || first.WorkerID != r.WorkerID {
		t.Errorf("handler claim %+v inconsistent with row %+v", first, r)
	}
	if !r.ScheduledFor.Equal(fakeBase.Truncate(60 * time.Second)) {
		t.Errorf("scheduled_for = %s, want DB 60s slot", r.ScheduledFor)
	}

	releaseAll()
	waitFor(t, "single run succeeded", func() bool {
		got, ok := st.row(first.RunID)
		return ok && got.Status == StatusSucceeded
	})
	time.Sleep(20 * time.Millisecond)
	if extra := len(entered); extra != 0 {
		t.Errorf("second handler entered after release (extra=%d), want only one execution", extra)
	}
	if n := len(st.finishLog()); n != 1 {
		t.Errorf("finish calls = %d, want 1 (conflict owner should not finish)", n)
	}
}

func newFakeSchedulerForTest(t *testing.T, st runStore, clk *fakeClock, workerID string, mutate func(*Config)) *Scheduler {
	t.Helper()
	cfg := Config{WorkerID: workerID, Clock: clk, Logger: discardLogger{}}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := newScheduler(cfg, st)
	if err != nil {
		t.Fatalf("newScheduler(%s): %v", workerID, err)
	}
	return s
}

// TestTakeoverResetsAndOldAttemptCannotOverwrite 覆盖：租约过期后另一实例接管
// (attempt=2、started_at/summary 等重置)；旧 attempt 的迟到终态写入被 fencing 拒绝、
// 不覆盖新 owner 的结果；新 owner 完成后旧 attempt 仍写不进去。
func TestTakeoverResetsAndOldAttemptCannotOverwrite(t *testing.T) {
	clk := newFakeClock(fakeBase)
	st := newFakeStore(clk.Now)
	sa := newFakeSchedulerForTest(t, st, clk, "worker-a", nil)
	sb := newFakeSchedulerForTest(t, st, clk, "worker-b", nil)

	enteredA := make(chan LeaseClaim, 1)
	enteredB := make(chan LeaseClaim, 1)
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	var onceA, onceB sync.Once
	relA := func() { onceA.Do(func() { close(releaseA) }) }
	relB := func() { onceB.Do(func() { close(releaseB) }) }
	t.Cleanup(relA)
	t.Cleanup(relB)

	mustRegister(t, sa, "task.takeover", 60*time.Second, 30*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			enteredA <- claim
			<-releaseA
			return RunSummary{"owner": "a"}, nil
		})
	mustRegister(t, sb, "task.takeover", 60*time.Second, 30*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			enteredB <- claim
			<-releaseB
			return RunSummary{"owner": "b"}, nil
		})
	ctx := context.Background()

	// A 认领并进入 handler（此时持有 120s 租约，attempt=1）。
	sa.runTick(ctx)
	var claimA LeaseClaim
	select {
	case claimA = <-enteredA:
	case <-time.After(2 * time.Second):
		t.Fatal("instance A handler not entered")
	}
	waitFor(t, "A row running attempt1", func() bool {
		r, ok := st.row(claimA.RunID)
		return ok && r.Status == StatusRunning && r.Attempt == 1
	})

	// 故意留下脏字段，验证接管时重置 finished_at/duration_ms/error/summary_json。
	oldFin := fakeBase.Add(-time.Second)
	oldDur := int64(123)
	st.mutate(claimA.RunID, func(r *fakeRun) {
		r.Error = "stale_error"
		r.Summary = `{"old":1}`
		r.FinishedAt = &oldFin
		r.DurationMs = &oldDur
	})

	// 过租约 120s（12:00:05 → 12:02:06）。
	clk.Advance(121 * time.Second)
	sb.runTakeovers(ctx)

	var claimB LeaseClaim
	select {
	case claimB = <-enteredB:
	case <-time.After(2 * time.Second):
		t.Fatal("instance B takeover handler not entered")
	}
	if claimB.RunID != claimA.RunID {
		t.Errorf("takeover RunID = %q, want same run %q", claimB.RunID, claimA.RunID)
	}
	if claimB.Attempt != 2 {
		t.Errorf("takeover Attempt = %d, want 2", claimB.Attempt)
	}
	if claimB.WorkerID != "worker-b" {
		t.Errorf("takeover WorkerID = %q, want worker-b", claimB.WorkerID)
	}
	waitFor(t, "B row taken over & fields reset", func() bool {
		r, ok := st.row(claimA.RunID)
		if !ok {
			return false
		}
		now := clk.Now()
		return r.Attempt == 2 && r.WorkerID == "worker-b" &&
			r.StartedAt.Equal(now) && r.LeaseUntil.Equal(now.Add(120*time.Second)) &&
			r.FinishedAt == nil && r.DurationMs == nil && r.Error == "" && r.Summary == "{}"
	})
	if r, _ := st.row(claimA.RunID); r.Status != StatusRunning {
		t.Errorf("after takeover status = %s, want running", r.Status)
	}

	// 旧 attempt 恢复：迟到终态必须 ErrLeaseLost，不能覆盖新 owner。
	relA()
	waitFor(t, "old attempt finish rejected as lease lost", func() bool {
		return st.leaseLostFinishes() >= 1
	})
	r, _ := st.row(claimA.RunID)
	if r.Status != StatusRunning || r.Attempt != 2 || r.WorkerID != "worker-b" || r.Summary != "{}" {
		t.Errorf("old attempt terminal write modified new owner's row: %+v", r)
	}

	// 新 owner 成功写终态。
	relB()
	waitFor(t, "B run succeeded", func() bool {
		got, ok := st.row(claimA.RunID)
		return ok && got.Status == StatusSucceeded
	})
	r, _ = st.row(claimA.RunID)
	if r.Attempt != 2 || r.WorkerID != "worker-b" || r.Summary != `{"owner":"b"}` || r.Error != "" {
		t.Errorf("new owner terminal row = %+v", r)
	}
	if r.FinishedAt == nil || r.DurationMs == nil {
		t.Errorf("new owner terminal row missing finished_at/duration_ms: %+v", r)
	}
	time.Sleep(20 * time.Millisecond)
	if r, _ := st.row(claimA.RunID); r.Summary != `{"owner":"b"}` || r.Attempt != 2 {
		t.Errorf("old attempt overwrote new owner's result after success: %+v", r)
	}
}

// TestExpiredTakeoverTerminalizesMaxAttemptsAndSlotTooOld 覆盖过期接管的两个直接终态
// 分支（max_attempts / slot_too_old，优先级固定）、attempt 未满时接管并执行，以及
// 接管后 handler 收到的 attempt 递增。
func TestExpiredTakeoverTerminalizesMaxAttemptsAndSlotTooOld(t *testing.T) {
	s, st, _ := newFakeFixture(t, nil)
	rec := &claimRecorder{}
	mustRegister(t, s, "task.expire", 60*time.Second, 5*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			rec.add(claim)
			return RunSummary{"ok": true}, nil
		})
	slot := fakeBase.Truncate(60 * time.Second)
	seed := func(id string, attempt int, scheduledFor, leaseUntil, startedAt time.Time) {
		st.seed(fakeRun{
			ID: id, TaskKey: "task.expire", ScheduledFor: scheduledFor,
			Status: StatusRunning, Attempt: attempt, WorkerID: "old-worker",
			LeaseUntil: leaseUntil, StartedAt: startedAt, Summary: "{}",
		})
	}
	// A：attempt=3、槽仍新 → max_attempts（先判 attempt，不执行业务）。
	seed("run-a", 3, slot, fakeBase.Add(-time.Second), fakeBase.Add(-30*time.Second))
	// B：attempt=1、槽 6m 前 → slot_too_old（不执行业务）。
	seed("run-b", 1, fakeBase.Add(-6*time.Minute), fakeBase.Add(-2*time.Second), fakeBase.Add(-5*time.Second))
	// C：attempt=3 且槽 6m 前 → 固定先报 max_attempts（优先级）。
	seed("run-c", 3, fakeBase.Add(-6*time.Minute), fakeBase.Add(-3*time.Second), fakeBase.Add(-10*time.Second))
	// D：attempt=2、槽 4m 前（仍 <=5m） → 接管 attempt=3 并执行 handler。
	seed("run-d", 2, fakeBase.Add(-4*time.Minute), fakeBase.Add(-4*time.Second), fakeBase.Add(-20*time.Second))

	s.runTakeovers(context.Background())
	waitFor(t, "takeover handler for run-d", func() bool { return rec.len() == 1 })
	gotClaim := rec.list()[0]
	if gotClaim.RunID != "run-d" || gotClaim.Attempt != 3 || gotClaim.WorkerID != "worker-test" {
		t.Errorf("takeover claim = %+v, want run-d attempt3 worker-test", gotClaim)
	}
	waitFor(t, "run-d succeeded", func() bool {
		r, ok := st.row("run-d")
		return ok && r.Status == StatusSucceeded
	})

	checkFailed := func(id, wantErr string, wantAttempt int, wantDuration int64) {
		t.Helper()
		r, ok := st.row(id)
		if !ok {
			t.Fatalf("row %s missing", id)
		}
		if r.Status != StatusFailed {
			t.Errorf("%s status = %s, want failed", id, r.Status)
		}
		if r.Error != wantErr {
			t.Errorf("%s error = %q, want %q", id, r.Error, wantErr)
		}
		if r.Attempt != wantAttempt {
			t.Errorf("%s attempt = %d, want %d (terminalized rows do not increment)", id, r.Attempt, wantAttempt)
		}
		if r.FinishedAt == nil {
			t.Errorf("%s finished_at is NULL, want set", id)
		}
		if r.DurationMs == nil || *r.DurationMs != wantDuration {
			if r.DurationMs == nil {
				t.Errorf("%s duration_ms is NULL, want %d", id, wantDuration)
			} else {
				t.Errorf("%s duration_ms = %d, want %d", id, *r.DurationMs, wantDuration)
			}
		}
	}
	checkFailed("run-a", TakeoverErrorMaxAttempts, 3, 30000)
	checkFailed("run-b", TakeoverErrorSlotTooOld, 1, 5000)
	checkFailed("run-c", TakeoverErrorMaxAttempts, 3, 10000)

	d, _ := st.row("run-d")
	if d.Status != StatusSucceeded || d.Attempt != 3 || d.WorkerID != "worker-test" {
		t.Errorf("run-d = %+v, want succeeded attempt3 worker-test", d)
	}
	if d.Summary != `{"ok":true}` {
		t.Errorf("run-d summary = %q, want ok:true", d.Summary)
	}
	if n := st.claimCallCount(); n != 0 {
		t.Errorf("claimCalls = %d, want 0 (runTakeovers must not claim new slots)", n)
	}
}

// TestTerminalSlotNotReclaimedAndErrorDoesNotStopLoop 覆盖：failed 终态不再被认领；
// 成功后同槽也不再执行；handler 失败不退出循环，下一分钟槽正常再跑。
func TestTerminalSlotNotReclaimedAndErrorDoesNotStopLoop(t *testing.T) {
	s, st, clk := newFakeFixture(t, nil)
	var calls atomic.Int32
	mustRegister(t, s, "task.terminal", 60*time.Second, 5*time.Second,
		func(_ context.Context, _ LeaseClaim) (RunSummary, error) {
			if calls.Add(1) == 1 {
				return RunSummary{"scanned": 5, "error": 1}, errors.New("boom")
			}
			return RunSummary{"ok": true}, nil
		})
	ctx := context.Background()

	s.runTick(ctx)
	waitFor(t, "first slot failed", func() bool {
		rows := st.rowsForTask("task.terminal")
		return len(rows) == 1 && rows[0].Status == StatusFailed
	})
	r := st.rowsForTask("task.terminal")[0]
	if r.Error != "boom" {
		t.Errorf("error = %q, want boom", r.Error)
	}
	if r.Summary != `{"error":1,"scanned":5}` {
		t.Errorf("failure summary = %q, want scanned/error counts", r.Summary)
	}
	if r.Attempt != 1 || r.FinishedAt == nil || r.DurationMs == nil {
		t.Errorf("failed row fields = %+v, want attempt1 with finished_at/duration_ms", r)
	}

	// 同一槽再 tick：failed 终态不再认领、不重复执行。
	s.runTick(ctx)
	time.Sleep(20 * time.Millisecond)
	if calls.Load() != 1 || st.totalRows() != 1 {
		t.Errorf("after re-tick on failed slot: calls=%d rows=%d, want 1/1", calls.Load(), st.totalRows())
	}

	// 下一分钟槽：循环继续，成功写入。
	clk.Advance(60 * time.Second)
	s.runTick(ctx)
	waitFor(t, "second slot succeeded", func() bool {
		rows := st.rowsForTask("task.terminal")
		return len(rows) == 2 && rows[1].Status == StatusSucceeded
	})
	if calls.Load() != 2 {
		t.Errorf("handler calls = %d, want 2", calls.Load())
	}
	rows := st.rowsForTask("task.terminal")
	if rows[0].Status != StatusFailed || rows[0].Error != "boom" {
		t.Errorf("old failed slot was modified: %+v", rows[0])
	}

	// 成功后同一槽也不再认领。
	clk.Advance(15 * time.Second)
	s.runTick(ctx)
	time.Sleep(20 * time.Millisecond)
	if calls.Load() != 2 || st.totalRows() != 2 {
		t.Errorf("succeeded slot was re-claimed: calls=%d rows=%d", calls.Load(), st.totalRows())
	}
}

// TestDifferentCyclesOverlap 覆盖：上一个周期 handler 仍在跑时，下一分钟槽可以被
// 正常认领并并发执行（不允许一个慢 sweep 拖住下一周期）；两者各自写回终态。
func TestDifferentCyclesOverlap(t *testing.T) {
	s, st, clk := newFakeFixture(t, nil)
	var calls atomic.Int32
	entered := make(chan LeaseClaim, 1)
	release := make(chan struct{})
	var once sync.Once
	releaseFn := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)

	mustRegister(t, s, "task.overlap", 60*time.Second, 30*time.Second,
		func(_ context.Context, claim LeaseClaim) (RunSummary, error) {
			n := calls.Add(1)
			if n == 1 {
				entered <- claim
				<-release
			}
			return RunSummary{"n": n}, nil
		})
	ctx := context.Background()

	s.runTick(ctx)
	var first LeaseClaim
	select {
	case first = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first cycle handler not entered")
	}
	slot1 := fakeBase.Truncate(60 * time.Second)

	// 60s 后：第一个周期 handler 还卡着（租约 120s 未到期），第二个周期应能正常认领执行。
	clk.Advance(60 * time.Second)
	s.runTick(ctx)
	waitFor(t, "second cycle completed while first still running", func() bool {
		rows := st.rowsForTask("task.overlap")
		return len(rows) == 2 && rows[0].ScheduledFor.Equal(slot1) && rows[1].Status == StatusSucceeded
	})
	rows := st.rowsForTask("task.overlap")
	if rows[0].Status != StatusRunning || rows[0].Attempt != 1 {
		t.Errorf("first cycle should still be running attempt1 while second completes: %+v", rows[0])
	}
	if calls.Load() != 2 {
		t.Errorf("handler calls = %d, want 2 concurrent cycles", calls.Load())
	}

	releaseFn()
	waitFor(t, "first cycle finished after release", func() bool {
		got, ok := st.row(first.RunID)
		return ok && got.Status == StatusSucceeded
	})
	if r, _ := st.row(first.RunID); r.Attempt != 1 || r.Summary != `{"n":1}` {
		t.Errorf("first cycle row = %+v, want attempt1 summary n:1", r)
	}
}

// TestHandlerPanicWritesFailedAndLoopContinues 覆盖 panic→failed（error=panic: ...），
// 且 panic 不打崩进程；下个周期循环照常执行。
func TestHandlerPanicWritesFailedAndLoopContinues(t *testing.T) {
	s, st, clk := newFakeFixture(t, nil)
	var calls atomic.Int32
	mustRegister(t, s, "task.panic", 60*time.Second, 5*time.Second,
		func(_ context.Context, _ LeaseClaim) (RunSummary, error) {
			if calls.Add(1) == 1 {
				panic("kaboom")
			}
			return RunSummary{"ok": true}, nil
		})
	ctx := context.Background()

	s.runTick(ctx)
	waitFor(t, "panic run failed", func() bool {
		rows := st.rowsForTask("task.panic")
		return len(rows) == 1 && rows[0].Status == StatusFailed
	})
	r := st.rowsForTask("task.panic")[0]
	if !strings.Contains(r.Error, "panic: kaboom") {
		t.Errorf("panic error = %q, want contains panic: kaboom", r.Error)
	}
	if r.Summary != "{}" {
		t.Errorf("panic summary = %q, want {}", r.Summary)
	}
	if r.FinishedAt == nil || r.DurationMs == nil {
		t.Errorf("panic row missing finished_at/duration_ms: %+v", r)
	}

	clk.Advance(60 * time.Second)
	s.runTick(ctx)
	waitFor(t, "next slot after panic succeeded", func() bool {
		rows := st.rowsForTask("task.panic")
		return len(rows) == 2 && rows[1].Status == StatusSucceeded
	})
	if calls.Load() != 2 {
		t.Errorf("handler calls = %d, want 2 (loop continues after panic)", calls.Load())
	}
}

// TestHandlerErrorIsTruncated 覆盖 error 列安全截断（UTF-8 边界 + 省略号）。
func TestHandlerErrorIsTruncated(t *testing.T) {
	s, st, _ := newFakeFixture(t, nil)
	mustRegister(t, s, "task.longerr", 60*time.Second, 5*time.Second,
		func(_ context.Context, _ LeaseClaim) (RunSummary, error) {
			return RunSummary{"scanned": 1}, errors.New(strings.Repeat("错", 2000))
		})
	s.runTick(context.Background())
	waitFor(t, "long error run failed", func() bool {
		rows := st.rowsForTask("task.longerr")
		return len(rows) == 1 && rows[0].Status == StatusFailed
	})
	r := st.rowsForTask("task.longerr")[0]
	if len(r.Error) > maxErrorBytes+len("…") {
		t.Errorf("error length = %d, want <= %d", len(r.Error), maxErrorBytes+len("…"))
	}
	if !strings.HasSuffix(r.Error, "…") {
		t.Errorf("truncated error missing ellipsis: %q", r.Error[len(r.Error)-10:])
	}
	if strings.ContainsRune(r.Error, '\uFFFD') {
		t.Errorf("truncated error contains replacement rune (UTF-8 boundary bug)")
	}
	if r.Summary != `{"scanned":1}` {
		t.Errorf("failure summary = %q, want preserved scanned:1", r.Summary)
	}
}

// TestHandlerTimeoutWritesFailed 覆盖 handler 超时→failed；即使 handler 忽略 ctx
// 继续阻塞，调度器也不等待它、直接按超时写 failed（迟到结果被丢弃）。
func TestHandlerTimeoutWritesFailed(t *testing.T) {
	s, st, _ := newFakeFixture(t, nil)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	releaseFn := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)

	mustRegister(t, s, "task.timeout", 60*time.Second, 50*time.Millisecond,
		func(_ context.Context, _ LeaseClaim) (RunSummary, error) {
			entered <- struct{}{}
			<-release // 故意忽略 ctx：验证 scheduler 不阻塞等待
			return RunSummary{"late": true}, nil
		})
	s.runTick(context.Background())
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout handler not entered")
	}
	waitFor(t, "timeout run failed", func() bool {
		rows := st.rowsForTask("task.timeout")
		return len(rows) == 1 && rows[0].Status == StatusFailed
	})
	r := st.rowsForTask("task.timeout")[0]
	if !strings.HasPrefix(r.Error, "handler_timeout:") {
		t.Errorf("timeout error = %q, want prefix handler_timeout:", r.Error)
	}
	if r.Summary != "{}" {
		t.Errorf("timeout summary = %q, want {}", r.Summary)
	}

	// 放行迟到的 handler：它返回的 {"late":true} 不能改写已经写好的 failed 终态。
	releaseFn()
	time.Sleep(30 * time.Millisecond)
	r = st.rowsForTask("task.timeout")[0]
	if r.Status != StatusFailed || r.Summary != "{}" {
		t.Errorf("late handler result overwrote timeout terminal state: %+v", r)
	}
}

// TestStopCancelsInFlightHandlerAndWaits 覆盖优雅 Stop：取消在途 handler、等待其收尾
// (failed + context canceled)、Stop 幂等，停止后不再有 tick。
func TestStopCancelsInFlightHandlerAndWaits(t *testing.T) {
	s, st, clk := newFakeFixture(t, nil)
	entered := make(chan struct{}, 1)
	mustRegister(t, s, "task.stop", 60*time.Second, 30*time.Second,
		func(ctx context.Context, _ LeaseClaim) (RunSummary, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return RunSummary{"stopped": true}, ctx.Err()
		})
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("handler not entered after Start")
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	begin := time.Now()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if elapsed := time.Since(begin); elapsed > 1500*time.Millisecond {
		t.Errorf("Stop took %s, want prompt cancellation+wait", elapsed)
	}

	waitFor(t, "canceled handler recorded failed", func() bool {
		rows := st.rowsForTask("task.stop")
		return len(rows) == 1 && rows[0].Status == StatusFailed
	})
	r := st.rowsForTask("task.stop")[0]
	if !strings.Contains(r.Error, "context canceled") {
		t.Errorf("stop error = %q, want context canceled", r.Error)
	}

	if err := s.Stop(context.Background()); err != nil {
		t.Errorf("second Stop = %v, want nil", err)
	}
	claimsBefore := st.claimCallCount()
	clk.Advance(60 * time.Second)
	time.Sleep(30 * time.Millisecond)
	if got := st.claimCallCount(); got != claimsBefore {
		t.Errorf("loop ticked after Stop: claimCalls %d -> %d", claimsBefore, got)
	}
}

// TestParentContextCancelStopsLoop 覆盖 Start(ctx) 的父 ctx 取消也会让循环退出。
func TestParentContextCancelStopsLoop(t *testing.T) {
	s, st, _ := newFakeFixture(t, nil)
	mustRegister(t, s, "task.parent", 60*time.Second, 5*time.Second, noopHandler)
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "first claim after Start", func() bool { return st.claimCallCount() >= 1 })
	cancel()

	done := make(chan error, 1)
	go func() { done <- s.Stop(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Stop after parent cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after parent context cancel")
	}
}

// TestLoopUsesInjectedClockTickIntervalAndSurvivesErrors 覆盖真实循环：用注入的 Clock
// 等待 TickInterval（15s 默认），每一 tick 都会尝试接管+认领；认领/接管失败只记日志、
// 不退出循环，下一 tick 仍正常执行。
func TestLoopUsesInjectedClockTickIntervalAndSurvivesErrors(t *testing.T) {
	s, st, clk := newFakeFixture(t, nil)
	var calls atomic.Int32
	mustRegister(t, s, "task.loop", 60*time.Second, 5*time.Second,
		func(_ context.Context, _ LeaseClaim) (RunSummary, error) {
			calls.Add(1)
			return RunSummary{"ok": true}, nil
		})
	st.setClaimErr(errors.New("claim down")) // 第一个 tick 的 claim 失败
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "first claim attempt", func() bool { return st.claimCallCount() >= 1 })
	if calls.Load() != 0 {
		t.Fatalf("handler ran despite claim error")
	}
	waitFor(t, "loop waiting for next tick", func() bool { return clk.waiterCount() > 0 })
	if ds := clk.afterDurations(); len(ds) == 0 || ds[len(ds)-1] != 15*time.Second {
		t.Errorf("loop After durations = %v, want last == 15s (DefaultTickInterval)", ds)
	}

	// 第二个 tick：claim 恢复 → 当前槽执行成功。
	advanceLoop(t, clk, 15*time.Second)
	waitFor(t, "handler after retry tick", func() bool { return calls.Load() == 1 })
	waitFor(t, "first loop run succeeded", func() bool {
		rows := st.rowsForTask("task.loop")
		return len(rows) == 1 && rows[0].Status == StatusSucceeded
	})

	// 第三个 tick：takeover 查询失败，但同一 tick 仍要尝试认领当前槽（循环不退出）。
	st.setTakeoverErr(errors.New("takeover down"))
	advanceLoop(t, clk, 60*time.Second) // 12:01:20 → 新槽
	waitFor(t, "handler after takeover error tick", func() bool { return calls.Load() == 2 })
	waitFor(t, "second loop run succeeded", func() bool {
		rows := st.rowsForTask("task.loop")
		return len(rows) == 2 && rows[1].Status == StatusSucceeded
	})

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for _, d := range clk.afterDurations() {
		if d != 15*time.Second {
			t.Errorf("loop used After(%s), want always TickInterval 15s", d)
		}
	}
}

// TestCleanupOnlyOldTerminalRowsAndIsThrottled 覆盖：30 天保留只清终态；超龄 running
// 绝不被清理；清理按 CleanupInterval 节流（默认 1h）。
func TestCleanupOnlyOldTerminalRowsAndIsThrottled(t *testing.T) {
	s, st, clk := newFakeFixture(t, nil)
	mustRegister(t, s, "task.cleanup", 60*time.Second, 5*time.Second, noopHandler)

	old := fakeBase.Add(-31 * 24 * time.Hour)
	recent := fakeBase.Add(-24 * time.Hour)
	past := fakeBase.Add(-32 * 24 * time.Hour)
	seed := func(id string, scheduledFor time.Time, status RunStatus, leaseUntil time.Time) {
		st.seed(fakeRun{
			ID: id, TaskKey: "task.cleanup", ScheduledFor: scheduledFor, Status: status,
			Attempt: 1, WorkerID: "seed-worker", LeaseUntil: leaseUntil,
			StartedAt: scheduledFor, FinishedAt: &past, Summary: "{}",
		})
	}
	seed("old-succeeded", old, StatusSucceeded, old.Add(time.Hour))
	seed("old-failed", old, StatusFailed, old.Add(time.Hour))
	// 超龄 running：租约在未来（不会被接管），即使 scheduled_for 超过 30 天也必须保留。
	seed("old-running", old, StatusRunning, fakeBase.Add(48*time.Hour))
	seed("recent-succeeded", recent, StatusSucceeded, recent.Add(time.Hour))

	ctx := context.Background()
	s.runTick(ctx)
	waitFor(t, "first cleanup invoked", func() bool { return st.cleanupCallCount() == 1 })
	if rs := st.retentionSnapshot(); len(rs) != 1 || rs[0] != DefaultRetention {
		t.Errorf("cleanup retention = %v, want %v", rs, DefaultRetention)
	}
	waitFor(t, "current slot handler finished", func() bool {
		rows := st.rowsForTask("task.cleanup")
		for _, r := range rows {
			if r.ScheduledFor.Equal(fakeBase.Truncate(60*time.Second)) && r.Status == StatusSucceeded {
				return true
			}
		}
		return false
	})

	_, oldOK := st.row("old-succeeded")
	_, oldFail := st.row("old-failed")
	_, oldRunning := st.row("old-running")
	_, recentOK := st.row("recent-succeeded")
	if oldOK || oldFail {
		t.Errorf("old terminal rows must be cleaned (old-succeeded=%v old-failed=%v)", oldOK, oldFail)
	}
	if !oldRunning {
		t.Error("old running row must NOT be cleaned by retention")
	}
	if !recentOK {
		t.Error("recent succeeded row must be kept")
	}

	// 同一小时内再 tick：清理被节流。
	s.runTick(ctx)
	time.Sleep(20 * time.Millisecond)
	if n := st.cleanupCallCount(); n != 1 {
		t.Errorf("cleanupCalls after throttled tick = %d, want 1", n)
	}

	// 过 1h（CleanupInterval 默认值）：再次清理。
	clk.Advance(time.Hour)
	s.runTick(ctx)
	waitFor(t, "cleanup after interval", func() bool { return st.cleanupCallCount() == 2 })
	if _, ok := st.row("old-running"); !ok {
		t.Error("old running row must survive every cleanup")
	}
	if _, ok := st.row("recent-succeeded"); !ok {
		t.Error("recent succeeded row must survive second cleanup")
	}
}

// TestVerifyLeaseRejectsNonTransactionHandle 钉住 VerifyLease 的事务句柄守卫：
// 传 nil / 零值 / 普通 *gorm.DB（非事务）一律 ErrNotTransaction，不执行任何 SQL。
func TestVerifyLeaseRejectsNonTransactionHandle(t *testing.T) {
	ctx := context.Background()
	claim := LeaseClaim{RunID: "00000000-0000-0000-0000-000000000001", Attempt: 1, WorkerID: "w"}

	if err := VerifyLease(ctx, nil, claim); !errors.Is(err, ErrNotTransaction) {
		t.Errorf("VerifyLease(nil) = %v, want ErrNotTransaction", err)
	}
	if err := VerifyLease(ctx, &gorm.DB{}, claim); !errors.Is(err, ErrNotTransaction) {
		t.Errorf("VerifyLease(zero gorm.DB) = %v, want ErrNotTransaction", err)
	}

	// 普通 *gorm.DB（ConnPool 是 *sql.DB，没有 Commit/Rollback）不是事务句柄。
	// DisableAutomaticPing 确保这里不发起任何网络连接；本测试是纯本地单测。
	db, err := gorm.Open(
		postgres.Open("host=127.0.0.1 port=1 user=none password=none dbname=none sslmode=disable"),
		&gorm.Config{DisableAutomaticPing: true, Logger: gormlogger.Default.LogMode(gormlogger.Silent)},
	)
	if err != nil {
		t.Fatalf("gorm.Open (no ping): %v", err)
	}
	if isGormTransaction(db) {
		t.Fatal("plain *gorm.DB must not be treated as a transaction")
	}
	if err := VerifyLease(ctx, db, claim); !errors.Is(err, ErrNotTransaction) {
		t.Errorf("VerifyLease(non-tx *gorm.DB) = %v, want ErrNotTransaction", err)
	}
}
