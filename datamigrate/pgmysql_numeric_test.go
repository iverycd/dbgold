package datamigrate

import (
	"context"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type pgNumericReader struct {
	pgPlanReader
	pages int
}

func TestPGNumericIntegerMappingAndConversion(t *testing.T) {
	for _, tc := range []struct {
		precision, scale int64
		want             string
	}{
		{0, 0, "INT"},
		{9, 0, "INT"},
		{10, 0, "BIGINT"},
		{18, 0, "BIGINT"},
		{19, 0, "BIGINT"},
		{20, 0, "BIGINT"},
		{255, 0, "BIGINT"},
		{7, -2, "INT"},
		{8, -2, "BIGINT"},
		{10, 2, "DECIMAL(10,2)"},
	} {
		c := source.ColumnInfo{Name: "id", DataType: "decimal", Precision: tc.precision, Scale: tc.scale}
		if got, err := typemap.PGToMySQLChecked(c); err != nil || got != tc.want {
			t.Fatalf("decimal(%d,%d): %s, %v; want %s", tc.precision, tc.scale, got, err, tc.want)
		}
	}
	unbounded := source.ColumnInfo{Name: "id", DataType: "numeric", IsNullable: true}
	got, err := typemap.PGToMySQLChecked(unbounded)
	require.NoError(t, err)
	require.Equal(t, "INT", got)
	for _, tc := range []struct {
		value       string
		integerType string
		want        int64
		valid       bool
	}{
		{"7.00", "", 7, true},
		{"2147483647.00", "", 2147483647, true},
		{"-2147483648", "", -2147483648, true},
		{"2147483648", "", 0, false},
		{"-2147483649", "", 0, false},
		{"9223372036854775807", "BIGINT", 9223372036854775807, true},
		{"-9223372036854775808", "BIGINT", -9223372036854775808, true},
		{"9223372036854775808", "BIGINT", 0, false},
		{"-9223372036854775809", "BIGINT", 0, false},
		{"1e3", "BIGINT", 1000, true},
		{"1.01", "", 0, false},
		{"NaN", "", 0, false},
		{"Infinity", "", 0, false},
	} {
		c := unbounded
		c.PGMySQLNumericType = tc.integerType
		got, err := valueconv.PGMySQLValue(tc.value, c)
		if (err == nil) != tc.valid || tc.valid && got != tc.want {
			t.Fatalf("%s → %s: %v, %v (want %d, valid=%v)", tc.value, tc.integerType, got, err, tc.want, tc.valid)
		}
	}
}

func TestPGNumericIntegerBlocksLateInvalidValueBeforeAnyWrites(t *testing.T) {
	for _, tc := range []struct {
		name      string
		precision int64
		value     string
		reason    string
	}{
		{"bigint overflow", 20, "9223372036854775808", "有符号 BIGINT"},
		{"int overflow", 0, "2147483648", "有符号 INT"},
		{"fraction", 0, "1.25", "含小数"},
		{"non-finite", 0, "NaN", "非有限"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			r := numericReader([][]any{{"7.00"}, {tc.value}})
			r.snapshot.Tables[0].Info.Columns[0].Precision, r.snapshot.Tables[0].Info.Columns[0].Scale = tc.precision, 0
			w := &pgPlanWriter{db: db}
			cfg := Config{Mode: "all", Content: "both", PageSize: 1}
			if tc.precision == 0 {
				cfg.PGMySQLNumericOverrides = []PGMySQLNumericOverride{{Table: "MixedTable", Column: "id", Type: "INT"}}
			}
			m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, cfg)
			expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
			report := m.Run(context.Background())
			require.False(t, report.Preflight.Ready)
			require.False(t, report.Preflight.CanStart)
			require.Zero(t, w.mutations)
			require.Equal(t, 2, r.pages)
			require.EqualValues(t, 2, report.Preflight.RowsChecked)
			require.Len(t, report.Tables.Items, 1)
			require.Contains(t, report.Tables.Items[0].Error, "列 id")
			require.Contains(t, report.Tables.Items[0].Error, tc.reason)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

type pgExistingNumericWriter struct {
	pgPlanWriter
	rows [][]any
}

func (w *pgExistingNumericWriter) CopyData(_ context.Context, _ string, _, _ []string, rows [][]any) error {
	w.rows = append(w.rows, rows...)
	return nil
}

func (w *pgExistingNumericWriter) CountRows(context.Context, string) (int64, error) {
	return int64(len(w.rows)), nil
}

func TestPGNumericExistingDecimalDataOnly(t *testing.T) {
	const table = "MixedTable"
	maxValue := strings.Repeat("9", 24) + ".99"
	for _, tc := range []struct {
		name        string
		value       string
		nonempty    bool
		forceInt    bool
		recheckType string
		wantError   string
		wantChecks  int64
	}{
		{name: "exact", value: maxValue, recheckType: "decimal(26,2)", wantChecks: 2},
		{name: "scale loss", value: "1.001", wantError: "小数精度损失", wantChecks: 2},
		{name: "overflow", value: "1e24", wantError: "超出目标 DECIMAL(26,2) 范围", wantChecks: 2},
		{name: "target type drift", value: maxValue, recheckType: "decimal(26,1)", wantError: "DECIMAL 类型在预检后变化", wantChecks: 2},
		{name: "nonempty target", value: maxValue, nonempty: true, wantError: "要求空目标表"},
		{name: "explicit integer mapping", value: maxValue, forceInt: true, wantError: "名称、类型或顺序不匹配"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			r := numericReader([][]any{{"1.2"}, {tc.value}})
			sourceColumn := &r.snapshot.Tables[0].Info.Columns[0]
			sourceColumn.Precision, sourceColumn.Scale = 0, 0
			original := *sourceColumn
			w := &pgExistingNumericWriter{pgPlanWriter: pgPlanWriter{db: db}}
			cfg := Config{Mode: "include", Filter: table, Content: "data_only", PageSize: 1}
			if tc.forceInt {
				cfg.PGMySQLNumericOverrides = []PGMySQLNumericOverride{{Table: table, Column: "id", Type: "INT"}}
			}
			m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, cfg)
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WithArgs("target").
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			mock.ExpectQuery(`SELECT ENGINE,TABLE_TYPE`).WithArgs("target", table).
				WillReturnRows(sqlmock.NewRows([]string{"engine", "kind", "row_format"}).AddRow("InnoDB", "BASE TABLE", "Dynamic"))
			expectColumns := func(targetType string) {
				mock.ExpectQuery(`SELECT COLUMN_NAME,COLUMN_TYPE`).WithArgs("target", table).
					WillReturnRows(sqlmock.NewRows([]string{"name", "type", "nullable", "extra", "collation", "default", "generated"}).
						AddRow("id", targetType, "YES", "", nil, nil, nil))
			}
			expectColumns("decimal(26,2)")
			if !tc.forceInt {
				existingRows := sqlmock.NewRows([]string{"one"})
				if tc.nonempty {
					existingRows.AddRow(1)
				}
				mock.ExpectQuery(`SELECT 1 FROM .+ LIMIT 1`).WillReturnRows(existingRows)
			}
			if !tc.forceInt && !tc.nonempty {
				mock.ExpectQuery(`SELECT EVENT_OBJECT_TABLE,TRIGGER_NAME`).WithArgs("target", table).
					WillReturnRows(sqlmock.NewRows([]string{"table", "trigger"}))
				mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow("GRANT SELECT, INSERT ON *.* TO 'test'@'localhost'"))
			}
			if tc.recheckType != "" {
				expectPGTextRecheck(mock)
				expectColumns(tc.recheckType)
			}

			report := m.Run(t.Context())

			require.Equal(t, original, *sourceColumn)
			require.Equal(t, tc.wantChecks, report.Preflight.RowsChecked, "%+v", report.Preflight.Issues)
			require.Zero(t, w.mutations, "data-only migration must not execute table DDL")
			if tc.wantError != "" {
				require.False(t, report.Preflight.CanStart)
				require.ErrorContains(t, report.Preflight.blocked[tableRef(table)], tc.wantError)
				require.Empty(t, w.rows)
			} else {
				require.False(t, report.HasFailures(), "%+v", report.Preflight.Issues)
				require.Len(t, report.Preflight.Issues, 1)
				require.Contains(t, report.Preflight.Issues[0].Reason, "DECIMAL(26,2)")
				require.Equal(t, 1, report.Data.Success)
				require.Equal(t, [][]any{{"1.20"}, {maxValue}}, w.rows)
				require.Equal(t, []TableRowCount{{Table: table, Src: 2, Dst: 2, Match: true}}, report.RowCounts)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPGNumericUnboundedOverridesKeepOtherTablesRunnable(t *testing.T) {
	for _, tc := range []struct {
		typ              string
		precision, scale int64
		value, wantType  string
	}{
		{"int", 0, 0, "7", "INT"},
		{"bigint", 0, 0, "2147483648", "BIGINT"},
		{"decimal", 65, 2, "1.25", "DECIMAL(65,2)"},
		{"int", 0, 0, "0.25", ""},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			r := numericReader([][]any{{tc.value}})
			r.snapshot.Tables[0].Info.Columns[0].Precision, r.snapshot.Tables[0].Info.Columns[0].Scale = 0, 0
			r.snapshot.Tables = append(r.snapshot.Tables, pgPartialTable("Healthy", "int4"))
			w := &pgPartialWriter{pgPlanWriter: pgPlanWriter{db: db}}
			override := PGMySQLNumericOverride{Table: "MixedTable", Column: "id", Type: tc.typ, Precision: tc.precision, Scale: tc.scale}
			m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: "schema_only", PGMySQLNumericOverrides: []PGMySQLNumericOverride{override}})
			expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
			expectPGTextRecheck(mock)
			report := m.Run(context.Background())
			require.True(t, report.Preflight.CanStart)
			require.Equal(t, tc.wantType != "", report.Preflight.Ready)
			require.Equal(t, 1, r.pages)
			ddl := strings.Join(w.calls, "\n")
			require.Contains(t, ddl, "`Healthy`")
			if tc.wantType != "" {
				require.Equal(t, 2, report.Tables.Success)
				require.Contains(t, ddl, "CREATE TABLE `target`.`MixedTable` (\n  `id` "+tc.wantType)
			} else {
				require.Equal(t, 1, report.Tables.Success)
				require.Len(t, report.Tables.Items, 1)
				require.Equal(t, "MixedTable", report.Tables.Items[0].Name)
				require.Contains(t, report.Tables.Items[0].Error, "id")
				require.Contains(t, report.Tables.Items[0].Error, "INT")
				require.NotContains(t, ddl, "`MixedTable`")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPGNumericUnboundedValidatesDefaultsInSchemaOnlyMode(t *testing.T) {
	for _, tc := range []struct {
		value, columnDDL, error string
	}{
		{"7.00", "INT DEFAULT 7", ""},
		{"1.25", "DECIMAL(26,6) DEFAULT 1.250000", ""},
		{"2147483648", "BIGINT DEFAULT 2147483648", ""},
		{"'NaN'::numeric", "", "非有限"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			r := numericReader(nil)
			r.snapshot.Tables[0].Info.Columns[0].Precision, r.snapshot.Tables[0].Info.Columns[0].Scale = 0, 0
			r.snapshot.Tables[0].Info.Columns[0].Default = &tc.value
			m := NewMigrator(r, &pgPlanWriter{db: db}, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: "schema_only"})
			if tc.error == "" {
				expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
			} else {
				mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
			}
			plan := m.PreflightPGMySQL(context.Background())
			require.Zero(t, r.pages)
			require.Equal(t, tc.error == "", plan.Ready)
			if tc.error == "" {
				require.Contains(t, dialect.JoinSQL(plan.Objects[0].Statements), "`id` "+tc.columnDDL)
				require.Contains(t, plan.Issues[0].Reason, "待任务启动时推断")
			} else {
				require.ErrorContains(t, plan.blocked[tableRef("MixedTable")], tc.error)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func (r *pgNumericReader) DBType() string { return "vastbase" }
func (r *pgNumericReader) ReadPage(_ context.Context, _ string, _ []string, offset, limit int64) ([]string, []string, [][]any, error) {
	r.pages++
	if offset >= int64(len(r.rows)) {
		return []string{"id"}, nil, nil, nil
	}
	end := min(offset+limit, int64(len(r.rows)))
	return []string{"id"}, nil, r.rows[offset:end], nil
}

func numericReader(rows [][]any) *pgNumericReader {
	return &pgNumericReader{pgPlanReader: pgPlanReader{
		snapshot: &source.PGSnapshot{Profile: source.PGProfile{Product: "vastbase", Schema: "public"}, Tables: []source.PGTable{{
			Info: source.TableDDLInfo{TableName: "MixedTable", Columns: []source.ColumnInfo{{
				Name: "id", DataType: "numeric", Precision: 255, Scale: 10, IsNullable: true,
			}}},
		}}}, rows: rows,
	}}
}

func TestPGNumericNarrowingPreflight(t *testing.T) {
	maxValue := strings.Repeat("9", 55) + "." + strings.Repeat("9", 10)
	for _, content := range []string{"both", "schema_only"} {
		for _, tc := range []struct {
			name  string
			rows  [][]any
			ready bool
		}{
			{"exact_bounds", [][]any{{maxValue}, {"-" + maxValue}, {"0.0000000001"}, {nil}}, true},
			{"empty", nil, true},
			{"late_positive_overflow", [][]any{{"1"}, {"1e55"}}, false},
			{"late_negative_overflow", [][]any{{"1"}, {"-1e55"}}, false},
			{"fractional_loss", [][]any{{"1.00000000001"}}, false},
			{"non_finite", [][]any{{"NaN"}}, false},
		} {
			t.Run(content+"/"+tc.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				r := numericReader(tc.rows)
				w := &pgPlanWriter{db: db}
				m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: content, PageSize: 1})
				expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
				p := m.PreflightPGMySQL(context.Background())
				if !p.Ready || p.CheckScope != "structure" {
					t.Fatalf("ready=%v issues=%+v", p.Ready, p.Issues)
				}
				if r.snapshot.Tables[0].Info.Columns[0].Precision != 255 {
					t.Fatal("source metadata mutated")
				}
				if len(p.tables) != 1 || p.tables[0].Info.Columns[0].Precision != 65 {
					t.Fatal("missing target precision")
				}
				warning, ddl := false, false
				for _, issue := range p.Issues {
					if issue.Severity == "warning" && strings.Contains(issue.Reason, "numeric(255,10)") && strings.Contains(issue.Suggestion, "55 位整数") {
						warning = true
					}
				}
				for _, obj := range p.Objects {
					if strings.Contains(dialect.JoinSQL(obj.Statements), "`id` DECIMAL(65,10)") {
						ddl = true
					}
				}
				if !warning || !ddl {
					t.Fatalf("warning=%v ddl=%v", warning, ddl)
				}
				if p.RowsChecked != 0 || r.pages != 0 {
					t.Fatalf("structure preflight scanned rows: checked=%d pages=%d", p.RowsChecked, r.pages)
				}
				_, conversionErr := convertPGPage(p.tables[0], []string{"id"}, tc.rows)
				if (conversionErr == nil) != tc.ready {
					t.Fatalf("copy validation: %v", conversionErr)
				}
				if w.mutations != 0 {
					t.Fatal("preflight mutated target")
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestPGNumericStartupRechecksAndCopyRejectsOverflow(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := numericReader([][]any{{"1234.5678"}})
	w := &pgPlanWriter{db: db}
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: "both", PageSize: 1})
	expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
	p := m.PreflightPGMySQL(context.Background())
	if !p.Ready {
		t.Fatalf("issues=%+v", p.Issues)
	}
	converted, err := convertPGPage(p.tables[0], []string{"id"}, r.rows)
	if err != nil || converted[0][0] != "1234.5678000000" {
		t.Fatalf("converted=%v err=%v", converted, err)
	}
	r.rows = [][]any{{"1e55"}}
	if _, err := convertPGPage(p.tables[0], []string{"id"}, r.rows); err == nil || !strings.Contains(err.Error(), "MixedTable.id") || !strings.Contains(err.Error(), "DECIMAL(65,10)") {
		t.Fatalf("copy failed to reject overflow with column context: %v", err)
	}
	expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
	expectPGTextRecheck(mock)
	report := m.Run(context.Background())
	if !report.HasFailures() || !report.Preflight.Ready || w.mutations != 1 {
		t.Fatalf("unsafe run: %+v mutations=%d", report, w.mutations)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPGNumericDefaultUsesTargetPrecision(t *testing.T) {
	for _, raw := range []string{"0.1234567890", "1e55"} {
		t.Run(raw, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			r := numericReader(nil)
			r.snapshot.Tables[0].Info.Columns[0].Default = &raw
			m := NewMigrator(r, &pgPlanWriter{db: db}, &Job{LogCh: make(chan string, 128)}, Config{Mode: "all", Content: "schema_only"})
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
			if raw != "1e55" {
				mock.ExpectQuery(`SELECT TABLE_SCHEMA,TABLE_NAME,TABLE_TYPE,ENGINE`).WillReturnRows(sqlmock.NewRows([]string{"schema", "name", "kind", "engine"}))
				mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow("GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'"))
			}
			p := m.PreflightPGMySQL(context.Background())
			if p.Ready != (raw != "1e55") {
				t.Fatalf("issues=%+v", p.Issues)
			}
			if p.Ready && !strings.Contains(dialect.JoinSQL(p.Objects[0].Statements), "DEFAULT 0.1234567890") {
				t.Fatal("default lost precision")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
