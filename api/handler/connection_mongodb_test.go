package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dbgold/config"
	"dbgold/store"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func mongoConnectionRequest(t *testing.T, body connectionRequest) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	router := gin.New()
	router.POST("/connections", func(c *gin.Context) {
		c.Set("userID", uint(1))
		c.Set("role", "user")
		CreateConnection(c)
	})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/connections", strings.NewReader(string(payload))))
	return w
}

func TestMongoConnectionCreateAndEditCredentials(t *testing.T) {
	require.NoError(t, store.InitWithError(&config.Config{SQLitePath: ":memory:"}))
	body := connectionRequest{Name: "target", DBType: "mongodb", Host: "mongo1", Port: 27017,
		Database: "app", Username: "reader", Password: "secret@#/%", MongoAuthSource: "auth",
		MongoSeeds: "mongo2:27018,mongo3:27019", MongoReplicaSet: "rs0", MongoTLS: true}
	response := mongoConnectionRequest(t, body)
	require.Equal(t, 201, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), "password")
	require.NotContains(t, response.Body.String(), "secret")
	var created store.Connection
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &created))
	require.Equal(t, body.MongoSeeds, created.MongoSeeds)
	require.Equal(t, body.MongoAuthSource, created.MongoAuthSource)
	require.Equal(t, body.MongoReplicaSet, created.MongoReplicaSet)
	require.True(t, created.MongoTLS)
	saved, err := store.GetConnection(created.ID)
	require.NoError(t, err)
	opts := connectionOptions(saved)
	require.Empty(t, opts.DSN)
	require.Equal(t, body.Password, opts.Password)
	require.Equal(t, body.Username, opts.Username)
	require.Equal(t, body.MongoSeeds, opts.MongoSeeds)
	require.Equal(t, body.MongoAuthSource, opts.MongoAuthSource)
	require.Equal(t, body.MongoReplicaSet, opts.MongoReplicaSet)
	require.True(t, opts.MongoTLS)

	update := func(status int) *store.Connection {
		t.Helper()
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		w := databaseConnectionRequest(t, http.MethodPut, "", string(payload), created.ID, 1, "user", UpdateConnection)
		require.Equal(t, status, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "secret")
		current, err := store.GetConnection(created.ID)
		require.NoError(t, err)
		return current
	}

	body.Password = ""
	body.MongoSeeds, body.MongoReplicaSet, body.MongoAuthSource, body.MongoTLS = "", "", "admin", false
	current := update(http.StatusOK)
	require.Equal(t, opts.Password, current.Password)
	require.Equal(t, "admin", current.MongoAuthSource)
	require.False(t, current.MongoTLS)
	require.Empty(t, current.MongoReplicaSet)
	require.Empty(t, current.MongoSeeds)

	body.Host = "user:secret@host"
	require.Equal(t, saved.Host, update(http.StatusBadRequest).Host)
	body.Host = saved.Host
	body.Username = ""
	current = update(http.StatusOK)
	require.Empty(t, current.Username)
	require.Empty(t, current.Password)
	body.Username = "user"
	require.Empty(t, update(http.StatusBadRequest).Username)
}

func TestMongoConnectionCreateValidationAndSQLIsolation(t *testing.T) {
	require.NoError(t, store.InitWithError(&config.Config{SQLitePath: ":memory:"}))
	body := connectionRequest{Name: "target", DBType: "mongodb", Host: "mongo1"}
	require.Equal(t, http.StatusCreated, mongoConnectionRequest(t, body).Code, "anonymous without default database")
	for _, mutate := range []func(*connectionRequest){
		func(b *connectionRequest) { b.Host = "mongodb://user:secret@remote" },
		func(b *connectionRequest) { b.MongoSeeds = "user:secret@remote:27017" },
		func(b *connectionRequest) { b.Username = "user" },
		func(b *connectionRequest) { b.Password = "secret" },
		func(b *connectionRequest) { b.Database = "config" },
		func(b *connectionRequest) { b.Database = "invalid.name" },
		func(b *connectionRequest) { b.DBType = "mysql" },
		func(b *connectionRequest) { b.DBType, b.Username = "postgres", "reader" },
	} {
		candidate := body
		mutate(&candidate)
		response := mongoConnectionRequest(t, candidate)
		require.Equal(t, http.StatusBadRequest, response.Code)
		require.NotContains(t, response.Body.String(), "secret")
	}
	list, err := store.ListConnections(1, false)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, 27017, list[0].Port)
	_, supported := queryEngineCapabilities("mongodb")
	require.False(t, supported)
	for _, suffix := range []string{"/databases", "/catalogs", "/schemas"} {
		handler := map[string]gin.HandlerFunc{"/databases": ListConnectionDatabases, "/catalogs": ListConnectionCatalogs, "/schemas": ListConnectionSchemas}[suffix]
		w := databaseConnectionRequest(t, http.MethodGet, suffix, "", list[0].ID, 2, "user", handler)
		require.Equal(t, http.StatusNotFound, w.Code)
	}
	w := databaseConnectionRequest(t, http.MethodGet, "/schemas", "", list[0].ID, 1, "user", ListConnectionSchemas)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestMongoDatabaseEditorValidatesScopeAndPreservesAuth(t *testing.T) {
	conn := seedDatabaseConnection(t)
	require.NoError(t, store.UpdateConnection(conn.ID, map[string]any{
		"db_type": "mongodb", "mongo_auth_source": "admin", "mongo_seeds": "mongo2:27017", "mongo_replica_set": "rs0", "mongo_tls": true,
	}))
	for _, db := range []string{"admin", "Config", "local", "bad.name", "with space"} {
		w := patchDatabase(t, conn, `{"database":"`+db+`","expected_database":"Original"}`, func(_ context.Context, _ *store.Connection) error {
			t.Fatal("invalid MongoDB database should fail before connecting")
			return nil
		})
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	}
	w := patchDatabase(t, conn, `{"database":"业务库","expected_database":"Original"}`, func(_ context.Context, candidate *store.Connection) error {
		require.Equal(t, "业务库", candidate.Database)
		require.Equal(t, "admin", candidate.MongoAuthSource)
		require.Equal(t, "mongo2:27017", candidate.MongoSeeds)
		require.Equal(t, "rs0", candidate.MongoReplicaSet)
		require.True(t, candidate.MongoTLS)
		return nil
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), "password")
	current, err := store.GetConnection(conn.ID)
	require.NoError(t, err)
	require.Equal(t, "业务库", current.Database)
	require.Equal(t, "admin", current.MongoAuthSource)

	for field, val := range map[string]any{"mongo_auth_source": "other", "mongo_seeds": "mongo3:27017", "mongo_replica_set": "rs1", "mongo_tls": false} {
		w = patchDatabase(t, conn, `{"database":"otherdb","expected_database":"业务库"}`, func(_ context.Context, _ *store.Connection) error {
			return store.UpdateConnection(conn.ID, map[string]any{field: val})
		})
		require.Equal(t, http.StatusConflict, w.Code, field)
	}
}
