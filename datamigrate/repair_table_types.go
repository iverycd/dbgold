package datamigrate

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/typemap"
)

// PreviewRepairTableTypes reads source metadata and constructs a target-only
// CREATE plan. Without edits it returns the column inventory without requiring
// a successful original CREATE or a buildable automatic plan.
func PreviewRepairTableTypes(ctx context.Context, r source.Reader, w target.Writer, cfg Config, obj repair.Object, mapping, types map[string]string) (repair.Object, []repair.TableTypeColumn, error) {
	if obj.Kind != "table" && obj.Kind != "tables" {
		return obj, nil, fmt.Errorf("列类型修复仅适用于表")
	}
	if obj.Schema == "" || obj.TargetName == "" || cfg.TargetSchema != "" && cfg.TargetSchema != obj.Schema {
		return obj, nil, fmt.Errorf("修复表缺少原目标 Schema 或表名")
	}
	sourceName := obj.SourceTable
	if sourceName == "" {
		sourceName = obj.SourceName
	}
	if sourceName == "" {
		return obj, nil, fmt.Errorf("修复表缺少原源表名")
	}
	cfg.TargetDBType, cfg.TargetSchema = w.DBType(), obj.Schema
	m := NewMigrator(r, w, &Job{}, cfg)
	m.cfg.TargetSchema = obj.Schema
	m.mysqlPGSpatial.readOnly = true
	if m.isDamengNative() {
		return previewNativeRepairTableTypes(ctx, m, obj, sourceName, mapping, types)
	}
	if scoped, ok := m.reader.(sqlServerMySQLScope); m.isSQLServerMySQL() && ok {
		if err := scoped.PrepareSQLServerMySQLScope(ctx, []string{sourceName}); err != nil {
			return obj, nil, err
		}
	} else if m.reader.DBType() == "sqlserver" {
		tables, err := m.reader.ListTables(ctx)
		if err != nil {
			return obj, nil, fmt.Errorf("核验源表身份: %w", err)
		}
		matches := 0
		for _, table := range tables {
			if table == sourceName {
				matches++
			}
		}
		if matches != 1 {
			return obj, nil, fmt.Errorf("源表 %s 的身份不唯一或已不存在", sourceName)
		}
	}
	raw, err := m.sourceTableDDLInfo(ctx, sourceName)
	if err != nil {
		return obj, nil, fmt.Errorf("读取源表 %s 的列定义: %w", sourceName, err)
	}
	if raw == nil || raw.TableName != sourceName || len(raw.Columns) == 0 {
		return obj, nil, fmt.Errorf("源表 %s 缺少可用列定义", sourceName)
	}
	if reader, ok := partitionSourceReader(m.reader).(source.PartitionReader); ok {
		raw.Partition, err = reader.PartitionMetadata(ctx, sourceName)
		if err != nil {
			return obj, nil, fmt.Errorf("读取源表分区: %w", err)
		}
	}
	if obj.TableTypePlan != nil && obj.TableTypePlan.SourceFingerprint != repairTableSourceFingerprint(raw) {
		return obj, nil, fmt.Errorf("源表列或分区定义与已保存的修复计划不同")
	}
	if obj.TableTypePlan == nil && len(obj.SourceColumns) > 0 {
		saved, current := obj.SourceColumns, raw.Columns
		if w.DBType() == "sqlserver" && m.isOraclePGSQLServer() {
			saved, current = sqlServerRawRecoveryColumns(saved), sqlServerRawRecoveryColumns(current)
		}
		if m.isOscarDameng() {
			saved, current = oscarDamengIdentityShape(saved), oscarDamengIdentityShape(current)
		}
		if m.isSQLServerMySQL() {
			saved, current = sqlServerMySQLIdentityShape(saved), sqlServerMySQLIdentityShape(current)
		}
		if w.DBType() != "xugu" && !recoverySourceColumnsMatch(m.reader.DBType(), saved, current) {
			return obj, nil, fmt.Errorf("源表列定义已偏离原迁移快照")
		}
	}
	if obj.PartitionPlan != nil {
		if err := partition.Equivalent(obj.PartitionPlan.Source, raw.Partition); err != nil {
			return obj, nil, fmt.Errorf("源分区定义与原任务不同: %w", err)
		}
	}
	opt := dialect.TypeOpt{CharInLength: m.cfg.CharInLength, UseNvarchar2: m.cfg.UseNvarchar2}
	if m.isSQLServerMySQL() {
		if err = m.readSQLServerMySQLProfile(ctx); err != nil {
			return obj, nil, err
		}
		opt.SQLServerMySQLNonUnitAuto = !m.sqlServerMySQLUnitAuto
	}
	if w.DBType() == "dameng" {
		if _, err = m.planDamengTable(ctx, sourceName); err != nil {
			return obj, nil, err
		}
	}
	baseline := maps.Clone(obj.ColumnMapping)
	if baseline == nil {
		baseline = map[string]string{}
	}
	original := make(map[string]source.ColumnInfo, len(raw.Columns))
	for _, col := range raw.Columns {
		original[col.Name] = col
		if baseline[col.Name] == "" {
			baseline[col.Name] = m.targetColumn(sourceName, col.Name)
		}
	}
	targetNames := maps.Clone(baseline)
	for name, targetName := range mapping {
		if _, ok := original[name]; !ok {
			return obj, nil, fmt.Errorf("源表不存在列 %s", name)
		}
		if targetName != baseline[name] && (raw.Partition != nil || w.DBType() == "xugu") {
			return obj, nil, fmt.Errorf("此表的修复须沿用原列名映射")
		}
		targetNames[name] = targetName
	}
	targetNames, err = repairTableTargetNames(raw.Columns, targetNames, w.DBType())
	if err != nil {
		return obj, nil, err
	}
	overrides, err := repairTableColumnTypes(original, types)
	if err != nil {
		return obj, nil, err
	}
	columns := make([]repair.TableTypeColumn, 0, len(raw.Columns))
	baseTypes := make(map[string]string, len(raw.Columns))
	for _, c := range obj.Columns {
		baseTypes[c.Name] = c.DataType
	}
	for _, col := range raw.Columns {
		typ := baseTypes[baseline[col.Name]]
		if typ == "" {
			typ = w.Dialect().MapType(col, m.reader.DBType(), opt)
		}
		for _, numeric := range cfg.PGMySQLNumericOverrides {
			if m.isPGMySQL() && numeric.Table == sourceName && numeric.Column == col.Name {
				typ = canonicalPGMySQLNumericOverride(numeric)
				break
			}
		}
		if override := overrides[col.Name]; override != "" {
			typ = override
		}
		columns = append(columns, repair.TableTypeColumn{
			SourceName: col.Name, SourceType: repairTableSourceType(col), TargetName: targetNames[col.Name], TargetType: typ,
		})
	}
	if len(overrides) == 0 {
		return obj, columns, nil
	}
	if !m.isPGMySQL() && cfg.Content != "schema_only" {
		if err = validateRepairTypeValues(ctx, m.reader, sourceName, raw.Columns, overrides, cfg.PageSize, w.DBType()); err != nil {
			return obj, nil, err
		}
	}
	info := cloneSourceTableDDLInfo(raw)
	var pgTable *source.PGTable
	var pgSnapshot *source.PGSnapshot
	if m.isPGMySQL() {
		pgTable, pgSnapshot, err = repairPGMySQLTable(ctx, m, sourceName, overrides)
		if err != nil {
			return obj, nil, err
		}
		info.Columns = slices.Clone(pgTable.Info.Columns)
		info.Comment = pgTable.Info.Comment
	} else {
		if w.DBType() == "sqlserver" {
			for i := range info.Columns {
				info.Columns[i].RepairTargetType = overrides[info.Columns[i].Name]
			}
		}
		info, err = m.sqlServerTable(ctx, info)
		if err != nil {
			return obj, nil, err
		}
	}
	if m.isMySQLPGSpatial() {
		opt, err = m.mysqlPGSpatialTypeOptions(ctx, info, opt)
		if err != nil {
			return obj, nil, err
		}
	}
	if cfg.Distributed {
		opt, err = m.gaussDBTableOptions(ctx, info, opt)
		if err != nil {
			return obj, nil, err
		}
		for i, key := range opt.GaussDBDistribution {
			for col, oldName := range baseline {
				if key == oldName {
					opt.GaussDBDistribution[i] = targetNames[col]
					if typ := overrides[col]; typ != "" && !target.GaussDBHashType(typ) {
						return obj, nil, fmt.Errorf("目标类型 %s 不能用于分布键 %s", typ, col)
					}
					break
				}
			}
		}
	}
	if raw.Partition != nil {
		if err := validateRepairPartitionTypes(raw.Partition, overrides); err != nil {
			return obj, nil, err
		}
	}
	nameTable := func(name string) string {
		if name == raw.TableName {
			return obj.TargetName
		}
		return m.objName(name)
	}
	var statements []dialect.Statement
	switch {
	case pgTable != nil:
		profile, e := w.(mysqlInspector).InspectMySQL(ctx)
		if e != nil {
			return obj, nil, e
		}
		if profile.Database != obj.Schema {
			return obj, nil, fmt.Errorf("目标 MySQL 数据库与修复表 Schema 不一致")
		}
		plan := &PGMySQLPreflight{Target: profile, Source: pgSnapshot.Profile, snapshot: pgSnapshot, blocked: map[ObjectRef]error{}}
		m.fitPGMySQLRow(plan, pgTable)
		if e = plan.blocked[tableRef(sourceName)]; e != nil {
			return obj, nil, e
		}
		pgTypes := map[string]string{}
		for _, col := range pgTable.Info.Columns {
			if override := overrides[col.Name]; override != "" {
				pgTypes[col.Name] = override
			} else {
				typ, typeErr := typemap.PGToMySQLChecked(col)
				if typeErr != nil {
					return obj, nil, fmt.Errorf("列 %s: %w", col.Name, typeErr)
				}
				pgTypes[col.Name] = typ
			}
		}
		for i := range columns {
			columns[i].TargetType = pgTypes[columns[i].SourceName]
		}
		opt.TargetColumnTypes = remapRepairTableTypes(overrides, targetNames)
		pgTable.Info = *mapRepairTableInfo(&pgTable.Info, obj.TargetName, targetNames)
		for i := range pgTable.Indexes {
			index := &pgTable.Indexes[i]
			index.IndexName = m.objName(index.IndexName)
			index.Columns = slices.Clone(index.Columns)
			for j, col := range index.Columns {
				index.Columns[j] = targetNames[col]
			}
		}
		statements, _, err = dialect.NewMySQL().PGTableStatementsWithTypes(obj.Schema, *pgTable, profile.Parsed, preserveRepairName, opt)
	case m.oracleMySQLSchemaMode():
		plan, e := m.planOracleMySQLTableWithTypes(ctx, sourceName, info, overrides, targetNames, nameTable)
		if e != nil {
			return obj, nil, e
		}
		statements = plan.Statements
		for i, col := range plan.Columns {
			columns[i].TargetType = col.DataType
		}
	default:
		if m.isMySQLXugu() {
			info = withMySQLXuguPlainColumns(info, savedMySQLXuguPlainColumns(obj, baseline))
			info, err = m.mySQLXuguTargetTable(ctx, info)
			if err != nil {
				return obj, nil, err
			}
		}
		opt.TargetColumnTypes = remapRepairTableTypes(overrides, targetNames)
		statements, err = w.Dialect().CreateTableStatements(obj.Schema, mapRepairTableInfo(info, obj.TargetName, targetNames), m.reader.DBType(), opt, preserveRepairName)
	}
	if err != nil {
		return obj, nil, err
	}
	plan := &repair.TableTypePlan{ColumnTypes: overrides, TargetTypes: map[string]string{}, SourceFingerprint: repairTableSourceFingerprint(raw)}
	if obj.TableTypePlan != nil {
		plan.OriginalPartition = obj.TableTypePlan.OriginalPartition
	} else {
		plan.OriginalPartition = obj.PartitionPlan
	}
	if raw.Partition != nil {
		inspector, ok := w.(target.PartitionInspector)
		if !ok {
			return obj, nil, fmt.Errorf("目标不支持读取分区建表能力")
		}
		profile, e := inspector.InspectPartitionProfile(ctx)
		if e != nil {
			return obj, nil, e
		}
		partitionOptions := partition.Options{SourceType: partitionSourceProduct(m.reader), TargetType: w.DBType(), TargetSchema: obj.Schema, Name: nameTable, ColumnName: func(col string) string { return targetNames[col] }}
		if reader, ok := m.reader.(interface {
			OscarPartitionTemporalDomains(context.Context, string) (map[string]string, error)
		}); m.isOscarMySQL() && ok {
			partitionOptions.OscarTemporalDomains, e = reader.OscarPartitionTemporalDomains(ctx, sourceName)
			if e != nil {
				return obj, nil, e
			}
		}
		candidate, e := partition.Compile(raw, statements, profile, partitionOptions)
		if e != nil {
			return obj, nil, e
		}
		candidate.Statements = repairCreateStatements(candidate.Statements)
		obj.PartitionPlan = candidate
		statements = candidate.Statements
	} else {
		statements = repairCreateStatements(statements)
	}
	if len(statements) == 0 {
		return obj, nil, fmt.Errorf("未生成目标表创建语句")
	}
	for sourceCol, typ := range overrides {
		plan.TargetTypes[targetNames[sourceCol]] = typ
	}
	obj.TableTypePlan = plan
	obj.ColumnMapping = targetNames
	if len(obj.SourceColumns) == 0 {
		obj.SourceColumns = slices.Clone(raw.Columns)
	}
	obj.Units = unitsFor(statements)
	return obj, columns, nil
}

