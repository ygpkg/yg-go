// Package scheduler 提供一个应用内持有的轻量 DB 周期执行器。
//
// 它只做这些事：按固定周期槽 (task_key, scheduled_for) 唯一认领、租约与过期接管、
// 用 LeaseClaim 做执行权 fencing、写运行记录 core_scheduled_run、按保留期清理终态行。
// 不接收 cron 表达式，不做 DAG/手工重放/管理页面，不依赖 Redis 或 leader 选举，
// 不使用 AutoMigrate；表结构见 scheduler/ddl/postgres.sql。
//
// 调度语义是 at-least-once：handler 可能因为崩溃接管而被多个 attempt 执行。业务侧必须
// 在业务事务里用 VerifyLease 做 fencing，并用自身幂等键（例如确定性 request_id）兜底，
// 不能假设 handler 只执行一次。
//
// 最短用法：
//
//	s, err := scheduler.New(scheduler.Config{DB: dbtools.Core()})
//	if err != nil { ... }
//	err = s.Register("device.needle_color.refresh", 60*time.Second, 45*time.Second,
//	    func(ctx context.Context, claim scheduler.LeaseClaim) (scheduler.RunSummary, error) {
//	        // 业务事务里先 VerifyLease，再写业务数据
//	        return scheduler.RunSummary{"scanned": 0, "skipped": "disabled"}, nil
//	    })
//	if err != nil { ... }
//	if err := s.Start(ctx); err != nil { ... }
//	defer s.Stop(context.Background())
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// 默认配置（与设计冻结值一致：15s tick / 120s 租约 / attempt 上限 3 / 5m 槽上限 /
// 30 天保留 / 1h 清理一次 / 终态写入 10s 超时）。
const (
	DefaultTickInterval    = 15 * time.Second
	DefaultLeaseDuration   = 120 * time.Second
	DefaultMaxAttempts     = 3
	DefaultMaxSlotAge      = 5 * time.Minute
	DefaultRetention       = 30 * 24 * time.Hour
	DefaultCleanupInterval = time.Hour
	DefaultFinishTimeout   = 10 * time.Second
)

const (
	// maxTakeoversPerTick 限制单 tick 的接管循环次数，避免大量积压时长期霸占循环。
	maxTakeoversPerTick = 100
	// maxErrorBytes 是写入 error 列与日志前的安全截断长度（字节，按 UTF-8 边界）。
	maxErrorBytes = 1024
)

// 包级哨兵错误。
var (
	// ErrLeaseLost 表示执行权已丢失：run 行不存在、已终态、worker_id/attempt 不匹配，
	// 或 lease_until 已不在 clock_timestamp() 之后。调用方应回滚业务事务。
	ErrLeaseLost = errors.New("scheduler: lease lost")
	// ErrNilDB 表示 New 没有拿到 *gorm.DB。
	ErrNilDB = errors.New("scheduler: nil *gorm.DB")
	// ErrInvalidTask 表示 Register 参数非法。
	ErrInvalidTask = errors.New("scheduler: invalid task registration")
	// ErrDuplicateTask 表示同一 task_key 重复注册。
	ErrDuplicateTask = errors.New("scheduler: task already registered")
	// ErrNoTasks 表示启动时还没有注册任何任务。
	ErrNoTasks = errors.New("scheduler: no tasks registered")
	// ErrAlreadyStarted 表示同一 Scheduler 实例被重复 Start（单次生命周期，Stop 后不可重启）。
	ErrAlreadyStarted = errors.New("scheduler: already started")
)

