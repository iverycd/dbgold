package datamigrate

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

type pgFullReader struct {
	*pgPlanReader
	streamed atomic.Int32
	stopped  atomic.Bool
}

func (r *pgFullReader) StreamPGMySQLRows(ctx context.Context, table string, keys []string, size int, columns []source.ColumnInfo, consume func([]string, []string, [][]any) error) error {
	r.streamed.Add(1)
	if len(columns) != 1 || columns[0].Name != "id" || size != 1 {
		return fmt.Errorf("unexpected projection or page size")
	}
	if table == "Good" && (len(keys) != 1 || keys[0] != "id") {
		return errors.New("missing primary key sort")
	}
	for _, row := range r.rows {
		if err := consume([]string{"id"}, nil, [][]any{row}); err != nil {
			r.stopped.Store(true)
			return err
		}
	}
	return ctx.Err()
}

type pgFullWriter struct {
	pgPartialWriter
	write func(context.Context, string, int64) error
	count func(context.Context, string) (int64, error)
}

func (w *pgFullWriter) Dialect() dialect.Dialect { return dialect.NewMySQL() }

func (w *pgFullWriter) CopyData(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	if len(cols) != 1 || cols[0] != "id" || len(types) != 1 || types[0] != "int4" || len(rows) != 1 {
		return errors.New("unexpected target batch")
	}
	return w.write(ctx, table, rows[0][0].(int64))
}
func (w *pgFullWriter) CountRows(ctx context.Context, table string) (int64, error) {
	return w.count(ctx, table)
}

