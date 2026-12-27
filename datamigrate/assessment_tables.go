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
				b.put(AssessmentFinding{RuleID: "table.definition", Kind: "table", Name: name, Target: m.assessmentTableName(name), Status: "blocked", Reason: err.Error(), Suggestion: "核对源列类型、默认值及目标数据库能力"})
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
		b.put(AssessmentFinding{RuleID: "table.definition", Kind: "table", Name: name, Target: t.Target, Status: "passed", Reason: "已核对原生表结构与目标环境"})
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
	b.put(AssessmentFinding{RuleID: "table.definition", Kind: "table", Name: name, Target: to, Status: "passed", Reason: reason})
	return info, nil
}

func (m *Migrator) assessValues(ctx context.Context, b *assessmentBuilder, info *source.TableDDLInfo) {
	if !b.scanSpecialValues || m.cfg.Content == "schema_only" || ctx.Err() != nil || b.blocked(info.TableName) {
		return
	}
	values, err := source.SpecialValueChecks(ctx, m.reader, info)
	if err != nil {
		b.scan.failed++
		b.put(AssessmentFinding{Kind: "values", Table: info.TableName, Name: info.TableName, Status: "unchecked", Reason: "无法完成特殊值扫描", Suggestion: "请核对源表读取权限和数据库函数支持情况"})
		return
	}
	if len(values) == 0 {
		b.scan.empty++
	}
	for _, v := range values {
		b.scan.columns++
		f := AssessmentFinding{RuleID: v.RuleID, Kind: "values", Table: info.TableName, Column: v.Column, Name: v.Column, Target: m.targetColumn(info.TableName, v.Column)}
		if !v.Found {
			b.pass(f)
			continue
		}
		b.scan.matched++
		f.Status, f.Reason, f.Suggestion = "warning", "检测到"+v.Risk, "请核对目标类型是否可表示该值，确认转换或清洗规则"
		b.put(f)
	}
}

func (m *Migrator) assessExisting(ctx context.Context, b *assessmentBuilder, name string, info *source.TableDDLInfo) {
	m.assessPlannedTarget(ctx, b, name, info, false)
}