// Handler 是任务处理函数。
//
// ctx 带任务级 timeout（Register 的 timeout，默认用法 45s）；handler 必须尊重 ctx，
// 超时/停机取消后尽快返回。返回值：
//   - summary：本次 attempt 的业务统计，序列化后写 summary_json（nil 写 {}）；
//   - err：nil 表示成功；非 nil 写 status=failed + error=err.Error()。失败时 summary
//     仍会写入（便于保留已统计的扫描/跳过数量）。
//
// handler 在业务事务里必须用传入的 claim 调 VerifyLease(ctx, tx, claim)，通过后才允许
// 业务写入；失租（ErrLeaseLost）时返回该错误并回滚事务即可，调度器不会用旧 attempt
// 覆盖新 owner 的终态。
//
// panic 会被调度器 recover 并写 status=failed（error 为 "panic: ..."），不会打崩进程；
// 若 handler 忽略 ctx 超时，调度器仍会写 failed（error 为 "handler_timeout: ..."），
// 但 Go 无法强杀 goroutine，迟到返回的结果会被 fencing 拒绝。
type Handler func(ctx context.Context, claim LeaseClaim) (RunSummary, error)

// LeaseClaim 是 handler 的执行凭证，也是 VerifyLease 的 fencing 条件。
//
// 只有 (RunID, Attempt, WorkerID) 三元组；RunID 同时是调度派发 params 里的
// schedule_run_id。
type LeaseClaim struct {
	// RunID 是 core_scheduled_run.id（uuid 字符串）。
	RunID string
	// Attempt 是本次认领的 attempt（新建为 1，租约过期接管时 +1）。
	Attempt int
	// WorkerID 是本调度器实例的标识（Config.WorkerID，缺省自动生成）。
	WorkerID string
}

// RunSummary 是 handler 返回的单轮业务统计，原样序列化为 summary_json。
//
// 键名由业务方决定（本期设计约定 scanned / due / enqueued / reused / error /
// skipped 等；skipped 可为字符串 "disabled" 或按原因计数的对象）。调度器不解释内容，
// 只负责写 JSON；nil / 空 map 写 {}。
type RunSummary map[string]any

// Config 是 Scheduler 的构造配置；零值字段使用默认值。
//
// DB 必填（*gorm.DB，可传 dbtools.Core()）。其余均可选。
type Config struct {
	// DB 是业务库句柄；所有 SQL 以原生 PostgreSQL 语法通过它执行。
	DB *gorm.DB
	// WorkerID 是本实例写入 worker_id 的标识；空则自动生成 host:pid:随机。
	WorkerID string
	// Clock 默认为系统时钟；只影响循环节拍与清理间隔，槽位/租约一律用 DB clock_timestamp()。
	Clock Clock
	// Logger 默认为 yg-go logs 默认 logger。
	Logger Logger
	// TickInterval 是循环 tick 间隔，默认 15s。
	TickInterval time.Duration
	// LeaseDuration 是每次认领/接管的租约时长，默认 120s。
	LeaseDuration time.Duration
	// MaxAttempts 是同一周期槽的最大认领次数，默认 3（达到后过期即标 failed）。
	MaxAttempts int
	// MaxSlotAge 是周期槽可被接管执行的最长年龄，默认 5m（超过即标 failed，不补跑）。
	MaxSlotAge time.Duration
	// Retention 是终态运行记录的保留期，默认 30 天；更早的终态行会被清理。
	Retention time.Duration
	// CleanupInterval 是清理的最小间隔，默认 1h。
	CleanupInterval time.Duration
	// FinishTimeout 是 handler 结束后写终态（succeeded/failed）所用的独立短超时上下文，默认 10s；
	// 它不随 handler ctx 取消，保证超时/停机时也能把 failed 记下来。
	FinishTimeout time.Duration
}

// task 是一条已注册任务（注册后不可变）。
type task struct {
	key      string
	interval time.Duration
	timeout  time.Duration
	handler  Handler
}

