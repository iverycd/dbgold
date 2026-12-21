package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

func (m *Migrator) assessOrdinaryTables(ctx context.Context, b *assessmentBuilder, p *PartitionPreflight, progress func(string, int, int)) {
	// This must remain true through DDL generation, including ordinary tables:
	// the execution-only path may install PostGIS on an eligible destination.
	m.mysqlPGSpatial = mysqlPGSpatialState{readOnly: true}
	var names []string
	for _, entry := range p.Tables {
		if !b.blocked(entry.SourceTable) {
			names = append(names, entry.SourceTable)
		}
	}
	if _, partitioned := partitionSourceReader(m.reader).(source.PartitionReader); !partitioned && len(p.Tables) == 0 {
		all, err := m.reader.ListTables(ctx)
		if err != nil {
			b.add("metadata", "源表清单", "blocked", err.Error(), "检查源 Schema 及目录权限")
			return
		}
		names = slices.Clone(FilterTables(all, m.cfg.Mode, m.cfg.Filter))
	}
	m.preflightTableNames(names, m.assessmentTableName)
	wholeScope := m.cfg.Mode == "all" && (len(p.Tables) == 0 || len(names) == len(p.Tables))
	names = slices.DeleteFunc(names, func(name string) bool {
		if err := m.migrationTableError(name); err != nil {
			b.add("table", name, "blocked", err.Error(), "请核对名称转换后是否重名")
			wholeScope = false
			return true
		}
		return false
	})
	eligible := map[string]bool{}
	checked := 0
	batchSize := 1
	if m.isMySQLDameng() {
		batchSize = partitionBatchSize
	}
	progress("核对表结构与目标状态", 0, len(names))
	for batch := range slices.Chunk(names, batchSize) {
		if ctx.Err() != nil {
			return
		}
		m.loadAssessmentColumns(ctx, batch)
		var ready []string
		infos := make(map[string]*source.TableDDLInfo, len(batch))
		for _, name := range batch {
			if ctx.Err() != nil {
				return
			}
			info, err := m.assessTable(ctx, b, name)
			if err != nil {
				b.put(AssessmentFinding{Kind: "table", Name: name, Target: m.assessmentTableName(name), Status: "blocked", Reason: err.Error(), Suggestion: "核对源列类型、默认值及目标数据库能力"})
				continue
			}
			ready = append(ready, name)
			infos[name] = info
		}
		m.loadAssessmentTargets(ctx, b, ready)
		for _, name := range batch {
			if ctx.Err() != nil {
				return
			}
			if info, ok := infos[name]; ok {
				m.assessExisting(ctx, b, name, info)
				if !b.blocked(name) {
					eligible[name] = true
					if info != nil {
						m.assessValues(ctx, b, info)
					}
				}
			}
			checked++
			progress("核对表结构与目标状态", checked, len(names))
		}
	}
	if ctx.Err() != nil || len(eligible) == 0 || b.appendOnly || m.isNativeMySQL() {
		return
	}
	progress("评估关联对象", len(names), len(names))
	m.assessRelated(ctx, b, eligible, wholeScope && len(eligible) == len(names))
}

