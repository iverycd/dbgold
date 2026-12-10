package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"

	"github.com/stretchr/testify/require"
)

func TestPGMySQLInferredNumericSplitIntegration(t *testing.T) {
	ctx, pg, my, name, r, w := pgMySQLTableTypeFixture(t)
	src, dst := source.QuotePGIdent(name)+".", "`"+name+"`."
	for _, stmt := range []string{
		"CREATE TABLE " + src + "parent (id NUMERIC PRIMARY KEY)",
		"CREATE TABLE " + src + "child (id DECIMAL REFERENCES " + src + "parent(id), anchor NUMERIC(27,7) REFERENCES " + src + "parent(id))",
		"INSERT INTO " + src + "parent VALUES (1),(0.1234567)",
		"INSERT INTO " + src + "child VALUES (1,1)",
		"CREATE TABLE " + src + "weights (bucket INT NOT NULL, weight NUMERIC DEFAULT 0.12, counter DECIMAL) PARTITION BY RANGE (bucket)",
		"CREATE TABLE " + src + "low PARTITION OF " + src + "weights FOR VALUES FROM (MINVALUE) TO (10)",
		"CREATE TABLE " + src + "high PARTITION OF " + src + "weights FOR VALUES FROM (10) TO (MAXVALUE)",
		"INSERT INTO " + src + "weights VALUES (1,DEFAULT,2147483648),(11,0.123456,-2147483649)",
	} {
		_, err := pg.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	job := &Job{LogCh: make(chan string, 2048)}
	cfg := Config{Mode: "all", Content: "schema_only", TargetSchema: name, PageSize: 1, ValidateData: true, CaptureRepair: true}
	preview := NewMigrator(r, w, job, cfg).PreflightPGMySQL(ctx)
	require.True(t, preview.Ready, "%+v", preview.Issues)
	require.Zero(t, preview.RowsChecked)
	schema := NewMigrator(r, w, job, cfg).Run(ctx)
	require.False(t, schema.HasFailures(), "tables=%+v preflight=%+v", schema.Tables, schema.Preflight.Issues)
	require.Equal(t, 3, schema.Tables.Success)
	require.EqualValues(t, 5, schema.Preflight.RowsChecked)
	require.Equal(t, 2, schema.Constraints.Success)
	require.NotNil(t, schema.RepairManifest)
	foundWeights := false
	for _, obj := range schema.RepairManifest.Objects {
		if obj.Kind == "table" && obj.SourceTable == "weights" {
			foundWeights = true
			require.Equal(t, "DECIMAL(26,6)", obj.Columns[1].DataType)
			require.Equal(t, "BIGINT", obj.Columns[2].DataType)
			require.Zero(t, obj.SourceColumns[1].Precision)
			require.NotNil(t, obj.PartitionPlan)
			require.Contains(t, obj.DDL, "`weight` DECIMAL(26,6)")
		}
	}
	require.True(t, foundWeights)
	for _, col := range []struct{ table, column, typ string }{
		{"parent", "id", "decimal(27,7)"}, {"child", "id", "decimal(27,7)"},
		{"weights", "weight", "decimal(26,6)"}, {"weights", "counter", "bigint"},
	} {
		var actual string
		require.NoError(t, my.QueryRowContext(ctx, "SELECT COLUMN_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND COLUMN_NAME=?", name, col.table, col.column).Scan(&actual))
		require.Equal(t, col.typ, normalizedMySQLType(actual))
	}
	var count int
	require.NoError(t, my.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+dst+"weights").Scan(&count))
	require.Zero(t, count)
	// A later data-only job copies stored values using the existing target columns.
	_, err := pg.ExecContext(ctx, "ALTER TABLE "+src+"weights ALTER COLUMN weight SET DEFAULT 'NaN'::numeric")
	require.NoError(t, err)
	cfg.Content = "data_only"
	report := NewMigrator(r, w, job, cfg).Run(ctx)
	require.False(t, report.HasFailures(), "preflight=%+v data=%+v validation=%+v", report.Preflight.Issues, report.Data, report.DataValidation)
	require.Equal(t, 3, report.Data.Success)
	require.Equal(t, validation.StatusPassed, report.DataValidation.Status)
	require.Len(t, report.RowCounts, 3)
	require.Contains(t, report.RowCounts, TableRowCount{Table: "weights", Src: 2, Dst: 2, Match: true})
	var weights, counters string
	require.NoError(t, my.QueryRowContext(ctx, "SELECT GROUP_CONCAT(weight ORDER BY bucket),GROUP_CONCAT(counter ORDER BY bucket) FROM "+dst+"weights").Scan(&weights, &counters))
	require.Equal(t, "0.120000,0.123456", weights)
	require.Equal(t, "2147483648,-2147483649", counters)
}

