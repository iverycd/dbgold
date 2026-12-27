package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/validation"
)

// RepairManifest is an additive report extension. Original category results stay immutable.
type RepairManifest struct {
	Version int             `json:"version"`
	Config  Config          `json:"config"`
	Objects []repair.Object `json:"objects"`
}
type repairRecorder struct {
	preparedViews      map[string]preparedViewCandidate
	sourceViews        []source.ViewInfo
	viewsRead          bool
	sqlServerViewPlans map[string]*sqlServerViewPlan
	oracleViewPlans    map[string]oracleViewPlan
	mu                 sync.Mutex
	objects            []repair.Object
	objectIndex        map[string]int
	indexedObjectCount int
	sinkErr            error
	saveDuration       time.Duration
	fullSaves          int
	objectSaves        int
	objectWrites       int
	saveFailures       int
}

func repairID(kind, table, name string) string { return repair.Hash([]string{kind, table, name})[:32] }
func unitsFor(stmts []dialect.Statement) []repair.Unit {
	units := make([]repair.Unit, 0, len(stmts))
	for i, s := range stmts {
		if strings.TrimSpace(s.SQL) == "" {
			continue
		}
		destructive := destructiveRepairUnit(s.SQL)
		units = append(units, repair.Unit{ID: fmt.Sprintf("step-%d", i+1), SQL: s.SQL, OriginalSQL: s.SQL, Status: "pending", Selected: !destructive, Destructive: destructive})
	}
	return units
}
func destructiveRepairUnit(s string) bool {
	t := strings.ToUpper(strings.TrimSpace(s))
	return strings.HasPrefix(t, "DROP ") || strings.HasPrefix(t, "TRUNCATE ") || strings.HasPrefix(t, "DELETE ") || strings.Contains(t, "DROP TABLE")
}
func (m *Migrator) manifestLocked() RepairManifest {
	cfg := m.cfg
	cfg.RepairSink = nil
	cfg.RepairObjectSink = nil
	return RepairManifest{Version: 1, Config: cfg, Objects: slices.Clone(m.repairs.objects)}
}
func (m *Migrator) flushRepairsLocked() error {
	if m.cfg.RepairSink == nil {
		return nil
	}
	started := time.Now()
	err := m.cfg.RepairSink(m.manifestLocked())
	m.repairs.saveDuration += time.Since(started)
	if err != nil {
		return m.recordRepairSaveErrorLocked(err)
	}
	m.repairs.fullSaves++
	m.repairs.objectWrites += len(m.repairs.objects)
	return nil
}

// Full checkpoints bind the configuration and complete object list. Progress
// updates only persist the changed object; legacy callers retain full snapshots.
func (m *Migrator) flushRepairObjectLocked(o repair.Object) error {
	if m.cfg.RepairObjectSink == nil {
		return m.flushRepairsLocked()
	}
	started := time.Now()
	err := m.cfg.RepairObjectSink(o)
	m.repairs.saveDuration += time.Since(started)
	if err != nil {
		return m.recordRepairSaveErrorLocked(err)
	}
	m.repairs.objectSaves++
	m.repairs.objectWrites++
	return nil
}

func (m *Migrator) recordRepairSaveErrorLocked(err error) error {
	err = migrationTaskFailure{fmt.Errorf("保存迁移对象执行记录失败: %w", err)}
	if m.repairs.sinkErr == nil {
		m.repairs.sinkErr = err
	}
	m.repairs.saveFailures++
	return err
}