// Scheduler 是应用持有的调度器实例。一个实例只 Start 一次；Stop 幂等。
// 每实例拥有独立的 worker_id；多实例共享同一张 core_scheduled_run 表即可协同。
type Scheduler struct {
	cfg      Config
	store    runStore
	clock    Clock
	logger   Logger
	workerID string

	mu      sync.Mutex
	tasks   map[string]*task
	order   []*task
	started bool
	cancel  context.CancelFunc
	done    chan struct{}

	// wg 追踪在途 handler goroutine 直到 execute 返回（含终态写入）；由 loop 在
	// 退出时等待，Stop 通过 done 得知全部收尾完成。Add 只发生在 loop goroutine。
	wg sync.WaitGroup

	cleanupMu   sync.Mutex
	lastCleanup time.Time
}

// New 创建调度器。DB 必须非 nil；其它配置零值走默认。
func New(cfg Config) (*Scheduler, error) {
	if cfg.DB == nil {
		return nil, ErrNilDB
	}
	return newScheduler(cfg, &pgStore{db: cfg.DB})
}

// newScheduler 是 New 与单测共用的构造入口：允许注入 runStore（fake）。
func newScheduler(cfg Config, st runStore) (*Scheduler, error) {
	norm, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, errors.New("scheduler: nil store")
	}
	s := &Scheduler{
		cfg:      norm,
		store:    st,
		clock:    norm.Clock,
		logger:   norm.Logger,
		workerID: norm.WorkerID,
		tasks:    make(map[string]*task),
	}
	return s, nil
}

// normalizeConfig 校验负值并填默认值。
func normalizeConfig(c Config) (Config, error) {
	if c.TickInterval < 0 {
		return c, fmt.Errorf("scheduler: TickInterval must not be negative, got %s", c.TickInterval)
	}
	if c.LeaseDuration < 0 {
		return c, fmt.Errorf("scheduler: LeaseDuration must not be negative, got %s", c.LeaseDuration)
	}
	if c.MaxAttempts < 0 {
		return c, fmt.Errorf("scheduler: MaxAttempts must not be negative, got %d", c.MaxAttempts)
	}
	if c.MaxSlotAge < 0 {
		return c, fmt.Errorf("scheduler: MaxSlotAge must not be negative, got %s", c.MaxSlotAge)
	}
	if c.Retention < 0 {
		return c, fmt.Errorf("scheduler: Retention must not be negative, got %s", c.Retention)
	}
	if c.CleanupInterval < 0 {
		return c, fmt.Errorf("scheduler: CleanupInterval must not be negative, got %s", c.CleanupInterval)
	}
	if c.FinishTimeout < 0 {
		return c, fmt.Errorf("scheduler: FinishTimeout must not be negative, got %s", c.FinishTimeout)
	}

	if c.TickInterval == 0 {
		c.TickInterval = DefaultTickInterval
	}
	if c.LeaseDuration == 0 {
		c.LeaseDuration = DefaultLeaseDuration
	}
	if c.MaxAttempts == 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	if c.MaxSlotAge == 0 {
		c.MaxSlotAge = DefaultMaxSlotAge
	}
	if c.Retention == 0 {
		c.Retention = DefaultRetention
	}
	if c.CleanupInterval == 0 {
		c.CleanupInterval = DefaultCleanupInterval
	}
	if c.FinishTimeout == 0 {
		c.FinishTimeout = DefaultFinishTimeout
	}
	if c.Clock == nil {
		c.Clock = systemClock{}
	}
	if c.Logger == nil {
		c.Logger = DefaultLogger()
	}
	c.WorkerID = strings.TrimSpace(c.WorkerID)
	if c.WorkerID == "" {
		c.WorkerID = defaultWorkerID()
	}
	return c, nil
}

// defaultWorkerID 生成 host:pid:随机短 id，保证同一主机多实例/多测试进程不撞。
func defaultWorkerID() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "unknown-host"
	}
	return fmt.Sprintf("%s:%d:%s", host, os.Getpid(), uuid.NewString()[:8])
}

