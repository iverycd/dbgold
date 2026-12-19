package target

import (
	"context"
	"fmt"
	"time"

	"dbgold/datamigrate/failure"
)

// OracleCopyTiming 记录一页在目标端的耗时。Begin 含等待连接、开启事务及准备 COPY。
// Send 含驱动编码和传输，Sync 含页末等待服务器处理 COPY。取下一批的时间由调用方统计。
type OracleCopyTiming struct {
	Begin, Convert, Send, Sync, Commit time.Duration
}

// CopyOraclePage 在同一个 COPY 事务中写入 Oracle 的一页数据。调用方已读到首批，
// next 每次返回一批数据，返回 (nil, nil) 后才同步并提交。读取失败会回滚整页。
func (w *GaussDBWriter) CopyOraclePage(ctx context.Context, table string, cols, types []string, next func() ([][]any, error)) (OracleCopyTiming, error) {
	var timing OracleCopyTiming
	width := len(cols)
	if next == nil || width == 0 {
		return timing, fmt.Errorf("表 %s 缺少 COPY 列或数据读取回调", table)
	}
	start := time.Now()
	tx, stmt, finish, err := w.beginCopy(ctx, table, cols)
	timing.Begin = time.Since(start)
	if err != nil {
		return timing, failure.TargetDriver(err)
	}
	defer finish()

	// 按小组计时，避免逐行读取时钟。转换缓冲区只属于当前页，组间释放对大字段的引用。
	const groupRows = 64
	var converted []any
	for {
		if err := ctx.Err(); err != nil {
			return timing, err
		}
		rows, err := next()
		if err != nil {
			return timing, err
		}
		if err := ctx.Err(); err != nil {
			return timing, err
		}
		if rows == nil {
			break
		}
		if len(rows) == 0 {
			return timing, fmt.Errorf("表 %s 的 COPY 数据批次为空", table)
		}
		for len(rows) > 0 {
			n := min(groupRows, len(rows))
			start = time.Now()
			if cap(converted) < n*width {
				converted = make([]any, n*width)
			}
			converted = converted[:n*width]
			for i, row := range rows[:n] {
				if len(row) != width {
					return timing, fmt.Errorf("表 %s 的 COPY 行包含 %d 列，预期 %d 列", table, len(row), width)
				}
				if err := w.convertRowInto(converted[i*width:(i+1)*width], row, types, cols); err != nil {
					timing.Convert += time.Since(start)
					return timing, fmt.Errorf("表 %s 数据转换失败: %w", table, err)
				}
			}
			sending := time.Now()
			timing.Convert += sending.Sub(start)
			for i := range n {
				if _, err := executeTargetWrite(ctx, stmt, converted[i*width:(i+1)*width]...); err != nil {
					timing.Send += time.Since(sending)
					return timing, err
				}
			}
			timing.Send += time.Since(sending)
			clear(converted)
			rows = rows[n:]
		}
	}

	// 驱动可能到这里才返回前面某行的数据库错误，不能用 Close 代替同步。
	start = time.Now()
	_, err = executeTargetWrite(ctx, stmt)
	timing.Sync = time.Since(start)
	if err != nil {
		return timing, err
	}
	if err := ctx.Err(); err != nil {
		return timing, err
	}
	start = time.Now()
	err = commitTargetWrite(tx)
	timing.Commit = time.Since(start)
	return timing, err
}
