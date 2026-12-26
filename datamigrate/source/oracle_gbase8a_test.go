package source

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestOracleGBase8aTypes(t *testing.T) {
	for _, tc := range []struct {
		c       ColumnInfo
		want    string
		profile bool
	}{
		{ColumnInfo{DataType: "NUMBER", Precision: 4}, "smallint", false},
		{ColumnInfo{DataType: "NUMBER", Precision: 8, Scale: -1}, "int", false},
		{ColumnInfo{DataType: "NUMBER", Precision: 18}, "bigint", false},
		{ColumnInfo{DataType: "NUMBER", Precision: 19}, "decimal", false},
		{ColumnInfo{DataType: "NUMBER", Precision: 24, Scale: 7}, "decimal", false},
		{ColumnInfo{DataType: "NUMBER"}, "decimal", true},
		{ColumnInfo{DataType: "FLOAT", Precision: 126}, "decimal", true},
		{ColumnInfo{DataType: "BINARY_DOUBLE"}, "double", false},
		{ColumnInfo{DataType: "DATE"}, "datetime", false},
		{ColumnInfo{DataType: "TIMESTAMP(6) WITH LOCAL TIME ZONE", DateTimePrecision: 6}, "timestamp", false},
		{ColumnInfo{DataType: "NVARCHAR2", Length: 3}, "varchar", false},
		{ColumnInfo{DataType: "NCLOB"}, "longtext", false},
		{ColumnInfo{DataType: "BLOB"}, "longblob", false},
		{ColumnInfo{DataType: "RAW", DataLength: 256}, "varbinary", false},
	} {
		c := tc.c
		p, err := oracle8aType(&c)
		require.NoError(t, err)
		require.Equal(t, tc.want, c.DataType)
		require.Equal(t, tc.profile, p)
		require.Contains(t, c.FormattedType, tc.c.DataType)
	}
	for _, c := range []ColumnInfo{{DataType: "NUMBER", Precision: 38, Scale: 31}, {DataType: "TIMESTAMP(9)", DateTimePrecision: 9},
		{DataType: "BFILE"}, {TypeSchema: "MDSYS", DataType: "SDO_GEOMETRY"}, {TypeSchema: "APP", DataType: "NUMBER"}} {
		c.Name = "BAD"
		_, err := oracle8aType(&c)
		require.ErrorContains(t, err, "BAD")
	}
}

