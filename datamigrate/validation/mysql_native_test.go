package validation

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestNativeMySQLValidationUsesBinaryProtocolAndUTC(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	ctx := WithNativeMySQL(t.Context())
	cols := [][]driver.Value{{"Id", "bigint", 20, 0, 0, 0}, {"At", "timestamp", 0, 0, 6, 0}, {"X", "float", 12, 0, 0, 0}, {"Place", "point", 0, 0, 0, 0}, {"Label", "enum", 0, 0, 0, 4}}
	expectMySQLDescribe(mock, cols)
	scan := NewSQLScanner(db, "mysql", "MiXeD")
	meta, err := scan.DescribeValidationTable(ctx, "Rows")
	require.NoError(t, err)
	require.Equal(t, Binary, meta.Columns[3].Kind)
	require.Equal(t, Binary, meta.Columns[4].Kind)
	expectMySQLDescribe(mock, cols)
	mock.ExpectQuery("SELECT @@SESSION.time_zone").WillReturnRows(sqlmock.NewRows([]string{"tz"}).AddRow("SYSTEM"))
	mock.ExpectExec("SET SESSION time_zone=").WillReturnResult(sqlmock.NewResult(0, 0))
	const query = "SELECT CAST(`Id` AS CHAR),CAST(`At` AS CHAR),`X`,CONCAT(UNHEX(LPAD(HEX(ST_SRID(`Place`)),8,'0')),ST_AsBinary(`Place`)),CONCAT(CAST(`Label` AS UNSIGNED),X'00',`Label`) FROM `MiXeD`.`Rows`"
	mock.ExpectPrepare(regexp.QuoteMeta(query)).WillBeClosed().ExpectQuery().RowsWillBeClosed().WillReturnRows(sqlmock.NewRows([]string{"Id", "At", "X", "Place", "Label"}).AddRow("1", "2024-01-01 11:22:33.123456", 0.75, []byte{0, 0, 16, 230, 1}, []byte("1\x00")))
	mock.ExpectExec("SET SESSION time_zone=").WithArgs("SYSTEM").WillReturnError(errors.New("cannot restore"))
	stream, err := scan.OpenValidationScan(ctx, "Rows", meta.Columns)
	require.NoError(t, err)
	row, err := stream.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, []byte("1\x00"), row[4])
	require.ErrorIs(t, stream.Close(), sql.ErrConnDone)
	require.Zero(t, db.Stats().OpenConnections)
	require.NoError(t, mock.ExpectationsWereMet())
}
