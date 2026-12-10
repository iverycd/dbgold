package datamigrate

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"

	"github.com/stretchr/testify/require"
)

type damengDataNumberReader struct {
	*partitionFlowReader
	product string
}

func (r *damengDataNumberReader) DBType() string { return r.product }

func (r *damengDataNumberReader) StreamPartitionRows(_ context.Context, table string, batch int, consume func([]string, []string, [][]any) error) error {
	if r.product != "oracle" {
		return fmt.Errorf("神通必须使用达梦专用游标")
	}
	return r.streamDataNumbers(table, batch, consume)
}

type damengOscarDataNumberReader struct{ *damengDataNumberReader }

func (r *damengOscarDataNumberReader) StreamOscarDamengTable(_ context.Context, table string, batch int, consume func([]string, []string, [][]any) error) error {
	return r.streamDataNumbers(table, batch, consume)
}

func (r *damengDataNumberReader) streamDataNumbers(table string, batch int, consume func([]string, []string, [][]any) error) error {
	r.streamed = append(r.streamed, table)
	columns := r.ddl[table].Columns
	names := []string{columns[0].Name, columns[1].Name}
	types := []string{columns[0].DataType, columns[1].DataType}
	rows := r.rows[table]
	for start := 0; start < len(rows); start += batch {
		if err := consume(names, types, rows[start:min(start+batch, len(rows))]); err != nil {
			return err
		}
	}
	return nil
}

type damengDataNumberFixtureWriter struct {
	*partitionFlowWriter
	inspected  map[string]bool
	configured map[string]map[string]target.DamengDataNumber
	written    map[string][][]any
}

func (*damengDataNumberFixtureWriter) DBType() string           { return "dameng" }
func (*damengDataNumberFixtureWriter) Dialect() dialect.Dialect { return dialect.NewDaMeng() }

func (w *damengDataNumberFixtureWriter) PlanOracleDamengDataNumbers(_ context.Context, info *source.TableDDLInfo, _ dialect.TypeOpt, candidates map[string]bool, partitionVerified bool) (map[string]target.DamengDataNumber, error) {
	return w.planNumbers(info, candidates, partitionVerified)
}

func (w *damengDataNumberFixtureWriter) PlanOscarDamengDataNumbers(_ context.Context, info *source.TableDDLInfo, candidates map[string]bool, partitionVerified bool) (map[string]target.DamengDataNumber, error) {
	return w.planNumbers(info, candidates, partitionVerified)
}

func (w *damengDataNumberFixtureWriter) planNumbers(info *source.TableDDLInfo, candidates map[string]bool, partitionVerified bool) (map[string]target.DamengDataNumber, error) {
	if len(candidates) != 1 || !candidates["AMOUNT"] {
		return nil, fmt.Errorf("只应采用原始无界列 AMOUNT 的目标精度: %v", candidates)
	}
	w.inspected[strings.ToUpper(info.TableName)] = partitionVerified
	return map[string]target.DamengDataNumber{"AMOUNT": {Precision: 26, Scale: 2}}, nil
}

func (w *damengDataNumberFixtureWriter) ConfigureDamengDataNumbers(plans map[string]map[string]target.DamengDataNumber) {
	w.configured = plans
}

func (w *damengDataNumberFixtureWriter) CopyData(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	if len(cols) != 2 || cols[1] != "AMOUNT" {
		return fmt.Errorf("写入未使用物理列名: %v", cols)
	}
	if got := w.configured[table]["AMOUNT"]; got != (target.DamengDataNumber{Precision: 26, Scale: 2}) {
		return fmt.Errorf("写入时缺少计划中的 NUMBER(26,2): %v", got)
	}
	w.written[table] = append(w.written[table], rows...)
	return w.partitionFlowWriter.CopyData(ctx, table, cols, types, rows)
}