func TestOracleGBase8aProfileAndDefaults(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	reader := NewOracleGBase8aReader(&OracleReader{db: db, owner: "App"}, false)
	price, name, expr, day := "1.23456780E-2", "N'大写AbC''Test'", "SYSDATE", "DATE '2025-02-28'"
	info := &TableDDLInfo{TableName: "T", Columns: []ColumnInfo{
		{Name: "Price", DataType: "NUMBER", Default: &price}, {Name: "Name", DataType: "VARCHAR2", Length: 50, Default: &name},
		{Name: "Created", DataType: "DATE", Default: &expr}, {Name: "Day", DataType: "DATE", Default: &day},
	}}
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT TO_CHAR("Price",'TM9','NLS_NUMERIC_CHARACTERS=''.,''') FROM "App"."T"`)).
		WillReturnRows(sqlmock.NewRows([]string{"price"}).AddRow(nil).AddRow("-123456789.123"))
	var meta oracle8aMetadata
	profiles, err := reader.mapColumns(info)
	require.NoError(t, err)
	require.NoError(t, reader.profileNumbers(t.Context(), info, profiles, &meta))
	require.Equal(t, "0.012345678", *info.Columns[0].Default)
	require.Equal(t, int64(9), info.Columns[0].Scale)
	require.Equal(t, "大写AbC'Test", *info.Columns[1].Default)
	require.Equal(t, "default_generated", info.Columns[2].Extra)
	require.Equal(t, "2025-02-28 00:00:00", *info.Columns[3].Default)
	require.Len(t, meta.warnings, 1)
}

func TestOracleGBase8aAutoBinding(t *testing.T) {
	for _, tc := range []struct{ kind, expected string }{
		{"trigger", "S"}, {"default", "S"}, {"identity", "ISEQ$$_22"}, {"complex", ""}, {"multiple", ""}, {"external", ""}, {"literal", ""},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			r := NewOracleGBase8aReader(&OracleReader{db: db, owner: "APP", version: 19}, false)
			info := &TableDDLInfo{TableName: "T", Columns: []ColumnInfo{{Name: "ID", DataType: "bigint"}}}
			col := &info.Columns[0]
			triggers := sqlmock.NewRows([]string{"OWNER", "TRIGGER_NAME", "TRIGGER_TYPE", "TRIGGERING_EVENT", "WHEN_CLAUSE", "TRIGGER_BODY"})
			switch tc.kind {
			case "default", "external", "complex":
				raw := "S.NEXTVAL"
				if tc.kind == "external" {
					raw = "OTHER.S.NEXTVAL"
				}
				if tc.kind == "complex" {
					raw = "S.NEXTVAL + 1"
				}
				col.Default = &raw
				oracle8aDefault(col)
			case "identity":
				col.Identity = "BY DEFAULT ON NULL"
			case "literal":
				triggers.AddRow("APP", "TR", "BEFORE EACH ROW", "INSERT", nil, "BEGIN :NEW.NOTE := 'S.NEXTVAL'; END;")
			default:
				triggers.AddRow("APP", "TR", "BEFORE EACH ROW", "INSERT", "NEW.ID IS NULL", "BEGIN :NEW.ID := S.NEXTVAL; END;")
				if tc.kind == "multiple" {
					triggers.AddRow("APP", "OTHER", "BEFORE EACH ROW", "INSERT", nil, "BEGIN SELECT S2.NEXTVAL INTO :NEW.ID FROM DUAL; END;")
				}
			}
			mock.ExpectQuery("FROM ALL_TRIGGERS WHERE TABLE_OWNER=:1 AND TABLE_NAME=:2").WithArgs("APP", "T").WillReturnRows(triggers)
			if tc.kind == "identity" {
				mock.ExpectQuery("FROM ALL_TAB_IDENTITY_COLS WHERE OWNER=:1 AND TABLE_NAME=:2 AND COLUMN_NAME=:3").
					WithArgs("APP", "T", "ID").WillReturnRows(sqlmock.NewRows([]string{"SEQUENCE_NAME"}).AddRow("ISEQ$$_22"))
			}
			var meta oracle8aMetadata
			require.NoError(t, r.discoverAuto(t.Context(), info, &meta))
			require.Equal(t, tc.expected, meta.auto.sequence)
			require.Equal(t, tc.expected != "", strings.Contains(col.Extra, "auto_increment"))
			require.Nil(t, col.Default)
			if tc.expected == "" && tc.kind != "literal" {
				require.Contains(t, strings.Join(meta.warnings, " "), "显式提供 ID")
			}
		})
	}
}

func TestOracleGBase8aStreamPreservesLOBAndPrecision(t *testing.T) {
	db, mock := partitionCatalogMock(t)
	reader := NewOracleGBase8aReader(&OracleReader{db: db, owner: `A"B`}, false)
	cols := []ColumnInfo{{Name: "ID", DataType: "bigint", FormattedType: "NUMBER(18,0)"},
		{Name: "S", DataType: "longtext", FormattedType: "NCLOB"}, {Name: "B", DataType: "longblob", FormattedType: "BLOB"}}
	marker := regexp.QuoteMeta(`FROM "A""B"."Data" PARTITION ("P""0")`)
	mock.ExpectQuery(marker).RowsWillBeClosed().WillReturnRows(sqlmock.NewRows([]string{"ID", "S", "B", "mask"}).
		AddRow([]byte("9.007199254740993E+15"), nil, nil, "EE").
		AddRow("2", nil, nil, "NN").AddRow("3", "中\x00文", []byte{0, 2}, "VV"))
	sentinel := errors.New("pause")
	err := reader.StreamGBase8aRows(t.Context(), "Data", `P"0`, cols, 3, func(batch [][]any) error {
		require.Equal(t, [][]any{{"9007199254740993", "", []byte{}}, {"2", nil, nil}, {"3", "中\x00文", []byte{0, 2}}}, batch)
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	mock.ExpectQuery(marker).RowsWillBeClosed().WillReturnRows(sqlmock.NewRows([]string{"ID", "S", "B", "mask"}).AddRow("4", nil, nil, "NV"))
	err = reader.StreamGBase8aRows(t.Context(), "Data", `P"0`, cols, 1, func(batch [][]any) error { return sentinel })
	require.ErrorContains(t, err, "非空 LOB")
}

func TestOracleGBase8aBlockedTableStopsQueries(t *testing.T) {
	for _, tc := range []struct{ kind, method, want string }{
		{"BFILE", "", "BFILE"},
		{"NUMBER", "RANGE", "分区键"},
		{"NUMBER", "HASH", "HASH"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			db, mock := partitionCatalogMock(t)
			reader := NewOracleGBase8aReader(&OracleReader{db: db, owner: "APP", version: 11}, false)
			columns := sqlmock.NewRows([]string{"name", "type", "len", "bytes", "precision", "scale", "nullable", "default", "char", "ord", "owner", "virtual"}).
				AddRow("K", tc.kind, 0, 20, 0, 0, "N", nil, "B", 1, nil, "NO")
			mock.ExpectQuery(regexp.QuoteMeta(oracleDMExpectedColumnSQL)).WithArgs("APP", "T").WillReturnRows(columns)
			if tc.method != "" {
				mock.ExpectQuery("SELECT PARTITIONING_TYPE,SUBPARTITIONING_TYPE,INTERVAL").WithArgs("APP", "T").
					WillReturnRows(sqlmock.NewRows([]string{"method", "sub", "interval"}).AddRow(tc.method, "NONE", nil))
				mock.ExpectQuery("SELECT ROW_MOVEMENT FROM ALL_TABLES").WithArgs("APP", "T").
					WillReturnRows(sqlmock.NewRows([]string{"row_movement"}).AddRow("DISABLED"))
				mock.ExpectQuery("SELECT k.COLUMN_NAME,c.DATA_TYPE FROM ALL_PART_KEY_COLUMNS").WithArgs("APP", "T").
					WillReturnRows(sqlmock.NewRows([]string{"name", "type"}).AddRow("K", "NUMBER"))
				mock.ExpectQuery("SELECT PARTITION_NAME,PARTITION_POSITION,HIGH_VALUE,SUBPARTITION_COUNT").WithArgs("APP", "T").
					WillReturnRows(sqlmock.NewRows([]string{"name", "position", "bound", "subs"}).AddRow("P", 1, "10", 0))
			}
			// No range scan, comment lookup or trigger discovery is allowed
			// after an unsupported column or partition key is found.
			_, err := reader.GBase8aTable(t.Context(), "T")
			require.ErrorContains(t, err, tc.want)
		})
	}
}
