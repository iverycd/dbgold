package datamigrate

import (
	"context"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type tableTypeRepairPGReader struct {
	pgPlanReader
}

func (r *tableTypeRepairPGReader) GetTableDDLInfo(_ context.Context, table string) (*source.TableDDLInfo, error) {
	for _, item := range r.snapshot.Tables {
		if item.Info.TableName == table {
			return &item.Info, nil
		}
	}
	return nil, nil
}

func (r *tableTypeRepairPGReader) ReadPGMySQLSnapshot(_ context.Context, options source.PGMySQLSnapshotOptions) (*source.PGSnapshot, error) {
	return r.snapshot, nil
}

func (r *tableTypeRepairPGReader) GetPrimaryKey(context.Context, string) ([]string, error) {
	return []string{"id"}, nil
}

type tableTypeRepairMySQLWriter struct{ pgPlanWriter }

func (w *tableTypeRepairMySQLWriter) Dialect() dialect.Dialect { return dialect.NewMySQL() }

func TestRepairTableTypesPGNumericAndFingerprint(t *testing.T) {
	object := repair.Object{Kind: "table", Schema: "target", SourceTable: "mixed", TargetName: "mixed", OriginalError: "原始报错"}
	col := source.ColumnInfo{Name: "id", DataType: "numeric", IsNullable: true}
	tab := source.PGTable{Info: source.TableDDLInfo{TableName: "mixed", Columns: []source.ColumnInfo{col}}}
	reader := &tableTypeRepairPGReader{pgPlanReader{snapshot: &source.PGSnapshot{Tables: []source.PGTable{tab}}, rows: [][]any{{"1.25"}}}}
	writer := &tableTypeRepairMySQLWriter{}
	cfg := Config{TargetSchema: "target", Content: "both", PageSize: 20}

	initial, columns, err := PreviewRepairTableTypes(t.Context(), reader, writer, cfg, object, nil, nil)
	require.NoError(t, err)
	require.Empty(t, initial.Units)
	require.Equal(t, []repair.TableTypeColumn{{SourceName: "id", SourceType: "numeric", TargetName: "id", TargetType: "INT"}}, columns)

	_, _, err = PreviewRepairTableTypes(t.Context(), reader, writer, cfg, object, nil, map[string]string{"id": "DECIMAL(18,1)"})
	require.ErrorContains(t, err, "不能无损迁移")

	checked, columns, err := PreviewRepairTableTypes(t.Context(), reader, writer, cfg, object, map[string]string{"id": "weight"}, map[string]string{"id": "decimal(18, 4)"})
	require.NoError(t, err)
	require.Equal(t, "DECIMAL(18,4)", columns[0].TargetType)
	require.Equal(t, "weight", columns[0].TargetName)
	require.Equal(t, object.OriginalError, checked.OriginalError)
	require.Len(t, checked.Units, 1)
	require.Contains(t, checked.Units[0].SQL, "  `weight` DECIMAL(18,4)")
	require.NotContains(t, checked.Units[0].SQL, "DROP")
	require.Equal(t, map[string]string{"weight": "DECIMAL(18,4)"}, checked.TableTypePlan.TargetTypes)
	require.Zero(t, writer.mutations)

	replanned, _, err := PreviewRepairTableTypes(t.Context(), reader, writer, cfg, checked, checked.ColumnMapping, checked.TableTypePlan.ColumnTypes)
	require.NoError(t, err)
	require.Equal(t, checked.TableTypePlan, replanned.TableTypePlan)
	require.Equal(t, checked.Units, replanned.Units)

	reader.snapshot.Tables[0].Info.Columns[0].IsNullable = false
	_, _, err = PreviewRepairTableTypes(t.Context(), reader, writer, cfg, checked, checked.ColumnMapping, checked.TableTypePlan.ColumnTypes)
	require.ErrorContains(t, err, "与已保存的修复计划不同")
}

type repairDecimalReader struct {
	source.Reader
	product string
	last    string
}

func (r repairDecimalReader) DBType() string { return r.product }

func (r repairDecimalReader) GetPrimaryKey(context.Context, string) ([]string, error) {
	if r.product == "oscar" {
		panic("Oscar recovery must check rows through its cursor")
	}
	return []string{"id"}, nil
}

func (r repairDecimalReader) ReadPage(_ context.Context, _ string, _ []string, offset, _ int64) ([]string, []string, [][]any, error) {
	rows := [][]any{{"1.25"}, {r.last}}
	return []string{"amount"}, []string{"NUMBER"}, rows[offset:], nil
}

func (r repairDecimalReader) StreamOscarDamengTable(_ context.Context, _ string, _ int, consume func([]string, []string, [][]any) error) error {
	names, types := []string{"amount"}, []string{"NUMERIC"}
	if err := consume(names, types, [][]any{{"1.25"}}); err != nil {
		return err
	}
	return consume(names, types, [][]any{{r.last}})
}

func TestDamengRepairDecimalPrechecksCapacityAndDriverEncoding(t *testing.T) {
	for _, src := range []string{"oracle", "oscar"} {
		t.Run(src, func(t *testing.T) {
			r := repairDecimalReader{product: src, last: "1.250000"}
			columns := []source.ColumnInfo{{Name: "amount", DataType: "NUMBER"}}
			types := map[string]string{"amount": "DECIMAL(20,6)"}
			require.NoError(t, validateRepairTypeValues(t.Context(), r, "T", columns, types, 20, "dameng"))

			r.last = "1.2500001"
			require.ErrorContains(t, validateRepairTypeValues(t.Context(), r, "T", columns, types, 20, "dameng"), "小数位超出目标精度")

			types["amount"] = "DECIMAL(38,19)"
			r.last = "-1234567890123456789.1234567890123456789"
			require.ErrorContains(t, validateRepairTypeValues(t.Context(), r, "T", columns, types, 20, "dameng"), "有效精度")
		})
	}
}

var _ target.Writer = (*tableTypeRepairMySQLWriter)(nil)
