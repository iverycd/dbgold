//go:build integration

package xugu

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"
)

func testDSN() string {
	host := getenv("XUGU_TEST_HOST", "192.168.2.216")
	port := getenv("XUGU_TEST_PORT", "5138")
	db := getenv("XUGU_TEST_DATABASE", "SYSTEM")
	user := getenv("XUGU_TEST_USER", "SYSDBA")
	pwd := getenv("XUGU_TEST_PASSWORD", "SYSDBA")
	ssl := os.Getenv("XUGU_TEST_SSL")
	dsn := fmt.Sprintf("IP=%s;Port=%s;DB=%s;User=%s;PWD=%s;AUTO_COMMIT=on", host, port, db, user, pwd)
	if ssl == "on" || ssl == "1" {
		dsn += ";USE_SSL=on"
	}
	return dsn
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func TestIntegrationSmoke(t *testing.T) {
	db, err := sql.Open(DriverName, testDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetConnMaxLifetime(time.Minute)
	if err := db.Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}
	var n int
	if err := db.QueryRow("select 1 from dual").Scan(&n); err != nil {
		t.Fatalf("select 1: %v", err)
	}
	if n != 1 {
		t.Fatalf("got %d", n)
	}

	tbl := fmt.Sprintf("T_GO_SMOKE_%d", time.Now().UnixNano()%1_000_000)
	if _, err := db.Exec("create table " + tbl + "(id int, name varchar(32))"); err != nil {
		t.Fatalf("create: %v", err)
	}
	defer db.Exec("drop table " + tbl)

	if _, err := db.Exec("insert into "+tbl+" values(?,?)", int64(1), "abc"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var name string
	if err := db.QueryRow("select name from "+tbl+" where id=?", int64(1)).Scan(&name); err != nil {
		t.Fatalf("query: %v", err)
	}
	if name != "abc" {
		t.Fatalf("name=%q", name)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("insert into "+tbl+" values(?,?)", int64(2), "tx"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var cnt int
	if err := db.QueryRow("select count(*) from " + tbl).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("after rollback count=%d", cnt)
	}

	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("insert into "+tbl+" values(?,?)", int64(3), "ok"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("select count(*) from " + tbl).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 2 {
		t.Fatalf("after commit count=%d", cnt)
	}

	stmt, err := db.Prepare("select name from " + tbl + " where id=?")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	if err := stmt.QueryRow(int64(1)).Scan(&name); err != nil {
		t.Fatalf("prepare: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("PingContext: %v", err)
	}
	if _, err := db.ExecContext(ctx, "insert into "+tbl+" values(:id,:name)",
		sql.Named("id", int64(10)), sql.Named("name", "named")); err != nil {
		t.Fatalf("ExecContext named: %v", err)
	}
	if err := db.QueryRowContext(ctx, "select name from "+tbl+" where id=?", int64(10)).Scan(&name); err != nil {
		t.Fatalf("QueryRowContext: %v", err)
	}
	if name != "named" {
		t.Fatalf("named insert got %q", name)
	}
	pst, err := db.PrepareContext(ctx, "select name from "+tbl+" where id=?")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	defer pst.Close()
	if err := pst.QueryRowContext(ctx, int64(10)).Scan(&name); err != nil {
		t.Fatalf("Stmt QueryRowContext: %v", err)
	}
	tx2, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx2.ExecContext(ctx, "insert into "+tbl+" values(?,?)", int64(11), "txctx"); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatal(err)
	}

	// ReadOnly: must not open a writable tx if SET TRANSACTION READ ONLY fails.
	txRO, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		// Server rejected ReadOnly — acceptable; must not swallow into writable Begin.
		t.Logf("BeginTx(ReadOnly) rejected (ok): %v", err)
		return
	}
	defer txRO.Rollback()
	if _, err := txRO.ExecContext(ctx, "insert into "+tbl+" values(?,?)", int64(12), "ro"); err == nil {
		t.Fatal("ReadOnly transaction unexpectedly allowed INSERT")
	}
}