func (m *Migrator) assessTable(ctx context.Context, b *assessmentBuilder, name string) (*source.TableDDLInfo, error) {
	to := m.assessmentTableName(name)
	if n := m.mysqlNative; n != nil {
		t := n.tables[name]
		if t == nil {
			return nil, fmt.Errorf("MySQL 原生计划未返回表定义")
		}
		b.put(AssessmentFinding{Kind: "table", Name: name, Target: t.Target, Status: "passed", Reason: "已核对原生表结构与目标环境"})
		if !b.appendOnly {
			b.targets[name] = assessmentTarget{exists: t.oldDDL != ""}
		} else if t.Source == nil {
			b.targets[name] = assessmentTarget{exists: true, rows: &t.AppendBaseline}
		}
		return nil, nil
	}
	opt := m.cfg.columnTypeOptions()
	var info *source.TableDDLInfo
	var err error
	if m.writer.DBType() == "dameng" {
		plan, e := m.planDamengTable(ctx, name)
		if e != nil {
			return nil, e
		}
		info = plan.source
		if m.isOracleDameng() {
			if e = m.preflightOracleDamengTable(ctx, name, plan, opt); e != nil {
				return nil, e
			}
		}
	} else if m.isPGXugu() && m.partitionState.pgXuguTables[name] != nil {
		info = &m.partitionState.pgXuguTables[name].Info
	} else {
		info, err = m.sourceTableDDLInfo(ctx, name)
		if err != nil {
			return nil, err
		}
	}
	if info == nil || len(info.Columns) == 0 {
		return nil, fmt.Errorf("源表缺少列定义")
	}
	seen := map[string]string{}
	for _, col := range info.Columns {
		key := m.migrationTargetNameKey(m.targetColumn(name, col.Name))
		if previous, exists := seen[key]; exists {
			return nil, fmt.Errorf("列 %s 和 %s 转换后同名", previous, col.Name)
		}
		seen[key] = col.Name
	}
	reason := "已检查源列名称和目标映射"
	if m.cfg.Content != "data_only" {
		if !m.isOracleDameng() && !m.isXuguMigration() && !m.isSQLServerMySQL() {
			_, ddl, e := m.buildCreateTableDDL(ctx, name)
			if e != nil {
				return nil, e
			}
			if strings.TrimSpace(ddl) == "" {
				return nil, fmt.Errorf("未生成建表 DDL")
			}
		}
		reason = "已通过目标建表计划检查，未执行 DDL"
	}
	if m.cfg.Content != "data_only" {
		// Keep a single table finding even for schemas with many character columns.
		scale := m.scalesOracleCharColumns()
		changed, example := 0, ""
		for _, c := range info.Columns {
			typ := m.writer.Dialect().MapType(c, m.reader.DBType(), opt)
			if typ == "" {
				b.put(AssessmentFinding{Kind: "column", Name: c.Name, Column: c.Name, Table: name, Status: "unchecked", Reason: "未提供独立的类型映射结果"})
			}
			if scale && dialect.ShouldScaleOracleChar(c, opt) {
				changed++
				if changed == 1 {
					example = fmt.Sprintf("%s 原长度 %d，目标类型 %s", c.Name, c.Length, typ)
				}
			}
		}
		if changed > 0 {
			reason += fmt.Sprintf("。%d 个字符列按 %g 倍放大，%s", changed, opt.CharLengthMultiplier, example)
		}
	}
	b.put(AssessmentFinding{Kind: "table", Name: name, Target: to, Status: "passed", Reason: reason})
	return info, nil
}

func (m *Migrator) assessValues(ctx context.Context, b *assessmentBuilder, info *source.TableDDLInfo) {
	if !b.scanSpecialValues || m.cfg.Content == "schema_only" || ctx.Err() != nil || b.blocked(info.TableName) {
		return
	}
	values, err := source.SpecialValueChecks(ctx, m.reader, info)
	if err != nil {
		b.put(AssessmentFinding{Kind: "values", Table: info.TableName, Name: info.TableName, Status: "unchecked", Reason: "无法完成特殊值扫描", Suggestion: "请核对源表读取权限和数据库函数支持情况"})
		return
	}
	for _, v := range values {
		if v.Found {
			b.put(AssessmentFinding{Kind: "values", Table: info.TableName, Column: v.Column, Name: v.Column, Status: "warning", Reason: "检测到" + v.Risk, Suggestion: "请核对目标类型是否可表示该值，确认转换或清洗规则"})
		}
	}
}

func (m *Migrator) assessExisting(ctx context.Context, b *assessmentBuilder, name string, info *source.TableDDLInfo) {
	if ctx.Err() != nil || b.blocked(name) {
		return
	}
	to := m.assessmentTableName(name)
	state, known := b.targets[name]
	if !known {
		var err error
		state.exists, err = target.AssessmentTableExists(ctx, m.writer, to)
		if err != nil {
			b.put(AssessmentFinding{Kind: "existing", Name: name, Table: name, Target: to, Status: "unchecked", Reason: err.Error(), Suggestion: "请核对目标表是否存在及其目录读取权限"})
			return
		}
	}
	if !state.exists {
		if b.appendOnly {
			b.add("table", name, "blocked", "追加目标表不存在或不可见", "请先创建对应的目标表并检查权限")
		}
		return
	}
	if info != nil && b.appendOnly {
		m.assessAppendColumns(ctx, b, name, to, info)
		if ctx.Err() != nil || b.blocked(name) {
			return
		}
	}
	// Do not confuse a same-name object with evidence of existing rows.
	if state.rows != nil && *state.rows > 0 {
		b.put(AssessmentFinding{Kind: "existing", Name: name, Table: name, Target: to, Status: "warning", Reason: fmt.Sprintf("目标表已有 %d 行数据", *state.rows), Suggestion: "请确认追加范围，避免重复写入"})
		return
	}
	note := "目标表为空"
	if state.rows == nil {
		b.sameName++
		note = "存在同名目标表"
	}
	if i, ok := b.index[assessmentKey{ObjectRef: ObjectRef{Kind: "table", Name: name, Table: name}}]; ok {
		b.Items[i].Reason += "，" + note
	}
}

