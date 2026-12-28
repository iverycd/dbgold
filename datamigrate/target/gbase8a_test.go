package target

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestGBase8aVersionRequiresProductAndBuild(t *testing.T) {
	for _, tc := range []struct {
		version, visible string
		valid            bool
	}{
		{"9.5.3.28", "ON", true},
		{"9.5.3.28.12509af275af", "1", true},
		{"9.5.3.28", "", false},
		{"9.5.3.28", "OFF", false},
		{"9.5.3.280", "1", false},
		{"9.5.3.28.XXXX", "1", false},
		{"8.4.11", "", false},
	} {
		db, m, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		require.NoError(t, err)
		m.ExpectQuery("SELECT VERSION()").WillReturnRows(sqlmock.NewRows([]string{"VERSION()"}).AddRow(tc.version))
		rows := sqlmock.NewRows([]string{"Variable_name", "Value"}).AddRow("version", tc.version)
		if tc.visible != "" {
			rows.AddRow("gbase_show_version", tc.visible)
		}
		m.ExpectQuery("SHOW VARIABLES LIKE '%version'").WillReturnRows(rows)
		got, err := CheckGBase8aVersion(t.Context(), db)
		if tc.valid {
			require.NoError(t, err)
			require.Equal(t, tc.version, got)
		} else {
			require.Error(t, err)
		}
		require.NoError(t, m.ExpectationsWereMet())
		db.Close()
	}
}

func TestGBase8aIdentityFallback(t *testing.T) {
	safe := GBase8aAutoRange{Min: "1", Max: "9007199254740993", Next: "9007199254740994"}
	info := &source.TableDDLInfo{TableName: "users", Columns: []source.ColumnInfo{{Name: "id", DataType: "bigint", FormattedType: "bigint unsigned", Extra: "auto_increment"}}}
	for _, tc := range []struct {
		label      string
		bounds     GBase8aAutoRange
		wantNative bool
	}{
		{"positive", safe, true},
		{"initial", GBase8aAutoRange{Next: "1"}, true},
		{"empty with seed", GBase8aAutoRange{Next: "500"}, false},
		{"zero", GBase8aAutoRange{Min: "0", Max: "2", Next: "3"}, false},
		{"negative", GBase8aAutoRange{Min: "-1", Max: "2", Next: "3"}, false},
		{"missing", GBase8aAutoRange{}, false},
		{"empty error", GBase8aAutoRange{SourceErr: errors.New("")}, false},
		{"gap", GBase8aAutoRange{Min: "1", Max: "2", Next: "500"}, false},
		{"unsigned overflow", GBase8aAutoRange{Min: "1", Max: "18446744073709551614", Next: "18446744073709551615"}, false},
		{"hash", safe, false},
		{"partition", safe, false},
		{"missing target variable", safe, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			w := &GBase8aWriter{schema: "dst", autoSupported: tc.label != "missing target variable", packet: 1024}
			d := GBase8aDistribution{}
			tbl := *info
			switch tc.label {
			case "hash":
				d = GBase8aDistribution{Mode: "hash", Columns: []string{"id"}}
			case "partition":
				tbl.Partition = &source.PartitionSpec{Method: "RANGE", Keys: []source.PartitionKey{{Column: "id"}}}
			}
			p, err := w.PlanTable(t.Context(), &tbl, d, false, false, tc.bounds)
			require.NoError(t, err)
			require.Equal(t, tc.wantNative, strings.Contains(p.Statements[0].SQL, "AUTO_INCREMENT"))
			if tc.wantNative {
				for _, warning := range p.Warnings {
					require.NotContains(t, warning.Reason, "普通数值列")
				}
				require.Equal(t, "id", p.NativeAuto)
				require.Equal(t, "BIGINT", p.ColumnTypes["id"])
				require.Error(t, w.ValidateGBase8aBatch("users", []string{"id"}, []string{"bigint"}, [][]any{{0}}))
			} else {
				require.Empty(t, p.NativeAuto)
				require.Equal(t, "BIGINT", p.ColumnTypes["id"])
				require.NotEmpty(t, p.Warnings)
				require.Contains(t, p.Warnings[0].Reason, "普通数值列")
				if tc.label == "missing" || tc.label == "empty error" {
					require.Contains(t, p.Warnings[0].Reason, "无法确认源自增范围和下一值")
				}
				require.NoError(t, w.ValidateGBase8aBatch("users", []string{"id"}, []string{"bigint"}, [][]any{{0}, {"9223372036854775806"}}))
			}
		})
	}
}

