package target

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/repair"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestTargetDDLErrorRecordsOnlyExecutedDriverFailure(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	ddl := "CREATE TABLE users (id bogus)"
	original := &mysql.MySQLError{Number: 1064, SQLState: [5]byte{'4', '2', '0', '0', '0'}, Message: "original syntax error"}

	var events []repair.Event
	ctx := repair.WithObserver(t.Context(), func(event repair.Event) error {
		events = append(events, event)
		return nil
	})
	mock.ExpectExec(ddl).WillReturnError(original)
	_, err = execObserved(ctx, db, ddl)
	require.ErrorIs(t, err, original)
	require.Equal(t, original.Error(), err.Error())
	require.Len(t, events, 2)
	require.Nil(t, events[0].DriverError)
	require.Equal(t, &failure.DriverError{Message: original.Message, Code: "1064", SQLState: "42000"}, events[1].DriverError)

	// A repair ledger can use the same SQL driver as the target database.
	// An error before the target statement is sent belongs only to that ledger.
	ctx = repair.WithObserver(t.Context(), func(repair.Event) error { return original })
	_, err = execObserved(ctx, db, ddl)
	require.ErrorIs(t, err, original)
	require.Nil(t, failure.DriverDiagnostic(err))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRepairUnitDriverDiagnosticsAndCommit(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	original := &pq.Error{Code: "23505", Message: "duplicate on commit", Detail: "driver detail", Column: "id"}
	mock.ExpectCommit().WillReturnError(original)
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	units := []repair.Unit{{SQL: "CREATE TABLE t (id int)", Status: "pending", Selected: true}}
	err = runRepairSteps(t.Context(), units, []int{0}, tx, func(int) error { return nil }, nil)
	require.ErrorIs(t, err, original)
	require.Equal(t, "unknown", units[0].Status)
	require.Equal(t, &failure.DriverError{Message: original.Message, Detail: original.Detail, SQLState: "23505", Column: "id"}, units[0].DriverError)

	// A catalog validation failure may also come from the database driver.
	// A previous execution diagnostic must not survive that newer failure.
	err = runRepairSteps(t.Context(), units, []int{0}, nil, func(int) error { return original }, nil)
	require.ErrorIs(t, err, original)
	require.Nil(t, units[0].DriverError)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTargetDriverDiagnosticsIntegration(t *testing.T) {
	t.Run("MySQL DDL and insert", func(t *testing.T) {
		dsn := os.Getenv("DBGOLD_PGMYSQL_TARGET_DSN")
		if dsn == "" {
			t.Skip("set DBGOLD_PGMYSQL_TARGET_DSN for the disposable MySQL fixture")
		}
		name := fmt.Sprintf("target_driver_%d", time.Now().UnixNano())
		writer, err := NewMySQL(dsn, name, ConnPoolConfig{})
		require.NoError(t, err)
		defer writer.Close()
		ctx := t.Context()
		schema := writer.Dialect().QuoteIdent(name)
		_, err = writer.db.ExecContext(ctx, "CREATE DATABASE "+schema)
		require.NoError(t, err)
		defer writer.db.ExecContext(context.Background(), "DROP DATABASE "+schema)
		table := writer.Dialect().QualifyTable(name, "t")
		err = writer.CreateTable(ctx, []dialect.Statement{{SQL: "CREATE TABLE " + table + " (id INT PRIMARY KEY, id INT)"}})
		require.Error(t, err)
		require.NotNil(t, failure.DriverDiagnostic(err))
		require.Equal(t, "1060", failure.DriverDiagnostic(err).Code)
		require.ErrorContains(t, err, "执行 MySQL DDL")

		err = writer.CreateTable(ctx, []dialect.Statement{{SQL: "CREATE TABLE " + table + " (id INT PRIMARY KEY)"}})
		require.NoError(t, err)
		require.NoError(t, writer.CopyData(ctx, "t", []string{"id"}, []string{"int"}, [][]any{{1}}))
		err = writer.CopyData(ctx, "t", []string{"id"}, []string{"int"}, [][]any{{1}})
		require.Error(t, err)
		require.NotNil(t, failure.DriverDiagnostic(err))
		require.Equal(t, "1062", failure.DriverDiagnostic(err).Code)
	})

	t.Run("PostgreSQL COPY flush", func(t *testing.T) {
		dsn := os.Getenv("DBGOLD_PGMYSQL_SOURCE_DSN")
		if dsn == "" {
			t.Skip("set DBGOLD_PGMYSQL_SOURCE_DSN for the disposable PostgreSQL fixture")
		}
		name := fmt.Sprintf("target_driver_%d", time.Now().UnixNano())
		writer, err := NewPostgres(dsn, name, ConnPoolConfig{})
		require.NoError(t, err)
		defer writer.Close()
		ctx := t.Context()
		schema := writer.Dialect().QuoteIdent(name)
		_, err = writer.db.ExecContext(ctx, "CREATE SCHEMA "+schema)
		require.NoError(t, err)
		defer writer.db.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		table := writer.Dialect().QualifyTable(name, "t")
		err = writer.CreateTable(ctx, []dialect.Statement{{SQL: "CREATE TABLE " + table + " (id INTEGER NOT NULL)"}})
		require.NoError(t, err)
		err = writer.CopyData(ctx, "t", []string{"id"}, []string{"int"}, [][]any{{nil}})
		require.Error(t, err)
		d := failure.DriverDiagnostic(err)
		require.NotNil(t, d)
		require.Equal(t, "23502", d.SQLState)
		require.Contains(t, d.Context, "COPY t, line 1")
		require.Equal(t, "id", d.Column)
	})
}
