package cdc

import (
	"context"
	"database/sql"
	"fmt"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

func mysqlZeroLengthChar(table *TableInfo, i int) bool {
	return i >= 0 && i < len(table.ColumnDefinitions) && i < len(table.ColumnTypes) &&
		source.IsMySQLZeroLengthChar(source.ColumnInfo{
			DataType: table.ColumnTypes[i], FormattedType: table.ColumnDefinitions[i],
		})
}

type emptyTextCheck func(*TableInfo, int) error

// A connection's empty-string behavior and the locked column types are valid
// only for this transaction. Probe lazily, including values bound as locators.
func transactionEmptyTextCheck(ctx context.Context, tx *sql.Tx, cfg Config, meta targetSchemaMetadata) emptyTextCheck {
	if cfg.TargetDBType == "" {
		cfg.TargetDBType = "postgres"
	}
	type columnRef struct {
		table *TableInfo
		index int
	}
	checked := make(map[columnRef]bool)
	probed := make(map[string]bool)
	checkGauss := cfg.TargetDBType == "gaussdb"
	return func(table *TableInfo, i int) error {
		ref := columnRef{table, i}
		if checked[ref] {
			return nil
		}
		if mysqlZeroLengthChar(table, i) {
			typ, err := meta.emptyTextTargetType(ctx, tx, cfg, table, i)
			if err != nil {
				return fmt.Errorf("表 %s 列 %s 无法检查空串语义: %w", table.Name, table.Columns[i], err)
			}
			if !probed[typ] {
				if err := target.CheckMySQLZeroLengthChar(ctx, tx, cfg.TargetDBType, typ); err != nil {
					return fmt.Errorf("表 %s 列 %s (%s): %w", table.Name, table.Columns[i], table.ColumnDefinitions[i], err)
				}
				probed[typ] = true
			}
		} else if checkGauss {
			if err := target.CheckGaussMySQLEmptyText(ctx, tx, table.Name, table.Columns[i]); err != nil {
				return err
			}
			checkGauss = false
		}
		checked[ref] = true
		return nil
	}
}

func (meta *targetSchemaMetadata) emptyTextTargetType(ctx context.Context, tx *sql.Tx, cfg Config, table *TableInfo, i int) (string, error) {
	name := targetTableName(cfg, table.Name)
	if meta.Tables[name] == nil && !cfg.ManagedCheckpoint && cfg.TargetDBType != "dameng" {
		// Direct PG appliers do not normally load locator metadata.
		loaded, err := loadScopedTargetMetadata(ctx, tx, cfg, []TableInfo{*table}, false)
		if err != nil {
			return "", err
		}
		if meta.Tables == nil {
			meta.Tables = make(map[string]*targetTableMetadata)
		}
		meta.Tables[name] = loaded.Tables[name]
	}
	if t := meta.Tables[name]; t != nil {
		mapped := targetObjectName(cfg, table.Columns[i])
		for _, c := range t.Columns {
			if c.Name == mapped {
				return c.DataType, nil
			}
		}
	}
	return "", fmt.Errorf("缺少目标列元数据")
}