func TestGBase8aNativeAutoIntegerLimits(t *testing.T) {
	for _, tc := range []struct {
		src, target string
		limit       int64
	}{
		{"tinyint", "TINYINT", 127},
		{"smallint", "SMALLINT", 32767},
		{"int", "INT", 2147483647},
		{"bigint", "BIGINT", 9223372036854775806},
	} {
		t.Run(tc.src, func(t *testing.T) {
			w := &GBase8aWriter{schema: "dst", autoSupported: true}
			info := &source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{{
				Name: "id", DataType: tc.src, FormattedType: tc.src + " unsigned", Extra: "auto_increment",
			}}}
			last := strconv.FormatInt(tc.limit, 10)
			for _, r := range []GBase8aAutoRange{
				{Min: "1", Max: strconv.FormatInt(tc.limit-1, 10), Next: last},
				{Min: "1", Max: last, Next: strconv.FormatInt(tc.limit+1, 10)},
			} {
				p, err := w.PlanTable(t.Context(), info, GBase8aDistribution{}, false, false, r)
				require.NoError(t, err)
				require.Equal(t, tc.target, p.ColumnTypes["id"])
				if r.Next == last {
					require.Equal(t, "id", p.NativeAuto)
					require.Contains(t, p.Statements[0].SQL, tc.target+" NOT NULL AUTO_INCREMENT PRIMARY KEY")
				} else {
					require.Empty(t, p.NativeAuto)
					require.NotContains(t, p.Statements[0].SQL, "AUTO_INCREMENT")
					require.Contains(t, p.Warnings[0].Reason, "原值或下一值超出")
				}
			}
		})
	}
}

func TestGBase8aIntegerMappingWarnings(t *testing.T) {
	w := &GBase8aWriter{schema: "dst"}
	info := &source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{
		{Name: "a", DataType: "tinyint", FormattedType: "tinyint(1)"},
		{Name: "b", DataType: "smallint"},
		{Name: "c", DataType: "integer", FormattedType: "integer(11)"},
		{Name: "d", DataType: "bigint"},
		{Name: "e", DataType: "mediumint"},
		{Name: "f", DataType: "int", FormattedType: "int(11) unsigned"},
		{Name: "g", DataType: "tinyint", FormattedType: "tinyint(4) unsigned zerofill"},
	}}
	p, err := w.PlanTable(t.Context(), info, GBase8aDistribution{}, false, false)
	require.NoError(t, err)
	require.False(t, p.CheckValues)
	require.Len(t, p.Warnings, 3)
	require.Contains(t, p.Warnings[0].Reason, "MEDIUMINT 转为 INT")
	require.Contains(t, p.Warnings[1].Reason, "不保留 UNSIGNED")
	require.NotContains(t, p.Warnings[1].Reason, "转为")
	require.Contains(t, p.Warnings[2].Reason, "ZEROFILL")
}

