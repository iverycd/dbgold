package target

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	xg "gitee.com/XuguDB/go-xugu-driver"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestPGXuguPreparedBatchKeepsPGBitsBinaryAndExactNumeric(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "S"}
	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{
		{Name: "B", DataType: "bit", Length: 5}, {Name: "V", DataType: "bytea"}, {Name: "N", DataType: "numeric", Precision: 24, Scale: 3}, {Name: "T", DataType: "text", IsNullable: true},
	}}
	ctx := t.Context()
	require.NoError(t, w.PreparePGXugu(ctx, info, nil, false))
	cols := []string{"B", "V", "N", "T"}
	mock.ExpectBegin()
	query := regexp.QuoteMeta(`INSERT INTO "S"."T" ("B", "V", "N", "T") VALUES (B'00110',X'',?,''),(B'00001',?,?,?)`)
	mock.ExpectExec(query).WithArgs("9007199254740993.220", []byte{0, 255}, "-0.010", nil).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	batch := [][]any{{[]byte("00110"), []byte{}, "9007199254740993.220", ""}, {[]byte("00001"), []byte{0, 255}, "-0.01", nil}}
	require.NoError(t, w.CopyData(ctx, "T", cols, nil, batch))
	mock.ExpectBegin()
	server := &xg.ServerError{Code: "E12008"}
	mock.ExpectExec(query).WillReturnError(server)
	mock.ExpectRollback()
	err = w.CopyData(ctx, "T", cols, nil, batch)
	require.True(t, errors.Is(err, server))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGXuguAppendPartialUniqueKey(t *testing.T) {
	table := source.PGTable{Indexes: []source.IndexInfo{{
		IsUnique: true, Method: "btree", Columns: []string{"BatchGuid", "ProvinceCode"}, PGXuguNullFilteredUnique: true,
		PG: &source.PGIndexMetadata{Valid: true, Immediate: true, KeyCount: 2, Predicate: `("BatchGuid" IS NOT NULL)`},
	}}}
	targetKeys := `"batchguid" ASC,"provincecode" ASC`
	require.True(t, pgXuguMatchKey(table, strings.ToLower, targetKeys, false))
	require.False(t, pgXuguMatchKey(table, strings.ToLower, targetKeys, true))
	require.False(t, pgXuguMatchKey(table, strings.ToLower, `"provincecode","batchguid"`, false))
	table.Indexes[0].PGXuguNullFilteredUnique = false
	table.Indexes[0].PG.Predicate = `"BatchGuid" IS NULL`
	require.False(t, pgXuguMatchKey(table, strings.ToLower, targetKeys, false))
}

func TestPGXuguAppendScopedConstraintsAndTriggers(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "D"}
	ctx := t.Context()
	table := source.PGTable{Info: source.TableDDLInfo{TableName: "Child", Columns: []source.ColumnInfo{{Name: "Id", DataType: "int4"}}},
		Indexes:     []source.IndexInfo{{TableName: "Child", IndexName: "PK", Columns: []string{"Id"}, IsPrimary: true}},
		ForeignKeys: []source.FKInfo{{TableName: "Child", Columns: []string{"Id"}, RefTable: "Parent", RefColumns: []string{"Id"}, OnDelete: "NO ACTION", OnUpdate: "CASCADE"}},
		Checks:      []source.PGObject{{Name: "positive", Kind: "check", Definition: `CHECK ("Id">0)`}},
	}
	expectTrigger := func(n any) {
		mock.ExpectQuery("SELECT MIN.*ALL_TRIGGERS.*s.SCHEMA_NAME=.+t.TABLE_NAME=").WithArgs("D", "Child").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(n))
	}
	expectTrigger(nil)
	require.NoError(t, w.CheckPGXuguAppend(WithDeferredConstraintChecks(ctx), table, nil))
	expectTrigger("Audit")
	require.ErrorContains(t, w.CheckPGXuguAppend(WithDeferredConstraintChecks(ctx), table, nil), "Audit")
	constraintCols := []string{"name", "type", "def", "schema", "parent", "update", "delete", "match", "deferred", "initial"}
	expectTrigger(nil)
	mock.ExpectQuery("SELECT f.CONS_NAME.*ALL_CONSTRAINTS.*s.SCHEMA_NAME=.+t.TABLE_NAME=").WithArgs("D", "Child").WillReturnRows(sqlmock.NewRows(constraintCols).
		AddRow("pk", "P", `"Id"`, nil, nil, nil, nil, nil, nil, nil).
		AddRow("fk", "F", `("Id")("Id")`, "D", "Parent", "c", "n", "U", false, false).
		AddRow("positive", "C", `("Id") > (0)`, nil, nil, nil, nil, nil, nil, nil))
	mock.ExpectQuery("SELECT i.INDEX_NAME.*ALL_INDEXES").WithArgs("D", "Child").WillReturnRows(sqlmock.NewRows([]string{"idx", "keys"}).AddRow("unique", `"Id" ASC`))
	require.NoError(t, w.CheckPGXuguAppend(ctx, table, nil))
	expectTrigger(nil)
	mock.ExpectQuery("SELECT f.CONS_NAME.*ALL_CONSTRAINTS").WithArgs("D", "Child").WillReturnRows(sqlmock.NewRows(constraintCols).
		AddRow("incompatible", "C", `("Id") > (100)`, nil, nil, nil, nil, nil, nil, nil))
	require.ErrorContains(t, w.CheckPGXuguAppend(ctx, table, nil), "incompatible")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGXuguExistingSequenceStepAndClockPrecision(t *testing.T) {
	c := xuguColumn{source: source.ColumnInfo{DataType: "int8", Extra: "auto_increment", XuguIdentityNext: "13", XuguIdentityIncrement: 3}, mapped: "BIGINT", pg: true}
	var d xuguPhysicalColumn
	d.DataType, d.Extra = "BIGINT", "auto_increment"
	d.next.Valid, d.step.Valid, d.cycle.Valid = true, true, true
	d.next.Int64, d.step.Int64 = 16, 3
	require.NoError(t, xuguColumnCompatible(c, d, false))
	d.next.Int64 = 15
	require.ErrorContains(t, xuguColumnCompatible(c, d, false), "续号")
	d = xuguPhysicalColumn{ColumnInfo: source.ColumnInfo{DataType: "DATETIME WITH TIME ZONE", DateTimePrecision: 3}}
	c = xuguColumn{source: source.ColumnInfo{DataType: "timestamptz", DateTimePrecision: 3}, mapped: "DATETIME(3) WITH TIME ZONE", pg: true}
	require.NoError(t, xuguColumnCompatible(c, d, false))
	d.DataType = "DATETIME"
	require.ErrorContains(t, xuguColumnCompatible(c, d, false), "WITH TIME ZONE")
}

