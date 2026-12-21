package target

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

// Opt in only on a disposable centralized GaussDB database with CREATE SCHEMA.
// No Oracle server is required; the target starts with already copied rows.
func TestOracleGaussSequenceTargetIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_ORACLE_GAUSS_SEQUENCE_TARGET_DSN")
	if dsn == "" || os.Getenv("DBGOLD_ORACLE_GAUSS_SEQUENCE_ALLOW_DDL") != "1" {
		t.Skip("set DBGOLD_ORACLE_GAUSS_SEQUENCE_TARGET_DSN and DBGOLD_ORACLE_GAUSS_SEQUENCE_ALLOW_DDL=1")
	}
	db, err := sql.Open("opengauss", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	var token [8]byte
	_, err = rand.Read(token[:])
	require.NoError(t, err)
	schema := fmt.Sprintf("dbgold_seq_%x", token)
	d := dialect.NewPostgres("gaussdb")
	w := &GaussDBWriter{db: db, schema: schema, dia: d, srcType: "oracle"}
	exec := func(q string) {
		t.Helper()
		_, err := db.ExecContext(ctx, q)
		require.NoError(t, err)
	}
	exec("CREATE SCHEMA " + d.QuoteIdent(schema))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		_, err := db.ExecContext(cleanup, "DROP SCHEMA "+d.QuoteIdent(schema)+" CASCADE")
		require.NoError(t, err)
	})

	seq := source.SequenceInfo{TableName: "Orders", ColumnName: "ID", StartValue: 10, OracleGauss: &source.OracleGaussSequence{Name: "APP.S"}}
	table := d.QualifyTable(schema, seq.TableName)
	exec("CREATE TABLE " + table + ` ("ID" numeric(20,0) PRIMARY KEY, "Tag" int NOT NULL)`)
	exec("INSERT INTO " + table + ` ("ID","Tag") VALUES (100,0)`)
	apply := func(want int64, create, advance bool) {
		t.Helper()
		ss, next, err := w.PrepareOracleGaussSequence(ctx, seq, "")
		require.NoError(t, err)
		require.Equal(t, want, next)
		ddl := dialect.JoinSQL(ss)
		require.Equal(t, create, strings.Contains(ddl, "CREATE SEQUENCE "), ddl)
		require.Equal(t, advance, strings.Contains(ddl, "SELECT setval("), ddl)
		require.NoError(t, w.ExecuteOracleGaussSequence(ctx, seq, ss), ddl)
	}
	insert := func(tag int, want int64) {
		t.Helper()
		var id int64
		err := db.QueryRowContext(ctx, "INSERT INTO "+table+` ("Tag") VALUES ($1) RETURNING "ID"`, tag).Scan(&id)
		require.NoError(t, err)
		require.Equal(t, want, id)
	}
	apply(101, true, false)
	insert(1, 101)
	insert(2, 102)

	// A newly copied explicit ID leaves the existing sequence behind.
	exec("INSERT INTO " + table + ` ("ID","Tag") VALUES (500,3)`)
	apply(501, false, true)
	insert(4, 501)

	// Deleting a high row must never lead to reissuing its ID.
	exec("DELETE FROM " + table + ` WHERE "ID">100`)
	apply(502, false, false)
	insert(5, 502)

	// Another column's default can consume the sequence even without OWNED BY.
	qualified := d.QualifyTable(schema, dialect.SequenceName(d, seq))
	exec("CREATE TABLE " + d.QualifyTable(schema, "Other") + " (id bigint DEFAULT nextval(" + repairLiteral(qualified) + "))")
	ss, _, err := w.PrepareOracleGaussSequence(ctx, seq, "")
	require.ErrorContains(t, err, "共享")
	require.Empty(t, ss)

	// Reading the parent must see the high ID in the second partition.
	seq.TableName = "Partitioned"
	table = d.QualifyTable(schema, seq.TableName)
	exec("CREATE TABLE " + table + ` ("ID" bigint, "Tag" int) PARTITION BY RANGE ("ID") (
		PARTITION p0 VALUES LESS THAN (100), PARTITION p1 VALUES LESS THAN (MAXVALUE))`)
	exec("INSERT INTO " + table + ` ("ID","Tag") VALUES (1,0),(800,1)`)
	apply(801, true, false)
	insert(2, 801)
}