func (w *damengDataNumberFixtureWriter) CountPartitionRows(ctx context.Context, table string, spec *source.PartitionSpec) (map[string]int64, error) {
	counts, err := w.partitionFlowWriter.CountPartitionRows(ctx, table, spec)
	return map[string]int64{"LOW": counts["Dst.Low"], "HIGH": counts["Dst.High"]}, err
}

func newDamengDataNumberRun(t *testing.T, product string) (*Migrator, *damengDataNumberReader, *damengDataNumberFixtureWriter) {
	t.Helper()
	m, baseReader, baseWriter := newPartitionFlow(t, "Broken", "Healthy", "Outside")
	for _, table := range baseReader.tables {
		id := &baseReader.ddl[table].Columns[0]
		amountType := "NUMERIC"
		if product == "oracle" {
			id.DataType, id.Precision = "NUMBER", 10
			amountType = "NUMBER"
		}
		baseReader.ddl[table].Columns = append(baseReader.ddl[table].Columns, source.ColumnInfo{Name: "Amount", DataType: amountType, IsNullable: true})
	}
	baseReader.rows["Broken"] = [][]any{{int64(1), "1.25"}, {int64(11), "1.251"}}
	baseReader.rows["Healthy"] = [][]any{{int64(1), "1.25"}}
	r := &damengDataNumberReader{partitionFlowReader: baseReader, product: product}
	w := &damengDataNumberFixtureWriter{partitionFlowWriter: baseWriter, inspected: map[string]bool{}, written: map[string][][]any{}}
	m.reader, m.writer = r, w
	if product == "oscar" {
		m.reader = &damengOscarDataNumberReader{r}
	}
	m.cfg.TargetDBType, m.cfg.Content = "dameng", "data_only"
	m.cfg.Mode, m.cfg.Filter = "include", "Broken,Healthy"
	m.cfg.IntraTableParallel = 1
	return m, r, w
}

func TestDamengDataOnlyPlanExistingNumbersWithoutReadingSourceRows(t *testing.T) {
	for _, product := range []string{"oracle", "oscar"} {
		t.Run(product, func(t *testing.T) {
			m, r, w := newDamengDataNumberRun(t, product)

			plan := m.PreflightPartitions(t.Context())

			require.True(t, plan.Ready && plan.CanStart, "%+v", plan.Issues)
			require.Equal(t, map[string]bool{"BROKEN": false, "HEALTHY": false}, w.inspected)
			require.Len(t, plan.Issues, 2)
			for _, issue := range plan.Issues {
				require.Equal(t, "warning", issue.Severity)
				require.Contains(t, issue.Reason, "NUMBER(26,2)")
			}
			require.Empty(t, r.streamed)
			require.Empty(t, r.pageReads)
			require.Empty(t, w.written)
			require.Empty(t, w.created)
		})
	}
}

