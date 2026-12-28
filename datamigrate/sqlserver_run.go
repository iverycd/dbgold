package datamigrate

import (
	"context"
	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlserverview"
	"dbgold/datamigrate/target"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
)

type sqlServerInspector interface {
	CheckNames(context.Context, []string) error
	ValidateExisting(context.Context, *source.TableDDLInfo) error
	RebuildDependencies(context.Context, map[string]bool) ([]dialect.Statement, error)
	DropDependencies(context.Context, []dialect.Statement) error
}

type sqlServerDDLNotExecuted struct{ error }

func (e sqlServerDDLNotExecuted) Unwrap() error { return e.error }

func (m *Migrator) isSQLServer() bool { return m.cfg.TargetDBType == "sqlserver" }
func sqlServerResult(c *CategoryReport, name, ddl string, err error) {
	c.Total++
	if err == nil {
		c.Success++
		return
	}
	c.Failed++
	c.Items = append(c.Items, objectResultForError(name, ddl, err))
}
func (m *Migrator) sqlServerOptions() error {
	if m.reader.DBType() != "mysql" && !isOraclePGSQLServerSource(m.reader.DBType()) {
		return fmt.Errorf("SQL Server 目标支持 MySQL、Oracle 和 PostgreSQL 系列源库")
	}
	if m.cfg.ChangeOwner || m.cfg.Distributed || m.cfg.CharInLength || m.cfg.UseNvarchar2 {
		return fmt.Errorf("SQL Server 不支持 owner、分布式、CHAR 长度单位及 NVARCHAR2 选项")
	}
	return nil
}
func (m *Migrator) sqlServerTargetTable(info *source.TableDDLInfo) *source.TableDDLInfo {
	target := *info
	target.TableName = m.objName(info.TableName)
	target.Columns = slices.Clone(info.Columns)
	for i := range target.Columns {
		target.Columns[i].Name = m.objName(target.Columns[i].Name)
	}
	return &target
}

// Compare the entire selection using the database collation before a table
// can be filtered out. An otherwise eligible table may map to the same name.
func (m *Migrator) checkSQLServerTableNames(ctx context.Context, inspector sqlServerInspector, tables []string, reject func(string, error)) error {
	pending := slices.Clone(tables)
	for len(pending) > 0 {
		names := make([]string, len(pending))
		for i, t := range pending {
			names[i] = m.objName(t)
		}
		err := inspector.CheckNames(ctx, names)
		if err == nil || isMigrationTaskError(err) {
			return err
		}
		var issue *target.SQLServerNameError
		if !errors.As(err, &issue) || len(issue.Names) == 0 {
			return err
		}
		pending = slices.DeleteFunc(pending, func(t string) bool {
			if !slices.Contains(issue.Names, m.objName(t)) {
				return false
			}
			reject(t, err)
			return true
		})
		if len(pending) == len(names) {
			return err
		}
	}
	return nil
}