func (m *Migrator) beginRepair(ctx context.Context) {
	m.gaussPreparing = true
	defer func() { m.gaussPreparing = false }()
	m.repairs = &repairRecorder{}
	started := time.Now()
	defer func() {
		if m.log != nil {
			if ctx.Err() != nil {
				m.log.Warnf("修复清单准备已取消，耗时 %s", time.Since(started).Round(time.Millisecond))
			} else if m.repairs.sinkErr != nil {
				m.log.Errorf("修复清单准备失败: %v，耗时 %s", m.repairs.sinkErr, time.Since(started).Round(time.Millisecond))
			} else {
				m.log.Infof("修复清单准备：%d 个对象，耗时 %s", len(m.repairs.objects), time.Since(started).Round(time.Millisecond))
			}
		}
	}()
	cancelled := func() bool {
		if err := ctx.Err(); err != nil {
			if !m.isOracleDameng() {
				m.repairs.sinkErr = err
			}
			return true
		}
		return false
	}
	if cancelled() {
		return
	}
	if m.cfg.RepairObjectSink != nil && m.cfg.RepairSink == nil {
		m.repairs.sinkErr = fmt.Errorf("单对象修复记录保存需要配置完整清单保存回调")
		return
	}
	if m.isCrossOracle() && len(m.cfg.ViewNames) > 0 {
		m.recordOracleViewManifest(ctx, m.cfg.ViewNames)
		if cancelled() {
			return
		}
		m.repairs.rebuildObjectIndex()
		m.repairs.mu.Lock()
		defer m.repairs.mu.Unlock()
		_ = m.flushRepairsLocked()
		return
	}
	if m.isOraclePGSQLServer() && len(m.cfg.ViewNames) > 0 {
		m.recordSQLServerViewManifest(ctx, m.cfg.ViewNames, nil)
		if cancelled() {
			return
		}
		m.repairs.rebuildObjectIndex()
		m.repairs.mu.Lock()
		defer m.repairs.mu.Unlock()
		_ = m.flushRepairsLocked()
		return
	}
	finishStage := startRepairPreparationStage(m.log, "读取迁移表列表")
	tables, err := m.migrationTables(ctx)
	if err != nil {
		if m.stopOracleDamengTask(ctx, err) {
			return
		}
		// Incremental writes cannot establish the initial inventory/binding.
		// Retry with a fresh Run instead of executing after an incomplete plan.
		m.repairs.sinkErr = fmt.Errorf("准备迁移修复清单失败（读取源表列表）: %w", err)
		return
	}
	scopedMetadata := m.scopedCommentReader() != nil || m.collectsScopedIndexes()
	if m.cfg.objectMode() && len(m.cfg.TableNames) > 0 {
		// The migration table list has already removed physical partitions
		// and roots that failed preflight. Never reintroduce them by name.
		var available map[string]bool
		if scopedMetadata {
			available = make(map[string]bool, len(tables))
			for _, t := range tables {
				available[t] = true
			}
		}
		tables = nil
		seen := map[string]bool{}
		for _, t := range m.cfg.TableNames {
			if scopedMetadata && !available[t] {
				continue
			}
			if !seen[t] && (!(m.isOscarDameng() || m.isSQLServerMySQL()) || m.partitionState == nil || !m.partitionState.blocked[t]) {
				tables = append(tables, t)
				seen[t] = true
			}
		}
	} else {
		tables = FilterTables(tables, m.cfg.Mode, m.cfg.Filter)
	}
	finishStage()
	if cancelled() {
		return
	}
	excludedTables := map[string]bool{}
	for _, excluded := range m.cfg.ExcludedObjects {
		if excluded.Kind == "table" {
			excludedTables[excluded.Name] = true
		}
	}
	participating := make([]string, 0, len(tables))
	for _, table := range tables {
		if !excludedTables[table] {
			participating = append(participating, table)
		}
	}
	m.log.Infof("正在读取表结构，共 %d 张表…", len(participating))
	progress := newRepairMetadataProgress(m.log, time.Now)
	var prewarmed map[string]sourceTableDDLResult
	// Preserve the source definitions used to check the foreign key scope or
	// scaled character declarations before any destructive target operations.
	if m.oracleMySQL == nil && !m.isXuguMigration() && !m.scalesOracleCharColumns() {
		prewarmed, err = m.prewarmSourceTableDDL(ctx, participating, progress)
	}
	if err != nil {
		if m.stopOracleDamengTask(ctx, err) {
			return
		}
		m.repairs.sinkErr = err
		return
	}
	if prewarmed == nil && len(participating) == 0 {
		progress(0, 0)
	}
	oraclePrepareErrors := map[string]error{}
	if m.isOracleDameng() && !m.cfg.objectMode() && len(m.cfg.ViewNames) == 0 {
		m.dmBlocked = map[string]bool{}
		opt := dialect.TypeOpt{CharInLength: m.cfg.CharInLength, UseNvarchar2: m.cfg.UseNvarchar2}
		for _, table := range participating {
			plan, e := m.planDamengTable(ctx, table)
			if e == nil {
				e = prepareOracleDamengWriter(ctx, m.writer, []*source.TableDDLInfo{plan.target}, opt)
			}
			if e == nil && m.cfg.Content != "data_only" {
				e = validateOracleDamengDefaults(ctx, m.writer, []*source.TableDDLInfo{plan.target}, opt)
			}
			if e != nil {
				if m.stopOracleDamengTask(ctx, e) {
					return
				}
				oraclePrepareErrors[table] = e
			}
		}
	}
	selected := map[string]bool{}
	metadataReady := map[string]bool{}
	add := func(o repair.Object, ss []dialect.Statement) {
		o.ID = repairID(o.Kind, o.Table, o.TargetName)
		o.Schema = m.cfg.TargetSchema
		o.Status = "pending"
		o.RequiresReview = true
		o.Units = unitsFor(ss)
		o.DDL = dialect.JoinSQL(ss)
		if o.Dependencies == nil {
			o.Dependencies = []string{}
		}
		if o.Kind != "table" && o.Table != "" && !(m.isMySQLDameng() && o.Kind == "trigger") {
			o.Dependencies = append(o.Dependencies, repairID("table", o.Table, o.Table))
		}
		m.repairs.appendObject(o)
	}
	var objectSpatialCaps *target.PGSpatialCapabilities
	var objectSpatialErr error
	objectSpatialRead := false
	scaleOracleChars := m.scalesOracleCharColumns()
	for i, t := range participating {
		if cancelled() {
			return
		}
		selected[t] = true
		var info *source.TableDDLInfo
		var e error
		if prewarmed != nil {
			result := prewarmed[t]
			info, e = result.info, result.err
		} else {
			info, e = m.sourceTableDDLInfo(ctx, t)
			progress(i+1, len(participating))
		}
		if cancelled() {
			return
		}
		o := repair.Object{Kind: "table", Name: t, SourceName: t, SourceTable: t, Table: m.objName(t), TargetName: m.objName(t), ColumnMapping: map[string]string{}, DataStatus: "pending"}
		if m.cfg.Content == "schema_only" || m.cfg.objectMode() || len(m.cfg.ViewNames) > 0 {
			o.DataStatus = "not_required"
		}
		var ss []dialect.Statement
		if e == nil {
			info, e = m.sqlServerTable(ctx, info)
		}
		if e == nil && info != nil {
			o.SourceColumns = slices.Clone(info.Columns)
			if m.isMySQLXugu() {
				info, e = m.mySQLXuguTargetTable(ctx, info)
			}
		}
		if e == nil && info != nil {
			if m.writer.DBType() == "dameng" {
				_, _ = m.planDamengTable(ctx, t)
			}
			if d, ok := m.writer.Dialect().(*dialect.SQLServerDialect); ok {
				// Nullable keys need the same filtered UNIQUE DDL in the initial manifest.
				d.Tables[o.Table] = m.sqlServerTargetTable(info)
			}
			if m.partitionState != nil {
				if t := m.partitionState.tables[t]; t != nil {
					o.PartitionPlan = t.Plan
				}
			}
			o.Columns = slices.Clone(info.Columns)
			spatialOpt := m.cfg.columnTypeOptions()
			if m.cfg.objectMode() && m.isMySQLPGSpatial() && hasMySQLSpatialColumns(info) {
				if !objectSpatialRead {
					objectSpatialRead = true
					if checker, ok := m.writer.(mysqlPGSpatialWriter); ok {
						objectSpatialCaps, objectSpatialErr = checker.InspectMySQLPGSpatial(ctx)
					} else {
						objectSpatialErr = fmt.Errorf("目标 %s 未实现空间能力检查", m.writer.DBType())
					}
				}
				if objectSpatialErr != nil {
					e = objectSpatialErr
				} else if objectSpatialCaps != nil {
					spatialOpt.SpatialSchema = objectSpatialCaps.Schema
				}
			}
			if m.isMySQLPGSpatial() && hasMySQLSpatialColumns(info) && !m.cfg.objectMode() && len(m.cfg.ViewNames) == 0 {
				var spatialErr error
				if m.cfg.Content == "data_only" {
					var caps *target.PGSpatialCapabilities
					caps, spatialErr = m.prepareMySQLPGSpatial(ctx)
					if spatialErr == nil {
						spatialOpt.SpatialSchema = caps.Schema
					}
				} else {
					spatialOpt, spatialErr = m.mysqlPGSpatialTypeOptions(ctx, info, spatialOpt)
				}
				if spatialErr != nil {
					e = spatialErr
				}
			}
			if m.oracleMySQLSchemaMode() {
				plan, planErr := m.planOracleMySQLTable(ctx, t, info)
				if planErr != nil {
					e = planErr
				} else {
					o.Columns = cloneSourceTableDDLInfo(&source.TableDDLInfo{Columns: plan.Columns}).Columns
				}
			}
			sqlServerMySQLSchema := m.isSQLServerMySQL() && !m.cfg.objectMode() && m.cfg.Content != "data_only" && len(m.cfg.ViewNames) == 0
			if sqlServerMySQLSchema {
				plan, planErr := m.sqlServerMySQLTablePlan(info, spatialOpt)
				if planErr != nil {
					e = planErr
				} else {
					o.Columns = plan.Columns
				}
			}
			for i, c := range info.Columns {
				n := m.targetColumn(t, c.Name)
				o.ColumnMapping[c.Name] = n
				o.Columns[i].Name = n
				if !m.oracleMySQLSchemaMode() && !sqlServerMySQLSchema {
					o.Columns[i].DataType = m.writer.Dialect().MapType(c, m.reader.DBType(), spatialOpt)
					if scaleOracleChars {
						if length, scaled := dialect.ScaledOracleCharLength(c, spatialOpt); scaled {
							o.Columns[i].Length = length
							o.Columns[i].FormattedType = o.Columns[i].DataType
						}
					}
					if _, spatial := source.MySQLSpatialSubtype(c.DataType); spatial && m.isMySQLPGSpatial() {
						o.Columns[i].FormattedType = o.Columns[i].DataType
						o.Columns[i].DataType = "geometry"
						o.Columns[i].TypeSchema = spatialOpt.SpatialSchema
					}
				}
				if m.isOracleDameng() && strings.HasPrefix(o.Columns[i].DataType, "SYSGEO2.") {
					o.Columns[i].TypeSchema = "SYSGEO2"
				}
			}
			if prepareErr := oraclePrepareErrors[t]; prepareErr != nil {
				e = fmt.Errorf("目标能力检查: %w", prepareErr)
			} else if e == nil && !m.cfg.objectMode() && m.cfg.Content != "data_only" && len(m.cfg.ViewNames) == 0 {
				ss, _, e = m.buildCreateTableDDL(ctx, t)
			}
		}
		o.GaussDBDistribution = slices.Clone(m.gaussTableKeys[t])
		if m.oracleMySQL != nil && m.oracleMySQL.blocked[t] != nil {
			e, o.DiagnosticOnly = m.oracleMySQL.blocked[t], true
		}
		if e != nil {
			if m.stopOracleDamengTask(ctx, e) {
				return
			}
			o.Error = e.Error()
			if m.isOscarDameng() {
				o.SourceDDL = m.oscarSourceTableDDL(ctx, t)
			}
			if m.isOracleDameng() {
				if m.dmBlocked == nil {
					m.dmBlocked = map[string]bool{}
				}
				m.dmBlocked[t] = true
			}
		} else if (scopedMetadata || m.calibrateOracleGaussSequences()) && !m.migrationTableBlocked(t) && !m.dmBlocked[t] {
			metadataReady[t] = true
		}
		add(o, ss)
	}
	if cancelled() {
		return
	}
	want := func(kind string) bool {
		if len(m.cfg.ViewNames) > 0 {
			return kind == "views"
		}
		if m.cfg.Content == "data_only" {
			return (m.isOracleDameng() || m.isOraclePGSQLServer() || m.isOscarDameng()) && kind == "sequences"
		}
		return !m.cfg.objectMode() || slices.Contains(m.cfg.Objects, kind)
	}
	addIndex := func(v source.IndexInfo) {
		if !selected[v.TableName] {
			return
		}
		if m.isSQLServerMySQL() && v.Unsupported != "" {
			return // Reported as a manual adaptation, never as a replayable key.
		}
		// The table's CREATE statement is the execution unit for IDENTITY keys.
		if m.mySQLXuguTableCoversIndex(ctx, v) {
			return
		}
		src, originalName := v.TableName, v.IndexName
		v = m.targetPostIndex(ctx, v)
		if ctx.Err() != nil {
			return
		}
		kind := "index"
		if v.IsPrimary {
			kind = "primary_key"
		}
		name := dialect.IndexName(m.writer.Dialect(), v)
		var ss []dialect.Statement
		if d, ok := m.writer.Dialect().(*dialect.SQLServerDialect); ok && m.isOraclePGSQLServer() && v.Unsupported == "" {
			if err := d.ValidateIndex(v); err != nil {
				v.Unsupported = err.Error()
			}
		}
		if v.Unsupported == "" && !(m.isMySQLGaussDB() && !m.cfg.objectMode() && m.cfg.Content != "data_only" && (v.IsPrimary || v.IsUnique)) {
			ss = m.writer.Dialect().IndexStatements(m.cfg.TargetSchema, v)
		}
		add(repair.Object{Kind: kind, Name: name, Table: v.TableName, SourceTable: src, SourceName: originalName, TargetName: name, Index: &v, Error: v.Unsupported}, ss)
	}
	if want("primary_keys") {
		finishStage = startRepairPreparationStage(m.log, "收集主键")
		if values, e := m.sourcePrimaryKeys(ctx); e == nil {
			for _, v := range values {
				v.IsPrimary = true
				addIndex(v)
			}
		} else {
			if m.stopOracleDamengTask(ctx, e) {
				return
			}
			m.log.Warnf("收集主键失败: %v", e)
		}
		finishStage()
		if cancelled() {
			return
		}
	}
	if want("indexes") {
		finishStage = startRepairPreparationStage(m.log, "收集索引")
		if values, e := m.sourceIndexesForTables(ctx, selected, metadataReady); e == nil {
			for _, v := range values {
				addIndex(v)
			}
		} else {
			if m.stopOracleDamengTask(ctx, e) {
				return
			}
			m.log.Warnf("收集索引失败: %v", e)
		}
		finishStage()
		if cancelled() {
			return
		}
	}
	if want("sequences") && m.isCrossOracle() {
		values, e := m.reader.GetSequences(ctx)
		if e != nil {
			if m.stopMigrationTask(ctx, e) {
				return
			}
			add(repair.Object{Kind: "sequence", Name: "序列元数据", TargetName: "序列元数据", Error: e.Error()}, nil)
		}
		for _, raw := range values {
			if raw.Native == nil {
				continue
			}
			relevant := len(raw.Native.Bindings) == 0 && m.cfg.Mode != "include" && len(m.cfg.TableNames) == 0
			for _, b := range raw.Native.Bindings {
				relevant = relevant || selected[b.TableName] && b.Schema == raw.Native.Schema
			}
			if !relevant || m.crossExcluded("sequence", raw.TableName, raw.Native.Name) {
				continue
			}
			v := bindCrossOracleEvidence(ctx, m.crossOracleSequence(raw, selected))
			name := v.Native.Name
			var deps []string
			for _, b := range v.Native.Bindings {
				deps = append(deps, repairID("table", b.TableName, b.TableName))
			}
			ss := m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, v, "")
			add(repair.Object{Kind: "sequence", Name: name, SourceName: raw.Native.Name, SourceTable: raw.TableName, TargetName: name, Table: v.TableName, Sequence: &v, Dependencies: deps, Error: v.Unsupported}, ss)
		}
	} else if want("sequences") && m.isOraclePGSQLServer() {
		values := m.sqlServerPlannedSequences(ctx, func(t string) bool { return selected[t] })
		if err := m.checkSQLServerSequenceNames(ctx, values); err != nil {
			m.stopMigrationTask(ctx, err)
			for i := range values {
				if values[i].Native != nil && values[i].Unsupported == "" {
					values[i].Unsupported = fmt.Sprintf("核验目标序列名称: %v", err)
				}
			}
		}
		for _, v := range values {
			name := m.sqlServerSequenceObjectName(v)
			var statements []dialect.Statement
			var dependencies []string
			if v.Unsupported == "" {
				statements = m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, v, "")
			}
			if v.Native != nil {
				for _, b := range v.Native.Bindings {
					dependencies = append(dependencies, repairID("table", b.TableName, b.TableName))
				}
			}
			add(repair.Object{Kind: "sequence", Name: name, Table: v.TableName, TargetName: name, Sequence: &v, Error: v.Unsupported, Dependencies: dependencies}, statements)
		}
	} else if want("sequences") && !m.isXuguMigration() && !m.isPGMySQL() {
		finishStage = startRepairPreparationStage(m.log, "收集序列")
		if values, e := m.migrationSequences(ctx, selected, metadataReady); e == nil {
			scoped := m.selectedSequences(values, selected)
			if m.isOracleDameng() {
				// The inventory retains blocked bindings for later recovery. Only
				// healthy bindings participate in source MAX/MIN observations.
				scoped = source.FilterNativeSequences(values, selected)
			}
			for _, v := range scoped {
				src := v.TableName
				if m.isSQLServerMySQL() {
					v = m.sqlServerMySQLSequenceForRun(ctx, v)
					if v.Unsupported != "" || m.cfg.objectMode() {
						// Existing targets are inventoried by captureSequenceCall
						// only once an actual AUTO_INCREMENT binding is confirmed.
						continue
					}
				}
				active := m.selectedSequences([]source.SequenceInfo{v}, selected)
				if len(active) > 0 {
					prepared := m.prepareSourceSequence(ctx, active[0])
					if ctx.Err() != nil {
						return
					}
					if v.Native != nil && prepared.Native != nil {
						native := *prepared.Native
						native.Bindings = slices.Clone(v.Native.Bindings)
						prepared.Native = &native
					}
					v = prepared
				}
				v = m.targetSequence(v)
				name := dialect.SequenceName(m.writer.Dialect(), v)
				owner := ""
				if m.cfg.ChangeOwner {
					owner = m.cfg.TargetSchema
				}
				var ss []dialect.Statement
				if len(active) > 0 && v.Unsupported == "" && m.cfg.Content != "data_only" && !m.isOscarDameng() {
					ss = m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, v, owner)
				}
				var dependencies []string
				if v.Native != nil {
					for _, b := range v.Native.Bindings {
						dependencies = append(dependencies, repairID("table", b.TableName, b.TableName))
					}
				}
				add(repair.Object{Kind: "sequence", Name: name, Table: v.TableName, SourceTable: src, TargetName: name, Sequence: &v, Error: v.Unsupported, Dependencies: dependencies}, ss)
			}
		} else {
			if m.stopOracleDamengTask(ctx, e) {
				return
			}
			m.log.Warnf("收集序列失败: %v", e)
		}
		finishStage()
		if cancelled() {
			return
		}
	}
	if want("foreign_keys") && (m.cfg.Mode != "include" || m.cfg.objectMode() || m.isSQLServerMySQL() || m.isSQLServerDameng() || m.isOracleDameng() || m.isOracle() || m.isSQLServer() || m.isPGMySQL() || m.oracleMySQL != nil || m.isOscarMySQL() || m.isOscarDameng()) {
		finishStage = startRepairPreparationStage(m.log, "收集外键")
		if values, e := m.sourceForeignKeys(ctx); e == nil {
			for _, v := range values {
				if !selected[v.TableName] {
					continue
				}
				if m.oracleMySQL != nil && !m.oracleMySQLForeignKeyInScope(v) {
					continue
				}
				if m.isSQLServerMySQL() && (v.Unsupported != "" || m.cfg.Mode == "exclude" && !selected[v.RefTable]) {
					continue
				}
				v = m.scopeSQLServerForeignKey(v)
				if m.isOscarDameng() {
					v = m.checkOscarDamengForeignKey(v)
				}
				src, ref, originalName := v.TableName, v.RefTable, v.ConstraintName
				if m.isOraclePGSQLServer() && !selected[ref] && v.Unsupported == "" {
					v.Unsupported = fmt.Sprintf("引用表 %s 未纳入迁移范围", ref)
				}
				v.TableName = m.objName(src)
				v.RefTable = m.objName(ref)
				v.ConstraintName = m.objName(v.ConstraintName)
				v.Columns = slices.Clone(v.Columns)
				v.RefColumns = slices.Clone(v.RefColumns)
				for i, c := range v.Columns {
					v.Columns[i] = m.targetColumn(src, c)
				}
				for i, c := range v.RefColumns {
					v.RefColumns[i] = m.targetColumn(ref, c)
				}
				o := repair.Object{Kind: "foreign_key", Name: v.ConstraintName, Table: v.TableName, SourceTable: src, SourceName: originalName, TargetName: v.ConstraintName, ForeignKey: &v, Dependencies: []string{repairID("table", v.RefTable, v.RefTable)}}
				if m.isSQLServerMySQL() && !selected[ref] {
					o.Dependencies = nil // The referenced target table is outside this job.
				}
				if (m.isOscarMySQL() || m.isOraclePGSQLServer() || m.isOscarDameng() || m.reader.DBType() == "sqlserver") && v.Unsupported != "" {
					o.Error = v.Unsupported
					o.DiagnosticOnly = m.isOscarDameng() || m.reader.DBType() == "sqlserver"
					add(o, nil)
					continue
				}
				add(o, m.migrationForeignKeyStatements(v))
			}
		} else {
			if m.stopOracleDamengTask(ctx, e) {
				return
			}
			m.log.Warnf("收集外键失败: %v", e)
		}
		finishStage()
		if cancelled() {
			return
		}
	}
	if want("comments") {
		finishStage = startRepairPreparationStage(m.log, "收集注释")
		if values, e := m.sourceComments(ctx, participating, metadataReady); e == nil {
			for _, v := range values {
				if !selected[v.TableName] || m.isSQLServerMySQL() && sqlServerMySQLCommentIssue(v) != "" {
					continue
				}
				src := v.TableName
				v = m.targetComment(v)
				name := v.TableName
				if v.ColumnName != "" {
					name += "." + v.ColumnName
				}
				ss := m.writer.Dialect().CommentStatements(m.cfg.TargetSchema, v)
				if len(ss) > 0 || m.writer.DBType() == "mysql" {
					add(repair.Object{Kind: "comment", Name: name, Table: v.TableName, SourceTable: src, TargetName: name, Comment: &v}, ss)
				}
			}
		} else {
			if m.stopOracleDamengTask(ctx, e) {
				return
			}
			m.log.Warnf("收集注释失败: %v", e)
		}
		finishStage()
		if cancelled() {
			return
		}
	}
	if want("views") && m.isOracle() {
		m.recordOracleViewManifest(ctx, m.cfg.ViewNames)
	} else if want("views") && m.isSQLServer() {
		m.recordSQLServerViewManifest(ctx, m.cfg.ViewNames, selected)
	} else if want("views") && !m.isPGMySQL() && (!m.isSQLServerMySQL() || len(m.cfg.ViewNames) > 0) {
		finishStage = startRepairPreparationStage(m.log, "收集视图")
		values, viewErr := m.readViews(ctx)
		if viewErr != nil {
			if m.stopOracleDamengTask(ctx, viewErr) {
				return
			}
			m.log.Warnf("收集视图失败: %v", viewErr)
		}
		for _, v := range values {
			src := v.ViewName
			if len(m.cfg.ViewNames) > 0 && !slices.Contains(m.cfg.ViewNames, src) {
				continue
			}
			o, statements := m.viewRepairCandidate(ctx, v)
			add(o, statements)
		}
		finishStage()
		if cancelled() {
			return
		}
	}
	if m.mysqlPGTriggerRequested() {
		for _, prepared := range m.mysqlPGTriggers {
			o := m.triggerRepairObject(prepared)
			var ss []dialect.Statement
			if prepared.err == nil {
				ss = triggerStatements(prepared.plan)
			}
			add(o, ss)
		}
	}
	if m.mysqlDMTriggerRequested() {
		for _, prepared := range m.mysqlDMTriggers {
			o := m.mysqlDMTriggerRepairObject(prepared)
			var ss []dialect.Statement
			if prepared.err == nil {
				ss = mysqlDMTriggerStatements(prepared.plan)
			}
			add(o, ss)
		}
	}
	// Administrative attributes are separate recoverable work even when their
	// parent failed before the original migration reached these operations.
	for _, parent := range slices.Clone(m.repairs.objects) {
		if m.cfg.ChangeOwner && m.cfg.TargetSchema != "" && m.writer.Dialect().Caps().SupportsChangeOwner && (parent.Kind == "table" || parent.Kind == "view" || parent.Kind == "sequence") {
			kind := strings.ToUpper(parent.Kind)
			o := repair.Object{Kind: "owner", Name: parent.TargetName, Table: parent.TargetName, SourceTable: parent.SourceTable, TargetName: kind + ":" + parent.TargetName}
			add(o, m.repairOwnerStatements(kind, parent.TargetName, m.cfg.TargetSchema))
			m.repairs.objects[len(m.repairs.objects)-1].Dependencies = []string{parent.ID}
		}
		if parent.Kind == "primary_key" && parent.Index != nil && m.cfg.Distributed && m.writer.Dialect().Caps().SupportsDistribute && !m.isMySQLGaussDB() {
			add(repair.Object{Kind: "distribution", Name: parent.Table, Table: parent.Table, SourceTable: parent.SourceTable, TargetName: parent.Table, Dependencies: []string{parent.ID}}, m.repairDistributeStatements(parent.Table, parent.Index.Columns))
		}
	}
	linkRepairForeignKeys(m.repairs.objects)
	// Remove explicitly excluded objects without creating fictitious failed work.
	kept := m.repairs.objects[:0]
	for _, o := range m.repairs.objects {
		excluded := false
		for _, e := range m.cfg.ExcludedObjects {
			if e.Kind == o.Kind && (e.Name == o.SourceName || e.Name == o.Name) && (e.Table == "" || e.Table == o.SourceTable) {
				excluded = true
			}
		}
		if !excluded {
			kept = append(kept, o)
		}
	}
	m.repairs.objects = kept
	m.repairs.rebuildObjectIndex()
	// Keep the mapping used to generate each structured object; later manual column
	// changes can regenerate its draft without guessing replacements in SQL text.
	attachRepairColumnMappings(m.repairs.objects)
	if cancelled() {
		return
	}
	finishStage = startRepairPreparationStage(m.log, "保存迁移对象清单")
	m.repairs.mu.Lock()
	defer m.repairs.mu.Unlock()
	if err := m.flushRepairsLocked(); err == nil {
		finishStage()
	}
}

