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
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

// PartitionPreflight is additive: Ready means every selected table passed;
// CanStart permits independent tables to run after table-local failures.
type PartitionPreflight struct {
	Ready      bool                    `json:"ready"`
	CanStart   bool                    `json:"can_start"`
	SourceType string                  `json:"source_type"`
	TargetType string                  `json:"target_type"`
	Issues     []CompatibilityIssue    `json:"issues"`
	Tables     []*PartitionTableResult `json:"tables"`
	FatalError string                  `json:"fatal_error,omitempty"`
}

type PartitionTableResult struct {
	// Standalone callers without a persistence callback receive the details in memory.
	SkippedDetails        []GBase8aSkippedRow `json:"-"`
	SkippedRows           int64               `json:"skipped_rows,omitempty"`
	SkippedByPartition    map[string]int64    `json:"skipped_by_partition,omitempty"`
	SkippedSamples        []GBase8aSkippedRow `json:"skipped_samples,omitempty"`
	SkipDetailsIncomplete bool                `json:"skip_details_incomplete,omitempty"`

	ReadStrategy        string   `json:"read_strategy,omitempty"`
	CommittedRows       int64    `json:"committed_rows,omitempty"`
	AppendBaseline      int64    `json:"append_baseline,omitempty"`
	TriggerDefiners     []string `json:"trigger_definers,omitempty"`
	sourceDefinition    string
	mysqlEmptyRisk      map[string]error // original column names, immutable once preflight finishes
	committed           int64
	failedPage          int
	schemaExecuted      bool
	dataExecuted        bool
	baselineCountFailed bool
	rowCheck            *partitionRowCheck
	SourceTable         string                `json:"source_table"`
	TargetTable         string                `json:"target_table"`
	Status              string                `json:"status"`
	Error               string                `json:"error,omitempty"`
	Source              *source.PartitionSpec `json:"source,omitempty"`
	Plan                *partition.Plan       `json:"plan,omitempty"`
	SourceRows          map[string]int64      `json:"source_rows,omitempty"`
	TargetRows          map[string]int64      `json:"target_rows,omitempty"`
	Baseline            map[string]int64      `json:"baseline,omitempty"`
}

type partitionRowCheck struct {
	count    TableRowCount
	readErr  error
	mismatch string
}

type partitionRunState struct {
	mu                    sync.Mutex
	preflight             *PartitionPreflight
	all                   []string
	roots                 map[string]string
	tables                map[string]*PartitionTableResult
	blocked               map[string]bool
	profile               partition.Profile
	hasPartitions         bool
	sqlServerNamesChecked bool
	pgSnapshot            *source.PGSnapshot
	pgXuguTables          map[string]*source.PGTable
	pgXuguOrder           []string
	mySQLProfile          target.MySQLProfile
	pgBaseLoaded          bool
	pgBaseError           error
}

func partitionSourceProduct(r source.Reader) string {
	if profiled, ok := r.(interface{ PGProfile() source.PGProfile }); ok {
		if name := profiled.PGProfile().Product; name != "" {
			return name
		}
	}
	return r.DBType()
}

// Metadata snapshots intentionally expose only the established Reader contract.
// Optional partition I/O must reach the original reader while metadata used by
// the migration continues to come from the validated snapshot.
func partitionSourceReader(r source.Reader) source.Reader {
	for {
		switch snapshot := r.(type) {
		case *sqlServerDamengSnapshot:
			r = snapshot.Reader
		case interface{ UnderlyingReader() source.Reader }:
			r = snapshot.UnderlyingReader()
		default:
			return r
		}
	}
}

const partitionBatchSize = 200

type PartitionCheckProgress struct {
	Stage   string `json:"stage"`
	Batch   int    `json:"batch"`
	Batches int    `json:"batches"`
	Checked int    `json:"checked"`
	Total   int    `json:"total"`
}

// PreflightPartitions is read-only and may check source values when the target
// domain is narrower. Run builds a new plan from current database state.
func (m *Migrator) PreflightPartitions(ctx context.Context) *PartitionPreflight {
	return m.PreflightPartitionsWithProgress(ctx, nil)
}

func (m *Migrator) PreflightPartitionsWithProgress(ctx context.Context, progress func(PartitionCheckProgress)) *PartitionPreflight {
	if m.isGBase8a() {
		return m.planGBase8a(ctx, progress).preview
	}
	originalReader := m.reader
	defer func() { m.reader = originalReader }()
	if m.isNativeMySQL() || m.isPGXugu() || m.isSQLServerMySQL() || m.scalesOracleCharColumns() || m.checksMySQLEmptyText() {
		m.resetViewMigrationState()
		m.xuguRebuild = nil
	}
	m.sqlServerSource = nil
	m.oracleMySQL = nil
	m.mysqlPGSpatial = mysqlPGSpatialState{readOnly: true}
	// An assessment also consumes these definitions after partition planning.
	if m.assessment == nil {
		m.resetSourceTableDDLCache()
		defer m.clearSourceTableDDLCache()
	}
	m.partitionState = nil
	m.xuguPrepared, m.xuguIdentityChecks = nil, nil
	m.dmPlans, m.dmUsable, m.dmBlocked = nil, nil, nil
	p := m.preparePartitionsWithProgress(ctx, progress)
	if m.canPlanDamengDataNumbers() && p.CanStart {
		m.inspectDamengDataNumbers(ctx, p)
	}
	return p
}

func (m *Migrator) preparePartitions(ctx context.Context) *PartitionPreflight {
	return m.preparePartitionsWithProgress(ctx, nil)
}

func (m *Migrator) preparePartitionsForRun(ctx context.Context) *PartitionPreflight {
	if m.partitionState != nil {
		return m.partitionState.preflight
	}
	result := m.preparePartitionsWithProgress(ctx, func(progress PartitionCheckProgress) {
		switch progress.Stage {
		case "listing":
			m.log.Info("正在读取源表清单…")
		case "source":
			if m.isNativeMySQL() {
				m.log.Infof("检查 MySQL 表定义和写入条件：%d/%d 张表", progress.Checked, progress.Total)
				return
			}
			m.log.Infof("检查源表分区：%d/%d 张表", progress.Checked, progress.Total)
		case "target":
			if m.isNativeMySQL() {
				m.log.Info("正在核对目标库和对象依赖…")
				return
			}
			m.log.Info("正在检查目标分区兼容性…")
		}
	})
	if m.scalesOracleCharColumns() && result.FatalError == "" {
		blocked := len(m.partitionState.blocked)
		m.log.Infof("字符列长度自动预检：放大 %g 倍，包含定长 CHAR=%t，共 %d 张表，可执行 %d 张，阻止 %d 张",
			m.cfg.CharLengthMultiplier, m.cfg.ScaleFixedChar, len(result.Tables), len(result.Tables)-blocked, blocked)
	}
	if m.isSQLServerMySQL() && result.FatalError == "" {
		blocked := 0
		for _, t := range result.Tables {
			if t.Status == "blocked" {
				blocked++
			}
		}
		m.log.Infof("SQL Server → MySQL 自动预检：共 %d 张表，可执行 %d 张，阻止 %d 张", len(result.Tables), len(result.Tables)-blocked, blocked)
	}
	for _, issue := range result.Issues {
		if m.isSQLServerMySQL() || m.isNativeMySQL() || m.scalesOracleCharColumns() || m.checksMySQLEmptyText() {
			m.log.Warnf("迁移预检 [%s]：%s", issue.Object.Name, issue.Reason)
			continue
		}
		if issue.Severity == "error" {
			m.log.Warnf("分区检查 [%s]：%s", issue.Object.Name, issue.Reason)
		}
	}
	return result
}

