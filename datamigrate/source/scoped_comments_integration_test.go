package source

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPostgresScopedCommentsIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_PARTITION_PG_DSN")
	if dsn == "" || os.Getenv("DBGOLD_PARTITION_ALLOW_DDL") != "1" {
		t.Skip("需要隔离 PostgreSQL 及 DBGOLD_PARTITION_ALLOW_DDL=1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	schema := fmt.Sprintf("dbgold_comments_%x", time.Now().UnixNano())
	name := QuotePGIdent(schema)
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	exec("CREATE SCHEMA " + name)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := db.ExecContext(cleanup, "DROP SCHEMA "+name+" CASCADE")
		require.NoError(t, err)
	}()
	exec(`CREATE TABLE ` + name + `."Plain" ("Id" integer)`)
	exec(`CREATE TABLE ` + name + `."Blank" ("Id" integer)`)
	exec(`CREATE TABLE ` + name + `."Root" ("Id" integer) PARTITION BY RANGE ("Id")`)
	exec(`CREATE TABLE ` + name + `."Leaf" PARTITION OF ` + name + `."Root" FOR VALUES FROM (0) TO (100)`)
	for _, table := range []string{"Plain", "Root", "Leaf"} {
		qualified := name + "." + QuotePGIdent(table)
		exec("COMMENT ON TABLE " + qualified + " IS '" + table + " 表'")
		exec(`COMMENT ON COLUMN ` + qualified + `."Id" IS '编号''值'`)
	}
	r := &PostgresReader{db: db, schema: schema}
	require.NoError(t, r.partitionProfile(ctx))
	for _, table := range []string{"Plain", "Root"} {
		comments, err := r.GetCommentsForTables(ctx, []string{table, "Blank", "Leaf"})
		require.NoError(t, err)
		require.ElementsMatch(t, []CommentInfo{
			{TableName: table, Comment: table + " 表"},
			{TableName: table, ColumnName: "Id", Comment: "编号'值"},
		}, comments)
	}
}
