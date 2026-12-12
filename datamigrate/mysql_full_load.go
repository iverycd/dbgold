package datamigrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"dbgold/datamigrate/target"
)

// Only ordinary, whole-database jobs opt into the optimized pipeline. The
// writer can outlive a Run (and also serves repair), so never set a writer flag.
func (m *Migrator) isMySQLFullLoad() bool {
	if m.assessment != nil || m.cfg.Mode != "all" || m.cfg.MigrationPurpose == "cdc" ||
		m.cfg.objectMode() || len(m.cfg.ViewNames) != 0 || m.cfg.TableNames != nil || m.reader == nil || m.writer == nil {
		return false
	}
	if m.reader.DBType() == "mysql" {
		return m.isNativeMySQL()
	}
	return m.writer.DBType() == "mysql"
}

// Each worker owns its result slot. Return an error only for failures that
// must stop dispatch; collect table-local failures in the caller's slot.
func runMySQLTableWorkers(parent context.Context, parallel, count int, work func(context.Context, int) error) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	var next atomic.Int64
	worker := func() {
		for ctx.Err() == nil {
			i := int(next.Add(1) - 1)
			if i >= count || ctx.Err() != nil {
				return
			}
			if err := work(ctx, i); err != nil {
				cancel(err)
				return
			}
		}
	}
	if parallel <= 1 || count <= 1 {
		worker()
	} else {
		var wg sync.WaitGroup
		for range min(parallel, count) {
			wg.Go(worker)
		}
		wg.Wait()
	}
	return context.Cause(ctx)
}

// The stream owns a single result set. Every submitted batch must own its
// values. Backpressure limits storage to the active writes plus one read batch.
// A write that commits while another fails still counts towards the receipt.
func runMySQLStream(parent context.Context, parallel int,
	stream func(context.Context, func([]string, []string, [][]any) error) error,
	write func(context.Context, int, []string, []string, [][]any) error,
) (committed int64, failedBatch int, err error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	var first, fatal sync.Once
	var taskErr error
	var total atomic.Int64
	var wg sync.WaitGroup
	var slots chan struct{}
	if parallel > 1 {
		slots = make(chan struct{}, parallel)
	}
	fail := func(n int, e error) {
		first.Do(func() { failedBatch = n; cancel(e) })
		// A second in-flight statement may lose its connection after a
		// table-local failure. Keep both, but ignore our own cancellation.
		if !errors.Is(e, context.Canceled) && isMigrationTaskError(e) {
			fatal.Do(func() { taskErr = e })
		}
	}
	seq := 0
	readErr := stream(ctx, func(cols, types []string, rows [][]any) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		seq++
		batch := seq
		send := func() {
			if ctx.Err() != nil {
				return
			}
			if e := write(ctx, batch, cols, types, rows); e != nil {
				fail(batch, e)
				return
			}
			total.Add(int64(len(rows)))
		}
		if slots == nil {
			send()
			return context.Cause(ctx)
		}
		select {
		case slots <- struct{}{}:
			wg.Go(func() { defer func() { <-slots }(); send() })
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	})
	if readErr != nil && (ctx.Err() == nil || isMigrationTaskError(readErr)) {
		fail(seq+1, readErr)
	}
	wg.Wait()
	err = context.Cause(ctx)
	if taskErr != nil && !isMigrationTaskError(err) {
		err = errors.Join(err, taskErr)
	}
	return total.Load(), failedBatch, err
}

// Each entry is initialized before dispatch and written by one table worker.
type mysqlFullCopy struct {
	baseline, committed int64
	failedBatch         int
	baselineErr         error
}
type mysqlFullStreamer interface {
	StreamMySQLFullTable(context.Context, string, int, bool, func([]string, []string, [][]any) error) error
}

// Oracle and Dameng use the generic append path. Oscar already has a
// dedicated stream and baseline. Only use grouped INSERTs
// against verified InnoDB targets. Missing catalog evidence leaves the old
// writer in place; loss of the session still stops the job.
func (m *Migrator) prepareMySQLFullCopies(ctx context.Context, tables []string, blocked map[string]bool) context.Context {
	if !m.isMySQLFullLoad() || m.cfg.Content == "schema_only" {
		return ctx
	}
	_, stream := m.reader.(mysqlFullStreamer)
	if !stream && !m.isOscarMySQL() {
		return ctx
	}
	m.mysqlFullCopies = make(map[string]*mysqlFullCopy, len(tables))
	var names []string
	for _, table := range tables {
		if blocked[table] || m.migrationTableBlocked(table) {
			continue
		}
		if ctx.Err() != nil {
			return ctx
		}
		state := &mysqlFullCopy{}
		m.mysqlFullCopies[table] = state
		if m.cfg.Content != "data_only" {
			continue
		}
		if !m.hasPartitionPlan(table) {
			if m.isOscarMySQL() {
				state.baseline = m.oscarAppendCounts[table]
			} else {
				state.baseline, state.baselineErr = m.writer.CountRows(ctx, m.objName(table))
				if m.stopMigrationTask(ctx, state.baselineErr) {
					return ctx
				}
				if state.baselineErr != nil {
					continue
				}
			}
		}
		names = append(names, m.objName(table))
	}
	if len(names) == 0 {
		return ctx
	}
	w, ok := m.writer.(*target.MySQLWriter)
	if !ok {
		return ctx
	}
	schema, err := target.ResolveRepairSchema(ctx, w)
	if err != nil {
		m.stopMigrationTask(ctx, err)
		return ctx
	}
	var profile nativeMySQLProfile
	if err := w.InspectionDB().QueryRowContext(ctx, "SELECT CURRENT_USER()").Scan(&profile.user); err != nil {
		m.stopMigrationTask(ctx, err)
		return ctx
	}
	grantee, err := profile.triggerGrantee()
	if err != nil {
		return ctx
	}
	var safe []string
	for chunk := range slices.Chunk(names, partitionBatchSize) {
		verified, e := mysqlAppendBatchTargets(ctx, w.InspectionDB(), schema, grantee, chunk)
		if e != nil {
			if m.stopMigrationTask(ctx, e) {
				return ctx
			}
			m.log.Warnf("无法批量确认目标表引擎，保留逐行写入：%v", e)
			continue
		}
		safe = append(safe, verified...)
	}
	return target.WithMySQLInnoDBTables(ctx, safe)
}

