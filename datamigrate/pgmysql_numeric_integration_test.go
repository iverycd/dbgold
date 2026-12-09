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

	"github.com/stretchr/testify/require"
)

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
	exec(pg, `INSERT INTO `+pgTable("fractional")+` VALUES (1),(0.25)`)
	exec(my, `CREATE TABLE `+myTable("fractional")+` (id DECIMAL(65,2)) ENGINE=InnoDB ROW_FORMAT=DYNAMIC`)
	exec(my, `INSERT INTO `+myTable("fractional")+` VALUES (0.75)`)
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
	require.Equal(t, 1, report.Tables.Success, "%+v", report.Preflight.Issues)
	require.Equal(t, 1, report.Data.Success, "%+v", report)
	require.Equal(t, int64(9), report.Preflight.RowsChecked)
	reasons := make(map[string]string)
	for _, item := range report.Tables.Items {
		reasons[item.Name] = item.Error
	}
	require.Len(t, reasons, 4)
	require.Contains(t, reasons["overflowed"], "BIGINT")
	require.Contains(t, reasons["int_overflow"], "有符号 INT")
	require.Contains(t, reasons["fractional"], "含小数")
	require.Contains(t, reasons["not_finite"], "非有限")
	var count int
	require.NoError(t, my.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME IN ('overflowed','int_overflow','not_finite')`, ns).Scan(&count))
	require.Zero(t, count)
	var unchanged string
	require.NoError(t, my.QueryRowContext(ctx, `SELECT id FROM `+myTable("fractional")).Scan(&unchanged))
	require.Equal(t, "0.75", unchanged)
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
