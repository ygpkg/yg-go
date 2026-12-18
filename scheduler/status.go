package scheduler

import (
	"errors"
	"fmt"
)

// RunStatus 是 core_scheduled_run.status 的业务状态。
//
// 状态白名单与迁移只由本包状态机负责；DDL 不写业务枚举约束。
// 状态机（running 为初始态，succeeded / failed 为终态）：
//
//	running ──▶ succeeded
//	   └─────▶ failed
//
// 终态不可再迁移（终态行不再被认领，也不会被迟到的旧执行者覆盖）。
// 过期接管只是同一 running 行的 attempt 递增，不构成状态迁移。
type RunStatus string

const (
	// StatusRunning 表示该周期槽已被某个实例认领，handler 正在（或曾经）执行。
	StatusRunning RunStatus = "running"
	// StatusSucceeded 表示 handler 正常返回且终态写入成功。
	StatusSucceeded RunStatus = "succeeded"
	// StatusFailed 表示 handler 返回错误 / panic / 超时，或过期接管时 attempt 用尽 / 槽过旧。
	StatusFailed RunStatus = "failed"
)

// 状态机哨兵错误。
var (
	// ErrInvalidStatus 是不在 running / succeeded / failed 白名单内的状态。
	ErrInvalidStatus = errors.New("scheduler: invalid run status")
	// ErrInvalidTransition 是白名单内但不允许的状态迁移（如终态再迁移、running→running）。
	ErrInvalidTransition = errors.New("scheduler: invalid run status transition")
)

// allRunStatuses 是状态白名单的唯一来源；测试穷举它与迁移矩阵。
var allRunStatuses = []RunStatus{StatusRunning, StatusSucceeded, StatusFailed}

// AllStatuses 返回合法状态白名单的副本（按 running / succeeded / failed 顺序）。
func AllStatuses() []RunStatus {
	return append([]RunStatus(nil), allRunStatuses...)
}

// Valid 报告 s 是否在状态白名单内。
func (s RunStatus) Valid() bool {
	switch s {
	case StatusRunning, StatusSucceeded, StatusFailed:
		return true
	default:
		return false
	}
}

// Terminal 报告 s 是否为终态（succeeded / failed）。
func (s RunStatus) Terminal() bool {
	return s == StatusSucceeded || s == StatusFailed
}

// CanTransitTo 报告从 s 到 next 是否为允许的状态迁移。
//
// 只允许 running → succeeded / running → failed；终态不可再迁移，
// running → running 也不是迁移（接管不改状态）。未知状态一律不允许。
func (s RunStatus) CanTransitTo(next RunStatus) bool {
	return s == StatusRunning && (next == StatusSucceeded || next == StatusFailed)
}

// ValidateTransition 校验 from → to 的迁移是否合法。
//
// 未知状态返回 ErrInvalidStatus；白名单内但不允许的迁移返回 ErrInvalidTransition。
func ValidateTransition(from, to RunStatus) error {
	if !from.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidStatus, from)
	}
	if !to.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidStatus, to)
	}
	if !from.CanTransitTo(to) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, from, to)
	}
	return nil
}
