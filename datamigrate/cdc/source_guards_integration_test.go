//go:build integration

package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/cdc/testdata/fixture"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// This test rotates the disposable fixture's binlog. Do not point it at a
// shared MySQL deployment. It never opens a target connection.
func TestSourceGuardsMatrixIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("requires the disposable CDC matrix MySQL fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	admin, err := mysql.ParseDSN(fixture.MySQLAdmin)
	require.NoError(t, err)
	db, err := sql.Open("mysql", fixture.MySQLAdmin)
	require.NoError(t, err)
	defer db.Close()
	exec := func(query string) { t.Helper(); _, err := db.ExecContext(ctx, query); require.NoError(t, err) }
	read := func() Position { t.Helper(); p, err := CurrentPosition(ctx, db); require.NoError(t, err); return p }

	dbName := fmt.Sprintf("cdc_guard_%d", time.Now().UnixNano())
	other := dbName + "_other"
	for _, schema := range []string{other, dbName} {
		exec("CREATE DATABASE " + schema)
		defer func() {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			_, e := db.ExecContext(cleanup, "DROP DATABASE "+schema)
			require.NoError(t, e)
		}()
	}
	exec("CREATE TABLE " + other + ".parent(id INT PRIMARY KEY) ENGINE=InnoDB")
	exec("CREATE TABLE " + dbName + ".items(id INT PRIMARY KEY, pid INT, CONSTRAINT item_parent FOREIGN KEY(pid) REFERENCES " + other + ".parent(id) ON DELETE CASCADE) ENGINE=InnoDB")
	exec("CREATE TABLE " + dbName + ".unrelated(id INT PRIMARY KEY) ENGINE=InnoDB")
	exec("CREATE TABLE " + dbName + ".by_region(id INT PRIMARY KEY) ENGINE=InnoDB PARTITION BY RANGE(id) SUBPARTITION BY HASH(id) SUBPARTITIONS 2 (PARTITION p0 VALUES LESS THAN (10), PARTITION p1 VALUES LESS THAN MAXVALUE)")
	exec("INSERT INTO " + dbName + ".by_region VALUES (1),(2),(12),(14)")
	count, err := countCutoverTable(ctx, db, "mysql", dbName, "by_region", false, true)
	require.NoError(t, err)
	require.Len(t, count.leaves, 4)
	require.EqualValues(t, 4, count.total)
	exec("INSERT INTO " + other + ".parent VALUES (1)")
	exec("INSERT INTO " + dbName + ".items VALUES (1,1)")
	admin.DBName = dbName
	cfg := Config{SourceDSN: admin.FormatDSN(), SourceDatabase: dbName, SourceHost: "127.0.0.1", SourcePort: uint16(fixture.MySQLPort),
		SourceUser: admin.User, SourcePassword: admin.Passwd, ServerID: uint32(2000000000 + time.Now().UnixNano()%1000000000), TableNames: []string{"items"}}
	cfg.SourceUUID, err = readIdentity(ctx, db)
	require.NoError(t, err)
	start := read()
	cfg.SourceSchema, err = CaptureSourceSchema(ctx, cfg, start)
	require.NoError(t, err)
	dependencies, err := TableCutoverDependencies(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, []string{other + ".parent"}, dependencies)
	exec("INSERT INTO " + dbName + ".unrelated VALUES (1)")
	exec("FLUSH BINARY LOGS")
	exec("ALTER TABLE " + dbName + ".unrelated ADD COLUMN c INT")
	exec("INSERT INTO " + other + ".parent VALUES (2)")
	verified, err := VerifyTableCutover(ctx, cfg, start)
	require.NoError(t, err)
	require.NotEqual(t, start.File, verified.File)
	require.True(t, PositionEquivalent(read(), verified))
	_, err = CaptureSourceSchema(ctx, cfg, start)
	require.NoError(t, err)

	exec("DELETE FROM " + other + ".parent WHERE id=1")
	var n int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+dbName+".items").Scan(&n))
	require.Zero(t, n)
	_, err = VerifyTableCutover(ctx, cfg, verified)
	require.ErrorContains(t, err, "级联")
	physical := verified
	physical.GTID = ""
	_, err = CaptureSourceSchema(ctx, cfg, physical)
	require.ErrorContains(t, err, "级联")

	start = read()
	writer, err := db.Conn(ctx)
	require.NoError(t, err)
	defer writer.Close()
	_, err = writer.ExecContext(ctx, "SET SESSION binlog_format='STATEMENT'")
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, "INSERT INTO "+dbName+".items VALUES (2,2)")
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, "SET SESSION binlog_format='ROW'")
	require.NoError(t, err)
	_, err = VerifyTableCutover(ctx, cfg, start)
	require.ErrorContains(t, err, "语句式 DML")
	_, err = CaptureSourceSchema(ctx, cfg, start)
	require.ErrorContains(t, err, "语句式 DML")
}
