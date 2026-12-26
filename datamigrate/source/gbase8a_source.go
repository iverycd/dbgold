package source

import (
	"context"
	"fmt"
)

// GBase8aTableSource supplies the selected source tables to the common GCluster
// planner. ColumnInfo.DataType describes the validated transfer representation;
// FormattedType retains the source spelling for diagnostics.
type GBase8aTableSource interface {
	DBType() string
	MigrationSchema() string
	CheckGBase8aSource(context.Context) (string, error)
	ListTables(context.Context) ([]string, error)
	ListTablesByName(context.Context, []string) ([]string, error)
	GetTableSourceDDL(context.Context, string) (string, error)
	GetCommentsForTables(context.Context, []string) ([]CommentInfo, error)
	GBase8aTable(context.Context, string) (*TableDDLInfo, error)
	PartitionMetadata(context.Context, string) (*PartitionSpec, error)
	GBase8aLeafCounts(context.Context, string, *PartitionSpec) (map[string]int64, error)
	StreamGBase8aRows(context.Context, string, string, []ColumnInfo, int, func([][]any) error) error
	GBase8aForeignKeys(context.Context, string) ([]FKInfo, error)
	PartitionHasChecks(context.Context, string) (bool, error)
	PartitionIndexes(context.Context, string) ([]IndexInfo, error)
	GetPrimaryKey(context.Context, string) ([]string, error)
	GBase8aAutoValues(context.Context, string, string, string) (string, string, string, error)
	GBase8aAutoRow(context.Context, string, string, string, []ColumnInfo) ([]any, error)
}

// GBase8aStaticColumn is used by the dialect and type registry outside a
// live migration. Never guess a decimal width when profiling is required.
func GBase8aStaticColumn(product string, c ColumnInfo) (ColumnInfo, error) {
	switch product {
	case "mysql":
		return c, nil
	case "oracle":
		profile, err := oracle8aType(&c)
		if err != nil {
			return ColumnInfo{}, err
		}
		if !profile {
			oracle8aDefault(&c)
			return c, nil
		}
	case "postgres":
		if (c.DataType != "numeric" && c.DataType != "decimal") || c.Precision > 0 {
			if err := pg8aColumn(&c, false); err != nil {
				return ColumnInfo{}, err
			}
			return c, nil
		}
	default:
		return ColumnInfo{}, fmt.Errorf("GBase 8a 不支持来源 %s", product)
	}
	return ColumnInfo{}, fmt.Errorf("列 %s 需要在迁移预检中读取实际数值才能确定精度", c.Name)
}