// captureRepairCall keeps the original writer behavior; its observer sees physical units,
// including PL/SQL blocks and rolled-back transaction statements.
func (m *Migrator) captureRepairCall(ctx context.Context, o repair.Object, ss []dialect.Statement, fn func(context.Context) error) (callErr error) {
	defer func() {
		cause := callErr
		if m.repairs != nil {
			m.repairs.mu.Lock()
			err := m.repairs.sinkErr
			m.repairs.mu.Unlock()
			cause = errors.Join(cause, err)
		}
		m.stopMigrationTask(ctx, cause)
	}()
	if m.repairs == nil {
		return fn(ctx)
	}
	r := m.repairs
	r.mu.Lock()
	if r.sinkErr != nil {
		e := r.sinkErr
		r.mu.Unlock()
		return e
	}
	o.ID = repairID(o.Kind, o.Table, o.TargetName)
	idx := r.objectPosition(o.ID)
	if idx < 0 {
		o.Schema = m.cfg.TargetSchema
		o.Dependencies = []string{}
		if o.Table != "" && o.Kind != "table" {
			o.Dependencies = append(o.Dependencies, repairID("table", o.Table, o.Table))
		}
		idx = r.appendObject(o)
	}
	old := &r.objects[idx]
	if len(o.GaussDBDistribution) > 0 {
		old.GaussDBDistribution = slices.Clone(o.GaussDBDistribution)
	}
	if o.PartitionPlan != nil {
		old.PartitionPlan = o.PartitionPlan
	}
	old.Units = unitsFor(ss)
	old.DDL = dialect.JoinSQL(ss)
	old.Status = "running"
	old.RequiresReview = false
	if o.Index != nil {
		old.Index = o.Index
	}
	if o.Sequence != nil {
		old.Sequence = o.Sequence
	}
	if o.ForeignKey != nil {
		old.ForeignKey = o.ForeignKey
	}
	if o.Comment != nil {
		old.Comment = o.Comment
	}
	if o.MySQLPGTrigger != nil {
		old.MySQLPGTrigger = o.MySQLPGTrigger
	}
	if o.MySQLDamengTrigger != nil {
		old.MySQLDamengTrigger = o.MySQLDamengTrigger
	}
	// A single MySQL -> Dameng COMMENT has no transaction or post-execution
	// statements. Persist the object and its SQL unit together at each boundary,
	// retaining a durable running record before the writer can issue SQL.
	compactComment := m.cfg.CaptureRepair && m.cfg.RepairObjectSink != nil && m.isMySQLDameng() && o.Kind == "comment" && len(old.Units) == 1
	compactStarted := compactComment
	commentEvents := 0
	if compactComment {
		old.Units[0].Status = "running"
	}
	if err := m.flushRepairObjectLocked(*old); err != nil {
		old.Status = "failed"
		old.Error = err.Error()
		if compactComment {
			old.Units[0].Status = "pending" // No writer was called.
		}
		r.mu.Unlock()
		return err
	}
	r.mu.Unlock()
	observed := map[int]bool{}
	ctx = repair.WithObserver(ctx, func(e repair.Event) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if e.Status == "running" && r.sinkErr != nil {
			return r.sinkErr
		}
		item := &r.objects[idx]
		deferSave := false
		if compactComment {
			matches := e.SQL == item.Units[0].SQL
			switch {
			case commentEvents == 0 && matches && e.Status == "running":
				commentEvents = 1
				deferSave = true // The initial snapshot already contains this state.
			case commentEvents == 1 && matches && (e.Status == "succeeded" || e.Status == "failed" || e.Status == "unknown"):
				commentEvents = 2
				deferSave = true // Save the SQL result with the final object status.
			default:
				if commentEvents == 0 {
					// No planned SQL has started. Let the ordinary observer handle
					// the actual event, including a different physical statement.
					item.Units[0].Status = "pending"
				}
				compactComment = false
			}
		}
		unit := -1
		for i, u := range item.Units {
			if u.SQL == e.SQL && ((e.Status == "reused" && u.Status == "pending") || (e.Status == "running" && !observed[i]) || (e.Status != "running" && u.Status == "running")) {
				unit = i
				if e.Status == "running" {
					observed[i] = true
				}
				// A transactional statement failure belongs to the most recently
				// started occurrence. Commit/rollback events drain in execution order.
				if e.Status != "failed" {
					break
				}
			}
		}
		// A newly created sequence may need a higher START WITH after reading
		// target data. Replace its pending display unit before the observed SQL
		// runs, rather than recording two successful CREATE statements.
		if unit < 0 && e.Status == "running" && m.isOracleDameng() && item.Kind == "sequence" && item.Sequence != nil && item.Sequence.Native != nil {
			prefix := "CREATE SEQUENCE " + m.writer.Dialect().QualifyTable(item.Schema, item.Sequence.Native.Name) + " START WITH "
			if strings.HasPrefix(e.SQL, prefix) {
				for i, u := range item.Units {
					if u.Status == "pending" && !observed[i] && strings.HasPrefix(u.SQL, prefix) {
						unit = i
						item.Units[i].SQL, item.Units[i].OriginalSQL = e.SQL, e.SQL
						if start, _, ok := strings.Cut(strings.TrimPrefix(e.SQL, prefix), " INCREMENT BY "); ok {
							sequence := *item.Sequence
							sequence.StartValueText = start
							item.Sequence = &sequence
						}
						var sql []string
						for _, step := range item.Units {
							sql = append(sql, step.SQL)
						}
						item.DDL = strings.Join(sql, ";\n")
						break
					}
				}
			}
		}
		if unit < 0 {
			unit = len(item.Units)
			item.Units = append(item.Units, repair.Unit{ID: fmt.Sprintf("step-%d", unit+1), SQL: e.SQL, OriginalSQL: e.SQL, Destructive: destructiveRepairUnit(e.SQL)})
		}
		if e.Status == "running" {
			observed[unit] = true
		}
		item.Units[unit].Status = e.Status
		if e.Status == "reused" {
			item.Units[unit].Status = "succeeded"
			if m.log != nil {
				statement, _, _ := strings.Cut(e.SQL, "\n")
				m.log.Infof("已核验并复用目标对象：%s", statement)
			}
		}
		item.Units[unit].Error = e.Error
		item.Units[unit].DriverError = e.DriverError
		item.Units[unit].Selected = item.Units[unit].Status != "succeeded" && !item.Units[unit].Destructive
		if deferSave {
			return nil
		}
		return m.flushRepairObjectLocked(*item)
	})
	err := fn(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil && r.sinkErr != nil {
		err = r.sinkErr
	}
	item := &r.objects[idx]
	if compactStarted && compactComment && commentEvents == 0 {
		// Keep the existing contract for writers that do not emit observations:
		// a nil result completes pending units; an error leaves them unknown.
		item.Units[0].Status = "pending"
	}
	if compactStarted && !compactComment && !observed[0] && item.Units[0].Status == "pending" {
		// An unexpected physical statement is not evidence that the planned
		// COMMENT ran. Keep it recoverable instead of completing it implicitly.
		item.Units[0].Status = "unknown"
	}
	if compactStarted && err == nil {
		for _, unit := range item.Units {
			if unit.Status == "failed" || unit.Status == "rolled_back" {
				// An observed failure cannot become success even if a writer
				// accidentally discards its execution error.
				err = fmt.Errorf("注释 SQL 执行未成功（%s）: %s", unit.Status, unit.Error)
				break
			}
		}
	}
	item.Status = "succeeded"
	item.Error = ""
	item.OriginalDriverError = nil
	if err != nil {
		item.Status = "failed"
		item.Error = err.Error()
		item.OriginalDriverError = failure.DriverDiagnostic(err)
	}
	var indexPreflight dialect.SQLServerIndexPreflightError
	var sqlServerPreflight sqlServerDDLNotExecuted
	knownPreflight := errors.As(err, &indexPreflight) || errors.As(err, &sqlServerPreflight) || target.IsOracleDamengSequencePreflight(err) || target.IsMySQLPGTriggerPreflight(err) || target.IsMySQLDamengTriggerPreflight(err) || target.IsGaussDBIndexPreflight(err)
	if err != nil && item.Sequence != nil && item.Sequence.OracleGauss != nil && item.Sequence.Unsupported == "" {
		// A rejected calibration plan has issued no writes. A failed binding
		// check after all SQL succeeded still needs a retryable verification.
		knownPreflight = true
		if len(item.Units) > 0 && item.AllUnitsSucceeded() {
			item.Units = append(item.Units, repair.Unit{
				ID: "verify", SQL: target.OracleGaussSequenceRetrySQL, OriginalSQL: target.OracleGaussSequenceRetrySQL,
				Status: "failed", Error: err.Error(), DriverError: item.OriginalDriverError,
			})
		}
	}
	for i := range item.Units {
		u := &item.Units[i]
		if u.Status == "running" {
			u.Status = "unknown"
		}
		if err == nil && u.Status == "pending" {
			u.Status = "succeeded"
		}
		if err != nil && u.Status == "pending" && len(observed) == 0 && !knownPreflight {
			u.Status = "unknown"
		}
		u.Selected = u.Status != "succeeded" && !u.Destructive
		if u.Status == "unknown" {
			item.Status = "unknown"
		}
		if item.OriginalDriverError == nil && (u.Status == "failed" || u.Status == "unknown") {
			item.OriginalDriverError = u.DriverError
		}
	}
	if compactStarted && item.Status == "unknown" && err == nil {
		err = fmt.Errorf("注释 SQL 执行结果未确认")
		item.Error = err.Error()
	}
	if e := m.flushRepairObjectLocked(*item); e != nil {
		return errors.Join(err, e)
	}
	return err
}
func (m *Migrator) repairTable(ctx context.Context, t string, ss []dialect.Statement) error {
	defer MetricsFromContext(ctx).table(t)()
	if err := m.recheckPartitionSource(ctx, t); err != nil {
		return err
	}
	o := repair.Object{Kind: "table", Name: t, SourceName: t, SourceTable: t, Table: m.objName(t), TargetName: m.objName(t)}
	o.GaussDBDistribution = slices.Clone(m.gaussTableKeys[t])
	if m.partitionState != nil {
		if p := m.partitionState.tables[t]; p != nil {
			o.PartitionPlan = p.Plan
		}
	}
	return m.captureRepairCall(ctx, o, ss, func(c context.Context) error {
		err := m.createPartitionTable(c, t, ss)
		if err == nil && m.partitionState != nil {
			if p := m.partitionState.tables[t]; p != nil {
				p.schemaExecuted = true
			}
		}
		return err
	})
}
func (m *Migrator) repairIndex(ctx context.Context, v source.IndexInfo) (err error) {
	defer func() {
		if s := m.oracleMySQL; s != nil {
			key := m.oracleMySQLTargetKey(v.TableName)
			if err != nil {
				s.keyFailed[key] = true
			} else if v.IsPrimary || v.IsUnique {
				if s.createdKeys[key] == nil {
					s.createdKeys[key] = map[string]bool{}
				}
				s.createdKeys[key][repair.Hash(v.Columns)] = true
			}
		}
	}()
	k := "index"
	if v.IsPrimary {
		k = "primary_key"
	}
	n := dialect.IndexName(m.writer.Dialect(), v)
	o := repair.Object{Kind: k, Name: n, Table: v.TableName, TargetName: n, Index: &v}
	if v.Unsupported != "" {
		return m.captureRepairCall(ctx, o, nil, func(context.Context) error { return fmt.Errorf("%s", v.Unsupported) })
	}
	return m.captureRepairCall(ctx, o, m.writer.Dialect().IndexStatements(m.cfg.TargetSchema, v), func(c context.Context) error {
		return m.describeOracleMySQLIndexError(v, m.writer.CreateIndex(c, v))
	})
}
func (m *Migrator) repairSequence(ctx context.Context, v source.SequenceInfo, owner string) error {
	if v.Unsupported != "" {
		return m.captureSequenceCall(ctx, v, nil, func(context.Context) error { return fmt.Errorf("%s", v.Unsupported) })
	}
	if m.isOscarMySQL() {
		w := m.writer.(oscarMySQLWriter)
		ss, start, prepareErr := w.PrepareOscarMySQLAutoIncrement(ctx, v)
		return m.captureSequenceCall(ctx, v, ss, func(c context.Context) error {
			if prepareErr != nil {
				return prepareErr
			}
			return w.ExecuteOscarMySQLAutoIncrement(c, v, ss, start)
		})
	}
	if m.isOscarDameng() {
		return m.captureSequenceCall(ctx, v, nil, func(c context.Context) error {
			return m.writer.CreateSequence(c, v, owner)
		})
	}
	if v.OracleMySQL != nil && m.writer.DBType() == "mysql" {
		w, ok := m.writer.(oracleMySQLAutoWriter)
		if !ok {
			return fmt.Errorf("目标 Writer 缺少自增校准能力")
		}
		ss, start, prepareErr := w.PrepareOracleMySQLAutoIncrement(ctx, v)
		if prepareErr != nil {
			ss = m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, v, owner)
		}
		err := m.captureSequenceCall(ctx, v, ss, func(c context.Context) error {
			if prepareErr != nil {
				return prepareErr
			}
			return w.ExecuteOracleMySQLAutoIncrement(c, v, ss, start)
		})
		m.recordOracleMySQLCalibration(v, start, err)
		return err
	}
	return m.captureSequenceCall(ctx, v, m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, v, owner), func(c context.Context) error { return m.writer.CreateSequence(c, v, owner) })
}