func (m *Migrator) runSQLServer(ctx context.Context) MigrationReport {
	report := newMigrationReport()
	failGlobal := func(e error) MigrationReport {
		m.stopMigrationTask(ctx, migrationTaskFailure{err: e})
		sqlServerResult(&report.Tables, "迁移准备", "", e)
		m.log.Errorf("SQL Server 迁移准备失败: %v", e)
		return report
	}
	if e := m.sqlServerOptions(); e != nil {
		return failGlobal(e)
	}
	if m.isOraclePGSQLServer() {
		p := m.prepareSQLServerSource(ctx)
		if p.versionError != nil {
			return failGlobal(p.versionError)
		}
		if isMigrationTaskError(p.sequenceError) {
			return failGlobal(p.sequenceError)
		}
		if len(m.cfg.ViewNames) > 0 {
			m.logPreparationComplete(ctx)
			MetricsFromContext(ctx).SetStage("objects")
			m.sqlServerViews(ctx, m.cfg.ViewNames, &report.Views, nil, nil)
			return report
		}
	}
	inspector, ok := m.writer.(sqlServerInspector)
	if !ok {
		return failGlobal(fmt.Errorf("SQL Server Writer 缺少预检能力"))
	}
	dia, ok := m.writer.Dialect().(*dialect.SQLServerDialect)
	if !ok {
		return failGlobal(fmt.Errorf("缺少 SQL Server 方言"))
	}
	dia.SetSourceType(m.reader.DBType())
	all, e := m.migrationTables(ctx)
	if e != nil {
		return failGlobal(e)
	}
	tables := m.crossTables(FilterTables(all, m.cfg.Mode, m.cfg.Filter))
	if m.cfg.objectMode() && len(m.cfg.TableNames) > 0 {
		tables = nil
		for _, t := range m.cfg.TableNames {
			if slices.Contains(all, t) && !slices.Contains(tables, t) {
				tables = append(tables, t)
			}
		}
	}
	tables = m.crossTables(tables)
	sort.Strings(tables)
	m.freezeDataValidation(ctx, tables)
	failed := map[string]bool{}
	blockTable := func(table, stage, ddl string, err error) {
		if !failed[table] {
			sqlServerResult(&report.Tables, table, ddl, err)
			item := &report.Tables.Items[len(report.Tables.Items)-1]
			item.Stage, item.Table = stage, table
		}
		failed[table] = true
		m.blockMigrationTable(table, stage, err)
	}
	for _, t := range tables {
		if err := m.migrationTableError(t); err != nil {
			blockTable(t, "preflight", "", err)
		}
	}
	if m.partitionState != nil {
		for table := range m.partitionState.blocked {
			failed[table] = true
		}
	}
	if m.partitionState == nil || !m.partitionState.sqlServerNamesChecked {
		pending := slices.DeleteFunc(slices.Clone(tables), func(t string) bool { return failed[t] })
		e = m.checkSQLServerTableNames(ctx, inspector, pending, func(table string, err error) {
			blockTable(table, "preflight", "", err)
		})
		if m.stopMigrationTask(ctx, e) {
			return report
		}
		if e != nil {
			return failGlobal(e)
		}
	}
	if m.isOraclePGSQLServer() {
		if !m.cfg.objectMode() && m.cfg.Content != "data_only" {
			m.reportSQLServerTriggers(ctx, &report.Triggers, tables)
			if ctx.Err() != nil {
				return report
			}
		}
	} else if count, err := m.reader.GetTriggerCount(ctx); err != nil {
		if m.stopMigrationTask(ctx, err) {
			return report
		}
		report.Triggers.Total = -1
	} else {
		report.Triggers.Total = count
	}
	rebuild := !m.cfg.objectMode() && m.cfg.Content != "data_only"
	deferConstraints := m.cfg.skipTargetConstraintChecks()
	inspectionCtx := ctx
	if deferConstraints {
		inspectionCtx = target.WithDeferredConstraintChecks(ctx)
	}
	schemaReady := map[string]bool{}
	ddl := map[string][]dialect.Statement{}
	sourceInfo := map[string]*source.TableDDLInfo{}
	for _, t := range tables {
		if ctx.Err() != nil {
			return report
		}
		if failed[t] {
			continue
		}
		info, err := m.sourceTableDDLInfo(ctx, t)
		if err == nil && (info == nil || len(info.Columns) == 0) {
			err = fmt.Errorf("表 %s 缺少列元数据", t)
		}
		if err == nil {
			info, err = m.sqlServerTable(ctx, info)
			if p := m.sqlServerSource; p != nil {
				report.Warnings = append(report.Warnings, p.tables[t].warnings...)
			}
		}
		var ss []dialect.Statement
		if err == nil && rebuild {
			ss, err = dia.CreateTableStatements(m.cfg.TargetSchema, info, m.reader.DBType(), dialect.TypeOpt{}, m.objName)
			if err == nil {
				ss, err = m.partitionStatements(t, ss)
			}
		}
		if err == nil {
			sourceInfo[t] = info
			targetTable := m.sqlServerTargetTable(info)
			cols := make([]string, len(targetTable.Columns))
			for i, c := range targetTable.Columns {
				cols[i] = c.Name
			}
			err = inspector.CheckNames(ctx, cols)
			if err != nil {
				if m.stopMigrationTask(ctx, err) {
					return report
				}
				var issue *target.SQLServerNameError
				if !errors.As(err, &issue) {
					return failGlobal(err)
				}
			}
			if err == nil {
				dia.Tables[targetTable.TableName] = targetTable
				if !rebuild {
					err = inspector.ValidateExisting(inspectionCtx, targetTable)
					schemaReady[t] = err == nil
				}
			}
		}
		if err != nil {
			if m.stopMigrationTask(ctx, err) {
				return report
			}
			blockTable(t, "preflight", dialect.JoinSQL(ss), err)
			continue
		}
		ddl[t] = ss
	}
	if rebuild {
		selected := map[string]bool{}
		if !deferConstraints {
			for _, t := range tables {
				if !failed[t] {
					selected[m.objName(t)] = true
				}
			}
		}
		var drops []dialect.Statement
		for len(selected) > 0 {
			drops, e = inspector.RebuildDependencies(ctx, selected)
			if e == nil {
				break
			}
			if m.stopMigrationTask(ctx, e) {
				return report
			}
			var dep *target.SQLServerDependencyError
			if errors.As(e, &dep) {
				if !selected[dep.Table] {
					return failGlobal(e)
				}
				delete(selected, dep.Table)
				for _, t := range tables {
					if m.objName(t) == dep.Table {
						blockTable(t, "dependency", "", e)
					}
				}
				continue
			}
			return failGlobal(e)
		}
		schemaOrder := tables
		if deferConstraints && len(tables) > 1 {
			fks, err := m.readSourceForeignKeys(ctx)
			if m.stopMigrationTask(ctx, err) {
				return report
			}
			if err == nil {
				schemaOrder = orderSelectedTableDrops(tables, fks)
			}
		}
		m.logPreparationComplete(ctx)
		m.planSchemaMetrics(ctx, len(selected))
		if len(selected) > 0 {
			if e = inspector.DropDependencies(ctx, drops); e != nil {
				return failGlobal(e)
			}
		}
		for _, t := range schemaOrder {
			if ctx.Err() != nil {
				return report
			}
			if failed[t] || m.migrationTableBlocked(t) {
				failed[t] = true
				continue
			}
			e = m.repairTable(ctx, t, ddl[t])
			if e != nil {
				if m.stopMigrationTask(ctx, e) {
					return report
				}
				blockTable(t, "execute", dialect.JoinSQL(ddl[t]), e)
				if !m.protectRetainedMigrationTables(ctx, tables, &report, schemaReady) {
					return report
				}
			} else {
				schemaReady[t] = true
				sqlServerResult(&report.Tables, t, dialect.JoinSQL(ddl[t]), nil)
				m.log.DDLf("创建表 %s ... OK", t)
			}
		}
	} else if m.cfg.objectMode() {
		m.logPreparationComplete(ctx)
		MetricsFromContext(ctx).SetStage("objects")
	}
	dataFailed := map[string]bool{}
	if !m.cfg.objectMode() && m.cfg.Content != "schema_only" {
		// A table is serial so an invalid page stops later pages. Tables still run
		// in parallel; each Writer transaction is isolated on its own connection.
		if m.cfg.IntraTableParallel > 1 {
			m.log.Warn("SQL Server 每表按页串行写入，确保失败后停止该表；表间并发保持生效")
		}
		type result struct {
			table            string
			before, src, dst int64
			err              error
			issueKind        string
			partition        *partitionRowCheck
		}
		out := make(chan result, len(tables))
		sem := make(chan struct{}, max(1, m.cfg.MaxParallel))
		var wg sync.WaitGroup
		dataTables := tables
		if m.cfg.Content == "data_only" {
			fks, err := m.readSourceForeignKeys(ctx)
			if err != nil {
				return failGlobal(fmt.Errorf("读取仅数据模式外键依赖: %w", err))
			}
			fks = slices.DeleteFunc(fks, func(f source.FKInfo) bool {
				return m.isOraclePGSQLServer() && f.RefSchema != "" && f.RefSchema != m.sqlServerSourceSchema()
			})
			var blocked []string
			dataTables, blocked = sqlServerDataOrder(tables, fks)
			for _, t := range blocked {
				dataFailed[t] = true
				sqlServerResult(&report.Data, t, "", fmt.Errorf("已有外键形成循环依赖，不能按依赖顺序追加数据"))
			}
		}
		m.logPreparationComplete(ctx)
		planCopyMetrics(ctx, dataTables, func(t string) bool { return !failed[t] && !m.migrationTableBlocked(t) })
		migrateOne := func(t string) {
			r := result{table: t, issueKind: copyError}
			if ctx.Err() != nil {
				return
			}
			copyCtx, finish := startTableCopy(ctx, t)
			if m.cfg.Content == "data_only" {
				r.before, r.err = m.writer.CountRows(ctx, m.objName(t))
				if r.err == nil {
					r.err = m.sqlServerAppendValidationError(t, r.before)
					if r.err == nil {
						r.err = m.checkPartitionAppendBaseline(t, r.before)
					}
					if r.err != nil {
						r.issueKind = verificationError
					}
				} else {
					r.issueKind = rowCountError
				}
			}
			if r.err == nil {
				var copyErr error
				if s := m.partitionState; s != nil && s.tables[t] != nil && s.tables[t].Plan != nil {
					// The partition stream is serial within this table and rechecks
					// both source and target routing before its first write.
					copyErr = m.migratePartitionData(copyCtx, t)
				} else {
					var pk []string
					pk, r.err = m.reader.GetPrimaryKey(ctx, t)
					if r.err == nil {
						copyErr = m.migrateTableDataSerial(copyCtx, t, pk)
					}
				}
				if copyErr != nil {
					r.issueKind = copyIssueKind(copyErr)
					r.err = fmt.Errorf("%w；已停止该表，之前提交的数据可能保留", copyErr)
				}
			}
			finish()
			if r.err == nil {
				m.markDataValidationCopied(t)
				r.issueKind = rowCountError
				r.partition = m.partitionCheckForTable(ctx, t)
				if r.partition != nil {
					r.err = r.partition.readErr
				} else {
					r.src, r.err = m.reader.CountRows(ctx, t)
					if r.err == nil {
						r.dst, r.err = m.writer.CountRows(ctx, m.objName(t))
					}
				}
			}
			m.stopMigrationTask(ctx, r.err)
			out <- r
		}
	dataLoop:
		for _, t := range dataTables {
			if failed[t] || m.migrationTableBlocked(t) {
				continue
			}
			if ctx.Err() != nil {
				break
			}
			if m.cfg.Content == "data_only" {
				migrateOne(t)
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break dataLoop
			}
			wg.Add(1)
			go func(t string) { defer wg.Done(); defer func() { <-sem }(); migrateOne(t) }(t)
		}
		wg.Wait()
		close(out)
		for r := range out {
			if r.partition != nil {
				check := r.partition
				report.addRowCount(r.table, check.count.Table, check.count, check.readErr, check.mismatch)
				if r.err == nil && !check.count.Match {
					r.err = fmt.Errorf("%s", check.mismatch)
				}
			} else if r.err == nil {
				count := TableRowCount{Table: r.table, Src: r.src, Dst: r.dst - r.before, Match: r.src == r.dst-r.before}
				report.addRowCount(r.table, m.objName(r.table), count, nil, "")
				if m.isOraclePGSQLServer() && !count.Match {
					r.err = fmt.Errorf("表 %s 行数不一致，源 %d 行，目标写入 %d 行", r.table, r.src, r.dst-r.before)
				}
			} else {
				report.addDataFailure(r.table, m.objName(r.table), r.issueKind, r.err)
			}
			sqlServerResult(&report.Data, r.table, "", r.err)
			if r.err != nil {
				dataFailed[r.table] = true
				m.blockMigrationTable(r.table, "data", r.err)
			}
		}
		sort.Slice(report.RowCounts, func(i, j int) bool { return report.RowCounts[i].Table < report.RowCounts[j].Table })
	}
	if ctx.Err() != nil {
		return report
	}
	if m.cfg.Content != "data_only" {
		MetricsFromContext(ctx).SetStage("objects")
	}
	want := func(kind string) bool {
		if m.cfg.objectMode() {
			return slices.Contains(m.cfg.Objects, kind)
		}
		return m.cfg.Content != "data_only"
	}
	normIndex := func(i source.IndexInfo) source.IndexInfo {
		i.TableName = m.objName(i.TableName)
		i.IndexName = m.objName(i.IndexName)
		i.Columns = slices.Clone(i.Columns)
		for j := range i.Columns {
			i.Columns[j] = m.objName(i.Columns[j])
		}
		return i
	}
	eligible := func(t string) bool {
		return slices.Contains(tables, t) || m.isOraclePGSQLServer() && failed[t]
	}
	dependency := func(t string) error {
		if failed[t] || dataFailed[t] {
			return fmt.Errorf("依赖表 %s 迁移失败，未创建对象", t)
		}
		return nil
	}
	for _, kind := range []string{"primary_keys", "indexes"} {
		if !want(kind) {
			continue
		}
		var indexes []source.IndexInfo
		var err error
		category := &report.Indexes
		if kind == "primary_keys" {
			indexes, err = m.reader.GetPrimaryKeys(ctx)
			category = &report.PrimaryKeys
		} else {
			indexes, err = m.reader.GetIndexes(ctx)
		}
		if err != nil {
			if m.stopMigrationTask(ctx, err) {
				return report
			}
			recordMetadataFailure(category, err)
			continue
		}
		for _, i := range indexes {
			if ctx.Err() != nil {
				return report
			}
			if !eligible(i.TableName) {
				continue
			}
			objectKind := "index"
			if i.IsPrimary {
				objectKind = "primary_key"
			}
			if m.sqlServerObjectExcluded(objectKind, i.TableName, i.IndexName) {
				continue
			}
			original := i.TableName
			i = normIndex(i)
			var ss []dialect.Statement
			if i.Unsupported == "" {
				ss = dia.IndexStatements(m.cfg.TargetSchema, i)
			}
			stage := ""
			err = dependency(original)
			if err == nil {
				stage = "execute"
				if i.Unsupported != "" {
					stage = "unsupported"
				}
				if m.reader.DBType() == "mysql" {
					m.recordMySQLPrefixWarning(&report, i)
				}
				err = m.repairIndex(ctx, i)
			}
			if m.stopMigrationTask(ctx, err) {
				return report
			}
			sqlServerResult(category, i.IndexName, dialect.JoinSQL(ss), err)
			if err != nil {
				item := &category.Items[len(category.Items)-1]
				item.Table, item.Stage = original, stage
			}
		}
	}
	// Seed correction is also needed after append, even when other DDL is off.
	if want("sequences") || !m.cfg.objectMode() && m.cfg.Content == "data_only" {
		var seqs []source.SequenceInfo
		var err error
		if m.isOraclePGSQLServer() {
			seqs = m.sqlServerPlannedSequences(ctx, eligible)
			err = m.sqlServerSource.sequenceError
			if nameErr := m.checkSQLServerSequenceNames(ctx, seqs); nameErr != nil {
				if m.stopMigrationTask(ctx, nameErr) {
					return report
				}
				recordMetadataFailure(&report.Sequences, fmt.Errorf("核验目标序列名称: %w", nameErr))
				seqs = nil
			}
		} else {
			seqs, err = m.reader.GetSequences(ctx)
		}
		if err != nil {
			if m.stopMigrationTask(ctx, err) {
				return report
			}
			recordMetadataFailure(&report.Sequences, err)
		}
		if m.isOraclePGSQLServer() {
			m.runSQLServerSequences(ctx, &report, seqs)
		} else if err == nil {
			for _, s := range seqs {
				if ctx.Err() != nil {
					return report
				}
				if !eligible(s.TableName) {
					continue
				}
				original := s.TableName
				s.TableName = m.objName(s.TableName)
				s.ColumnName = m.objName(s.ColumnName)
				ss := dia.SequenceStatements(m.cfg.TargetSchema, s, "")
				err = dependency(original)
				if err == nil {
					err = m.repairSequence(ctx, s, "")
				}
				if m.stopMigrationTask(ctx, err) {
					return report
				}
				sqlServerResult(&report.Sequences, s.TableName+"."+s.ColumnName, dialect.JoinSQL(ss), err)
			}
		}
	}
	if want("foreign_keys") {
		fks, err := m.readSourceForeignKeys(ctx)
		if err != nil {
			if m.stopMigrationTask(ctx, err) {
				return report
			}
			recordMetadataFailure(&report.Constraints, err)
		} else {
			for _, f := range fks {
				if ctx.Err() != nil {
					return report
				}
				if !eligible(f.TableName) || m.sqlServerObjectExcluded("foreign_key", f.TableName, f.ConstraintName) {
					continue
				}
				f = m.scopeSQLServerForeignKey(f)
				err = dependency(f.TableName)
				if err == nil {
					err = dependency(f.RefTable)
				}
				if err == nil && !eligible(f.RefTable) {
					err = fmt.Errorf("引用表 %s 未纳入迁移范围", f.RefTable)
				}
				f.TableName = m.objName(f.TableName)
				f.RefTable = m.objName(f.RefTable)
				f.ConstraintName = m.objName(f.ConstraintName)
				f.Columns = slices.Clone(f.Columns)
				f.RefColumns = slices.Clone(f.RefColumns)
				for j := range f.Columns {
					f.Columns[j] = m.objName(f.Columns[j])
					f.RefColumns[j] = m.objName(f.RefColumns[j])
				}
				var ss []dialect.Statement
				if f.Unsupported == "" {
					ss = dia.ForeignKeyStatements(m.cfg.TargetSchema, f)
				} else if err == nil {
					err = fmt.Errorf("%s", f.Unsupported)
				}
				if err == nil {
					err = m.repairFK(ctx, f)
				}
				if m.stopMigrationTask(ctx, err) {
					return report
				}
				sqlServerResult(&report.Constraints, f.ConstraintName, dialect.JoinSQL(ss), err)
			}
		}
	}
	if m.isOraclePGSQLServer() && !m.cfg.objectMode() && m.cfg.Content != "data_only" {
		m.reportSQLServerUnsupportedConstraints(ctx, &report.Constraints, eligible)
		if ctx.Err() != nil {
			return report
		}
	}
	if want("comments") {
		comments, err := m.sourceComments(ctx, tables, schemaReady)
		if err != nil {
			if m.stopMigrationTask(ctx, err) {
				return report
			}
			recordMetadataFailure(&report.Comments, err)
		} else {
			for _, c := range comments {
				if ctx.Err() != nil {
					return report
				}
				if !eligible(c.TableName) || m.sqlServerObjectExcluded("comment", c.TableName, c.TableName+"."+c.ColumnName) {
					continue
				}
				sourceTable := c.TableName
				c.TableName = m.objName(c.TableName)
				c.ColumnName = m.objName(c.ColumnName)
				name := c.TableName
				if c.ColumnName != "" {
					name += "." + c.ColumnName
				}
				if !schemaReady[sourceTable] {
					report.Comments.Total++
					m.recordBlockedObject(&report.Comments, name, sourceTable, "依赖表 "+sourceTable+" 的结构迁移失败")
					continue
				}
				ss := dia.CommentStatements(m.cfg.TargetSchema, c)
				err = m.repairComment(ctx, c)
				if m.stopMigrationTask(ctx, err) {
					return report
				}
				sqlServerResult(&report.Comments, name, dialect.JoinSQL(ss), err)
				if err != nil {
					item := &report.Comments.Items[len(report.Comments.Items)-1]
					item.Table, item.Stage = sourceTable, "execute"
				}
			}
		}
	}
	if !m.cfg.objectMode() && m.cfg.Content != "data_only" {
		for t := range dataFailed {
			failed[t] = true
		}
		selectedViews := m.cfg.ViewNames
		if len(selectedViews) == 0 {
			selectedViews = nil
		}
		m.sqlServerViews(ctx, selectedViews, &report.Views, failed, sourceInfo)
	}
	m.logMigrationCompletion("SQL Server 迁移完成：数据成功 %d 张，失败 %d 张；失败对象请查看报告", report.Data.Success, report.Data.Failed)
	return report
}