// Register 注册一个固定周期任务。
//
// task_key 非空且不能与已注册的重复；interval 必须是 >=1s 的整秒数（槽位按 epoch 取整
// 到 interval）；timeout 必须 > 0；handler 非 nil。建议在 Start 前注册；Start 后注册的
// 任务从下一个 tick 起生效。
//
// 默认用法：Register("device.needle_color.refresh", 60*time.Second, 45*time.Second, h)。
func (s *Scheduler) Register(taskKey string, interval, timeout time.Duration, handler Handler) error {
	if strings.TrimSpace(taskKey) == "" {
		return fmt.Errorf("%w: task_key is empty", ErrInvalidTask)
	}
	if interval < time.Second || interval%time.Second != 0 {
		return fmt.Errorf("%w: interval must be a positive whole number of seconds, got %s", ErrInvalidTask, interval)
	}
	if timeout <= 0 {
		return fmt.Errorf("%w: timeout must be positive, got %s", ErrInvalidTask, timeout)
	}
	if handler == nil {
		return fmt.Errorf("%w: handler is nil", ErrInvalidTask)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tasks[taskKey]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateTask, taskKey)
	}
	t := &task{key: taskKey, interval: interval, timeout: timeout, handler: handler}
	s.tasks[taskKey] = t
	s.order = append(s.order, t)
	return nil
}

// Start 启动调度循环（非阻塞）。ctx 取消或调用 Stop 时循环退出；在途 handler 的 ctx
// 派生自它并会被取消。一个实例只允许 Start 一次；至少注册一个任务，否则返回 ErrNoTasks。
//
// 启动后立即执行一次 tick（不需要等第一个 TickInterval），随后每 TickInterval tick 一次。
func (s *Scheduler) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return ErrAlreadyStarted
	}
	if len(s.order) == 0 {
		return ErrNoTasks
	}
	s.started = true
	loopCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.done = make(chan struct{})
	go s.loop(loopCtx)
	s.logger.Infow(ctx, "scheduler: started",
		"scheduler.tick", s.cfg.TickInterval,
		"scheduler.lease", s.cfg.LeaseDuration,
		"scheduler.tasks", len(s.order),
	)
	return nil
}

// Stop 优雅停止调度循环并等待在途 handler 收尾。
//
// 幂等；未 Start 或已停止时返回 nil。取消 loop ctx → 在途 handler 的 ctx 被取消 →
// handler 返回后调度器仍用一个不随取消的短超时上下文写终态（failed / context canceled）
// → 全部 execute goroutine 退出后返回。若 ctx 先到期则返回 ctx.Err()（后台 goroutine
// 仍会自行收尾）。
//
// 一个实例 Stop 后不可再次 Start；需要重启请重新 New 并 Register。
func (s *Scheduler) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	cancel := s.cancel
	done := s.done
	s.mu.Unlock()

	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// loop 是调度循环：启动立即 tick，然后按 TickInterval 等待；除 ctx 取消外不退出。
// 退出时先等在途 handler 的 execute 全部收尾（wg.Wait），再关闭 done。
func (s *Scheduler) loop(ctx context.Context) {
	defer close(s.done)
	defer s.wg.Wait()

	s.runTick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.clock.After(s.cfg.TickInterval):
			if ctx.Err() != nil {
				return
			}
			s.runTick(ctx)
		}
	}
}

// runTick 是一轮完整 tick：先做过期租约接管（每 tick 都跑，不只当前分钟），再尝试
// 认领各任务的当前周期槽，最后按清理间隔清理过期终态行。所有错误只记日志，不退出循环。
func (s *Scheduler) runTick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	s.runTakeovers(ctx)
	s.runClaims(ctx)
	s.maybeCleanup(ctx)
}

