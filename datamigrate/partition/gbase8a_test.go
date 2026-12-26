package partition

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"dbgold/datamigrate/source"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func gbase8aPartitionFixture(method string) *source.TableDDLInfo {
	zero := source.PartitionValue{Kind: "number", Text: "0"}
	one := source.PartitionValue{Kind: "number", Text: "1"}
	negative := source.PartitionValue{Kind: "number", Text: "-5"}
	spec := &source.PartitionSpec{Method: method, RowMovement: "enabled", SourceDDL: "CREATE TABLE SOURCE (...)", Keys: []source.PartitionKey{{Column: "Id", DataType: "int"}}, Partitions: []source.Partition{
		{Schema: "src", Name: "Lo", Ordinal: 1}, {Schema: "src", Name: "Hi", Ordinal: 2},
	}}
	if method == "RANGE" || method == "RANGE COLUMNS" {
		spec.Partitions[0].Lower = []source.PartitionValue{{Kind: "minvalue"}}
		spec.Partitions[0].Upper = []source.PartitionValue{zero}
		spec.Partitions[1].Lower = []source.PartitionValue{zero}
		spec.Partitions[1].Upper = []source.PartitionValue{{Kind: "maxvalue"}}
		spec.Partitions[0].LowerInclusive, spec.Partitions[1].LowerInclusive = true, true
	} else {
		spec.Partitions[0].Values = [][]source.PartitionValue{{{Kind: "null"}}, {negative}}
		spec.Partitions[1].Values = [][]source.PartitionValue{{one}, {zero}}
	}
	return &source.TableDDLInfo{TableName: "Orders", Columns: []source.ColumnInfo{{Name: "Id", DataType: "int", IsNullable: true}}, Partition: spec}
}

func TestGBase8aNativePartitionSQL(t *testing.T) {
	for _, method := range []string{"RANGE", "RANGE COLUMNS", "LIST", "LIST COLUMNS"} {
		info := gbase8aPartitionFixture(method)
		plan, clause, err := CompileGBase8a(info, true)
		require.NoError(t, err)
		require.Len(t, plan.Mapping, 2)
		require.Equal(t, "Hi", plan.Mapping[1].SourceName)
		require.Equal(t, "hi", plan.Mapping[1].TargetName)
		require.Equal(t, "Id", info.Partition.Keys[0].Column)
		require.Equal(t, "id", plan.Target.Keys[0].Column)
		require.Equal(t, "enabled", plan.Source.RowMovement)
		require.Equal(t, "disabled", plan.Target.RowMovement)
		require.NotContains(t, clause, "COLUMNS")
		require.NotContains(t, clause, "SOURCE")
		if plan.Target.Method == "RANGE" {
			require.Contains(t, clause, "PARTITION BY RANGE (`id`)")
			require.Contains(t, clause, "PARTITION `hi` VALUES LESS THAN (MAXVALUE)")
		} else {
			require.Contains(t, clause, "PARTITION BY LIST (`id`)")
			require.Contains(t, clause, "PARTITION `lo` VALUES IN (NULL,-5)")
		}
	}
}

func TestGBase8aPartitionRejectsUnprovenRoutes(t *testing.T) {
	for name, change := range map[string]func(*source.TableDDLInfo){
		"hash":       func(i *source.TableDDLInfo) { i.Partition.Method = "HASH" },
		"expression": func(i *source.TableDDLInfo) { i.Partition.Keys[0] = source.PartitionKey{Expression: "YEAR(dt)"} },
		"subpartition": func(i *source.TableDDLInfo) {
			i.Partition.Partitions[0].Subpartition = &source.PartitionSpec{Method: "KEY"}
		},
		"text":             func(i *source.TableDDLInfo) { i.Columns[0].DataType = "varchar" },
		"name collapse":    func(i *source.TableDDLInfo) { i.Partition.Partitions[1].Name = "lo" },
		"incomplete order": func(i *source.TableDDLInfo) { i.Partition.Partitions[0].Ordinal = 3 },
		"hole":             func(i *source.TableDDLInfo) { i.Partition.Partitions[1].Lower[0].Text = "1" },
		"injection":        func(i *source.TableDDLInfo) { i.Partition.Partitions[0].Upper[0].Text = "1); DROP TABLE t; --" },
	} {
		t.Run(name, func(t *testing.T) {
			info := gbase8aPartitionFixture("RANGE COLUMNS")
			change(info)
			p, q, err := CompileGBase8a(info, false)
			require.Error(t, err)
			require.Nil(t, p)
			require.Empty(t, q)
		})
	}
	info := gbase8aPartitionFixture("LIST")
	info.Partition.Partitions[1].Values = info.Partition.Partitions[0].Values
	_, _, err := CompileGBase8a(info, false)
	require.ErrorContains(t, err, "重复")
}

func TestGBase8aPartitionIntegerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		kind, valid, invalid string
	}{
		{"TINYINT", "-127", "-128"},
		{"SMALLINT", "32767", "32768"},
		{"INT", "2147483647", "2147483648"},
		{"BIGINT", "9223372036854775806", "18446744073709551615"},
	} {
		for _, method := range []string{"RANGE", "LIST"} {
			t.Run(tc.kind+"/"+method, func(t *testing.T) {
				info := gbase8aPartitionFixture(method)
				info.Columns[0].DataType = tc.kind
				partitions := info.Partition.Partitions
				for _, value := range []string{tc.valid, tc.invalid} {
					if method == "RANGE" {
						partitions[0].Upper[0].Text = value
						partitions[1].Lower[0].Text = value
					} else {
						partitions[1].Values[0][0].Text = value
					}
					p, q, err := CompileGBase8a(info, true)
					if value == tc.valid {
						require.NoError(t, err)
						require.Equal(t, tc.kind, p.Target.Keys[0].DataType)
						require.Contains(t, q, value)
					} else {
						require.ErrorContains(t, err, tc.kind)
						require.Nil(t, p)
						require.Empty(t, q)
					}
				}
			})
		}
	}
}

