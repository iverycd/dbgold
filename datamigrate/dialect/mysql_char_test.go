package dialect

import (
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func TestMySQLZeroLengthCharDDL(t *testing.T) {
	info := &source.TableDDLInfo{TableName: "items", Columns: []source.ColumnInfo{
		{Name: "flag", DataType: "char", FormattedType: "char(0)", Default: strptr("")},
		{Name: "note", DataType: "varchar", FormattedType: "varchar(0)", IsNullable: true},
	}}
	for _, tc := range []struct {
		d          Dialect
		flag, note string
	}{
		{NewDaMeng(), "VARCHAR2(1) NOT NULL DEFAULT ''", "VARCHAR2(1)"},
		{NewOscar(), "VARCHAR(1) NOT NULL DEFAULT ''", "VARCHAR(1)"},
		{NewSQLServer(), "NVARCHAR(1) DEFAULT N'' NOT NULL", "NVARCHAR(1) NULL"},
		{NewXugu(), "VARCHAR(1) NOT NULL DEFAULT ''", "VARCHAR(1)"},
		{NewGBase8a(), "VARCHAR(1) NOT NULL DEFAULT ''", "VARCHAR(1)"},
		{NewMySQL(), "char(0) NOT NULL DEFAULT ''", "varchar(0)"},
	} {
		t.Run(tc.d.Name(), func(t *testing.T) {
			stmts, err := tc.d.CreateTableStatements("dst", info, "mysql", TypeOpt{}, identity)
			require.NoError(t, err)
			ddl := stmts[len(stmts)-1].SQL
			require.Contains(t, ddl, tc.d.QuoteIdent("flag")+" "+tc.flag)
			note := tc.d.QuoteIdent("note") + " " + tc.note
			require.Contains(t, ddl, note)
			require.NotContains(t, ddl, note+" DEFAULT")
		})
	}
	for _, d := range []Dialect{NewDaMeng(), NewOscar(), NewSQLServer(), NewXugu(), NewMySQL()} {
		opt := TypeOpt{TargetColumnTypes: map[string]string{"note": "VARCHAR(15)"}}
		stmts, err := d.CreateTableStatements("dst", info, "mysql", opt, identity)
		require.NoError(t, err)
		require.Contains(t, stmts[len(stmts)-1].SQL, d.QuoteIdent("note")+" VARCHAR(15)")
	}
}

func TestOracleRejectsMySQLZeroLengthEmptyDefault(t *testing.T) {
	info := &source.TableDDLInfo{TableName: "items", Columns: []source.ColumnInfo{
		{Name: "flag", DataType: "char", FormattedType: "char(0)", IsNullable: true, Default: strptr("")},
	}}
	d := NewOracle()
	stmts, err := d.CreateTableStatements("dst", info, "mysql", TypeOpt{}, identity)
	require.ErrorContains(t, err, "空字符串默认值")
	require.ErrorContains(t, err, "flag")
	require.Empty(t, stmts)
	info.Columns[0].Default = nil
	stmts, err = d.CreateTableStatements("dst", info, "mysql", TypeOpt{}, identity)
	require.NoError(t, err)
	require.Contains(t, stmts[1].SQL, "VARCHAR2(1 CHAR)")
	require.NotContains(t, stmts[1].SQL, "DEFAULT")
}
