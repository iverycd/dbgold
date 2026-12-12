package target

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/failure"
	"github.com/DATA-DOG/go-sqlmock"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

const sqlServerMySQLModes = "STRICT_ALL_TABLES,NO_AUTO_VALUE_ON_ZERO,NO_BACKSLASH_ESCAPES"

func sqlServerMySQLWriter(t *testing.T, mode string, packet int64) (*MySQLWriter, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		db.Close()
	})
	mock.ExpectQuery("SELECT @@SESSION.sql_mode,@@SESSION.max_allowed_packet").
		WillReturnRows(sqlmock.NewRows([]string{"mode", "packet"}).AddRow(mode, packet))
	return &MySQLWriter{db: db, schema: "dst", srcType: "sqlserver"}, mock
}

func TestSQLServerMySQLStrictMultiRowInsert(t *testing.T) {
	w, mock := sqlServerMySQLWriter(t, "ANSI_QUOTES", 4<<20)
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs("ANSI_QUOTES," + sqlServerMySQLModes).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectBegin()
	mock.ExpectPrepare("INSERT INTO `dst`.`T``x` (`Id`, `Key`, `Time`, `Text`) VALUES (?, ?, ?, ?), (?, ?, ?, ?)").
		WillBeClosed().ExpectExec().
		WithArgs(int64(0), "00112233-4455-6677-8899-AABBCCDDEEFF", "00:00:00.000000", "A\x00B",
			int64(1), nil, "12:00:00.123456", "").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs("ANSI_QUOTES").WillReturnResult(sqlmock.NewResult(0, 0))
	guid := []byte{0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	err := w.CopyData(t.Context(), "T`x", []string{"Id", "Key", "Time", "Text"},
		[]string{"INT", "UNIQUEIDENTIFIER", "TIME", "NVARCHAR"}, [][]any{
			{int64(0), guid, time.Time{}, []byte("A\x00B")},
			{int64(1), nil, time.Date(1, 1, 1, 12, 0, 0, 123456000, time.UTC), ""},
		})
	require.NoError(t, err)
}

func TestSQLServerMySQLRowLimitReusesStatementWithinPage(t *testing.T) {
	w, mock := sqlServerMySQLWriter(t, sqlServerMySQLModes, 4<<20)
	mock.ExpectBegin()
	const one = "INSERT INTO `dst`.`T` (`Id`) VALUES (?)"
	stmt := mock.ExpectPrepare(one + strings.Repeat(", (?)", 499)).WillBeClosed()
	for range 40 {
		stmt.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 500))
	}
	mock.ExpectPrepare(one).WillBeClosed().ExpectExec().WithArgs(int64(20000)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	rows := make([][]any, 20001)
	for i := range rows {
		rows[i] = []any{int64(i)}
	}
	require.NoError(t, w.CopyData(t.Context(), "T", []string{"Id"}, []string{"BIGINT"}, rows))
}

func TestSQLServerMySQLParameterLimit(t *testing.T) {
	w, mock := sqlServerMySQLWriter(t, sqlServerMySQLModes, 4<<20)
	const width = 512
	columns, types, names := make([]string, width), make([]string, width), make([]string, width)
	for i := range columns {
		columns[i] = fmt.Sprintf("c%d", i)
		types[i], names[i] = "INT", "`"+columns[i]+"`"
	}
	rows := make([][]any, 128) // 128 * 512 exceeds the unsigned 16-bit argument count.
	for i := range rows {
		rows[i] = make([]any, width)
	}
	tuple := "(" + strings.Repeat("?, ", width-1) + "?)"
	one := "INSERT INTO `dst`.`T` (" + strings.Join(names, ", ") + ") VALUES " + tuple
	mock.ExpectBegin()
	mock.ExpectPrepare(one + strings.Repeat(", "+tuple, 126)).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 127))
	mock.ExpectPrepare(one).ExpectExec().WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(t.Context(), "T", columns, types, rows))
}