type sqlServerViewPlan struct {
	view      source.ViewInfo
	sourceDDL string
	deps      []string
	err       error
}

func (m *Migrator) recordSQLServerViewManifest(ctx context.Context, selected []string, tables map[string]bool) {
	if len(selected) == 0 {
		selected = nil
	}
	plans, err := m.planSQLServerViews(ctx, selected, nil)
	if err != nil {
		m.stopMigrationTask(ctx, err)
		m.log.Warnf("收集 SQL Server 视图失败: %v", err)
		return
	}
	m.repairs.sqlServerViewPlans = plans
	for _, name := range sortedSQLServerViewNames(plans) {
		p := plans[name]
		targetName := p.view.ViewName
		o := repair.Object{ID: repairID("view", "", targetName), Kind: "view", Name: targetName, SourceName: name, TargetName: targetName, Schema: m.cfg.TargetSchema, SourceDDL: p.sourceDDL, Status: "pending", RequiresReview: true}
		if p.err != nil {
			o.Error = p.err.Error()
		} else {
			statements := m.writer.Dialect().ViewStatements(m.cfg.TargetSchema, p.view)
			o.DDL, o.Units = dialect.JoinSQL(statements), unitsFor(statements)
		}
		for _, dep := range p.deps {
			n := m.objName(dep)
			if plans[dep] != nil {
				o.Dependencies = append(o.Dependencies, repairID("view", "", n))
			} else if tables[dep] {
				o.Dependencies = append(o.Dependencies, repairID("table", n, n))
			}
		}
		m.repairs.appendObject(o)
	}
}