func TestGBase8aZeroCharPlanMatchesDDL(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery("SELECT '', \\?").WithArgs("").WillReturnRows(sqlmock.NewRows([]string{"literal", "bound"}).AddRow("", ""))
	w := &GBase8aWriter{db: db, schema: "dst", packet: 4096}
	info := &source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{
		{Name: "a", DataType: "char", FormattedType: "char(0)"},
		{Name: "b", DataType: "varchar", FormattedType: "varchar(0)", IsNullable: true},
		{Name: "c", DataType: "varchar", FormattedType: "varchar(2)"},
	}}
	p, err := w.PlanTable(t.Context(), info, GBase8aDistribution{}, false, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, p.columns["a"].Length)
	require.EqualValues(t, 1, p.columns["b"].Length)
	require.EqualValues(t, 2, p.columns["c"].Length)
	cols, types := []string{"a", "b", "c"}, []string{"char", "varchar", "varchar"}
	require.NoError(t, w.ValidateGBase8aBatch("orders", cols, types, [][]any{{"", nil, "中文"}, {[]byte{}, "", ""}}))
	require.ErrorContains(t, w.ValidateGBase8aBatch("orders", cols, types, [][]any{{"x", nil, ""}}), "零长度")
	for _, withDefault := range []bool{false, true} {
		mock.ExpectQuery("SELECT '', \\?").WithArgs("").WillReturnRows(sqlmock.NewRows([]string{"literal", "bound"}).AddRow(nil, nil))
		if withDefault {
			empty := ""
			info.Columns[0].Default = &empty
		}
		p, err = w.PlanTable(t.Context(), info, GBase8aDistribution{}, false, false)
		if withDefault {
			require.ErrorContains(t, err, "DEFAULT ''")
		} else {
			require.NoError(t, err)
			require.True(t, p.CheckValues)
			require.ErrorContains(t, w.ValidateGBase8aBatch("orders", cols, types, [][]any{{"", nil, ""}}), "无法保留空串")
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGBase8aZeroCharAppendCannotSkipEmptyString(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	metadata := sqlmock.NewRows([]string{"name", "kind", "decl", "length", "precision", "scale", "charset", "nullable", "default", "extra", "comment", "ordinal"}).
		AddRow("i", "int", "int(11)", nil, 10, 0, nil, "NO", nil, "", "", 1).
		AddRow("fixed", "char", "char(1)", 1, nil, nil, "utf8mb4", "YES", nil, "", "", 2).
		AddRow("varying", "varchar", "varchar(5)", 5, nil, nil, "utf8mb4", "YES", nil, "", "", 3)
	mock.ExpectQuery("FROM information_schema.COLUMNS").WithArgs("dst", "orders").WillReturnRows(metadata)
	mock.ExpectQuery("FROM information_schema.TRIGGERS").WithArgs("dst", "orders").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery("SELECT '', \\?").WithArgs("").WillReturnRows(sqlmock.NewRows([]string{"literal", "bound"}).AddRow("", ""))
	w := &GBase8aWriter{db: db, schema: "dst", packet: 4096}
	info := &source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{
		{Name: "i", DataType: "int"},
		{Name: "fixed", DataType: "varchar", FormattedType: "varchar(0)", IsNullable: true},
		{Name: "varying", DataType: "char", FormattedType: "char(0)", IsNullable: true},
	}}
	p, err := w.PlanTable(t.Context(), info, GBase8aDistribution{}, true, true)
	require.NoError(t, err)
	require.True(t, p.CheckValues)
	cols, types := []string{"i", "fixed", "varying"}, []string{"int", "varchar", "char"}
	require.NoError(t, w.ValidateGBase8aBatch("orders", cols, types, [][]any{{1, nil, ""}}))
	// The integer could be skipped, but the empty string on the same row cannot.
	rows := [][]any{{-2147483648, []byte{}, nil}}
	require.ErrorContains(t, w.ValidateGBase8aBatch("orders", cols, types, rows), "空字符串")
	n, err := w.CopyGBase8aBatchWithHooks(t.Context(), "orders", cols, types, rows, GBase8aBatchHooks{
		Skip: func(int, []int) error { return errors.New("unexpected skip") },
	})
	require.Zero(t, n)
	require.ErrorContains(t, err, "列 fixed")
	require.ErrorContains(t, err, "空字符串")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGBase8aIntegerAppendUsesExistingTypes(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	rows := sqlmock.NewRows([]string{"name", "kind", "decl", "length", "precision", "scale", "charset", "nullable", "default", "extra", "comment", "ordinal"}).
		AddRow("a", "int", "int(11)", nil, 10, 0, nil, "NO", nil, "", "", 1).
		AddRow("b", "bigint", "bigint(20)", nil, 19, 0, nil, "NO", nil, "", "", 2).
		AddRow("c", "smallint", "smallint(6)", nil, 5, 0, nil, "NO", nil, "", "", 3).
		AddRow("d", "decimal", "decimal(20,0)", nil, 20, 0, nil, "NO", nil, "", "", 4)
	m.ExpectQuery("FROM information_schema.COLUMNS").WithArgs("dst", "orders").WillReturnRows(rows)
	m.ExpectQuery("FROM information_schema.TRIGGERS").WithArgs("dst", "orders").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	w := &GBase8aWriter{db: db, schema: "dst"}
	info := &source.TableDDLInfo{TableName: "orders", Columns: []source.ColumnInfo{
		{Name: "a", DataType: "int", FormattedType: "int(11)"}, {Name: "b", DataType: "int"},
		{Name: "c", DataType: "tinyint"}, {Name: "d", DataType: "bigint", FormattedType: "bigint unsigned"},
	}}
	p, err := w.PlanTable(t.Context(), info, GBase8aDistribution{}, true, false)
	require.NoError(t, err)
	require.Empty(t, p.Statements)
	require.True(t, p.CheckValues)
	require.Equal(t, "BIGINT(20)", p.ColumnTypes["b"])
	require.Equal(t, "INT", p.columns["a"].Kind)
	require.Equal(t, "BIGINT", p.columns["b"].Kind)
	require.Equal(t, "SMALLINT", p.columns["c"].Kind)
	require.Equal(t, "DECIMAL", p.columns["d"].Kind)
	require.Len(t, p.Warnings, 3)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestGBase8aAutoSourceFailureWarnsOnce(t *testing.T) {
	info := &source.TableDDLInfo{TableName: "code_itemlev", Columns: []source.ColumnInfo{
		{Name: "SYSID", DataType: "int", FormattedType: "int(11)", Extra: "auto_increment"},
	}}
	for _, tc := range []struct {
		name, cause string
		dist        GBase8aDistribution
	}{
		{"non-unique", "缺少独立唯一键，无法安全续号", GBase8aDistribution{}},
		{"query error with target restriction", "读取范围失败", GBase8aDistribution{Mode: "hash", Columns: []string{"SYSID"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &GBase8aWriter{schema: "dst", autoSupported: true}
			p, err := w.PlanTable(t.Context(), info, tc.dist, false, false, GBase8aAutoRange{SourceErr: errors.New(tc.cause)})
			require.NoError(t, err)
			require.Empty(t, p.NativeAuto)
			require.NotContains(t, p.Statements[0].SQL, "AUTO_INCREMENT")
			require.Equal(t, "INT", p.ColumnTypes["SYSID"])
			require.Len(t, p.Warnings, 1)
			auto := p.Warnings[0]
			require.Equal(t, "SYSID", auto.Column)
			require.Contains(t, auto.Reason, tc.cause)
			require.Contains(t, auto.Reason, "普通数值列")
			require.Contains(t, auto.Reason, "显式提供 ID")
			require.NotContains(t, auto.Reason, "无法确认源自增范围和下一值")
			if tc.dist.Mode == "hash" {
				require.Contains(t, auto.Reason, "HASH 分布键")
			}
		})
	}
}

func TestGBase8aValidateEncodedPacket(t *testing.T) {
	w := &GBase8aWriter{schema: "dst", packet: 160}
	cols, types := []string{"data"}, []string{"longblob"}
	info := &source.TableDDLInfo{TableName: "docs", Columns: []source.ColumnInfo{{Name: "data", DataType: "longblob"}}}
	p, err := w.PlanTable(t.Context(), info, GBase8aDistribution{}, false, false)
	require.NoError(t, err)
	require.True(t, p.CheckValues)
	require.NoError(t, w.ValidateGBase8aBatch("docs", cols, types, [][]any{{[]byte(strings.Repeat("a", 80))}, {[]byte(strings.Repeat("b", 80))}}))
	require.ErrorContains(t, w.ValidateGBase8aBatch("docs", cols, types, [][]any{{make([]byte, 80)}}), "写入包限制")
	require.Error(t, w.ValidateGBase8aBatch("docs", []string{"unknown"}, types, [][]any{{nil}}))
	require.Error(t, w.ValidateGBase8aBatch("docs", cols, types, [][]any{{nil, nil}}))
}
