package scheduler

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"
)

// fakeClock 是 Clock 的手动实现。
//
// - Now：返回受控时间（也作为 fakeStore 的"数据库时钟"，单测里两者共用同一时间轴）；
// - After：只登记 waiter 并记录 d；Advance 会唤醒所有已登记 waiter（即"手动 tick"）。
//
// 它不是生产时钟的替代品：真实语义（clock_timestamp/行锁/事务）由 pg_test.go 覆盖。
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []fakeWaiter
	afters  []time.Duration
}

type fakeWaiter struct {
	d  time.Duration
	ch chan time.Time
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiters = append(c.waiters, fakeWaiter{d: d, ch: ch})
	c.afters = append(c.afters, d)
	return ch
}

// Advance 推进受控时间并唤醒当前所有 waiter（调度循环同一时刻只有一个 waiter）。
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	waiters := c.waiters
	c.waiters = nil
	c.mu.Unlock()
	for _, w := range waiters {
		w.ch <- now
	}
}

func (c *fakeClock) waiterCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

func (c *fakeClock) afterDurations() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.afters...)
}

// fakeRun 是 fakeStore 中的内存行，字段与 core_scheduled_run 对齐。
type fakeRun struct {
	ID           string
	TaskKey      string
	ScheduledFor time.Time
	Status       RunStatus
	Attempt      int
	WorkerID     string
	LeaseUntil   time.Time
	StartedAt    time.Time
	FinishedAt   *time.Time
	DurationMs   *int64
	Error        string
	Summary      string
}

func (r fakeRun) clone() fakeRun {
	out := r
	if r.FinishedAt != nil {
		t := *r.FinishedAt
		out.FinishedAt = &t
	}
	if r.DurationMs != nil {
		v := *r.DurationMs
		out.DurationMs = &v
	}
	return out
}

type fakeFinishCall struct {
	Claim   LeaseClaim
	Status  RunStatus
	Summary string
	ErrMsg  string
}

// fakeStore 用内存模拟 runStore 的对外语义（唯一槽、过期接管、attempt 上限、
// 锁后重判、终态失租、只清终态），用于验证调度循环/状态机/摘要/清理编排。
//
// 它无法模拟 PostgreSQL 的行锁与 clock_timestamp() 提前求值陷阱——那部分由
// sql_test.go（SQL 文本契约）和 pg_test.go（真 PG）覆盖；绝不把 fake 当 PG 证据。
type fakeStore struct {
	mu  sync.Mutex
	now func() time.Time

	rows map[string]*fakeRun
	seq  int

	claimCalls    int
	takeoverCalls int
	finishCalls   []fakeFinishCall
	cleanupCalls  int
	retentions    []time.Duration
	leaseLost     int

	claimErr    error
	takeoverErr error
	finishErr   error
	cleanupErr  error
}

func newFakeStore(now func() time.Time) *fakeStore {
	return &fakeStore{now: now, rows: make(map[string]*fakeRun)}
}

func (f *fakeStore) ClaimSlot(_ context.Context, taskKey string, interval, lease time.Duration, workerID string) (*claimedRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimCalls++
	if err := f.claimErr; err != nil {
		f.claimErr = nil
		return nil, err
	}
	now := f.now()
	slot := now.Truncate(interval)
	for _, r := range f.rows {
		if r.TaskKey == taskKey && r.ScheduledFor.Equal(slot) {
			return nil, nil // 槽已被占或已终态：本轮不认领
		}
	}
	f.seq++
	row := &fakeRun{
		ID:           fakeRunID(f.seq),
		TaskKey:      taskKey,
		ScheduledFor: slot,
		Status:       StatusRunning,
		Attempt:      1,
		WorkerID:     workerID,
		LeaseUntil:   now.Add(lease),
		StartedAt:    now,
		Summary:      "{}",
	}
	f.rows[row.ID] = row
	return &claimedRun{
		Claim:        LeaseClaim{RunID: row.ID, Attempt: row.Attempt, WorkerID: row.WorkerID},
		TaskKey:      taskKey,
		ScheduledFor: slot,
	}, nil
}

func (f *fakeStore) TakeoverExpired(_ context.Context, taskKeys []string, workerID string, lease time.Duration, maxAttempts int, maxSlotAge time.Duration) (*takeoverOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.takeoverCalls++
	if err := f.takeoverErr; err != nil {
		f.takeoverErr = nil
		return nil, err
	}
	allowed := make(map[string]bool, len(taskKeys))
	for _, k := range taskKeys {
		allowed[k] = true
	}
	now := f.now()

	// 语句 A：选最早 lease_until 的过期 running 行（模拟 FOR UPDATE SKIP LOCKED 后拿到锁）。
	var cand *fakeRun
	for _, r := range f.rows {
		if !allowed[r.TaskKey] || r.Status != StatusRunning || !r.LeaseUntil.Before(now) {
			continue
		}
		if cand == nil || r.LeaseUntil.Before(cand.LeaseUntil) ||
			(r.LeaseUntil.Equal(cand.LeaseUntil) && r.ID < cand.ID) {
			cand = r
		}
	}
	if cand == nil {
		return nil, nil
	}

	// 语句 B：拿到行锁后再取一次当前时间重判（真实实现里是第二条 SELECT 的 clock_timestamp()）。
	now = f.now()
	if cand.Status != StatusRunning || !cand.LeaseUntil.Before(now) {
		return nil, nil
	}
	if cand.Attempt >= maxAttempts {
		f.markFailedLocked(cand, now, TakeoverErrorMaxAttempts)
		return &takeoverOutcome{Terminalized: true, TerminalError: TakeoverErrorMaxAttempts, RunID: cand.ID, TaskKey: cand.TaskKey}, nil
	}
	if now.Sub(cand.ScheduledFor) > maxSlotAge {
		f.markFailedLocked(cand, now, TakeoverErrorSlotTooOld)
		return &takeoverOutcome{Terminalized: true, TerminalError: TakeoverErrorSlotTooOld, RunID: cand.ID, TaskKey: cand.TaskKey}, nil
	}

	cand.Attempt++
	cand.WorkerID = workerID
	cand.LeaseUntil = now.Add(lease)
	cand.StartedAt = now
	cand.FinishedAt = nil
	cand.DurationMs = nil
	cand.Error = ""
	cand.Summary = "{}"
	return &takeoverOutcome{
		Claim: &claimedRun{
			Claim:        LeaseClaim{RunID: cand.ID, Attempt: cand.Attempt, WorkerID: cand.WorkerID},
			TaskKey:      cand.TaskKey,
			ScheduledFor: cand.ScheduledFor,
		},
		RunID:   cand.ID,
		TaskKey: cand.TaskKey,
	}, nil
}