// runTakeovers 循环处理过期 running 行（LIMIT 1 语句，最多 maxTakeoversPerTick 轮）。
//
// 每轮可能：接管一条 → 启动该任务 handler → 继续；直接终态化一条 → 继续；无过期行 →
// 结束。拿不到行（nil）即结束。错误只记日志并结束本轮接管（不影响随后的当前槽认领）。
func (s *Scheduler) runTakeovers(ctx context.Context) {
	for i := 0; i < maxTakeoversPerTick; i++ {
		if ctx.Err() != nil {
			return
		}
		keys := s.taskKeys()
		if len(keys) == 0 {
			return
		}
		out, err := s.store.TakeoverExpired(ctx, keys, s.workerID,
			s.cfg.LeaseDuration, s.cfg.MaxAttempts, s.cfg.MaxSlotAge)
		if err != nil {
			s.logger.Errorw(ctx, "scheduler: takeover expired run failed",
				"scheduler.error", err, "scheduler.task_keys", keys)
			return
		}
		if out == nil {
			return
		}
		if out.Claim != nil {
			t := s.task(out.Claim.TaskKey)
			if t == nil {
				s.logger.Warnw(ctx, "scheduler: took over run for unregistered task",
					"scheduler.task", out.Claim.TaskKey, "scheduler.run_id", out.Claim.Claim.RunID)
				return
			}
			s.launch(ctx, t, out.Claim.Claim)
			continue
		}
		if out.Terminalized {
			s.logger.Warnw(ctx, "scheduler: expired run marked failed without executing handler",
				"scheduler.task", out.TaskKey, "scheduler.run_id", out.RunID,
				"scheduler.error", out.TerminalError,
			)
			continue
		}
		return
	}
}

// runClaims 为每个已注册任务尝试认领"当前"周期槽；认领成功（本轮只有它插入成功）就
// 启动 handler。冲突/已终态/漏掉的旧槽一律不执行、也不补建。
func (s *Scheduler) runClaims(ctx context.Context) {
	for _, t := range s.snapshotTasks() {
		if ctx.Err() != nil {
			return
		}
		claimed, err := s.store.ClaimSlot(ctx, t.key, t.interval, s.cfg.LeaseDuration, s.workerID)
		if err != nil {
			s.logger.Errorw(ctx, "scheduler: claim current slot failed",
				"scheduler.task", t.key, "scheduler.error", err)
			continue
		}
		if claimed == nil {
			continue
		}
		s.launch(ctx, t, claimed.Claim)
	}
}

// maybeCleanup 按 CleanupInterval 节流执行保留期清理（只删终态、30 天前）。
// 用注入的 Clock.Now() 判断间隔；真正的截止时间仍由 SQL 的 clock_timestamp() 计算。
func (s *Scheduler) maybeCleanup(ctx context.Context) {
	now := s.clock.Now()
	s.cleanupMu.Lock()
	if !s.lastCleanup.IsZero() && now.Sub(s.lastCleanup) < s.cfg.CleanupInterval {
		s.cleanupMu.Unlock()
		return
	}
	s.lastCleanup = now
	s.cleanupMu.Unlock()

	if ctx.Err() != nil {
		return
	}
	n, err := s.store.Cleanup(ctx, s.cfg.Retention)
	if err != nil {
		s.logger.Warnw(ctx, "scheduler: cleanup terminal runs failed", "scheduler.error", err)
		return
	}
	if n > 0 {
		s.logger.Infow(ctx, "scheduler: cleaned terminal runs",
			"scheduler.deleted", n, "scheduler.retention", s.cfg.Retention)
	}
}

// launch 为一次认领启动 execute goroutine（不阻塞 tick 循环，允许不同周期重叠执行）。
// wg.Add 只在 loop 所在 goroutine（或单测直接调 runTick 的 goroutine）里发生。
func (s *Scheduler) launch(ctx context.Context, t *task, claim LeaseClaim) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.execute(ctx, t, claim)
	}()
}