func (m *Migrator) planSQLServerViews(ctx context.Context, selected []string, infos map[string]*source.TableDDLInfo) (map[string]*sqlServerViewPlan, error) {
	if m.repairs != nil && m.repairs.sqlServerViewPlans != nil {
		plans := make(map[string]*sqlServerViewPlan)
		for name, saved := range m.repairs.sqlServerViewPlans {
			if selected == nil || slices.Contains(selected, name) {
				p := *saved
				plans[name] = &p
			}
		}
		return plans, nil
	}
	divisionPrecision := 4
	if r, ok := m.reader.(interface {
		SQLServerViewPrecision(context.Context) (int, error)
	}); ok {
		var err error
		divisionPrecision, err = r.SQLServerViewPrecision(ctx)
		if err != nil {
			return nil, fmt.Errorf("读取 MySQL 视图数值精度: %w", err)
		}
	}
	views, e := m.reader.GetViews(ctx)
	if e != nil {
		return nil, e
	}
	if infos == nil {
		infos = map[string]*source.TableDDLInfo{}
	}
	for _, v := range views {
		infos[v.ViewName] = &source.TableDDLInfo{TableName: v.ViewName, Columns: v.Columns}
	}
	src := m.sqlServerSourceSchema()
	if s, ok := m.reader.(interface{ SourceSchema() string }); ok {
		src = s.SourceSchema()
	}
	allTables, e := m.migrationTables(ctx)
	if e != nil {
		return nil, e
	}
	if m.partitionState != nil {
		allTables = append(allTables, m.partitionState.all...)
	}
	convert := func(def string) (string, []string, error) {
		if m.isOraclePGSQLServer() {
			return sqlserverview.ConvertOraclePostgres(def, m.reader.DBType(), src, m.cfg.TargetSchema, nil, m.objName, infos)
		}
		return sqlserverview.Convert(def, src, m.cfg.TargetSchema, m.cfg.StripViewSchemas, m.objName, infos, divisionPrecision)
	}
	plans := map[string]*sqlServerViewPlan{}
	for _, v := range views {
		if selected != nil && !slices.Contains(selected, v.ViewName) {
			continue
		}
		if m.sqlServerObjectExcluded("view", "", v.ViewName) {
			continue
		}
		raw := v.Definition
		_, deps, _ := convert(raw)
		var metadataErr error
		for _, dep := range deps {
			if infos[dep] == nil && slices.Contains(allTables, dep) {
				info, err := m.reader.GetTableDDLInfo(ctx, dep)
				if err == nil {
					infos[dep] = info
				} else if m.isOraclePGSQLServer() && metadataErr == nil {
					metadataErr = fmt.Errorf("读取依赖表 %s: %w", dep, err)
				}
			}
		}
		def, deps, err := convert(raw)
		if err != nil && m.reader.DBType() == "mysql" && strings.TrimSpace(raw) != "" {
			def, err = raw, nil
			deps, _ = migrationViewDependencies(raw, m.reader.DBType())
		}
		if metadataErr != nil {
			err = metadataErr
		}
		if v.Unsupported != "" {
			err = fmt.Errorf("%s", v.Unsupported)
		}
		if err != nil {
			def = ""
		}
		original := v.ViewName
		v.Columns = slices.Clone(v.Columns)
		for i := range v.Columns {
			v.Columns[i].Name = m.objName(v.Columns[i].Name)
		}
		v.ViewName = m.objName(v.ViewName)
		v.Definition = def
		plans[original] = &sqlServerViewPlan{view: v, sourceDDL: raw, deps: deps, err: err}
	}
	return plans, nil
}