func TestPGXuguMetadataScopeAndRebuildNames(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Dst"}
	ctx := t.Context()
	empty, err := w.InspectXuguRebuildForTables(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, empty.Objects)
	mock.ExpectQuery("SHOW cata_case_sensitive").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow(true))
	mock.ExpectQuery(`DBA_OBJECTS.*o\.OBJ_NAME IN \(\?,\?\)`).WithArgs("Dst", "A", "B").WillReturnRows(sqlmock.NewRows([]string{"empty"}))
	mock.ExpectQuery(`DBA_CONSTRAINTS.*cs.SCHEMA_NAME=\? AND c.OBJ_NAME IN \(\?,\?\).*ps.SCHEMA_NAME=\? AND p.OBJ_NAME IN \(\?,\?\)`).WithArgs("Dst", "A", "B", "Dst", "A", "B").WillReturnRows(sqlmock.NewRows([]string{"empty"}))
	mock.ExpectQuery(`DBA_DEPENDS.*r.OBJ_NAME IN \(\?,\?\)`).WithArgs("Dst", "A", "B").WillReturnRows(sqlmock.NewRows([]string{"empty"}))
	catalog, err := w.InspectXuguRebuildForTables(ctx, []string{"A", "B"})
	require.NoError(t, err)
	require.True(t, catalog.Complete)
	mock.ExpectQuery("SELECT MIN.*ALL_TRIGGERS").WithArgs("Dst", "A").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(nil))
	require.NoError(t, w.CheckPGXuguRebuild(WithDeferredConstraintChecks(ctx), "A", []string{"PK_A"}, []string{"A_x"}, true))
	mock.ExpectQuery("SELECT MIN.*ALL_TRIGGERS").WithArgs("Dst", "A").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(nil))
	mock.ExpectQuery(`ALL_CONSTRAINTS.*o.CONS_NAME IN \(\?\) AND t.TABLE_NAME<>\?`).WithArgs("Dst", "PK_A", "A").WillReturnRows(sqlmock.NewRows([]string{"t", "n"}).AddRow("Other", "PK_A"))
	require.ErrorContains(t, w.CheckPGXuguRebuild(ctx, "A", []string{"PK_A"}, nil, true), "已被表 Dst.Other")
	mock.ExpectQuery(`ALL_INDEXES.*o.INDEX_NAME IN \(\?\)`).WithArgs("Dst", "A_x").WillReturnRows(sqlmock.NewRows([]string{"t", "n"}).AddRow("A", "A_x"))
	require.ErrorContains(t, w.CheckPGXuguRebuild(ctx, "A", nil, []string{"A_x"}, false), "已被表 Dst.A")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGXuguRejectsIdentityCollisionAfterPreflight(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "D"}
	ctx := t.Context()
	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{{Name: "Id", DataType: "int4", Extra: "auto_increment", XuguIdentityNext: "10", XuguIdentityIncrement: 3}}}
	catalog := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"name", "type", "scale", "var", "nn", "id", "gen", "ts", "def", "idx", "onnull", "next", "step", "cycle"}).AddRow("Id", "INTEGER", -1, false, true, true, false, nil, nil, 0, 0, 13, 3, false)
	}
	mock.ExpectQuery("SELECT c.COL_NAME").WithArgs("D", "T").WillReturnRows(catalog())
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT MAX("Id") FROM "D"."T"`)).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(19))
	require.ErrorContains(t, w.PreparePGXugu(ctx, info, nil, true), "最大值")
	mock.ExpectQuery("SELECT c.COL_NAME").WithArgs("D", "T").WillReturnRows(catalog())
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT MAX("Id") FROM "D"."T"`)).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(7))
	require.NoError(t, w.PreparePGXugu(ctx, info, nil, true))
	mock.ExpectBegin()
	mock.ExpectRollback()
	require.ErrorContains(t, w.CopyData(ctx, "T", []string{"Id"}, nil, [][]any{{int64(10)}}), "预检续号")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGXuguWritesInstantsWallTimeAndBitWidth(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "D"}
	cols := []string{"instant", "wall", "clock", "code"}
	info := &source.TableDDLInfo{TableName: "Times", Columns: []source.ColumnInfo{
		{Name: cols[0], DataType: "timestamptz", DateTimePrecision: 3},
		{Name: cols[1], DataType: "timestamp", DateTimePrecision: 3},
		{Name: cols[2], DataType: "timetz", DateTimePrecision: 3},
		{Name: cols[3], DataType: "bit", Length: 5},
	}}
	ctx := t.Context()
	require.NoError(t, w.PreparePGXugu(ctx, info, nil, false))
	row := []any{"2024-02-29 00:00:00.001+08", "2024-02-29 00:00:00.001", "01:02:03.009-05", "00001"}
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO "D"."Times" ("instant", "wall", "clock", "code") VALUES (?,?,?,B'00001')`)).
		WithArgs("2024-02-28 16:00:00.001+00:00", "2024-02-29 00:00:00.001", "01:02:03.009-05:00").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(ctx, "Times", cols, nil, [][]any{row}))
	// Source data that no longer fits the validated precision or width must
	// fail the page before any previously parsed row in that page is committed.
	for i, v := range map[int]string{0: "2024-02-29 00:00:00.001001+08", 2: "24:00:00-05", 3: "000001"} {
		modified := append([]any(nil), row...)
		modified[i] = v
		mock.ExpectBegin()
		mock.ExpectRollback()
		require.Error(t, w.CopyData(ctx, "Times", cols, nil, [][]any{row, modified}))
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGXuguNamedIdentityVerifiedAndVariableBitsKeepTheirLength(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	ctx := t.Context()
	w := &XuguWriter{db: db, schema: "S"}
	info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{
		{Name: "ID", DataType: "int4", Extra: "auto_increment", XuguIdentityNext: "11", XuguIdentityKeyName: "uk_ID"},
		{Name: "bits", DataType: "varbit", Length: 500},
	}}
	require.NoError(t, w.PreparePGXugu(ctx, info, nil, false))
	mock.ExpectQuery("SELECT f.CONS_TYPE,f.DEFINE.*f.CONS_NAME=").WithArgs("S", "T", "uk_ID").WillReturnRows(sqlmock.NewRows([]string{"kind", "keys"}).AddRow("U", `"ID"`))
	require.NoError(t, w.VerifyPGXuguIdentityKey(ctx, "T"))
	mock.ExpectQuery("SELECT f.CONS_TYPE,f.DEFINE.*f.CONS_NAME=").WithArgs("S", "T", "uk_ID").WillReturnRows(sqlmock.NewRows([]string{"kind", "keys"}).AddRow("U", `"bits"`))
	require.ErrorContains(t, w.VerifyPGXuguIdentityKey(ctx, "T"), "键列")
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO "S"."T" ("ID", "bits") VALUES (?,B''),(?,B'001'),(?,B'0')`)).WithArgs(int64(1), int64(2), int64(3)).WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectCommit()
	require.NoError(t, w.CopyData(ctx, "T", []string{"ID", "bits"}, nil, [][]any{{1, ""}, {2, "001"}, {3, "0"}}))
	unique := source.IndexInfo{TableName: "T", IndexName: "uref", Columns: []string{"ID"}, IsUnique: true, PG: &source.PGIndexMetadata{KeyCount: 1, Valid: true, Immediate: true, Validated: true, ConstraintType: "u"}}
	serverErr := &xg.ServerError{Code: "E12008"}
	mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "S"."T" ADD CONSTRAINT "uref" UNIQUE ("ID")`)).WillReturnError(serverErr)
	require.ErrorIs(t, w.CreateIndex(ctx, unique), serverErr)
	require.NoError(t, mock.ExpectationsWereMet())
}
