package prompt

import (
	"context"

	dbtools "github.com/ygpkg/yg-go/dbtools/v2"
)

// RenderByKey 使用 dbtools.Core() 的默认连接做运行时读取与渲染（类似 settings 包默认连接风格）。
// 服务有独立 DB 时请用 NewStore(db).RenderByKey。
func RenderByKey(ctx context.Context, app, group, key string, values map[string]any) (string, error) {
	return NewStore(dbtools.Core()).RenderByKey(ctx, app, group, key, values)
}
