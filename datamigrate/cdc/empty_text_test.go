package cdc

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestZeroLengthPGTransactionReplay(t *testing.T) {
	t.Setenv("DBGOLD_CDC_PG_PREPARE", "0")
	t.Setenv("DBGOLD_CDC_PG_BATCH", "1")
	for _, product := range source.PGFamilyProducts() {
		t.Run(product, func(t *testing.T) {
			db, m := newSequenceMock(t)
			a := PostgresApplier{db: db, schema: "APP", jobID: "job", lower: true, cfg: Config{TargetDBType: product, ManagedCheckpoint: true}}
			first := &TableInfo{Name: "A", Columns: []string{"V"}, ColumnTypes: []string{"CHAR"}, ColumnDefinitions: []string{"char(0)"}, LocatorStrategy: LocatorFullRow, LocatorColumns: []string{"V"}, ForeignKeysKnown: true}
			second := &TableInfo{Name: "B", Columns: []string{"V"}, ColumnTypes: []string{"VARCHAR"}, ColumnDefinitions: []string{"varchar(0)"}, LocatorStrategy: LocatorFullRow, LocatorColumns: []string{"V"}, ForeignKeysKnown: true}
			changes := []Change{
				{Action: "insert", Table: first, After: []any{nil}},
				{Action: "insert", Table: second, After: []any{[]byte{}}},
				{Action: "insert", Table: second, After: []any{""}},
			}
			next := Position{File: "bin.1", Pos: 80}
			for _, compatible := range []bool{false, true} {
				m.ExpectBegin()
				m.ExpectExec(`LOCK TABLE "APP"."a","APP"."b" IN ROW EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
				expect := func(base string) *sqlmock.ExpectedQuery {
					q, err := scopedPostgresQuery(base, 2, product)
					require.NoError(t, err)
					return m.ExpectQuery(q).WithArgs("APP", "a", "b")
				}
				expect(targetBusinessTriggersSQL).WillReturnRows(sqlmock.NewRows([]string{"table", "trigger"}))
				expect(loadTargetTablesSQL).WillReturnRows(sqlmock.NewRows([]string{"table"}).AddRow("a").AddRow("b"))
				expect(loadTargetColumnsSQL).WillReturnRows(sqlmock.NewRows([]string{"table", "column", "nullable", "default", "identity", "type", "precision", "scale", "fsp"}).
					AddRow("a", "v", "YES", nil, "NO", "character varying", nil, nil, nil).
					AddRow("b", "v", "YES", nil, "NO", "character varying", nil, nil, nil))
				expect(loadTargetUniqueIndexesSQL).WillReturnRows(sqlmock.NewRows([]string{"table", "index", "order", "num", "name"}))
				m.ExpectExec(`INSERT INTO "APP"."a" ("v") VALUES ($1)`).WithArgs(nil).WillReturnResult(sqlmock.NewResult(0, 1))
				probe := m.ExpectQuery("SELECT CAST('' AS VARCHAR(1)), CAST($1 AS VARCHAR(1))").WithArgs("")
				result := sqlmock.NewRows([]string{"literal", "bound"})
				if !compatible {
					probe.WillReturnRows(result.AddRow("", nil))
					m.ExpectRollback()
					stats, err := a.Apply(t.Context(), changes, next)
					require.ErrorContains(t, err, "B 列 V")
					require.ErrorContains(t, err, "NULL")
					require.False(t, transientConnection(err))
					require.Equal(t, Stats{}, stats)
					continue
				}
				probe.WillReturnRows(result.AddRow("", ""))
				if product == "postgres" {
					m.ExpectExec(`INSERT INTO "APP"."b" ("v") VALUES ($1),($2)`).WithArgs("", "").WillReturnResult(sqlmock.NewResult(0, 2))
				} else {
					for range 2 {
						m.ExpectExec(`INSERT INTO "APP"."b" ("v") VALUES ($1)`).WithArgs("").WillReturnResult(sqlmock.NewResult(0, 1))
					}
				}
				m.ExpectExec(`UPDATE "APP"."__dbgold_cdc_checkpoint" SET binlog_file=$1,binlog_position=$2,gtid=$3,updated_at=now() WHERE job_id=$4 AND bootstrap_state='completed'`).
					WithArgs(next.File, int64(next.Pos), a.checkpointText(""), a.jobID).WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectCommit()
				stats, err := a.Apply(t.Context(), changes, next)
				require.NoError(t, err)
				require.EqualValues(t, 3, stats.Inserts)
				require.Equal(t, next, stats.Position)
			}
			require.Nil(t, a.checkEmptyText)
		})
	}
}

func TestZeroLengthDamengBeforeImage(t *testing.T) {
	for _, action := range []string{"update", "delete"} {
		t.Run(action, func(t *testing.T) {
			db, m := newSequenceMock(t)
			r := damengTestRow(t, db, false, true)
			r.table.ColumnDefinitions = []string{"bigint", "varchar(0)"}
			change := Change{Action: action, Table: r.table, Before: []any{1, []byte{}}, After: []any{1, nil}}
			m.ExpectBegin()
			m.ExpectQuery(damengTriggerLockSQL).WillReturnRows(sqlmock.NewRows([]string{"PARA_VALUE"}).AddRow("0"))
			m.ExpectExec(`LOCK TABLE "APP"."ITEMS" IN ROW EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
			expectDamengApplyMetadata(m, "NO")
			m.ExpectQuery("SELECT CAST('' AS VARCHAR(1)), CAST(? AS VARCHAR(1)) FROM DUAL").WithArgs("").
				WillReturnRows(sqlmock.NewRows([]string{"literal", "bound"}).AddRow(nil, nil))
			m.ExpectRollback()
			stats, err := r.applier.Apply(t.Context(), []Change{change}, Position{File: "bin.1", Pos: 80})
			require.ErrorContains(t, err, "Items 列 Value")
			require.ErrorContains(t, err, "NULL")
			require.Equal(t, Stats{}, stats)
		})
	}
}

func TestZeroLengthDirectPGChecksBeforeImageByColumnName(t *testing.T) {
	db, m := newSequenceMock(t)
	a := PostgresApplier{db: db, schema: "APP", lower: true}
	table := &TableInfo{
		Name: "Notes", Columns: []string{"Msg", "Other"}, ColumnTypes: []string{"CHAR", "VARCHAR"},
		ColumnDefinitions: []string{"char(0)", "varchar(0)"}, LocatorStrategy: LocatorFullRow,
	}
	m.ExpectBegin()
	m.ExpectExec(`LOCK TABLE "APP"."notes" IN ROW EXCLUSIVE MODE`).WillReturnResult(sqlmock.NewResult(0, 0))
	expect := func(base string) *sqlmock.ExpectedQuery {
		q, err := scopedPostgresQuery(base, 1, "postgres")
		require.NoError(t, err)
		return m.ExpectQuery(q).WithArgs("APP", "notes")
	}
	expect(targetBusinessTriggersSQL).WillReturnRows(sqlmock.NewRows([]string{"table", "trigger"}))
	expect(loadTargetTablesSQL).WillReturnRows(sqlmock.NewRows([]string{"table"}).AddRow("notes"))
	expect(loadTargetColumnsSQL).WillReturnRows(sqlmock.NewRows([]string{"table", "column", "nullable", "default", "identity", "type", "precision", "scale", "fsp"}).
		AddRow("notes", "other", "YES", nil, "NO", "character", nil, nil, nil).
		AddRow("notes", "msg", "YES", nil, "NO", "character varying", nil, nil, nil))
	m.ExpectQuery("SELECT CAST('' AS VARCHAR(1)), CAST($1 AS VARCHAR(1))").WithArgs("").
		WillReturnRows(sqlmock.NewRows([]string{"literal", "bound"}).AddRow("", ""))
	m.ExpectRollback()
	change := Change{Table: table, Action: "delete", Before: []any{"", ""}}
	stats, err := a.Apply(t.Context(), []Change{change}, Position{File: "bin.1", Pos: 80})
	require.ErrorContains(t, err, "Notes 列 Other")
	require.ErrorContains(t, err, "character")
	require.Equal(t, Stats{}, stats)
}

func TestZeroLengthCheckUsesExplicitDefinitionOnly(t *testing.T) {
	check := transactionEmptyTextCheck(t.Context(), nil, Config{TargetDBType: "postgres", ManagedCheckpoint: true}, targetSchemaMetadata{})
	for _, def := range [][]string{nil, {""}, {"char"}, {"char(1)"}, {"varchar(0)"}, {"binary(0)"}, {"char(0)"}} {
		table := &TableInfo{Name: "Notes", Columns: []string{"Msg"}, ColumnTypes: []string{"CHAR"}, ColumnDefinitions: def}
		if len(def) == 1 && def[0] == "char(0)" {
			require.ErrorContains(t, check(table, 0), "缺少目标列元数据")
		} else {
			require.NoError(t, check(table, 0))
		}
	}
}