func preserveRepairName(s string) string { return s }

// Retain the original target's plain column even if the source duplicates have
// since been removed. Older records without a target mapping use a fresh probe.
func savedMySQLXuguPlainColumns(obj repair.Object, mapping map[string]string) []string {
	var plain []string
	for _, c := range obj.SourceColumns {
		if c.XuguIdentityNext != "" && slices.ContainsFunc(obj.Columns, func(target source.ColumnInfo) bool {
			return target.Name == mapping[c.Name] && target.XuguIdentityNext == "" && !strings.Contains(strings.ToLower(target.Extra), "auto_increment")
		}) {
			plain = append(plain, c.Name)
		}
	}
	return plain
}

func repairTableColumnTypes(columns map[string]source.ColumnInfo, types map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(types))
	for name, input := range types {
		column, ok := columns[name]
		if !ok {
			return nil, fmt.Errorf("源表不存在列 %s", name)
		}
		if strings.TrimSpace(input) == "" {
			continue
		}
		if column.Generated != "" {
			return nil, fmt.Errorf("生成列 %s 沿用原定义", name)
		}
		typ, err := dialect.NormalizeRepairColumnType(input)
		if err != nil {
			return nil, fmt.Errorf("列 %s: %w", name, err)
		}
		out[name] = typ
	}
	return out, nil
}