func TestDamengDataOnlyValidatesExistingNumberBeforeFirstWrite(t *testing.T) {
	for _, tc := range []struct {
		name, product, badValue string
		partitioned             bool
	}{
		{name: "Oracle", product: "oracle"},
		{name: "Oracle integer overflow", product: "oracle", badValue: "1e24"},
		{name: "Oscar append", product: "oscar"},
		{name: "Oracle partition append", product: "oracle", partitioned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, r, w := newDamengDataNumberRun(t, tc.product)
			if tc.badValue != "" {
				r.rows["Broken"][1][1] = tc.badValue
			}
			w.counts["HEALTHY"] = map[string]int64{"Dst.Low": 3, "Dst.High": 2}
			if tc.partitioned {
				spec := partitionFlowSpec()
				spec.Method, spec.Keys[0].DataType = "RANGE", "NUMBER"
				r.specs["Healthy"] = spec
				w.profile = partition.Profile{Product: "dameng", Version: "8", Schema: "Dst", Features: map[string]bool{"inline_oracle": true, partition.FeatureRange: true}}
				w.actual = func(string) *source.PartitionSpec { return m.partitionState.tables["Healthy"].Plan.Target }
			}

			report := m.Run(t.Context())

			require.Len(t, report.Tables.Items, 1, "%+v", report.Tables)
			blocked := report.Tables.Items[0]
			require.Equal(t, "Broken", blocked.Name)
			require.Equal(t, "preflight", blocked.Stage)
			require.Contains(t, blocked.Error, "列 Amount 的数据不能无损写入 NUMBER(26,2)")
			require.Contains(t, blocked.Error, "整数位或小数位超出")
			require.Equal(t, map[string]bool{"BROKEN": false, "HEALTHY": tc.partitioned}, w.inspected)
			require.Empty(t, w.configured)
			require.ElementsMatch(t, []string{"Broken", "Healthy", "Healthy"}, r.streamed)
			require.Empty(t, r.pageReads)
			require.Empty(t, w.created)
			require.Equal(t, map[string][][]any{"HEALTHY": {{int64(1), "1.25"}}}, w.written)
			require.Equal(t, map[string]int64{"Dst.Low": 4, "Dst.High": 2}, w.counts["HEALTHY"])
			require.Equal(t, 1, report.Data.Success, "%+v", report.Data)
			require.Equal(t, []TableRowCount{{Table: "HEALTHY", Src: 1, Dst: 1, Match: true}}, report.RowCounts)
			require.NotEmpty(t, report.Warnings)
			require.Contains(t, report.Warnings[0].Reason, "NUMBER(26,2)")
			require.EqualValues(t, 0, r.ddl["Healthy"].Columns[1].Precision)
			require.EqualValues(t, 0, r.ddl["Healthy"].Columns[1].Scale)
		})
	}
}

func TestFixedNumericNonRoutingColumn(t *testing.T) {
	partitionBy := func(column string) *source.PartitionSpec {
		return &source.PartitionSpec{Keys: []source.PartitionKey{{Column: column}}}
	}
	subpartitionBy := func(root, column string) *source.PartitionSpec {
		spec := partitionBy(root)
		spec.Partitions = []source.Partition{{Subpartition: partitionBy(column)}}
		return spec
	}
	srcKey, dstKey := partitionBy("RouteKey"), partitionBy("ROUTE_KEY")
	srcExpr := &source.PartitionSpec{Keys: []source.PartitionKey{{Expression: "ABS(RouteKey)"}}}
	dstExpr := subpartitionBy("ROUTE_KEY", "OTHER_KEY")
	dstExpr.Partitions[0].Subpartition.Keys[0].Expression = "ABS(OTHER_KEY)"
	for _, tc := range []struct {
		name    string
		src     *source.PartitionSpec
		dst     *source.PartitionSpec
		allowed bool
	}{
		{name: "non-key", src: srcKey, dst: dstKey, allowed: true},
		{name: "source partition key", src: partitionBy("Amount"), dst: dstKey},
		{name: "mapped target partition key", src: srcKey, dst: partitionBy("AMOUNT_MAPPED")},
		{name: "source subpartition key", src: subpartitionBy("RouteKey", "Amount"), dst: dstKey},
		{name: "mapped target subpartition key", src: srcKey, dst: subpartitionBy("ROUTE_KEY", "AMOUNT_MAPPED")},
		{name: "source partition expression", src: srcExpr, dst: dstKey},
		{name: "target subpartition expression", src: srcKey, dst: dstExpr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Migrator{
				dmPlans: map[string]*damengTablePlan{"Ledger": {columns: map[string]string{"Amount": "AMOUNT_MAPPED"}}},
				partitionState: &partitionRunState{tables: map[string]*PartitionTableResult{
					"Ledger": {Source: tc.src, Plan: &partition.Plan{Target: tc.dst}},
				}},
			}

			require.Equal(t, tc.allowed, m.fixedNumericNonRoutingColumn("Ledger", "Amount"))
		})
	}
}
