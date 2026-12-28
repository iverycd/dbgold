//go:build integration

package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// Use disposable instances. Exercise the real MySQL wire decoder, a durable
// checkpoint, and exact keyless before-images on the same target.
func TestZeroLengthBinlogIntegration(t *testing.T) {
	for _, product := range append(source.PGFamilyProducts(), "dameng") {
		t.Run(product, func(t *testing.T) {
			srcDSN, dstDSN := os.Getenv("CDC_MYSQL_DSN"), os.Getenv("CDC_"+strings.ToUpper(product)+"_DSN")
			if srcDSN == "" || dstDSN == "" {
				t.Skip("requires disposable MySQL and target DSNs")
			}
			exerciseZeroLengthBinlog(t, product, srcDSN, dstDSN)
		})
	}
}

func exerciseZeroLengthBinlog(t *testing.T, product, srcDSN, dstDSN string) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	source, err := mysql.ParseDSN(srcDSN)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(source.Addr)
	require.NoError(t, err)
	n, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	source.DBName = ""
	admin := mustOpenIntegrationDB(t, "mysql", source.FormatDSN())
	defer admin.Close()
	source.DBName = fmt.Sprintf("cdc_zero_%d", time.Now().UnixNano())
	mustExecIntegration(t, admin, "CREATE DATABASE "+source.DBName)
	defer mustExecIntegration(t, admin, "DROP DATABASE "+source.DBName)
	src := mustOpenIntegrationDB(t, "mysql", source.FormatDSN())
	defer src.Close()
	mustExecIntegration(t, src, "CREATE TABLE ledger (amount INT) ENGINE=InnoDB")
	mustExecIntegration(t, src, "CREATE TABLE notes (msg CHAR(0), extra VARCHAR(0)) ENGINE=InnoDB")

	schema, auth := source.DBName, ""
	if product == "dameng" {
		schema, auth = strings.ToUpper(schema), " AUTHORIZATION SYSDBA"
	}
	dst := mustOpenIntegrationDB(t, targetDriverName(product), dstDSN)
	defer dst.Close()
	mustExecIntegration(t, dst, "CREATE SCHEMA "+schema+auth)
	defer mustExecIntegration(t, dst, "DROP SCHEMA "+schema+" CASCADE")
	cfg := Config{JobID: schema, SourceDatabase: source.DBName, SourceDSN: source.FormatDSN(), SourceHost: host, SourcePort: uint16(n),
		SourceUser: source.User, SourcePassword: source.Passwd, ServerID: uint32(100000 + time.Now().UnixNano()%1000000000),
		TargetSchema: schema, TargetDBType: product, TargetDSN: dstDSN, ManagedCheckpoint: true, TableNames: []string{"ledger", "notes"}, LocatorStrategyVersion: LocatorStrategyVersion}
	ledger, notes := schema+"."+targetTableName(cfg, "ledger"), schema+"."+targetTableName(cfg, "notes")
	mustExecIntegration(t, dst, "CREATE TABLE "+ledger+" (AMOUNT INT)")
	mustExecIntegration(t, dst, "CREATE TABLE "+notes+" (MSG CHAR(1), EXTRA VARCHAR(1))")
	cfg.Start, err = CurrentPosition(ctx, src)
	require.NoError(t, err)
	cfg.SourceSchema, err = CaptureSourceSchema(ctx, cfg, cfg.Start)
	require.NoError(t, err)
	tables, err := cfg.SourceSchema.TableInfos(cfg.SourceDatabase, cfg.TableNames)
	require.NoError(t, err)
	tables, err = ResolveLocatorStrategies(ctx, cfg, tables)
	require.NoError(t, err)
	require.Equal(t, LocatorFullRow, tableMap(tables)["notes"].LocatorStrategy)
	cfg.LocatorStrategies = LocatorStrategiesFromTables(tables)
	require.NoError(t, ClaimTargetSchema(ctx, cfg, nil, func(string) (bool, error) { return false, nil }))
	run := func() error {
		t.Helper()
		head, err := CurrentPosition(ctx, src)
		require.NoError(t, err)
		_, err = Registry.Register(cfg.JobID)
		require.NoError(t, err)
		defer Registry.Remove(cfg.JobID)
		require.True(t, Registry.RequestCutover(cfg.JobID, head))
		return NewRunner(cfg, Hooks{}).Run(ctx)
	}
	count := func(table string, want int) {
		t.Helper()
		var got int
		require.NoError(t, dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&got))
		require.Equal(t, want, got, table)
	}
	// Commit two keyless inserts together. Replaying the first insert twice
	// is observable even if the second row is successfully repaired.
	tx, err := src.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	mustExecIntegration(t, tx, "INSERT INTO ledger VALUES (1)")
	mustExecIntegration(t, tx, "INSERT INTO notes VALUES ('',NULL)")
	require.NoError(t, tx.Commit())
	checkRollback := func() {
		t.Helper()
		count(ledger, 0)
		count(notes, 0)
		at, found, err := LoadTargetCheckpoint(ctx, cfg)
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, sameStoredPosition(cfg.Start, at))
	}
	require.ErrorContains(t, run(), "notes 列 msg")
	checkRollback()

	mustExecIntegration(t, dst, "DROP TABLE "+notes)
	mustExecIntegration(t, dst, "CREATE TABLE "+notes+" (MSG VARCHAR(1), EXTRA VARCHAR(1))")
	query := "SELECT CAST($1 AS VARCHAR(1))"
	if product == "dameng" {
		query = "SELECT CAST(? AS VARCHAR(1)) FROM DUAL"
	}
	var bound sql.NullString
	require.NoError(t, dst.QueryRowContext(ctx, query, "").Scan(&bound))
	if !bound.Valid {
		err := run()
		require.ErrorContains(t, err, "notes 列 msg")
		require.ErrorContains(t, err, "NULL")
		checkRollback()
		return
	}
	// These rows are not in the source. A padded or NULL comparison must
	// never match one of them when replaying an empty before-image.
	mustExecIntegration(t, dst, "INSERT INTO "+notes+" VALUES (' ',NULL)")
	mustExecIntegration(t, dst, "INSERT INTO "+notes+" VALUES (NULL,' ')")
	mustExecIntegration(t, dst, "INSERT INTO "+notes+" VALUES (NULL,NULL)")
	require.ErrorIs(t, run(), ErrCutoverReady)
	count(ledger, 1)
	type row struct{ msg, extra sql.NullString }
	empty, null, space := sql.NullString{Valid: true}, sql.NullString{}, sql.NullString{Valid: true, String: " "}
	read := func(want ...row) {
		t.Helper()
		rows, err := dst.QueryContext(ctx, "SELECT MSG,EXTRA FROM "+notes)
		require.NoError(t, err)
		defer rows.Close()
		var got []row
		for rows.Next() {
			var r row
			require.NoError(t, rows.Scan(&r.msg, &r.extra))
			got = append(got, r)
		}
		require.NoError(t, rows.Err())
		require.ElementsMatch(t, append(want, row{space, null}, row{null, space}, row{null, null}), got)
	}
	read(row{empty, null})
	mustExecIntegration(t, src, "UPDATE notes SET msg=NULL,extra=''")
	require.ErrorIs(t, run(), ErrCutoverReady)
	read(row{null, empty})
	mustExecIntegration(t, src, "DELETE FROM notes")
	require.ErrorIs(t, run(), ErrCutoverReady)
	read()
	count(ledger, 1)
}