func TestPGMySQLInferredNumericPartitionKeyIntegration(t *testing.T) {
	ctx, pg, my, name, r, w := pgMySQLTableTypeFixture(t)
	src, dst := source.QuotePGIdent(name)+".", "`"+name+"`."
	for _, tc := range []struct{ table, value, bound string }{
		{"fractional_key", "0.12", "10"}, {"narrow_key", "1", "2147483649"}, {"big_key", "2147483648", "2147483649"},
		{"bad_default", "1", "10"},
	} {
		for _, sql := range []string{
			"CREATE TABLE " + src + tc.table + " (k NUMERIC NOT NULL) PARTITION BY RANGE (k)",
			"CREATE TABLE " + src + tc.table + "_low PARTITION OF " + src + tc.table + " FOR VALUES FROM (MINVALUE) TO (" + tc.bound + ")",
			"INSERT INTO " + src + tc.table + " VALUES (" + tc.value + ")",
		} {
			_, err := pg.ExecContext(ctx, sql)
			require.NoError(t, err)
		}
		_, err := my.ExecContext(ctx, "CREATE TABLE "+dst+tc.table+" (k INT)")
		require.NoError(t, err)
		_, err = my.ExecContext(ctx, "INSERT INTO "+dst+tc.table+" VALUES (17)")
		require.NoError(t, err)
	}
	_, err := pg.ExecContext(ctx, "ALTER TABLE "+src+"bad_default ALTER COLUMN k SET DEFAULT 0.12")
	require.NoError(t, err)
	cfg := Config{Mode: "include", Filter: "fractional_key,narrow_key,big_key,bad_default", Content: "both", TargetSchema: name,
		PGMySQLNumericOverrides: []PGMySQLNumericOverride{{Table: "bad_default", Column: "k", Type: "int"}}}
	report := NewMigrator(r, w, &Job{LogCh: make(chan string, 512)}, cfg).Run(ctx)
	require.Equal(t, 1, report.Tables.Success, "%+v", report.Preflight.Issues)
	require.Equal(t, 3, report.Tables.Failed)
	require.ErrorContains(t, report.Preflight.blocked[tableRef("fractional_key")], "DECIMAL(26,6)")
	require.ErrorContains(t, report.Preflight.blocked[tableRef("narrow_key")], "边界")
	for table, want := range map[string]int64{"fractional_key": 17, "narrow_key": 17, "bad_default": 17, "big_key": 2147483648} {
		var got int64
		require.NoError(t, my.QueryRowContext(ctx, "SELECT k FROM "+dst+table).Scan(&got))
		require.Equal(t, want, got)
	}
}

