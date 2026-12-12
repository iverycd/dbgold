package handler

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"testing"

	"dbgold/config"
	"dbgold/driver/mongodb"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Opt-in, read-only on MongoDB. Only the temporary SQLite store is updated.
// Run once for a standalone deployment and again with DBGOLD_MONGO_TEST_REPLICA_SET.
func TestMongoConnectionIntegration(t *testing.T) {
	host, port := os.Getenv("DBGOLD_MONGO_TEST_HOST"), os.Getenv("DBGOLD_MONGO_TEST_PORT")
	if host == "" || port == "" {
		t.Skip("set DBGOLD_MONGO_TEST_HOST and DBGOLD_MONGO_TEST_PORT to test a dedicated MongoDB deployment")
	}
	n, err := strconv.Atoi(port)
	require.NoError(t, err)
	require.NoError(t, store.InitWithError(&config.Config{SQLitePath: ":memory:"}))
	body := connectionRequest{
		Name: "target", DBType: "mongodb", Host: host, Port: n,
		Username: os.Getenv("DBGOLD_MONGO_TEST_USERNAME"), Password: os.Getenv("DBGOLD_MONGO_TEST_PASSWORD"),
		MongoAuthSource: os.Getenv("DBGOLD_MONGO_TEST_AUTH_SOURCE"), MongoReplicaSet: os.Getenv("DBGOLD_MONGO_TEST_REPLICA_SET"),
		MongoSeeds: os.Getenv("DBGOLD_MONGO_TEST_SEEDS"), MongoTLS: os.Getenv("DBGOLD_MONGO_TEST_TLS") == "1",
	}
	w := mongoConnectionRequest(t, body)
	require.Equal(t, http.StatusCreated, w.Code)
	var conn store.Connection
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &conn))
	w = databaseConnectionRequest(t, http.MethodPost, "/test", "", conn.ID, 1, "user", TestConnection)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	for suffix, list := range map[string]gin.HandlerFunc{"/databases": ListConnectionDatabases, "/catalogs": ListConnectionCatalogs} {
		w = databaseConnectionRequest(t, http.MethodGet, suffix, "", conn.ID, 1, "user", list)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var names []string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &names))
		require.NotNil(t, names)
		for _, name := range names {
			require.NoError(t, mongodb.ValidateDatabase(name))
		}
	}
	const request = `{"database":"dbgold_mgconn_test","expected_database":""}`
	w = databaseConnectionRequest(t, http.MethodPatch, "/database", request, conn.ID, 1, "user", UpdateConnectionDatabase)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), "password")
	saved, err := store.GetConnection(conn.ID)
	require.NoError(t, err)
	require.Equal(t, "dbgold_mgconn_test", saved.Database)
	require.Equal(t, body.MongoAuthSource, saved.MongoAuthSource)
}
