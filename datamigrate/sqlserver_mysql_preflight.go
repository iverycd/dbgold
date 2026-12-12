package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
)

type sqlServerMySQLScope interface {
	PrepareSQLServerMySQLScope(context.Context, []string) error
	RestrictSQLServerMySQLScope([]string)
}

// The counter can advance between the original run and a recovery preview.
// Its seed and increment are still part of the schema fingerprint.
func sqlServerMySQLIdentityShape(columns []source.ColumnInfo) []source.ColumnInfo {
	out := slices.Clone(columns)
	for i, c := range out {
		if c.IdentityInfo != nil {
			id := *c.IdentityInfo
			id.Last = nil
			out[i].IdentityInfo = &id
		}
	}
	return out
}

type sqlServerMySQLValueInspector interface {
	ValidateSQLServerMySQLValues(context.Context, string, map[string]int64) error
}

func (m *Migrator) readSQLServerMySQLProfile(ctx context.Context) error {
	m.sqlServerMySQLKeyLimit = 0
	w, ok := m.writer.(interface {
		SQLServerMySQLProfile(context.Context) (string, bool, bool, error)
	})
	if !ok {
		m.sqlServerMySQLVersion, m.sqlServerMySQLFold, m.sqlServerMySQLUnitAuto = "8.0", false, true
		return nil
	}
	var err error
	m.sqlServerMySQLVersion, m.sqlServerMySQLFold, m.sqlServerMySQLUnitAuto, err = w.SQLServerMySQLProfile(ctx)
	if err != nil {
		return fmt.Errorf("读取 MySQL 版本、名称规则及自增配置: %w", err)
	}
	return nil
}

func (m *Migrator) restrictSQLServerMySQLTables(p *PartitionPreflight) {
	if r, ok := m.reader.(sqlServerMySQLScope); ok {
		var names []string
		for _, t := range p.Tables {
			if t.Status != "blocked" {
				names = append(names, t.SourceTable)
			}
		}
		r.RestrictSQLServerMySQLScope(names)
	}
}

func (m *Migrator) preflightSQLServerMySQLTables(ctx context.Context, p *PartitionPreflight) error {
	if m.cfg.objectMode() {
		return nil
	}
	for _, t := range p.Tables {
		if err := ctx.Err(); err != nil {
			return err
		}
		if t.Status == "blocked" {
			continue
		}
		info, err := m.sourceTableDDLInfo(ctx, t.SourceTable)
		var plan *dialect.SQLServerMySQLTablePlan
		if err == nil && m.cfg.Content != "data_only" {
			plan, err = m.sqlServerMySQLTablePlan(info, dialect.TypeOpt{})
		}
		if err == nil && m.cfg.Content != "schema_only" {
			err = m.checkSQLServerMySQLData(ctx, t, info)
		}
		if err != nil {
			if m.stopMigrationTask(ctx, err) {
				return err
			}
			m.blockPartitionTable(t, err)
			continue
		}
		if plan == nil {
			continue
		}
		for _, warning := range plan.Warnings {
			p.Issues = append(p.Issues, CompatibilityIssue{
				Object: ObjectRef{Kind: "table", Name: t.SourceTable}, Column: warning.Column,
				Severity: "warning", Reason: warning.Reason, Definition: warning.SourceDDL,
			})
		}
	}
	return nil
}

func (m *Migrator) checkSQLServerMySQLData(ctx context.Context, t *PartitionTableResult, info *source.TableDDLInfo) error {
	if info == nil || len(info.Columns) == 0 {
		return fmt.Errorf("表 %s 缺少列元数据", t.SourceTable)
	}
	var targetColumns []source.ColumnInfo
	if m.cfg.Content == "data_only" {
		for _, c := range info.Columns {
			if _, err := typemap.SQLServerToMySQLChecked(c); err != nil {
				return err
			}
		}
		if w, ok := m.writer.(interface {
			SQLServerMySQLAppendColumns(context.Context, string) ([]source.ColumnInfo, error)
		}); ok {
			var err error
			targetColumns, err = w.SQLServerMySQLAppendColumns(ctx, t.TargetTable)
			if err != nil {
				return err
			}
		}
	}
	mapping := make(map[string]string, len(info.Columns))
	for _, c := range info.Columns {
		mapping[c.Name] = m.targetColumn(t.SourceTable, c.Name)
	}
	return validateSQLServerMySQLValues(ctx, m.reader, t.SourceTable, info.Columns, targetColumns, mapping)
}

// An existing target may have less time precision than the generated DDL.
// Validate against its actual column, without querying or comparing keys,
// nullability, or other target constraints.
func validateSQLServerMySQLValues(ctx context.Context, reader source.Reader, table string, columns, existing []source.ColumnInfo, mapping map[string]string) error {
	check, ok := reader.(sqlServerMySQLValueInspector)
	if !ok {
		return nil
	}
	precision := make(map[string]int64)
	if existing != nil {
		targets := make(map[string]source.ColumnInfo, len(existing))
		for _, c := range existing {
			targets[strings.ToLower(c.Name)] = c
		}
		for _, c := range columns {
			target, found := targets[strings.ToLower(mapping[c.Name])]
			if !found {
				return fmt.Errorf("目标缺少列 %s", mapping[c.Name])
			}
			base, _, _ := strings.Cut(strings.ToLower(target.DataType), "(")
			switch strings.ToLower(c.DataType) {
			case "date", "datetime", "smalldatetime", "datetime2", "datetimeoffset", "time":
				want := "datetime"
				if strings.EqualFold(c.DataType, "time") {
					want = "time"
				}
				if base != want && !(strings.EqualFold(c.DataType, "date") && base == "date") {
					return fmt.Errorf("列 %s 的 %s 无法安全写入目标 %s", c.Name, c.DataType, target.DataType)
				}
				precision[c.Name] = target.DateTimePrecision
			case "decimal", "numeric", "money", "smallmoney":
				scale := c.Scale
				if strings.Contains(strings.ToLower(c.DataType), "money") {
					scale = 4
				}
				switch base {
				case "decimal", "numeric", "tinyint", "smallint", "mediumint", "int", "bigint":
					if target.Scale < scale {
						precision[c.Name] = target.Scale
					}
				case "double", "float", "real":
					return fmt.Errorf("列 %s 的精确数值无法保证无损写入目标 %s", c.Name, target.DataType)
				}
			}
		}
	}
	return check.ValidateSQLServerMySQLValues(ctx, table, precision)
}

func (m *Migrator) sqlServerMySQLPartitionIndex(idx source.IndexInfo) source.IndexInfo {
	if m.partitionState == nil || idx.Unsupported != "" || !(idx.IsPrimary || idx.IsUnique) {
		return idx
	}
	if t := m.partitionState.tables[idx.TableName]; t != nil && t.Source != nil {
		for _, key := range t.Source.Keys {
			if key.Column == "" || !slices.Contains(idx.Columns, key.Column) {
				idx.Unsupported = fmt.Sprintf("MySQL 分区表唯一键必须包含分区列 %s，已跳过以免改变唯一性", key.Column)
				break
			}
		}
	}
	return idx
}

func (m *Migrator) sqlServerMySQLPartitionFK(fk source.FKInfo) source.FKInfo {
	if m.partitionState == nil || fk.Unsupported != "" {
		return fk
	}
	for _, name := range []string{fk.TableName, fk.RefTable} {
		if t := m.partitionState.tables[name]; t != nil && t.Source != nil {
			fk.Unsupported = fmt.Sprintf("MySQL InnoDB 分区表 %s 无法保留外键", name)
			break
		}
	}
	return fk
}