func (m *Migrator) sqlServerViews(ctx context.Context, selected []string, category *CategoryReport, failedTables map[string]bool, infos map[string]*source.TableDDLInfo) {
	if e := m.sqlServerOptions(); e != nil {
		sqlServerResult(category, "迁移准备", "", e)
		return
	}
	if m.isOraclePGSQLServer() {
		if e := m.prepareSQLServerSource(ctx).versionError; e != nil {
			sqlServerResult(category, "迁移准备", "", e)
			return
		}
	}
	inspector, ok := m.writer.(sqlServerInspector)
	if !ok {
		sqlServerResult(category, "迁移准备", "", fmt.Errorf("缺少 SQL Server 预检能力"))
		return
	}
	plans, e := m.planSQLServerViews(ctx, selected, infos)
	if e != nil {
		m.stopMigrationTask(ctx, e)
		recordMetadataFailure(category, e)
		return
	}
	names := make([]string, 0, len(plans))
	for _, n := range sortedSQLServerViewNames(plans) {
		p := plans[n]
		names = append(names, p.view.ViewName)
		if p.err == nil {
			var cols []string
			for _, c := range p.view.Columns {
				cols = append(cols, c.Name)
			}
			p.err = inspector.CheckNames(ctx, cols)
			if p.err != nil && m.isOraclePGSQLServer() {
				p.view.Definition = ""
			}
		}
	}
	if e = inspector.CheckNames(ctx, names); e != nil {
		var invalid *target.SQLServerNameError
		if !errors.As(e, &invalid) {
			m.stopMigrationTask(ctx, e)
			sqlServerResult(category, "视图名称预检", "", e)
			return
		}
		for _, p := range plans {
			if slices.Contains(invalid.Names, p.view.ViewName) {
				p.err = e
				p.view.Definition = ""
			}
		}
	}
	if selected != nil {
		for _, n := range selected {
			if plans[n] == nil && !m.sqlServerObjectExcluded("view", "", n) {
				sqlServerResult(category, n, "", fmt.Errorf("源视图不存在"))
			}
		}
	}
	pending := sortedSQLServerViewNames(plans)
	done := map[string]bool{}
	bad := map[string]bool{}
	for len(pending) > 0 {
		progress := false
		next := []string{}
		for _, n := range pending {
			p := plans[n]
			stage := "preflight"
			wait := false
			if p.err == nil {
				for _, dep := range p.deps {
					if failedTables[dep] || bad[dep] || m.isOraclePGSQLServer() && m.migrationTableBlocked(dep) {
						p.err = fmt.Errorf("依赖对象 %s 迁移失败", dep)
						stage = "dependency"
						break
					}
					if plans[dep] != nil && !done[dep] {
						wait = true
					}
				}
			}
			if wait && p.err == nil {
				next = append(next, n)
				continue
			}
			var ss []dialect.Statement
			if p.view.Definition != "" {
				ss = m.writer.Dialect().ViewStatements(m.cfg.TargetSchema, p.view)
			}
			if p.err == nil {
				p.err = m.repairViewDependencies(n, p.deps)
			}
			if p.err == nil {
				stage = "execute"
				p.err = m.repairView(ctx, p.view)
			} else {
				cause := p.err
				p.err = m.captureRepairCall(ctx, repair.Object{Kind: "view", Name: p.view.ViewName, SourceName: n, TargetName: p.view.ViewName, SourceDDL: p.sourceDDL}, ss, func(context.Context) error { return sqlServerDDLNotExecuted{cause} })
			}
			sqlServerResult(category, p.view.ViewName, dialect.JoinSQL(ss), p.err)
			if p.err != nil {
				item := &category.Items[len(category.Items)-1]
				item.SourceName, item.SourceDDL, item.Stage = n, p.sourceDDL, stage
				item.TargetName, item.TargetSchema = p.view.ViewName, m.cfg.TargetSchema
				if m.stopMigrationTask(ctx, p.err) {
					return
				}
			}
			done[n] = true
			bad[n] = p.err != nil
			progress = true
		}
		if !progress {
			for _, n := range next {
				sqlServerResult(category, m.objName(n), "", fmt.Errorf("视图存在循环依赖或依赖无法完成"))
				item := &category.Items[len(category.Items)-1]
				item.SourceName, item.SourceDDL, item.Stage = n, plans[n].sourceDDL, "dependency"
				item.TargetName, item.TargetSchema = m.objName(n), m.cfg.TargetSchema
			}
			break
		}
		pending = next
	}
}

func sortedSQLServerViewNames(plans map[string]*sqlServerViewPlan) []string {
	names := make([]string, 0, len(plans))
	for name := range plans {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Existing foreign keys remain enabled during append. Parents must commit
// before children; cycles are reported without disabling user constraints.
func sqlServerDataOrder(tables []string, fks []source.FKInfo) (ordered, blocked []string) {
	remaining := map[string]bool{}
	for _, t := range tables {
		remaining[t] = true
	}
	for len(remaining) > 0 {
		progress := false
		for _, t := range tables {
			if !remaining[t] {
				continue
			}
			ready := true
			for _, fk := range fks {
				if fk.TableName == t && remaining[fk.RefTable] {
					ready = false
					break
				}
			}
			if ready {
				ordered = append(ordered, t)
				delete(remaining, t)
				progress = true
			}
		}
		if !progress {
			break
		}
	}
	for _, t := range tables {
		if remaining[t] {
			blocked = append(blocked, t)
		}
	}
	return
}