func TestSQLServerMySQLPacketSplitRollsBackPageAndKeepsDriverError(t *testing.T) {
	w, mock := sqlServerMySQLWriter(t, "", 1024)
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs(sqlServerMySQLModes).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectBegin()
	const one = "INSERT INTO `dst`.`T` (`v`) VALUES (?)"
	small, big := strings.Repeat("字", 80), strings.Repeat("a", 800)
	mock.ExpectPrepare(one+", (?)").ExpectExec().WithArgs(small, small).WillReturnResult(sqlmock.NewResult(0, 2))
	cause := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry for key 'v'"}
	mock.ExpectPrepare(one).ExpectExec().WithArgs(big).WillReturnError(cause)
	mock.ExpectRollback()
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs("").WillReturnResult(sqlmock.NewResult(0, 0))
	err := w.CopyData(t.Context(), "T", []string{"v"}, []string{"NVARCHAR"}, [][]any{{small}, {small}, {big}, {"not sent"}})
	require.ErrorIs(t, err, cause)
	require.ErrorContains(t, err, "第 3 行")
	require.Equal(t, &failure.DriverError{Code: "1062", Message: cause.Message}, failure.DriverDiagnostic(err))
}

func TestSQLServerMySQLHonorsSmallerClientPacket(t *testing.T) {
	w, mock := sqlServerMySQLWriter(t, sqlServerMySQLModes, 4<<20)
	w.clientMaxPacket = 1024
	mock.ExpectBegin()
	stmt := mock.ExpectPrepare("INSERT INTO `dst`.`T` (`v`) VALUES (?)")
	data := []byte(strings.Repeat("a", 520))
	stmt.ExpectExec().WithArgs(data).WillReturnResult(sqlmock.NewResult(0, 1))
	stmt.ExpectExec().WithArgs(data).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(t.Context(), "T", []string{"v"}, []string{"VARBINARY"}, [][]any{{data}, {data}}))
}

func TestSQLServerMySQLRestoreAfterCancellationDiscardsDirtyConnection(t *testing.T) {
	w, mock := sqlServerMySQLWriter(t, "ANSI_QUOTES", 1024)
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs("ANSI_QUOTES," + sqlServerMySQLModes).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs("ANSI_QUOTES").WillReturnError(errors.New("restore failed"))
	ctx, cancel := context.WithCancel(t.Context())
	_, _, restore, err := w.sqlServerMySQLSession(ctx)
	cancel()
	require.NoError(t, err)
	restore()
	require.Zero(t, w.db.Stats().OpenConnections)
}

func TestSQLServerMySQLConversionFailureRollsBackEarlierChunks(t *testing.T) {
	w, mock := sqlServerMySQLWriter(t, sqlServerMySQLModes, 4<<20)
	mock.ExpectBegin()
	mock.ExpectPrepare("INSERT INTO `dst`.`T` (`Id`) VALUES (?)" + strings.Repeat(", (?)", 499)).
		ExpectExec().WillReturnResult(sqlmock.NewResult(0, 500))
	mock.ExpectRollback()
	rows := make([][]any, 501)
	for i := range rows {
		rows[i] = []any{nil}
	}
	rows[500][0] = []byte{1, 2}
	err := w.CopyData(t.Context(), "T", []string{"Id"}, []string{"UNIQUEIDENTIFIER"}, rows)
	require.ErrorContains(t, err, "表 T 列 Id 批内第 501 行")
	require.Nil(t, failure.DriverDiagnostic(err))
}

func TestSQLServerMySQLCommitErrorKeepsDriverDiagnostic(t *testing.T) {
	w, mock := sqlServerMySQLWriter(t, sqlServerMySQLModes, 4<<20)
	mock.ExpectBegin()
	mock.ExpectPrepare("INSERT INTO `dst`.`T` (`v`) VALUES (?)").ExpectExec().WithArgs(int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	cause := &mysql.MySQLError{Number: 1213, Message: "Deadlock"}
	mock.ExpectCommit().WillReturnError(cause)
	err := w.CopyData(t.Context(), "T", []string{"v"}, []string{"BIT"}, [][]any{{true}})
	require.ErrorIs(t, err, cause)
	require.Equal(t, &failure.DriverError{Code: "1213", Message: cause.Message}, failure.DriverDiagnostic(err))
}