// Execution can omit a failed table's binding of a shared sequence. Preserve
// its original inventory and pending trigger units so recovery can add that
// binding without replaying the already successful sequence/healthy triggers.
func (m *Migrator) captureSequenceCall(ctx context.Context, v source.SequenceInfo, ss []dialect.Statement, fn func(context.Context) error) error {
	name := dialect.SequenceName(m.writer.Dialect(), v)
	if m.isOraclePGSQLServer() {
		name = m.sqlServerSequenceObjectName(v)
	}
	o := repair.Object{Kind: "sequence", Name: name, Table: v.TableName, TargetName: name, Sequence: &v}
	var original *source.SequenceInfo
	var originalUnits []repair.Unit
	if m.isOracleDameng() && v.Native != nil && m.repairs != nil {
		m.repairs.mu.Lock()
		for _, item := range m.repairs.objects {
			if item.ID == repairID(o.Kind, o.Table, o.TargetName) && item.Sequence != nil && item.Sequence.Native != nil {
				copy := *item.Sequence
				native := *copy.Native
				native.Bindings = slices.Clone(native.Bindings)
				copy.Native = &native
				original, originalUnits = &copy, slices.Clone(item.Units)
				break
			}
		}
		m.repairs.mu.Unlock()
	}
	err := m.captureRepairCall(ctx, o, ss, fn)
	if original == nil || len(original.Native.Bindings) <= len(v.Native.Bindings) {
		return err
	}
	m.repairs.mu.Lock()
	defer m.repairs.mu.Unlock()
	for i := range m.repairs.objects {
		item := &m.repairs.objects[i]
		if item.ID != repairID(o.Kind, o.Table, o.TargetName) {
			continue
		}
		metadata := v
		if item.Sequence != nil {
			metadata = *item.Sequence
		}
		native := *v.Native
		native.Bindings = original.Native.Bindings
		metadata.Native = &native
		item.Sequence = &metadata
		for _, unit := range originalUnits {
			found := false
			for _, executed := range item.Units {
				found = found || executed.SQL == unit.SQL
			}
			if !found {
				unit.Status, unit.Error, unit.Selected = "blocked", "关联表迁移失败，未执行此序列绑定", true
				item.Units = append(item.Units, unit)
			}
		}
		if err == nil {
			item.Status, item.Error, item.RequiresReview = "blocked", "部分序列绑定依赖迁移失败的表；健康表绑定已处理", true
		}
		if saveErr := m.flushRepairObjectLocked(*item); saveErr != nil && err == nil {
			return saveErr
		}
		break
	}
	return err
}
func (m *Migrator) repairFK(ctx context.Context, v source.FKInfo) error {
	return m.captureRepairCall(ctx, repair.Object{Kind: "foreign_key", Name: v.ConstraintName, Table: v.TableName, TargetName: v.ConstraintName, ForeignKey: &v}, m.migrationForeignKeyStatements(v), func(c context.Context) error { return m.writer.CreateForeignKey(c, v) })
}
func (m *Migrator) repairComment(ctx context.Context, v source.CommentInfo) error {
	ss, err := m.prepareComment(ctx, v)
	return m.repairPreparedComment(ctx, v, ss, err)
}
func (m *Migrator) repairView(ctx context.Context, v source.ViewInfo) error {
	return m.captureRepairCall(ctx, repair.Object{Kind: "view", Name: v.ViewName, TargetName: v.ViewName}, m.writer.Dialect().ViewStatements(m.cfg.TargetSchema, v), func(c context.Context) error { return m.writer.CreateView(c, v) })
}
func (m *Migrator) repairViewDependencies(name string, dependencies []string) error {
	if m.repairs == nil {
		return nil
	}
	m.repairs.mu.Lock()
	defer m.repairs.mu.Unlock()
	if m.repairs.sinkErr != nil {
		return m.repairs.sinkErr
	}
	for i := range m.repairs.objects {
		o := &m.repairs.objects[i]
		if o.Kind != "view" || o.TargetName != m.objName(name) {
			continue
		}
		changed := false
		for _, dep := range dependencies {
			for _, candidate := range m.repairs.objects {
				if (candidate.Kind == "table" || candidate.Kind == "view") && candidate.TargetName == m.objName(dep) && !slices.Contains(o.Dependencies, candidate.ID) {
					o.Dependencies = append(o.Dependencies, candidate.ID)
					changed = true
				}
			}
		}
		if changed {
			return m.flushRepairObjectLocked(*o)
		}
	}
	return nil
}
func (m *Migrator) repairOwner(ctx context.Context, kind, name, owner string) error {
	ss := m.repairOwnerStatements(kind, name, owner)
	return m.captureRepairCall(ctx, repair.Object{Kind: "owner", Name: name, Table: name, TargetName: kind + ":" + name}, ss, func(c context.Context) error { return m.writer.ChangeOwner(c, kind, name, owner) })
}
func (m *Migrator) repairOwnerStatements(kind, name, owner string) []dialect.Statement {
	return []dialect.Statement{{SQL: fmt.Sprintf("ALTER %s %s OWNER TO %s", kind, m.writer.Dialect().QualifyTable(m.cfg.TargetSchema, name), m.writer.Dialect().QuoteIdent(owner))}}
}
func (m *Migrator) repairDistributeStatements(t string, cols []string) []dialect.Statement {
	return []dialect.Statement{{SQL: fmt.Sprintf("ALTER TABLE %s DISTRIBUTE BY hash (%s);", m.writer.Dialect().QualifyTable(m.cfg.TargetSchema, t), strings.Join(cols, ", "))}}
}
func (m *Migrator) repairDistribute(ctx context.Context, t string, cols []string) error {
	return m.captureRepairCall(ctx, repair.Object{Kind: "distribution", Name: t, Table: t, TargetName: t}, m.repairDistributeStatements(t, cols), func(c context.Context) error { return m.writer.AlterDistribute(c, t, cols) })
}
func (m *Migrator) plannedRepairObject(v PlannedObject) repair.Object {
	table := m.objName(v.Object.Table)
	if v.Object.Kind == "table" {
		table = m.objName(v.Object.Name)
	}
	name := m.objName(v.Object.Name)
	return repair.Object{Kind: v.Object.Kind, Name: name, Table: table, TargetName: name, SourceName: v.Object.Name, SourceTable: v.Object.Table}
}

