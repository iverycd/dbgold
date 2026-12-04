package xugu

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/session"
)

func testOpt() *session.Options {
	return &session.Options{
		Hosts:    []string{"127.0.0.1"},
		Port:     5138,
		Database: "SYSTEM",
		User:     "SYSDBA",
		DateType: "date",
		Loc:      time.Local,
		Version:  "301",
	}
}

func testConn(responses ...[]byte) (*Conn, *protocol.ScriptedTransport) {
	st := protocol.NewScriptedTransport(responses...)
	opt := testOpt()
	sess := session.NewWithTransport(st, opt, "301")
	return &Conn{sess: sess, opt: opt}, st
}

func testConnVer(ver string, responses ...[]byte) (*Conn, *protocol.ScriptedTransport) {
	st := protocol.NewScriptedTransport(responses...)
	opt := testOpt()
	opt.Version = ver
	sess := session.NewWithTransport(st, opt, ver)
	return &Conn{sess: sess, opt: opt}, st
}

func TestBindingExecQueryTable(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "Exec_update",
			run: func(t *testing.T) {
				c, _ := testConn(wireUpdate(3))
				res, err := c.Exec("update t set a=1", nil)
				if err != nil {
					t.Fatal(err)
				}
				n, err := res.RowsAffected()
				if err != nil || n != 3 {
					t.Fatalf("affected %d %v", n, err)
				}
			},
		},
		{
			name: "Exec_server_error",
			run: func(t *testing.T) {
				c, _ := testConn(wireError("E5021 boom"))
				_, err := c.Exec("bad", nil)
				if err == nil || !contains(err.Error(), "E5021") {
					t.Fatalf("want server error got %v", err)
				}
			},
		},
		{
			name: "Exec_rejects_result_set",
			run: func(t *testing.T) {
				c, _ := testConn(wireSelectInt64("id", 1))
				_, err := c.Exec("select 1", nil)
				if !errors.Is(err, errHasResultSet) {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name: "Query_scan_int",
			run: func(t *testing.T) {
				c, _ := testConn(wireSelectInt64("id", 7, 8))
				rows, err := c.Query("select id from t", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				cols := rows.Columns()
				if len(cols) != 1 || cols[0] != "id" {
					t.Fatalf("cols %#v", cols)
				}
				dest := make([]driver.Value, 1)
				if err := rows.Next(dest); err != nil || dest[0].(int64) != 7 {
					t.Fatalf("row1 %v %v", dest[0], err)
				}
				if err := rows.Next(dest); err != nil || dest[0].(int64) != 8 {
					t.Fatalf("row2 %v %v", dest[0], err)
				}
				if err := rows.Next(dest); err != io.EOF {
					t.Fatalf("eof %v", err)
				}
			},
		},
		{
			name: "Query_no_result",
			run: func(t *testing.T) {
				c, _ := testConn(wireUpdate(1))
				_, err := c.Query("update t", nil)
				if !errors.Is(err, errNoResultSet) {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name: "Query_named_args",
			run: func(t *testing.T) {
				c, _ := testConn(wireSelectInt64("n", 1))
				rows, err := c.Query("select n from t where id=:id", []driver.Value{int64(9)})
				if err != nil {
					t.Fatal(err)
				}
				_ = rows.Close()
			},
		},
		{
			name: "LastInsertId_v302",
			run: func(t *testing.T) {
				c, _ := testConnVer("302", wireInsertID(99))
				res, err := c.Exec("insert into t values(1)", nil)
				if err != nil {
					t.Fatal(err)
				}
				id, err := res.LastInsertId()
				if err != nil || id != 99 {
					t.Fatalf("id %d %v", id, err)
				}
			},
		},
		{
			name: "LastInsertId_v301_fallback",
			run: func(t *testing.T) {
				// INSERT I (no identity) then select last_insert_id() result.
				c, _ := testConn(wireInsert301(), wireSelectInt64("last_insert_id()", 42))
				res, err := c.Exec("insert into t values(1)", nil)
				if err != nil {
					t.Fatal(err)
				}
				id, err := res.LastInsertId()
				if err != nil || id != 42 {
					t.Fatalf("id %d %v", id, err)
				}
				// Cached: second call must not consume another wire frame.
				id2, err := res.LastInsertId()
				if err != nil || id2 != 42 {
					t.Fatalf("cached id %d %v", id2, err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

func TestBindingPrepareStmtTable(t *testing.T) {
	t.Run("Prepare_Exec_Close", func(t *testing.T) {
		c, _ := testConn(wireOK(), wireUpdate(1), wireOK())
		st, err := c.Prepare("insert into t values(?)")
		if err != nil {
			t.Fatal(err)
		}
		if st.NumInput() != 1 {
			t.Fatalf("NumInput %d", st.NumInput())
		}
		res, err := st.Exec([]driver.Value{int64(1)})
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("affected %d", n)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err) // idempotent
		}
	})

	t.Run("Prepare_QueryContext", func(t *testing.T) {
		c, _ := testConn(wireOK(), wireSelectChar("name", "ab"), wireOK())
		st, err := c.Prepare("select name from t where id=?")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		rows, err := st.(driver.StmtQueryContext).QueryContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: int64(1)}})
		if err != nil {
			t.Fatal(err)
		}
		dest := make([]driver.Value, 1)
		if err := rows.Next(dest); err != nil || dest[0].(string) != "ab" {
			t.Fatalf("%v %v", dest[0], err)
		}
		_ = rows.Close()
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestBindingPrepareQueryClose(t *testing.T) {
	stTransport := protocol.NewScriptedTransport(wireOK(), wireSelectChar("name", "ab"), wireOK())
	opt := testOpt()
	sess := session.NewWithTransport(stTransport, opt, "301")
	c := &Conn{sess: sess, opt: opt}

	st, err := c.Prepare("select name from t where id=?")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.Query([]driver.Value{int64(1)})
	if err != nil {
		t.Fatal(err)
	}
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil || dest[0].(string) != "ab" {
		t.Fatalf("%v %v", dest[0], err)
	}
	_ = rows.Close()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBindingTxAndBeginTx(t *testing.T) {
	t.Run("Begin_Commit", func(t *testing.T) {
		c, _ := testConn(wireOK(), wireOK())
		tx, err := c.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if !c.inTx {
			t.Fatal("inTx")
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if c.inTx {
			t.Fatal("cleared")
		}
	})

	t.Run("Begin_Rollback", func(t *testing.T) {
		c, _ := testConn(wireOK(), wireOK())
		tx, err := c.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Begin_twice", func(t *testing.T) {
		c, _ := testConn(wireOK())
		if _, err := c.Begin(); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Begin(); !errors.Is(err, errInTx) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("BeginTx_ReadOnly_server_error", func(t *testing.T) {
		c, _ := testConn(wireError("readonly unsupported"))
		_, err := c.BeginTx(context.Background(), driver.TxOptions{ReadOnly: true})
		if err == nil {
			t.Fatal("expected error")
		}
		if c.inTx {
			t.Fatal("must not enter tx after ReadOnly failure")
		}
	})

	t.Run("BeginTx_isolation", func(t *testing.T) {
		c, _ := testConn(wireOK(), wireOK(), wireOK())
		tx, err := c.BeginTx(context.Background(), driver.TxOptions{
			Isolation: driver.IsolationLevel(sql.LevelReadCommitted),
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = tx.Rollback()
	})
}

func TestBindingContextAndSession(t *testing.T) {
	t.Run("ExecContext_QueryContext_PrepareContext", func(t *testing.T) {
		c, _ := testConn(wireUpdate(1), wireSelectInt64("id", 1), wireOK(), wireUpdate(1), wireOK())
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := c.ExecContext(ctx, "update t set a=?", []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}); err != nil {
			t.Fatal(err)
		}
		rows, err := c.QueryContext(ctx, "select id from t", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		pst, err := c.PrepareContext(ctx, "update t set a=?")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pst.(driver.StmtExecContext).ExecContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: int64(2)}}); err != nil {
			t.Fatal(err)
		}
		if err := pst.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ctx_canceled", func(t *testing.T) {
		c, _ := testConn()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.ExecContext(ctx, "x", nil); err == nil {
			t.Fatal("want canceled")
		}
	})

	t.Run("Ping_ResetSession_IsValid", func(t *testing.T) {
		c, _ := testConn(wireSelectInt64("x", 1), wireOK(), wireOK())
		if err := c.Ping(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !c.IsValid() {
			t.Fatal("valid")
		}
		// enter tx then reset
		tx, err := c.Begin()
		if err != nil {
			t.Fatal(err)
		}
		_ = tx // inTx true; ResetSession rolls back
		if err := c.ResetSession(context.Background()); err != nil {
			t.Fatal(err)
		}
		if c.inTx {
			t.Fatal("reset clears tx")
		}
	})

	t.Run("CheckNamedValue", func(t *testing.T) {
		c, _ := testConn()
		if err := c.CheckNamedValue(&driver.NamedValue{Value: int64(1)}); err != nil {
			t.Fatal(err)
		}
		if err := c.CheckNamedValue(&driver.NamedValue{Value: struct{}{}}); err != driver.ErrSkip {
			t.Fatalf("got %v", err)
		}
	})
}

func TestBindingRowsMetaAndMulti(t *testing.T) {
	t.Run("NextResultSet_and_column_types", func(t *testing.T) {
		c, _ := testConn(wireSelectTwoSets())
		rs, err := c.Query("select multi", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		r := rs.(*rows)
		if !r.HasNextResultSet() {
			t.Fatal("want next set")
		}
		if name := r.ColumnTypeDatabaseTypeName(0); name == "" {
			t.Fatal("type name")
		}
		if _, ok := r.ColumnTypeNullable(0); !ok {
			t.Fatal("nullable")
		}
		_ = r.ColumnTypeScanType(0)
		if err := r.NextResultSet(); err != nil {
			t.Fatal(err)
		}
		if r.Columns()[0] != "b" {
			t.Fatalf("cols %#v", r.Columns())
		}
		if _, ok := r.ColumnTypeLength(0); !ok {
			t.Fatal("length")
		}
		if err := r.NextResultSet(); err != io.EOF {
			t.Fatalf("eof %v", err)
		}
	})

	t.Run("ColumnTypePrecisionScale", func(t *testing.T) {
		c, _ := testConn(wireSelectNum("n", 10*256+2, "12.34"))
		rs, err := c.Query("select n", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		r := rs.(*rows)
		p, s, ok := r.ColumnTypePrecisionScale(0)
		if !ok || p != 10 || s != 2 {
			t.Fatalf("ps %d %d %v", p, s, ok)
		}
	})
}

func TestBindingExecBatchAndExt(t *testing.T) {
	// Wire array_count batch → single response
	c, _ := testConn(wireUpdate(2))
	ext, ok := AsExt(c)
	if !ok {
		t.Fatal("AsExt")
	}
	res, err := ext.ExecBatch("insert into t values(?)", [][]interface{}{
		{int64(1)},
		{int64(2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := res.RowsAffected()
	if n != 2 {
		t.Fatalf("total %d", n)
	}
}

func TestBindingClosedConn(t *testing.T) {
	c, _ := testConn(wireOK())
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec("x", nil); !errors.Is(err, errConnClosed) {
		t.Fatalf("got %v", err)
	}
	if c.IsValid() {
		t.Fatal("invalid after close")
	}
}

func TestStmtCheckNamedValue(t *testing.T) {
	c, _ := testConn(wireOK(), wireOK())
	st, err := c.Prepare("select 1")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.(driver.NamedValueChecker).CheckNamedValue(&driver.NamedValue{Value: "ok"}); err != nil {
		t.Fatal(err)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
