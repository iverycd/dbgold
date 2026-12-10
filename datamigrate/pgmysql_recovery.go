package datamigrate

import (
	"context"
	"fmt"
	"slices"

	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

func planPGMySQLRecoveryColumns(ctx context.Context, r source.Reader, cfg Config, p repair.RecoveryPreview) ([]source.ColumnInfo, error) {
	columns := slices.Clone(p.SourceColumns)
	if normalizer, ok := r.(interface {
		PGMySQLRecoveryColumns(context.Context, []source.ColumnInfo) ([]source.ColumnInfo, error)
	}); ok {
		var err error
		columns, err = normalizer.PGMySQLRecoveryColumns(ctx, p.SourceColumns)
		if err != nil {
			return nil, err
		}
	}
	var overrides []PGMySQLNumericOverride
	for _, override := range cfg.PGMySQLNumericOverrides {
		if override.Table == p.SourceTable && (p.TableTypePlan == nil || p.TableTypePlan.ColumnTypes[override.Column] == "") {
			overrides = append(overrides, override)
		}
	}
	if p.TableTypePlan != nil {
		for _, column := range columns {
			if typ := p.TableTypePlan.ColumnTypes[column.Name]; typ != "" && pgMySQLNumericColumn(column) {
				override, err := parsePGMySQLNumericType(p.SourceTable, column.Name, typ)
				if err != nil {
					return nil, err
				}
				overrides = append(overrides, override)
			}
		}
	}
	if err := ValidatePGMySQLNumericOverrides(overrides); err != nil {
		return nil, err
	}
	tables := map[string]source.PGTable{p.SourceTable: {Info: source.TableDDLInfo{Columns: columns}}}
	byColumn, err := pgMySQLNumericOverridesForTables(overrides, tables, map[string]bool{p.SourceTable: true})
	if err != nil {
		return nil, err
	}
	actual := make(map[string]source.ColumnInfo, len(p.TargetColumns))
	for _, c := range p.TargetColumns {
		actual[c.Name] = c
	}
	for i, c := range columns {
		override := byColumn[[2]string{p.SourceTable, c.Name}]
		if override.Type == "" && typemap.PGMySQLNumericInteger(c) == "" && c.PGMySQLDomainCast == "" {
			continue
		}
		dst := actual[p.ColumnMapping[c.Name]]
		if override.Type == "" && pgMySQLUnboundedNumeric(c) {
			if bound, ok := pgMySQLExistingNumericColumn(p.SourceTable, c, dst.DataType); ok {
				c = bound
			}
		}
		if legacy, compatible := pgMySQLLegacyDecimal(c, mysqlColumn{typ: dst.DataType}); compatible && override.Type == "" {
			columns[i] = legacy
			continue
		}
		if override.Type != "" {
			c = override.apply(c)
		}
		typ, err := typemap.PGToMySQLChecked(c)
		if err != nil {
			return nil, fmt.Errorf("补迁源列 %s.%s: %w", p.SourceTable, c.Name, err)
		}
		if normalizedMySQLType(typ) != normalizedMySQLType(dst.DataType) {
			return nil, fmt.Errorf("补迁列 %s.%s 的目标类型为 %s，应为 %s", p.TargetTable, dst.Name, dst.DataType, typ)
		}
		columns[i] = c
	}
	return columns, nil
}

func validatePGMySQLRecoveryNumbers(ctx context.Context, r source.Reader, p repair.RecoveryPreview, pageSize int) error {
	selected := pgMySQLNumericValidationColumns(p.SourceColumns)
	if len(selected) == 0 {
		return nil
	}
	if pageSize <= 0 || pageSize > 20000 {
		pageSize = 2000
	}
	var keys []string
	if _, streaming := r.(pgMySQLNumericStreamReader); !streaming {
		var err error
		keys, err = r.GetPrimaryKey(ctx, p.SourceTable)
		if err != nil {
			return err
		}
	}
	checked, err := checkPGMySQLNumericTable(ctx, r, p.SourceTable, keys, selected, pageSize, nil)
	if err != nil {
		return fmt.Errorf("补迁前数值校验 %s: %w", p.SourceTable, err)
	}
	if checked != p.SourceRows {
		return fmt.Errorf("补迁前数值校验行数变化，表 %s 预览 %d 行，实际 %d 行", p.SourceTable, p.SourceRows, checked)
	}
	return nil
}