// execute 执行一次 handler，并把成功/失败/panic/超时/摘要写回终态。
func (s *Scheduler) execute(ctx context.Context, t *task, claim LeaseClaim) {
	log := s.logger.With(
		"scheduler.task", t.key,
		"scheduler.run_id", claim.RunID,
		"scheduler.attempt", claim.Attempt,
	)

	hctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()

	type handlerOutcome struct {
		summary    RunSummary
		err        error
		panicValue any
		stack      []byte
	}
	ch := make(chan handlerOutcome, 1)
	go func() {
		var out handlerOutcome
		defer func() {
			if r := recover(); r != nil {
				out = handlerOutcome{panicValue: r, stack: debug.Stack()}
			}
			// buffered(1)：即使调度器已因超时/取消不再接收，也不会泄漏此 goroutine。
			ch <- out
		}()
		out.summary, out.err = t.handler(hctx, claim)
	}()

	var out handlerOutcome
	ctxDone := false
	select {
	case out = <-ch:
	case <-hctx.Done():
		select {
		case out = <-ch: // 结果与取消同时到达时优先采用 handler 的结果
		default:
			ctxDone = true
			out.err = hctx.Err()
		}
	}

	status := StatusSucceeded
	errText := ""
	switch {
	case out.panicValue != nil:
		status = StatusFailed
		errText = fmt.Sprintf("panic: %v", out.panicValue)
		log.Errorw(ctx, "scheduler: handler panicked",
			"scheduler.error", errText, "scheduler.stack", string(out.stack))
	case ctxDone:
		status = StatusFailed
		if errors.Is(hctx.Err(), context.DeadlineExceeded) {
			errText = fmt.Sprintf("handler_timeout: %v", hctx.Err())
			log.Warnw(ctx, "scheduler: handler timed out", "scheduler.timeout", t.timeout)
		} else {
			errText = hctx.Err().Error()
			log.Warnw(ctx, "scheduler: handler canceled", "scheduler.error", errText)
		}
	case out.err != nil:
		status = StatusFailed
		errText = out.err.Error()
	}
	if status == StatusFailed && errText == "" {
		errText = "handler_failed"
	}

	summaryJSON, mErr := encodeSummary(out.summary)
	if mErr != nil {
		if status == StatusSucceeded {
			status = StatusFailed
			errText = "summary_error: " + mErr.Error()
		} else {
			errText += "; summary_error: " + mErr.Error()
		}
		summaryJSON = []byte("{}")
	}
	errText = truncateError(errText)

	// 终态写入使用一个不随 handler ctx 取消的短超时上下文：handler 被超时/停机取消后
	// 仍要把 failed 记下来（否则要等 120s 租约过期后由别的实例接管）。
	fctx, fcancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.FinishTimeout)
	err := s.store.Finish(fctx, claim, status, summaryJSON, errText)
	fcancel()

	switch {
	case errors.Is(err, ErrLeaseLost):
		log.Warnw(ctx, "scheduler: lease lost before terminal write; result discarded",
			"scheduler.status", string(status))
	case err != nil:
		log.Errorw(ctx, "scheduler: write terminal state failed",
			"scheduler.status", string(status), "scheduler.error", err)
	default:
		log.Infow(ctx, "scheduler: run finished", "scheduler.status", string(status))
	}
}

// taskKeys 返回已注册 task_key 的快照（顺序与注册顺序一致）。
func (s *Scheduler) taskKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.order))
	for _, t := range s.order {
		keys = append(keys, t.key)
	}
	return keys
}

// snapshotTasks 返回已注册任务的快照（task 本身注册后不可变）。
func (s *Scheduler) snapshotTasks() []*task {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*task(nil), s.order...)
}

// task 按 task_key 查已注册任务；未注册返回 nil。
func (s *Scheduler) task(key string) *task {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tasks[key]
}

// encodeSummary 把 handler 摘要序列化为 summary_json 文本；nil/空 map → "{}"。
func encodeSummary(summary RunSummary) ([]byte, error) {
	if len(summary) == 0 {
		return []byte("{}"), nil
	}
	return json.Marshal(summary)
}

// truncateError 把 error 文本截断到 maxErrorBytes 字节以内（保留 UTF-8 边界，末尾加 …）。
func truncateError(s string) string {
	if len(s) <= maxErrorBytes {
		return s
	}
	cut := maxErrorBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
