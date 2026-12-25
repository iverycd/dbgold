package handler_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"dbgold/api/handler"
	"dbgold/diff"
	"dbgold/store"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Requires a disposable PostgreSQL server. The two databases are owned by
// this test. The saved connection points to neither of them.
func TestSchemaCompareCrossDatabaseLive(t *testing.T) {
	if os.Getenv("DBGOLD_SCHEMA_COMPARE_TEST_CREATEDB") != "1" {
		t.Skip("set DBGOLD_SCHEMA_COMPARE_TEST_CREATEDB=1 and DBGOLD_SCHEMA_COMPARE_POSTGRES_PORT")
	}
	port, err := strconv.Atoi(os.Getenv("DBGOLD_SCHEMA_COMPARE_POSTGRES_PORT"))
	require.NoError(t, err)
	require.Positive(t, port)
	setupConnTest(t)
	conn := &store.Connection{OwnerID: 1, Name: "cross-db", DBType: "postgres", Host: "127.0.0.1",
		Port: port, Database: "postgres", Username: "postgres", Password: os.Getenv("DBGOLD_SCHEMA_COMPARE_TEST_PASSWORD")}
	require.NoError(t, store.CreateConnection(conn))
	open := func(name string) *sql.DB {
		t.Helper()
		dsn := fmt.Sprintf("postgres://%s@127.0.0.1:%d/%s?sslmode=disable", url.UserPassword(conn.Username, conn.Password), port, name)
		db, err := sql.Open("postgres", dsn)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
	admin := open(conn.Database)
	create := func(name string) *sql.DB {
		t.Helper()
		_, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := admin.Exec("DROP DATABASE " + name)
			require.NoError(t, err)
		})
		return open(name)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	from, to := "db_a_"+suffix, "db_b_"+suffix
	src, dst := create(from), create(to)
	_, err = src.ExecContext(t.Context(), `CREATE SCHEMA "Sales";
		CREATE SCHEMA dbe_perf;
		CREATE TABLE public."Orders"(id int);
		INSERT INTO public."Orders" VALUES (1);
		CREATE TABLE public.ignored(id int);
		CREATE VIEW public.order_view AS SELECT * FROM public."Orders"`)
	require.NoError(t, err)

	router := gin.New()
	router.Use(fakeAuth(1, "user"))
	router.GET("/connections/:id/namespaces", handler.ListQueryNamespaces)
	router.GET("/tables", handler.ListSchemaCompareTables)
	router.POST("/compare", handler.CompareTableSchemas)
	router.POST("/apply", handler.ApplyTableSchemaChanges)
	request := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		require.NoError(t, err)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, httptest.NewRequest(method, path, bytes.NewReader(data)))
		return out
	}
	namespaces := func(database string) string {
		t.Helper()
		path := fmt.Sprintf("/connections/%d/namespaces?scope=schema_compare&catalog=%s", conn.ID, database)
		out := request(http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, out.Code, out.Body.String())
		return out.Body.String()
	}
	require.JSONEq(t, `["Sales","public"]`, namespaces(from))
	require.JSONEq(t, `["public"]`, namespaces(to))
	list := func(database string) string {
		t.Helper()
		path := fmt.Sprintf("/tables?connection_id=%d&catalog=%s&namespace=public", conn.ID, database)
		out := request(http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, out.Code, out.Body.String())
		return out.Body.String()
	}
	require.JSONEq(t, `["Orders","ignored"]`, list(from))
	require.JSONEq(t, `[]`, list(to))
	original := list(conn.Database)

	endpoint := func(database string) gin.H {
		return gin.H{"connection_id": conn.ID, "catalog": database, "namespace": "public"}
	}
	compare := func(target gin.H) *httptest.ResponseRecorder {
		return request(http.MethodPost, "/compare", gin.H{
			"source": endpoint(from), "target": target, "tables": []string{"Orders"},
		})
	}
	require.Equal(t, http.StatusBadRequest, compare(endpoint(from)).Code)
	hidden := endpoint(from)
	hidden["namespace"] = "dbe_perf"
	require.Equal(t, http.StatusBadRequest, compare(hidden).Code)
	for _, field := range []string{"catalog", "namespace"} {
		invalid := endpoint(to)
		invalid[field] = "absent_" + suffix
		missing := compare(invalid)
		require.GreaterOrEqual(t, missing.Code, http.StatusBadRequest)
		require.Contains(t, missing.Body.String(), "absent_"+suffix)
	}
	out := compare(endpoint(to))
	require.Equal(t, http.StatusOK, out.Code, out.Body.String())
	var plan struct {
		ID      string        `json:"plan_id"`
		Changes []diff.Change `json:"changes"`
	}
	require.NoError(t, json.Unmarshal(out.Body.Bytes(), &plan))
	require.Len(t, plan.Changes, 1)
	require.Equal(t, "Orders", plan.Changes[0].Table)
	applied := request(http.MethodPost, "/apply", gin.H{"plan_id": plan.ID, "change_ids": []string{plan.Changes[0].ID}})
	require.Equal(t, http.StatusOK, applied.Code, applied.Body.String())
	require.Contains(t, applied.Body.String(), `"status":"applied"`)
	require.JSONEq(t, `["Orders"]`, list(to))
	require.JSONEq(t, original, list(conn.Database))
	var count int
	require.NoError(t, dst.QueryRowContext(t.Context(), `SELECT count(*) FROM public."Orders"`).Scan(&count))
	require.Zero(t, count)
	saved, err := store.GetConnection(conn.ID)
	require.NoError(t, err)
	require.Equal(t, "postgres", saved.Database)
}