func TestPGMySQLFullLoadLocalCopyFailureContinues(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	bad, good := pgPartialTable("Bad", "int4"), pgPartialTable("Good", "int4")
	bad.Indexes = []source.IndexInfo{{TableName: "Bad", IndexName: "idx", Columns: []string{"id"}, Method: "btree"}}
	good.Info.Columns[0] = source.ColumnInfo{Name: "id", DataType: "int4", Extra: "auto_increment"}
	good.Sequences = []source.PGSequence{{SequenceInfo: source.SequenceInfo{TableName: "Good", ColumnName: "id", StartValue: 1}, Name: "s", Increment: 1, Min: 1, Max: 2147483647}}
	good.Indexes = []source.IndexInfo{
		{TableName: "Good", IndexName: "pk", Columns: []string{"id"}, Method: "btree", IsUnique: true, IsPrimary: true},
		{TableName: "Good", IndexName: "idx", Columns: []string{"id"}, Method: "btree"},
	}
	r := &pgFullReader{pgPlanReader: &pgPlanReader{
		Reader: &partitionFlowReader{
			mockReader: &mockReader{tables: []string{"Bad", "Good"}, ddl: map[string]*source.TableDDLInfo{"Bad": &bad.Info, "Good": &good.Info}},
			primary:    good.Indexes[:1], indexes: []source.IndexInfo{bad.Indexes[0], good.Indexes[1]},
		},
		snapshot: &source.PGSnapshot{Profile: source.PGProfile{Schema: "public"}, Tables: []source.PGTable{bad, good}},
		rows:     [][]any{{"10"}, {"8"}},
	}}
	w := &pgFullWriter{}
	w.db = db
	writeErr := failure.TargetDriver(&mysql.MySQLError{Number: 1062, Message: "duplicate key"})
	w.write = func(_ context.Context, table string, value int64) error {
		if table == "Bad" && value == 8 {
			return writeErr
		}
		return nil
	}
	w.count = func(_ context.Context, table string) (int64, error) {
		if table != "Good" {
			return 0, errors.New("failed table should not be checked")
		}
		return 2, nil
	}
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: "both", MaxParallel: 1, PageSize: 1, CaptureRepair: true, TargetSchema: "target"})
	expectPGPartialTarget(mock)
	expectPGTextRecheck(mock)
	report := m.Run(t.Context())
	require.True(t, report.Preflight.CanStart, "%+v", report.Preflight.Issues)
	require.EqualValues(t, 2, r.streamed.Load())
	require.True(t, r.stopped.Load())
	require.Equal(t, 1, report.Data.Success)
	require.Equal(t, 1, report.Data.Failed)
	require.Len(t, report.Data.Items, 1)
	item := report.Data.Items[0]
	require.Equal(t, "Bad", item.SourceName)
	require.Equal(t, 2, item.FailedPage)
	require.EqualValues(t, 1, item.CommittedRows)
	require.Equal(t, failure.DriverDiagnostic(writeErr), item.DriverError)
	require.Contains(t, item.Error, "Bad.id")
	require.Equal(t, 1, report.Indexes.Failed)
	require.Equal(t, "dependency", report.Indexes.Items[0].Stage)
	require.Equal(t, 1, report.Indexes.Success)
	require.Equal(t, 1, report.PrimaryKeys.Success)
	require.Contains(t, strings.Join(w.calls, "\n"), "AUTO_INCREMENT = 11")
	require.Equal(t, []TableRowCount{{Table: "Good", Src: 2, Dst: 2, Match: true}}, report.RowCounts)
	require.NotNil(t, report.RepairManifest)
	status := make(map[string]string)
	for _, o := range report.RepairManifest.Objects {
		status[o.Table+"."+o.Kind] = o.Status
		if o.Kind == "table" {
			status[o.Table+".rows"] = o.DataStatus
		}
	}
	require.Equal(t, "succeeded", status["Good.primary_key"])
	require.Equal(t, "succeeded", status["Good.index"])
	require.Equal(t, "succeeded", status["Good.rows"])
	require.Equal(t, "blocked", status["Bad.index"])
	require.Equal(t, "failed", status["Bad.rows"])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGMySQLFullLoadParallelAndDataOnlyOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	parent := pgPartialTable("parent", "int4")
	parent.Info.Columns[0].Extra = "auto_increment"
	plan := &PGMySQLPreflight{
		triggersVisible: true,
		tables:          []source.PGTable{parent, pgPartialTable("child", "int4"), pgPartialTable("peer", "int4")},
		validationFKs:   []source.FKInfo{{TableName: "child", RefTable: "parent"}},
		blocked:         make(map[ObjectRef]error),
	}
	r := &pgFullReader{pgPlanReader: &pgPlanReader{rows: [][]any{{"9"}, {"1"}, {"2"}}}}
	w := &pgFullWriter{}
	var mu sync.Mutex
	committed, active := map[string]int64{}, map[string]int{}
	writing, counting := make(chan struct{}), make(chan struct{})
	var checks atomic.Int32
	w.write = func(ctx context.Context, table string, _ int64) error {
		mu.Lock()
		active[table]++
		if active[table] > 2 || table == "child" && committed["parent"] != 3 {
			mu.Unlock()
			return fmt.Errorf("parallel limit or FK order violated by %s", table)
		}
		if active["parent"]+active["peer"] == 4 && committed["parent"]+committed["peer"] == 0 {
			close(writing)
		}
		mu.Unlock()
		select {
		case <-writing:
		case <-ctx.Done():
			return ctx.Err()
		}
		mu.Lock()
		active[table]--
		committed[table]++
		mu.Unlock()
		return nil
	}
	w.count = func(ctx context.Context, name string) (int64, error) {
		if checks.Add(1) == 2 {
			close(counting)
		}
		select {
		case <-counting:
			return committed[name], nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: "data_only", MaxParallel: 2, IntraTableParallel: 2, PageSize: 1})
	report := newMigrationReport()
	counts, maxima := map[string]int64{}, map[string]map[string]int64{}
	require.True(t, m.copyPGMySQLTables(ctx, plan, &report, counts, maxima), "%+v", report.Data)
	require.Equal(t, 3, report.Data.Success)
	require.Equal(t, map[string]int64{"parent": 3, "peer": 3, "child": 3}, counts)
	require.EqualValues(t, 9, maxima["parent"]["id"])
	require.True(t, m.validatePGMySQLTables(ctx, plan, &report, counts))
	require.False(t, report.HasFailures(), "%+v", report.Data)
	require.Len(t, report.RowCounts, 3)
	for i, table := range plan.tables {
		require.Equal(t, table.Info.TableName, report.RowCounts[i].Table)
	}
}

