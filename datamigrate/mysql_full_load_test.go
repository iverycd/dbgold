package datamigrate

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestMySQLFullLoadSelection(t *testing.T) {
	m, _, _ := oracleMySQLFixture(t, "T")
	m.cfg = Config{Mode: "all", Content: "both"}
	require.True(t, m.isMySQLFullLoad())
	for _, c := range []Config{
		{Mode: "include"}, {Mode: "exclude"}, {Mode: "all", MigrationPurpose: "cdc"},
		{Mode: "all", Objects: []string{"comments"}}, {Mode: "all", TableNames: []string{"T"}},
		{Mode: "all", ViewNames: []string{"V"}},
	} {
		m.cfg = c
		require.False(t, m.isMySQLFullLoad(), "%+v", c)
	}
	m.cfg = Config{Mode: "all", Content: "data_only"}
	m.assessment = &assessmentBuilder{}
	require.False(t, m.isMySQLFullLoad())
	m.assessment, m.writer = nil, &mockWriter{}
	require.False(t, m.isMySQLFullLoad())
}

func TestMySQLFullLoadInFlightCommitAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	writeErr := errors.New("rejected by target")
	committed, failed, err := runMySQLStream(ctx, 2,
		func(ctx context.Context, emit func([]string, []string, [][]any) error) error {
			for range 3 {
				if err := emit(nil, nil, [][]any{{1}, {2}}); err != nil {
					return err
				}
			}
			return nil
		},
		func(ctx context.Context, n int, _ []string, _ []string, _ [][]any) error {
			switch n {
			case 1:
				close(started)
				<-ctx.Done()
				// This transaction committed just before the other one failed.
				return nil
			case 2:
				select {
				case <-started:
					return writeErr
				case <-ctx.Done():
					return ctx.Err()
				}
			default:
				t.Error("no new writes after cancellation")
				return nil
			}
		})
	require.ErrorIs(t, err, writeErr)
	require.Equal(t, 2, failed)
	require.EqualValues(t, 2, committed)
}

type mysqlFullLoadReader struct {
	*oracleMySQLTestReader
	streams int
	ordered bool
}

