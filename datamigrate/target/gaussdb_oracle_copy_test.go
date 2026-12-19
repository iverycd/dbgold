package target

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/valueconv"
	ogpq "gitee.com/opengauss/openGauss-connector-go-pq"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestOracleGaussDBCopyOneTransactionPerPage(t *testing.T) {
	for _, mode := range []string{"stream", "whole page", "CopyData"} {
		t.Run(mode, func(t *testing.T) {
			w, mock := gaussTestWriter(t)
			w.SetSourceType("oracle")
			w.valueConv = valueconv.NewPostgres()
			cols := []string{"Id", "Ts", "Raw"}
			types := []string{"NUMBER", "TIMESTAMP(6)", "BLOB"}
			mock.ExpectBegin()
			stmt := mock.ExpectPrepare(regexp.QuoteMeta(`COPY "App"."T""1" ("Id", "Ts", "Raw") FROM STDIN`)).WillBeClosed()
			// Exercise a partial group after 64 rows, then a new batch.
			rows := make([][]any, 67)
			stamp := time.Date(2026, 6, 7, 8, 9, 10, 123456000, time.UTC)
			for i := range rows {
				raw := []byte{0, 255, byte(i)}
				rows[i] = []any{int64(i), stamp, raw}
				stmt.ExpectExec().WithArgs(int64(i), "2026-06-07 08:09:10.123456", raw).WillReturnResult(sqlmock.NewResult(0, 0))
			}
			stmt.ExpectExec().WithoutArgs().WillReturnResult(sqlmock.NewResult(0, int64(len(rows))))
			mock.ExpectCommit()

			if mode == "CopyData" {
				require.NoError(t, w.CopyData(t.Context(), `T"1`, cols, types, rows))
			} else {
				batches := [][][]any{rows}
				if mode == "stream" {
					batches = [][][]any{rows[:1], rows[1:66], rows[66:]}
				}
				calls := 0
				start := time.Now()
				timing, err := w.CopyOraclePage(t.Context(), `T"1`, cols, types, func() ([][]any, error) {
					calls++
					if calls > len(batches) {
						return nil, nil
					}
					return batches[calls-1], nil
				})
				elapsed := time.Since(start)
				require.NoError(t, err)
				require.Equal(t, len(batches)+1, calls)
				require.Positive(t, timing.Begin)
				require.Positive(t, timing.Convert)
				require.Positive(t, timing.Send)
				require.Positive(t, timing.Sync)
				require.Positive(t, timing.Commit)
				require.LessOrEqual(t, timing.Begin+timing.Convert+timing.Send+timing.Sync+timing.Commit, elapsed)
			}
			for i, row := range rows {
				require.Equal(t, []any{int64(i), stamp, []byte{0, 255, byte(i)}}, row)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

const gaussOracleCopySQL = `COPY "App"."T" ("Id") FROM STDIN`

func TestOracleGaussDBCopyReadFailureOrCancelRollsBack(t *testing.T) {
	for _, cancelDuringRead := range []bool{false, true} {
		name := "read failure"
		if cancelDuringRead {
			name = "cancel at end of page"
		}
		t.Run(name, func(t *testing.T) {
			w, mock := gaussTestWriter(t)
			mock.ExpectBegin()
			stmt := mock.ExpectPrepare(regexp.QuoteMeta(gaussOracleCopySQL)).WillBeClosed()
			stmt.ExpectExec().WithArgs(int64(1)).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectRollback()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sourceErr := errors.New("source cursor failed")
			calls := 0
			timing, err := w.CopyOraclePage(ctx, "T", []string{"Id"}, []string{"NUMBER"}, func() ([][]any, error) {
				calls++
				if calls == 1 {
					return [][]any{{int64(1)}}, nil
				}
				if cancelDuringRead {
					cancel()
					return nil, nil
				}
				return nil, sourceErr
			})
			if cancelDuringRead {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, sourceErr)
			}
			require.Equal(t, 2, calls)
			require.Nil(t, failure.DriverDiagnostic(err))
			require.Zero(t, timing.Sync)
			require.Zero(t, timing.Commit)
			// database/sql may complete a cancelled transaction asynchronously.
			require.Eventually(t, func() bool { return w.PoolStats().InUse == 0 }, time.Second, time.Millisecond)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// Return the number of next() calls before the failing operation.
func expectGaussOracleCopyError(mock sqlmock.Sqlmock, stage string, original error) int {
	begin := mock.ExpectBegin()
	if stage == "begin" {
		begin.WillReturnError(original)
		return 0
	}
	stmt := mock.ExpectPrepare(regexp.QuoteMeta(gaussOracleCopySQL))
	if stage == "prepare" {
		stmt.WillReturnError(original)
		mock.ExpectRollback()
		return 0
	}
	stmt.WillBeClosed()
	stmt.ExpectExec().WithArgs(int64(1)).WillReturnResult(sqlmock.NewResult(0, 0))
	send := stmt.ExpectExec().WithArgs(int64(2))
	if stage == "send" {
		send.WillReturnError(original)
		mock.ExpectRollback()
		return 2
	}
	send.WillReturnResult(sqlmock.NewResult(0, 0))
	sync := stmt.ExpectExec().WithoutArgs()
	if stage == "sync" {
		sync.WillReturnError(original)
		mock.ExpectRollback()
	} else {
		sync.WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectCommit().WillReturnError(original)
	}
	return 3
}

func TestOracleGaussDBCopyPreservesDriverErrors(t *testing.T) {
	for _, stage := range []string{"begin", "prepare", "send", "sync", "commit"} {
		t.Run(stage, func(t *testing.T) {
			w, mock := gaussTestWriter(t)
			original := &ogpq.Error{Code: "23514", Message: "rejected row", Detail: "check failed", Where: "COPY T, line 2", Column: "Id"}
			wantCalls := expectGaussOracleCopyError(mock, stage, original)
			calls := 0
			timing, err := w.CopyOraclePage(t.Context(), "T", []string{"Id"}, []string{"NUMBER"}, func() ([][]any, error) {
				calls++
				if calls > 2 {
					return nil, nil
				}
				return [][]any{{int64(calls)}}, nil
			})
			require.ErrorIs(t, err, original)
			require.Equal(t, original.Error(), err.Error())
			require.Equal(t, &failure.DriverError{Message: original.Message, SQLState: "23514", Detail: original.Detail, Context: original.Where, Column: "Id"}, failure.DriverDiagnostic(err))
			require.Equal(t, wantCalls, calls)
			if stage != "commit" {
				require.Zero(t, timing.Commit)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

type gaussOracleRejectValue struct{ err error }

func (c gaussOracleRejectValue) Convert(value any, _, _ string) (any, error) {
	if value == nil {
		return nil, c.err
	}
	return value, nil
}

func TestOracleGaussDBCopyConversionFailure(t *testing.T) {
	w, mock := gaussTestWriter(t)
	original := errors.New("conversion failed")
	w.valueConv = gaussOracleRejectValue{original}
	mock.ExpectBegin()
	stmt := mock.ExpectPrepare(regexp.QuoteMeta(gaussOracleCopySQL)).WillBeClosed()
	stmt.ExpectExec().WithArgs(int64(1)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	calls := 0
	timing, err := w.CopyOraclePage(t.Context(), "T", []string{"Id"}, []string{"NUMBER"}, func() ([][]any, error) {
		calls++
		if calls == 1 {
			return [][]any{{int64(1)}}, nil
		}
		return [][]any{{nil}}, nil
	})
	require.ErrorIs(t, err, original)
	require.ErrorContains(t, err, "表 T 数据转换失败")
	require.ErrorContains(t, err, "第 1 列 Id (NUMBER)")
	require.Nil(t, failure.DriverDiagnostic(err))
	require.Zero(t, timing.Sync)
	require.Zero(t, timing.Commit)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestOracleGaussDBCopyCancelWaitingForConnection(t *testing.T) {
	w, mock := gaussTestWriter(t)
	w.db.SetMaxOpenConns(1)
	held, err := w.db.Conn(t.Context())
	require.NoError(t, err)
	defer held.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := w.CopyOraclePage(ctx, "T", []string{"ID"}, nil, func() ([][]any, error) {
			return nil, errors.New("read started without a connection")
		})
		done <- err
	}()
	require.Eventually(t, func() bool { return w.PoolStats().WaitCount > 0 }, time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("connection wait ignored cancellation")
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
