//go:build integration

package cdc

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

// Compare the real COPY and CDC bind paths independently of source decoding.
// The two rows use the MySQL SQL-driver and binlog representations respectively.
func TestTargetValueGuardsIntegration(t *testing.T) {
	if os.Getenv("CDC_MATRIX_INTEGRATION") != "1" {
		t.Skip("requires isolated CDC matrix targets")
	}
	for _, product := range []string{"dameng", "postgres", "gaussdb"} {
		t.Run(product, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			schema := fmt.Sprintf("itvalues_%x", time.Now().UnixNano())
			auth := ""
			dsn := matrixTargetDSN(t, product)
			if product == "dameng" {
				schema = strings.ToUpper(schema)
				auth = " AUTHORIZATION SYSDBA"
			}
			cfg := Config{TargetDBType: product, TargetDSN: dsn, TargetSchema: schema, JobID: schema}
			db, err := openTargetDB(cfg)
			require.NoError(t, err)
			defer db.Close()
			exec := func(q string) { t.Helper(); _, err := db.ExecContext(ctx, q); require.NoError(t, err, q) }
			exec("CREATE SCHEMA " + schema + auth)
			defer func() { _, err := db.Exec("DROP SCHEMA " + schema + " CASCADE"); require.NoError(t, err) }()
			var writer target.Writer
			bits, rangeCheck, wire := "BIT(64)", "flags=B'"+strings.Repeat("1", 64)+"'", "BIT(64)"
			switch product {
			case "dameng":
				writer, err = target.NewDaMeng(dsn, schema, target.ConnPoolConfig{})
				bits, rangeCheck, wire = "NUMBER(20,0)", "flags=18446744073709551615", "BIT"
			case "gaussdb":
				writer, err = target.NewGaussDB(dsn, schema, target.ConnPoolConfig{})
			case "postgres":
				writer, err = target.NewPostgres(dsn, schema, target.ConnPoolConfig{})
			}
			require.NoError(t, err)
			defer writer.Close()
			writer.(interface{ SetSourceType(string) }).SetSourceType("mysql")
			applier, err := newTargetApplier(ctx, cfg)
			require.NoError(t, err)
			defer applier.Close()
			table := schema + "." + targetTableName(cfg, "samples")
			ddl := "CREATE TABLE " + table + " (id INT PRIMARY KEY, flags " + bits + ", unsigned_num DECIMAL(20,0), clock_val TIME(6), note VARCHAR(32))"
			if product == "dameng" {
				ddl = strings.ToUpper(ddl)
			}
			exec(ddl)
			info := &TableInfo{Name: "samples", Columns: []string{"id", "flags", "unsigned_num", "clock_val", "note"}, ColumnTypes: []string{"INT", "BIT", "BIGINT", "TIME", "VARCHAR"}, ColumnDefinitions: []string{"int", "bit(64)", "bigint unsigned", "time(6)", "varchar(32)"}, PrimaryKey: []int{0}, LocatorStrategy: LocatorPrimaryKey, LocatorColumns: []string{"id"}, ForeignKeysKnown: true}
			types := []string{"INT", wire, "UNSIGNED BIGINT", "TIME", "VARCHAR"}
			copyRow := []any{int64(1), []byte{255, 255, 255, 255, 255, 255, 255, 255}, ^uint64(0), "12:34:56.123456", "test"}
			require.NoError(t, writer.CopyData(ctx, info.Name, info.Columns, types, [][]any{copyRow}))
			position := Position{File: "bin.000001", Pos: 50}
			insert := func(id int64, clock string, note any, next uint32) error {
				_, err := applier.Apply(ctx, []Change{{Table: info, Action: "insert", After: []any{id, int64(-1), int64(-1), clock, note}}}, Position{File: position.File, Pos: next})
				return err
			}
			require.NoError(t, insert(2, "12:34:56.123456", "test", position.Pos))
			var count int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE "+rangeCheck+" AND unsigned_num=18446744073709551615 AND clock_val=CAST('12:34:56.123456' AS TIME(6))").Scan(&count))
			if count != 2 {
				rows, err := db.QueryContext(ctx, "SELECT id,CAST(flags AS VARCHAR(70)),CAST(unsigned_num AS VARCHAR(50)),CAST(clock_val AS VARCHAR(32)) FROM "+table+" ORDER BY id")
				require.NoError(t, err)
				for rows.Next() {
					var id int
					var b, u, c string
					require.NoError(t, rows.Scan(&id, &b, &u, &c))
					t.Logf("matrix fixture id=%d bits=%s unsigned=%s clock=%s", id, b, u, c)
				}
				require.NoError(t, closeRows(rows))
			}
			require.Equal(t, 2, count, "COPY and CDC must both preserve BIT(64), high unsigned and microseconds")
			require.ErrorContains(t, insert(3, "-25:00:00", "test", 60), "clock_val")
			copyRow[0], copyRow[3] = int64(3), "838:00:00"
			require.ErrorContains(t, writer.CopyData(ctx, info.Name, info.Columns, types, [][]any{copyRow}), "clock_val")
			emptyNull := false
			if product == "gaussdb" {
				require.NoError(t, db.QueryRowContext(ctx, "SELECT CAST('' AS VARCHAR(1)) IS NULL").Scan(&emptyNull))
			}
			copyRow[0], copyRow[3], copyRow[4] = int64(3), "12:00:00", ""
			copyErr := writer.CopyData(ctx, info.Name, info.Columns, types, [][]any{copyRow})
			applyErr := insert(4, "12:00:00", "", 70)
			if emptyNull {
				require.ErrorContains(t, copyErr, "note")
				require.ErrorContains(t, applyErr, "note")
				require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count))
				require.Equal(t, 2, count)
			} else {
				require.NoError(t, copyErr)
				require.NoError(t, applyErr)
				position.Pos = 70
				require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE note IS NOT NULL AND LENGTH(note)=0").Scan(&count))
				require.Equal(t, 2, count)
			}
			actual, found, err := applier.LoadCheckpoint(ctx)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, position, actual)
		})
	}
}
