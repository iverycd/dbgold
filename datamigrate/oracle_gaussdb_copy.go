package datamigrate

import (
	"context"
	"fmt"
	"sync"
	"time"

	"dbgold/datamigrate/target"
)

// This is a soft limit on scanned values, not on the size of a transaction.
// A single LOB can exceed the budget; it must stay intact.
const oracleScanBatchBytes = 8 << 20

type oracleRowStream interface {
	StreamOracleRows(context.Context, string, []string, int, int, func([]string, []string, [][]any) error) error
}

type oraclePageWriter interface {
	CopyOraclePage(context.Context, string, []string, []string, func() ([][]any, error)) (target.OracleCopyTiming, error)
}

// Table workers own baseline and countTime. Page workers update cumulative
// times and acknowledged totals under mu; validation only reads after Wait.
type oracleGaussCopy struct {
	baseline                      int64
	baselineErr                   error
	countTime, readTime, waitTime time.Duration
	mu                            sync.Mutex
	timing                        target.OracleCopyTiming
	committed, bytes              int64
	failedPage                    int
}

func (m *Migrator) isOracleGaussCopy() bool {
	return m.cfg.MigrationPurpose != "cdc" && m.cfg.Content != "schema_only" &&
		!m.cfg.objectMode() && len(m.cfg.ViewNames) == 0 && m.assessment == nil &&
		m.reader.DBType() == "oracle" && m.writer.DBType() == "gaussdb"
}

func (m *Migrator) prepareOracleGaussCopies(tables []string, blocked map[string]bool) {
	if !m.isOracleGaussCopy() {
		return
	}
	m.oracleGaussCopies = make(map[string]*oracleGaussCopy, len(tables))
	for _, name := range tables {
		if !blocked[name] && !m.hasPartitionPlan(name) && !m.migrationTableBlocked(name) {
			m.oracleGaussCopies[name] = &oracleGaussCopy{}
		}
	}
}

type oracleCopyKey struct{}

func oracleCopyFromContext(ctx context.Context) *oracleGaussCopy {
	state, _ := ctx.Value(oracleCopyKey{}).(*oracleGaussCopy)
	return state
}

func (m *Migrator) copyOracleGaussTable(ctx context.Context, table string) error {
	state := m.oracleGaussCopies[table]
	if state == nil {
		state = &oracleGaussCopy{}
	}
	if m.copyPageSize() <= 0 {
		return fmt.Errorf("表 %s 每页行数必须为正数", table)
	}
	start := time.Now()
	strategy := m.cfg.OracleReadStrategy
	if strategy == "" {
		strategy = "offset"
	}
	defer func() {
		// Overlapping worker times are diagnostic, not elapsed time.
		t := state.timing
		m.log.Dataf("Oracle → GaussDB [%s] %s 已提交 %d 行，估算 %.2f MiB，总耗时 %s，累计耗时(ms) 计数=%d 读取=%d 等待写入=%d 准备=%d 转换=%d 发送=%d 同步=%d 提交=%d",
			table, strategy, state.committed, float64(state.bytes)/(1<<20), time.Since(start).Round(time.Millisecond),
			state.countTime.Milliseconds(), state.readTime.Milliseconds(), state.waitTime.Milliseconds(), t.Begin.Milliseconds(), t.Convert.Milliseconds(), t.Send.Milliseconds(), t.Sync.Milliseconds(), t.Commit.Milliseconds())
	}()
	if m.cfg.Content == "data_only" {
		if state.baselineErr != nil {
			return dataCheckError{verificationError, fmt.Errorf("目标表 %s 追加前基线不可用: %w", table, state.baselineErr)}
		}
		count, err := m.writer.CountRows(ctx, m.objName(table))
		if err != nil {
			m.stopMigrationTask(ctx, err)
			return dataCheckError{rowCountError, countReadError(nil, err)}
		}
		if m.dataValidationEnabled() && count != state.baseline {
			return dataCheckError{verificationError, fmt.Errorf("目标表 %s 追加前行数已变化，冻结=%d 当前=%d", table, state.baseline, count)}
		}
		state.baseline = count
	}
	switch strategy {
	case "offset":
		return m.migratePagedTable(context.WithValue(ctx, oracleCopyKey{}, state), table)
	case "stream":
		return m.streamOracleGauss(ctx, table, state)
	default:
		return fmt.Errorf("未知 Oracle 读取方式 %q", strategy)
	}
}

// Instrument the ordinary paged path without timing other database pairs.
func (m *Migrator) readCopyPage(ctx context.Context, table string, keys []string, offset, size int64) ([]string, []string, [][]any, error) {
	state := oracleCopyFromContext(ctx)
	if state == nil {
		return m.reader.ReadPage(ctx, table, keys, offset, size)
	}
	start := time.Now()
	cols, types, rows, err := m.reader.ReadPage(ctx, table, keys, offset, size)
	state.mu.Lock()
	state.readTime += time.Since(start)
	state.mu.Unlock()
	return cols, types, rows, err
}