func (m *Migrator) assessAppendColumns(ctx context.Context, b *assessmentBuilder, name, to string, info *source.TableDDLInfo) {
	var err error
	// Inspect only this table. The include mode also defers spatial CHECK
	// constraints and NOT NULL comparisons to the actual data load.
	if m.reader.DBType() == "mysql" {
		switch {
		case m.isMySQLPGSpatial():
			err = m.checkMySQLPGSpatialExisting(ctx, info)
			if err == nil {
				err = target.CheckMySQLPGLoadTriggers(ctx, m.writer, []string{to})
			}
		case m.isMySQLDameng():
			err = target.CheckMySQLDamengLoadTriggers(ctx, m.writer, to)
		}
		if err != nil {
			b.add("table", name, "blocked", err.Error(), "请核实目标列及该表的业务触发器")
			return
		}
	}
	cols, e := target.AssessmentColumns(m.targetConstraintContext(ctx), m.writer, to)
	if e != nil {
		b.put(AssessmentFinding{Kind: "capacity", Table: name, Name: name, Status: "unchecked", Reason: e.Error(), Suggestion: "请人工核对已有目标列类型和容量"})
		return
	}
	m.compareAssessmentColumns(b, name, info.Columns, cols)
}

func (m *Migrator) compareAssessmentColumns(b *assessmentBuilder, name string, sourceColumns, targetColumns []source.ColumnInfo) {
	dest := map[string]source.ColumnInfo{}
	for _, c := range targetColumns {
		dest[m.migrationTargetNameKey(c.Name)] = c
	}
	for _, c := range sourceColumns {
		column := m.targetColumn(name, c.Name)
		t, ok := dest[m.migrationTargetNameKey(column)]
		if !ok {
			b.put(AssessmentFinding{Kind: "table", Name: name, Column: c.Name, Status: "blocked", Reason: "找不到目标列 " + column, Suggestion: "请核对名称转换与目标表结构"})
			return
		}
		if narrowerAssessmentType(c, t) {
			b.put(AssessmentFinding{Kind: "column", Name: c.Name, Column: c.Name, Table: name, Target: t.Name, Status: "warning",
				Reason: "目标列声明的长度或数值范围小于源列", Suggestion: "请根据实际最大长度、整数位数和小数位数调整目标容量"})
		}
		if !m.cfg.skipTargetConstraintChecks() && c.IsNullable && !t.IsNullable {
			b.put(AssessmentFinding{Kind: "constraint", Table: name, Name: c.Name, Column: c.Name, Target: t.Name,
				Status: "warning", Reason: "源列允许空值，目标列要求非空", Suggestion: "请检查源列是否含 NULL，并确认处理策略"})
		}
	}
}

func narrowerAssessmentType(src, dst source.ColumnInfo) bool {
	isText := func(c source.ColumnInfo) bool { return strings.Contains(strings.ToUpper(c.DataType), "CHAR") }
	if isText(src) && isText(dst) {
		return dst.Length > 0 && src.Length > dst.Length
	}
	isFixed := func(c source.ColumnInfo) bool {
		t := strings.ToUpper(c.DataType)
		return strings.HasPrefix(t, "NUMERIC") || strings.HasPrefix(t, "DECIMAL") || strings.HasPrefix(t, "NUMBER")
	}
	return isFixed(src) && isFixed(dst) && src.Precision > 0 && dst.Precision > 0 && (dst.Scale < src.Scale || dst.Precision-dst.Scale < src.Precision-src.Scale)
}