// The initial inventory precedes numeric inference and sequence planning.
func (m *Migrator) recordPGMySQLTablePlan(plan *PGMySQLPreflight) error {
	r := m.repairs
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	sequences := make(map[ObjectRef]source.SequenceInfo)
	for _, table := range plan.tables {
		name := m.objName(table.Info.TableName)
		if pos := r.objectPosition(repairID("table", name, name)); pos >= 0 {
			o := &r.objects[pos]
			for i, c := range table.Info.Columns {
				if c.PGMySQLNumericType == "" || i >= len(o.Columns) || o.Columns[i].Name != o.ColumnMapping[c.Name] {
					continue
				}
				typ, err := typemap.PGToMySQLChecked(c)
				if err == nil && o.Columns[i].DataType != typ {
					o.Columns[i].DataType, o.Columns[i].FormattedType = typ, typ
					o.Columns[i].Precision, o.Columns[i].Scale = c.Precision, c.Scale
					changed = true
				}
			}
		}
		for _, seq := range table.Sequences {
			info := seq.SequenceInfo
			info.TableName, info.ColumnName = m.objName(info.TableName), m.objName(info.ColumnName)
			sequences[ObjectRef{Kind: "sequence", Table: seq.TableName, Name: seq.Name}] = info
		}
	}
	for _, planned := range plan.Objects {
		if planned.Stage != "sequence" {
			continue
		}
		o := m.plannedRepairObject(planned)
		o.ID = repairID(o.Kind, o.Table, o.TargetName)
		if r.objectPosition(o.ID) >= 0 {
			continue
		}
		o.Schema, o.Status, o.RequiresReview = m.cfg.TargetSchema, "pending", true
		o.DDL, o.Units = dialect.JoinSQL(planned.Statements), unitsFor(planned.Statements)
		o.Dependencies = []string{repairID("table", o.Table, o.Table)}
		if seq, ok := sequences[planned.Object]; ok {
			o.Sequence = &seq
		}
		r.appendObject(o)
		changed = true
	}
	if changed {
		return m.flushRepairsLocked()
	}
	return nil
}