func (f *fakeStore) markFailedLocked(r *fakeRun, now time.Time, reason string) {
	r.Status = StatusFailed
	fin := now
	r.FinishedAt = &fin
	ms := now.Sub(r.StartedAt).Milliseconds()
	r.DurationMs = &ms
	r.Error = reason
}

func (f *fakeStore) Finish(_ context.Context, claim LeaseClaim, status RunStatus, summaryJSON []byte, errMsg string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finishCalls = append(f.finishCalls, fakeFinishCall{Claim: claim, Status: status, Summary: string(summaryJSON), ErrMsg: errMsg})
	if err := f.finishErr; err != nil {
		f.finishErr = nil
		return err
	}
	if err := ValidateTransition(StatusRunning, status); err != nil {
		return err
	}
	now := f.now()
	r := f.rows[claim.RunID]
	if r == nil || r.Status != StatusRunning || r.WorkerID != claim.WorkerID ||
		r.Attempt != claim.Attempt || !r.LeaseUntil.After(now) {
		f.leaseLost++
		return ErrLeaseLost
	}
	r.Status = status
	fin := now
	r.FinishedAt = &fin
	ms := now.Sub(r.StartedAt).Milliseconds()
	r.DurationMs = &ms
	r.Error = errMsg
	r.Summary = string(summaryJSON)
	return nil
}

func (f *fakeStore) Cleanup(_ context.Context, retention time.Duration) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanupCalls++
	f.retentions = append(f.retentions, retention)
	if err := f.cleanupErr; err != nil {
		f.cleanupErr = nil
		return 0, err
	}
	now := f.now()
	cutoff := now.Add(-retention)
	var n int64
	for id, r := range f.rows {
		if r.Status.Terminal() && r.ScheduledFor.Before(cutoff) {
			delete(f.rows, id)
			n++
		}
	}
	return n, nil
}

func fakeRunID(seq int) string {
	return "fake-run-" + itoa(seq)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// row 返回某行的副本；不存在返回 ok=false。
func (f *fakeStore) row(id string) (fakeRun, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[id]
	if !ok {
		return fakeRun{}, false
	}
	return r.clone(), true
}

// rowsForTask 返回某 task_key 的所有行（按 scheduled_for 升序）。
func (f *fakeStore) rowsForTask(taskKey string) []fakeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRun
	for _, r := range f.rows {
		if r.TaskKey == taskKey {
			out = append(out, r.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ScheduledFor.Before(out[j].ScheduledFor) })
	return out
}

// mutate 在锁内修改指定行（测试直接构造"旧 attempt 留下了 error/summary/finished_at"
// 之类的脏状态，验证接管会重置它们）。
func (f *fakeStore) mutate(id string, fn func(*fakeRun)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rows[id]; ok {
		fn(r)
	}
}

// seed 直接放入一行（用于测试种子状态：attempt=3、超龄槽、旧终态等）。
func (f *fakeStore) seed(r fakeRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.ID == "" {
		f.seq++
		r.ID = fakeRunID(f.seq)
	}
	if r.Summary == "" {
		r.Summary = "{}"
	}
	cp := r.clone()
	f.rows[r.ID] = &cp
}

func (f *fakeStore) totalRows() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows)
}

func (f *fakeStore) finishLog() []fakeFinishCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeFinishCall(nil), f.finishCalls...)
}

func (f *fakeStore) leaseLostFinishes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leaseLost
}

// waitFor 轮询直到 cond 成立；超时 fatal。只用于单测，超时 2s 足够（fake 都是内存操作）。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// advanceLoop 等到调度循环已登记下一个 After waiter，再推进受控时间（触发一个 tick）。
func advanceLoop(t *testing.T, c *fakeClock, d time.Duration) {
	t.Helper()
	waitFor(t, "scheduler loop waiting for next tick", func() bool { return c.waiterCount() > 0 })
	c.Advance(d)
}

// 以下访问器/注入器在锁内读写 fakeStore 字段，供"循环在后台跑"的测试安全使用。
func (f *fakeStore) setClaimErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimErr = err
}

func (f *fakeStore) setTakeoverErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.takeoverErr = err
}

func (f *fakeStore) claimCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.claimCalls
}

func (f *fakeStore) takeoverCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.takeoverCalls
}

func (f *fakeStore) cleanupCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cleanupCalls
}

func (f *fakeStore) retentionSnapshot() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.retentions...)
}
