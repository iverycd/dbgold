package datamigrate

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// Use dedicated test schemas. Each run owns only its uniquely named tables.
// GAUSS is A mode, GAUSSPG is PG mode, DM2 is COMPATIBLE_MODE=2.
func TestMySQLZeroCharIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_ZERO_MYSQL")
	if dsn == "" {
		t.Skip("requires disposable DBGOLD_ZERO_MYSQL and target DSNs")
	}
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	require.NotEmpty(t, cfg.DBName)
	my, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer my.Close()
	for _, tc := range []struct {
		env, product, driver, schema string
		preserves                    bool
	}{
		{"PG", "postgres", "postgres", "public", true},
		{"VASTBASE", "vastbase", "postgres", "public", true},
		{"HIGHGO", "highgo", "highgo", "public", true},
		{"GBASE", "gbase", "postgres", "public", true},
		{"SEABOX", "seabox", "postgres", "public", true},
		{"KINGBASE", "kingbase", "postgres", "public", true},
		{"GAUSSPG", "gaussdb", "opengauss", "public", true},
		{"GAUSS", "gaussdb", "opengauss", "public", false},
		{"DM", "dameng", "dm", "", true},
		{"DM2", "dameng", "dm", "", false},
		{"ORACLE", "oracle", "oracle", "DBGOLD_ZERO", false},
	} {
		t.Run(tc.env, func(t *testing.T) {
			dst := os.Getenv("DBGOLD_ZERO_" + tc.env)
			if dst == "" {
				t.Skip("requires DBGOLD_ZERO_" + tc.env)
			}
			db, err := sql.Open(tc.driver, dst)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })
			base := fmt.Sprintf("Z%X", time.Now().UnixNano())
			var w target.Writer
			var r *source.MySQLReader
			openReader := source.NewMySQL
			switch tc.product {
			case "dameng":
				tc.schema = base
				createDMScanSchema(t, db, tc.schema)
				openReader = source.NewMySQLForDameng
				w, err = target.NewDaMeng(dst, tc.schema, target.ConnPoolConfig{})
			case "oracle":
				openReader = source.NewMySQLForOracle
				w, err = target.NewOracle(dst, tc.schema, target.ConnPoolConfig{})
			case "gaussdb":
				w, err = target.NewGaussDB(dst, tc.schema, target.ConnPoolConfig{})
			case "highgo":
				w, err = target.NewHighGo(dst, tc.schema, target.ConnPoolConfig{})
			case "vastbase":
				w, err = target.NewVastbase(dst, tc.schema, target.ConnPoolConfig{})
			case "gbase":
				w, err = target.NewGBase(dst, tc.schema, target.ConnPoolConfig{})
			case "kingbase":
				w, err = target.NewKingbase(dst, tc.schema, target.ConnPoolConfig{})
			default:
				w, err = target.NewPostgresCompatible(dst, tc.schema, tc.product, target.ConnPoolConfig{})
			}
			require.NoError(t, err)
			defer w.Close()
			r, err = openReader(dsn, cfg.DBName, source.ConnPoolConfig{})
			require.NoError(t, err)
			defer r.Close()
			z, n := base+"Z", base+"N"
			qual := func(name string) string { return w.Dialect().QualifyTable(tc.schema, name) }
			for _, table := range []string{z, n} {
				t.Cleanup(func() { my.Exec("DROP TABLE IF EXISTS " + table); db.Exec("DROP TABLE " + qual(table)) })
			}
			contentFixtureExec(t, my, "CREATE TABLE "+z+" (ID INT PRIMARY KEY, C CHAR(0) NOT NULL DEFAULT '', V VARCHAR(0), S VARCHAR(8))")
			contentFixtureExec(t, my, "INSERT INTO "+z+" VALUES (1,'',NULL,' '),(2,'','','x')")
			contentFixtureExec(t, my, "CREATE TABLE "+n+" (ID INT PRIMARY KEY,V VARCHAR(0))")
			contentFixtureExec(t, my, "INSERT INTO "+n+" VALUES (1,NULL)")
			makeMigration := func(filter, content string) *Migrator {
				return NewMigrator(r, w, &Job{LogCh: make(chan string, 2048)}, Config{
					Mode: "include", Filter: filter, Content: content, TargetDBType: tc.product, TargetSchema: tc.schema,
					PageSize: 2, MaxParallel: 1, DamengWriteStrategy: "batch", ValidateData: true, CaptureRepair: true, OverwriteExisting: content != "data_only",
				})
			}
			if !tc.preserves {
				contentFixtureExec(t, db, "CREATE TABLE "+qual(z)+" (SENTINEL INT)")
				contentFixtureExec(t, db, "INSERT INTO "+qual(z)+" VALUES (73)")
			}
			m := makeMigration(z+","+n, "both")
			preview := m.PreflightPartitions(t.Context())
			require.True(t, preview.CanStart, "%+v", preview)
			require.Equal(t, tc.preserves, preview.Ready, "%+v", preview.Issues)
			report := m.Run(t.Context())
			logs := drainLogs(m.job)
			require.Equal(t, !tc.preserves, report.HasFailures(), "%v", logs)
			var count int
			require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM "+qual(n)+" WHERE \"V\" IS NULL").Scan(&count), "%v", logs)
			require.Equal(t, 1, count)
			if !tc.preserves {
				require.Equal(t, 1, report.Tables.Failed, "%v", logs)
				require.Equal(t, 1, report.Data.Success, "%v", logs)
				require.Contains(t, fmt.Sprint(report.Tables.Items), "DEFAULT ''")
				require.NoError(t, db.QueryRow("SELECT SENTINEL FROM "+qual(z)).Scan(&count))
				require.Equal(t, 73, count)
				require.True(t, makeMigration(n, "data_only").PreflightPartitions(t.Context()).Ready)
				contentFixtureExec(t, my, "INSERT INTO "+n+" VALUES (2,'')")
				preview = makeMigration(n, "data_only").PreflightPartitions(t.Context())
				require.False(t, preview.CanStart)
				require.Contains(t, fmt.Sprint(preview.Issues), "空串")
				return
			}
			require.NotNil(t, report.DataValidation)
			require.Equal(t, validation.StatusPassed, report.DataValidation.Status, "%+v", report.DataValidation)
			contentFixtureExec(t, db, "INSERT INTO "+qual(z)+" (\"ID\") VALUES (3)")
			for i := 1; i <= 3; i++ {
				var c, v, s sql.NullString
				require.NoError(t, db.QueryRow(fmt.Sprintf("SELECT \"C\",\"V\",\"S\" FROM %s WHERE \"ID\"=%d", qual(z), i)).Scan(&c, &v, &s))
				require.Equal(t, sql.NullString{Valid: true}, c)
				require.Equal(t, sql.NullString{Valid: i == 2}, v)
				if i == 1 {
					require.Equal(t, " ", s.String)
				}
			}
			preview = makeMigration(z, "data_only").PreflightPartitions(t.Context())
			require.True(t, preview.Ready, "%+v", preview.Issues)
			if tc.product == "postgres" {
				contentFixtureExec(t, db, "ALTER TABLE "+qual(z)+" ALTER COLUMN \"V\" TYPE CHAR(1)")
				preview = makeMigration(z, "data_only").PreflightPartitions(t.Context())
				require.False(t, preview.CanStart)
				require.Contains(t, strings.ToLower(fmt.Sprint(preview.Issues)), "character(1)")
			}
		})
	}
}
