package source

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestKingbaseMySQLVerifiedDomains(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	r := &PostgresReader{db: db, schema: "App", profile: PGProfile{Product: "kingbase", Catalog: "pg_catalog"}}
	snapshot := &PGSnapshot{Tables: []PGTable{{Info: TableDDLInfo{TableName: "T", Columns: []ColumnInfo{
		{Name: "Icon", DataType: "blob", TypeSchema: "pg_catalog", TypeKind: "d", FormattedType: "blob"},
		{Name: "When", DataType: "date", TypeSchema: "sys", TypeKind: "d"},
		{Name: "OtherBlob", DataType: "blob", TypeSchema: "app", TypeKind: "d"},
		{Name: "Unverified", DataType: "datetime", TypeSchema: "pg_catalog", TypeKind: "d"},
	}}}}, Views: []ViewInfo{{Columns: []ColumnInfo{{Name: "Text", DataType: "clob", TypeSchema: "pg_catalog", TypeKind: "d"}}}}}

	mock.ExpectQuery("t.typdefaultbin IS NULL AND t.typdefault IS NULL AND NOT EXISTS").
		WillReturnRows(sqlmock.NewRows([]string{"role", "type", "base_role", "base_type", "mod"}).
			AddRow("pg_catalog", "blob", "pg_catalog", "bytea", -1).
			AddRow("sys", "date", "pg_catalog", "timestamp", 0).
			AddRow("pg_catalog", "clob", "pg_catalog", "text", -1).
			AddRow("pg_catalog", "datetime", "pg_catalog", "timestamp", 3))

	require.NoError(t, r.normalizeKingbaseMySQLDomains(context.Background(), snapshot))
	cols := snapshot.Tables[0].Info.Columns
	require.Equal(t, "bytea", cols[0].DataType)
	require.Equal(t, "blob", cols[0].FormattedType)
	require.Equal(t, "timestamp", cols[1].DataType)
	require.Zero(t, cols[1].DateTimePrecision)
	require.Equal(t, "d", cols[2].TypeKind)
	require.Equal(t, "d", cols[3].TypeKind)
	require.Equal(t, "text", snapshot.Views[0].Columns[0].DataType)
	require.Equal(t, `"Icon"::pg_catalog.bytea AS "Icon", "When"::pg_catalog.timestamp AS "When", "OtherBlob", "Unverified"`, pgMySQLCopyProjection(cols, false))

	data := []byte{0, 0xff, '\\'}
	mock.ExpectQuery(`SELECT "Icon"::pg_catalog.bytea AS "Icon" FROM "App"."T" ORDER BY ctid LIMIT 9 OFFSET 0`).
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("Icon").OfType("BYTEA", []byte{})).AddRow(data))
	_, _, rows, err := r.ReadPGMySQLPage(context.Background(), "T", nil, 0, 9, cols[:1])
	require.NoError(t, err)
	require.Equal(t, [][]any{{data}}, rows)
	require.NoError(t, mock.ExpectationsWereMet())
}
