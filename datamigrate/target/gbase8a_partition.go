package target

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/source"
)

// GCluster 9.5.3.28 omits ordinary tables from PARTITIONS. Check the table
// itself first, so a missing/hidden table or a missing partition catalog
// cannot be interpreted as an ordinary table.
func (w *GBase8aWriter) GBase8aPartitionMetadata(ctx context.Context, table string) (*source.PartitionSpec, error) {
	var kind, options string
	err := w.db.QueryRowContext(ctx, `SELECT TABLE_TYPE, CREATE_OPTIONS FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`, w.schema, table).Scan(&kind, &options)
	if err != nil {
		return nil, fmt.Errorf("读取 GBase 8a 表 %s 的分区标记: %w", table, err)
	}
	if !strings.EqualFold(kind, "BASE TABLE") {
		return nil, fmt.Errorf("目标对象 %s 不是普通表", table)
	}
	if !slices.Contains(strings.Fields(strings.ToLower(options)), "partitioned") {
		return nil, nil
	}
	// GCluster and MySQL expose the same ordered PARTITIONS columns, integer
	// boundaries and physical PARTITION(name) selectors. Reuse only those
	// catalog/selector adapters, not MySQL's HASH/KEY routing algorithms.
	spec, err := source.ReadPartitionMetadata(ctx, w.db, "mysql", w.schema, table)
	if err != nil {
		return nil, fmt.Errorf("读取 GBase 8a 表 %s 的分区定义: %w", table, err)
	}
	if spec == nil || len(spec.Keys) != 1 || spec.Keys[0].Column == "" || (spec.Method != "LIST" && spec.Method != "RANGE") {
		return nil, fmt.Errorf("目标表 %s 不是可核验的单列 RANGE/LIST 分区表", table)
	}
	spec.RowMovement = "disabled"
	return spec, nil
}

func (w *GBase8aWriter) GBase8aLeafCounts(ctx context.Context, table string, spec *source.PartitionSpec) (map[string]int64, error) {
	if spec != nil {
		return source.CountPartitionRows(ctx, w.db, "mysql", w.schema, table, spec)
	}
	n, err := w.CountRows(ctx, table)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"": n}, nil
}
