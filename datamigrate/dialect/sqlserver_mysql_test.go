package dialect

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestSQLServerMySQLDefaultsAndMetadata(t *testing.T) {
	tests := []struct {
		typ, raw, want string
		warn           bool
	}{
		{"nvarchar", "((N'中文 O''Brien'))", "'中文 O''Brien'", false},
		{"nvarchar", "((n'NULL'))", "'NULL'", false},
		{"nvarchar", "(N'GETDATE()')", "'GETDATE()'", false},
		{"nvarchar", "(N'')", "''", false},
		{"nvarchar", "(N' ')", "' '", false},
		{"nvarchar", "(N'(')", "'('", false},
		{"nvarchar", "(N'a\\b')", "_utf8mb4 X'615c62'", false},
		{"int", "('0')", "0", false},
		{"int", "((-123))", "-123", false},
		{"int", "(NULL)", "", true},
		{"datetime2", "(GETDATE())", "CURRENT_TIMESTAMP(6)", false},
		{"datetime", "((CURRENT_TIMESTAMP))", "CURRENT_TIMESTAMP(6)", false},
		{"time", "('12:13:14.123456')", "'12:13:14.123456'", false},
		{"time", "('12:13:14.1234567')", "", true},
		{"uniqueidentifier", "(newid())", "", true},
		{"nvarchar", "('a') + ('b')", "", true},
		{"nvarchar", "('unterminated)", "", true},
		{"text", "(N'abc')", "", true},
	}
	for i, tc := range tests {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{{Name: "V", DataType: tc.typ, Default: &tc.raw, Length: 128}}}
			p, err := NewMySQL().PlanSQLServerMySQLTable("app", info, TypeOpt{}, strings.ToLower)
			require.NoError(t, err)
			require.Equal(t, "DROP TABLE IF EXISTS `app`.`t`", p.Statements[0].SQL)
			ddl := p.Statements[1].SQL
			require.NotContains(t, ddl, "NOT NULL DEFAULT NULL")
			require.Equal(t, tc.warn, len(p.Warnings) == 1)
			if tc.want == "" {
				require.NotContains(t, ddl, "NOT NULL DEFAULT ")
				require.Nil(t, p.Columns[0].Default)
			} else {
				require.Contains(t, ddl, " NOT NULL DEFAULT "+tc.want+"\n")
				require.Equal(t, tc.want, *p.Columns[0].Default)
			}
			require.Equal(t, tc.raw, *info.Columns[0].Default)
			ss, err := NewMySQL().CreateTableStatements("app", info, "sqlserver", TypeOpt{}, strings.ToLower)
			require.NoError(t, err)
			require.Equal(t, p.Statements, ss)
		})
	}
}

func TestSQLServerMySQLIdentityPlanning(t *testing.T) {
	last, exhausted := int64(11), int64(math.MaxInt64)
	for _, tc := range []struct {
		name string
		id   *source.IdentityInfo
		want int64
	}{
		{"unused", &source.IdentityInfo{Seed: 5, Increment: 1}, 5},
		{"deleted high IDs", &source.IdentityInfo{Seed: 3, Increment: 1, Last: &last}, 12},
		{"seed ahead", &source.IdentityInfo{Seed: 20, Increment: 1, Last: &last}, 20},
		{"zero already copied", &source.IdentityInfo{Seed: 0, Increment: 1, Last: &last}, 12},
		{"zero next", &source.IdentityInfo{Seed: 0, Increment: 1}, 0},
		{"non-unit", &source.IdentityInfo{Seed: 100, Increment: 2}, 0},
		{"descending", &source.IdentityInfo{Seed: 100, Increment: -1}, 0},
		{"exhausted", &source.IdentityInfo{Seed: 1, Increment: 1, Last: &exhausted}, 0},
		{"unreadable", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, err := SQLServerMySQLIdentityNext(tc.id)
			require.Equal(t, tc.want == 0, err != nil)
			require.Equal(t, tc.want, next)
			info := &source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{{Name: "ID", DataType: "bigint", Extra: "auto_increment", IdentityInfo: tc.id}}}
			p, err := NewMySQL().PlanSQLServerMySQLTable("", info, TypeOpt{}, identity)
			require.NoError(t, err)
			require.Equal(t, tc.want != 0, strings.Contains(p.Statements[1].SQL, "AUTO_INCREMENT"))
			require.Equal(t, tc.want != 0, p.Columns[0].Extra == "auto_increment")
			require.Equal(t, tc.want == 0, len(p.Warnings) == 1)
			require.Equal(t, "auto_increment", info.Columns[0].Extra)
			p, err = NewMySQL().PlanSQLServerMySQLTable("", info, TypeOpt{SQLServerMySQLNonUnitAuto: true}, identity)
			require.NoError(t, err)
			require.NotContains(t, p.Statements[1].SQL, "AUTO_INCREMENT")
			require.Len(t, p.Warnings, 1)
		})
	}
}

func TestSQLServerMySQLUnsafeDeclarationsBeforeDrop(t *testing.T) {
	for _, cols := range [][]source.ColumnInfo{
		{{Name: "V", DataType: "sql_variant"}},
		{{Name: "V", DataType: "geometry"}},
		{{Name: "V", DataType: "int", TypeKind: "user_defined"}},
		{{Name: "V", DataType: "numeric", Precision: 38, Scale: 31}},
		{{Name: "V", DataType: "varchar", Length: 0}},
		{{Name: "V", DataType: "int"}, {Name: "v", DataType: "int"}},
		{{Name: "V", DataType: "varchar", Length: 8000}, {Name: "W", DataType: "varchar", Length: 8000}, {Name: "X", DataType: "varchar", Length: 8000}},
	} {
		ss, err := NewMySQL().CreateTableStatements("dst", &source.TableDDLInfo{TableName: "T", Columns: cols}, "sqlserver", TypeOpt{}, identity)
		require.Error(t, err)
		require.Empty(t, ss)
	}
}

func TestSQLServerMySQLPreservesValues(t *testing.T) {
	cols := []source.ColumnInfo{
		{Name: "Guid", DataType: "uniqueidentifier"},
		{Name: "At", DataType: "time", DateTimePrecision: 7},
		{Name: "Stamp", DataType: "rowversion"},
		{Name: "Fixed", DataType: "nchar", Length: 8},
		{Name: "Big", DataType: "binary", Length: 8000},
		{Name: "Raw", DataType: "varbinary", Length: -1},
		{Name: "Exact", DataType: "decimal", Precision: 38, Scale: 30},
		{Name: "Computed", DataType: "int", Generated: "computed"},
		{Name: "Offset", DataType: "datetimeoffset", DateTimePrecision: 7, IsNullable: true},
	}
	p, err := NewMySQL().PlanSQLServerMySQLTable("dst", &source.TableDDLInfo{TableName: "T", Columns: cols}, TypeOpt{}, identity)
	require.NoError(t, err)
	for i, typ := range []string{"char(36)", "time(6)", "varbinary(8)", "varchar(8)", "varbinary(8000)", "longblob", "decimal(38,30)", "int", "datetime(6)"} {
		require.Equal(t, typ, p.Columns[i].DataType)
	}
	require.Len(t, p.Warnings, 6)
	require.Contains(t, p.Warnings[0].Reason, "6 位")
	require.Contains(t, p.Warnings[5].Reason, "时区偏移")
	require.Empty(t, p.Columns[7].Generated)
	require.Equal(t, "computed", cols[7].Generated)
}