func TestPGMySQLFullLoadStopsFailedDependenciesOrTask(t *testing.T) {
	for _, task := range []bool{false, true} {
		plan := &PGMySQLPreflight{
			tables:        []source.PGTable{pgPartialTable("parent", "int4"), pgPartialTable("child", "int4"), pgPartialTable("peer", "int4")},
			validationFKs: []source.FKInfo{{TableName: "child", RefTable: "parent"}},
			blocked:       make(map[ObjectRef]error),
		}
		r := &pgFullReader{pgPlanReader: &pgPlanReader{rows: [][]any{{"1"}}}}
		w := &pgFullWriter{}
		var writes []string
		w.write = func(_ context.Context, name string, _ int64) error {
			writes = append(writes, name)
			if name == "parent" {
				if task {
					return driver.ErrBadConn
				}
				return errors.New("parent write rejected")
			}
			return nil
		}
		m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: "data_only", MaxParallel: 1, PageSize: 1})
		report := newMigrationReport()
		ok := m.copyPGMySQLTables(t.Context(), plan, &report, map[string]int64{}, map[string]map[string]int64{})
		require.Equal(t, !task, ok)
		if task {
			require.Equal(t, []string{"parent"}, writes)
		} else {
			require.Equal(t, []string{"parent", "peer"}, writes)
			require.Equal(t, 1, report.Data.Success)
			require.Equal(t, 2, report.Data.Failed)
			require.Equal(t, "dependency", report.Data.Items[1].Stage)
			require.True(t, plan.objectBlocked(tableRef("child")))
		}
	}
}

func TestPGMySQLFilteredLoadRetainsPagedSource(t *testing.T) {
	for _, mode := range []string{"include", "exclude"} {
		r := &pgFullReader{pgPlanReader: &pgPlanReader{rows: [][]any{{"1"}}}}
		w := &pgFullWriter{}
		var writes []string
		w.write = func(_ context.Context, table string, _ int64) error {
			writes = append(writes, table)
			return errors.New("rejected")
		}
		m := NewMigrator(r, w, &Job{LogCh: make(chan string, 8)}, Config{Mode: mode, Content: "both", PageSize: 1, MaxParallel: 2, IntraTableParallel: 2})
		plan := &PGMySQLPreflight{tables: []source.PGTable{pgPartialTable("first", "int4"), pgPartialTable("second", "int4")}}
		report := newMigrationReport()
		require.False(t, m.copyPGMySQLTables(t.Context(), plan, &report, map[string]int64{}, map[string]map[string]int64{}))
		require.Equal(t, []string{"first"}, writes)
		require.Equal(t, 1, report.Data.Failed)
		require.Equal(t, "表 first，第 1 批失败，已提交 0 行：first.id: rejected", report.Data.Items[0].Error)
		require.Zero(t, r.streamed.Load())
	}
}

func TestPGMySQLInlineRepairKeepsPendingPostDDL(t *testing.T) {
	for _, mode := range []string{"all", "include", "exclude"} {
		m := NewMigrator(&pgPlanReader{}, &pgFullWriter{}, &Job{LogCh: make(chan string, 8)}, Config{Mode: mode, Content: "both", LowerCaseNames: true})
		m.repairs = &repairRecorder{}
		report := newMigrationReport()
		p := &PGMySQLPreflight{}
		report.Preflight = p
		for _, name := range []string{"Inline", "Deferred", "Failed"} {
			table := pgPartialTable(name, "int4")
			idx := source.IndexInfo{TableName: name, IndexName: "SameName"}
			table.Indexes = []source.IndexInfo{idx}
			p.tables = append(p.tables, table)
			if name == "Deferred" {
				p.Objects = append(p.Objects, PlannedObject{Object: idxRef(idx), Stage: "index"})
			}
			dst := m.objName(name)
			status := "succeeded"
			if name == "Failed" {
				status = "failed"
			}
			m.repairs.appendObject(repair.Object{ID: repairID("table", dst, dst), Kind: "table", Table: dst, Status: status})
			m.repairs.appendObject(repair.Object{ID: repairID("index", dst, "samename"), Kind: "index", Table: dst, Index: &source.IndexInfo{IndexName: "samename"}, Status: "pending", Units: []repair.Unit{{Status: "pending", Selected: true}}})
			m.repairs.appendObject(repair.Object{ID: repairID("comment", dst, dst), Kind: "comment", Table: dst, Status: "pending"})
		}
		m.finishRepair(t.Context(), &report)
		objects := report.RepairManifest.Objects
		require.Len(t, objects, 9)
		for i, status := range []string{"succeeded", "succeeded", "succeeded", "succeeded", "pending", "succeeded", "failed", "pending", "pending"} {
			require.Equal(t, status, objects[i].Status, "%s object %d", mode, i)
			if objects[i].Kind == "index" {
				require.Equal(t, status, objects[i].Units[0].Status)
				require.Equal(t, status == "pending", objects[i].Units[0].Selected)
			}
		}
	}
}
