package handler

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"dbgold/store"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func schemaTablesRequest(userID uint, query string, open func(*store.Connection) (*sql.DB, error)) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Set("userID", userID)
	c.Set("role", "user")
	c.Request = httptest.NewRequest(http.MethodGet, "/schema/compare/tables?"+query, nil)
	listSchemaCompareTables(c, open)
	return response
}

func TestSchemaCompareTablesRejectsInvalidScopeBeforeConnecting(t *testing.T) {
	conn := seedDatabaseConnection(t)
	id := fmt.Sprintf("connection_id=%d", conn.ID)
	open := func(*store.Connection) (*sql.DB, error) {
		t.Fatal("invalid requests must not open a database")
		return nil, nil
	}
	for _, tc := range []struct {
		userID uint
		query  string
		status int
	}{
		{1, "connection_id=0", 400},
		{1, "connection_id=abc", 400},
		{2, id + "&catalog=Other&namespace=public", 404},
		{1, id + "&catalog=Other", 400},
		{1, id + "&namespace=public", 400},
		{1, id + "&catalog=Other&namespace=pg_catalog", 400},
	} {
		response := schemaTablesRequest(tc.userID, tc.query, open)
		require.Equal(t, tc.status, response.Code, tc.query)
	}
	require.NoError(t, store.UpdateConnection(conn.ID, map[string]any{"db_type": "oracle"}))
	response := schemaTablesRequest(1, id+"&namespace=Orders", open)
	require.Equal(t, 400, response.Code)
}

func TestSchemaCompareTablesUsesSelectedDatabase(t *testing.T) {
	conn := seedDatabaseConnection(t)
	query := fmt.Sprintf("connection_id=%d&catalog=Other+DB&namespace=MiXeD", conn.ID)
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	mock.ExpectQuery("has_schema_privilege").WithArgs("MiXeD").
		WillReturnRows(sqlmock.NewRows([]string{"db", "schema"}).AddRow("Other DB", "MiXeD"))
	mock.ExpectQuery(`^SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=\$1 AND c.relkind IN \('r','p','f'\)$`).
		WithArgs("MiXeD").WillReturnRows(sqlmock.NewRows([]string{"relname"}).
		AddRow("orders").AddRow("Orders").AddRow("part_1").AddRow("orders"))
	mock.ExpectClose()
	response := schemaTablesRequest(1, query, func(selected *store.Connection) (*sql.DB, error) {
		require.Equal(t, "Other DB", selected.Database)
		return db, nil
	})
	require.Equal(t, 200, response.Code, response.Body.String())
	require.JSONEq(t, `["Orders","orders","part_1"]`, response.Body.String())
	require.NoError(t, mock.ExpectationsWereMet())
	saved, err := store.GetConnection(conn.ID)
	require.NoError(t, err)
	require.Equal(t, "Original", saved.Database)
}

func TestSchemaCompareTablesSingleScopeEngines(t *testing.T) {
	for _, tc := range []struct{ product, database, access, tables string }{
		{"mysql", "Sales", "information_schema.SCHEMATA",
			`^SELECT TABLE_NAME FROM information_schema.TABLES WHERE BINARY TABLE_SCHEMA=BINARY \? AND TABLE_TYPE='BASE TABLE'$`},
		{"dameng", "Original", "SYS.SYSOBJECTS",
			`^SELECT OBJECT_NAME FROM ALL_OBJECTS WHERE OWNER=\? AND OBJECT_TYPE='TABLE'$`},
	} {
		t.Run(tc.product, func(t *testing.T) {
			conn := seedDatabaseConnection(t)
			require.NoError(t, store.UpdateConnection(conn.ID, map[string]any{"db_type": tc.product}))
			query := fmt.Sprintf("connection_id=%d&namespace=Sales", conn.ID)
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			mock.ExpectQuery(tc.access).WithArgs("Sales").WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Sales"))
			mock.ExpectQuery(tc.tables).WithArgs("Sales").WillReturnRows(sqlmock.NewRows([]string{"name"}))
			mock.ExpectClose()
			response := schemaTablesRequest(1, query, func(selected *store.Connection) (*sql.DB, error) {
				require.Equal(t, tc.database, selected.Database)
				return db, nil
			})
			require.Equal(t, 200, response.Code, response.Body.String())
			require.JSONEq(t, "[]", response.Body.String())
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestSchemaCompareTablesRedactsAccessErrors(t *testing.T) {
	conn := seedDatabaseConnection(t)
	query := fmt.Sprintf("connection_id=%d&catalog=Other&namespace=public", conn.ID)
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	mock.ExpectQuery("has_schema_privilege").WillReturnError(errors.New("denied " + conn.Password))
	mock.ExpectClose()
	response := schemaTablesRequest(1, query, func(*store.Connection) (*sql.DB, error) { return db, nil })
	require.Equal(t, 502, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), conn.Password)
	require.Contains(t, response.Body.String(), "denied")
	require.NoError(t, mock.ExpectationsWereMet())
}
