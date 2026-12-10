package target

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
)

var xuguPartitionVersion = regexp.MustCompile(`(?i)^XuguDB\s+V?12\.[0-9]+\.[0-9]+(?:\s|$)`)

func (w *XuguWriter) InspectPartitionProfile(ctx context.Context) (partition.Profile, error) {
	p := partition.Profile{Product: "xugu", Schema: w.schema}
	if err := w.db.QueryRowContext(ctx, "SELECT VERSION() FROM DUAL").Scan(&p.Version); err != nil {
		return p, err
	}
	if !xuguPartitionVersion.MatchString(strings.TrimSpace(p.Version)) {
		return p, fmt.Errorf("分区适配需要虚谷 V12，目标版本为 %q", p.Version)
	}
	p.Features = map[string]bool{"inline_xugu": true, partition.FeatureRange: true, partition.FeatureList: true, partition.FeatureMultiRange: true, partition.FeatureMultiList: true, partition.FeatureHash: true, partition.FeatureSubpartition: true, partition.FeatureDefaultList: true, "row_movement": true}
	return p, nil
}

func (w *XuguWriter) InspectPartitionTable(ctx context.Context, table string) (*source.PartitionSpec, error) {
	return source.ReadPartitionMetadata(ctx, w.db, "xugu", w.schema, table)
}

func (w *XuguWriter) CountPartitionRows(ctx context.Context, table string, spec *source.PartitionSpec) (map[string]int64, error) {
	return source.CountPartitionRows(ctx, w.db, "xugu", w.schema, table, spec)
}

// Re-read routing columns even for an empty table. A name/bound-only catalog
// comparison cannot detect that a DATE key became VARCHAR or accepted NULL.
func (w *XuguWriter) VerifyPartitionKeyColumns(ctx context.Context, table string, plan *partition.Plan) error {
	if plan == nil || plan.Target == nil || !strings.HasPrefix(plan.Rule, "mysql-xugu-native-partitions") || len(plan.KeyColumns) == 0 {
		return fmt.Errorf("虚谷分区计划缺少完整的键列定义")
	}
	columns, err := readXuguColumns(ctx, w.db, w.schema, table)
	if err != nil {
		return err
	}
	physical := make(map[string]xuguPhysicalColumn, len(columns))
	for _, c := range columns {
		physical[c.Name] = c
	}
	for _, key := range plan.KeyColumns {
		col, ok := physical[key.Column]
		if !ok {
			return fmt.Errorf("虚谷分区键列 %q 缺失", key.Column)
		}
		want, got := key.DataType, col.FormattedType
		if want == "INT" {
			want = "INTEGER"
		}
		if got == "INT" {
			got = "INTEGER"
		}
		if got != want || !ConstraintChecksDeferred(ctx) && col.IsNullable != key.Nullable || col.Generated != "" || col.replaceNull {
			return fmt.Errorf("虚谷分区键列 %s 的类型或可空性漂移，期望 %s (nullable=%t)，实际 %s (nullable=%t)", key.Column, want, key.Nullable, got, col.IsNullable)
		}
	}
	return nil
}
