package scheduler

import (
	"context"

	"go.uber.org/zap"

	"github.com/ygpkg/yg-go/logs"
)

// Logger 是本包所需的最小日志面（与 asynctask.Logger 同一形状：方法带 ctx）。
//
// 默认实现委托 yg-go logs；调用方需要接自己的日志/测试捕获时实现本接口即可。
type Logger interface {
	Debugw(ctx context.Context, msg string, kvs ...any)
	Infow(ctx context.Context, msg string, kvs ...any)
	Warnw(ctx context.Context, msg string, kvs ...any)
	Errorw(ctx context.Context, msg string, kvs ...any)
	// With 返回携带固定 kv 字段的子 Logger。
	With(kvs ...any) Logger
}

// loggerAdapter 把 *zap.SugaredLogger 适配成 Logger（ctx 目前被忽略）。
type loggerAdapter struct {
	s *zap.SugaredLogger
}

func (l loggerAdapter) Debugw(_ context.Context, msg string, kvs ...any) { l.s.Debugw(msg, kvs...) }
func (l loggerAdapter) Infow(_ context.Context, msg string, kvs ...any)  { l.s.Infow(msg, kvs...) }
func (l loggerAdapter) Warnw(_ context.Context, msg string, kvs ...any)  { l.s.Warnw(msg, kvs...) }
func (l loggerAdapter) Errorw(_ context.Context, msg string, kvs ...any) { l.s.Errorw(msg, kvs...) }
func (l loggerAdapter) With(kvs ...any) Logger                           { return loggerAdapter{s: l.s.With(kvs...)} }

// DefaultLogger 返回基于 yg-go logs 默认 logger 的实现。
func DefaultLogger() Logger {
	return loggerAdapter{s: logs.With()}
}