func repairTableTargetNames(columns []source.ColumnInfo, mapping map[string]string, dst string) (map[string]string, error) {
	out := make(map[string]string, len(columns))
	used := make(map[string]bool, len(columns))
	for _, col := range columns {
		name := mapping[col.Name]
		if name == "" || strings.TrimSpace(name) != name || !utf8.ValidString(name) || strings.ContainsAny(name, "\x00\r\n") {
			return nil, fmt.Errorf("源列 %s 的目标列名无效", col.Name)
		}
		if dst == "dameng" || dst == "oscar" || dst == "oracle" {
			name = strings.ToUpper(name)
		}
		if (source.IsPGFamily(dst) && len(name) > 63) || (dst == "mysql" && utf8.RuneCountInString(name) > 64) ||
			(dst == "xugu" && len(name) > 127) || (dst == "sqlserver" && dialect.ValidateSQLServerName(name) != nil) {
			return nil, fmt.Errorf("目标列名 %s 超出目标库标识符限制", name)
		}
		key := name
		if dst == "mysql" || dst == "xugu" || dst == "sqlserver" {
			key = strings.ToLower(key)
		}
		if used[key] {
			return nil, fmt.Errorf("目标列名 %s 重复", name)
		}
		used[key], out[col.Name] = true, name
	}
	return out, nil
}

