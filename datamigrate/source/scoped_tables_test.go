package source

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestMongoExactTableSelectionsBindNames(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	names := []string{"O'Reilly", "下单"}
	for _, tc := range []struct {
		query string
		list  func() ([]string, error)
	}{
		{`TABLE_SCHEMA = \? AND TABLE_TYPE = 'BASE TABLE' AND TABLE_NAME IN \(\?,\?\)`, func() ([]string, error) {
			return (&MySQLReader{db: db, dbName: "db"}).ListTablesByName(t.Context(), names)
		}},
		{`OWNER = :1 AND TABLE_NAME IN \(:2,:3\)`, func() ([]string, error) {
			return (&OracleReader{db: db, owner: "db"}).ListTablesByName(t.Context(), names)
		}},
		{`OWNER = \? AND TABLE_NAME IN \(\?,\?\)`, func() ([]string, error) {
			return (&DaMengReader{db: db, schema: "db"}).ListTablesByName(t.Context(), names)
		}},
	} {
		mock.ExpectQuery(tc.query).WithArgs("db", names[0], names[1]).WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).AddRow(names[1]).AddRow(names[0])).RowsWillBeClosed()
		got, err := tc.list()
		require.NoError(t, err)
		require.Equal(t, names, got)
	}
	f := newOscarRootFixture([][]any{{names[1]}, {names[0]}})
	got, err := (&OscarReader{bridge: f, session: 1, schema: "db"}).ListTablesByName(t.Context(), names)
	require.NoError(t, err)
	require.Equal(t, names, got)
	require.Equal(t, [][]string{{"db", names[0], names[1]}}, f.argsBound)
	require.Contains(t, f.queriesBound[0], "c.RELNAME IN (?,?)")
	require.NotContains(t, f.queriesBound[0], names[0])
}
