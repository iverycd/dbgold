package datamigrate

import (
	"regexp"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestNativeMySQLAppendColumnCompatibility(t *testing.T) {
	plan := nativeMySQLColumn{Name: "One", TargetName: "one"}
	src := nativeAppendColumn{name: "One", declaration: "int(11) unsigned", nullable: "YES"}
	dst := nativeAppendColumn{name: "one", declaration: "int unsigned", nullable: "NO"}
	require.NoError(t, checkNativeAppendColumn(src, dst, plan, true, false))
	require.ErrorContains(t, checkNativeAppendColumn(src, dst, plan, true, true), "NOT NULL")
	dst.nullable = "YES"
	for from, to := range map[string]string{
		"int unsigned": "int", "time(6)": "time(3)", "timestamp": "datetime",
		"decimal(23,6)": "decimal(23,4)", "bit(64)": "bit(1)",
		"enum('X','Y')": "enum('Y','X')", "set('a','b')": "set('A','b')",
		"point": "geometry", "varbinary(64)": "varchar(64)",
	} {
		src.declaration, dst.declaration = from, to
		require.ErrorContains(t, checkNativeAppendColumn(src, dst, plan, true, false), "类型", from)
	}
	src.declaration, dst.declaration = "varchar(80)", "varchar(80)"
	src.charset, dst.charset = "utf8", "utf8mb3"
	src.collation, dst.collation = "utf8_bin", "utf8mb3_bin"
	require.NoError(t, checkNativeAppendColumn(src, dst, plan, true, false))
	dst.collation = "utf8mb3_general_ci"
	require.ErrorContains(t, checkNativeAppendColumn(src, dst, plan, true, false), "排序规则")
	dst.collation = "utf8mb3_bin"
	plan.Generated = true
	src.extra, dst.extra = "STORED GENERATED", "VIRTUAL GENERATED"
	src.expression, dst.expression = "concat(`A`,_utf8'MiXeD')", "CONCAT(`a`, _utf8mb3'MiXeD')"
	require.ErrorContains(t, checkNativeAppendColumn(src, dst, plan, true, false), "生成列")
	dst.extra = src.extra
	require.NoError(t, checkNativeAppendColumn(src, dst, plan, true, false))
	dst.expression = "concat(`a`,_utf8'mixed')"
	require.ErrorContains(t, checkNativeAppendColumn(src, dst, plan, true, false), "表达式")
	dst.name = "wrong"
	require.ErrorContains(t, checkNativeAppendColumn(src, dst, plan, true, false), "顺序")
}

func TestNativeMySQLAppendScopedChecks(t *testing.T) {
	for _, mode := range []string{"include", "all", "exclude"} {
		t.Run(mode, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			p, err := planNativeMySQLDDL("CREATE TABLE `T` (`ID` int) ENGINE=InnoDB", "src", "dst", "T", "8.0.36", "8.0.36", true)
			require.NoError(t, err)
			m := &Migrator{cfg: Config{Mode: mode, Content: "data_only", LowerCaseNames: true}, mysqlNative: &nativeMySQLRun{
				src: db, dst: db, from: nativeMySQLProfile{schema: "src", version: "8.0.36"}, to: nativeMySQLProfile{schema: "dst", version: "8.0.36"},
			}}
			table := &nativeMySQLTable{PartitionTableResult: &PartitionTableResult{SourceTable: "T"}, Target: "t", ddl: p, Columns: []source.ColumnInfo{{Name: "ID", DataType: "int", FormattedType: "int"}}}
			mock.ExpectQuery("SELECT COUNT.*FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA=. AND TABLE_NAME=.").WithArgs("dst", "t").WillReturnRows(sqlmock.NewRows([]string{"rows", "parts"}).AddRow(1, 0))
			for i, name := range []string{"ID", "id"} {
				query := "SELECT COLUMN_NAME,COLUMN_TYPE,COALESCE(CHARACTER_SET_NAME,''),COALESCE(COLLATION_NAME,''),EXTRA,COALESCE(GENERATION_EXPRESSION,'')"
				rows := sqlmock.NewRows([]string{"col", "type", "charset", "collation", "extra", "expression"}).AddRow(name, "int", "", "", "", "")
				if mode != "include" {
					query += ",IS_NULLABLE"
					rows = sqlmock.NewRows([]string{"col", "type", "charset", "collation", "extra", "expression", "nullable"}).AddRow(name, "int", "", "", "", "", "YES")
				}
				query += " FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=? AND TABLE_NAME=? ORDER BY ORDINAL_POSITION"
				mock.ExpectQuery(regexp.QuoteMeta(query)).WithArgs([]string{"src", "dst"}[i], []string{"T", "t"}[i]).WillReturnRows(rows)
			}
			if mode != "include" {
				mock.ExpectQuery("SELECT @@SESSION.sql_mode, @@SESSION.sql_quote_show_create, @@SESSION.time_zone").WillReturnRows(sqlmock.NewRows([]string{"mode", "quote", "tz"}).AddRow("", 1, "+00:00"))
				mock.ExpectQuery(regexp.QuoteMeta("SHOW CREATE TABLE `dst`.`t`")).WillReturnRows(sqlmock.NewRows([]string{"name", "ddl"}).AddRow("t", "CREATE TABLE `t` (`id` int, UNIQUE KEY `u` (`id`)) ENGINE=InnoDB"))
			}
			err = m.checkNativeAppend(t.Context(), table)
			if mode == "include" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "唯一索引")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestNativeMySQLAppendConstraints(t *testing.T) {
	src, err := planNativeMySQLDDL(nativeDDLFixture, "Src", "Dst", "Items", "8.0.36", "8.0.36", false)
	require.NoError(t, err)
	dst, err := planNativeMySQLDDL(nativeDDLFixture, "Src", "Dst", "Items", "8.0.36", "8.0.36", false)
	require.NoError(t, err)
	require.NoError(t, checkNativeAppendConstraints(src, dst))
	dst.ForeignKeys[0].SQL += " ON UPDATE SET NULL"
	require.ErrorContains(t, checkNativeAppendConstraints(src, dst), "外键")
	dst.Checks[0].SQL += " ENFORCED"
	require.ErrorContains(t, checkNativeAppendConstraints(src, dst), "CHECK")
	dst.Indexes[0].SQL = "different"
	require.ErrorContains(t, checkNativeAppendConstraints(src, dst), "主键")
}
