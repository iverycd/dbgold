package datamigrate

import (
	"context"
	"fmt"
	"slices"

	"dbgold/datamigrate/damengnative"
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
)

func previewNativeRepairTableTypes(ctx context.Context, m *Migrator, obj repair.Object, sourceName string, mapping, types map[string]string) (repair.Object, []repair.TableTypeColumn, error) {
	reader, ok := m.reader.(damengnative.Reader)
	if !ok {
		return obj, nil, fmt.Errorf("源库不支持读取达梦原生表定义")
	}
	snapshot, err := reader.SnapshotDamengNative(ctx)
	if err != nil {
		return obj, nil, err
	}
	var table *damengnative.Table
	for _, t := range snapshot.Tables {
		if !t.Shadow && nativeSourceTable(t) == sourceName && (obj.NativeTable == nil || t.ObjectID == obj.NativeTable.ObjectID) {
			t := t
			table = &t
			break
		}
	}
	if table == nil {
		return obj, nil, fmt.Errorf("无法确认源表 %s 的原生对象身份", sourceName)
	}
	names := map[string]string{}
	rawTypes := make(map[string]string, len(table.Columns))
	sourceColumns := make(map[string]source.ColumnInfo, len(table.Columns))
	for _, col := range table.Columns {
		names[col.Name] = col.Name
		rawTypes[col.Name], _, err = damengnative.RewriteSchema(col.SQLType, table.Schema, obj.Schema)
		if err != nil {
			return obj, nil, err
		}
		sourceColumns[col.Name] = source.ColumnInfo{Name: col.Name, DataType: col.DataType, FormattedType: col.SQLType}
	}
	for col, name := range mapping {
		if names[col] != name {
			return obj, nil, fmt.Errorf("达梦原生表列名必须沿用原列名")
		}
	}
	overrides, err := repairTableColumnTypes(sourceColumns, types)
	if err != nil {
		return obj, nil, err
	}
	columns := make([]repair.TableTypeColumn, 0, len(table.Columns))
	for _, col := range table.Columns {
		targetType := rawTypes[col.Name]
		if typ := overrides[col.Name]; typ != "" {
			if col.Identity || !col.Writable || col.TypeSchema != "" {
				return obj, nil, fmt.Errorf("达梦原生列 %s 的生成属性或对象类型要求沿用原定义", col.Name)
			}
			targetType = typ
		}
		columns = append(columns, repair.TableTypeColumn{SourceName: col.Name, SourceType: col.SQLType, TargetName: col.Name, TargetType: targetType})
	}
	if len(overrides) == 0 {
		return obj, columns, nil
	}
	if reader, ok := m.reader.(source.PartitionReader); ok {
		spec, e := reader.PartitionMetadata(ctx, sourceName)
		if e != nil {
			return obj, nil, e
		}
		if spec != nil {
			if e = validateRepairPartitionTypes(spec, overrides); e != nil {
				return obj, nil, e
			}
		}
	}
	var sourceObject *damengnative.Object
	for _, o := range snapshot.Objects {
		if o.ID == table.ObjectID && o.Kind == "table" && !o.Managed {
			o := o
			sourceObject = &o
			break
		}
	}
	if sourceObject == nil {
		return obj, nil, fmt.Errorf("源表 %s 尚无可用原生 CREATE 定义", sourceName)
	}
	frozen := obj.Native
	if obj.TableTypePlan != nil && obj.TableTypePlan.OriginalNative != nil {
		frozen = obj.TableTypePlan.OriginalNative
	}
	plan := repair.TableTypePlan{
		ColumnTypes: overrides, TargetTypes: overrides,
		SourceFingerprint: repair.Hash([]any{table.ObjectID, table.Columns, sourceObject.Units}),
		OriginalNative:    frozen,
	}
	if obj.TableTypePlan != nil && plan.SourceFingerprint != obj.TableTypePlan.SourceFingerprint {
		return obj, nil, fmt.Errorf("源表原生定义与已保存的修复计划不同")
	}
	if frozen == nil {
		sourcePlan := *sourceObject
		if obj.TargetName != sourcePlan.Name {
			return obj, nil, fmt.Errorf("达梦原生表名必须与源表一致")
		}
		sourcePlan.Schema = obj.Schema
		sourcePlan.Units = nil
		for _, u := range sourceObject.Units {
			u.SQL, _, err = damengnative.RewriteSchema(u.SQL, table.Schema, obj.Schema)
			if err != nil {
				return obj, nil, err
			}
			sourcePlan.Units = append(sourcePlan.Units, u)
		}
		frozen = &sourcePlan
		plan.OriginalNative = frozen
	}
	revised := *frozen
	revised.Units = nil
	var units []repair.Unit
	found := false
	for i, u := range frozen.Units {
		if destructiveRepairUnit(u.SQL) {
			continue
		}
		sql, at, e := damengnative.ReplaceTableColumnTypes(u.SQL, rawTypes, overrides)
		if e != nil {
			return obj, nil, e
		}
		if at && found {
			return obj, nil, fmt.Errorf("原生修复对象包含多条 CREATE TABLE")
		}
		if at {
			rewritten := repairCreateStatements([]dialect.Statement{{SQL: sql}})
			sql = rewritten[0].SQL
		}
		found = found || at
		u.SQL = sql
		revised.Units = append(revised.Units, u)
		unit := repair.Unit{ID: fmt.Sprintf("native-%d", i+1), SQL: sql, OriginalSQL: sql, Status: "pending", Selected: true}
		if !at {
			for _, prior := range obj.Units {
				if prior.SQL == sql && prior.Status == "succeeded" {
					unit.Status, unit.Selected = "succeeded", false
					break
				}
			}
		}
		units = append(units, unit)
	}
	if !found {
		return obj, nil, fmt.Errorf("未找到原生目标建表语句")
	}
	obj.Native, obj.NativeFingerprint, obj.NativeTable = &revised, damengnative.Fingerprint(&revised), table
	obj.TableTypePlan, obj.Units, obj.ColumnMapping = &plan, slices.Clone(units), names
	return obj, columns, nil
}
