package target

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

const nativeMySQLSettings = "SET SESSION sql_mode=?, SESSION time_zone=?, SESSION foreign_key_checks=?, SESSION unique_checks=?"

func nativeCopyWriter(t *testing.T, mode, zone string, checks, packet int) (*MySQLWriter, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		db.Close()
	})
	mock.ExpectQuery("SELECT @@SESSION.sql_mode,@@SESSION.max_allowed_packet,@@SESSION.time_zone,@@SESSION.foreign_key_checks,@@SESSION.unique_checks").
		WillReturnRows(sqlmock.NewRows([]string{"mode", "packet", "zone", "fk", "uk"}).AddRow(mode, packet, zone, checks, checks))
	return &MySQLWriter{db: db, schema: "dst", srcType: "mysql"}, mock
}

func TestNativeMySQLCopyBindingsAndSession(t *testing.T) {
	const original = "STRICT_TRANS_TABLES,NO_ZERO_DATE,NO_ZERO_IN_DATE,TRADITIONAL,NO_ENGINE_SUBSTITUTION"
	w, mock := nativeCopyWriter(t, original, "+03:00", 0, 4<<20)
	mock.ExpectExec(nativeMySQLSettings).WithArgs("STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION,"+sqlServerMySQLModes, "+00:00", 1, 1).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectBegin()
	const tuple = "(?, CAST(? AS UNSIGNED), CAST(? AS UNSIGNED), CAST(? AS UNSIGNED), CONVERT(? USING utf8mb4), ST_GeomFromWKB(?, ?), ?)"
	high := []byte("18446744073709551615")
	wkb := []byte{1, 1, 0, 0, 0, 0, 1, 2, 3}
	mock.ExpectPrepare("INSERT INTO `dst`.`T``x` (`id`, `bits`, `enum`, `set`, `doc`, `point`, `txt`) VALUES "+tuple+", "+tuple).
		WillBeClosed().ExpectExec().WithArgs(0, high, 2, 3, []byte("{}"), wkb, 4326, []byte("a\x00b"), 1, nil, nil, nil, nil, nil, nil, []byte{}).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	mock.ExpectExec(nativeMySQLSettings).WithArgs(original, "+03:00", 0, 0).WillReturnResult(sqlmock.NewResult(0, 0))
	cols := []string{"id", "bits", "enum", "set", "doc", "point", "txt"}
	types := []string{"bigint", "bit", "enum", "set", "json", "point", "varchar"}
	for i := range types {
		types[i] = source.NativeMySQLTypePrefix + types[i]
	}
	require.NoError(t, w.CopyData(t.Context(), "T`x", cols, types, [][]any{
		{0, high, 2, 3, []byte("{}"), append([]byte{0, 0, 16, 230}, wkb...), []byte("a\x00b")},
		{1, nil, nil, nil, nil, nil, []byte{}},
	}))
}

func TestNativeMySQLCopyChunkFailureRollsBackWholePage(t *testing.T) {
	w, mock := nativeCopyWriter(t, sqlServerMySQLModes, "+00:00", 1, 4<<20)
	mock.ExpectBegin()
	const first = "INSERT INTO `dst`.`T` (`id`) VALUES (?)"
	p := mock.ExpectPrepare(first + strings.Repeat(", (?)", 499)).WillBeClosed()
	p.ExpectExec().WillReturnResult(sqlmock.NewResult(0, 500))
	duplicate := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry for key PRIMARY"}
	p.ExpectExec().WillReturnError(duplicate)
	mock.ExpectRollback()
	rows := make([][]any, 1001)
	for i := range rows {
		rows[i] = []any{i}
	}
	err := w.CopyData(t.Context(), "T", []string{"id"}, []string{"mysql-native:bigint"}, rows)
	require.ErrorIs(t, err, duplicate)
	require.ErrorContains(t, err, "501–1000")
	require.Equal(t, &failure.DriverError{Code: "1062", Message: duplicate.Message}, failure.DriverDiagnostic(err))
}

func TestNativeMySQLCopyRespectsPacketAndRejectsMalformedGeometry(t *testing.T) {
	w, mock := nativeCopyWriter(t, sqlServerMySQLModes, "+00:00", 1, 4<<20)
	w.clientMaxPacket = 1024
	mock.ExpectBegin()
	v := strings.Repeat("x", 600)
	p := mock.ExpectPrepare("INSERT INTO `dst`.`T` (`txt`, `loc`) VALUES (?, ST_GeomFromWKB(?, ?))")
	p.ExpectExec().WithArgs(v, nil, nil).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()
	err := w.CopyData(t.Context(), "T", []string{"txt", "loc"}, []string{"mysql-native:text", "mysql-native:geometry"}, [][]any{{v, nil}, {v, nil}, {v, []byte{1, 2}}})
	require.ErrorContains(t, err, "第 3 行")
	require.ErrorContains(t, err, "SRID")
}

func TestNativeMySQLCopyCancelledSessionIsDiscardedOnRestoreFailure(t *testing.T) {
	w, mock := nativeCopyWriter(t, "", "SYSTEM", 1, 1024)
	mock.ExpectExec(nativeMySQLSettings).WithArgs(sqlServerMySQLModes, "+00:00", 1, 1).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(nativeMySQLSettings).WithArgs("", "SYSTEM", 1, 1).WillReturnError(errors.New("restore failed"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, _, restore, err := w.mysqlInsertSession(ctx, true)
	require.NoError(t, err)
	cancel()
	restore()
	require.Zero(t, w.db.Stats().OpenConnections)
}
