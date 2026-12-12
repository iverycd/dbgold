package datamigrate

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"dbgold/datamigrate/source"
)

type nativeMySQLStreamer interface {
	StreamNativeMySQLRows(context.Context, string, []source.ColumnInfo, string, int, func([]string, []string, [][]any) error) error
}

// copyNativeMySQLTable copies an ordinary table or the root of a partitioned
// table. The caller freezes the append baseline and verifies the committed
// total against independent post-copy counts, including every partition.
func (m *Migrator) copyNativeMySQLTable(task context.Context, table string) (committed int64, failedPage int, err error) {
	streamer, ok := m.reader.(nativeMySQLStreamer)
	if !ok || m.mysqlNative == nil || m.mysqlNative.tables[table] == nil {
		return 0, 0, fmt.Errorf("表 %s 缺少 MySQL 原值读取能力或写入计划", table)
	}
	plan := m.mysqlNative.tables[table]
	cols := source.NativeMySQLWriteColumns(plan.Columns)
	mapped := make([]string, len(cols))
	for i, col := range cols {
		mapped[i] = m.objName(col.Name)
	}
	strategy := m.cfg.MySQLReadStrategy
	if plan.PartitionTableResult != nil && plan.ReadStrategy != "" {
		strategy = plan.ReadStrategy
	}
	if strategy == "" || m.hasPartitionPlan(table) {
		strategy = "stream"
	}
	size := m.copyPageSize()
	if size <= 0 {
		size = 20000
	}

	// At most one additional batch can be held by the blocked read callback.
	// Cancellation is table-local unless the driver reports a task-level error.
	ctx, cancel := context.WithCancelCause(task)
	defer cancel(nil)
	slots := make(chan struct{}, max(1, m.cfg.IntraTableParallel))
	var workers sync.WaitGroup
	var first sync.Once
	var saved atomic.Int64
	fail := func(n int, action string, cause error) {
		first.Do(func() {
			failedPage = n
			cancel(dataDiagnosticError{
				message: fmt.Sprintf("表 %s 第 %d 批%s失败: %s", table, n, action, formatDataWriteError(cause)),
				cause:   cause,
			})
			m.stopMigrationTask(task, cause)
		})
	}
	page := 0
	err = streamer.StreamNativeMySQLRows(ctx, table, cols, strategy, size, func(names, types []string, rows [][]any) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if len(names) != len(cols) || len(types) != len(cols) {
			return fmt.Errorf("读取列数与 MySQL 预检计划不一致")
		}
		for i, c := range cols {
			if c.Name != names[i] {
				return fmt.Errorf("第 %d 列与 MySQL 预检计划不一致，预期 %s，读取 %s", i+1, c.Name, names[i])
			}
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		page++
		n := page
		workers.Go(func() {
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			if err := m.writer.CopyData(ctx, plan.Target, mapped, types, rows); err != nil {
				fail(n, "写入", err)
				return
			}
			MetricsFromContext(ctx).committed(rows)
			saved.Add(int64(len(rows)))
			m.log.Dataf("迁移 %s: 第 %d 批 (%d 行) ... OK", table, n, len(rows))
		})
		return nil
	})
	if err != nil && ctx.Err() == nil {
		fail(page+1, "读取", err)
	}
	workers.Wait()
	committed = saved.Load()
	if err := context.Cause(ctx); err != nil {
		err = fmt.Errorf("%w，已确认提交 %d 行", err, committed)
		m.log.Errorf("%v", err)
		return committed, failedPage, err
	}
	if page == 0 {
		m.log.Dataf("迁移 %s: 空表 ... OK", table)
	}
	return committed, 0, nil
}