func (r *mysqlFullLoadReader) StreamMySQLFullTable(ctx context.Context, table string, size int, ordered bool, emit func([]string, []string, [][]any) error) error {
	r.streams++
	r.ordered = ordered
	for rows := r.rows[table]; len(rows) > 0; {
		n := min(len(rows), size)
		if err := emit([]string{"ID"}, []string{"NUMBER"}, rows[:n]); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return ctx.Err()
}

func TestMySQLFullLoadAppendBaseline(t *testing.T) {
	m, r, w := oracleMySQLFixture(t, "T", "Skip")
	m.cfg.Mode, m.cfg.Content, m.cfg.IntraTableParallel = "all", "data_only", 4
	stream := &mysqlFullLoadReader{oracleMySQLTestReader: r}
	m.reader = stream
	r.rows["T"] = [][]any{{1}, {2}, {3}}
	w.counts["T"] = 7
	ctx := m.prepareMySQLFullCopies(t.Context(), []string{"T", "Skip"}, map[string]bool{"Skip": true})
	require.Len(t, m.mysqlFullCopies, 1)
	w.counts["T"]++
	require.ErrorContains(t, m.migrateTableData(ctx, "T"), "追加前行数已变化")
	require.Zero(t, stream.streams)
	w.counts["T"]--
	require.NoError(t, m.migrateTableData(ctx, "T"))
	require.True(t, stream.ordered)
	require.Equal(t, 1, stream.streams)
	state := m.mysqlFullCopies["T"]
	count := TableRowCount{Src: 3, Dst: w.counts["T"]}
	require.Empty(t, state.check(&count))
	require.True(t, count.Match)
	require.EqualValues(t, 3, count.Dst)
	state.committed--
	count.Dst = w.counts["T"]
	require.Contains(t, state.check(&count), "已提交=2")
	require.False(t, count.Match)
}

func TestMySQLFullLoadAppendTableScope(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery("SELECT t.TABLE_SCHEMA,t.TABLE_NAME .*ENGINE='InnoDB'.*NOT EXISTS .*TRIGGERS.*EVENT_MANIPULATION='INSERT'").
		WithArgs("db", "A", "B", "user", "user", "user").WillReturnRows(sqlmock.NewRows([]string{"schema", "table"}).
		AddRow("db", "A").AddRow("db", "b").AddRow("other", "B").AddRow("db", "C"))
	names, err := mysqlAppendBatchTargets(t.Context(), db, "db", "user", []string{"A", "B"})
	require.NoError(t, err)
	require.Equal(t, []string{"A"}, names)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMySQLFullLoadSmallValidationScope(t *testing.T) {
	m, _, _ := oracleMySQLFixture(t, "T")
	m.validationTables = []frozenValidationTable{
		{name: "A", target: "dst"}, {name: "B"}, {name: "C"}, {name: "D"},
		{name: "E", appendBaseline: &validation.AppendBaseline{}}, {name: "F"}, {name: "G"},
	}
	indices := m.smallMySQLValidationTables([]TableRowCount{
		{Table: "dst", Match: true}, {Table: "B", Src: 12, Dst: 12, Match: true},
		{Table: "C", Src: 4097, Dst: 4097, Match: true}, {Table: "D", Src: 10, Dst: 10},
		{Table: "E", Match: true}, {Table: "F", Src: 1, Dst: 0, Match: true},
	})
	require.Equal(t, []int{0, 1}, indices)
}

func TestPGMySQLFullLoadCatalogFiltersAndRefreshes(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	m := NewMigrator(&pgPlanReader{}, &pgPartialWriter{}, &Job{}, Config{Mode: "all", Content: "data_only"})
	require.Equal(t, partitionBatchSize, m.pgTargetBatchSize())
	p := &PGMySQLPreflight{}
	p.Target.Database = "db"
	b := pgTargetBatch{m, p, db, []source.PGTable{pgPartialTable("A", "int4"), pgPartialTable("B", "int4"), pgPartialTable("C", "int4")}}
	p.add(tableRef("B"), "blocked", false)
	query := "SELECT TABLE_SCHEMA,TABLE_NAME,ENGINE,TABLE_TYPE,ROW_FORMAT .*TABLE_NAME IN"
	for _, engine := range []string{"InnoDB", "MyISAM"} {
		mock.ExpectQuery(query).WithArgs("db", "A", "C").WillReturnRows(sqlmock.NewRows([]string{"s", "t", "engine", "kind", "format"}).
			AddRow("db", "C", "InnoDB", "BASE TABLE", "Dynamic").AddRow("db", "A", engine, "BASE TABLE", "Dynamic"))
		var checked []string
		require.NoError(t, pgTargetTables.apply(t.Context(), b, func(table source.PGTable, rows []pgTargetTable) error {
			checked = append(checked, table.Info.TableName)
			require.Len(t, rows, 1)
			if rows[0].engine.String != "InnoDB" {
				p.add(tableRef(table.Info.TableName), "wrong engine", false)
			}
			return nil
		}))
		require.Equal(t, []string{"A", "C"}, checked)
	}
	mock.ExpectQuery("SELECT INDEX_NAME,COLUMN_NAME,NON_UNIQUE").WithArgs("db", "C").WillReturnRows(sqlmock.NewRows([]string{"i", "c", "u", "p", "m"}))
	require.NoError(t, pgTargetIndexes.apply(t.Context(), b, func(table source.PGTable, rows []pgTargetIndex) error {
		require.Equal(t, "C", table.Info.TableName)
		require.Empty(t, rows)
		return nil
	}))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGMySQLFullLoadCatalogFallback(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	m := NewMigrator(&pgPlanReader{}, &pgPartialWriter{}, &Job{}, Config{Mode: "all", Content: "data_only"})
	p := &PGMySQLPreflight{}
	p.Target.Database = "db"
	b := pgTargetBatch{m, p, db, []source.PGTable{pgPartialTable("A", "int4"), pgPartialTable("B", "int4")}}
	mock.ExpectQuery("SELECT TABLE_SCHEMA,TABLE_NAME,ENGINE").WithArgs("db", "A", "B").WillReturnError(errors.New("no batch"))
	mock.ExpectQuery("SELECT ENGINE,TABLE_TYPE").WithArgs("db", "A").WillReturnError(errors.New("missing A"))
	mock.ExpectQuery("SELECT ENGINE,TABLE_TYPE").WithArgs("db", "B").WillReturnRows(sqlmock.NewRows([]string{"engine", "kind", "format"}).AddRow("InnoDB", "BASE TABLE", "Dynamic"))
	var checked []string
	require.NoError(t, pgTargetTables.apply(t.Context(), b, func(table source.PGTable, rows []pgTargetTable) error {
		checked = append(checked, table.Info.TableName)
		return nil
	}))
	require.Equal(t, []string{"B"}, checked)
	require.True(t, p.objectBlocked(tableRef("A")))
	require.NoError(t, mock.ExpectationsWereMet())
	p.blocked = nil
	mock.ExpectQuery("SELECT TABLE_SCHEMA,TABLE_NAME,ENGINE").WithArgs("db", "A", "B").WillReturnError(sql.ErrConnDone)
	require.ErrorIs(t, pgTargetTables.apply(t.Context(), b, func(source.PGTable, []pgTargetTable) error {
		t.Fatal("task error should prevent further queries")
		return nil
	}), sql.ErrConnDone)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMySQLFullLoadConcurrentDisconnectStopsTask(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	local := errors.New("duplicate key")
	_, page, err := runMySQLStream(ctx, 2,
		func(_ context.Context, emit func([]string, []string, [][]any) error) error {
			if err := emit(nil, nil, [][]any{{1}}); err != nil {
				return err
			}
			return emit(nil, nil, [][]any{{2}})
		},
		func(work context.Context, n int, _ []string, _ []string, _ [][]any) error {
			if n == 1 {
				close(started)
				<-work.Done()
				return sql.ErrConnDone
			}
			select {
			case <-started:
				return local
			case <-work.Done():
				return work.Err()
			}
		})
	require.Equal(t, 2, page)
	require.ErrorIs(t, err, local)
	require.ErrorIs(t, err, sql.ErrConnDone)
	require.True(t, isMigrationTaskError(err))
}

func TestPGMySQLFullLoadHiddenTriggersRetainOrder(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	plan := &PGMySQLPreflight{
		tables:        []source.PGTable{pgPartialTable("parent", "int4"), pgPartialTable("child", "int4"), pgPartialTable("peer", "int4")},
		validationFKs: []source.FKInfo{{TableName: "child", RefTable: "parent"}},
	}
	r := &pgFullReader{pgPlanReader: &pgPlanReader{rows: [][]any{{"1"}}}}
	w := &pgFullWriter{}
	var writes []string
	w.write = func(_ context.Context, table string, _ int64) error {
		writes = append(writes, table)
		return nil
	}
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 16)}, Config{Mode: "all", Content: "data_only", PageSize: 1, MaxParallel: 3, IntraTableParallel: 3})
	mock.ExpectQuery("SHOW GRANTS").WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow("GRANT SELECT, INSERT ON *.* TO 'app'@'localhost'"))
	require.NoError(t, m.checkPGMySQLPrivileges(t.Context(), plan, db))
	require.False(t, plan.triggersVisible)
	report := newMigrationReport()
	require.True(t, m.copyPGMySQLTables(t.Context(), plan, &report, map[string]int64{}, map[string]map[string]int64{}))
	require.Equal(t, []string{"parent", "child", "peer"}, writes)
	require.Zero(t, r.streamed.Load())
	mock.ExpectQuery("SHOW GRANTS").WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow("GRANT ALL PRIVILEGES ON *.* TO 'app'@'localhost'"))
	require.NoError(t, m.checkPGMySQLPrivileges(t.Context(), plan, db))
	require.True(t, plan.triggersVisible)
	require.NoError(t, mock.ExpectationsWereMet())
}
