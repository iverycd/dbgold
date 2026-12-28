package handler

import (
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"

	"dbgold/datamigrate"
	"dbgold/datamigrate/source"
	"dbgold/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Use the same opt-in, disposable loopback SQL fixture as TestMongoRoundTripIntegration.
func TestMongoMySQLZeroLengthChar(t *testing.T) {
	if os.Getenv("DBGOLD_MONGO_TEST_ALLOW_WRITE") != "1" || os.Getenv("DBGOLD_MONGO_TEST_MYSQL_PORT") == "" {
		t.Skip("requires isolated writable MySQL and MongoDB deployments")
	}
	ctx := t.Context()
	port, err := strconv.Atoi(os.Getenv("DBGOLD_MONGO_TEST_MYSQL_PORT"))
	require.NoError(t, err)
	src := &store.Connection{
		DBType: "mysql", Host: "127.0.0.1", Port: port, Database: "dbgold_mongotest",
		Username: "root", Password: os.Getenv("DBGOLD_MONGO_TEST_SQL_PASSWORD"),
	}
	sqlDB, err := sql.Open("mysql", buildDSN(src))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	table := "zero_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = sqlDB.ExecContext(ctx, "CREATE TABLE "+table+"(id INT PRIMARY KEY, flag CHAR(0) NOT NULL DEFAULT '', note VARCHAR(0), control_value VARCHAR(8))")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := sqlDB.Exec("DROP TABLE " + table)
		require.NoError(t, err)
	})
	_, err = sqlDB.ExecContext(ctx, "INSERT INTO "+table+"(id,note,control_value) VALUES(1,'',' '),(2,NULL,''),(3,'','plain')")
	require.NoError(t, err)
	reader, err := buildSrcReaderContext(ctx, src, "", source.ConnPoolConfig{}, "mongodb")
	require.NoError(t, err)
	defer reader.Close()
	db := isolatedMongoSourceTarget(t, ctx, table)
	cfg := datamigrate.MongoConfig{Mode: "include", Filter: table, WriteMode: "protect", PageSize: 2}
	report := datamigrate.RunMongo(ctx, cfg, reader, db, nil)
	require.False(t, report.HasFailures(), "%+v", report.MongoPreflight)
	require.Equal(t, []datamigrate.TableRowCount{{Table: table, Src: 3, Dst: 3, Match: true}}, report.RowCounts)
	for i, control := range []string{" ", "", "plain"} {
		doc, err := db.Collection(table).FindOne(ctx, bson.M{"_id": i + 1}).Raw()
		require.NoError(t, err)
		require.Equal(t, "", doc.Lookup("flag").StringValue())
		require.Equal(t, control, doc.Lookup("control_value").StringValue())
		if i == 1 {
			require.Equal(t, bson.TypeNull, doc.Lookup("note").Type)
		} else {
			require.Equal(t, "", doc.Lookup("note").StringValue())
		}
	}
}