func repairTableSourceType(col source.ColumnInfo) string {
	if col.FormattedType != "" {
		return col.FormattedType
	}
	return col.DataType
}

func repairTableSourceFingerprint(info *source.TableDDLInfo) string {
	stable := cloneSourceTableDDLInfo(info)
	for i := range stable.Columns {
		if identity := stable.Columns[i].IdentityInfo; identity != nil {
			identity.Last = nil
		}
	}
	return repair.Hash(stable)
}

func mapRepairTableInfo(info *source.TableDDLInfo, table string, mapping map[string]string) *source.TableDDLInfo {
	out := cloneSourceTableDDLInfo(info)
	out.TableName = table
	for i := range out.Columns {
		out.Columns[i].Name = mapping[out.Columns[i].Name]
	}
	return out
}

func remapRepairTableTypes(types, names map[string]string) map[string]string {
	out := make(map[string]string, len(types))
	for col, typ := range types {
		out[names[col]] = typ
	}
	return out
}

func repairCreateStatements(in []dialect.Statement) []dialect.Statement {
	out := make([]dialect.Statement, 0, len(in))
	for _, s := range in {
		upper := strings.ToUpper(strings.TrimSpace(s.SQL))
		if strings.HasPrefix(upper, "DROP ") || strings.HasPrefix(upper, "IF OBJECT_ID(") && strings.Contains(upper, " DROP TABLE ") {
			continue
		}
		trimmed := strings.TrimSpace(s.SQL)
		const ifMissing = "CREATE TABLE IF NOT EXISTS "
		if strings.HasPrefix(strings.ToUpper(trimmed), ifMissing) {
			s.SQL = "CREATE TABLE " + trimmed[len(ifMissing):]
		}
		out = append(out, s)
	}
	return out
}