func TestPGMySQLNumericIntegerIntegration57(t *testing.T) {
	srcDSN, dstDSN := os.Getenv("DBGOLD_PGMYSQL_SOURCE_DSN"), os.Getenv("DBGOLD_PGMYSQL_TARGET_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("set PG and MySQL DSNs for disposable numeric fixtures")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pg, err := sql.Open("postgres", srcDSN)
	require.NoError(t, err)
	defer pg.Close()
	my, err := sql.Open("mysql", dstDSN)
	require.NoError(t, err)
	defer my.Close()
	var version string
	require.NoError(t, my.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version))
	if len(version) < 4 || version[:4] != "5.7." {
		t.Skip("numeric fixture verifies MySQL 5.7")
	}
	ns := fmt.Sprintf("dbgold_numeric_%d", time.Now().UnixNano())
	pgTable := func(table string) string { return `"` + ns + `"."` + table + `"` }
	myTable := func(table string) string { return "`" + ns + "`.`" + table + "`" }
	exec := func(db *sql.DB, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err)
	}
	exec(pg, `CREATE SCHEMA "`+ns+`"`)
	defer pg.ExecContext(context.Background(), `DROP SCHEMA "`+ns+`" CASCADE`)
	exec(my, "CREATE DATABASE `"+ns+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
	defer my.ExecContext(context.Background(), "DROP DATABASE `"+ns+"`")
	exec(pg, `CREATE TABLE `+pgTable("fitting")+` (
		id int PRIMARY KEY, small_dec numeric(9,0), p18 numeric(18,0),
		p19 numeric(19,0) DEFAULT 9223372036854775807, p20 decimal(20,0),
		row_id numeric, automatic_id decimal, weight numeric(10,2))`)
	exec(pg, `INSERT INTO `+pgTable("fitting")+` VALUES
		(1,999999999,999999999999999999,9223372036854775807,-9223372036854775808,7.00,-2147483648,0.25)`)
	exec(pg, `CREATE TABLE `+pgTable("overflowed")+` (id numeric(20,0))`)
	exec(pg, `INSERT INTO `+pgTable("overflowed")+` VALUES (1),(9223372036854775808)`)
	exec(pg, `CREATE TABLE `+pgTable("int_overflow")+` (id numeric)`)
	exec(pg, `INSERT INTO `+pgTable("int_overflow")+` VALUES (1),(2147483648)`)
	exec(pg, `CREATE TABLE `+pgTable("fractional")+` (id numeric)`)
	exec(pg, `INSERT INTO `+pgTable("fractional")+` VALUES (0.12),(0.123456)`)
	exec(my, `CREATE TABLE `+myTable("not_finite")+` (id DECIMAL(65,2)) ENGINE=InnoDB ROW_FORMAT=DYNAMIC`)
	exec(my, `INSERT INTO `+myTable("not_finite")+` VALUES (0.75)`)
	exec(pg, `CREATE TABLE `+pgTable("not_finite")+` (id numeric)`)
	exec(pg, `INSERT INTO `+pgTable("not_finite")+` VALUES (1),('NaN')`)
	exec(pg, `CREATE TABLE `+pgTable("legacy")+` (id numeric(19,0))`)
	exec(pg, `INSERT INTO `+pgTable("legacy")+` VALUES (9223372036854775808)`)
	exec(my, `CREATE TABLE `+myTable("legacy")+` (id DECIMAL(19,0)) ENGINE=InnoDB ROW_FORMAT=DYNAMIC`)
	r, err := source.NewPostgresProductForMySQL("postgres", "postgres", srcDSN, ns, source.ConnPoolConfig{})
	require.NoError(t, err)
	defer r.Close()
	w, err := target.NewMySQL(dstDSN, ns, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	cfg := Config{Mode: "include", Filter: "fitting,overflowed,int_overflow,fractional,not_finite", Content: "both", TargetSchema: ns, PageSize: 1, ValidateData: true,
		PGMySQLNumericOverrides: []PGMySQLNumericOverride{
			{Table: "fitting", Column: "row_id", Type: "int"},
			{Table: "fitting", Column: "weight", Type: "decimal", Precision: 65, Scale: 2},
		}}
	job := &Job{LogCh: make(chan string, 256)}
	t.Cleanup(func() {
		if t.Failed() {
			for len(job.LogCh) > 0 {
				t.Log(<-job.LogCh)
			}
		}
	})
	m := NewMigrator(r, w, job, cfg)
	structure := m.PreflightPGMySQL(ctx)
	require.True(t, structure.Ready, "%+v", structure.Issues)
	require.Zero(t, structure.RowsChecked)
	report := m.Run(ctx)
	require.True(t, report.HasFailures())
	require.Equal(t, 3, report.Tables.Success, "%+v", report.Preflight.Issues)
	require.Equal(t, 3, report.Data.Success, "%+v", report)
	require.Equal(t, int64(9), report.Preflight.RowsChecked)
	reasons := make(map[string]string)
	for _, item := range report.Tables.Items {
		reasons[item.Name] = item.Error
	}
	require.Len(t, reasons, 2)
	require.Contains(t, reasons["overflowed"], "BIGINT")
	require.Contains(t, reasons["not_finite"], "非有限")
	var count int
	require.NoError(t, my.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME='overflowed'`, ns).Scan(&count))
	require.Zero(t, count)
	var unchanged string
	require.NoError(t, my.QueryRowContext(ctx, `SELECT id FROM `+myTable("not_finite")).Scan(&unchanged))
	require.Equal(t, "0.75", unchanged)
	var actualType, values string
	require.NoError(t, my.QueryRowContext(ctx, `SELECT COLUMN_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME='fractional' AND COLUMN_NAME='id'`, ns).Scan(&actualType))
	require.Equal(t, "decimal(26,6)", actualType)
	require.NoError(t, my.QueryRowContext(ctx, `SELECT GROUP_CONCAT(id ORDER BY id) FROM `+myTable("fractional")).Scan(&values))
	require.Equal(t, "0.120000,0.123456", values)
	require.NoError(t, my.QueryRowContext(ctx, `SELECT DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME='int_overflow' AND COLUMN_NAME='id'`, ns).Scan(&actualType))
	require.Equal(t, "bigint", actualType)
	for name, want := range map[string]string{"small_dec": "int", "p18": "bigint", "p19": "bigint", "p20": "bigint", "row_id": "int", "automatic_id": "int", "weight": "decimal"} {
		var got string
		require.NoError(t, my.QueryRowContext(ctx, `SELECT DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME='fitting' AND COLUMN_NAME=?`, ns, name).Scan(&got))
		require.Equal(t, want, got, name)
	}
	var lo, hi, id, automaticID int64
	var weight string
	require.NoError(t, my.QueryRowContext(ctx, `SELECT p20,p19,row_id,automatic_id,weight FROM `+myTable("fitting")).Scan(&lo, &hi, &id, &automaticID, &weight))
	require.Equal(t, int64(-9223372036854775808), lo)
	require.Equal(t, int64(9223372036854775807), hi)
	require.Equal(t, int64(7), id)
	require.Equal(t, int64(-2147483648), automaticID)
	require.Equal(t, "0.25", weight)

	legacy := NewMigrator(r, w, &Job{LogCh: make(chan string, 256)}, Config{Mode: "include", Filter: "legacy", Content: "data_only", TargetSchema: ns})
	legacyReport := legacy.Run(ctx)
	require.False(t, legacyReport.HasFailures(), "%+v", legacyReport)
	require.Equal(t, 1, legacyReport.Data.Success)
	var preserved string
	require.NoError(t, my.QueryRowContext(ctx, `SELECT id FROM `+myTable("legacy")).Scan(&preserved))
	require.Equal(t, "9223372036854775808", preserved)

	exec(pg, `CREATE VIEW `+pgTable("fitting_view")+` AS SELECT row_id,weight FROM `+pgTable("fitting"))
	viewConfig := Config{Mode: "all", Content: "schema_only", TargetSchema: ns, ViewNames: []string{"fitting_view"}, PGMySQLNumericOverrides: cfg.PGMySQLNumericOverrides}
	views := NewMigrator(r, w, &Job{LogCh: make(chan string, 256)}, viewConfig)
	viewReport := views.PreflightPGMySQL(ctx)
	require.True(t, viewReport.Ready && viewReport.CanStart, "%+v", viewReport.Issues)
	viewConfig.PGMySQLNumericOverrides = []PGMySQLNumericOverride{{Table: "legacy", Column: "id", Type: "bigint"}}
	unrelated := NewMigrator(r, w, &Job{LogCh: make(chan string, 256)}, viewConfig)
	require.False(t, unrelated.PreflightPGMySQL(ctx).CanStart)

	// A historical job can still recover a previously confirmed DECIMAL
	// mapping for an unconstrained column.
	exec(pg, `DROP VIEW `+pgTable("fitting_view"))
	exec(pg, `ALTER TABLE `+pgTable("fitting")+` ALTER COLUMN weight TYPE numeric`)
	info, err := r.GetTableDDLInfo(ctx, "fitting")
	require.NoError(t, err)
	obj := repair.Object{ID: "fitting-table", Kind: "table", SourceTable: "fitting", Table: "fitting", SourceColumns: info.Columns, DataStatus: "failed"}
	preview, err := PreviewRecovery(ctx, r, w, cfg, obj, nil, nil)
	require.NoError(t, err)
	require.Equal(t, info.Columns, preview.SourceColumns)
	result, err := RunRecovery(ctx, r, w, cfg, preview, true, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.CommittedRows)

	exec(pg, `INSERT INTO `+pgTable("fitting")+` (id,row_id,weight) VALUES (2,2147483648,0.12)`)
	preview, err = PreviewRecovery(ctx, r, w, cfg, obj, nil, nil)
	require.NoError(t, err)
	result, err = RunRecovery(ctx, r, w, cfg, preview, true, nil)
	require.ErrorContains(t, err, "列 row_id")
	require.ErrorContains(t, err, "INT 范围")
	require.Zero(t, result.CommittedRows)
	require.NoError(t, my.QueryRowContext(ctx, `SELECT row_id FROM `+myTable("fitting")).Scan(&id))
	require.Equal(t, int64(7), id)
}
