package datamigrate

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"dbgold/datamigrate/source"
)

// One entry per selected table, published before the copy workers start.
// Only the worker that owns a table publishes its final commit count.
type sqlServerMySQLCopy struct {
	baseline, committed int64
	failedBatch         int
	validationErr       error
	columns             []source.ColumnInfo
}

type sqlServerMySQLStreamer interface {
	StreamSQLServerMySQLRows(context.Context, string, int, func([]string, []string, [][]any) error) error
}

func (m *Migrator) isSQLServerMySQL() bool {
	return m.reader != nil && m.writer != nil && m.reader.DBType() == "sqlserver" && m.writer.DBType() == "mysql"
}

func (m *Migrator) prepareSQLServerMySQLCopies(ctx context.Context, tables []string, report *MigrationReport) {
	m.sqlServerMySQLCopies = make(map[string]*sqlServerMySQLCopy, len(tables))
	for _, table := range tables {
		if ctx.Err() != nil {
			return
		}
		if m.migrationTableBlocked(table) {
			continue
		}
		state := &sqlServerMySQLCopy{}
		m.sqlServerMySQLCopies[table] = state
		info, err := m.sourceTableDDLInfo(ctx, table)
		if err != nil || info == nil || len(info.Columns) == 0 {
			if err == nil {
				err = fmt.Errorf("源表缺少列元数据")
			}
			m.stopMigrationTask(ctx, err)
			m.blockMigrationTable(table, "preflight", err)
			continue
		}
		state.columns = info.Columns
		if m.cfg.Content != "data_only" || m.hasPartitionPlan(table) {
			continue
		}
		dst := m.objName(table)
		state.baseline, err = m.writer.CountRows(ctx, dst)
		if err != nil || state.baseline < 0 {
			if err == nil {
				err = fmt.Errorf("无效的行数 %d", state.baseline)
			}
			err = fmt.Errorf("读取目标表 %s 追加前行数失败: %w", dst, err)
			m.stopMigrationTask(ctx, err)
			m.blockMigrationTable(table, "preflight", err)
			report.addDataIssue(table, dst, rowCountError, err.Error())
			m.log.Errorf("%v", err)
		}
	}
}

// A single source result set feeds bounded page transactions. It never
// repositions a cursor using an unstable sort, including on keyless tables.
func (m *Migrator) copySQLServerMySQLTable(task context.Context, table string) error {
	var stream func(context.Context, string, int, func([]string, []string, [][]any) error) error
	if m.hasPartitionPlan(table) {
		stream = partitionSourceReader(m.reader).(source.PartitionReader).StreamPartitionRows
	} else if reader, ok := m.reader.(sqlServerMySQLStreamer); ok {
		stream = reader.StreamSQLServerMySQLRows
	} else {
		return fmt.Errorf("表 %s 的 SQL Server 源不支持流式读取", table)
	}
	state := m.sqlServerMySQLCopies[table]
	if state == nil {
		return fmt.Errorf("表 %s 缺少本次迁移的写入计划", table)
	}
	dst := m.objName(table)
	if m.cfg.Content == "data_only" && !m.hasPartitionPlan(table) {
		if state.validationErr != nil {
			return dataCheckError{verificationError, fmt.Errorf("冻结追加前原值失败，未写入该表: %w", state.validationErr)}
		}
		current, err := m.writer.CountRows(task, dst)
		if err != nil {
			m.stopMigrationTask(task, err)
			return dataCheckError{rowCountError, fmt.Errorf("复核目标表 %s 追加前行数: %w", dst, err)}
		}
		if current != state.baseline {
			return dataCheckError{verificationError, fmt.Errorf("目标表 %s 追加前行数已变化，冻结=%d 当前=%d，未写入该表", dst, state.baseline, current)}
		}
	}
	ctx, cancel := context.WithCancelCause(task)
	defer cancel(nil)
	var workers sync.WaitGroup
	var first sync.Once
	var committed atomic.Int64
	slots := make(chan struct{}, max(1, m.cfg.IntraTableParallel))
	fail := func(batch int, operation string, err error) {
		first.Do(func() {
			state.failedBatch = batch
			cancel(dataDiagnosticError{cause: err, message: fmt.Sprintf("表 %s 第 %d 批%s失败: %s", table, batch, operation, formatDataWriteError(err))})
			m.stopMigrationTask(task, err)
		})
	}
	page := 0
	mapped := make([]string, len(state.columns))
	for i, c := range state.columns {
		mapped[i] = m.targetColumn(table, c.Name)
	}
	err := stream(ctx, table, m.copyPageSize(), func(cols, types []string, rows [][]any) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if len(cols) != len(state.columns) || len(types) != len(cols) {
			return fmt.Errorf("读取列数量与预检不一致")
		}
		for i, column := range state.columns {
			if cols[i] != column.Name {
				return fmt.Errorf("第 %d 列与预检不一致，预期 %s，读取 %s", i+1, column.Name, cols[i])
			}
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		page++
		batch := page
		workers.Go(func() {
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			if err := m.copyTableBatch(ctx, dst, mapped, types, rows); err != nil {
				fail(batch, "写入", err)
				return
			}
			committed.Add(int64(len(rows)))
			m.log.Dataf("迁移 %s: 第 %d 批 (%d 行) ... OK", table, batch, len(rows))
		})
		return nil
	})
	if err != nil && ctx.Err() == nil {
		fail(page+1, "读取", err)
	}
	workers.Wait()
	state.committed = committed.Load()
	if err := context.Cause(ctx); err != nil {
		err = fmt.Errorf("%w，已确认提交 %d 行", err, state.committed)
		m.log.Errorf("%v", err)
		return err
	}
	if page == 0 {
		m.log.Dataf("迁移 %s: 空表 ... OK", table)
	}
	return nil
}