func TestGBase8aPartitionAppendUsesActualKeyType(t *testing.T) {
	info := gbase8aPartitionFixture("LIST")
	info.Columns[0].FormattedType = "int(11) unsigned"
	info.Partition.Partitions[1].Values[0][0].Text = "4294967295"
	_, _, err := CompileGBase8a(info, true)
	require.ErrorContains(t, err, "INT")
	p, _, err := CompileGBase8aForTarget(info, true, map[string]string{"id": "bigint(20)"})
	require.NoError(t, err)
	require.Equal(t, "BIGINT", p.Target.Keys[0].DataType)
	info.Partition.Partitions[1].Values[0][0].Text = "128"
	for _, decl := range []string{"tinyint(4)", "DECIMAL(20,0)", ""} {
		_, _, err := CompileGBase8aForTarget(info, false, map[string]string{"Id": decl})
		require.Error(t, err, decl)
	}
}

func TestGBase8aPartitionRoutingIntegration(t *testing.T) {
	dsn := os.Getenv("DBGOLD_GBASE8A_TEST_DSN")
	if dsn == "" {
		t.Skip("set DBGOLD_GBASE8A_TEST_DSN to an isolated GCluster test database")
	}
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	require.NotEmpty(t, cfg.DBName)
	cfg.InterpolateParams = true
	db, err := sql.Open("mysql", cfg.FormatDSN())
	require.NoError(t, err)
	defer db.Close()
	ctx := t.Context()
	var version string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT VERSION() FROM dual").Scan(&version))
	require.Contains(t, version, "9.5.3.28")
	for _, kind := range []string{"tinyint", "int", "bigint"} {
		for _, method := range []string{"RANGE", "LIST"} {
			t.Run(kind+"/"+method, func(t *testing.T) {
				name := fmt.Sprintf("dbg8a_route_%d", time.Now().UnixNano())
				info := gbase8aPartitionFixture(method)
				info.Columns[0].DataType = kind
				p, q, err := CompileGBase8a(info, false)
				require.NoError(t, err)
				for i := range p.Target.Partitions {
					p.Target.Partitions[i].Schema = cfg.DBName
				}
				dist := " REPLICATED"
				if method == "LIST" {
					dist = " DISTRIBUTED BY ('Id')"
				}
				_, err = db.ExecContext(ctx, "CREATE TABLE "+name+" (`Id` "+p.Target.Keys[0].DataType+")"+dist+q)
				require.NoError(t, err)
				defer func() { _, err := db.Exec("DROP TABLE " + name); require.NoError(t, err) }()
				actual, err := source.ReadPartitionMetadata(ctx, db, "mysql", cfg.DBName, name)
				require.NoError(t, err)
				require.NotNil(t, actual)
				actual.RowMovement = "disabled"
				require.NoError(t, Equivalent(p.Target, actual))
				_, err = db.ExecContext(ctx, "INSERT INTO "+name+" VALUES (NULL),(-5),(0),(0),(1)")
				require.NoError(t, err)
				counts, err := source.CountPartitionRows(ctx, db, "mysql", cfg.DBName, name, p.Target)
				require.NoError(t, err)
				require.Equal(t, map[string]int64{cfg.DBName + ".lo": 2, cfg.DBName + ".hi": 3}, counts)
			})
		}
	}
}

func TestGBase8aCrossSourcePartitionRouting(t *testing.T) {
	for _, src := range []string{"postgres", "oracle"} {
		t.Run(src, func(t *testing.T) {
			info := gbase8aPartitionFixture("RANGE")
			info.Partition.RowMovement = "disabled"
			_, _, err := CompileGBase8aSource(src, info, true, nil)
			require.ErrorContains(t, err, "NULL")
			info.Columns[0].IsNullable = false
			_, _, err = CompileGBase8aSource(src, info, true, map[string]string{"id": "SMALLINT"})
			require.ErrorContains(t, err, "范围")
			if src == "postgres" {
				ps := info.Partition.Partitions
				ps[0], ps[1] = ps[1], ps[0]
				ps[0].Ordinal, ps[1].Ordinal = 1, 2
			}
			plan, q, err := CompileGBase8aSource(src, info, true, map[string]string{"id": "BIGINT"})
			require.NoError(t, err)
			require.Contains(t, q, "PARTITION BY RANGE")
			require.Equal(t, "lo", plan.Target.Partitions[0].Name)
			require.Equal(t, "Lo", plan.Mapping[0].SourceName)
			require.Equal(t, source.ClonePartitionSpec(info.Partition), plan.Source)
			if src == "postgres" {
				require.Equal(t, "Hi", plan.Source.Partitions[0].Name)
				info.Partition.Partitions[0].Lower[0].Text = "1"
			} else {
				info.Partition.RowMovement = "enabled"
			}
			_, _, err = CompileGBase8aSource(src, info, true, nil)
			require.Error(t, err)
		})
	}
}