func (m *Migrator) repairPlanned(ctx context.Context, v PlannedObject, sequence *source.SequenceInfo) error {
	o := m.plannedRepairObject(v)
	o.Sequence = sequence
	if v.Object.Kind == "table" {
		if err := m.recheckPartitionSource(ctx, v.Object.Name); err != nil {
			return err
		}
		o.SourceTable = v.Object.Name
		if m.partitionState != nil {
			if p := m.partitionState.tables[v.Object.Name]; p != nil {
				o.PartitionPlan = p.Plan
			}
		}
	}
	return m.captureRepairCall(ctx, o, v.Statements, func(c context.Context) error {
		var err error
		if o.Kind == "table" {
			err = m.createPartitionTable(c, o.SourceTable, v.Statements)
		} else {
			err = m.writer.CreateTable(c, v.Statements)
		}
		if err == nil && o.Kind == "table" && m.partitionState != nil {
			if p := m.partitionState.tables[o.SourceTable]; p != nil {
				p.schemaExecuted = true
			}
		}
		return err
	})
}

func (m *Migrator) finishRepair(_ context.Context, report *MigrationReport) {
	if report.NativeSchema != nil {
		m.finishDamengNativeRepair(report)
		return
	}
	if m.repairs == nil {
		return
	}
	r := m.repairs
	r.mu.Lock()
	defer r.mu.Unlock()
	// Preserve every executable PG plan entry, including ones after an early return.
	if report.Preflight != nil {
		for _, p := range report.Preflight.Objects {
			if p.Stage == "drop_dependency" {
				continue
			}
			table := m.objName(p.Object.Table)
			if p.Object.Kind == "table" {
				table = m.objName(p.Object.Name)
			}
			id := repairID(p.Object.Kind, table, m.objName(p.Object.Name))
			if r.objectPosition(id) < 0 {
				r.appendObject(repair.Object{ID: id, Kind: p.Object.Kind, Name: p.Object.Name, SourceName: p.Object.Name, SourceTable: p.Object.Table, Table: table, TargetName: m.objName(p.Object.Name), Schema: m.cfg.TargetSchema, DDL: dialect.JoinSQL(p.Statements), Units: unitsFor(p.Statements), Status: "pending", RequiresReview: true, Dependencies: []string{}})
			}
		}
		// PG → MySQL may embed keys and comments into CREATE TABLE. Preserve
		// their success without offering a duplicate ALTER on a later continuation.
		if !m.cfg.objectMode() && m.cfg.Content != "data_only" && len(m.cfg.ViewNames) == 0 {
			created := make(map[string]bool)
			pending := make(map[string][]int)
			for i := range r.objects {
				o := &r.objects[i]
				if o.Kind == "table" && o.Status == "succeeded" {
					created[o.Table] = true
				}
				if o.Status == "pending" && (o.Kind == "comment" || o.Index != nil) {
					pending[o.Table] = append(pending[o.Table], i)
				}
			}
			deferred := report.Preflight.deferredIndexes()
			for _, t := range report.Preflight.tables {
				table := m.objName(t.Info.TableName)
				if !created[table] || len(pending[table]) == 0 {
					continue
				}
				inline := make(map[string]bool, len(t.Indexes))
				for _, idx := range t.Indexes {
					inline[m.objName(idx.IndexName)] = !deferred[idxRef(idx)]
				}
				for _, i := range pending[table] {
					o := &r.objects[i]
					if o.Kind != "comment" && !inline[o.Index.IndexName] {
						continue
					}
					o.Status, o.RequiresReview = "succeeded", false
					for j := range o.Units {
						o.Units[j].Status, o.Units[j].Selected = "succeeded", false
					}
				}
			}
		}
	}
	states := map[string]string{}
	for _, o := range r.objects {
		states[o.ID] = o.Status
	}
	for i := range r.objects {
		o := &r.objects[i]
		if o.Kind == "table" {
			if o.DataStatus != "not_required" {
				o.DataStatus = "pending"
				for _, f := range report.Data.Items {
					if f.Name == o.SourceName || f.Name == o.TargetName {
						o.DataStatus = "failed"
					}
				}
				for _, rc := range report.RowCounts {
					if rc.Table == o.SourceName || rc.Table == o.TargetName {
						if rc.Match && o.DataStatus != "failed" {
							o.DataStatus = "succeeded"
						} else {
							o.DataStatus = "failed"
						}
					}
				}
				if reason := repairDataVerificationFailure(*report, *o); reason != "" {
					o.DataStatus = "failed"
					if o.Error != "" {
						o.Error += "\n"
					}
					o.Error += "数据核验未通过: " + reason
				}
			}
			if !o.PGFamily && o.NativeMySQL == nil && len(o.Units) == 0 && (m.cfg.Content == "data_only" || m.cfg.objectMode()) {
				o.Status = "unknown"
			}
		}
		if o.Status == "pending" {
			for _, dep := range o.Dependencies {
				if s, ok := states[dep]; ok && s != "succeeded" {
					o.Status = "blocked"
					break
				}
			}
		}
	}
	// Attach original preparation/metadata failures that had no execution call.
	for _, legacy := range LegacyRepairObjects(*report, m.cfg.TargetSchema) {
		if legacy.Kind == "data" {
			for _, t := range r.objects {
				if t.Kind == "table" && (legacy.Name == t.SourceName || legacy.Name == t.TargetName) {
					legacy.SourceName = t.SourceName
					legacy.SourceTable = t.SourceTable
					legacy.Table = t.Table
					legacy.TargetName = t.TargetName
					legacy.SourceColumns = t.SourceColumns
					legacy.Columns = t.Columns
					legacy.ColumnMapping = t.ColumnMapping
					if t.PGFamily {
						legacy.PGFamily = true
						legacy.PartitionPlan = t.PartitionPlan
					}
					legacy.Legacy = false
					legacy.RequiresReview = false
					legacy.DataStatus = "failed"
					legacy.Dependencies = []string{t.ID}
					if t.NativeMySQL != nil {
						legacy.NativeMySQL = t.NativeMySQL
						legacy.SourceDDL = t.SourceDDL
						legacy.Schema = t.Schema
						legacy.PartitionPlan = t.PartitionPlan
						legacy.DiagnosticOnly = t.DiagnosticOnly
						legacy.NativeMySQLFingerprint = legacy.NativeMySQLDigest()
					}
					break
				}
			}
		}

		match := -1
		for i := range r.objects {
			o := &r.objects[i]
			if o.Kind != legacy.Kind || legacy.Table != "" && legacy.Table != o.SourceTable && legacy.Table != o.Table {
				continue
			}
			if o.Name == legacy.Name || o.SourceName == legacy.Name || o.TargetName == legacy.Name || o.DDL == legacy.DDL && legacy.DDL != "" {
				// Older reports omit the table. Keep an ambiguous failure separate
				// instead of assigning it to the first same-named index.
				if match >= 0 {
					match = -1
					break
				}
				match = i
			}
		}
		if match < 0 {
			r.appendObject(legacy)
		} else {
			o := &r.objects[match]
			if legacy.SourceDDL != "" {
				o.SourceDDL = legacy.SourceDDL
			}
			if !o.PGFamily && o.NativeMySQL == nil && legacy.Status != "blocked" && o.MySQLPGTrigger == nil && o.MySQLDamengTrigger == nil {
				o.DiagnosticOnly = legacy.DiagnosticOnly
			}
			if o.Status == "pending" || o.Status == "blocked" {
				o.Status = legacy.Status
				o.Error = legacy.Error
			}
			if o.OriginalDriverError == nil {
				o.OriginalDriverError = legacy.OriginalDriverError
			}
			if legacy.SuggestedDDL != "" {
				o.SuggestedDDL = legacy.SuggestedDDL
			}
		}
	}
	m.reconcileMigrationFailures(r.objects)
	for i := range r.objects {
		if s := m.oracleMySQL; s != nil && r.objects[i].Kind == "table" && s.blocked[r.objects[i].SourceName] != nil {
			r.objects[i].DiagnosticOnly = true
			r.objects[i].Status = "blocked"
		}
		r.objects[i].OriginalStatus = r.objects[i].Status
		r.objects[i].OriginalError = r.objects[i].Error
	}
	// A later successful checkpoint must not hide a failed synchronous save,
	// including owner/distribution calls whose callers only emit a warning.
	saveErr := m.flushRepairsLocked()
	if saveErr == nil {
		saveErr = r.sinkErr
	}
	if saveErr != nil {
		report.Data.Failed++
		report.Data.Total++
		report.Data.Items = append(report.Data.Items, ObjectResult{Name: "修复记录持久化", Error: saveErr.Error()})
	}
	manifest := m.manifestLocked()
	report.RepairManifest = &manifest
	if m.log != nil {
		m.log.Infof("修复记录保存：耗时 %s，全量检查点 %d 次，单对象保存 %d 次，对象写入 %d 条，保存失败 %d 次", r.saveDuration.Round(time.Millisecond), r.fullSaves, r.objectSaves, r.objectWrites, r.saveFailures)
	}
}

