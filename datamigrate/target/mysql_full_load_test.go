package target

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/valueconv"
	"github.com/DATA-DOG/go-sqlmock"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

const (
	fullLoadSession = "SELECT @@SESSION.sql_mode,@@SESSION.max_allowed_packet"
	fullLoadModes   = "STRICT_ALL_TABLES,NO_AUTO_VALUE_ON_ZERO"
)

func fullLoadWriter(t *testing.T, src string) (*MySQLWriter, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		db.Close()
	})
	return &MySQLWriter{db: db, schema: "dst", srcType: src, valueConv: valueconv.NewMySQL()}, mock
}

func TestMySQLFullLoadBindingsAndSession(t *testing.T) {
	for _, src := range append(source.PGFamilyProducts(), "oracle", "dameng", "oscar") {
		t.Run(src, func(t *testing.T) {
			w, mock := fullLoadWriter(t, src)
			const original = "ANSI_QUOTES,NO_ZERO_DATE"
			mode := original + "," + fullLoadModes
			if source.IsPGFamily(src) || src == "oscar" {
				mode += ",NO_BACKSLASH_ESCAPES"
			}
			if source.IsPGFamily(src) {
				mock.ExpectQuery(fullLoadSession + ",@@SESSION.time_zone").
					WillReturnRows(sqlmock.NewRows([]string{"mode", "packet", "zone"}).AddRow(original, 4<<20, "+08:00"))
				mock.ExpectExec("SET SESSION sql_mode=?, SESSION time_zone=?").
					WithArgs(mode, "+00:00").WillReturnResult(sqlmock.NewResult(0, 0))
			} else {
				mock.ExpectQuery(fullLoadSession).WillReturnRows(sqlmock.NewRows([]string{"mode", "packet"}).AddRow(original, 4<<20))
				mock.ExpectExec("SET SESSION sql_mode=?").WithArgs(mode).WillReturnResult(sqlmock.NewResult(0, 0))
			}
			stamp := time.Date(2024, 2, 29, 3, 4, 5, 123456000, time.UTC)
			const decimal = "9007199254740993.123456"
			mock.ExpectBegin()
			mock.ExpectPrepare("INSERT INTO `dst`.`T``x` (`id`, `v``al`, `bytes`, `at`) VALUES (?, ?, ?, ?), (?, ?, ?, ?)").
				WillBeClosed().ExpectExec().
				WithArgs(0, decimal, []byte{0, 255}, stamp, 1, nil, []byte{}, nil).
				WillReturnResult(sqlmock.NewResult(0, 2))
			mock.ExpectCommit()
			if source.IsPGFamily(src) {
				mock.ExpectExec("SET SESSION sql_mode=?, SESSION time_zone=?").
					WithArgs(original, "+08:00").WillReturnResult(sqlmock.NewResult(0, 0))
			} else {
				mock.ExpectExec("SET SESSION sql_mode=?").WithArgs(original).WillReturnResult(sqlmock.NewResult(0, 0))
			}
			require.NoError(t, w.CopyData(WithMySQLFullLoad(t.Context()), "T`x", []string{"id", "v`al", "bytes", "at"},
				[]string{"INTEGER", "NUMERIC", "BLOB", "TIMESTAMP"}, [][]any{{0, decimal, []byte{0, 255}, stamp}, {1, nil, []byte{}, nil}}))
		})
	}
}

func TestMySQLFullLoadScope(t *testing.T) {
	w, mock := fullLoadWriter(t, "dameng")
	plain := t.Context()
	all := WithMySQLFullLoad(plain)
	names := []string{"T"}
	some := WithMySQLInnoDBTables(plain, names)
	names[0] = "t"
	const insert = "INSERT INTO `dst`.`T` (`id`) VALUES (?)"
	for _, ctx := range []context.Context{plain, WithMySQLInnoDBTables(all, nil), WithMySQLInnoDBTables(plain, names)} {
		mock.ExpectBegin()
		stmt := mock.ExpectPrepare(insert).WillBeClosed()
		stmt.ExpectExec().WithArgs(1).WillReturnResult(sqlmock.NewResult(0, 1))
		stmt.ExpectExec().WithArgs(2).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		require.NoError(t, w.CopyData(ctx, "T", []string{"id"}, nil, [][]any{{1}, {2}}))
	}
	mock.ExpectQuery(fullLoadSession).WillReturnRows(sqlmock.NewRows([]string{"mode", "packet"}).AddRow(fullLoadModes, 4096))
	mock.ExpectBegin()
	mock.ExpectPrepare(insert+", (?)").WillBeClosed().ExpectExec().WithArgs(1, 2).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(some, "T", []string{"id"}, nil, [][]any{{1}, {2}}))
	require.NoError(t, w.CopyData(all, "T", nil, nil, nil))
	require.ErrorContains(t, w.CopyData(all, "T", nil, nil, [][]any{{}}), "写入列数")
	for _, src := range []string{"mysql", "sqlserver", "unknown"} {
		w.SetSourceType(src)
		require.False(t, w.useMySQLFullLoad(all, "T"))
	}
}

