package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"dbgold/store"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestQueryTargetToken(t *testing.T) {
	c := store.Connection{ID: 123, OwnerID: 7, DBType: "postgres", Env: "test", Host: "db", Port: 5432, Username: "a"}
	token := queryTargetToken(&c)
	require.NotEmpty(t, token)
	for _, change := range []func(*store.Connection){
		func(c *store.Connection) { c.ID++ },
		func(c *store.Connection) { c.OwnerID++ },
		func(c *store.Connection) { c.DBType = "mysql" },
		func(c *store.Connection) { c.Env = "production" },
		func(c *store.Connection) { c.Host = "other" },
		func(c *store.Connection) { c.Port++ },
		func(c *store.Connection) { c.Username = "b" },
	} {
		changed := c
		change(&changed)
		require.NotEqual(t, token, queryTargetToken(&changed))
	}
	c.Password, c.Name, c.Database = "different", "new name", "other"
	require.Equal(t, token, queryTargetToken(&c))
}

func TestWorksheetTargetValidationBeforeOpen(t *testing.T) {
	conn := &store.Connection{Name: "original", OwnerID: 1, DBType: "postgres", Host: "db", Database: "default1", Password: "test-secret"}
	opens := 0
	f := newWorksheetFixture(t, conn, func(_ context.Context, selected *store.Connection, ns string) (worksheetBackend, error) {
		opens++
		require.Equal(t, "chosen", selected.Database)
		require.Equal(t, "public", ns)
		return new(countingWorksheet), nil
	})
	require.NoError(t, store.DB.Create(&store.User{ID: 1, Username: "owner"}).Error)
	require.NoError(t, store.CreateConnection(&store.Connection{Name: "other", OwnerID: 2, DBType: "mysql"}))
	f.r.GET("/admin/connections", func(c *gin.Context) { c.Set("role", "admin"); GetConnections(c) })
	list := func(path string, user int) []gin.H {
		raw := f.req("GET", path, nil, user, 200)
		require.NotContains(t, string(raw), "test-secret")
		var rows []gin.H
		require.NoError(t, json.Unmarshal(raw, &rows))
		return rows
	}
	mine, all := list("/connections", 1), list("/admin/connections", 2)
	require.Len(t, mine, 1)
	require.Len(t, all, 2)
	require.NotContains(t, mine[0], "owner_username")
	require.Equal(t, "owner", all[0]["owner_username"])
	token := queryTargetToken(conn)
	require.Equal(t, token, mine[0]["target_token"])
	require.Equal(t, token, all[0]["target_token"])
	require.NotEmpty(t, all[1]["target_token"])

	req := gin.H{"connection_id": conn.ID, "catalog": "chosen", "namespace": "public", "target_token": token}
	f.req("POST", "/s", req, 2, 404)
	require.NoError(t, store.UpdateConnection(conn.ID, map[string]any{"host": "other"}))
	require.Contains(t, string(f.req("POST", "/s", req, 1, 409)), "target_changed")
	require.Zero(t, opens)
	// The explicitly selected catalog is unchanged when only the saved default moves.
	require.NoError(t, store.UpdateConnection(conn.ID, map[string]any{"host": conn.Host, "database": "default2"}))
	s := "/s/" + responseID(t, f.req("POST", "/s", req, 1, 201))
	require.Equal(t, 1, opens)
	_, changed := f.run(s, "SELECT 1; SET search_path TO other; SELECT 2")
	require.True(t, changed.TargetUncertain)
	_, next := f.run(s, "SELECT 3")
	require.True(t, next.TargetUncertain)
	var history []store.QueryAudit
	require.NoError(t, json.Unmarshal(f.req("GET", "/history", nil, 1, 200), &history))
	require.Len(t, history, 4)
	require.Equal(t, "chosen", history[3].Catalog)
	require.Equal(t, "public", history[3].Namespace)
	require.Equal(t, &token, history[3].TargetToken)
	for _, audit := range history[:3] {
		require.Nil(t, audit.TargetToken)
	}
	require.NoError(t, store.UpdateConnection(conn.ID, map[string]any{"env": "production"}))
	require.JSONEq(t, `{"state":"unavailable"}`, string(f.req("GET", s+"/requests?request_id=missing", nil, 1, 200)))
	f.req("POST", s+"/e", gin.H{"sql": "SELECT 4", "mode": "script", "request_id": "missing"}, 1, 409)
	require.NoError(t, store.UpdateConnection(conn.ID, map[string]any{"owner_id": uint(2)}))
	f.req("GET", s+"/requests?request_id=missing", nil, 1, 404)
	require.Contains(t, string(f.req("POST", "/s", req, 1, 404)), "target_unavailable")
	refused := f.req("POST", s+"/e", gin.H{"sql": "SELECT 5", "mode": "script", "request_id": "revoked"}, 1, 404)
	require.Contains(t, string(refused), "target_unavailable")
	f.req("DELETE", s, nil, 1, 204)
	require.Equal(t, 1, opens)
}