// A matching row count cannot supersede failed or incomplete structural/content
// checks. Keep the table DDL status so data recovery can still be requested.
func repairDataVerificationFailure(report MigrationReport, object repair.Object) string {
	sourceName, targetName := object.SourceTable, object.Table
	if sourceName == "" {
		sourceName = object.SourceName
	}
	if targetName == "" {
		targetName = object.TargetName
	}
	plan := object.PartitionPlan
	if report.PartitionMigration != nil {
		for _, table := range report.PartitionMigration.Tables {
			if table.SourceTable != sourceName || table.TargetTable != targetName {
				continue
			}
			if table.Plan != nil {
				plan = table.Plan
			}
			if table.Status != "succeeded" && table.Status != "ordinary" {
				return fmt.Sprintf("分区迁移状态 %s: %s", table.Status, table.Error)
			}
		}
	}
	if report.DataValidation == nil {
		return ""
	}
	expected := map[[2]string]bool{{sourceName, targetName}: false}
	if plan != nil {
		for _, mapping := range plan.Mapping {
			key := [2]string{sourceName + " PARTITION " + partition.LeafKey(mapping.SourceSchema, mapping.SourceName), targetName + " PARTITION " + partition.LeafKey(mapping.TargetSchema, mapping.TargetName)}
			expected[key] = false
		}
	}
	for _, table := range report.DataValidation.Tables {
		key := [2]string{table.SourceTable, table.TargetTable}
		if _, belongs := expected[key]; !belongs {
			continue
		}
		expected[key] = true
		if table.Status != validation.StatusPassed {
			return fmt.Sprintf("%s 内容校验状态 %s: %s", table.SourceTable, table.Status, table.Error)
		}
	}
	var missing []string
	for key, found := range expected {
		if !found {
			missing = append(missing, key[0])
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Sprintf("%s 缺少已完成的内容校验结果", missing[0])
	}
	return ""
}

func LegacyRepairObjects(report MigrationReport, schema string) []repair.Object {
	categories := []struct {
		kind string
		cat  CategoryReport
	}{{"table", report.Tables}, {"data", report.Data}, {"primary_key", report.PrimaryKeys}, {"view", report.Views}, {"index", report.Indexes}, {"foreign_key", report.Constraints}, {"sequence", report.Sequences}, {"comment", report.Comments}}
	if report.TriggerMigrationEnabled {
		categories = append(categories, struct {
			kind string
			cat  CategoryReport
		}{"trigger", report.Triggers})
	}
	result := []repair.Object{}
	for _, c := range categories {
		for i, item := range c.cat.Items {
			if item.Error == "" {
				continue
			}
			o := repair.Object{ID: repair.Hash([]any{c.kind, i, item.Name, item.DDL, item.Error})[:32], Kind: c.kind, Name: item.Name, SourceName: item.Name, TargetName: item.Name, Schema: schema, DDL: item.DDL, SuggestedDDL: item.SuggestedDDL, Error: item.Error, Status: "failed", Legacy: true, OriginalStatus: "failed", OriginalError: item.Error, RequiresReview: true, Dependencies: []string{}, Units: []repair.Unit{}}
			o.OriginalDriverError = item.DriverError
			o.PGFamily = report.PGFamilyPreflight != nil
			if item.ObjectKind != "" && (report.PGOraclePreflight != nil || report.PGFamilyPreflight != nil) {
				o.Kind = item.ObjectKind
			}
			o.SourceDDL = item.SourceDDL
			o.DiagnosticOnly = repairDiagnostic(item)
			if c.kind == "trigger" {
				// Procedural SQL without the original structured conversion plan
				// never establishes authority for a retry.
				o.DiagnosticOnly = true
			}
			if item.Stage == "dependency" {
				o.Status, o.OriginalStatus = "blocked", "blocked"
				o.DiagnosticOnly = false
			}
			if item.Table != "" {
				o.Table, o.SourceTable = item.Table, item.Table
				o.ID = repair.Hash([]any{c.kind, i, item.Table, item.Name, item.DDL, item.Error})[:32]
			}
			if c.kind == "trigger" || c.kind == "view" {
				if item.SourceName != "" {
					o.SourceName = item.SourceName
				}
				if item.TargetName != "" {
					o.TargetName = item.TargetName
				}
				if item.TargetTable != "" {
					o.Table = item.TargetTable
				}
				if item.TargetSchema != "" {
					o.Schema = item.TargetSchema
				}
			}
			if c.kind == "table" || c.kind == "data" {
				o.Table = item.Name
				o.SourceTable = item.Name
				o.DataStatus = "unknown"
			}
			// Only import a trivially single SQL unit. Complex legacy text must be explicitly arranged.
			trimmed := strings.TrimSuffix(strings.TrimSpace(item.DDL), ";")
			if !o.PGFamily && trimmed != "" && !strings.Contains(trimmed, ";") && !destructiveRepairUnit(trimmed) {
				o.Units = unitsFor([]dialect.Statement{{SQL: trimmed}})
				o.Units[0].Status = "failed"
			}
			result = append(result, o)
		}
	}
	return result
}
