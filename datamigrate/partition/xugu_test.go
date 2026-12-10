package partition

import (
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func compileXuguTest(spec *source.PartitionSpec, cols ...source.ColumnInfo) (*Plan, error) {
	return Compile(&source.TableDDLInfo{TableName: "Events", Columns: cols, Partition: spec},
		[]dialect.Statement{{SQL: `CREATE TABLE "Dst"."Events" ("At" DATE, "Id" INT)`}},
		Profile{Product: "xugu", Version: "XuguDB 12.0.0", Features: map[string]bool{"inline_xugu": true}},
		Options{SourceType: "mysql", TargetType: "xugu", TargetSchema: "Dst"})
}

func xuguTestRange(key source.PartitionKey, v source.PartitionValue) *source.PartitionSpec {
	return &source.PartitionSpec{Method: "RANGE", Keys: []source.PartitionKey{key}, RowMovement: "enabled", Partitions: []source.Partition{
		{Schema: "Src", Name: "Past", Ordinal: 1, LowerInclusive: true, Lower: []source.PartitionValue{{Kind: "minvalue"}}, Upper: []source.PartitionValue{v}},
		{Schema: "Src", Name: "Future", Ordinal: 2, LowerInclusive: true, Lower: []source.PartitionValue{v}, Upper: []source.PartitionValue{{Kind: "maxvalue"}}},
	}}
}

func TestXuguRangeCalendarAndTemplate(t *testing.T) {
	for _, tc := range []struct{ expr, kind, bound, want string }{
		{"YEAR(`At`)", "date", "2024", "2024-01-01"},
		{"TO_DAYS(`At`)", "datetime", "733321", "2007-10-07 00:00:00"},
		{"TO_DAYS(`At`)", "date", "739310", "2024-02-29"},
	} {
		t.Run(tc.expr+tc.kind, func(t *testing.T) {
			s := xuguTestRange(source.PartitionKey{Expression: tc.expr}, source.PartitionValue{Kind: "number", Text: tc.bound})
			for i := range s.Partitions {
				s.Partitions[i].Subpartition = &source.PartitionSpec{Method: "LINEAR HASH", Algorithm: "mysql-linear-hash", Keys: []source.PartitionKey{{Column: "Id"}},
					Partitions: []source.Partition{{Schema: "Src", Name: "Child" + s.Partitions[i].Name, Ordinal: 1, HashModulus: 1}}}
			}
			p, err := compileXuguTest(s, source.ColumnInfo{Name: "At", DataType: tc.kind}, source.ColumnInfo{Name: "Id", DataType: "int"})
			require.NoError(t, err)
			require.Contains(t, p.Statements[0].SQL, `PARTITION BY RANGE ("At") PARTITIONS ("Past" VALUES LESS THAN ('`+tc.want+`'), "Future" VALUES LESS THAN (MAXVALUES)) SUBPARTITION BY HASH ("Id") SUBPARTITIONS ("ChildPast")`)
			require.NotContains(t, p.Statements[0].SQL, "INTERVAL")
			require.Equal(t, source.ClonePartitionSpec(s), p.Source)
			require.Equal(t, "ChildFuture", p.Mapping[1].SourceName)
			require.Equal(t, "Future", p.Mapping[1].TargetName)
			require.Equal(t, "ChildPast", p.Target.Partitions[1].Subpartition.Partitions[0].XuguTemplateName)
			drift := source.ClonePartitionSpec(p.Target)
			drift.Partitions[1].Subpartition.Partitions[0].XuguTemplateName = "Other"
			require.Error(t, Equivalent(p.Target, drift))
		})
	}
}

func TestXuguListPreservesPhysicalGroups(t *testing.T) {
	one := []source.PartitionValue{{Kind: "number", Text: "1"}, {Kind: "string", Text: "2024-02-29"}}
	s := &source.PartitionSpec{Method: "LIST COLUMNS", Keys: []source.PartitionKey{{Column: "Id"}, {Column: "At"}},
		Partitions: []source.Partition{{Schema: "Src", Name: "Zed", Ordinal: 1, Values: [][]source.PartitionValue{one}}, {Schema: "Src", Name: "Else", Ordinal: 2, Default: true}}}
	cols := []source.ColumnInfo{{Name: "Id", DataType: "int"}, {Name: "At", DataType: "date"}}
	p, err := compileXuguTest(s, cols...)
	require.NoError(t, err)
	require.Contains(t, p.Statements[0].SQL, `PARTITION BY LIST ("Id","At") PARTITIONS ("Zed" VALUES (1,'2024-02-29'), "Else" VALUES (OTHERVALUES))`)
	s.Partitions[0].Values = append(s.Partitions[0].Values, []source.PartitionValue{{Kind: "number", Text: "2"}, {Kind: "string", Text: "2024-03-01"}})
	_, err = compileXuguTest(s, cols...)
	require.ErrorContains(t, err, "不能保留分组")
	// The common one-column MySQL VALUES IN (1,2) is one physical leaf.
	s.Keys = []source.PartitionKey{{Column: "Id"}}
	s.Partitions[0].Values = [][]source.PartitionValue{{{Kind: "number", Text: "1"}}, {{Kind: "number", Text: "2"}}}
	p, err = compileXuguTest(s, cols...)
	require.Nil(t, p)
	require.ErrorContains(t, err, "LIST 分区 Zed 包含 2 个值组")
}

func TestXuguStrictRouting(t *testing.T) {
	s := xuguTestRange(source.PartitionKey{Column: "Id"}, source.PartitionValue{Kind: "number", Text: "0"})
	col := source.ColumnInfo{Name: "Id", DataType: "bigint"}
	p, err := compileXuguTest(s, col)
	require.NoError(t, err)
	require.Contains(t, p.Statements[0].SQL, `VALUES LESS THAN (0)`)
	col.IsNullable = true
	_, err = compileXuguTest(s, col)
	require.ErrorContains(t, err, "NULL")
	col.IsNullable = false
	s.Keys[0] = source.PartitionKey{Expression: "YEAR(Id)+1"}
	_, err = compileXuguTest(s, col)
	require.ErrorContains(t, err, "表达式")
	for _, method := range []string{"HASH", "LINEAR HASH", "KEY", "LINEAR KEY"} {
		t.Run(method, func(t *testing.T) {
			s := &source.PartitionSpec{Method: method, Algorithm: "mysql-mod", Keys: []source.PartitionKey{{Column: "Id"}},
				Partitions: []source.Partition{{Schema: "Src", Name: "Only", Ordinal: 1, HashModulus: 1}}}
			if strings.Contains(method, "KEY") {
				s.Algorithm = "mysql-key-innodb-2:8.0.36"
			} else if method == "LINEAR HASH" {
				s.Algorithm = "mysql-linear-hash"
			}
			p, err := compileXuguTest(s, col)
			require.NoError(t, err)
			require.Contains(t, p.Statements[0].SQL, `PARTITION BY HASH ("Id") PARTITIONS ("Only")`)
			s.Partitions = append(s.Partitions, source.Partition{Name: "Other", Ordinal: 2})
			_, err = compileXuguTest(s, col)
			require.ErrorContains(t, err, "逐行归属")
		})
	}
}

func TestXuguPartitionKeysUseMappedNumericRanges(t *testing.T) {
	col := source.ColumnInfo{Name: "Id", DataType: "bigint", FormattedType: "bigint unsigned"}
	spec := xuguTestRange(source.PartitionKey{Column: "Id"}, source.PartitionValue{Kind: "number", Text: "9223372036854775807"})
	plan, err := compileXuguTest(spec, col)
	require.NoError(t, err)
	require.Equal(t, []KeyColumnDomain{{Column: "Id", DataType: "BIGINT"}}, plan.KeyColumns)
	spec.Partitions[0].Upper[0].Text = "9223372036854775808"
	spec.Partitions[1].Lower[0].Text = "9223372036854775808"
	_, err = compileXuguTest(spec, col)
	require.ErrorContains(t, err, "超出虚谷 64 位有符号整数范围")

	decimalKey := source.ColumnInfo{Name: "Id", DataType: "decimal", Precision: 65, Scale: 30}
	spec = &source.PartitionSpec{Method: "KEY", Algorithm: "mysql-key-innodb-2:8.0.36", Keys: []source.PartitionKey{{Column: "Id"}},
		Partitions: []source.Partition{{Schema: "Src", Name: "Only", Ordinal: 1, HashModulus: 1}}}
	plan, err = compileXuguTest(spec, decimalKey)
	require.NoError(t, err)
	require.Equal(t, []KeyColumnDomain{{Column: "Id", DataType: "NUMERIC(38,30)"}}, plan.KeyColumns)
}

func TestPGXuguPartitionUsesBoundsAndPreservesLeafIdentity(t *testing.T) {
	spec := xuguTestRange(source.PartitionKey{Column: "Id"}, source.PartitionValue{Kind: "number", Text: "10"})
	spec.RowMovement = "enabled"
	spec.Partitions[0], spec.Partitions[1] = spec.Partitions[1], spec.Partitions[0]
	for i := range spec.Partitions {
		spec.Partitions[i].Ordinal = i + 1
	}
	info := &source.TableDDLInfo{TableName: "items", Columns: []source.ColumnInfo{{Name: "Id", DataType: "int4"}}, Partition: spec}
	compile := func() (*Plan, error) {
		return Compile(info, []dialect.Statement{{SQL: `CREATE TABLE "dst"."items" ("Id" INTEGER)`}},
			Profile{Product: "xugu", Version: "12", Features: map[string]bool{"inline_xugu": true}}, Options{SourceType: "postgres", TargetType: "xugu", TargetSchema: "dst"})
	}
	p, err := compile()
	require.NoError(t, err)
	require.True(t, IsXuguNativePlan(p))
	require.Equal(t, spec.Partitions[1].Name, p.Mapping[0].SourceName)
	require.Contains(t, p.Statements[0].SQL, "VALUES LESS THAN (10)")
	spec.RowMovement = "disabled"
	_, err = compile()
	require.Error(t, err)
	spec.RowMovement = "enabled"
	spec.Partitions[0].Lower[0].Text = "11"
	_, err = compile()
	require.ErrorContains(t, err, "连续")
}
