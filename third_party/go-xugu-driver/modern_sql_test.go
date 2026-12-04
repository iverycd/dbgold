package xugu

import (
	"database/sql/driver"
	"testing"

	"gitee.com/XuguDB/go-xugu-driver/types"
)

func TestBindNamedValuesByName(t *testing.T) {
	nvs := []driver.NamedValue{
		{Name: "param", Value: true},
	}
	ps, err := types.BindNamedValues(`insert into t values(:param)`, nvs)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].Name != "param" {
		t.Fatalf("%+v", ps)
	}
}

func TestBindNamedValuesOrdinal(t *testing.T) {
	nvs := []driver.NamedValue{
		{Ordinal: 2, Value: "b"},
		{Ordinal: 1, Value: int64(1)},
	}
	ps, err := types.BindNamedValues(`insert into t values(?,?)`, nvs)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 {
		t.Fatal(len(ps))
	}
}

func TestModernDriverInterfaces(t *testing.T) {
	var c driver.Conn = &Conn{}
	if _, ok := c.(driver.ExecerContext); !ok {
		t.Fatal("ExecerContext")
	}
	if _, ok := c.(driver.QueryerContext); !ok {
		t.Fatal("QueryerContext")
	}
	if _, ok := c.(driver.ConnPrepareContext); !ok {
		t.Fatal("ConnPrepareContext")
	}
	if _, ok := c.(driver.ConnBeginTx); !ok {
		t.Fatal("ConnBeginTx")
	}
	if _, ok := c.(driver.SessionResetter); !ok {
		t.Fatal("SessionResetter")
	}
	if _, ok := c.(driver.Validator); !ok {
		t.Fatal("Validator")
	}
	if _, ok := c.(driver.NamedValueChecker); !ok {
		t.Fatal("NamedValueChecker")
	}
	var st driver.Stmt = &Stmt{}
	if _, ok := st.(driver.StmtExecContext); !ok {
		t.Fatal("StmtExecContext")
	}
	if _, ok := st.(driver.StmtQueryContext); !ok {
		t.Fatal("StmtQueryContext")
	}
}
