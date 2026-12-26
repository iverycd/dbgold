package source

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGGBase8aProductAndScope(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	p := PGProfile{Catalog: "pg_catalog", Product: "postgres", Version: "PostgreSQL 16.6", Fields: map[string]bool{"pg_class.relispartition": true}}
	r := NewPGGBase8aReader(&PostgresReader{schema: "app", db: db, profile: p}, false)
	version, err := r.CheckGBase8aSource(t.Context())
	require.NoError(t, err)
	require.Equal(t, p.Version, version)
	r.profile.Product = "gbase"
	_, err = r.CheckGBase8aSource(t.Context())
	require.Error(t, err)
	r.profile.Product = "postgres"
	r.profile.Version = "PostgreSQL 9.2 (openGauss)"
	_, err = r.CheckGBase8aSource(t.Context())
	require.Error(t, err)
	r.profile = p
	none, err := r.ListTablesByName(t.Context(), []string{})
	require.NoError(t, err)
	require.Empty(t, none)
	mock.ExpectQuery(`^SELECT c.relname FROM .*AND NOT c.relispartition AND c.relname::text=ANY`).WithArgs("app", `{"root"}`).WillReturnRows(sqlmock.NewRows([]string{"relname"}).AddRow("root"))
	tables, err := r.ListTablesByName(t.Context(), []string{"root"})
	require.NoError(t, err)
	require.Equal(t, []string{"root"}, tables)
	mock.ExpectQuery(`^SELECT c.oid,c.relname,c.relkind.*`).WithArgs("app", `{"root"}`).WillReturnRows(pgSnapshotIdentityRows().AddRow(7, "root", "r", false, nil, true, true))
	_, err = r.GetTableSourceDDL(t.Context(), "root")
	require.ErrorContains(t, err, "行级安全")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGGBase8aTransfers(t *testing.T) {
	for _, tc := range []struct {
		typ  string
		p, s int64
		want string
	}{
		{"int2", 0, 0, "SMALLINT"}, {"int4", 0, 0, "INT"}, {"int8", 0, 0, "BIGINT"},
		{"numeric", 30, 0, "DECIMAL(30,0)"}, {"numeric", 3, 5, "DECIMAL(5,5)"}, {"numeric", 8, -2, "BIGINT"},
		{"numeric", 65, 30, "DECIMAL(65,30)"}, {"numeric", 0, 0, "DECIMAL(65,30)"},
		{"bool", 0, 0, "BOOLEAN"}, {"jsonb", 0, 0, "JSON"}, {"bytea", 0, 0, "LONGBLOB"},
		{"timestamptz", 0, 0, "TIMESTAMP"}, {"timestamp", 0, 0, "DATETIME"},
		{"text", 0, 0, "LONGTEXT"}, {"uuid", 0, 0, "VARCHAR"}, {"float4", 0, 0, "FLOAT"}, {"float8", 0, 0, "DOUBLE"},
	} {
		c := ColumnInfo{Name: "col", DataType: tc.typ, Precision: tc.p, Scale: tc.s, TypeSchema: "pg_catalog", TypeKind: "b"}
		require.NoError(t, pg8aColumn(&c, false))
		require.Equal(t, tc.want, pg8aTypeLabel(c), tc.typ)
		if tc.typ == "uuid" {
			require.Equal(t, int64(36), c.Length)
		}
	}
	for _, c := range []ColumnInfo{
		{DataType: "numeric", Precision: 66}, {DataType: "numeric", Precision: 39, Scale: 31},
		{DataType: "interval"}, {DataType: "timetz"}, {DataType: "_int4"}, {DataType: "enum", TypeKind: "e"},
		{DataType: "int4", TypeSchema: "outside"}, {DataType: "int4", TypeKind: "d"},
	} {
		require.Error(t, pg8aColumn(&c, false))
	}
	for _, tc := range []struct{ typ, raw, want string }{
		{"text", `'a''b::c'::text`, "a'b::c"}, {"bool", "false", "0"},
		{"numeric", `'-100000000000000000090.12000'::numeric`, "-100000000000000000090.12"},
		{"timestamptz", `'2026-01-01 03:04:05.123456+08'::timestamp with time zone`, "2025-12-31 19:04:05.123456"},
	} {
		value, ok := pg8aDefault(tc.raw, tc.typ)
		require.True(t, ok, tc.raw)
		require.Equal(t, tc.want, *value)
	}
	for _, expr := range []string{"now()", "nextval('s'::regclass)+1", "1+2", "'NaN'::numeric", "(SELECT 1)"} {
		c := ColumnInfo{DataType: "numeric", Default: &expr}
		require.NoError(t, pg8aColumn(&c, false))
		require.Equal(t, "default_generated", c.Extra, expr)
	}
	amount, date, padded := "1.24", "'infinity'::date", "'价'::bpchar"
	for _, c := range []ColumnInfo{
		{DataType: "numeric", Precision: 3, Scale: 1, Default: &amount},
		{DataType: "date", Default: &date},
	} {
		require.NoError(t, pg8aColumn(&c, false))
		require.Equal(t, "default_generated", c.Extra)
	}
	fixed := ColumnInfo{DataType: "bpchar", Length: 3, Default: &padded}
	require.NoError(t, pg8aColumn(&fixed, false))
	require.Equal(t, "价  ", *fixed.Default)
	require.Equal(t, "'价'::bpchar", padded)
}

func TestPGGBase8aSequenceSafety(t *testing.T) {
	build := func() PGTable {
		return PGTable{
			Info:    TableDDLInfo{TableName: "t", Columns: []ColumnInfo{{Name: "id", DataType: "int8", Extra: "auto_increment"}}},
			Indexes: []IndexInfo{{Columns: []string{"id"}, IsPrimary: true, PG: &PGIndexMetadata{KeyCount: 1, Valid: true, Immediate: true}}},
			Sequences: []PGSequence{{Name: "seq", Increment: 1, Cache: 1, Max: math.MaxInt64,
				SequenceInfo: SequenceInfo{ColumnName: "id", StartValue: 9007199254740993},
				Bindings:     []PGSequenceBinding{{Schema: "app", TableName: "t", ColumnName: "id", Owned: true, Default: "nextval('seq'::regclass)"}}}},
		}
	}
	valid := build()
	next, err := pg8aNextValue(&valid, "app", "id")
	require.NoError(t, err)
	require.Equal(t, "9007199254740993", next)
	for _, mutate := range []func(*PGSequence){
		func(s *PGSequence) { s.Shared = true }, func(s *PGSequence) { s.Cache = 2 },
		func(s *PGSequence) { s.Cycle = true }, func(s *PGSequence) { s.Increment = -1 },
		func(s *PGSequence) { s.Exhausted = true }, func(s *PGSequence) { s.Bindings[0].Owned = false },
		func(s *PGSequence) { s.Bindings[0].Default += "+1" }, func(s *PGSequence) { s.Max = 42 },
		func(s *PGSequence) { s.Unsupported = "permission denied" },
	} {
		tbl := build()
		mutate(&tbl.Sequences[0])
		_, err := pg8aNextValue(&tbl, "app", "id")
		require.Error(t, err)
	}
	valid.Indexes[0].PG.Predicate = "id > 1"
	_, err = pg8aNextValue(&valid, "app", "id")
	require.Error(t, err)
	valid.Info.Columns = append(valid.Info.Columns, ColumnInfo{Name: "second", DataType: "int4", Extra: "auto_increment"})
	r := NewPGGBase8aReader(&PostgresReader{schema: "app"}, false)
	r.tables["t"] = &pg8aTable{PGTable: valid}
	info, err := r.GBase8aTable(t.Context(), "t")
	require.NoError(t, err)
	for _, c := range info.Columns {
		require.Empty(t, c.Extra)
	}
	require.Len(t, r.GBase8aWarnings("t"), 2)
	require.Equal(t, "auto_increment", valid.Info.Columns[0].Extra)
}

func TestPGGBase8aExactLeafStream(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	r := NewPGGBase8aReader(&PostgresReader{schema: "app", db: db}, false)
	cols := []ColumnInfo{{Name: "n", DataType: "numeric", Precision: 30}, {Name: "payload", DataType: "bytea"}}
	r.tables["t"] = &pg8aTable{PGTable: PGTable{Info: TableDDLInfo{TableName: "t", Columns: cols, Partition: &PartitionSpec{Partitions: []Partition{{Schema: `s"2`, Name: "p"}}}}}}
	info, err := r.GBase8aTable(t.Context(), "t")
	require.NoError(t, err)
	const query = `SELECT "n"::pg_catalog.text AS "n", "payload" FROM ONLY "s""2"."p"`
	mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"n", "payload"}).AddRow("9007199254740993.00", []byte{0, 1}).AddRow(nil, []byte{}).AddRow("0", nil)).RowsWillBeClosed()
	var got [][]any
	err = r.StreamGBase8aRows(t.Context(), "t", "p", info.Columns, 1, func(batch [][]any) error { got = append(got, batch...); return nil })
	require.NoError(t, err)
	require.Equal(t, [][]any{{"9007199254740993", []byte{0, 1}}, {nil, []byte{}}, {"0", nil}}, got)
	reject := func([][]any) error { return fmt.Errorf("unexpected batch") }
	err = r.StreamGBase8aRows(t.Context(), "t", "unknown", info.Columns, 1, reject)
	require.ErrorContains(t, err, "不属于")
	for _, v := range []any{"NaN", "Infinity", float64(123.25)} {
		mock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows([]string{"n", "payload"}).AddRow(v, nil)).RowsWillBeClosed()
		err := r.StreamGBase8aRows(t.Context(), "t", "p", info.Columns, 1, reject)
		require.ErrorContains(t, err, "精确值")
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGGBase8aUnboundedNumeric(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	for i, v := range []string{"9007199254740993.000000100", "NaN", "0." + strings.Repeat("0", 30) + "1"} {
		def := "'0.000000123'::numeric"
		r := NewPGGBase8aReader(&PostgresReader{schema: "app", db: db}, false)
		r.tables["t"] = &pg8aTable{PGTable: PGTable{Info: TableDDLInfo{TableName: "t", Columns: []ColumnInfo{{Name: "n", DataType: "numeric", Default: &def}, {Name: "blob", DataType: "bytea"}}}}}
		mock.ExpectQuery(`SELECT "n" FROM "app"."t"`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow([]byte(v)))
		info, err := r.GBase8aTable(t.Context(), "t")
		if i == 0 {
			require.NoError(t, err)
			require.Equal(t, "DECIMAL(29,9)", pg8aTypeLabel(info.Columns[0]))
		} else {
			require.Error(t, err)
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
