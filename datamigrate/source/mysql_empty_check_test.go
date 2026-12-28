package source

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestFirstMySQLEmptyColumn(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	r := &MySQLReader{db: db, dbName: "d`b"}
	cols := []string{"A", "B`C"}
	const query = "SELECT CASE WHEN OCTET_LENGTH(`A`)=0 THEN 0 WHEN OCTET_LENGTH(`B``C`)=0 THEN 1 END FROM `d``b`.`t``1` WHERE OCTET_LENGTH(`A`)=0 OR OCTET_LENGTH(`B``C`)=0 LIMIT 1"
	for _, tc := range []struct {
		rows *sqlmock.Rows
		want string
	}{
		{sqlmock.NewRows([]string{"n"}), ""},
		{sqlmock.NewRows([]string{"n"}).AddRow(1), "B`C"},
	} {
		mock.ExpectQuery(query).WillReturnRows(tc.rows)
		got, err := r.FirstMySQLEmptyColumn(t.Context(), "t`1", cols)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	mock.ExpectQuery(query).WillReturnError(errors.New("read denied"))
	_, err = r.FirstMySQLEmptyColumn(t.Context(), "t`1", cols)
	require.ErrorContains(t, err, "read denied")
	require.NoError(t, mock.ExpectationsWereMet())
}