func (m *Migrator) preparePartitionsWithProgress(ctx context.Context, progress func(PartitionCheckProgress)) *PartitionPreflight {
	if m.partitionState != nil {
		return m.partitionState.preflight
	}
	if m.isMySQLFullLoad() {
		ctx = source.WithBatchedPartitionCounts(ctx)
	}
	r, enabled := partitionSourceReader(m.reader).(source.PartitionReader)
	targetType := m.cfg.TargetDBType
	if enabled {
		targetType = m.writer.DBType()
	}
	p := &PartitionPreflight{Ready: true, SourceType: partitionSourceProduct(m.reader), TargetType: targetType, Issues: []CompatibilityIssue{}, Tables: []*PartitionTableResult{}}
	s := &partitionRunState{preflight: p, roots: map[string]string{}, tables: map[string]*PartitionTableResult{}, blocked: map[string]bool{}}
	m.partitionState = s
	if m.isNativeMySQL() {
		return m.planNativeMySQL(ctx, progress)
	}
	if m.isSQLServerMySQL() && len(m.cfg.ViewNames) > 0 {
		m.preflightSQLServerMySQLViews(ctx, p)
		return p
	}
	if m.isOscarMySQL() {
		if _, err := configureOscarMySQL(ctx, m.writer); err != nil {
			p.Ready, p.FatalError = false, err.Error()
			m.stopMigrationTask(ctx, err)
			return p
		}
	}
	if m.isPGXugu() && len(m.cfg.ViewNames) > 0 {
		m.preflightPGXuguViews(ctx, p)
		return p
	}
	if !enabled && m.isPGXugu() {
		p.Ready, p.FatalError = false, "PG 源库缺少分区目录读取能力"
		return p
	}
	scaleChars := m.scalesOracleCharColumns()
	if !enabled && !scaleChars {
		p.CanStart = true
		return p
	} // Legacy/custom readers do not acquire new Writer method requirements.
	if m.isDamengNative() {
		p.CanStart = true
		return p
	}
	fatal := func(err error) *PartitionPreflight {
		p.Ready = false
		p.CanStart = false
		p.FatalError = err.Error()
		return p
	}
	if scaleChars {
		if err := ValidateCharLengthOptions(m.cfg.CharLengthMultiplier, m.cfg.ScaleFixedChar, m.cfg.CharInLength, m.cfg.UseNvarchar2); err != nil {
			return fatal(err)
		}
	}
	if m.isOraclePGSQLServer() {
		plan := m.prepareSQLServerSource(ctx)
		if plan.versionError != nil {
			return fatal(plan.versionError)
		}
		if isMigrationTaskError(plan.sequenceError) {
			return fatal(plan.sequenceError)
		}
	}
	if progress != nil {
		progress(PartitionCheckProgress{Stage: "listing"})
	}
	var all []string
	var err error
	scopedComments := len(m.cfg.ViewNames) == 0 && m.cfg.Content != "data_only" &&
		(!m.cfg.objectMode() || slices.Contains(m.cfg.Objects, "comments")) && m.scopedCommentReader() != nil
	scopedList, hasScopedList := partitionSourceReader(m.reader).(interface {
		ListTablesByName(context.Context, []string) ([]string, error)
	})
	checkEmptyText := m.checksMySQLEmptyText()
	exactList := hasScopedList && (checkEmptyText || scaleChars || m.assessment != nil || scopedComments || m.collectsScopedIndexes() || m.isPGXugu() || m.isSQLServerMySQL() || m.reader.DBType() == "sqlserver" && m.dmSourceSchema != "")
	if exactList && m.cfg.objectMode() && len(m.cfg.TableNames) != 0 {
		all, err = scopedList.ListTablesByName(ctx, m.cfg.TableNames)
	} else if exactList && m.cfg.Mode == "include" && !strings.ContainsAny(m.cfg.Filter, `*?[\`) {
		all, err = scopedList.ListTablesByName(ctx, append([]string{}, parsePatterns(m.cfg.Filter)...))
	} else {
		all, err = m.reader.ListTables(ctx)
	}
	if err != nil {
		return fatal(fmt.Errorf("读取分区迁移表清单: %w", err))
	}
	requested := slices.Clone(m.cfg.TableNames)
	if m.cfg.Mode == "include" {
		for _, name := range strings.FieldsFunc(m.cfg.Filter, func(r rune) bool { return r == ',' || r == '，' || r == ';' || r == '\n' }) {
			requested = append(requested, strings.TrimSpace(name))
		}
	}
	if scoped, ok := r.(interface {
		PartitionRootsForTables(context.Context, []string) (map[string]string, error)
	}); ok && (m.assessment != nil || scopedComments || m.isPGXugu()) && (m.cfg.Mode == "include" || m.cfg.Mode == "exclude" || len(m.cfg.TableNames) > 0) {
		names := FilterTables(slices.Clone(all), m.cfg.Mode, m.cfg.Filter)
		if m.cfg.objectMode() && len(m.cfg.TableNames) > 0 {
			names = slices.Clone(m.cfg.TableNames)
		}
		s.roots, err = scoped.PartitionRootsForTables(ctx, append(names, requested...))
	} else if enabled {
		s.roots, err = r.PartitionRoots(ctx)
	}
	if err != nil {
		return fatal(fmt.Errorf("读取分区父子关系: %w", err))
	}
	for _, table := range all {
		if root := s.roots[table]; root == "" || root == table {
			s.all = append(s.all, table)
		}
	}
	selected := FilterTables(slices.Clone(s.all), m.cfg.Mode, m.cfg.Filter)
	if m.cfg.Mode == "" {
		selected = slices.Clone(s.all)
	}
	if m.cfg.objectMode() && len(m.cfg.TableNames) > 0 {
		selected = slices.Clone(m.cfg.TableNames)
	}
	for _, excluded := range m.cfg.ExcludedObjects {
		if excluded.Kind == "table" {
			selected = slices.DeleteFunc(selected, func(t string) bool { return t == excluded.Name })
		}
	}
	// Explicit physical children never silently broaden the user's selection.
	for _, name := range requested {
		name = strings.TrimSpace(name)
		if root := s.roots[name]; root != "" && root != name && s.tables[name] == nil {
			entry := &PartitionTableResult{SourceTable: name, TargetTable: m.objName(name)}
			s.tables[name] = entry
			p.Tables = append(p.Tables, entry)
			m.blockPartitionTable(entry, fmt.Errorf("%s 是物理分区，请选择逻辑根表 %s", name, root))
		}
	}
	if len(selected) == 0 && len(p.Tables) == 0 && (m.cfg.requiresMatchingTables() || scaleChars) {
		if progress != nil {
			progress(PartitionCheckProgress{Stage: "source"})
		}
		if !m.preparationStartedAt.IsZero() {
			m.freezeDataValidation(ctx, nil)
		}
		return fatal(fmt.Errorf("所选范围没有可迁移的源表"))
	}
	if m.isSQLServerMySQL() {
		if err := m.readSQLServerMySQLProfile(ctx); err != nil {
			return fatal(err)
		}
		if scoped, ok := r.(sqlServerMySQLScope); ok {
			if err := scoped.PrepareSQLServerMySQLScope(ctx, selected); err != nil {
				return fatal(fmt.Errorf("读取 SQL Server 迁移范围: %w", err))
			}
		}
	}
	// Check collisions before filtering rejected tables. Otherwise another
	// source may still drop the destination belonging to a blocked table.
	checkNames := checkEmptyText || scaleChars || m.isOscarMySQL() || m.isXuguMigration() || m.isSQLServerMySQL()
	if checkEmptyText && m.isSQLServer() {
		inspector, ok := m.writer.(sqlServerInspector)
		if !ok {
			return fatal(fmt.Errorf("SQL Server Writer 缺少预检能力"))
		}
		if err := m.checkSQLServerTableNames(ctx, inspector, selected, func(table string, err error) {
			m.blockMigrationTable(table, "preflight", err)
		}); err != nil {
			return fatal(err)
		}
		s.sqlServerNamesChecked = true
	} else if checkEmptyText {
		m.preflightTableNames(selected, m.assessmentTableName)
	} else if checkNames {
		m.preflightMigrationNames(selected)
	}
	batchReader, canBatch := r.(interface {
		NonPartitionedTables(context.Context, []string) (map[string]bool, error)
	})
	batchMySQL := p.SourceType == "mysql" && (source.IsPGFamily(targetType) || targetType == "xugu" ||
		m.assessment != nil && targetType == "dameng")
	batchOrdinary := canBatch && (batchMySQL || m.isSQLServerMySQL() || m.isMySQLFullLoad()) && len(selected) > 1
	total := len(selected)
	batches := (total + partitionBatchSize - 1) / partitionBatchSize
	var lastUpdate time.Time
	reportSource := func(checked, batch int) {
		progress(PartitionCheckProgress{Stage: "source", Batch: batch, Batches: batches, Checked: checked, Total: total})
		lastUpdate = time.Now()
	}
	var ordinary map[string]bool
	for i, table := range selected {
		if err := ctx.Err(); err != nil {
			return fatal(err)
		}
		// At entry, all preceding tables have completed source inspection, including
		// table-local failures. Publish the previous batch end before starting the next query.
		if progress != nil {
			if i > 0 && (i%partitionBatchSize == 0 || time.Since(lastUpdate) >= time.Second) {
				reportSource(i, (i-1)/partitionBatchSize+1)
			}
			if i%partitionBatchSize == 0 {
				reportSource(i, i/partitionBatchSize+1)
			}
		}
		if batchOrdinary && i%partitionBatchSize == 0 {
			batch := selected[i:min(i+partitionBatchSize, len(selected))]
			ordinary, err = batchReader.NonPartitionedTables(ctx, batch)
			if err != nil {
				if m.isMySQLFullLoad() && isMigrationTaskError(err) {
					return fatal(err)
				}
				ordinary = nil // Inspect each table in this batch through the existing path.
			}
			if err := ctx.Err(); err != nil {
				return fatal(err)
			}
		}
		if s.tables[table] != nil {
			continue
		}
		entry := &PartitionTableResult{SourceTable: table, TargetTable: m.objName(table), Status: "ordinary"}
		s.tables[table] = entry
		p.Tables = append(p.Tables, entry)
		if checkNames {
			if e := m.migrationTableError(table); e != nil {
				m.blockPartitionTable(entry, e)
				continue
			}
		}
		if !enabled || ordinary[table] {
			continue
		}
		spec, e := r.PartitionMetadata(ctx, table)
		if e != nil {
			if batchOrdinary && ctx.Err() != nil {
				return fatal(ctx.Err())
			}
			if (m.isOscarMySQL() || m.isOscarDameng() || m.isXuguMigration() || m.isSQLServerMySQL()) && isMigrationTaskError(e) {
				m.stopMigrationTask(ctx, e)
				return fatal(e)
			}
			m.blockPartitionTable(entry, fmt.Errorf("分区元数据读取失败: %w", e))
			continue
		}
		if spec == nil {
			continue
		}
		if m.isMySQLDameng() {
			// DM quotes the root table in uppercase. Catalog checks and leaf
			// scans use the exact physical root, independently of leaf names.
			entry.TargetTable = strings.ToUpper(entry.TargetTable)
		}
		s.hasPartitions = true
		entry.Source = source.ClonePartitionSpec(spec)
		entry.Status = "ready"
		if m.isOscarDameng() {
			m.blockPartitionTable(entry, fmt.Errorf("神通到达梦仅迁移普通表，分区表需要手工迁移"))
			continue
		}
		if m.cfg.MigrationPurpose == "cdc" {
			m.blockPartitionTable(entry, fmt.Errorf("本期分区保留能力不支持 CDC 首次全量导入及增量路由"))
			continue
		}
		if spec.Unsupported != "" {
			m.blockPartitionTable(entry, fmt.Errorf("%s", spec.Unsupported))
			continue
		}
		if m.isPGXugu() || m.isSQLServerMySQL() {
			continue // Bind partitions when reading columns for the remaining migration scope.
		}
		info, e := m.sourceTableDDLInfo(ctx, table)
		if e != nil || info == nil {
			if m.isXuguMigration() && m.stopMigrationTask(ctx, e) {
				return fatal(e)
			}
			if e == nil {
				e = fmt.Errorf("没有列元数据")
			}
			m.blockPartitionTable(entry, e)
			continue
		}
		info.Partition = source.ClonePartitionSpec(spec)
		m.sourceDDLCache.mu.Lock()
		if m.sourceDDLCache.tables == nil {
			m.sourceDDLCache.tables = make(map[string]*source.TableDDLInfo)
		}
		m.sourceDDLCache.tables[table] = cloneSourceTableDDLInfo(info)
		m.sourceDDLCache.mu.Unlock()
	}
	if checkEmptyText {
		if err := m.preflightMySQLEmptyText(ctx, p); err != nil {
			return fatal(err)
		}
	}
	if scaleChars {
		if err := m.preflightOracleCharLengths(ctx, p); err != nil {
			return fatal(err)
		}
	}
	if m.isSQLServerMySQL() {
		m.restrictSQLServerMySQLTables(p)
		if err := m.preflightSQLServerMySQLTables(ctx, p); err != nil {
			return fatal(err)
		}
	}
	if m.isPGXugu() {
		if err := m.preparePGXuguTables(ctx, p); err != nil {
			return fatal(err)
		}
	}
	inspectTargetPartitions := s.hasPartitions && slices.ContainsFunc(p.Tables, func(t *PartitionTableResult) bool {
		return t.Source != nil && !s.blocked[t.SourceTable]
	})
	if progress != nil {
		if err := ctx.Err(); err != nil {
			return fatal(err)
		}
		reportSource(total, batches)
		if inspectTargetPartitions {
			progress(PartitionCheckProgress{Stage: "target", Checked: total, Total: total})
		}
	}
	reportXuguProgress := func(stage string, checked, total int) {
		if progress != nil && (checked == 0 || checked == total || time.Since(lastUpdate) >= time.Second) {
			progress(PartitionCheckProgress{Stage: stage, Checked: checked, Total: total})
			lastUpdate = time.Now()
		}
	}
	if inspectTargetPartitions && !m.isOscarDameng() {
		inspector, available := m.writer.(target.PartitionInspector)
		if !available {
			for _, t := range p.Tables {
				if t.Source != nil && !s.blocked[t.SourceTable] {
					m.blockPartitionTable(t, fmt.Errorf("目标 %s 的分区目录适配尚未实现，未执行该表", m.writer.DBType()))
				}
			}
		} else {
			targetChecked, targetTotal := 0, 0
			if progress != nil && m.isXuguMigration() {
				for _, t := range p.Tables {
					if t.Source != nil && !s.blocked[t.SourceTable] {
						targetTotal++
					}
				}
			}
			s.profile, err = inspector.InspectPartitionProfile(ctx)
			if err == nil && m.cfg.TargetSchema == "" {
				m.cfg.TargetSchema = s.profile.Schema
			}
			for _, t := range p.Tables {
				if t.Source == nil || s.blocked[t.SourceTable] {
					continue
				}
				if err != nil {
					if m.isXuguMigration() && m.stopMigrationTask(ctx, err) {
						return fatal(err)
					}
					m.blockPartitionTable(t, fmt.Errorf("目标分区能力读取失败: %w", err))
				} else if e := m.compilePartitionTable(ctx, t, inspector); e != nil {
					if m.isXuguMigration() && m.stopMigrationTask(ctx, e) {
						return fatal(e)
					}
					m.blockPartitionTable(t, e)
				}
				if targetTotal > 0 {
					targetChecked++
					reportXuguProgress("xugu_target", targetChecked, targetTotal)
				}
			}
		}
		if e := m.checkPartitionConstraints(ctx); e != nil {
			return fatal(e)
		}
		m.checkPartitionPlanNames()
	}
	if m.isXuguMigration() && len(m.cfg.ViewNames) == 0 && !m.cfg.objectMode() {
		tableCheckTotal := len(p.Tables) - len(s.blocked)
		tablesChecked := 0
		if tableCheckTotal > 0 {
			reportXuguProgress("xugu_prepare", 0, tableCheckTotal)
		}
		for _, t := range p.Tables {
			if s.blocked[t.SourceTable] {
				continue
			}
			if err := ctx.Err(); err != nil {
				return fatal(err)
			}
			var e error
			if t.Source == nil && m.cfg.Content == "data_only" {
				inspector, ok := m.writer.(target.PartitionInspector)
				if !ok {
					e = fmt.Errorf("虚谷追加缺少目标分区目录检查")
				} else {
					var existing *source.PartitionSpec
					existing, e = inspector.InspectPartitionTable(ctx, t.TargetTable)
					if e == nil && existing != nil {
						e = fmt.Errorf("源表为普通表，现有虚谷目标表含分区，不能确认追加路由")
					}
				}
			}
			if e == nil {
				if m.isPGXugu() {
					e = m.preparePGXuguTarget(ctx, t.SourceTable)
				} else {
					e = m.prepareMySQLXuguTable(ctx, t.SourceTable)
				}
			}
			if e != nil {
				if ctx.Err() != nil {
					return fatal(ctx.Err())
				}
				if m.stopMigrationTask(ctx, e) {
					return fatal(e)
				}
				m.blockPartitionTable(t, e)
			}
			tablesChecked++
			reportXuguProgress("xugu_prepare", tablesChecked, tableCheckTotal)
		}
	}
	if m.isPGXugu() && m.cfg.Content != "data_only" {
		if m.cfg.objectMode() {
			for _, entry := range p.Tables {
				if s.blocked[entry.SourceTable] {
					continue
				}
				if err := m.checkPGXuguObjectNames(ctx, s.pgXuguTables[entry.SourceTable]); err != nil {
					if m.stopMigrationTask(ctx, err) || ctx.Err() != nil {
						return fatal(err)
					}
					m.blockPartitionTable(entry, err)
				}
			}
		} else if !m.cfg.skipTargetConstraintChecks() {
			m.preflightPGXuguRebuild(ctx, p)
			if ctx.Err() != nil {
				return fatal(context.Cause(ctx))
			}
		}
		m.reportPGXuguIndexConversions(p)
	}
	if m.isSQLServerMySQL() {
		m.restrictSQLServerMySQLTables(p)
		if err := m.sqlServerMySQLCheckWarnings(ctx, p); err != nil {
			return fatal(err)
		}
	}
	p.Ready = p.FatalError == "" && len(s.blocked) == 0
	p.CanStart = false
	for _, t := range p.Tables {
		if !s.blocked[t.SourceTable] {
			p.CanStart = true
			break
		}
	}
	if len(p.Tables) == 0 && len(m.cfg.ViewNames) > 0 {
		p.CanStart = true
	}
	// Freeze only source comments. A MySQL column definition can be read
	// from the target only after CREATE, or when updating an existing table.
	if p.CanStart && scopedComments && m.assessment == nil {
		eligible := make(map[string]bool, len(p.Tables))
		for _, t := range p.Tables {
			if !s.blocked[t.SourceTable] && !m.migrationTableBlocked(t.SourceTable) {
				eligible[t.SourceTable] = true
			}
		}
		if _, err := m.sourceComments(ctx, s.all, eligible); err != nil {
			if ctx.Err() != nil {
				return fatal(ctx.Err())
			}
			// An unavailable comment catalog must not block the table copy.
			reason := fmt.Sprintf("读取源表注释失败，迁移时将重试: %v", err)
			p.Issues = append(p.Issues, CompatibilityIssue{Object: ObjectRef{Kind: "metadata", Name: "注释"}, Severity: "warning", Reason: reason})
			m.log.Warn(reason)
		}
	}
	return p
}

func (m *Migrator) blockPartitionTable(t *PartitionTableResult, err error) {
	s := m.partitionState
	if s.blocked[t.SourceTable] {
		return
	}
	s.blocked[t.SourceTable] = true
	t.Status = "blocked"
	t.Error = err.Error()
	s.preflight.Ready = false
	var definition interface{ SourceDefinition() string }
	if errors.As(err, &definition) {
		t.sourceDefinition = definition.SourceDefinition()
	}
	s.preflight.Issues = append(s.preflight.Issues, CompatibilityIssue{Object: tableRef(t.SourceTable), Severity: "error", Reason: err.Error(), Definition: t.sourceDefinition, Suggestion: "调整源定义或明确排除此表后重试；本次其他表继续执行", Excludable: true})
}

func (m *Migrator) compilePartitionTable(ctx context.Context, t *PartitionTableResult, inspector target.PartitionInspector) error {
	info, err := m.sourceTableDDLInfo(ctx, t.SourceTable)
	if err != nil {
		return err
	}
	info, err = m.sqlServerTable(ctx, info)
	if err != nil {
		return err
	}
	baseInfo := info
	if m.writer.DBType() == "dameng" {
		plan, e := m.planDamengTable(ctx, t.SourceTable)
		if e != nil {
			return e
		}
		baseInfo = plan.target
	}
	var base []dialect.Statement
	if m.isNativeMySQL() {
		base = []dialect.Statement{{SQL: m.mysqlNative.tables[t.SourceTable].ddl.CreateSQL}}
	} else if m.isPGMySQL() {
		base, err = m.pgPartitionBaseStatements(ctx, t.SourceTable)
	} else {
		base, err = m.baseCreateTableStatements(ctx, t.SourceTable, baseInfo, m.cfg.columnTypeOptions())
	}
	if err != nil {
		return err
	}
	opt := partition.Options{NativeMySQL: m.isNativeMySQL(), SourceType: partitionSourceProduct(m.reader), TargetType: m.writer.DBType(), TargetSchema: m.cfg.TargetSchema, Name: m.objName, ColumnName: func(c string) string { return m.targetColumn(t.SourceTable, c) }}
	if r, ok := m.reader.(interface {
		OscarPartitionTemporalDomains(context.Context, string) (map[string]string, error)
	}); m.isOscarMySQL() && ok {
		opt.OscarTemporalDomains, err = r.OscarPartitionTemporalDomains(ctx, t.SourceTable)
		if err != nil {
			return err
		}
	}
	return m.compilePartitionBase(ctx, t, inspector, info, base, opt)
}

func (m *Migrator) compilePartitionBase(ctx context.Context, t *PartitionTableResult, inspector target.PartitionInspector, info *source.TableDDLInfo, base []dialect.Statement, opt partition.Options) error {
	var err error
	t.Plan, err = partition.Compile(info, base, m.partitionState.profile, opt)
	if err != nil {
		return err
	}
	if opt.NativeMySQL {
		t.Plan, err = t.Plan.WithStatements(m.nativeTableStatements(m.mysqlNative.tables[t.SourceTable]))
		if err != nil {
			return err
		}
	}
	if m.cfg.Distributed {
		return fmt.Errorf("分区与分布列联合路由尚未完成等价适配，未执行该表")
	}
	if m.cfg.Content == "data_only" || m.cfg.objectMode() {
		actual, e := inspector.InspectPartitionTable(ctx, t.TargetTable)
		if e != nil {
			return e
		}
		if e = partition.Equivalent(t.Plan.Target, actual); e != nil {
			return fmt.Errorf("已有目标分区结构不兼容: %w", e)
		}
		if e = target.VerifyPartitionKeyColumns(m.targetConstraintContext(ctx), m.writer, t.TargetTable, t.Plan); e != nil {
			return e
		}
		if m.cfg.objectMode() {
			return nil
		}
		t.Baseline, e = inspector.CountPartitionRows(ctx, t.TargetTable, t.Plan.Target)
		if e != nil {
			t.baselineCountFailed = true
			return fmt.Errorf("读取目标分区追加前行数失败: %w", e)
		}
		for _, mapping := range t.Plan.Mapping {
			count, found := partitionRowCount(t.Baseline, mapping.TargetSchema, mapping.TargetName, mapping.TargetOrdinal)
			if !found || count < 0 {
				t.baselineCountFailed = true
				return fmt.Errorf("目标分区 %s 的追加基线缺失或无效", mapping.TargetName)
			}
		}
	} else if checker, ok := m.writer.(interface {
		ValidatePartitionNames(context.Context, string, *source.PartitionSpec) error
	}); ok {
		if err = checker.ValidatePartitionNames(ctx, t.TargetTable, t.Plan.Target); err != nil {
			return err
		}
	}
	return nil
}

// PG sources have a separate, version-aware MySQL DDL path. Generic dialect
// CreateTableStatements deliberately rejects them. This read-only preliminary
// plan must use the same table metadata; the full PG preflight still validates
// defaults, indexes, constraints, target names and copy conversions afterward.
func (m *Migrator) pgPartitionBaseStatements(ctx context.Context, table string) ([]dialect.Statement, error) {
	s := m.partitionState
	if !s.pgBaseLoaded {
		s.pgBaseLoaded = true
		r, sourceOK := m.reader.(pgSnapshotReader)
		w, targetOK := m.writer.(mysqlInspector)
		if !sourceOK || !targetOK {
			s.pgBaseError = fmt.Errorf("PG 分区迁往 MySQL 需要完整源元数据及目标版本探测")
		} else {
			s.mySQLProfile, s.pgBaseError = w.InspectMySQL(ctx)
			if s.pgBaseError == nil {
				if scoped, ok := r.(pgMySQLSnapshotReader); ok {
					s.pgSnapshot, s.pgBaseError = scoped.ReadPGMySQLSnapshot(ctx, source.PGMySQLSnapshotOptions{
						Tables:             m.pgMySQLSnapshotTables(),
						Strict:             true,
						ScopeTableMetadata: m.cfg.Mode == "include" || m.cfg.Mode == "exclude",
						ViewDefinitions:    []string{},
					})
				} else if scoped, ok := r.(pgScopedSnapshotReader); ok {
					s.pgSnapshot, s.pgBaseError = scoped.ReadPGSnapshotForTables(ctx, m.pgMySQLSnapshotTables())
				} else {
					s.pgSnapshot, s.pgBaseError = r.ReadPGSnapshot(ctx)
				}
			}
		}
	}
	if s.pgBaseError != nil {
		return nil, s.pgBaseError
	}
	if s.pgSnapshot == nil {
		return nil, fmt.Errorf("PG 分区源元数据快照为空")
	}
	if s.mySQLProfile.Database != m.cfg.TargetSchema {
		return nil, fmt.Errorf("目标分区 Schema 与 MySQL 版本探测的数据库不一致")
	}
	for _, original := range s.pgSnapshot.Tables {
		if original.Info.TableName != table {
			continue
		}
		t := original
		t.Info.Columns = slices.Clone(original.Info.Columns)
		// This preliminary DDL is metadata-only. The execution planner
		// recompiles the partition statements with the full-column mappings.
		existing := m.cfg.Content == "data_only" || m.cfg.objectMode() || len(m.cfg.ViewNames) > 0
		overrides := map[string]PGMySQLNumericOverride{}
		for _, o := range m.cfg.PGMySQLNumericOverrides {
			if o.Table == table {
				o.Type = strings.ToUpper(strings.TrimSpace(o.Type))
				overrides[o.Column] = o
			}
		}
		for i, c := range t.Info.Columns {
			if existing && pgMySQLNumericColumn(c) {
				c.Default = nil // Existing targets supply their own numeric definition.
				t.Info.Columns[i] = c
			}
			if o, ok := overrides[c.Name]; ok {
				t.Info.Columns[i] = o.apply(c)
			} else if pgMySQLUnboundedNumeric(c) {
				r, err := pgMySQLDefaultRange(c, s.mySQLProfile.Parsed)
				if err != nil {
					return nil, fmt.Errorf("列 %s 默认值: %w", c.Name, err)
				}
				t.Info.Columns[i] = r.binding().apply(c)
			}
		}
		if !existing {
			preview := &PGMySQLPreflight{Target: s.mySQLProfile, Source: s.pgSnapshot.Profile, snapshot: s.pgSnapshot}
			m.fitPGMySQLRow(preview, &t)
			for _, issue := range preview.Issues {
				if issue.Severity == "error" {
					return nil, fmt.Errorf("%s", issue.Reason)
				}
			}
		}
		stmts, _, err := dialect.NewMySQL().PGTableStatements(m.cfg.TargetSchema, t, s.mySQLProfile.Parsed, m.objName)
		return stmts, err
	}
	return nil, fmt.Errorf("PG 元数据快照缺少所选分区根表 %s", table)
}

func partitionKeyColumns(spec *source.PartitionSpec) ([]string, bool) {
	var names []string
	expression := false
	if spec == nil {
		return names, false
	}
	for _, k := range spec.Keys {
		if k.Column == "" || k.Expression != "" {
			expression = true
		}
		if k.Column != "" && !slices.Contains(names, k.Column) {
			names = append(names, k.Column)
		}
	}
	for _, p := range spec.Partitions {
		cols, expr := partitionKeyColumns(p.Subpartition)
		expression = expression || expr
		for _, c := range cols {
			if !slices.Contains(names, c) {
				names = append(names, c)
			}
		}
	}
	return names, expression
}

// A numeric mapping must not change the domain of a partition routing column.
func (m *Migrator) fixedNumericNonRoutingColumn(table, column string) bool {
	s := m.partitionState
	if s == nil {
		return true
	}
	t := s.tables[table]
	if t == nil || t.Source == nil {
		return true
	}
	if t.Plan == nil || t.Plan.Target == nil || s.blocked[table] {
		return false
	}
	sourceKeys, sourceExpressions := partitionKeyColumns(t.Source)
	targetKeys, targetExpressions := partitionKeyColumns(t.Plan.Target)
	return !sourceExpressions && !targetExpressions &&
		!slices.Contains(sourceKeys, column) && !slices.Contains(targetKeys, m.targetColumn(table, column))
}

func (m *Migrator) checkPartitionConstraints(ctx context.Context) error {
	if m.isSQLServerMySQL() {
		// Unsupported partition keys and foreign keys are omitted with a
		// warning by the post-DDL planner. Appending needs no source DDL.
		return nil
	}
	s := m.partitionState
	if m.isPGOracle() {
		// The generic PG Reader keeps its historical MySQL compatibility flags.
		// PG→Oracle plans raw index/constraint metadata separately and isolates
		// unsupported objects instead of blocking an otherwise valid table.
		for _, t := range s.preflight.Tables {
			if t.Plan != nil && !s.blocked[t.SourceTable] {
				if err := verifyPartitionKeySourceChecks(ctx, m.reader, t.SourceTable, t.Plan); err != nil {
					m.blockPartitionTable(t, err)
				}
			}
		}
		return nil
	}
	isXugu := m.isXuguMigration()
	if !slices.ContainsFunc(s.preflight.Tables, func(t *PartitionTableResult) bool {
		return t.Plan != nil && !s.blocked[t.SourceTable]
	}) {
		return nil
	}
	// For MySQL → DM assessment STATISTICS already covers every primary
	// and unique key of this root. The FK restriction below is MySQL-target only.
	r := partitionSourceReader(m.reader)
	var readPartitionIndexes func(context.Context, string) ([]source.IndexInfo, error)
	var pks, indexes []source.IndexInfo
	var fks []source.FKInfo
	var pe, ie, fe error
	// GaussDB needs the partition root's key, not a schema-wide PK or FK
	// inventory. Only MySQL targets use the referencing-table check below.
	gaussAssessment := m.assessment != nil && m.usesGaussDBAssessmentIndexes()
	if scoped, ok := r.(interface {
		AssessmentPartitionIndexes(context.Context, string) ([]source.IndexInfo, error)
	}); ok && m.assessment != nil && m.isMySQLDameng() {
		readPartitionIndexes = scoped.AssessmentPartitionIndexes
	} else {
		if !gaussAssessment {
			pks, pe = m.reader.GetPrimaryKeys(ctx)
		}
		if m.scopedIndexReader() != nil {
			// Only planned roots need this check. The ordinary index definitions
			// can be reused by the manifest, unlike the partition-specific flags.
			roots := make(map[string]bool)
			for _, t := range s.preflight.Tables {
				if t.Plan != nil && !s.blocked[t.SourceTable] {
					roots[t.SourceTable] = true
				}
			}
			indexes, ie = m.sourceIndexesForTables(ctx, roots, roots)
			if m.stopMigrationTask(ctx, ie) {
				return ie
			}
		} else if !gaussAssessment {
			indexes, ie = m.reader.GetIndexes(ctx)
		}
		if isXugu {
			for _, e := range []error{pe, ie} {
				if m.stopMigrationTask(ctx, e) {
					return e
				}
			}
		} else if !gaussAssessment {
			fks, fe = m.readSourceForeignKeys(ctx)
		}
		if pr, ok := r.(interface {
			PartitionIndexes(context.Context, string) ([]source.IndexInfo, error)
		}); ok {
			readPartitionIndexes = pr.PartitionIndexes
		}
	}
	var checks []source.CheckConstraintInfo
	var checkErr error
	if m.isOraclePGSQLServer() {
		checks, checkErr = m.sqlServerUnsupportedConstraints(ctx)
	}
	for _, t := range s.preflight.Tables {
		if t.Plan == nil || s.blocked[t.SourceTable] {
			continue
		}
		if err := verifyPartitionKeySourceChecks(ctx, m.reader, t.SourceTable, t.Plan); err != nil {
			m.blockPartitionTable(t, err)
			continue
		}
		if pe != nil || ie != nil || fe != nil {
			m.blockPartitionTable(t, fmt.Errorf("无法证明分区约束完整: 主键=%v，索引=%v，外键=%v", pe, ie, fe))
			continue
		}
		if checkErr != nil {
			m.blockPartitionTable(t, fmt.Errorf("无法核验分区表源约束: %w", checkErr))
			continue
		}
		if i := slices.IndexFunc(checks, func(c source.CheckConstraintInfo) bool { return c.TableName == t.SourceTable }); i >= 0 {
			m.blockPartitionTable(t, fmt.Errorf("源约束 %s 无法随分区表等价迁移: %s", checks[i].Name, checks[i].Unsupported))
			continue
		}
		all := append(slices.Clone(pks), indexes...)
		if gaussAssessment {
			if readPartitionIndexes == nil && m.scopedIndexReader() == nil {
				m.blockPartitionTable(t, fmt.Errorf("缺少按表读取分区索引的能力，无法证明分区约束完整"))
				continue
			}
			pk, err := m.reader.GetPrimaryKey(ctx, t.SourceTable)
			if err != nil {
				m.blockPartitionTable(t, fmt.Errorf("无法核实分区表源主键: %s", catalogAssessmentError(err)))
				continue
			}
			if len(pk) > 0 {
				all = append(all, source.IndexInfo{TableName: t.SourceTable, IndexName: "PRIMARY", Columns: pk, IsPrimary: true, IsUnique: true})
			}
		}
		if readPartitionIndexes != nil {
			extra, e := readPartitionIndexes(ctx, t.SourceTable)
			if e != nil {
				if m.isXuguMigration() && m.stopMigrationTask(ctx, e) {
					return e
				}
				m.blockPartitionTable(t, e)
				continue
			}
			all = append(all, extra...)
		}
		keys, expression := partitionKeyColumns(t.Source)
		if m.isMySQLXugu() {
			// YEAR/TO_DAYS are monotone in the underlying date column. A unique
			// index containing that column already fixes its original partition.
			keys, expression = partitionKeyColumns(t.Plan.Target)
		}
		needsKeys := m.isPGXugu() || source.IsPGFamily(m.writer.DBType()) || m.writer.DBType() == "mysql" || m.isOraclePGSQLServer()
		for _, idx := range all {
			if idx.TableName != t.SourceTable || (!idx.IsPrimary && !idx.IsUnique) {
				continue
			}
			if idx.Unsupported != "" {
				m.blockPartitionTable(t, fmt.Errorf("唯一约束 %s 无法等价迁移: %s", idx.IndexName, idx.Unsupported))
				break
			}
			if strings.EqualFold(idx.Locality, "local") {
				columns := idx.Columns
				if m.isMySQLXugu() {
					columns = make([]string, len(idx.Columns))
					for i, col := range idx.Columns {
						columns[i] = m.targetColumn(t.SourceTable, col)
					}
				}
				if expression {
					m.blockPartitionTable(t, fmt.Errorf("LOCAL 唯一索引 %s 的表达式分区归属尚不能证明等价", idx.IndexName))
					break
				}
				for _, key := range keys {
					if !slices.Contains(columns, key) {
						m.blockPartitionTable(t, fmt.Errorf("LOCAL 唯一索引 %s 不能转换为更严格的全局唯一约束", idx.IndexName))
						break
					}
				}
			}
			if needsKeys {
				_, targetExpr := partitionKeyColumns(t.Plan.Target)
				if expression || targetExpr {
					m.blockPartitionTable(t, fmt.Errorf("唯一约束 %s 与表达式分区键无法保持目标全局唯一性", idx.IndexName))
					break
				}
				for _, key := range keys {
					if !slices.Contains(idx.Columns, key) {
						m.blockPartitionTable(t, fmt.Errorf("唯一约束 %s 未包含分区键 %s，不能通过追加键列改变唯一性", idx.IndexName, key))
						break
					}
				}
			}
		}
		if m.writer.DBType() == "mysql" {
			for _, fk := range fks {
				if fk.TableName == t.SourceTable || fk.RefTable == t.SourceTable {
					m.blockPartitionTable(t, fmt.Errorf("MySQL 分区 InnoDB 无法保留外键 %s 的引用语义", fk.ConstraintName))
					break
				}
			}
		}
	}
	return nil
}

func (m *Migrator) checkPartitionPlanNames() {
	s := m.partitionState
	reserved := map[string]string{}
	for _, name := range s.all {
		reserved[m.objName(name)] = name
	}
	for _, t := range s.preflight.Tables {
		if t.Plan == nil || s.blocked[t.SourceTable] {
			continue
		}
		for _, mapping := range t.Plan.Mapping {
			if mapping.TargetName == "" {
				continue
			}
			key := mapping.TargetName
			// PG partitions are relations; other native names are table-scoped.
			if !s.profile.Features["postgres_declarative"] {
				key = t.TargetTable + "\x00" + key
			}
			if owner, ok := reserved[key]; ok {
				m.blockPartitionTable(t, fmt.Errorf("分区名称 %s 与 %s 冲突", mapping.TargetName, owner))
				if other := s.tables[owner]; other != nil {
					m.blockPartitionTable(other, fmt.Errorf("表名与 %s 的分区冲突", t.SourceTable))
				}
			} else {
				reserved[key] = t.SourceTable
			}
		}
	}
}

func (m *Migrator) migrationTables(ctx context.Context) ([]string, error) {
	if s := m.partitionState; s != nil {
		if s.preflight.FatalError != "" {
			return nil, fmt.Errorf("%s", s.preflight.FatalError)
		}
		if _, ok := partitionSourceReader(m.reader).(source.PartitionReader); ok || m.scalesOracleCharColumns() {
			return slices.DeleteFunc(slices.Clone(s.all), func(t string) bool {
				if s.blocked[t] {
					return true
				}
				for _, excluded := range m.cfg.ExcludedObjects {
					if excluded.Kind == "table" && excluded.Name == t {
						return true
					}
				}
				return false
			}), nil
		}
	}
	if !m.preparationStartedAt.IsZero() {
		m.log.Info("正在读取迁移表列表…")
	}
	return m.reader.ListTables(ctx)
}

func (m *Migrator) partitionStatements(table string, base []dialect.Statement) ([]dialect.Statement, error) {
	if s := m.partitionState; s != nil {
		if t := s.tables[table]; t != nil && t.Plan != nil {
			if s.blocked[table] {
				return nil, fmt.Errorf("%s", t.Error)
			}
			if m.isOscarMySQL() {
				return slices.Clone(t.Plan.Statements), nil
			}
			info, e := m.sourceTableDDLInfo(context.Background(), table)
			if e != nil {
				return nil, e
			}
			info, e = m.sqlServerTable(context.Background(), info)
			if e != nil {
				return nil, e
			}
			p, e := partition.Compile(info, base, s.profile, partition.Options{SourceType: partitionSourceProduct(m.reader), TargetType: m.writer.DBType(), TargetSchema: m.cfg.TargetSchema, Name: m.objName, ColumnName: func(c string) string { return m.targetColumn(table, c) }})
			if e != nil {
				return nil, e
			}
			t.Plan = p
			return p.Statements, nil
		}
	}
	return base, nil
}

func (m *Migrator) recheckPartitionSource(ctx context.Context, table string) error {
	if s := m.partitionState; s != nil {
		if t := s.tables[table]; t != nil && t.Source != nil {
			reader, ok := partitionSourceReader(m.reader).(source.PartitionReader)
			if !ok {
				return fmt.Errorf("源库缺少分区元数据复核能力")
			}
			fresh, e := reader.PartitionMetadata(ctx, table)
			if e != nil {
				return e
			}
			if repair.Hash(fresh) != repair.Hash(t.Source) {
				return fmt.Errorf("源表 %s 的分区定义已偏离冻结计划", table)
			}
			if err := verifyPartitionKeySourceChecks(ctx, m.reader, table, t.Plan); err != nil {
				return err
			}
			if m.isPGXugu() && t.Plan != nil {
				info, err := partitionSourceReader(m.reader).GetTableDDLInfo(ctx, table)
				if err != nil {
					return err
				}
				for _, key := range t.Plan.KeyColumns {
					matches := info != nil && slices.ContainsFunc(info.Columns, func(c source.ColumnInfo) bool {
						typ, err := typemap.PGToXugu(c)
						return err == nil && m.objName(c.Name) == key.Column && typ == key.DataType && c.IsNullable == key.Nullable
					})
					if !matches {
						return fmt.Errorf("分区键 %s 的源类型或可空性已变化", key.Column)
					}
				}
			}
			if partitionNeedsColumnProof(t.Source) || m.isOscarMySQL() || m.isMySQLXugu() {
				// Interval and exact KEY expression proofs depend on the full
				// key domain and nullability, beyond the partition catalog.
				m.sourceDDLCache.mu.Lock()
				frozen := cloneSourceTableDDLInfo(m.sourceDDLCache.tables[table])
				m.sourceDDLCache.mu.Unlock()
				if frozen == nil || len(frozen.Columns) == 0 {
					return fmt.Errorf("分区源列取值域缺少冻结快照")
				}
				current, err := partitionSourceReader(m.reader).GetTableDDLInfo(ctx, table)
				if err != nil {
					return fmt.Errorf("复核分区源列取值域: %w", err)
				}
				if current == nil || !recoverySourceColumnsMatch(partitionSourceProduct(m.reader), frozen.Columns, current.Columns) {
					return fmt.Errorf("分区源表 %s 的列类型、精度或可空性已偏离冻结计划", table)
				}
			}
		}
	}
	return nil
}

func partitionNeedsColumnProof(spec *source.PartitionSpec) bool {
	if spec == nil {
		return false
	}
	if spec.Interval != nil || strings.Contains(strings.ToUpper(spec.Method), "KEY") {
		return true
	}
	for _, p := range spec.Partitions {
		if partitionNeedsColumnProof(p.Subpartition) {
			return true
		}
	}
	return false
}

func verifyPartitionKeySourceChecks(ctx context.Context, r source.Reader, table string, plan *partition.Plan) error {
	if plan == nil || len(plan.KeyColumns) == 0 || partition.IsXuguNativePlan(plan) {
		return nil
	}
	oscar := strings.Contains(plan.Rule, "oscar-mysql-exact-key-domain")
	if oscar {
		reader, ok := r.(interface {
			OscarPartitionHasForeignKeys(context.Context, string) (bool, error)
		})
		if !ok {
			return fmt.Errorf("无法核验神通分区表的完整入站和出站外键")
		}
		hasFK, err := reader.OscarPartitionHasForeignKeys(ctx, table)
		if err != nil {
			return err
		}
		if hasFK {
			return fmt.Errorf("MySQL 分区 InnoDB 无法保留该表的入站或出站外键")
		}
	}
	reader, ok := partitionSourceReader(r).(interface {
		PartitionHasChecks(context.Context, string) (bool, error)
	})
	if !ok {
		return fmt.Errorf("分区迁移缺少源 CHECK 约束完整性核验能力")
	}
	hasChecks, err := reader.PartitionHasChecks(ctx, table)
	if err != nil {
		return fmt.Errorf("读取源分区表 CHECK 约束: %w", err)
	}
	if hasChecks {
		return fmt.Errorf("源分区表含尚未完整等价迁移的 CHECK 约束")
	}
	return nil
}

func (m *Migrator) migratePartitionData(ctx context.Context, table string) error {
	s := m.partitionState
	t := s.tables[table]
	if err := m.partitionCopyReady(table); err != nil {
		return dataCheckError{verificationError, err}
	}
	if e := m.recheckPartitionSource(ctx, table); e != nil {
		m.stopMigrationTask(ctx, e)
		return dataCheckError{verificationError, e}
	}
	inspector := m.writer.(target.PartitionInspector)
	actual, e := inspector.InspectPartitionTable(ctx, t.TargetTable)
	if e == nil {
		e = partition.Equivalent(t.Plan.Target, actual)
	}
	if e == nil {
		e = target.VerifyPartitionKeyColumns(m.targetConstraintContext(ctx), m.writer, t.TargetTable, t.Plan)
	}
	if e != nil {
		m.stopMigrationTask(ctx, e)
		return dataCheckError{verificationError, fmt.Errorf("写入前分区核对失败: %w", e)}
	}
	if (m.isNativeMySQL() || m.hasDamengDataNumbers(table) || m.isPGXugu() || m.isSQLServerMySQL() || m.isPGFamilyMigration() || m.isMySQLFullLoad() || m.isOracleGaussCopy()) && m.cfg.Content == "data_only" {
		if err := m.recheckPartitionBaseline(ctx, t); err != nil {
			return err
		}
	}
	if m.isNativeMySQL() {
		var err error
		t.committed, m.mysqlNative.tables[table].failedPage, err = m.copyNativeMySQLTable(ctx, table)
		t.dataExecuted = err == nil
		return err
	}
	if m.isPGFamilyMigration() {
		err := m.copyPGFamilyRows(ctx, table, &t.committed)
		t.dataExecuted = err == nil
		return err
	}
	if m.isSQLServerMySQL() {
		err := m.copySQLServerMySQLTable(ctx, table)
		if state := m.sqlServerMySQLCopies[table]; state != nil {
			t.committed = state.committed
		}
		t.dataExecuted = err == nil
		return err
	}
	if m.isPGXugu() {
		if err := m.copyPGXuguTable(ctx, table); err != nil {
			return err
		}
		t.dataExecuted = true
		return nil
	}
	batch := m.copyPageSize()
	if batch <= 0 {
		batch = 20000
	}
	reader, ok := partitionSourceReader(m.reader).(source.PartitionReader)
	if !ok {
		return fmt.Errorf("源库缺少分区固定游标读取能力")
	}
	page := 1
	var committed int64
	e = reader.StreamPartitionRows(ctx, table, batch, func(cols, types []string, rows [][]interface{}) error {
		if err := m.checkMySQLZeroCharRows(table, cols, rows); err != nil {
			return err
		}
		mapped := make([]string, len(cols))
		for i, c := range cols {
			mapped[i] = m.targetColumn(table, c)
		}
		err := m.writer.CopyData(ctx, t.TargetTable, mapped, types, rows)
		if err != nil && m.isXuguMigration() {
			return fmt.Errorf("表 %s 第 %d 批写入失败: %w", table, page, err)
		}
		if err != nil && m.hasDamengDataNumbers(table) {
			return fmt.Errorf("表 %s 已提交 %d 行，第 %d 批写入失败: %w", table, committed, page, err)
		}
		if err == nil {
			MetricsFromContext(ctx).committed(rows)
			committed += int64(len(rows))
			page++
		}
		return err
	})
	if m.isOracleGaussCopy() || m.isMySQLFullLoad() {
		t.committed, t.CommittedRows = committed, committed
		if e != nil {
			t.failedPage = page
		}
		if state := m.mysqlFullCopies[table]; state != nil {
			state.committed = committed
			if e != nil {
				state.failedBatch = page
			}
		}
	}
	if e != nil {
		m.stopMigrationTask(ctx, e)
		return e
	}
	if m.hasDamengDataNumbers(table) {
		m.dmPlans[table].numberCommitted = committed
	}
	t.dataExecuted = true
	return nil
}

func partitionRowCount(rows map[string]int64, schema, name string, ordinal int) (int64, bool) {
	keys := []string{schema + "." + name, name}
	if ordinal > 0 {
		keys = append(keys, fmt.Sprint(ordinal))
	}
	for _, key := range keys {
		if n, ok := rows[key]; ok {
			return n, true
		}
	}
	return 0, false
}

// The first post-copy verification owns the leaf counts for this run. Later
// verification still checks routing and uses the same row observations.
func (m *Migrator) partitionCheckForTable(ctx context.Context, table string) *partitionRowCheck {
	if m.hasPartitionPlan(table) {
		return m.readPartitionRowCounts(ctx, m.partitionState.tables[table])
	}
	return nil
}

func (m *Migrator) checkPartitionAppendBaseline(table string, current int64) error {
	if !m.hasPartitionPlan(table) || m.cfg.Content != "data_only" {
		return nil
	}
	t := m.partitionState.tables[table]
	var baseline int64
	for _, mapping := range t.Plan.Mapping {
		n, ok := partitionRowCount(t.Baseline, mapping.TargetSchema, mapping.TargetName, mapping.TargetOrdinal)
		if !ok {
			return fmt.Errorf("分区 %s 缺少追加前基线", mapping.TargetName)
		}
		baseline += n
	}
	if baseline != current {
		return fmt.Errorf("目标表 %s 的行数在冻结分区基线后变化，冻结=%d 当前=%d", t.TargetTable, baseline, current)
	}
	return nil
}

func (m *Migrator) readPartitionRowCounts(ctx context.Context, t *PartitionTableResult) *partitionRowCheck {
	if t.rowCheck != nil {
		return t.rowCheck
	}
	check := &partitionRowCheck{count: TableRowCount{Table: t.TargetTable}}
	t.rowCheck = check
	if err := ctx.Err(); err != nil {
		check.readErr = err
		return check
	}
	counter, ok := partitionSourceReader(m.reader).(interface {
		CountPartitionRows(context.Context, string, *source.PartitionSpec) (map[string]int64, error)
	})
	if !ok {
		check.readErr = fmt.Errorf("源库缺少逐分区计数能力")
		return check
	}
	var err error
	t.SourceRows, err = counter.CountPartitionRows(ctx, t.SourceTable, t.Source)
	if err != nil {
		check.readErr = fmt.Errorf("读取源表分区行数失败: %w", err)
		return check
	}
	if err = ctx.Err(); err != nil {
		check.readErr = err
		return check
	}
	inspector := m.writer.(target.PartitionInspector)
	t.TargetRows, err = inspector.CountPartitionRows(ctx, t.TargetTable, t.Plan.Target)
	if err != nil {
		check.readErr = fmt.Errorf("读取目标表分区行数失败: %w", err)
		return check
	}
	if err = ctx.Err(); err != nil {
		check.readErr = err
		return check
	}
	for _, mapping := range t.Plan.Mapping {
		src, sourceKnown := partitionRowCount(t.SourceRows, mapping.SourceSchema, mapping.SourceName, 0)
		dst, targetKnown := partitionRowCount(t.TargetRows, mapping.TargetSchema, mapping.TargetName, mapping.TargetOrdinal)
		base, baselineKnown := partitionRowCount(t.Baseline, mapping.TargetSchema, mapping.TargetName, mapping.TargetOrdinal)
		if !sourceKnown || !targetKnown || m.cfg.Content == "data_only" && !baselineKnown {
			check.readErr = fmt.Errorf("分区 %s 缺少源或目标行数或追加前基线", mapping.SourceName)
			return check
		}
		increment := dst - base
		check.count.Src += src
		check.count.Dst += increment
		if src != increment && check.mismatch == "" {
			check.mismatch = fmt.Sprintf("分区 %s 行数不一致: 源=%d 目标增量=%d", mapping.SourceName, src, increment)
		}
	}
	if p := m.dmPlans[t.SourceTable]; p != nil && len(p.numbers) != 0 && check.mismatch == "" && p.numberCommitted != check.count.Src {
		check.mismatch = fmt.Sprintf("行数校验失败：源=%d 已提交=%d 目标新增=%d", check.count.Src, p.numberCommitted, check.count.Dst)
	}
	if (m.isNativeMySQL() || m.isPGXugu() || m.isSQLServerMySQL() || m.isPGFamilyMigration() || m.isOracleGaussCopy() || m.isMySQLFullLoad() && !m.isPGMySQL()) && check.mismatch == "" && t.committed != check.count.Src {
		check.mismatch = fmt.Sprintf("行数校验失败：源=%d 已提交=%d 目标新增=%d", check.count.Src, t.committed, check.count.Dst)
	}
	check.count.Match = check.mismatch == ""
	return check
}

func (m *Migrator) finishPartitions(ctx context.Context, report *MigrationReport) {
	s := m.partitionState
	if s == nil || m.isDamengNative() {
		return
	}
	if m.isXuguMigration() || m.isSQLServerMySQL() || m.scopedCommentReader() != nil {
		for _, issue := range s.preflight.Issues {
			if issue.Severity == "warning" {
				warning := valueconv.MigrationWarning{Table: issue.Object.Name, Column: issue.Column, Reason: issue.Reason, Count: 1}
				if m.isSQLServerMySQL() {
					warning.SourceDDL = issue.Definition
				}
				report.Warnings = append(report.Warnings, warning)
			}
		}
	}
	if !m.isNativeMySQL() && !m.isPGXugu() && !m.isSQLServerMySQL() && !m.scalesOracleCharColumns() && !s.hasPartitions && len(s.blocked) == 0 && s.preflight.FatalError == "" {
		return
	}
	report.PartitionMigration = s.preflight
	if s.preflight.FatalError != "" {
		report.Tables.Total++
		report.Tables.Failed++
		name := "分区预检"
		if m.isNativeMySQL() || m.isSQLServerMySQL() || m.scalesOracleCharColumns() {
			name = "迁移预检"
		}
		report.Tables.Items = append(report.Tables.Items, ObjectResult{Name: name, Stage: "preflight", Error: s.preflight.FatalError})
		return
	}
	for _, t := range s.preflight.Tables {
		if s.blocked[t.SourceTable] {
			if t.baselineCountFailed {
				report.addDataIssue(t.SourceTable, t.TargetTable, rowCountError, t.Error)
			}
			report.Tables.Total++
			report.Tables.Failed++
			result := ObjectResult{Name: t.SourceTable, Stage: "preflight", Error: t.Error, SourceDDL: t.sourceDefinition}
			if m.isOscarDameng() || m.isMySQLXugu() {
				if t.Source != nil {
					result.SourceDDL = t.Source.SourceDDL
				}
				if result.SourceDDL == "" {
					result.SourceDDL = m.oscarSourceTableDDL(ctx, t.SourceTable)
				}
			}
			if t.Plan != nil && m.isXuguMigration() {
				var statements []string
				for _, stmt := range t.Plan.Statements {
					statements = append(statements, stmt.SQL)
				}
				result.DDL = strings.Join(statements, ";\n")
			}
			report.Tables.Items = append(report.Tables.Items, result)
			continue
		}
		if t.Plan == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			t.Status = "incomplete"
			t.Error = err.Error()
			continue
		}
		// A previous target with matching partitions/counts is not evidence that
		// this run's CREATE or copy succeeded. Preserve the actual execution error.
		executionError := ""
		for _, category := range []CategoryReport{report.Tables, report.Data} {
			for _, item := range category.Items {
				if (item.Name == t.SourceTable || item.Name == t.TargetTable) && item.Error != "" {
					executionError = item.Error
					break
				}
			}
			if executionError != "" {
				break
			}
		}
		if executionError != "" {
			t.Status = "failed"
			t.Error = executionError
			continue
		}
		if !m.cfg.objectMode() && ((m.cfg.Content != "data_only" && !t.schemaExecuted) || (m.cfg.Content != "schema_only" && !t.dataExecuted)) {
			t.Status = "incomplete"
			t.Error = "本次表结构或数据执行未完成，不能以已有目标结构判为迁移成功"
			report.Tables.Failed++
			report.Tables.Items = append(report.Tables.Items, ObjectResult{Name: t.SourceTable, Stage: "execution", Error: t.Error})
			continue
		}
		inspector := m.writer.(target.PartitionInspector)
		issueKind := verificationError
		e := m.recheckPartitionSource(ctx, t.SourceTable)
		if e == nil {
			var actual *source.PartitionSpec
			actual, e = inspector.InspectPartitionTable(ctx, t.TargetTable)
			if e == nil {
				e = partition.Equivalent(t.Plan.Target, actual)
			}
			if e == nil {
				e = target.VerifyPartitionKeyColumns(m.targetConstraintContext(ctx), m.writer, t.TargetTable, t.Plan)
			}
		}
		if e == nil && m.cfg.Content != "schema_only" && !m.cfg.objectMode() {
			check := m.readPartitionRowCounts(ctx, t)
			e = check.readErr
			if e != nil {
				issueKind = rowCountError
			} else if check.mismatch != "" {
				e = fmt.Errorf("%s", check.mismatch)
			}
			if !slices.ContainsFunc(report.RowCounts, func(count TableRowCount) bool {
				return count.Table == t.TargetTable || count.Table == t.SourceTable
			}) {
				report.addRowCount(t.SourceTable, t.TargetTable, check.count, check.readErr, check.mismatch)
			}
		}
		if e == nil {
			e = ctx.Err()
		}
		if e != nil {
			t.Status = "failed"
			if ctx.Err() != nil {
				t.Status = "incomplete"
			}
			t.Error = e.Error()
			report.Tables.Failed++
			report.Tables.Items = append(report.Tables.Items, ObjectResult{Name: t.SourceTable, Stage: "verification", Error: e.Error()})
			if t.dataExecuted && (t.rowCheck == nil || t.rowCheck.count.Match) {
				report.addDataIssue(t.SourceTable, t.TargetTable, issueKind, e.Error())
			}
			for i := range report.RowCounts {
				if report.RowCounts[i].Table == t.TargetTable || report.RowCounts[i].Table == t.SourceTable {
					report.RowCounts[i].Match = false
				}
			}
		} else {
			t.Status = "succeeded"
		}
	}
}

func (m *Migrator) recheckPartitionBaseline(ctx context.Context, t *PartitionTableResult) error {
	inspector := m.writer.(target.PartitionInspector)
	counts, err := inspector.CountPartitionRows(ctx, t.TargetTable, t.Plan.Target)
	if err != nil {
		m.stopMigrationTask(ctx, err)
		return dataCheckError{rowCountError, fmt.Errorf("复核目标分区追加前行数: %w", err)}
	}
	for _, mapping := range t.Plan.Mapping {
		current, found := partitionRowCount(counts, mapping.TargetSchema, mapping.TargetName, mapping.TargetOrdinal)
		baseline, frozen := partitionRowCount(t.Baseline, mapping.TargetSchema, mapping.TargetName, mapping.TargetOrdinal)
		if !found || !frozen || current != baseline {
			return dataCheckError{verificationError, fmt.Errorf("目标分区 %s 追加前行数已变化或无法核对", mapping.TargetName)}
		}
	}

	return nil
}