func (m *Migrator) assessPlannedTarget(ctx context.Context, b *assessmentBuilder, name string, info *source.TableDDLInfo, columnsChecked bool) {
	if ctx.Err() != nil || b.blocked(name) {
		return
	}
	to := m.assessmentTableName(name)
	if !b.appendOnly {
		m.assessTablePermissions(ctx, b, name, to, info)
		if ctx.Err() != nil || b.blocked(name) {
			return
		}
	}
	state, known := b.targets[name]
	if !known {
		var err error
		state.exists, err = target.AssessmentTableExists(ctx, m.writer, to)
		if err != nil {
			b.put(AssessmentFinding{Kind: "existing", Name: name, Table: name, Target: to, Status: "unchecked", Reason: err.Error(), Suggestion: "请核对目标表是否存在及其目录读取权限"})
			return
		}
	}
	sameName := AssessmentFinding{RuleID: "target.same_name", Kind: "existing", Name: name, Table: name, Target: to}
	if !state.exists {
		b.pass(sameName)
		if b.appendOnly {
			b.put(AssessmentFinding{RuleID: "target.exists", Kind: "table", Name: name, Target: to, Status: "blocked", Reason: "追加目标表不存在或不可见", Suggestion: "请先核对目标 Schema、名称映射和目录权限，确认对应表已存在后再复评"})
		}
		return
	}
	if b.appendOnly {
		b.pass(AssessmentFinding{RuleID: "target.exists", Kind: "table", Table: name, Name: name, Target: to})
		if info != nil && !columnsChecked {
			m.assessAppendColumns(ctx, b, name, to, info)
		}
		m.assessTablePermissions(ctx, b, name, to, info)
		if ctx.Err() != nil || b.blocked(name) {
			return
		}
	}
	// Do not confuse a same-name object with evidence of existing rows.
	if state.rows != nil && *state.rows > 0 {
		b.put(AssessmentFinding{RuleID: "target.rows", Kind: "existing", Name: name, Table: name, Target: to, Status: "warning", Reason: fmt.Sprintf("目标表已有 %d 行数据", *state.rows), Suggestion: "请确认追加范围，避免重复写入"})
		return
	}
	note := "目标表为空"
	if state.rows == nil {
		b.sameName++
		b.affect(name)
		note = "存在同名目标表"
		sameName.Status, sameName.Reason = "warning", "存在同名目标表，未探测是否有数据"
		b.recordEvidence(sameName)
	} else {
		b.pass(AssessmentFinding{RuleID: "target.rows", Kind: "existing", Name: name, Table: name, Target: to})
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

func (m *Migrator) usesGaussDBAssessmentIndexes() bool {
	return m.writer.DBType() == "gaussdb" && (m.reader.DBType() == "oracle" || m.reader.DBType() == "sqlserver")
}

func (m *Migrator) assessRelated(ctx context.Context, b *assessmentBuilder, eligible map[string]bool, whole bool) {
	if ctx.Err() != nil || len(eligible) == 0 {
		return
	}
	if m.isPGXugu() {
		m.assessPGXuguRelated(ctx, b, eligible)
		return
	}
	sqlMySQL := m.isSQLServerMySQL()
	gauss := m.usesGaussDBAssessmentIndexes()
	if sqlMySQL && !m.restrictAssessmentSQLServerScope(eligible) {
		for _, kind := range []string{"primary_key", "index", "foreign_key", "sequence"} {
			b.uncheckedCatalog(kind, "unsupported", "无法确认所选 SQL Server 表的对象编号，未读取全库目录")
		}
		return
	}
	// Schema-wide readers are safe only if every source table remains in scope.
	if s := m.partitionState; s != nil && len(s.all) > 0 && len(s.all) != len(eligible) {
		whole = false
	}
	if !whole {
		if sqlMySQL {
			b.cover("sequence", "skipped", "仅随表结构核对 IDENTITY 定义，未单独检查自增值校准")
		} else {
			var skipped []string
			for _, kind := range []string{"primary_key", "index", "foreign_key", "sequence"} {
				if gauss && kind == "index" {
					continue
				}
				b.cover(kind, "unsupported", "当前读取方式需要全库目录，未查询范围外或已受阻表")
				skipped = append(skipped, assessmentCatalogLabels[kind])
			}
			b.put(AssessmentFinding{RuleID: "source.objects.scope", Kind: "metadata", Name: "关联对象", Status: "unchecked",
				Reason: strings.Join(skipped, "、") + "需读取全库目录，已跳过", Suggestion: "请单独核对所选表的关联对象"})
		}
		if m.cfg.MigrateTriggers {
			b.uncheckedCatalog("trigger", "skipped", "未读取迁移范围外的触发器依赖")
		}
	}
	for _, kind := range []string{"primary_key", "index"} {
		if ctx.Err() != nil {
			return
		}
		var idxs []source.IndexInfo
		var err error
		switch {
		case gauss && kind == "index":
			// sourceIndexesForTables falls back to a schema read on other readers.
			if m.scopedIndexReader() == nil {
				b.uncheckedCatalog(kind, "unsupported", "当前驱动不支持按表读取源非主键索引")
				continue
			}
			idxs, err = m.sourceIndexesForTables(ctx, eligible, eligible)
		case !whole && !sqlMySQL:
			continue
		case kind == "primary_key":
			idxs, err = m.sourcePrimaryKeys(ctx)
		default:
			idxs, err = m.sourceIndexes(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			b.uncheckedCatalog(kind, "failed", catalogAssessmentError(err))
			if sqlMySQL && kind == "primary_key" {
				// This reader loads both sets in a single batch.
				b.uncheckedCatalog("index", "failed", catalogAssessmentError(err))
				break
			}
			continue
		}
		n := 0
		for _, idx := range idxs {
			if ctx.Err() != nil {
				return
			}
			if eligible[idx.TableName] {
				m.assessSourceIndex(ctx, b, kind, idx)
				n++
			}
		}
		b.relatedCoverage(kind, len(eligible), n)
	}
	if ctx.Err() != nil || !whole && !sqlMySQL {
		return
	}
	keys, err := m.sourceForeignKeys(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		b.uncheckedCatalog("foreign_key", "failed", catalogAssessmentError(err))
	} else {
		n := 0
		for _, k := range keys {
			if ctx.Err() != nil {
				return
			}
			// The SQL Server reader also returns inbound dependencies.
			if eligible[k.TableName] {
				m.assessSourceForeignKey(b, k, eligible)
				n++
			}
		}
		b.relatedCoverage("foreign_key", len(eligible), n)
	}
	if ctx.Err() != nil || !whole {
		return
	}
	seqs, err := m.reader.GetSequences(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		b.uncheckedCatalog("sequence", "failed", catalogAssessmentError(err))
	} else {
		selected := m.selectedSequences(seqs, eligible)
		for _, seq := range selected {
			if ctx.Err() != nil {
				return
			}
			m.assessSourceSequence(ctx, b, seq)
		}
		b.relatedCoverage("sequence", len(eligible), len(selected))
	}
	if ctx.Err() == nil && m.cfg.MigrateTriggers {
		m.assessSourceTriggers(ctx, b, eligible)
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