func mysqlAppendBatchTargets(ctx context.Context, db *sql.DB, schema, grantee string, names []string) ([]string, error) {
	filter, args := pgMySQLTargetTableFilter(names)
	args = append(args, grantee, grantee, grantee)
	rows, err := db.QueryContext(ctx, `SELECT t.TABLE_SCHEMA,t.TABLE_NAME FROM information_schema.TABLES t
 WHERE t.TABLE_SCHEMA=? AND t.TABLE_NAME IN `+filter+` AND t.ENGINE='InnoDB' AND t.TABLE_TYPE='BASE TABLE'
 AND (EXISTS (SELECT 1 FROM information_schema.USER_PRIVILEGES WHERE GRANTEE=? AND PRIVILEGE_TYPE='TRIGGER')
 OR EXISTS (SELECT 1 FROM information_schema.SCHEMA_PRIVILEGES WHERE GRANTEE=? AND TABLE_SCHEMA=t.TABLE_SCHEMA AND PRIVILEGE_TYPE='TRIGGER')
 OR EXISTS (SELECT 1 FROM information_schema.TABLE_PRIVILEGES WHERE GRANTEE=? AND TABLE_SCHEMA=t.TABLE_SCHEMA AND TABLE_NAME=t.TABLE_NAME AND PRIVILEGE_TYPE='TRIGGER'))
 AND NOT EXISTS (SELECT 1 FROM information_schema.TRIGGERS tr WHERE tr.TRIGGER_SCHEMA=t.TABLE_SCHEMA
 AND tr.EVENT_OBJECT_TABLE=t.TABLE_NAME AND tr.EVENT_MANIPULATION='INSERT')`, append([]any{schema}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var safe []string
	for rows.Next() {
		var owner, name string
		if err := rows.Scan(&owner, &name); err != nil {
			return nil, err
		}
		if schema == owner && slices.Contains(names, name) {
			safe = append(safe, name)
		}
	}
	return safe, rows.Err()
}

func (m *Migrator) copyMySQLFullTable(ctx context.Context, table string, state *mysqlFullCopy) error {
	dst := m.objName(table)
	parallel := m.cfg.IntraTableParallel
	if m.cfg.Content == "data_only" {
		// An existing table may have row-order dependencies.
		parallel = 1
		if state.baselineErr != nil {
			return dataCheckError{verificationError, fmt.Errorf("冻结目标表 %s 追加基线: %w", dst, state.baselineErr)}
		}
		n, err := m.writer.CountRows(ctx, dst)
		if err != nil {
			m.stopMigrationTask(ctx, err)
			return dataCheckError{rowCountError, err}
		}
		if n != state.baseline {
			return dataCheckError{verificationError, fmt.Errorf("目标表 %s 追加前行数已变化，冻结=%d 当前=%d", dst, state.baseline, n)}
		}
	}
	batch := m.copyPageSize()
	if batch <= 0 {
		batch = 20000
	}
	stream := func(work context.Context, consume func([]string, []string, [][]any) error) error {
		return m.reader.(mysqlFullStreamer).StreamMySQLFullTable(work, table, batch, m.cfg.Content == "data_only", consume)
	}
	write := func(work context.Context, page int, cols, types []string, rows [][]any) error {
		mapped := make([]string, len(cols))
		for i, col := range cols {
			mapped[i] = m.targetColumn(table, col)
		}
		if err := m.copyTableBatch(work, dst, mapped, types, rows); err != nil {
			return err
		}
		m.log.Dataf("迁移 %s: 第 %d 批 (%d 行) ... OK", table, page, len(rows))
		return nil
	}
	var err error
	state.committed, state.failedBatch, err = runMySQLStream(ctx, parallel, stream, write)
	if err != nil {
		m.stopMigrationTask(ctx, err)
		if state.failedBatch == 0 {
			return err
		}
		return fmt.Errorf("表 %s 第 %d 批失败，已提交 %d 行: %w", table, state.failedBatch, state.committed, err)
	}
	return nil
}

func (s *mysqlFullCopy) check(rc *TableRowCount) string {
	rc.Dst -= s.baseline
	rc.Match = rc.Src == rc.Dst && rc.Src == s.committed
	if !rc.Match {
		return fmt.Sprintf("源=%d 已提交=%d 目标新增=%d 追加前=%d", rc.Src, s.committed, rc.Dst, s.baseline)
	}
	return ""
}

// At 4096 rows each hash stream fits the validation sorter's initial buffer.
// The count is only a scheduling hint; validation still checks every row and
// verifies metadata at both ends of each scan.
func (m *Migrator) smallMySQLValidationTables(counts []TableRowCount) []int {
	small := make(map[string]bool, len(counts))
	for _, c := range counts {
		small[c.Table] = c.Match && c.Src == c.Dst && c.Src >= 0 && c.Src <= 4096
	}
	var indices []int
	for i, t := range m.validationTables {
		if t.err != nil || t.appendBaseline != nil || m.hasPartitionPlan(t.name) {
			continue
		}
		name := t.target
		if name == "" {
			name = m.objName(t.name)
		}
		if small[name] {
			indices = append(indices, i)
		}
	}
	return indices
}
