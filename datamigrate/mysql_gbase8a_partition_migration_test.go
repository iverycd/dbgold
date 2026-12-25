package datamigrate

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// Both DSNs must name isolated, existing test databases. All setup, selection
// and cleanup use unique names, so the test can share a cluster with other
// integration tests. Run it once against each supported MySQL version.
func TestGBase8aPartitionMigrationIntegration(t *testing.T) {
	srcDSN, dstDSN := os.Getenv("DBGOLD_MYSQL_TEST_DSN"), os.Getenv("DBGOLD_GBASE8A_TEST_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("set DBGOLD_MYSQL_TEST_DSN and DBGOLD_GBASE8A_TEST_DSN to isolated test databases")
	}
	ctx := t.Context()
	srcCfg, err := mysql.ParseDSN(srcDSN)
	require.NoError(t, err)
	dstCfg, err := mysql.ParseDSN(dstDSN)
	require.NoError(t, err)
	require.NotEmpty(t, srcCfg.DBName)
	require.NotEmpty(t, dstCfg.DBName)
	r, err := source.NewMySQL(srcDSN, srcCfg.DBName, source.ConnPoolConfig{})
	require.NoError(t, err)
	defer r.Close()
	w, err := target.NewGBase8a(ctx, dstDSN, dstCfg.DBName, target.ConnPoolConfig{})
	require.NoError(t, err)
	defer w.Close()
	version, err := r.CheckGBase8aSource(ctx)
	require.NoError(t, err)
	t.Logf("MySQL %s to GBase 8a %s", version, w.Version())
	prefix := fmt.Sprintf("dbg8ap_%d_", time.Now().UnixNano())
	src, dst := r.NativeMySQLCatalog(), w.DB()
	build := func(cfg Config) *Migrator {
		cfg.Mode, cfg.TargetSchema, cfg.TargetDBType = "include", w.Schema(), "gbase8a"
		cfg.MaxParallel, cfg.PageSize = 2, 2
		return NewMigrator(r, w, &Job{LogCh: make(chan string, 2048)}, cfg)
	}
	rng, lst := prefix+"r", prefix+"l"
	valid := []string{rng, lst}
	invalid := []string{prefix + "h", prefix + "k", prefix + "sub", prefix + "expr"}
	ddl := map[string]string{
		rng:        "RANGE (k) (PARTITION Lo VALUES LESS THAN (0), PARTITION Mid VALUES LESS THAN (10), PARTITION Hi VALUES LESS THAN MAXVALUE)",
		lst:        "LIST COLUMNS (k) (PARTITION Lo VALUES IN (NULL,-5), PARTITION Mid VALUES IN (0,1), PARTITION Hi VALUES IN (10,11))",
		invalid[0]: "HASH(k) PARTITIONS 2",
		invalid[1]: "KEY(k) PARTITIONS 2",
		invalid[2]: "RANGE(k) SUBPARTITION BY HASH(k) SUBPARTITIONS 2 (PARTITION p0 VALUES LESS THAN (0), PARTITION p1 VALUES LESS THAN MAXVALUE)",
		invalid[3]: "RANGE(k+1) (PARTITION p0 VALUES LESS THAN (0), PARTITION p1 VALUES LESS THAN MAXVALUE)",
	}
	for name, part := range ddl {
		_, err = src.ExecContext(ctx, "CREATE TABLE "+name+" (k INT, note VARCHAR(16)) ENGINE=InnoDB PARTITION BY "+part)
		require.NoError(t, err, name)
		defer func() { _, err := src.Exec("DROP TABLE " + name); require.NoError(t, err) }()
		exists, err := w.TableExists(ctx, name)
		require.NoError(t, err)
		require.False(t, exists)
		defer func() { _, err := dst.Exec("DROP TABLE IF EXISTS " + name); require.NoError(t, err) }()
	}
	for _, name := range valid {
		_, err = src.ExecContext(ctx, "INSERT INTO "+name+" VALUES (NULL,'null'), (-5,'lo'),(0,'zero'), (10,'hi')")
		require.NoError(t, err)
	}
	for _, name := range invalid {
		_, err = dst.ExecContext(ctx, "CREATE TABLE "+name+" (old_value INT)")
		require.NoError(t, err)
		_, err = dst.ExecContext(ctx, "INSERT INTO "+name+" VALUES (777)")
		require.NoError(t, err)
	}
	checkRetained := func() {
		t.Helper()
		for _, name := range invalid {
			var value int
			require.NoError(t, dst.QueryRowContext(ctx, "SELECT old_value FROM "+name).Scan(&value))
			require.Equal(t, 777, value)
		}
	}
	// Explicit overwrite cannot override an incompatible partition plan.
	blocked := Config{Filter: strings.Join(invalid, ","), Content: "both", OverwriteExisting: true}
	preview := build(blocked).PreviewMigration(ctx, nil).(*PartitionPreflight)
	require.False(t, preview.CanStart)
	require.Len(t, preview.Tables, len(invalid), "%+v", preview)
	for _, table := range preview.Tables {
		require.Equal(t, "blocked", table.Status)
		require.Contains(t, table.Error, "分区")
	}
	report := build(blocked).Run(ctx)
	require.True(t, report.HasFailures())
	require.Equal(t, len(invalid), report.Tables.Failed)
	require.Empty(t, report.RowCounts)
	checkRetained()
	// Partial preflight must still run two independent tables. Their HASH
	// distribution and replication settings are orthogonal to partitioning.
	cfg := Config{Filter: strings.Join([]string{rng, lst, invalid[0]}, ","), Content: "both", OverwriteExisting: true,
		GBase8aDistributions: map[string]target.GBase8aDistribution{
			rng: {Mode: "hash", Columns: []string{"k"}}, lst: {Mode: "replicated"},
		}}
	preview = build(cfg).PreviewMigration(ctx, nil).(*PartitionPreflight)
	require.True(t, preview.CanStart, "%+v", preview.Issues)
	require.False(t, preview.Ready)
	for _, name := range valid {
		ok, err := w.TableExists(ctx, name)
		require.NoError(t, err)
		require.False(t, ok, "manual preflight created table %s", name)
	}
	checkCounts := func(report MigrationReport, before, added int64) {
		t.Helper()
		require.Equal(t, 2, report.Data.Success, "data=%+v tables=%+v issues=%+v", report.Data, report.Tables, report.PartitionMigration.Issues)
		require.Len(t, report.RowCounts, 2)
		seen := map[string]bool{}
		for _, row := range report.RowCounts {
			require.Contains(t, valid, row.Table)
			require.False(t, seen[row.Table])
			seen[row.Table] = true
			require.Equal(t, TableRowCount{Table: row.Table, Src: added, Dst: added, Match: true}, row)
		}
		for _, table := range report.PartitionMigration.Tables {
			if table.Status == "blocked" {
				continue
			}
			require.Equal(t, "succeeded", table.Status, table.Error)
			require.Equal(t, before, table.AppendBaseline)
			require.Equal(t, added, table.CommittedRows)
			require.Len(t, table.SourceRows, 3)
			require.Len(t, table.TargetRows, 3)
			require.Len(t, table.Baseline, 3)
			for _, m := range table.Plan.Mapping {
				s, d := m.SourceSchema+"."+m.SourceName, m.TargetSchema+"."+m.TargetName
				require.Contains(t, table.Baseline, d)
				require.Equal(t, table.SourceRows[s], table.TargetRows[d]-table.Baseline[d])
			}
			rows, err := w.CountRows(ctx, table.TargetTable)
			require.NoError(t, err)
			require.Equal(t, before+added, rows)
		}
	}
	report = build(cfg).Run(ctx)
	require.Equal(t, 1, report.Tables.Failed, "%+v", report.Tables.Items)
	checkCounts(report, 0, 4)
	checkRetained()
	for _, name := range valid {
		_, err = src.ExecContext(ctx, "DELETE FROM "+name)
		require.NoError(t, err)
		// One empty source leaf and an existing destination row in that leaf.
		_, err = src.ExecContext(ctx, "INSERT INTO "+name+" VALUES (1,'mid'),(10,'boundary'),(11,'end')")
		require.NoError(t, err)
	}
	appendCfg := Config{Filter: strings.Join(valid, ","), Content: "data_only"}
	report = build(appendCfg).Run(ctx)
	require.False(t, report.HasFailures(), "data=%+v issues=%+v", report.Data, report.PartitionMigration.Issues)
	checkCounts(report, 4, 3)
	checkRetained()
}
