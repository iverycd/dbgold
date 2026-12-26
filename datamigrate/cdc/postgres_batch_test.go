package cdc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func postgresBatchRows(n int) []Change {
	table := &TableInfo{Name: "Log", Columns: []string{"Id", "Message"}, ColumnTypes: []string{"INT", "VARCHAR"}, LocatorStrategy: LocatorFullRow, LocatorColumns: []string{"Id", "Message"}, ForeignKeysKnown: true}
	rows := make([]Change, n)
	for i := range rows {
		rows[i] = Change{Action: "insert", Table: table, After: []any{int64(i), "hello"}}
	}
	return rows
}

func TestPostgresBatchSafetyBounds(t *testing.T) {
	rows := postgresBatchRows(40)
	table := rows[0].Table
	meta := &targetTableMetadata{Columns: []targetColumnMetadata{{Name: "Id", DataType: "integer", Identity: "NO"}, {Name: "Message", DataType: "character varying", Identity: "NO"}}}
	require.True(t, canBatchPostgresInsert(table, meta))
	require.Equal(t, 32, postgresInsertPrefix(rows))
	for _, modify := range []func(*TableInfo){
		func(t *TableInfo) { t.LocatorStrategy = LocatorUniqueKey },
		func(t *TableInfo) { t.PrimaryKey = []int{0} },
		func(t *TableInfo) { t.AutoIncrement = []int{0} },
		func(t *TableInfo) { t.UniqueIndexes = []UniqueIndexInfo{{Name: "IX"}} },
		func(t *TableInfo) { t.ForeignKeysKnown = false },
		func(t *TableInfo) { t.InboundForeignKeys = []foreignKey{{Table: "child"}} },
		func(t *TableInfo) { t.ColumnTypes = []string{"INT", "TEXT"} },
	} {
		copy := *table
		modify(&copy)
		require.False(t, canBatchPostgresInsert(&copy, meta))
	}
	meta.Columns[1].DefaultValue.Valid = true
	require.False(t, canBatchPostgresInsert(table, meta))
	meta.Columns[1].DefaultValue.Valid = false
	meta.UniqueSets = [][]string{{"Id"}}
	require.False(t, canBatchPostgresInsert(table, meta))
	for _, change := range []Change{
		{Table: table, Action: "delete"}, {Table: table, Action: "update"}, {Table: table, Action: "insert", After: []any{1}}, postgresBatchRows(1)[0],
		{Table: table, Action: "insert", After: []any{1, strings.Repeat("x", 1025)}},
	} {
		rows[3] = change
		require.Equal(t, 3, postgresInsertPrefix(rows))
	}
	rows = postgresBatchRows(32)
	for _, row := range rows {
		row.After[1] = strings.Repeat("x", 1024)
	}
	require.Equal(t, 15, postgresInsertPrefix(rows))
}

func TestPostgresBatchApplyAtomic(t *testing.T) {
	t.Setenv("DBGOLD_CDC_PG_BATCH", "1")
	t.Setenv("DBGOLD_CDC_PG_PREPARE", "0")
	for _, scenario := range []string{"success", "short", "driver"} {
		t.Run(scenario, func(t *testing.T) {
			db, m := newSequenceMock(t)
			a := PostgresApplier{db: db, schema: "APP", jobID: "job", cfg: Config{TargetDBType: "postgres", ManagedCheckpoint: true}}
			rows := postgresBatchRows(2)
			rows[1].After[0] = int64(0)
			m.ExpectBegin()
			m.ExpectExec(`LOCK TABLE "APP"."Log" IN ROW EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
			expect := func(base string) *sqlmock.ExpectedQuery {
				q, err := scopedPostgresQuery(base, 1, "postgres")
				require.NoError(t, err)
				return m.ExpectQuery(q).WithArgs("APP", "Log")
			}
			expect(targetBusinessTriggersSQL).WillReturnRows(sqlmock.NewRows([]string{"table", "trigger"}))
			expect(loadTargetTablesSQL).WillReturnRows(sqlmock.NewRows([]string{"table"}).AddRow("Log"))
			expect(loadTargetColumnsSQL).WillReturnRows(sqlmock.NewRows([]string{"table", "column", "nullable", "default", "identity", "type", "precision", "scale", "fsp"}).AddRow("Log", "Id", "YES", nil, "NO", "integer", 32, 0, nil).AddRow("Log", "Message", "YES", nil, "NO", "character varying", nil, nil, nil))
			expect(loadTargetUniqueIndexesSQL).WillReturnRows(sqlmock.NewRows([]string{"table", "index", "order", "num", "name"}))
			dml := m.ExpectExec(`INSERT INTO "APP"."Log" ("Id","Message") VALUES ($1,$2),($3,$4)`).WithArgs(int64(0), "hello", int64(0), "hello")
			denied := errors.New("database rejected this value")
			switch scenario {
			case "success":
				dml.WillReturnResult(sqlmock.NewResult(0, 2))
				m.ExpectExec(`UPDATE "APP"."__dbgold_cdc_checkpoint" SET binlog_file=$1,binlog_position=$2,gtid=$3,updated_at=now() WHERE job_id=$4 AND bootstrap_state='completed'`).WithArgs("bin.1", int64(80), "", "job").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectCommit()
			case "short":
				dml.WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectRollback()
			case "driver":
				dml.WillReturnError(denied)
				m.ExpectRollback()
			}
			stats, err := a.Apply(t.Context(), rows, Position{File: "bin.1", Pos: 80})
			if scenario == "success" {
				require.NoError(t, err)
				require.EqualValues(t, 2, stats.Inserts)
				require.EqualValues(t, 80, stats.Position.Pos)
			} else {
				require.ErrorContains(t, err, "Log 第 1–2 条变更")
				require.Equal(t, Stats{}, stats)
				if scenario == "driver" {
					require.ErrorIs(t, err, denied)
				}
			}
		})
	}
}

// Measures statement construction and DML call count, not database latency.
type countingPostgresExecutor struct{ calls int }

func (e *countingPostgresExecutor) ExecContext(_ context.Context, _ string, args ...any) (sql.Result, error) {
	e.calls++
	return damengRowsAffected(len(args) / 2), nil
}

func BenchmarkPostgresCDCWrite(b *testing.B) {
	for _, path := range []string{"row", "batch"} {
		b.Run(path, func(b *testing.B) {
			a := PostgresApplier{schema: "APP"}
			rows := postgresBatchRows(32)
			executor := &countingPostgresExecutor{}
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				if path == "batch" {
					if err := a.insertBatch(ctx, executor, rows[:postgresInsertPrefix(rows)]); err != nil {
						b.Fatal(err)
					}
				} else {
					for _, ch := range rows {
						if err := a.insert(ctx, executor, ch.Table, ch.After); err != nil {
							b.Fatal(err)
						}
					}
				}
			}
			b.ReportMetric(float64(executor.calls)/float64(b.N), "DML/txn")
		})
	}
}
