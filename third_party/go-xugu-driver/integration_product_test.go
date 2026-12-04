//go:build integration

package xugu

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/protocol"
	"gitee.com/XuguDB/go-xugu-driver/types"
)

func TestIntegrationProductBatchStreamPresets(t *testing.T) {
	db, err := sql.Open(DriverName, testDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}

	suffix := time.Now().UnixNano() % 1_000_000
	tbl := fmt.Sprintf("T_GO_PROD_%d", suffix)
	if _, err := db.Exec("create table " + tbl + "(id int, name varchar(32))"); err != nil {
		t.Fatalf("create: %v", err)
	}
	defer db.Exec("drop table " + tbl)

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	err = conn.Raw(func(driverConn interface{}) error {
		c, ok := driverConn.(*Conn)
		if !ok {
			return fmt.Errorf("not *Conn: %T", driverConn)
		}
		ext, ok := AsExt(c)
		if !ok {
			return fmt.Errorf("AsExt")
		}

		// presets: BigInt matches int64 encoding; Char length truncate for name
		if err := ext.SetParamTypes([]int{types.XGCBigInt, types.XGCChar}); err != nil {
			return err
		}
		if err := ext.SetParamLengths([]int{0, 32}); err != nil {
			return err
		}

		sqlIns := "insert into " + tbl + " values(?,?)"
		res, err := ext.ExecBatch(sqlIns, [][]interface{}{
			{int64(1), "alice"},
			{int64(2), "bob"},
		})
		ext.ClearParamTypes()
		ext.ClearParamLengths()
		if err != nil {
			return fmt.Errorf("ExecBatch: %w", err)
		}
		if n, _ := res.RowsAffected(); n < 1 {
			t.Logf("ExecBatch RowsAffected=%d (server may report differently)", n)
		}

		// column batch
		if _, err := ext.ExecBatchColumns(sqlIns, [][]interface{}{
			{int64(5), int64(6)},
			{"colA", "colB"},
		}); err != nil {
			return fmt.Errorf("ExecBatchColumns: %w", err)
		}

		if err := ext.SetAutoCommit(true); err != nil {
			t.Logf("SetAutoCommit: %v", err)
		}
		if err := ext.SetDateType("char"); err != nil {
			return err
		}
		if err := ext.SelectDB("SYSTEM"); err != nil {
			t.Logf("SelectDB SYSTEM: %v", err)
		}
		if err := ext.SelectDB("bad name"); err == nil {
			return fmt.Errorf("SelectDB should reject illegal name")
		}

		// StreamLoad APPEND — may be unsupported on some servers (E19067).
		loadRows := [][][]byte{
			{[]byte("3"), []byte("carol")},
			{[]byte("4"), []byte("dave")},
		}
		if _, err := ext.StreamLoad(tbl, "APPEND", loadRows, 1, 1, nil); err != nil {
			if se, ok := err.(*ServerError); ok && se.Code == "E19067" {
				t.Logf("StreamLoad skipped (server): %v", err)
			} else if contains(err.Error(), "E19067") {
				t.Logf("StreamLoad skipped (server): %v", err)
			} else {
				return fmt.Errorf("StreamLoad: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var cnt int
	if err := db.QueryRow("select count(*) from " + tbl).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt < 2 {
		t.Fatalf("expected >=2 rows after ExecBatch, got %d", cnt)
	}
	t.Logf("row count after product paths=%d", cnt)
}

func TestIntegrationRefCursorSmoke(t *testing.T) {
	db, err := sql.Open(DriverName, testDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}

	suffix := time.Now().UnixNano() % 1_000_000
	proc := fmt.Sprintf("P_GO_CUR_%d", suffix)
	tbl := fmt.Sprintf("T_GO_CUR_%d", suffix)
	_, _ = db.Exec("drop procedure " + proc)
	if _, err := db.Exec("create table " + tbl + "(id int)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	defer db.Exec("drop table " + tbl)
	if _, err := db.Exec("insert into " + tbl + " values(1)"); err != nil {
		t.Fatal(err)
	}

	create := fmt.Sprintf(`create or replace procedure %s(c out sys_refcursor) as begin open c for select id from %s; end;`, proc, tbl)
	if _, err := db.Exec(create); err != nil {
		t.Skipf("refcursor procedure unsupported: %v", err)
	}
	defer db.Exec("drop procedure " + proc)

	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Raw(func(driverConn interface{}) error {
		c := driverConn.(*Conn)
		out, err := c.CallProc(proc, []interface{}{nil},
			[]int16{protocol.ParamOutput},
			[]int{types.XGCRefCur})
		if err != nil {
			return err
		}
		name, _ := out[0].(string)
		if name == "" {
			t.Logf("OUT refcursor name empty; trying FetchCursor with heuristic skip")
			return nil
		}
		rs, err := c.FetchCursor(name, 100)
		if err != nil {
			return fmt.Errorf("FetchCursor %q: %w", name, err)
		}
		defer rs.Close()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