func (m *Migrator) assessRelated(ctx context.Context, b *assessmentBuilder, eligible map[string]bool, whole bool) {
	schema := m.cfg.TargetSchema
	d := m.writer.Dialect()
	unchecked := func(kind, name string, err error) {
		b.add(kind, name, "unchecked", err.Error(), "请核对源库目录访问权限或单独复核对象")
	}
	add := func(kind, table, name, reason string, generated bool) {
		if !eligible[table] || reason == "" && generated {
			return
		}
		f := AssessmentFinding{Kind: kind, Table: table, Name: name}
		if reason != "" {
			f.Status, f.Reason = "blocked", reason
		} else {
			f.Status, f.Reason = "unchecked", "此对象由迁移阶段结合目标表定义处理，未单独生成 DDL"
		}
		b.put(f)
	}
	if !whole {
		b.add("metadata", "关联对象", "unchecked", "主键、索引、外键和序列的通用检查需要读取全库目录，已跳过", "请核对所选表的关联对象")
		if m.cfg.MigrateTriggers {
			b.add("trigger", "触发器", "unchecked", "未读取迁移范围外的触发器依赖", "请在迁移时核对转换结果")
		}
		return
	}
	for _, kind := range []string{"primary_key", "index"} {
		if ctx.Err() != nil {
			return
		}
		var idxs []source.IndexInfo
		var err error
		if kind == "primary_key" {
			idxs, err = m.sourcePrimaryKeys(ctx)
		} else {
			idxs, err = m.sourceIndexes(ctx)
		}
		if err != nil {
			unchecked(kind, "源对象目录", err)
			continue
		}
		for _, idx := range idxs {
			if !eligible[idx.TableName] {
				continue
			}
			x := m.targetPostIndex(ctx, idx)
			add(kind, idx.TableName, idx.IndexName, x.Unsupported, x.Unsupported == "" && len(d.IndexStatements(schema, x)) > 0)
		}
	}
	if ctx.Err() != nil {
		return
	}
	keys, e := m.sourceForeignKeys(ctx)
	if e != nil {
		unchecked("foreign_key", "外键目录", e)
	}
	for _, k := range keys {
		if !eligible[k.TableName] {
			continue
		}
		x := m.mappedMigrationForeignKey(k)
		add("foreign_key", k.TableName, k.ConstraintName, k.Unsupported, k.Unsupported == "" && len(m.migrationForeignKeyStatements(x)) > 0)
	}
	if ctx.Err() != nil {
		return
	}
	seqs, e := m.reader.GetSequences(ctx)
	if e != nil {
		unchecked("sequence", "序列目录", e)
	}
	for _, seq := range m.selectedSequences(seqs, eligible) {
		name := seq.ColumnName
		if seq.Native != nil {
			name = seq.Native.Name
		}
		add("sequence", seq.TableName, name, seq.Unsupported, seq.Unsupported == "" && len(d.SequenceStatements(schema, m.targetSequence(seq), "")) > 0)
	}
	if ctx.Err() != nil {
		return
	}
	if m.cfg.MigrateTriggers && m.reader.DBType() == "mysql" {
		addTrigger := func(t source.TriggerInfo, e error) {
			if !eligible[t.TableName] {
				return
			}
			reason := ""
			if e != nil {
				reason = e.Error()
			}
			add("trigger", t.TableName, t.Name, reason, e == nil)
		}
		if m.isMySQLDameng() {
			m.prepareMySQLDamengTriggers(ctx)
			if m.mysqlDMTriggerError != nil {
				unchecked("trigger", "触发器目录", m.mysqlDMTriggerError)
			}
			for _, tr := range m.mysqlDMTriggers {
				addTrigger(tr.source, tr.err)
			}
		} else if source.IsPGFamily(m.writer.DBType()) {
			m.prepareMySQLPGTriggers(ctx)
			if m.mysqlPGTriggerError != nil {
				unchecked("trigger", "触发器目录", m.mysqlPGTriggerError)
			}
			for _, tr := range m.mysqlPGTriggers {
				addTrigger(tr.source, tr.err)
			}
		}
	}
}

func (m *Migrator) assessViews(ctx context.Context, b *assessmentBuilder, views []string) {
	for _, name := range views {
		if ctx.Err() != nil {
			return
		}
		view, e := source.AssessmentView(ctx, partitionSourceReader(m.reader), name)
		if e != nil {
			b.add("view", name, "unchecked", e.Error(), "请核对源视图名称及定义读取权限")
			continue
		}
		if view.Unsupported != "" {
			b.add("view", name, "blocked", view.Unsupported, "请确认指定视图的 Schema 身份唯一且定义可读取")
			continue
		}
		deps, e := migrationViewDependencies(view.Definition, m.reader.DBType())
		if e != nil {
			b.add("view", name, "unchecked", e.Error(), "请人工核对视图依赖")
			continue
		}
		if i := slices.IndexFunc(deps, b.blocked); i >= 0 {
			b.add("view", name, "blocked", "依赖被阻止的表 "+deps[i], "请先处理依赖表")
		} else {
			b.add("view", name, "warning", fmt.Sprintf("可读取定义并识别 %d 个依赖，仅完成依赖检查", len(deps)), "请在视图迁移中单独确认目标方言、函数及对象权限")
		}
	}
}
