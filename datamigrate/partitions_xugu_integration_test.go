package datamigrate

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Exercise the public migrator and both actual catalogs, including a blocked
// sibling and data-only baseline deltas. Only generated fixture names are used.
func TestMySQLXuguPartitionIntegration(t *testing.T) {
	srcDSN, dstDSN, schema := os.Getenv("MYSQL_XUGU_TEST_SOURCE_DSN"), os.Getenv("MYSQL_XUGU_TEST_TARGET_DSN"), os.Getenv("MYSQL_XUGU_TEST_SCHEMA")
	if srcDSN == "" || dstDSN == "" || schema == "" {
		t.Skip("requires MYSQL_XUGU_TEST_SOURCE_DSN, MYSQL_XUGU_TEST_TARGET_DSN and MYSQL_XUGU_TEST_SCHEMA")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, err := sql.Open("mysql", srcDSN)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	var srcSchema string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&srcSchema))
	r, err := source.NewMySQLForXugu(srcDSN, srcSchema, source.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	w, err := target.NewXuguWriter(dstDSN, schema, target.ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	targetDB, err := sql.Open("xugu", dstDSN)
	require.NoError(t, err)
	t.Cleanup(func() { targetDB.Close() })
	prefix := "xgp" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	bad, good := prefix+"_a", prefix+"_b"
	var existing int
	require.NoError(t, targetDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM ALL_OBJECTS o JOIN ALL_SCHEMAS s ON o.db_id=s.db_id AND o.schema_id=s.schema_id WHERE s.schema_name=? AND o.obj_name IN (?,?)`, schema, bad, good).Scan(&existing))
	require.Zero(t, existing)
	create := func(name, ddl string) {
		t.Helper()
		_, err := db.ExecContext(ctx, "CREATE TABLE "+name+" "+ddl)
		require.NoError(t, err)
		t.Cleanup(func() { _, e := db.Exec("DROP TABLE IF EXISTS " + name); require.NoError(t, e) })
		t.Cleanup(func() {
			_, e := targetDB.Exec("DROP TABLE IF EXISTS " + w.Dialect().QualifyTable(schema, name))
			require.NoError(t, e)
		})
	}
	create(bad, "(id INT NOT NULL) ENGINE=InnoDB PARTITION BY HASH(id) PARTITIONS 4")
	// This existing ordinary target must survive a blocked source partition.
	retained := w.Dialect().QualifyTable(schema, bad)
	_, err = targetDB.ExecContext(ctx, `CREATE TABLE `+retained+` ("sentinel" VARCHAR(40) NOT NULL)`)
	require.NoError(t, err)
	_, err = targetDB.ExecContext(ctx, `INSERT INTO `+retained+` ("sentinel") VALUES (?)`, "keep-existing-target")
	require.NoError(t, err)
	create(good, "(id INT NOT NULL, event_day DATE NOT NULL) ENGINE=InnoDB PARTITION BY RANGE (YEAR(event_day)) SUBPARTITION BY HASH(id) SUBPARTITIONS 1 (PARTITION past VALUES LESS THAN (2024), PARTITION future VALUES LESS THAN MAXVALUE)")
	_, err = db.ExecContext(ctx, "INSERT INTO "+good+" VALUES (1,'2023-12-31'),(2,'2024-01-01'),(3,'2024-02-29')")
	require.NoError(t, err)
	cfg := Config{TargetDBType: "xugu", TargetSchema: schema, Mode: "include", Filter: bad + "," + good, Content: "both", PageSize: 1, MaxParallel: 1, IntraTableParallel: 1}
	run := func(cfg Config) MigrationReport {
		return NewMigrator(r, w, &Job{LogCh: make(chan string, 256)}, cfg).Run(ctx)
	}
	report := run(cfg)
	require.True(t, report.HasFailures())
	var marker string
	require.NoError(t, targetDB.QueryRowContext(ctx, `SELECT "sentinel" FROM `+retained).Scan(&marker))
	require.Equal(t, "keep-existing-target", marker)
	require.NotNil(t, report.PartitionMigration)
	require.NotEmpty(t, report.PartitionMigration.Issues)
	require.Contains(t, report.PartitionMigration.Issues[0].Reason, "逐行归属")
	var success *PartitionTableResult
	for _, p := range report.PartitionMigration.Tables {
		if p.SourceTable == good {
			success = p
		}
	}
	require.NotNil(t, success)
	require.Empty(t, success.Error)
	require.Equal(t, map[string]int64{schema + ".past": 1, schema + ".future": 2}, success.TargetRows)
	for _, leaf := range []struct {
		name string
		ids  []int
	}{{"past", []int{1}}, {"future", []int{2, 3}}} {
		rows, e := targetDB.QueryContext(ctx, `SELECT "id" FROM `+w.Dialect().QualifyTable(schema, good)+` PARTITION (`+w.Dialect().QuoteIdent(leaf.name)+`) ORDER BY "id"`)
		require.NoError(t, e)
		var ids []int
		for rows.Next() {
			var id int
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.Equal(t, leaf.ids, ids)
	}
	cfg.Filter, cfg.Content = good, "data_only"
	report = run(cfg)
	require.False(t, report.HasFailures(), "%+v", report)
	result := report.PartitionMigration.Tables[0]
	require.Equal(t, map[string]int64{schema + ".past": 1, schema + ".future": 2}, result.Baseline)
	require.Equal(t, map[string]int64{schema + ".past": 2, schema + ".future": 4}, result.TargetRows)
}
