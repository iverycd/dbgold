package datamigrate

import (
	"context"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGMySQLInferredNumericMigration(t *testing.T) {
	nines21 := strings.Repeat("9", 21)
	for _, tc := range []struct {
		name, content, defaultSQL, wantType string
		rows, wantRows                      [][]any
	}{
		{"weights", "both", "", "DECIMAL(26,6)", [][]any{{[]byte("0.12")}, {"0.123456"}, {nil}}, [][]any{{"0.120000"}, {"0.123456"}, {nil}}},
		{"seventh place", "both", "", "DECIMAL(27,7)", [][]any{{"-1.23456780"}}, [][]any{{"-1.2345678"}}},
		{"different rows set the maxima", "both", "", "DECIMAL(27,6)", [][]any{{nines21}, {"0.123456"}}, [][]any{{nines21 + ".000000"}, {"0.123456"}}},
		{"reduce reserved places at precision limit", "both", "", "DECIMAL(65,1)", [][]any{{strings.Repeat("9", 64)}, {"0.1"}}, [][]any{{strings.Repeat("9", 64) + ".0"}, {"0.1"}}},
		{"signed int boundaries", "both", "", "INT", [][]any{{"-2147483648.00"}, {"2147483647"}}, [][]any{{int64(-2147483648)}, {int64(2147483647)}}},
		{"large integer", "both", "", "BIGINT", [][]any{{"-2147483649"}}, [][]any{{int64(-2147483649)}}},
		{"past signed bigint", "both", "", "DECIMAL(19,0)", [][]any{{"9223372036854775808"}}, [][]any{{"9223372036854775808"}}},
		{"empty", "schema_only", "", "INT", nil, nil},
		{"only nulls", "both", "NULL", "INT", [][]any{{nil}}, [][]any{{nil}}},
		{"empty with numeric default", "schema_only", "('-1.23e-5'::numeric)", "DECIMAL(27,7) DEFAULT -0.0000123", nil, nil},
		{"schema scan and default", "schema_only", "'0.12'::numeric", "DECIMAL(27,6) DEFAULT 0.120000", [][]any{{nines21}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			r := numericReader(tc.rows)
			c := &r.snapshot.Tables[0].Info.Columns[0]
			c.Precision, c.Scale = 0, 0
			if tc.defaultSQL != "" {
				c.Default = &tc.defaultSQL
			}
			original := *c
			w := &pgExistingNumericWriter{pgPlanWriter: pgPlanWriter{db: db}}
			m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: tc.content, PageSize: 1})
			expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
			expectPGTextRecheck(mock)
			report := m.Run(t.Context())
			require.False(t, report.HasFailures(), "%+v", report)
			require.Equal(t, 1, report.Tables.Success)
			require.Equal(t, 1, w.mutations)
			require.EqualValues(t, len(tc.rows), report.Preflight.RowsChecked)
			require.Contains(t, dialect.JoinSQL(report.Preflight.Objects[0].Statements), "`id` "+tc.wantType)
			require.Equal(t, tc.wantRows, w.rows)
			if tc.name == "empty" || tc.name == "only nulls" {
				require.Contains(t, report.Preflight.Issues[0].Reason, "没有非空数据")
			}
			require.Equal(t, original, *c)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

type pgProjectedNumericReader struct {
	pgPlanReader
	values map[string][][]any
	scans  map[string][][]string
}

func (r *pgProjectedNumericReader) StreamPGMySQLNumericRows(_ context.Context, table string, columns []string, _ int, consume func([]string, []string, [][]any) error) error {
	r.scans[table] = append(r.scans[table], slices.Clone(columns))
	return consume(columns, nil, r.values[table])
}

func TestPGMySQLInferredNumericSelectionAndFKs(t *testing.T) {
	const grant = "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'"
	parent := pgPartialTable("Parent", "numeric")
	parent.Info.Columns[0].IsNullable = false
	parent.Indexes = []source.IndexInfo{{TableName: "Parent", IndexName: "pk", Columns: []string{"id"}, IsUnique: true, IsPrimary: true, Method: "btree"}}
	child := pgPartialTable("Child", "numeric")
	child.ForeignKeys = []source.FKInfo{{TableName: "Child", ConstraintName: "fk", RefSchema: "public", RefTable: "Parent", Columns: []string{"id"}, RefColumns: []string{"id"}}}
	child.Info.Columns = append(child.Info.Columns, source.ColumnInfo{Name: "n", DataType: "numeric", IsNullable: true}, source.ColumnInfo{Name: "notes", DataType: "text", IsNullable: true})
	read := &pgProjectedNumericReader{
		pgPlanReader: pgPlanReader{snapshot: &source.PGSnapshot{Profile: source.PGProfile{Schema: "public"}, Tables: []source.PGTable{child, parent, pgPartialTable("Excluded", "numeric"), pgPartialTable("Wide", "numeric"), pgPartialTable("Invalid", "numeric"), pgPartialTable("Deep", "numeric")}}},
		scans:        map[string][][]string{},
		values:       map[string][][]any{"Parent": {{"0.1234567"}}, "Child": {{"1", "4.2"}}, "Wide": {{strings.Repeat("1", 64)}, {"0.01"}}, "Invalid": {{"NaN"}}, "Deep": {{"1e-31"}}},
	}
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := &pgPartialWriter{pgPlanWriter: pgPlanWriter{db: db}}
	m := NewMigrator(read, w, &Job{LogCh: make(chan string, 256)}, Config{Mode: "exclude", Filter: "Excluded", Content: "schema_only"})
	expectTarget := func() {
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
		mock.ExpectQuery(`SELECT TABLE_SCHEMA,TABLE_NAME,TABLE_TYPE,ENGINE`).WillReturnRows(sqlmock.NewRows([]string{"schema", "name", "kind", "engine"}))
		mock.ExpectQuery(`SELECT TABLE_NAME,CONSTRAINT_NAME FROM information_schema.TABLE_CONSTRAINTS`).WillReturnRows(sqlmock.NewRows([]string{"table", "name"}))
		mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow(grant))
	}
	expectTarget()
	preview := m.PreflightPGMySQL(t.Context())
	require.True(t, preview.Ready, "%+v", preview.Issues)
	require.Empty(t, read.scans)
	require.Zero(t, preview.RowsChecked)
	expectTarget()
	expectPGTextRecheck(mock)
	report := m.Run(t.Context())
	require.Equal(t, 2, report.Tables.Success, "%+v", report.Preflight.Issues)
	require.Equal(t, 3, report.Tables.Failed)
	require.Equal(t, 1, report.Constraints.Success)
	require.Equal(t, [][]string{{"id", "n"}}, read.scans["Child"])
	require.Equal(t, [][]string{{"id"}}, read.scans["Parent"])
	require.NotContains(t, read.scans, "Excluded")
	require.True(t, slices.ContainsFunc(report.Preflight.Issues, func(issue CompatibilityIssue) bool {
		return issue.Object == tableRef("Child") && strings.Contains(issue.Reason, "外键两端的共同范围使用 DECIMAL(27,7)")
	}))
	ddl := strings.Join(w.calls, "\n")
	require.Equal(t, 2, strings.Count(ddl, "`id` DECIMAL(27,7)"))
	require.Contains(t, ddl, "`n` DECIMAL(26,6)")
	for _, table := range []string{"Wide", "Invalid", "Deep"} {
		require.NotContains(t, ddl, "`"+table+"`")
		require.ErrorContains(t, report.Preflight.blocked[tableRef(table)], "列 id")
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