func TestMySQLFullLoadPageRollbackRetainsDriverError(t *testing.T) {
	w, mock := fullLoadWriter(t, "oracle")
	mock.ExpectQuery(fullLoadSession).WillReturnRows(sqlmock.NewRows([]string{"mode", "packet"}).AddRow("", 4<<20))
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs(fullLoadModes).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectBegin()
	stmt := mock.ExpectPrepare("INSERT INTO `dst`.`T` (`id`) VALUES (?)" + strings.Repeat(", (?)", 499)).WillBeClosed()
	stmt.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 500))
	cause := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry for key 'PRIMARY'"}
	stmt.ExpectExec().WillReturnError(cause)
	mock.ExpectRollback()
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs("").WillReturnResult(sqlmock.NewResult(0, 0))
	rows := make([][]any, 1001)
	for i := range rows {
		rows[i] = []any{i}
	}
	err := w.CopyData(WithMySQLFullLoad(t.Context()), "T", []string{"id"}, []string{"NUMBER"}, rows)
	require.ErrorContains(t, err, "501–1000")
	require.ErrorIs(t, err, cause)
	require.Equal(t, &failure.DriverError{Code: "1062", Message: cause.Message}, failure.DriverDiagnostic(err))
}

func TestMySQLFullLoadPacketLimitAndCommitFailure(t *testing.T) {
	for _, smaller := range []string{"server", "client"} {
		t.Run(smaller, func(t *testing.T) {
			w, mock := fullLoadWriter(t, "postgres")
			server := 1024
			if smaller == "client" {
				w.clientMaxPacket, server = 1024, 4<<20
			}
			mock.ExpectQuery(fullLoadSession + ",@@SESSION.time_zone").
				WillReturnRows(sqlmock.NewRows([]string{"mode", "packet", "zone"}).AddRow(sqlServerMySQLModes, server, "+00:00"))
			mock.ExpectBegin()
			stmt := mock.ExpectPrepare("INSERT INTO `dst`.`T` (`txt`) VALUES (?)").WillBeClosed()
			text := strings.Repeat("字", 180)
			for range 2 {
				stmt.ExpectExec().WithArgs(text).WillReturnResult(sqlmock.NewResult(0, 1))
			}
			cause := &mysql.MySQLError{Number: 1213, Message: "Deadlock"}
			mock.ExpectCommit().WillReturnError(cause)
			err := w.CopyData(WithMySQLFullLoad(t.Context()), "T", []string{"txt"}, []string{"text"}, [][]any{{text}, {text}})
			require.ErrorIs(t, err, cause)
			require.Equal(t, &failure.DriverError{Code: "1213", Message: cause.Message}, failure.DriverDiagnostic(err))
		})
	}
}

func TestMySQLFullLoadOscarSingleValueLimit(t *testing.T) {
	w, mock := fullLoadWriter(t, "oscar")
	w.oscarMaxPacket = 1024
	mock.ExpectQuery(fullLoadSession).WillReturnRows(sqlmock.NewRows([]string{"mode", "packet"}).AddRow(sqlServerMySQLModes, 4<<20))
	mock.ExpectBegin()
	mock.ExpectRollback()
	err := w.CopyData(WithMySQLFullLoad(t.Context()), "T", []string{"v"}, []string{"BLOB"}, [][]any{{nil}, {make([]byte, 1025)}})
	require.ErrorContains(t, err, "表 T 列 v 批内第 2 行")
	require.ErrorContains(t, err, "单值为 1025 字节")
	require.ErrorContains(t, err, "max_allowed_packet=1024")
	require.Nil(t, failure.DriverDiagnostic(err))
}

func TestMySQLFullLoadSessionFailureDiscardsConnection(t *testing.T) {
	w, mock := fullLoadWriter(t, "dameng")
	mock.ExpectQuery(fullLoadSession).WillReturnRows(sqlmock.NewRows([]string{"mode", "packet"}).AddRow("", 4<<20))
	cause := errors.New("cannot set strict mode")
	mock.ExpectExec("SET SESSION sql_mode=?").WithArgs(fullLoadModes).WillReturnError(cause)
	err := w.CopyData(WithMySQLFullLoad(t.Context()), "T", []string{"id"}, []string{"INT"}, [][]any{{1}, {2}})
	require.ErrorIs(t, err, cause)
	require.Zero(t, w.db.Stats().OpenConnections)
}
