package datamigrate

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

// Run this test in fresh processes against disposable databases on both
// revisions. Setup and cleanup are outside the measured Migrator.Run interval.
func TestMySQLFullLoadComparison(t *testing.T) {
	if os.Getenv("DBGOLD_MYSQL_FULL_BENCHMARK") != "1" {
		t.Skip("requires dedicated PostgreSQL and MySQL benchmark instances")
	}
	for _, sample := range []string{"many", "dense", "wide"} {
		t.Run(sample, func(t *testing.T) {
			src, dst := os.Getenv("DBGOLD_PGMYSQL_SOURCE_DSN"), os.Getenv("DBGOLD_PGMYSQL_TARGET_DSN")
			require.NotEmpty(t, src)
			require.NotEmpty(t, dst)
			pg, err := sql.Open("postgres", src)
			require.NoError(t, err)
			defer pg.Close()
			my, err := sql.Open("mysql", dst)
			require.NoError(t, err)
			defer my.Close()
			ns := fmt.Sprintf("dbgold_full_%d", time.Now().UnixNano())
			_, err = pg.ExecContext(t.Context(), "CREATE SCHEMA "+ns)
			require.NoError(t, err)
			defer func() { _, e := pg.Exec("DROP SCHEMA " + ns + " CASCADE"); require.NoError(t, e) }()
			_, err = my.ExecContext(t.Context(), "CREATE DATABASE "+ns+" CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci")
			require.NoError(t, err)
			defer func() { _, e := my.Exec("DROP DATABASE " + ns); require.NoError(t, e) }()
			tables, rows := 1, int64(1_000_000)
			switch sample {
			case "many":
				tables, rows = 1000, 30000
				_, err = pg.ExecContext(t.Context(), `DO $$ BEGIN FOR i IN 1..1000 LOOP
      EXECUTE format('CREATE TABLE `+ns+`.t%s (id bigint primary key, tag varchar(32) not null)',i);
      IF i <= 300 THEN EXECUTE format('INSERT INTO `+ns+`.t%s SELECT i, i::text FROM generate_series(1,100) i',i); END IF;
      END LOOP; END $$`)
			case "dense":
				_, err = pg.ExecContext(t.Context(), "CREATE TABLE "+ns+".dense(id bigint primary key, tag varchar(32) not null); INSERT INTO "+ns+".dense SELECT i, i::text FROM generate_series(1,1000000) i")
			case "wide":
				rows = 4096
				_, err = pg.ExecContext(t.Context(), "CREATE TABLE "+ns+".wide(id bigint primary key, payload bytea, note text); INSERT INTO "+ns+".wide SELECT i, decode(repeat('00ff',4096),'hex'), repeat(i::text,1024) FROM generate_series(1,4096) i")
			}
			require.NoError(t, err)
			r, err := source.NewPostgresProduct("postgres", "postgres", src, ns, source.ConnPoolConfig{})
			require.NoError(t, err)
			defer r.Close()
			w, err := target.NewMySQL(dst, ns, target.ConnPoolConfig{})
			require.NoError(t, err)
			defer w.Close()
			cfg := Config{Mode: "all", Content: "both", TargetDBType: "mysql", TargetSchema: ns, PageSize: 20000, MaxParallel: 10, IntraTableParallel: 8, ValidateData: true}
			m := NewMigrator(r, w, &Job{LogCh: make(chan string, 32768)}, cfg)
			start := time.Now()
			result := m.Run(t.Context())
			elapsed := time.Since(start)
			if result.HasFailures() {
				t.Fatalf("migration failed: tables=%v data=%v validation=%v", result.Tables.Items, result.Data.Items, result.DataValidation)
			}
			require.NotNil(t, result.DataValidation)
			require.EqualValues(t, "passed", result.DataValidation.Status)
			require.Len(t, result.DataValidation.Tables, tables)
			require.Equal(t, tables, result.Data.Success)
			require.Len(t, result.RowCounts, tables)
			var copied int64
			for _, c := range result.RowCounts {
				require.True(t, c.Match, c.Table)
				copied += c.Dst
			}
			require.Equal(t, rows, copied)
			t.Logf("sample=%s tables=%d rows=%d time=%v target_pool_wait=%d", sample, tables, copied, elapsed, w.InspectionDB().Stats().WaitCount)
		})
	}
}
