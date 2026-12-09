package target

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

// This fixture requires a disposable local MySQL server and only creates and
// drops databases with unique names owned by this test.
func TestPGMySQLInboundForeignKeysIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_PGMYSQL_FK_TEST_DSN")
	if dsn == "" || os.Getenv("DBGOLD_PGMYSQL_FK_TEST_ALLOW_DDL") != "1" {
		t.Skip("requires a disposable local MySQL server in DBGOLD_PGMYSQL_FK_TEST_DSN and DBGOLD_PGMYSQL_FK_TEST_ALLOW_DDL=1")
	}
	config, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	host, _, err := net.SplitHostPort(config.Addr)
	require.True(t, err == nil && config.Net == "tcp" && net.ParseIP(host).IsLoopback(), "test DSN must use a loopback TCP address")
	config.DBName = ""
	config.Timeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	schema := fmt.Sprintf("dbgold_fk_%x", time.Now().UnixNano())
	other := schema + "_retained"
	w, err := NewMySQL(config.FormatDSN(), schema, ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	exec := func(statement string) {
		t.Helper()
		_, err := w.db.ExecContext(ctx, statement)
		require.NoError(t, err, "%s", statement)
	}
	for _, database := range []string{schema, other} {
		exec("CREATE DATABASE " + w.quoteIdent(database))
		t.Cleanup(func() {
			cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
			defer done()
			_, err := w.db.ExecContext(cleanup, "DROP DATABASE "+w.quoteIdent(database))
			require.NoError(t, err)
		})
	}
	profile, err := w.InspectMySQL(ctx)
	require.NoError(t, err)
	t.Logf("MySQL %s, lower_case_table_names=%d", profile.Version, profile.LowerCaseTableNames)
	qualified := func(database, name string) string { return w.quoteIdent(database) + "." + w.quoteIdent(name) }
	parent, child := "ParentNode", "OwnedChild"
	parentSQL := qualified(schema, parent)
	childSQL := qualified(schema, child)
	otherParent := qualified(schema, "UnrelatedParent")
	exec("CREATE TABLE " + parentSQL + ` (
		PartA INT NOT NULL, PartB INT NOT NULL, RefA INT, RefB INT,
		PRIMARY KEY(PartA,PartB),
		CONSTRAINT fk_self FOREIGN KEY(RefB,RefA) REFERENCES ` + parentSQL + `(PartA,PartB) ON DELETE SET NULL ON UPDATE CASCADE
	) ENGINE=InnoDB`)
	exec("CREATE TABLE " + otherParent + " (Id INT PRIMARY KEY) ENGINE=InnoDB")
	exec("CREATE TABLE " + childSQL + ` (
		Id INT PRIMARY KEY, ParentA INT NOT NULL, ParentB INT NOT NULL, UnrelatedId INT,
		CONSTRAINT fk_composite FOREIGN KEY(ParentB,ParentA) REFERENCES ` + parentSQL + `(PartA,PartB) ON DELETE CASCADE ON UPDATE RESTRICT,
		CONSTRAINT fk_outgoing FOREIGN KEY(UnrelatedId) REFERENCES ` + otherParent + `(Id)
	) ENGINE=InnoDB`)
	exec("CREATE TABLE " + qualified(schema, "LocalRetained") + ` (
		Id INT PRIMARY KEY, RefA INT, RefB INT,
		CONSTRAINT fk_retained_local FOREIGN KEY(RefA,RefB) REFERENCES ` + parentSQL + `(PartA,PartB)
	) ENGINE=InnoDB`)
	exec("CREATE TABLE " + qualified(other, "CrossSchemaRetained") + ` (
		Id INT PRIMARY KEY, RefA INT, RefB INT,
		CONSTRAINT fk_retained_schema FOREIGN KEY(RefA,RefB) REFERENCES ` + parentSQL + `(PartA,PartB)
	) ENGINE=InnoDB`)
	exec("INSERT INTO " + parentSQL + " (PartA,PartB) VALUES (11,22)")
	exec("INSERT INTO " + childSQL + " (Id,ParentB,ParentA) VALUES (1,11,22)")

	physical := func(name string) string {
		if profile.LowerCaseTableNames == 1 {
			return strings.ToLower(name)
		}
		return name
	}
	replacing := []string{physical(parent), physical(child)}
	read := func() map[string]MySQLForeignKey {
		t.Helper()
		keys, checked, err := w.PGMySQLInboundForeignKeys(ctx, profile, replacing)
		require.NoError(t, err)
		require.True(t, checked)
		byName := make(map[string]MySQLForeignKey, len(keys))
		for _, key := range keys {
			require.NotContains(t, byName, key.ConstraintName)
			byName[key.ConstraintName] = key
		}
		return byName
	}
	before := read()
	require.Len(t, before, 4)
	require.NotContains(t, before, "fk_outgoing")
	self, composite := before["fk_self"], before["fk_composite"]
	require.Equal(t, []string{"RefB", "RefA"}, self.Columns)
	require.Equal(t, []string{"ParentB", "ParentA"}, composite.Columns)
	for _, key := range []MySQLForeignKey{self, composite} {
		require.Equal(t, schema, key.Schema)
		require.Equal(t, schema, key.RefSchema)
		require.Equal(t, physical(parent), key.RefTable)
		require.Equal(t, []string{"PartA", "PartB"}, key.RefColumns)
	}
	require.Equal(t, physical(parent), self.Table)
	require.Equal(t, "SET NULL", self.OnDelete)
	require.Equal(t, "CASCADE", self.OnUpdate)
	require.Equal(t, physical(child), composite.Table)
	require.Equal(t, "CASCADE", composite.OnDelete)
	require.Equal(t, "RESTRICT", composite.OnUpdate)
	localKey, crossKey := before["fk_retained_local"], before["fk_retained_schema"]
	require.Equal(t, schema, localKey.Schema)
	require.Equal(t, physical("LocalRetained"), localKey.Table)
	require.Equal(t, other, crossKey.Schema)
	require.Equal(t, physical("CrossSchemaRetained"), crossKey.Table)
	for _, key := range []MySQLForeignKey{localKey, crossKey} {
		require.Equal(t, schema, key.RefSchema)
		require.Equal(t, physical(parent), key.RefTable)
		require.Empty(t, key.DropSQL)
		require.Empty(t, key.RestoreSQL)
	}
	for _, key := range []MySQLForeignKey{self, composite} {
		require.NoError(t, w.ExecuteOracleMySQLDependency(ctx, key.DropSQL))
	}
	require.Equal(t, map[string]MySQLForeignKey{"fk_retained_local": localKey, "fk_retained_schema": crossKey}, read())
	for _, key := range []MySQLForeignKey{self, composite} {
		require.NoError(t, w.ExecuteOracleMySQLDependency(ctx, key.RestoreSQL))
	}
	require.Equal(t, before, read())
}
