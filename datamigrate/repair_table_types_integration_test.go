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

func pgMySQLTableTypeFixture(t *testing.T) (context.Context, *sql.DB, *sql.DB, string, *source.PostgresReader, *target.MySQLWriter) {
	t.Helper()
	srcDSN, dstDSN := os.Getenv("DBGOLD_PGMYSQL_SOURCE_DSN"), os.Getenv("DBGOLD_PGMYSQL_TARGET_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("set PG and MySQL DSNs for disposable table repair fixtures")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	pg, err := sql.Open("postgres", srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	my, err := sql.Open("mysql", dstDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = my.Close() })
	name := fmt.Sprintf("dbgold_type_repair_%d", time.Now().UnixNano())
	pgSchema, myDatabase := `"`+name+`"`, "`"+name+"`"
	_, err = pg.ExecContext(ctx, "CREATE SCHEMA "+pgSchema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pg.ExecContext(context.Background(), "DROP SCHEMA "+pgSchema+" CASCADE") })
	_, err = my.ExecContext(ctx, "CREATE DATABASE "+myDatabase+" CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = my.ExecContext(context.Background(), "DROP DATABASE "+myDatabase) })
	r, err := source.NewPostgresProductForMySQL("postgres", "postgres", srcDSN, name, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	w, err := target.NewMySQL(dstDSN, name, target.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	return ctx, pg, my, name, r, w
}

func TestPGMySQLTableTypeRepairIntegration(t *testing.T) {
	ctx, pg, my, name, r, w := pgMySQLTableTypeFixture(t)
	const table = "mt_task_design"
	pgTable, myTable := `"`+name+`"."`+table+`"`, "`"+name+"`.`"+table+"`"
	_, err := pg.ExecContext(ctx, "CREATE TABLE "+pgTable+" (id INT PRIMARY KEY, referenceweight NUMERIC NOT NULL)")
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, "INSERT INTO "+pgTable+" VALUES (1, 1.25)")
	require.NoError(t, err)
	cfg := Config{Mode: "include", Filter: table, Content: "both", TargetSchema: name, CaptureRepair: true, PageSize: 1,
		PGMySQLNumericOverrides: []PGMySQLNumericOverride{{Table: table, Column: "referenceweight", Type: "INT"}}}
	job := &Job{LogCh: make(chan string, 256)}
	t.Cleanup(func() {
		if t.Failed() {
			for len(job.LogCh) > 0 {
				t.Log(<-job.LogCh)
			}
		}
	})
	report := NewMigrator(r, w, job, cfg).Run(ctx)
	require.Len(t, report.Tables.Items, 1, "%+v", report.Preflight)
	failure := report.Tables.Items[0]
	require.Equal(t, "preflight", failure.Stage)
	require.Empty(t, failure.DDL)
	require.Contains(t, failure.Error, "不能将含小数的 NUMERIC 写入 INT")
	require.NotNil(t, report.RepairManifest)
	var obj repair.Object
	for _, candidate := range report.RepairManifest.Objects {
		if candidate.Kind == "table" && candidate.TargetName == table {
			obj = candidate
			break
		}
	}
	require.NotEmpty(t, obj.ID)
	require.Equal(t, failure.Error, obj.OriginalError)
	require.NoError(t, target.CheckRepairTableAbsent(ctx, w, obj))
	cfg.CaptureRepair = false
	_, inventory, err := PreviewRepairTableTypes(ctx, r, w, cfg, obj, nil, nil)
	require.NoError(t, err)
	require.Len(t, inventory, 2)
	require.Equal(t, "referenceweight", inventory[1].SourceName)
	require.Equal(t, "INT", inventory[1].TargetType)
	_, _, err = PreviewRepairTableTypes(ctx, r, w, cfg, obj, nil, map[string]string{"referenceweight": "DECIMAL(18,1)"})
	require.ErrorContains(t, err, "小数精度损失")
	plan, _, err := PreviewRepairTableTypes(ctx, r, w, cfg, obj, nil, map[string]string{"referenceweight": "DECIMAL(18,4)"})
	require.NoError(t, err)
	require.NotNil(t, plan.TableTypePlan)
	require.Equal(t, failure.Error, plan.OriginalError)
	require.Len(t, plan.Units, 1)
	require.Contains(t, plan.Units[0].SQL, "`referenceweight` DECIMAL(18,4) NOT NULL")
	require.NotContains(t, plan.Units[0].SQL, "DROP TABLE")
	require.NoError(t, target.CheckRepairTableAbsent(ctx, w, plan), "preview leaves the target untouched")
	plan.Status, plan.RequiresReview, plan.DiagnosticOnly = "draft", false, false
	units, err := target.ExecuteRepair(ctx, w, plan, plan.Units, nil)
	require.NoError(t, err)
	require.Equal(t, "succeeded", units[0].Status)
	plan.Units = units
	require.NoError(t, target.VerifyRepairTableTypes(ctx, w, plan))
	require.ErrorContains(t, target.CheckRepairTableAbsent(ctx, w, plan), "已存在")
	preview, err := PreviewRecovery(ctx, r, w, cfg, plan, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), preview.SourceRows)
	require.Zero(t, preview.TargetRows)
	result, err := RunRecovery(ctx, r, w, cfg, preview, false, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.CommittedRows)
	var value string
	require.NoError(t, my.QueryRowContext(ctx, "SELECT referenceweight FROM "+myTable+" WHERE id=1").Scan(&value))
	require.Equal(t, "1.2500", value)
}

func TestPGMySQLExistingTableAlterRecoveryIntegration(t *testing.T) {
	ctx, pg, my, name, r, w := pgMySQLTableTypeFixture(t)
	const table = "mt_task_design"
	pgTable, myTable := `"`+name+`"."`+table+`"`, "`"+name+"`.`"+table+"`"
	_, err := pg.ExecContext(ctx, "CREATE TABLE "+pgTable+" (id INT PRIMARY KEY, referenceweight NUMERIC NOT NULL)")
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, "INSERT INTO "+pgTable+" VALUES (1, 1.25)")
	require.NoError(t, err)
	cfg := Config{Mode: "include", Filter: table, Content: "both", TargetSchema: name, CaptureRepair: true, PageSize: 1,
		PGMySQLNumericOverrides: []PGMySQLNumericOverride{{Table: table, Column: "referenceweight", Type: "INT"}}}
	job := &Job{LogCh: make(chan string, 256)}
	report := NewMigrator(r, w, job, cfg).Run(ctx)
	require.Len(t, report.Tables.Items, 1)
	require.Equal(t, "preflight", report.Tables.Items[0].Stage)
	require.Empty(t, report.Tables.Items[0].DDL)
	require.NotNil(t, report.RepairManifest)
	var obj repair.Object
	for _, candidate := range report.RepairManifest.Objects {
		if candidate.Kind == "table" && candidate.TargetName == table {
			obj = candidate
			break
		}
	}
	require.NotEmpty(t, obj.ID)
	require.Contains(t, obj.OriginalError, "不能将含小数的 NUMERIC 写入 INT")
	cfg.CaptureRepair = false
	create := "CREATE TABLE " + myTable + " (id INT PRIMARY KEY, referenceweight INT NOT NULL DEFAULT 7 COMMENT 'existing weight') ENGINE=InnoDB ROW_FORMAT=DYNAMIC"
	_, err = my.ExecContext(ctx, create)
	require.NoError(t, err)
	_, err = my.ExecContext(ctx, "INSERT INTO "+myTable+" VALUES (1, 1)")
	require.NoError(t, err)
	types := map[string]string{"referenceweight": "DECIMAL(20,6)"}
	plan, units, err := target.PlanRepairTableAlter(ctx, w, obj, types)
	require.NoError(t, err)
	require.Len(t, units, 1)
	require.Contains(t, units[0].SQL, "ALTER TABLE "+myTable)
	require.Contains(t, units[0].SQL, "`referenceweight` DECIMAL(20,6)")
	require.NotContains(t, units[0].SQL, "DROP ")
	plan.Status, plan.Units = "draft", units
	obj.TableAlterPlan = plan
	before, err := PreviewRecovery(ctx, r, w, cfg, obj, nil, nil)
	require.NoError(t, err)
	require.Nil(t, before.TableTypePlan, "a saved ALTER draft is not an applied type")
	completed, err := target.ExecuteRepairTableAlter(ctx, w, obj, units, nil)
	require.NoError(t, err)
	require.Equal(t, "succeeded", completed[0].Status)
	var value, columnType, defaultValue, comment, nullable string
	require.NoError(t, my.QueryRowContext(ctx, "SELECT referenceweight FROM "+myTable+" WHERE id=1").Scan(&value))
	require.Equal(t, "1.000000", value, "ALTER preserves existing rows")
	require.NoError(t, my.QueryRowContext(ctx, `SELECT COLUMN_TYPE,COLUMN_DEFAULT,COLUMN_COMMENT,IS_NULLABLE
FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? AND COLUMN_NAME='referenceweight'`, name, table).Scan(&columnType, &defaultValue, &comment, &nullable))
	require.Equal(t, "decimal(20,6)", columnType)
	require.Contains(t, []string{"7", "7.000000"}, defaultValue)
	require.Equal(t, "existing weight", comment)
	require.Equal(t, "NO", nullable)
	obj.AppliedTargetColumnTypes = plan.ColumnTypes
	preview, err := PreviewRecovery(ctx, r, w, cfg, obj, nil, nil)
	require.NoError(t, err)
	require.True(t, preview.DataRequired)
	require.Equal(t, int64(1), preview.TargetRows)
	require.Equal(t, "DECIMAL(20,6)", preview.TableTypePlan.ColumnTypes["referenceweight"])
	_, err = RunRecovery(ctx, r, w, cfg, preview, false, nil)
	require.ErrorContains(t, err, "目标表非空")
	result, err := RunRecovery(ctx, r, w, cfg, preview, true, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.CommittedRows)
	require.NoError(t, my.QueryRowContext(ctx, "SELECT referenceweight FROM "+myTable+" WHERE id=1").Scan(&value))
	require.Equal(t, "1.250000", value)
}