func TestQueryTargetCatalogModes(t *testing.T) {
	for _, tc := range []struct {
		product, saved, catalog, namespace string
		want                               bool
	}{
		{"mysql", "saved", "db", "db", true},
		{"mysql", "saved", "db", "other", false},
		{"mysql", "saved", "db", "", true},
		{"postgres", "saved", "chosen", "", true},
		{"postgres", "", "", "", true},
		{"postgres", "new", "", "public", false},
		{"oracle", "service", "service", "USER", true},
		{"oracle", "new", "old", "USER", false},
		{"dameng", "", "", "USER", true},
		{"dameng", "new", "", "USER", false},
		{"oscar", "default", "manual", "USER", true},
		{"xugu", "default", "manual", "USER", true},
		{"sqlserver", "saved", "chosen", "dbo", true},
	} {
		c := &store.Connection{DBType: tc.product, Database: tc.saved}
		require.Equal(t, tc.want, matchesQueryCatalog(c, tc.catalog, tc.namespace), "%+v", tc)
	}
}

func TestQueryHistorySessionChanges(t *testing.T) {
	for _, tc := range []struct {
		product, text string
		changed       bool
	}{
		{"mysql", "USE shop", true},
		{"sqlserver", "SELECT 1; USE shop", true},
		{"postgres", "SET LOCAL search_path TO demo", true},
		{"postgres", "SELECT set_config('search_path','demo',false)", true},
		{"postgres", "UPDATE users SET role = 'admin'", false},
		{"postgres", "SELECT 'SET search_path TO demo' /* USE demo */", false},
		{"oracle", "ALTER SESSION SET CURRENT_SCHEMA = demo", true},
		{"xugu", "SET CURRENT SCHEMA demo", true},
	} {
		batches, err := splitQueryScript(tc.text, tc.product)
		require.NoError(t, err)
		require.Len(t, batches, 1)
		require.Equal(t, tc.changed, changesQueryTarget(batches[0].words), tc.text)
	}
}

func TestWorksheetChecksEffectivePGSchema(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, setWorksheetNamespace(ctx, conn, "postgres", ""))
	for _, effective := range []any{"Mixed", "mixed", nil} {
		mock.ExpectExec("SELECT set_config('search_path', $1, false)").WithArgs(`"Mixed"`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery("SELECT current_schema()").WillReturnRows(sqlmock.NewRows([]string{"schema"}).AddRow(effective))
		err = setWorksheetNamespace(ctx, conn, "postgres", "Mixed")
		if effective == "Mixed" {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, errWorksheetSchemaChanged)
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWorksheetLegacyMySQLTarget(t *testing.T) {
	c := &store.Connection{OwnerID: 1, DBType: "mysql", Database: "saved"}
	f := newWorksheetFixture(t, c, func(context.Context, *store.Connection, string) (worksheetBackend, error) {
		return new(countingWorksheet), nil
	})
	req := gin.H{"connection_id": c.ID, "namespace": "other", "catalog": "chosen", "target_token": queryTargetToken(c)}
	require.Contains(t, string(f.req("POST", "/s", req, 1, 409)), "target_changed")
	delete(req, "target_token")
	s := "/s/" + responseID(t, f.req("POST", "/s", req, 1, 201))
	f.run(s, "SELECT 1; USE next; SELECT 2")
	rows, err := store.ListQueryAudits(store.QueryAuditFilter{OwnerID: 1})
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, "other", rows[2].Catalog)
	require.Equal(t, "other", rows[2].Namespace)
	require.NotNil(t, rows[2].TargetToken)
	require.Nil(t, rows[0].TargetToken)
}

func TestQueryHistoryPersonalFiltersAndPagination(t *testing.T) {
	f := sqliteWorksheet(t)
	var want []uint64
	for i := 0; i < 10; i++ {
		a := store.QueryAudit{OwnerID: 1, ConnectionID: f.id, SQLText: fmt.Sprintf("SELECT %d", i), Status: "failed"}
		switch i {
		case 1:
			a.OwnerID = 2
		case 3:
			a.ConnectionID++
		case 7:
			a.Status = "success"
		}
		require.NoError(t, store.CreateQueryAudit(&a))
		if a.OwnerID == 1 && a.ConnectionID == f.id && a.Status == "failed" {
			want = append([]uint64{a.ID}, want...)
		}
	}
	var got []uint64
	var cursor uint64
	for len(got) <= len(want) {
		path := fmt.Sprintf("/history?scope=all&connection_id=%d&status=failed&limit=2&before_id=%d", f.id, cursor)
		var page []store.QueryAudit
		require.NoError(t, json.Unmarshal(f.req("GET", path, nil, 1, 200), &page))
		require.LessOrEqual(t, len(page), 2)
		if len(page) == 0 {
			break
		}
		for _, a := range page {
			cursor = a.ID
			got = append(got, cursor)
		}
	}
	require.Equal(t, want, got)
}