func (m *Migrator) writeCopyPage(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	state := oracleCopyFromContext(ctx)
	if state == nil {
		return m.copyTableBatch(ctx, table, cols, types, rows)
	}
	var timing target.OracleCopyTiming
	var err error
	if writer, ok := m.writer.(oraclePageWriter); ok {
		pending := rows
		timing, err = writer.CopyOraclePage(ctx, table, cols, types, func() ([][]any, error) {
			chunk := pending
			pending = nil
			return chunk, nil
		})
	} else {
		err = m.writeTableBatch(ctx, table, cols, types, rows)
	}
	var size int64
	if err == nil {
		for _, row := range rows {
			size += EstimateRowBytes(row)
		}
	}
	state.record(ctx, len(rows), size, timing, err)
	return err
}

func (s *oracleGaussCopy) record(ctx context.Context, rows int, size int64, t target.OracleCopyTiming, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timing.Begin += t.Begin
	s.timing.Convert += t.Convert
	s.timing.Send += t.Send
	s.timing.Sync += t.Sync
	s.timing.Commit += t.Commit
	if err != nil {
		return
	}
	s.committed += int64(rows)
	s.bytes += size
	MetricsFromContext(ctx).add(int64(rows), size)
}

// Each page has a single consumer and one COPY transaction. A producer only
// closes a page on a full page or clean EOF. On error it cancels instead, so
// an incomplete page can never be mistaken for a short, successful tail.
func (m *Migrator) streamOracleGauss(parent context.Context, table string, state *oracleGaussCopy) error {
	reader, rok := m.reader.(oracleRowStream)
	writer, wok := m.writer.(oraclePageWriter)
	if !rok || !wok {
		return fmt.Errorf("表 %s 缺少 Oracle 单次扫描或 GaussDB 分页写入能力", table)
	}
	pks, err := m.reader.GetPrimaryKey(parent, table)
	if err != nil {
		m.stopMigrationTask(parent, err)
		return fmt.Errorf("读取表 %s 主键失败: %w", table, err)
	}
	pageSize := m.copyPageSize()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	// A small chunk may contain the end of one page and the beginning of
	// the next. Handoff is unbuffered, with at most one outstanding read.
	type chunk = [][]any
	var current chan chunk
	var columns []string
	var wg sync.WaitGroup
	slots := make(chan struct{}, max(1, m.cfg.IntraTableParallel))
	dst := m.objName(table)
	pageNum, filled := 0, 0
	// Preserve the page and cause together. Secondary cancellations in
	// sibling workers must not promote a table error to a task failure.
	var first sync.Once
	fail := func(n int, err error) {
		first.Do(func() {
			state.failedPage = n
			cancel(err)
			m.stopMigrationTask(parent, err)
		})
	}
	startPage := func(num int, parts <-chan chunk, types []string) {
		wg.Go(func() {
			defer func() { <-slots }()
			var size int64
			var rows int
			next := func() (chunk, error) {
				select {
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				case part, ok := <-parts:
					if ctx.Err() != nil {
						return nil, context.Cause(ctx)
					}
					if !ok {
						return nil, nil
					}
					for _, row := range part {
						size += EstimateRowBytes(row)
					}
					rows += len(part)
					return part, nil
				}
			}
			timing, err := writer.CopyOraclePage(ctx, dst, columns, types, next)
			if err != nil {
				message := fmt.Sprintf("表 %s 第 %d 页写入失败: %s", table, num, formatDataWriteError(err))
				fail(num, dataDiagnosticError{message: message, cause: err})
			} else {
				m.log.Dataf("迁移 %s: 第 %d 页 (%d 行) ... OK", table, num, rows)
			}
			state.record(ctx, rows, size, timing, err)
		})
	}
	consume := func(cols, types []string, rows chunk) error {
		wait := time.Now()
		defer func() { state.waitTime += time.Since(wait) }()
		if columns == nil {
			columns = make([]string, len(cols))
			for i, col := range cols {
				columns[i] = m.targetColumn(table, col)
			}
		}
		for len(rows) > 0 {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			if current == nil {
				select {
				case <-ctx.Done():
					return context.Cause(ctx)
				case slots <- struct{}{}:
				}
				pageNum++
				current = make(chan chunk)
				startPage(pageNum, current, types)
			}
			n := min(pageSize-filled, len(rows))
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case current <- rows[:n:n]:
			}
			rows = rows[n:]
			filled += n
			if filled == pageSize {
				close(current)
				current = nil
				filled = 0
			}
		}
		return nil
	}
	start := time.Now()
	readErr := reader.StreamOracleRows(ctx, table, pks, pageSize, oracleScanBatchBytes, consume)
	state.readTime = time.Since(start) - state.waitTime
	if readErr != nil {
		at := pageNum
		if current == nil {
			at++
		}
		fail(at, fmt.Errorf("表 %s 第 %d 页读取失败: %w", table, at, readErr))
	} else if current != nil {
		close(current)
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		m.log.Errorf("%s", err)
		return err
	}
	if pageNum == 0 {
		m.log.Dataf("迁移 %s: 空表 ... OK", table)
	}
	return nil
}
