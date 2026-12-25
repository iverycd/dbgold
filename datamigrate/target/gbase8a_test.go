package target

import (
	"errors"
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
				require.Equal(t, "DECIMAL(20,0)", p.ColumnTypes["id"])
				require.NotEmpty(t, p.Warnings)
				require.Contains(t, p.Warnings[0].Reason, "普通数值列")
				if tc.label == "missing" || tc.label == "empty error" {
					require.Contains(t, p.Warnings[0].Reason, "无法确认源自增范围和下一值")
				}
				require.NoError(t, w.ValidateGBase8aBatch("users", []string{"id"}, []string{"bigint"}, [][]any{{"18446744073709551615"}}))
			}
		})
	}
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
			require.Len(t, p.Warnings, 2)
			auto, conversion := p.Warnings[0], p.Warnings[1]
			require.Equal(t, "SYSID", auto.Column)
			require.Contains(t, auto.Reason, tc.cause)
			require.Contains(t, auto.Reason, "普通数值列")
			require.Contains(t, auto.Reason, "显式提供 ID")
			require.NotContains(t, auto.Reason, "无法确认源自增范围和下一值")
			if tc.dist.Mode == "hash" {
				require.Contains(t, auto.Reason, "HASH 分布键")
			}
			require.Equal(t, "SYSID", conversion.Column)
			require.Contains(t, conversion.Reason, "int(11) 转为 BIGINT")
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
