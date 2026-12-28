package typemap

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMySQLToPG(t *testing.T) {
	cases := []struct {
		col      source.ColumnInfo
		expected string
	}{
		{source.ColumnInfo{DataType: "int"}, "int"},
		{source.ColumnInfo{DataType: "tinyint"}, "int"},
		{source.ColumnInfo{DataType: "mediumint"}, "int"},
		{source.ColumnInfo{DataType: "smallint"}, "int"},
		{source.ColumnInfo{DataType: "bigint"}, "bigint"},
		{source.ColumnInfo{DataType: "float"}, "real"},
		{source.ColumnInfo{DataType: "double"}, "double precision"},
		{source.ColumnInfo{DataType: "float", Precision: 8, Scale: 2}, "real"},
		{source.ColumnInfo{DataType: "decimal", Precision: 10, Scale: 2}, "decimal(10,2)"},
		{source.ColumnInfo{DataType: "varchar", Length: 255}, "varchar(255)"},
		{source.ColumnInfo{DataType: "char", Length: 10}, "char(10)"},
		{source.ColumnInfo{DataType: "text"}, "text"},
		{source.ColumnInfo{DataType: "tinytext"}, "text"},
		{source.ColumnInfo{DataType: "mediumtext"}, "text"},
		{source.ColumnInfo{DataType: "longtext"}, "text"},
		{source.ColumnInfo{DataType: "datetime"}, "timestamp without time zone"},
		{source.ColumnInfo{DataType: "timestamp"}, "timestamp without time zone"},
		{source.ColumnInfo{DataType: "date"}, "date"},
		{source.ColumnInfo{DataType: "time"}, "time"},
		{source.ColumnInfo{DataType: "blob"}, "bytea"},
		{source.ColumnInfo{DataType: "tinyblob"}, "bytea"},
		{source.ColumnInfo{DataType: "mediumblob"}, "bytea"},
		{source.ColumnInfo{DataType: "longblob"}, "bytea"},
		{source.ColumnInfo{DataType: "binary"}, "bytea"},
		{source.ColumnInfo{DataType: "varbinary"}, "bytea"},
		{source.ColumnInfo{DataType: "json"}, "jsonb"},
		{source.ColumnInfo{DataType: "enum"}, "varchar(255)"},
		{source.ColumnInfo{DataType: "set"}, "text"},
		{source.ColumnInfo{DataType: "year"}, "int"},
		{source.ColumnInfo{DataType: "bit"}, "bit"},
	}
	for _, c := range cases {
		t.Run(c.col.DataType, func(t *testing.T) {
			assert.Equal(t, c.expected, MySQLToPG(c.col, false, false))
		})
	}
}

func TestMySQLPGCharacterLengths(t *testing.T) {
	cases := []struct {
		col                       source.ColumnInfo
		plain, withUnit, national string
	}{
		{source.ColumnInfo{DataType: "char", FormattedType: "char(0)"}, "varchar(1)", "varchar(1)", "varchar(1)"},
		{source.ColumnInfo{DataType: "varchar", FormattedType: "varchar(0)"}, "varchar(1)", "varchar(1)", "varchar(1)"},
		{source.ColumnInfo{DataType: " CHAR "}, "varchar(1)", "varchar(1)", "varchar(1)"},
		{source.ColumnInfo{DataType: "VARCHAR"}, "varchar(1)", "varchar(1)", "varchar(1)"},
		{source.ColumnInfo{DataType: "char", Length: 1}, "char(1)", "char(1 char)", "nvarchar2(1)"},
		{source.ColumnInfo{DataType: "varchar", Length: 80}, "varchar(80)", "varchar(80 char)", "nvarchar2(80)"},
		{source.ColumnInfo{DataType: "char", FormattedType: "CHAR(12)"}, "char(12)", "char(12 char)", "nvarchar2(12)"},
		{source.ColumnInfo{DataType: "varchar", FormattedType: "varchar(64)"}, "varchar(64)", "varchar(64 char)", "nvarchar2(64)"},
	}
	for _, target := range source.PGFamilyProducts() {
		t.Run(target, func(t *testing.T) {
			mapper, ok := Get("mysql", target)
			require.True(t, ok)
			for _, tc := range cases {
				name := source.FormatColumnType(tc.col)
				assert.Equal(t, tc.plain, mapper(tc.col, false, false), name)
				assert.Equal(t, tc.withUnit, mapper(tc.col, true, false), name)
				assert.Equal(t, tc.national, mapper(tc.col, false, true), name)
				assert.Equal(t, tc.national, mapper(tc.col, true, true), name)
			}
		})
	}
}