func validateRepairPartitionTypes(spec *source.PartitionSpec, overrides map[string]string) error {
	for _, key := range spec.Keys {
		if key.Column == "" && len(overrides) > 0 {
			return fmt.Errorf("表达式分区表需先确认列类型对分区路由的影响")
		}
		if overrides[key.Column] != "" {
			return fmt.Errorf("分区键 %s 沿用原列类型以保留分区边界", key.Column)
		}
	}
	for _, child := range spec.Partitions {
		if child.Subpartition != nil {
			if err := validateRepairPartitionTypes(child.Subpartition, overrides); err != nil {
				return err
			}
		}
	}
	return nil
}

func repairPGMySQLTable(ctx context.Context, m *Migrator, table string, types map[string]string) (*source.PGTable, *source.PGSnapshot, error) {
	reader, ok := m.reader.(pgMySQLSnapshotReader)
	if !ok {
		return nil, nil, fmt.Errorf("源库不支持读取 PG → MySQL 建表元数据")
	}
	if _, ok := m.writer.(mysqlInspector); !ok {
		return nil, nil, fmt.Errorf("目标不支持读取 MySQL 版本")
	}
	snap, err := reader.ReadPGMySQLSnapshot(ctx, source.PGMySQLSnapshotOptions{Tables: []string{table}, ViewDefinitions: []string{}, Strict: true})
	if err != nil {
		return nil, nil, err
	}
	if snap == nil {
		return nil, nil, fmt.Errorf("源库没有返回 PG 建表元数据")
	}
	for _, t := range snap.Tables {
		if t.Info.TableName != table {
			continue
		}
		t.Info.Columns, t.Indexes = slices.Clone(t.Info.Columns), slices.Clone(t.Indexes)
		configured := map[string]PGMySQLNumericOverride{}
		for _, item := range m.cfg.PGMySQLNumericOverrides {
			if item.Table == table {
				configured[item.Column] = item
			}
		}
		for i, c := range t.Info.Columns {
			override := configured[c.Name]
			if edited := types[c.Name]; edited != "" && pgMySQLNumericColumn(c) {
				if pgMySQLExactNumericType(edited) {
					override, err = parsePGMySQLNumericType(table, c.Name, edited)
					if err != nil {
						return nil, nil, err
					}
					types[c.Name] = canonicalPGMySQLNumericOverride(override)
				} else {
					// Structure can be repaired to another target type. The data
					// recovery path requires a supported exact numeric codec.
					c.PGMySQLNumericType, c.Precision, c.Scale = "DECIMAL", 65, 30
					t.Info.Columns[i] = c
					continue
				}
			}
			if override.Type != "" && pgMySQLNumericColumn(c) {
				c.PGMySQLNumericType = strings.ToUpper(strings.TrimSpace(override.Type))
				if c.PGMySQLNumericType == "DECIMAL" {
					c.Precision, c.Scale = override.Precision, override.Scale
				}
			} else {
				p := &PGMySQLPreflight{}
				c = planPGMySQLNumericColumn(p, tableRef(table), c, override)
			}
			t.Info.Columns[i] = c
		}
		if m.cfg.Content != "schema_only" {
			candidate := pgMySQLNumericValidationColumns(t.Info.Columns)
			candidate = slices.DeleteFunc(candidate, func(c source.ColumnInfo) bool {
				return types[c.Name] != "" && !pgMySQLExactNumericType(types[c.Name])
			})
			if len(candidate) > 0 {
				page := min(max(m.cfg.PageSize, 1), 20000)
				if m.cfg.PageSize <= 0 {
					page = 2000
				}
				if _, err = checkPGMySQLNumericTable(ctx, m.reader, table, pgPrimary(t), candidate, page, nil); err != nil {
					return nil, nil, err
				}
			}
		}
		return &t, snap, nil
	}
	return nil, nil, fmt.Errorf("源表 %s 不在 PG 元数据范围", table)
}
