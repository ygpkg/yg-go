package scheduler

import "time"

// Clock 是调度循环的时间接缝，便于测试注入手动时钟。
//
// 重要边界：周期槽 scheduled_for、租约 lease_until、接管判定、终态复核与保留期
// 清理的"现在"一律在 SQL 里用数据库 clock_timestamp() 计算，绝不使用本 Clock。
// Clock 只用于循环节拍（After）与清理间隔判断（Now），因此多实例的本机时钟漂移
// （例如差 5s）不会影响槽位归属与租约比较。
type Clock interface {
	// Now 返回当前时间，仅用于日志与清理间隔判断。
	Now() time.Time
	// After 返回在 d 之后可读的 channel；调度循环用它等待下一个 tick。
	After(d time.Duration) <-chan time.Time
}

// systemClock 是生产默认 Clock（time.Now / time.After）。
type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
