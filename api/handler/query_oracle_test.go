package handler

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

type oracleOutputRecorder struct {
	sets     [][]string
	values   [][][]any
	commands []int64
}

func (r *oracleOutputRecorder) columns(names, _ []string) error {
	r.sets = append(r.sets, names)
	r.values = append(r.values, nil)
	return nil
}
func (r *oracleOutputRecorder) row(row []any) error {
	last := len(r.values) - 1
	r.values[last] = append(r.values[last], append([]any(nil), row...))
	return nil
}
func (r *oracleOutputRecorder) command(n int64) error { r.commands = append(r.commands, n); return nil }

func TestOracleWorksheetProcedureKeepsResultSetOrder(t *testing.T) {
	const statement = "BEGIN test_results; END;"
	db, m, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m.ExpectQuery(statement).WillReturnRows(sqlmock.NewRows([]string{"A"}).AddRow("first"), sqlmock.NewRows([]string{"B", "C"}).AddRow("second", 2), sqlmock.NewRows([]string{"EMPTY"})).RowsWillBeClosed()
	out := &oracleOutputRecorder{}
	if err = runOracleWorksheetProcedure(context.Background(), db, statement, out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.sets, [][]string{{"A"}, {"B", "C"}, {"EMPTY"}}) || len(out.commands) != 0 || len(out.values[2]) != 0 || out.values[0][0][0] != "first" || out.values[1][0][0] != "second" {
		t.Fatal(out)
	}
	m.ExpectQuery("BEGIN NULL; END;").WillReturnRows(sqlmock.NewRows([]string{})).RowsWillBeClosed()
	out = &oracleOutputRecorder{}
	if err = runOracleWorksheetProcedure(context.Background(), db, "BEGIN NULL; END;", out); err != nil || !reflect.DeepEqual(out.commands, []int64{-1}) || len(out.sets) != 0 {
		t.Fatal(out, err)
	}
	msg := errors.New("ORA-20001: worksheet test")
	m.ExpectQuery(statement).WillReturnError(msg)
	if err = runOracleWorksheetProcedure(context.Background(), db, statement, &oracleOutputRecorder{}); !errors.Is(err, msg) {
		t.Fatal(err)
	}
	if err = m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestOracleWorksheetProcedureCancelAndDispatch(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want bool
	}{{"BEGIN NULL; END;", true}, {"DECLARE n PLS_INTEGER; BEGIN n:=1; END;", true}, {"CALL app_proc()", true}, {"CREATE PROCEDURE p AS BEGIN NULL; END;", false}, {"SELECT 1 FROM dual", false}} {
		b, err := queryBatches(tc.sql, "oracle", "script", 0)
		if err != nil || len(b) != 1 || isOracleWorksheetProcedure(b[0]) != tc.want {
			t.Fatalf("%s: %+v %v", tc.sql, b, err)
		}
	}
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m.ExpectQuery("BEGIN wait_proc").WillDelayFor(time.Second).WillReturnRows(sqlmock.NewRows(nil))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err = runOracleWorksheetProcedure(ctx, db, "BEGIN wait_proc; END;", &oracleOutputRecorder{}); err == nil || ctx.Err() == nil {
		t.Fatal(err)
	}
	if err = m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A dedicated Oracle 12.1+ DSN can verify the driver's native TTC path. The
// anonymous block reads DUAL and creates no schema objects or persisted data.
func TestOracleWorksheetImplicitResultsIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_WORKSHEET_ORACLE_TEST_DSN")
	if dsn == "" {
		t.Skip("dedicated Oracle 12c+ test DSN not configured")
	}
	db, err := sql.Open("oracle", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const text = `DECLARE a SYS_REFCURSOR; b SYS_REFCURSOR; c SYS_REFCURSOR;
BEGIN
 OPEN a FOR SELECT TO_CHAR(LEVEL) AS FIRST_ID FROM dual CONNECT BY LEVEL<=1200;
 DBMS_SQL.RETURN_RESULT(a);
 OPEN b FOR SELECT 'B' AS PREFIX,'C' AS SUFFIX FROM dual;
 DBMS_SQL.RETURN_RESULT(b);
 OPEN c FOR SELECT 'D' AS NO_MATCH FROM dual WHERE 1=0;
 DBMS_SQL.RETURN_RESULT(c);
END;`
	out := &oracleOutputRecorder{}
	if err = runOracleWorksheetProcedure(ctx, conn, text, out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.sets, [][]string{{"FIRST_ID"}, {"PREFIX", "SUFFIX"}, {"NO_MATCH"}}) || len(out.values[0]) != 1200 || out.values[0][1199][0] != "1200" || len(out.values[1]) != 1 || len(out.values[2]) != 0 {
		t.Fatal("implicit cursors or their fetch state were lost")
	}
	out = &oracleOutputRecorder{}
	if err = runOracleWorksheetProcedure(ctx, conn, "BEGIN NULL; END;", out); err != nil || len(out.commands) != 1 {
		t.Fatal(out, err)
	}
}

type blockedOracleFetch struct {
	net.Conn
	started chan struct{}
}

func (w *blockedOracleFetch) execute(context.Context, queryBatch, worksheetOutput) error {
	close(w.started)
	var b [1]byte
	_, err := w.Read(b[:])
	return err
}
func (w *blockedOracleFetch) transaction() string { return "idle" }
func (w *blockedOracleFetch) close()              { _ = w.Close() }
func TestOracleWorksheetCancelInterruptsBlockedFetch(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	fetch := &blockedOracleFetch{Conn: conn, started: make(chan struct{})}
	w := &cancellableOracleWorksheet{worksheetBackend: fetch, transport: &oracleWorksheetTransport{conn: conn}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.execute(ctx, queryBatch{}, &oracleOutputRecorder{}) }()
	<-fetch.started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt an in-flight fetch")
	}
}
