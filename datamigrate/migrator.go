// datamigrate/migrator.go
package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"
)

// Config 迁移任务配置
type Config struct {
	// Called after this run creates a table, before any data is loaded.
	OnTableCreated func(context.Context, string) `json:"-"`
	// Called synchronously per batch, possibly concurrently for different tables.
	SaveGBase8aSkippedRows func(context.Context, []GBase8aSkippedRow) error `json:"-"`
	GBase8aDistributions   map[string]target.GBase8aDistribution            `json:"gbase8a_distributions,omitempty"`
	// MigrationPurpose isolates CDC bootstrap from full partition migration.
	MigrationPurpose        string                   `json:"MigrationPurpose,omitempty"`
	OverwriteExisting       bool                     `json:"OverwriteExisting,omitempty"`
	RestrictTableDrop       bool                     `json:"RestrictTableDrop,omitempty"`
	CreateMissingOnly       bool                     `json:"create_missing_only,omitempty"`
	PGMySQLNumericOverrides []PGMySQLNumericOverride `json:"pg_mysql_numeric_overrides,omitempty"`
	// ValidateData opts ordinary data jobs into full content validation.
	ValidateData bool `json:"ValidateData,omitempty"`
	// PreparationStartedAt includes connection setup in the preparation duration.
	// Zero falls back to the start of Run; the timestamp is never persisted.
	PreparationStartedAt time.Time                  `json:"-"`
	CaptureRepair        bool                       `json:"CaptureRepair,omitempty"`
	RepairSink           func(RepairManifest) error `json:"-"`
	// RepairObjectSink synchronously saves execution progress. It requires
	// RepairSink for full checkpoints; nil retains the legacy full-save behavior.
	RepairObjectSink   func(repair.Object) error `json:"-"`
	ExcludedObjects    []ObjectRef
	ViewNames          []string
	PageSize           int
	MaxParallel        int
	IntraTableParallel int    // 单表内部分页并发数，<=1 表示串行
	OracleReadStrategy string `json:"OracleReadStrategy,omitempty"` // Oracle → GaussDB 普通表，空值沿用分页
	MySQLReadStrategy  string `json:"MySQLReadStrategy,omitempty"`  // ordinary full loads: offset (default), stream, range
	Mode               string
	Filter             string
	Content            string // "both" | "schema_only" | "data_only"，默认 "both"
	LowerCaseNames     bool
	CharInLength       bool
	UseNvarchar2       bool
	Distributed        bool     // MySQL → GaussDB: 在建表时指定 HASH 分布键
	TargetSchema       string   // 目标库 schema，为空时使用连接默认 search_path
	ChangeOwner        bool     // 迁移后将表/视图/序列的 owner 改为 TargetSchema
	TargetDBType       string   // 目标库类型；Oscar 命名策略由此字段启用
	StripViewSchemas   []string // 需从视图定义中剥离的模式名前缀(忽略大小写)
	// Oracle → PostgreSQL 系列建表，旧任务的零值按 1 倍处理。
	CharLengthMultiplier float64 `json:"CharLengthMultiplier,omitempty"`
	ScaleFixedChar       bool    `json:"ScaleFixedChar,omitempty"`
	// Objects 为"仅对象迁移"模式的对象类型白名单,取值:
	// "primary_keys" | "indexes" | "sequences" | "foreign_keys" | "comments" | "triggers"。
	// 为空时保持完整迁移流程(建表+数据+全部 Post-DDL);非空时只执行所列对象类型的 Post-DDL,
	// 跳过建表、数据迁移、行数对比。
	Objects []string
	// MigrateTriggers enables trigger migration for supported ordinary schema jobs.
	// CDC and old saved jobs leave this false; object mode selects "triggers" explicitly.
	MigrateTriggers      bool
	MigrateRoutines      bool     `json:"MigrateRoutines,omitempty"`
	RoutineNames         []string `json:"RoutineNames,omitempty"`
	PGFamilySameEndpoint bool     `json:"-"`
	// TableNames 精确表名列表(源库原始大小写)。仅对象迁移模式下作为迁移表集合,
	// 与 ListTables 结果取交集;为空则回退到 Mode+Filter 过滤。
	TableNames []string
	// New MySQL → Dameng data jobs persist their resolved strategy; an empty
	// value in an older config retains its original row-by-row behavior.
	DamengWriteStrategy string `json:"DamengWriteStrategy,omitempty"`
	// Set on new MySQL-to-Xugu jobs by the server. Older index ledgers are read-only.
	XuguIndexRepair bool `json:"XuguIndexRepair,omitempty"`
}

// objectMode 判断是否为"仅对象迁移"模式(只补主键/索引/序列/外键,不建表不迁数据)
func (c Config) objectMode() bool {
	return len(c.Objects) > 0
}

func (c Config) skipTargetConstraintChecks() bool {
	return c.Mode == "include" && c.MigrationPurpose != "cdc" && !c.objectMode() && len(c.ViewNames) == 0
}

func (c Config) requiresMatchingTables() bool {
	return !c.objectMode() && len(c.ViewNames) == 0 && (c.Mode == "include" || c.Mode == "exclude" || c.Content == "data_only")
}

// Migrator 串联三阶段迁移：DDL → 数据 → Post-DDL
type Migrator struct {
	assessment             *assessmentBuilder // non-nil only during an independent assessment
	mysqlNative            *nativeMySQLRun
	mysqlFullCopies        map[string]*mysqlFullCopy
	oracleGaussCopies      map[string]*oracleGaussCopy
	pgFamilyPlan           *PGFamilyPreflight
	sqlServerMySQLKeyLimit int
	sqlServerMySQLCopies   map[string]*sqlServerMySQLCopy
	sqlServerMySQLVersion  string
	sqlServerMySQLFold     bool
	sqlServerMySQLUnitAuto bool
	gaussKeysRead          bool
	gaussKeys              []source.IndexInfo
	gaussKeysErr           error
	gaussPreparing         bool
	gaussTableKeys         map[string][]string
	// Optional timing observer for the ordinary full-copy comparison.
	// An empty table marks the boundaries of the whole data phase.
	observeDataCopy        func(table string, start bool)
	mainMigrationFinished  bool
	oracleMySQLAuto        *TriggerAdaptationSummary
	tableState             migrationTableState
	oracleMySQL            *oracleMySQLRunState
	oracleMySQLIndexes     *oracleMySQLIndexRunState
	crossOracleRunPlan     *oraclePlan
	partitionState         *partitionRunState
	validationTables       []frozenValidationTable
	validationScopeFrozen  bool
	validationCopied       sync.Map
	preparationStartedAt   time.Time
	compatibilityFunctions *target.CompatibilityFunctionsReport
	xuguRoutineInventory   *compatibilityRoutineInventory
	mysqlPGTriggers        []preparedMySQLPGTrigger
	mysqlPGTriggerError    error
	mysqlPGSpatial         mysqlPGSpatialState
	mysqlPGIndexCatalog    *mysqlPGIndexCatalog
	mysqlDMTriggers        []preparedMySQLDamengTrigger
	mysqlDMTriggerError    error
	mysqlForeignKeyCache   *mysqlForeignKeyRunCache
	sourceDDLCache         sourceTableDDLCache
	oscarMySQLViews        []source.ViewInfo
	oscarMySQLViewsRead    bool
	oscarMySQLViewsError   error
	oscarAppendCounts      map[string]int64
	xuguPrepared           map[string]error
	xuguIdentityChecks     map[string]mysqlXuguIdentityCheck
	xuguAppendCounts       map[string]int64
	xuguRebuild            *mysqlXuguRebuild
	xuguPageSize           int
	sqlServerSource        *sqlServerSourcePlan
	repairs                *repairRecorder
	dmPlans                map[string]*damengTablePlan
	dmBlocked              map[string]bool
	dmUsable               map[string]bool
	dmSourceSchema         string
	dmSequenceBoundsLogged map[string]bool
	reader                 source.Reader
	writer                 target.Writer
	job                    *Job
	cfg                    Config
	log                    *Logger
}

// sourceTypeSetter 由 Writer 可选实现,用于接收源库类型以驱动 ValueConverter。
type sourceTypeSetter interface {
	SetSourceType(srcType string)
}

// NewMigrator 创建 Migrator
func NewMigrator(reader source.Reader, writer target.Writer, job *Job, cfg Config) *Migrator {
	if r, ok := reader.(*source.MySQLReader); ok && writer != nil && source.IsPGFamily(writer.DBType()) {
		r.UsePGColumnTypes()
	}
	if _, ok := writer.(*target.GBase8aWriter); ok {
		cfg.TargetDBType = "gbase8a"
		if cfg.Mode == "" {
			cfg.Mode = "all"
		}
		if cfg.Content == "" {
			cfg.Content = "both"
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 2000
		}
		cfg.MaxParallel = max(1, cfg.MaxParallel)
	}
	_, nativeReader := reader.(*source.MySQLReader)
	_, nativeWriter := writer.(*target.MySQLWriter)
	if nativeReader && nativeWriter && cfg.MigrationPurpose != "cdc" {
		cfg.TargetDBType = "mysql"
		if cfg.Mode == "" {
			cfg.Mode = "all"
		}
		if cfg.Content == "" {
			cfg.Content = "both"
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 20000
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
		cfg.Distributed, cfg.ChangeOwner = false, false
	}
	if reader.DBType() == "oracle" && writer.DBType() == "gaussdb" && cfg.MigrationPurpose != "cdc" {
		if cfg.PageSize <= 0 {
			cfg.PageSize = 20000
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
	}
	if reader.DBType() == "sqlserver" && writer.DBType() == "mysql" {
		if r, ok := reader.(*source.SQLServerReader); ok {
			reader = source.WrapSQLServerForMySQL(r)
		}
		cfg.TargetDBType = "mysql"
		if cfg.Mode == "" {
			cfg.Mode = "all"
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 20000
		}
	}
	if reader.DBType() == "oscar" && writer.DBType() == "dameng" {
		reader = source.WrapOscarForDameng(reader)
		cfg.TargetDBType, cfg.LowerCaseNames, cfg.ChangeOwner, cfg.Distributed = "dameng", false, false, false
		cfg.CharInLength, cfg.UseNvarchar2, cfg.IntraTableParallel = true, false, 1
		cfg.StripViewSchemas = nil
		if cfg.Mode == "" {
			cfg.Mode = "all"
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 2000
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
		if w, ok := writer.(interface{ EffectiveSchema() string }); ok {
			cfg.TargetSchema = w.EffectiveSchema()
		}
	}
	if reader.DBType() == "oscar" && writer.DBType() == "mysql" {
		cfg.TargetDBType, cfg.ChangeOwner, cfg.Distributed = "mysql", false, false
		if cfg.Mode == "" {
			cfg.Mode = "all"
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 2000
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
	}
	if r, ok := reader.(*source.OracleReader); ok && writer.DBType() == "mysql" {
		reader = source.WrapOracleForMySQL(r)
	}
	if reader.DBType() == "dameng" && writer.DBType() == "dameng" {
		cfg.TargetDBType, cfg.LowerCaseNames, cfg.ChangeOwner, cfg.Distributed = "dameng", false, false, false
		cfg.CharInLength, cfg.UseNvarchar2, cfg.StripViewSchemas = false, false, nil
		if s, ok := writer.(interface{ EffectiveSchema() string }); ok {
			cfg.TargetSchema = s.EffectiveSchema()
		}
	}
	if reader.DBType() == "oracle" && writer.DBType() == "dameng" {
		cfg.TargetDBType, cfg.LowerCaseNames, cfg.ChangeOwner, cfg.Distributed = "dameng", false, false, false
		if r, ok := reader.(*source.OracleReader); ok {
			reader = source.WrapOracleForDameng(r)
		}
		if cfg.Mode == "" {
			cfg.Mode = "all"
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 20000
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
		if s, ok := writer.(interface{ EffectiveSchema() string }); ok {
			cfg.TargetSchema = s.EffectiveSchema()
		}
	}
	if reader.DBType() == "sqlserver" && writer.DBType() == "dameng" {
		cfg.TargetDBType = "dameng"
		cfg.LowerCaseNames = false
		cfg.ChangeOwner = false
		cfg.Distributed = false
		if r, ok := reader.(*source.SQLServerReader); ok {
			reader = &source.SQLServerDamengReader{SQLServerReader: r}
		}
		if cfg.Mode == "" {
			cfg.Mode = "all"
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 20000
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
		if s, ok := writer.(interface{ EffectiveSchema() string }); ok {
			cfg.TargetSchema = s.EffectiveSchema()
		}
	}

	if _, ok := writer.(*target.SQLServerWriter); ok && cfg.TargetDBType == "" {
		cfg.TargetDBType = "sqlserver"
	}
	if cfg.TargetDBType == "sqlserver" {
		if r, ok := reader.(*source.OracleReader); ok {
			reader = source.WrapOracleForSQLServer(r)
		}
		if r, ok := reader.(*source.PostgresReader); ok {
			reader = source.WrapPostgresForSQLServer(r)
		}
		if cfg.TargetSchema == "" {
			cfg.TargetSchema = "dbo"
			if w, ok := writer.(interface{ EffectiveSchema() string }); ok && w.EffectiveSchema() != "" {
				cfg.TargetSchema = w.EffectiveSchema()
			}
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 20000
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
	}
	if cfg.TargetDBType == "oracle" {
		cfg.TargetDBType, cfg.LowerCaseNames, cfg.ChangeOwner, cfg.Distributed, cfg.CharInLength = "oracle", false, false, false, true
		if s, ok := writer.(interface{ EffectiveSchema() string }); ok {
			cfg.TargetSchema = s.EffectiveSchema()
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = 20000
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
	}
	_, nativeXugu := writer.(*target.XuguWriter)
	if (cfg.TargetDBType == "xugu" || nativeXugu) && (reader.DBType() == "mysql" || source.IsPGFamily(reader.DBType())) {
		cfg.TargetDBType, cfg.ChangeOwner, cfg.Distributed = "xugu", false, false
		if w, ok := writer.(interface{ EffectiveSchema() string }); ok && cfg.TargetSchema == "" {
			cfg.TargetSchema = w.EffectiveSchema()
		}
		if _, ok := reader.(*source.MySQLReader); ok && cfg.MySQLReadStrategy == "" {
			cfg.MySQLReadStrategy = "stream"
		}
		if cfg.Mode == "" {
			cfg.Mode = "all"
		}
		if cfg.PageSize <= 0 {
			cfg.PageSize = xuguDefaultCopyPageSize
		}
		if cfg.MaxParallel <= 0 {
			cfg.MaxParallel = 10
		}
	}
	// 若 Writer 支持,注入源库类型供其 ValueConverter 落地中立值
	if s, ok := writer.(sourceTypeSetter); ok {
		s.SetSourceType(reader.DBType())
	}
	sourceSchema := ""
	if r, ok := reader.(interface{ MigrationSchema() string }); ok {
		sourceSchema = r.MigrationSchema()
	}
	return &Migrator{
		dmSourceSchema:         sourceSchema,
		reader:                 reader,
		writer:                 writer,
		job:                    job,
		cfg:                    cfg,
		sqlServerMySQLUnitAuto: true,
		log:                    newCountingLogger(job.LogCh, job.recordDroppedLog),
	}
}

// objName only normalizes target object names; source lookups and schema/owner
// names must never pass through it. Oscar always uses uppercase identifiers.
func (m *Migrator) objName(s string) string {
	if m.isOscar() || m.isOracle() || m.isSQLServerDameng() || m.isOracleDameng() || m.isOscarDameng() {
		return strings.ToUpper(s)
	}
	if m.cfg.LowerCaseNames {
		return strings.ToLower(s)
	}
	return s
}

// stripViewSchemas 从视图定义中去除用户指定的模式名前缀(忽略大小写)。
// 用于视图跨库引用其他库的表时,目标库找不到该 schema 的场景。
func (m *Migrator) stripViewSchemas(def string) string {
	for _, s := range m.cfg.StripViewSchemas {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		// schema 名可能含点号(如 financeplatform_3.0),用 QuoteMeta 转义;
		// (?i) 忽略大小写;匹配 "<schema>." 整体前缀
		re := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(s) + `\.`)
		def = re.ReplaceAllString(def, "")
	}
	return def
}

// Run 执行完整的三阶段迁移，返回 MigrationReport；结束时不关闭 job.LogCh（由调用方关闭）
func (m *Migrator) Run(ctx context.Context) MigrationReport {
	metrics := MetricsFromContext(ctx)
	metrics.SetStage("preflight")
	if m.isGBase8a() {
		report, _ := m.executeGBase8a(ctx)
		return report
	}
	originalReader := m.reader
	defer func() { m.reader = originalReader }()
	m.resetViewMigrationState()
	m.mysqlFullCopies = nil
	if m.isMySQLFullLoad() {
		// Direct callers may omit the API defaults. A zero-capacity table
		// semaphore would block before dispatching the first writer.
		m.cfg.MaxParallel = max(1, m.cfg.MaxParallel)
		ctx = source.WithBatchedPartitionCounts(ctx)
		// Existing tables need evidence of engine and trigger visibility first.
		if m.cfg.Content != "data_only" {
			ctx = target.WithMySQLFullLoad(ctx)
		}
	}
	if m.isNativeMySQL() {
		ctx = validation.WithNativeMySQL(ctx)
		// RunSelectedViews still needs the planned SQL for its synchronous result.
		if len(m.cfg.ViewNames) == 0 {
			defer func() { m.mysqlNative = nil }()
		}
	}
	if m.reader.DBType() == "mysql" {
		m.mysqlForeignKeyCache = &mysqlForeignKeyRunCache{}
		defer func() { m.mysqlForeignKeyCache = nil }()
	}
	m.xuguRebuild, m.xuguPageSize = nil, 0
	defer func() { m.xuguRebuild, m.xuguPageSize = nil, 0 }()
	defer m.clearSourceTableDDLCache()
	m.oscarAppendCounts = nil
	m.oracleGaussCopies = nil
	m.gaussKeysRead, m.gaussKeys, m.gaussKeysErr = false, nil, nil
	m.gaussTableKeys = nil
	m.mainMigrationFinished = false
	m.mysqlPGSpatial = mysqlPGSpatialState{readOnly: m.cfg.Content == "data_only"}
	m.mysqlPGIndexCatalog = nil
	defer func() { m.mysqlPGIndexCatalog = nil }()
	m.oracleMySQLAuto = nil
	if r, ok := m.reader.(interface{ ResetOracleMySQLAutoIncrements() }); ok {
		r.ResetOracleMySQLAutoIncrements()
	}
	var cancel context.CancelCauseFunc
	ctx, cancel = context.WithCancelCause(ctx)
	defer cancel(nil)
	ctx = context.WithValue(ctx, oracleDamengTaskKey{}, cancel)
	m.oracleMySQL = nil
	m.oracleMySQLIndexes = nil
	if setter, ok := m.writer.(sourceTypeSetter); ok && m.isMySQLDameng() {
		// Index coverage belongs to this run. Object-only migrations may reuse
		// a writer without recreating any table, so reset at the run boundary.
		setter.SetSourceType(m.reader.DBType())
	}
	m.validationTables, m.validationScopeFrozen = nil, false
	defer m.closeValidationBaselines()
	m.validationCopied = sync.Map{}
	var dataValidation *validation.Report
	if m.dataValidationEnabled() {
		dataValidation = &validation.Report{Status: "incomplete"}
	}
	m.preparationStartedAt = m.cfg.PreparationStartedAt
	if m.preparationStartedAt.IsZero() {
		m.preparationStartedAt = time.Now()
	}
	defer func() { m.preparationStartedAt = time.Time{} }()

	if m.isOracleDameng() || m.isOscarDameng() {
		m.dmPlans = nil
		if writer, ok := m.writer.(damengDataNumberWriter); ok {
			writer.ConfigureDamengDataNumbers(nil)
			defer writer.ConfigureDamengDataNumbers(nil)
		}
	}
	var cross *CrossPreflight
	if m.isCrossMigration() {
		cross, m.crossOracleRunPlan = m.planCrossMigration(ctx, true)
		defer func() { m.crossOracleRunPlan = nil }()
	}
	var report MigrationReport
	if cross != nil && !cross.CanStart {
		report = newMigrationReport()
		for _, issue := range cross.Issues {
			if issue.Severity != "error" {
				continue
			}
			m.log.Errorf("迁移预检 [%s]：%s", issue.Object.Name, issue.Reason)
			if issue.Object.Kind != "view" {
				continue
			}
			name := m.objName(issue.Object.Name)
			report.Views.Total++
			report.Views.Failed++
			report.Views.Items = append(report.Views.Items, ObjectResult{ObjectKind: "view", Name: name, SourceName: issue.Object.Name, TargetName: name, TargetSchema: m.cfg.TargetSchema, Stage: "preflight", SourceDDL: issue.Definition, Error: issue.Reason})
		}
		if m.cfg.CaptureRepair && report.Views.Failed > 0 && ctx.Err() == nil {
			m.beginSelectedViewRepair(ctx)
		}
	} else {
		report = m.runWithRepair(ctx)
	}
	report.CrossPreflight = cross
	report.SpatialCapabilities = m.mysqlPGSpatial.capabilities
	m.finishPartitions(ctx, &report)
	if dataValidation != nil {
		metrics.SetStage("validation")
		report.DataValidation = dataValidation
		m.validateDataContent(ctx, &report)
		m.validatePartitionContent(ctx, &report)
	}
	if m.pgFamilyPlan != nil {
		m.finishPGFamilyTriggers(ctx, &report)
		m.pgFamilyPlan = nil
	}
	if m.mysqlNative != nil {
		m.finishNativeMySQL(ctx, &report)
	}
	m.createMySQLDamengTriggers(ctx, &report)
	m.finishDamengBusinessFunctions(ctx, &report)
	m.finalizeDamengNativeEvents(ctx, &report)
	m.recordOracleDamengTaskFailure(ctx, &report)
	if m.cfg.CaptureRepair {
		m.finishRepair(ctx, &report)
	}
	m.finishOracleMySQLAuto(&report)
	metrics.finishCounts(report.RowCounts)
	return report
}

// logPreparationComplete marks the transition into execution once per Run.
func (m *Migrator) logPreparationComplete(ctx context.Context) {
	if m.preparationStartedAt.IsZero() || ctx.Err() != nil {
		return
	}
	m.log.Infof("准备阶段完成，总耗时 %s", time.Since(m.preparationStartedAt).Round(time.Millisecond))
	m.preparationStartedAt = time.Time{}
}

func (m *Migrator) runWithRepair(ctx context.Context) MigrationReport {
	if m.isNativeMySQL() {
		return m.runNativeMySQL(ctx)
	}
	if m.isPGFamilyMigration() {
		return m.runPGFamily(ctx)
	}
	if m.isPGOracle() {
		return m.runPGOracle(ctx)
	}
	if m.isDamengNative() {
		return m.runDamengNative(ctx)
	}
	if m.oracleMySQLSchemaMode() {
		return m.runOracleMySQL(ctx)
	}
	if m.isOraclePGSQLServer() {
		plan := m.prepareSQLServerSource(ctx)
		if plan.versionError != nil || isMigrationTaskError(plan.sequenceError) {
			return m.runSQLServer(ctx)
		}
	}
	m.dmSequenceBoundsLogged = nil
	if m.isPGMySQL() {
		m.log.Info("正在生成迁移计划…")
	}
	if !(m.isOraclePGSQLServer() || m.isCrossOracle()) || len(m.cfg.ViewNames) == 0 {
		if m.isXuguMigration() && !m.cfg.objectMode() && len(m.cfg.ViewNames) == 0 {
			if !m.checkXuguMigration(ctx) {
				return newMigrationReport()
			}
			if !m.prepareXuguPageSize(ctx) {
				return newMigrationReport()
			}
		} else if p := m.preparePartitionsForRun(ctx); p.FatalError != "" || !p.CanStart && len(p.Tables) > 0 && !m.isOscarMySQL() && !m.isOscarDameng() {
			if p.FatalError != "" {
				m.log.Errorf("任务终止，迁移预检失败：%s", p.FatalError)
			} else {
				m.log.Error("任务终止，迁移预检后没有可执行的表")
			}
			return newMigrationReport()
		}
	}
	m.mysqlPGTriggers, m.mysqlPGTriggerError = nil, nil
	m.prepareMySQLPGTriggers(ctx)
	if m.mysqlDMTriggerRequested() {
		m.dmPlans, m.dmUsable, m.dmBlocked = nil, nil, nil
	}
	m.mysqlDMTriggers, m.mysqlDMTriggerError = nil, nil
	m.prepareMySQLDamengTriggers(ctx)
	if !m.cfg.CaptureRepair {
		report := m.run(ctx)
		report.CompatibilityFunctions = m.compatibilityFunctions
		return report
	}
	m.beginRepair(ctx)
	if m.isOracleDameng() && ctx.Err() != nil {
		return newMigrationReport()
	}
	if m.repairs.sinkErr != nil {
		report := newMigrationReport()
		report.CompatibilityFunctions = m.compatibilityFunctions
		report.Tables.Total = 1
		report.Tables.Failed = 1
		report.Tables.Items = append(report.Tables.Items, ObjectResult{Name: "修复记录持久化", Error: m.repairs.sinkErr.Error()})
		return report
	}
	report := m.run(ctx)
	report.CompatibilityFunctions = m.compatibilityFunctions
	return report
}

func (m *Migrator) run(ctx context.Context) (report MigrationReport) {
	if m.isSQLServer() {
		return m.runSQLServer(ctx)
	}
	if m.isOracle() {
		return m.runOracle(ctx)
	}
	if m.isPGMySQL() {
		return m.runPGMySQL(ctx)
	}
	report = newMigrationReport()
	start := time.Now()

	// New opt-in results distinguish installed triggers from historical inventories.
	if m.mysqlDMTriggerRequested() {
		m.initializeMySQLDamengTriggerReport(&report)
	} else if m.mysqlPGTriggerRequested() {
		m.initializeMySQLPGTriggerReport(&report)
	} else if count, err := m.reader.GetTriggerCount(ctx); err != nil {
		if m.stopOracleDamengTask(ctx, err) {
			return report
		}
		report.Triggers.Total = -1
	} else {
		report.Triggers.Total = count
	}
	if m.isOscarMySQL() {
		m.recordOscarManualObjects(ctx, &report)
	}

	if err := ctx.Err(); err != nil {
		m.log.Warn("任务已取消")
		return report
	}

	allTables, err := m.migrationTables(ctx)
	if err != nil {
		if m.stopOracleDamengTask(ctx, err) {
			return report
		}
		m.log.Errorf("获取表列表失败: %v", err)
		report.Tables.Total++
		report.Tables.Failed++
		report.Tables.Items = append(report.Tables.Items, ObjectResult{Name: "源表列表", Error: err.Error()})
		return report
	}
	var tables []string
	if m.cfg.objectMode() && len(m.cfg.TableNames) > 0 {
		// 仅对象模式且指定了精确表名:与源库实际表取交集,过滤脏数据
		allSet := make(map[string]bool, len(allTables))
		for _, t := range allTables {
			allSet[t] = true
		}
		for _, t := range m.cfg.TableNames {
			if allSet[t] {
				tables = append(tables, t)
			}
		}
	} else {
		tables = FilterTables(allTables, m.cfg.Mode, m.cfg.Filter)
	}
	if len(tables) == 0 && m.cfg.requiresMatchingTables() {
		m.freezeDataValidation(ctx, nil)
		const reason = "迁移范围内没有可执行的表"
		report.Tables.Total, report.Tables.Failed = 1, 1
		report.Tables.Items = append(report.Tables.Items, ObjectResult{Name: "迁移范围", Stage: "preflight", Error: reason})
		m.log.Error(reason)
		return report
	}
	m.initializeOracleMySQLAuto(ctx, tables)
	m.preflightMigrationNames(tables)
	if m.isSQLServerMySQL() && !m.cfg.objectMode() && m.cfg.Content != "schema_only" {
		m.prepareSQLServerMySQLCopies(ctx, tables, &report)
		if ctx.Err() != nil {
			return report
		}
	}
	if m.isOscarMySQL() {
		m.preflightOscarMySQLTables(ctx, tables, &report)
		if ctx.Err() != nil {
			return report
		}
	}
	if m.isOscar() {
		if err := m.preflightOscarNames(ctx, tables, allTables); err != nil {
			m.log.Errorf("Oscar 对象命名预检失败，未执行目标 DDL: %v", err)
			report.Tables.Total = len(tables)
			recordOscarPreflightError(&report, err)
			return report
		}
	}

	tablesFailed := m.prepareDamengColumns(ctx, tables, &report)
	if m.isXuguMigration() {
		m.prepareXuguRun(ctx, tables, &report)
		if ctx.Err() != nil {
			return report
		}
	}
	if m.isOscarDameng() && m.cfg.Content == "data_only" && !m.cfg.objectMode() {
		m.preflightOscarDamengAppend(ctx, tables, tablesFailed, &report)
		if ctx.Err() != nil {
			return report
		}
	}
	m.preflightOracleMySQLAutoExisting(ctx, tables, &report, tablesFailed)
	for _, table := range tables {
		if tablesFailed[table] {
			m.blockMigrationTable(table, "preflight", fmt.Errorf("源表预检失败"))
		}
		if err := m.migrationTableError(table); err != nil && !tablesFailed[table] {
			tablesFailed[table] = true
			report.Tables.Failed++
			result := ObjectResult{Name: table, Stage: "preflight", Error: err.Error()}
			if m.isMySQLXugu() || m.isOscarMySQL() || m.isOscarDameng() {
				result.SourceDDL = m.oscarSourceTableDDL(ctx, table)
			}
			report.Tables.Items = append(report.Tables.Items, result)
		}
	}
	if len(tables) > 0 && m.cfg.Content == "data_only" && m.isMySQLDameng() {
		for _, table := range tables {
			if tablesFailed[table] {
				continue
			}
			if err := target.CheckMySQLDamengLoadTriggers(ctx, m.writer, strings.ToUpper(table)); err != nil {
				tablesFailed[table] = true
				report.Data.Failed++
				report.Data.Items = append(report.Data.Items, ObjectResult{Name: table, Stage: "preflight", Error: err.Error()})
				m.log.Errorf("目标触发器检查 [%s]，未复制该表数据: %v", table, err)
			}
		}
	}
	if m.isOracleDameng() && (ctx.Err() != nil || !m.preflightOracleDameng(ctx, tables, &report, tablesFailed)) {
		report.Tables.Total = max(len(tables), report.Tables.Total)
		return report
	}
	if m.isSQLServerDameng() && !m.preflightSQLServerDameng(ctx, tables, &report) {
		report.Tables.Total = len(tables)
		return report
	}
	if m.canPlanDamengDataNumbers() && !m.preflightDamengDataNumberValues(ctx, tables, tablesFailed, &report) {
		return report
	}
	if m.cfg.Content == "data_only" || m.cfg.objectMode() {
		for _, table := range tables {
			if !tablesFailed[table] {
				m.recordDamengRepairs(&report, table, "reused")
			}
		}
	}
	for _, table := range tables {
		if m.migrationTableBlocked(table) || m.dmBlocked[table] {
			tablesFailed[table] = true
			if !m.migrationTableBlocked(table) {
				err := fmt.Errorf("源表预检失败")
				for _, item := range report.Tables.Items {
					if item.Name == table {
						err = fmt.Errorf("%s", item.Error)
						break
					}
				}
				m.blockMigrationTable(table, "preflight", err)
			}
		}
	}
	if m.canPlanDamengDataNumbers() && len(tables) > 0 && len(tablesFailed) == len(tables) {
		report.Tables.Total = len(tables)
		m.log.Error("本次预检后没有可迁移的表")
		return report
	}
	if m.cfg.Content == "data_only" && !m.cfg.objectMode() {
		if !m.preflightMySQLPGSpatialData(ctx, tables, &report, tablesFailed) {
			return report
		}
		if m.reader.DBType() == "mysql" && source.IsPGFamily(m.writer.DBType()) {
			ready := slices.DeleteFunc(slices.Clone(tables), func(table string) bool {
				return tablesFailed[table] || m.migrationTableBlocked(table)
			})
			names := m.mysqlPGTargetTables(ready)
			if err := target.CheckMySQLPGLoadTriggers(ctx, m.writer, names); err != nil {
				var conflicts *target.MySQLPGLoadTriggerConflicts
				if !errors.As(err, &conflicts) {
					report.Data.Total, report.Data.Failed = 1, 1
					report.Data.Items = append(report.Data.Items, ObjectResult{Name: "目标触发器检查", Stage: "preflight", Error: err.Error()})
					m.log.Errorf("目标触发器检查失败，未复制数据: %v", err)
					return report
				}
				for _, table := range ready {
					name := m.objName(table)
					if _, found := conflicts.Tables[name]; found {
						err := conflicts.TableError(name)
						tablesFailed[table] = true
						m.blockMigrationTable(table, "preflight", err)
						report.Data.Failed++
						report.Data.Items = append(report.Data.Items, ObjectResult{Name: table, Stage: "preflight", Error: err.Error()})
						m.log.Errorf("目标触发器检查 [%s]，未复制该表数据: %v", table, err)
					}
				}
			}
		}
	}
	ctx = m.prepareMySQLFullCopies(ctx, tables, tablesFailed)
	m.prepareOracleGaussCopies(tables, tablesFailed)
	m.freezeDataValidation(ctx, tables)

	// 仅对象迁移模式:跳过建表、数据迁移、行数对比,只执行 Post-DDL
	if m.cfg.objectMode() {
		if !m.isPGXugu() {
			if err := m.prepareCompatibilityFunctions(ctx); err != nil && ctx.Err() != nil {
				return report
			}
		}
		m.log.Infof("开始对象迁移任务,共 %d 张表,对象类型: %s", len(tables), strings.Join(m.cfg.Objects, ", "))
		report.Tables.Total = len(tables)
		m.logPreparationComplete(ctx)
		MetricsFromContext(ctx).SetStage("objects")
		m.log.Info("=== 创建所选对象 ===")
		m.createPostDDL(ctx, &report, tables, allTables, nil)
		m.createMySQLPGTriggers(ctx, &report)
		if m.isPGXugu() {
			if err := m.preparePGXuguCompatibilityFunctions(ctx, tables); err != nil && ctx.Err() != nil {
				return report
			}
		}
		elapsed := time.Since(start).Round(time.Second)
		m.log.Donef("对象迁移完成,耗时 %s", elapsed)
		return report
	}

	m.log.Infof("开始迁移任务，共 %d 张表，pageSize=%d，maxParallel=%d，intraTableParallel=%d",
		len(tables), m.copyPageSize(), m.cfg.MaxParallel, m.cfg.IntraTableParallel)

	report.Tables.Total = len(tables)

	skipSchema := m.cfg.Content == "data_only"
	skipData := m.cfg.Content == "schema_only"
	if len(tables) > 0 && m.reader.DBType() == "mysql" && m.writer.DBType() == "dameng" {
		m.log.Warn("MySQL → 达梦: 日期列的零日期默认值和零日期数据统一替换为 1900-01-01 00:00:00，保留 NOT NULL 约束")
	}

	// Freeze every table-local plan before the first DROP, so retained target
	// dependencies can be checked against the final executable set.
	preparedDDL := map[string][]dialect.Statement{}
	preparedText := map[string]string{}
	completed := map[string]bool{}
	schemaOrder := tables
	if !skipSchema {
		for _, table := range tables {
			if tablesFailed[table] || m.migrationTableBlocked(table) {
				tablesFailed[table] = true
				continue
			}
			stmts, ddl, err := m.buildCreateTableDDL(ctx, table)
			if err != nil {
				if m.stopMigrationTask(ctx, err) {
					return report
				}
				m.blockMigrationTable(table, "preflight", err)
				tablesFailed[table] = true
				if m.dmBlocked != nil {
					m.dmBlocked[table] = true
				}
				report.Tables.Failed++
				result := objectResultForError(table, ddl, err)
				result.Stage = "preflight"
				if m.isMySQLXugu() || m.isOscarMySQL() || m.isOscarDameng() {
					result.SourceDDL = m.oscarSourceTableDDL(ctx, table)
				}
				report.Tables.Items = append(report.Tables.Items, result)
				m.log.Errorf("生成建表 DDL 失败 [%s]: %v", table, err)
				continue
			}
			preparedDDL[table], preparedText[table] = stmts, ddl
		}
		if m.restrictTableDrop() && len(tables) > 1 {
			fks, err := m.readSourceForeignKeys(ctx)
			if m.stopMigrationTask(ctx, err) {
				return report
			}
			if err == nil {
				schemaOrder = orderSelectedTableDrops(tables, fks)
			}
		}
		if m.isPGXugu() && !m.cfg.skipTargetConstraintChecks() {
			schemaOrder = m.partitionState.pgXuguOrder
		} else if m.isMySQLXugu() {
			schemaOrder = m.prepareMySQLXuguRebuild(ctx, schemaOrder, preparedText, &report)
			defer func() { m.restoreMySQLXuguViews(ctx, &report) }()
		} else if !m.protectRetainedMigrationTables(ctx, tables, &report) {
			return report
		}
	}
	if len(tables) > 0 && !slices.ContainsFunc(tables, func(table string) bool {
		return !tablesFailed[table] && !m.migrationTableBlocked(table)
	}) {
		m.log.Error("迁移预检后没有可执行的表")
		return report
	}
	if !m.isPGXugu() {
		if err := m.prepareCompatibilityFunctions(ctx); err != nil && ctx.Err() != nil {
			return report
		}
	}
	m.logPreparationComplete(ctx)
	m.planSchemaMetrics(ctx, len(preparedDDL))
	if skipSchema {
		m.log.Info("=== Phase 1: 跳过创建表结构（仅迁移数据行模式）===")
	} else {
		m.log.Info("=== Phase 1: 创建表结构 ===")
		for _, table := range schemaOrder {
			if tablesFailed[table] || m.migrationTableBlocked(table) {
				tablesFailed[table] = true
				continue
			}
			if ctx.Err() != nil {
				return report
			}
			stmts, ddl := preparedDDL[table], preparedText[table]
			if err := m.releaseMySQLXuguDependencies(ctx, table, completed); err != nil {
				if m.stopMigrationTask(ctx, err) {
					return report
				}
				m.reportMySQLXuguBlockedTable(&report, table, ddl, err)
				tablesFailed[table] = true
				continue
			}
			err := m.repairTable(ctx, table, stmts)
			if err == nil && m.isPGXugu() {
				if verifier, ok := m.writer.(interface {
					VerifyPGXuguIdentityKey(context.Context, string) error
				}); ok {
					err = verifier.VerifyPGXuguIdentityKey(ctx, m.objName(table))
				}
			}
			if err != nil {
				if m.stopOracleDamengTask(ctx, err) {
					return report
				}
				err = m.explainMySQLXuguDropFailure(ctx, table, err)
				m.blockMigrationTable(table, "execute", err)
				m.retainMySQLXuguViews(table, err)
				m.log.Errorf("创建表失败 [%s]: %v", table, err)
				tablesFailed[table] = true
				if m.dmBlocked != nil {
					m.dmBlocked[table] = true
				}
				report.Tables.Failed++
				result := (ObjectResult{Name: table, Stage: "execute", DDL: ddl, Error: err.Error()}).withDriverError(err)
				if m.isMySQLXugu() || m.isOscarDameng() {
					result.SourceDDL = m.oscarSourceTableDDL(ctx, table)
				}
				report.Tables.Items = append(report.Tables.Items, result)
				if !m.isXuguMigration() && !m.protectRetainedMigrationTables(ctx, tables, &report, completed) {
					return report
				}
				continue
			}
			if m.cfg.OnTableCreated != nil {
				m.cfg.OnTableCreated(ctx, table)
			}
			m.log.DDLf("创建表 %s ... OK", table)
			report.Tables.Success++
			completed[table] = true
			m.recordDamengRepairs(&report, table, "applied")
			if m.cfg.ChangeOwner && m.cfg.TargetSchema != "" {
				if err := m.repairOwner(ctx, "TABLE", m.objName(table), m.cfg.TargetSchema); err != nil {
					m.log.Warnf("修改表 owner 失败 [%s]: %v", table, err)
				}
			}
		}
	}

	for _, table := range tables {
		if m.migrationTableBlocked(table) {
			tablesFailed[table] = true
		}
	}
	// Phase 2: 迁移数据（并发）
	report.Data.Total = len(tables) - len(tablesFailed)
	if len(tables) > 0 && m.cfg.Content == "data_only" && (m.isMySQLDameng() || m.isMySQLPGSpatial() || m.isOscarDameng()) {
		report.Data.Total += report.Data.Failed
	}
	if skipData {
		m.log.Info("=== Phase 2: 跳过迁移数据（仅创建表结构模式）===")
	} else {
		m.log.Info("=== Phase 2: 迁移数据 ===")
		planCopyMetrics(ctx, tables, func(name string) bool { return !tablesFailed[name] })
		if m.observeDataCopy != nil {
			m.observeDataCopy("", true)
		}
		sem := make(chan struct{}, m.cfg.MaxParallel)
		var wg sync.WaitGroup
		var mu sync.Mutex
		dataFailed := map[string]bool{}

		order := tables
		var waitBefore map[string]bool
		if m.isPGXugu() && skipSchema && m.partitionState.pgSnapshot != nil {
			order, waitBefore = pgXuguAppendOrder(tables, m.partitionState.pgSnapshot)
		}
	dataLoop:
		for _, table := range order {
			if waitBefore[table] {
				wg.Wait()
			}
			if tablesFailed[table] {
				continue
			}
			if ctx.Err() != nil {
				m.log.Warn("任务已取消")
				break
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break dataLoop
			}
			if ctx.Err() != nil {
				<-sem
				break
			}
			wg.Add(1)
			go func(tbl string) {
				defer wg.Done()
				defer func() { <-sem }()
				if m.observeDataCopy != nil {
					m.observeDataCopy(tbl, true)
					defer m.observeDataCopy(tbl, false)
				}
				err := m.migrateTableData(ctx, tbl)
				mu.Lock()
				if err == nil {
					m.markDataValidationCopied(tbl)
					report.Data.Success++
				} else if !m.isOracleDameng() || ctx.Err() == nil {
					firstErr := err.Error()
					report.Data.Failed++
					item := objectResultForError(tbl, "", err)
					if state := m.oracleGaussCopies[tbl]; state != nil {
						item.CommittedRows, item.FailedPage = state.committed, state.failedPage
					} else if m.hasPartitionPlan(tbl) && m.isOracleGaussCopy() {
						part := m.partitionState.tables[tbl]
						item.CommittedRows, item.FailedPage = part.CommittedRows, part.failedPage
					}
					if copy := m.mysqlFullCopies[tbl]; copy != nil {
						item.CommittedRows, item.FailedPage = copy.committed, copy.failedBatch
					}
					if copy := m.sqlServerMySQLCopies[tbl]; copy != nil {
						item.CommittedRows, item.FailedPage = copy.committed, copy.failedBatch
					}
					if m.isXuguMigration() {
						item = m.xuguCopyFailure(ctx, tbl, err)
					}
					if m.isMySQLDameng() && copyIssueKind(err) == copyError {
						schema := m.cfg.TargetSchema
						if w, ok := m.writer.(interface{ EffectiveSchema() string }); ok {
							schema = w.EffectiveSchema()
						}
						item.SuggestMySQLDamengLongRow(schema, m.objName(tbl), completed[tbl])
					}
					report.Data.Items = append(report.Data.Items, item)
					report.addDataFailure(tbl, m.objName(tbl), copyIssueKind(err), err)
					dataFailed[tbl] = true
					m.blockMigrationTable(tbl, "data", fmt.Errorf("%s", firstErr))
				}
				mu.Unlock()
			}(table)
		}
		wg.Wait()
		if m.observeDataCopy != nil {
			m.observeDataCopy("", false)
		}
		for table := range dataFailed {
			tablesFailed[table] = true
			if m.dmBlocked != nil {
				m.dmBlocked[table] = true
			}
		}
	}

	if ctx.Err() != nil {
		return report
	}

	// Phase 3: Post-DDL（串行）
	if skipSchema {
		m.log.Info("=== Phase 3: 跳过创建序列、索引、外键、视图（仅迁移数据行模式）===")
		if m.isSQLServerDameng() || m.isOscarMySQL() || m.isOscarDameng() {
			originalObjects := m.cfg.Objects
			m.cfg.Objects = []string{"sequences"}
			m.createPostDDL(ctx, &report, tables, allTables, nil)
			m.cfg.Objects = originalObjects
		}
		if m.isOracleDameng() {
			m.calibrateOracleDameng(ctx, &report, tables)
		}
	} else {
		MetricsFromContext(ctx).SetStage("objects")
		m.log.Info("=== Phase 3: 创建序列、索引、外键、视图 ===")
		m.createPostDDL(ctx, &report, tables, allTables, completed)
	}
	if ctx.Err() != nil {
		return report
	}

	// Phase 4: 行数对比（并发，仅对数据迁移成功的表）
	if skipData {
		m.log.Info("=== Phase 4: 跳过行数对比（未迁移数据）===")
	} else {
		MetricsFromContext(ctx).SetStage("validation")
		m.log.Info("=== Phase 4: 行数对比 ===")
		var successTables []string
		for _, table := range tables {
			if !tablesFailed[table] {
				successTables = append(successTables, table)
			}
		}
		type countResult struct {
			count  TableRowCount
			err    error
			detail string
		}
		rowCounts := make([]countResult, len(successTables))
		var rcWg sync.WaitGroup
		rcSem := make(chan struct{}, m.cfg.MaxParallel)
	rowCountLoop:
		for i, table := range successTables {
			select {
			case rcSem <- struct{}{}:
			case <-ctx.Done():
				break rowCountLoop
			}
			if ctx.Err() != nil {
				<-rcSem
				break
			}
			rcWg.Add(1)
			go func(idx int, tbl string) {
				defer rcWg.Done()
				defer func() { <-rcSem }()
				dstTable := m.objName(tbl)
				m.log.Infof("开始行数校验 [%s]", tbl)
				if check := m.partitionCheckForTable(ctx, tbl); check != nil {
					m.stopOracleDamengTask(ctx, check.readErr)
					rowCounts[idx] = countResult{count: check.count, err: check.readErr, detail: check.mismatch}
					return
				}
				srcCount, srcErr := m.reader.CountRows(ctx, tbl)
				if m.stopOracleDamengTask(ctx, srcErr) {
					rowCounts[idx].err = countReadError(srcErr, nil)
					return
				}
				dstCount, dstErr := m.writer.CountRows(ctx, dstTable)
				if m.stopOracleDamengTask(ctx, dstErr) {
					rowCounts[idx].err = countReadError(srcErr, dstErr)
					return
				}
				rc := TableRowCount{Table: dstTable}
				var detail string
				if srcErr == nil && dstErr == nil {
					rc.Src = srcCount
					rc.Dst = dstCount
					if copy := m.sqlServerMySQLCopies[tbl]; copy != nil {
						rc.Dst -= copy.baseline
					} else if (m.isOscarMySQL() || m.isOscarDameng()) && skipSchema && m.mysqlFullCopies[tbl] == nil {
						rc.Dst -= m.oscarAppendCounts[tbl]
					} else if m.isOracleDameng() && m.hasDamengDataNumbers(tbl) {
						rc.Dst -= m.dmPlans[tbl].numberBaseline
					} else if m.isXuguMigration() && skipSchema {
						rc.Dst -= m.xuguAppendCounts[tbl]
					}
					rc.Match = rc.Src == rc.Dst
					if state := m.oracleGaussCopies[tbl]; state != nil {
						rc.Dst -= state.baseline
						rc.Match = rc.Src == rc.Dst && rc.Src == state.committed
						if !rc.Match {
							detail = fmt.Sprintf("源=%d 已提交=%d 目标新增=%d 追加前=%d", rc.Src, state.committed, rc.Dst, state.baseline)
						}
					}
					if copy := m.mysqlFullCopies[tbl]; copy != nil {
						detail = copy.check(&rc)
					}
					if copy := m.sqlServerMySQLCopies[tbl]; copy != nil && (copy.committed != rc.Src || !rc.Match) {
						rc.Match = false
						detail = fmt.Sprintf("源=%d 已提交=%d 目标新增=%d 追加前=%d", rc.Src, copy.committed, rc.Dst, copy.baseline)
					}
					if m.isPGXugu() && m.partitionState.tables[tbl].committed != rc.Src {
						rc.Match = false
						detail = fmt.Sprintf("源=%d 已提交=%d 目标新增=%d", rc.Src, m.partitionState.tables[tbl].committed, rc.Dst)
					}
					if m.hasDamengDataNumbers(tbl) {
						if committed := m.dmPlans[tbl].numberCommitted; committed != rc.Src {
							rc.Match = false
							detail = fmt.Sprintf("源=%d 已提交=%d 目标新增=%d", rc.Src, committed, rc.Dst)
						}
					}
					if !rc.Match {
						if detail == "" {
							detail = fmt.Sprintf("源=%d 目标=%d", rc.Src, rc.Dst)
						}
						m.log.Warnf("行数不一致 [%s] %s", tbl, detail)
					} else {
						m.log.Dataf("行数校验 [%s]: 源=%d 目标=%d ... OK", tbl, rc.Src, rc.Dst)
					}
				} else if srcErr != nil {
					m.log.Errorf("读取源表行数失败 [%s]: %v", tbl, srcErr)
				} else {
					m.log.Errorf("读取目标表行数失败 [%s]: %v", tbl, dstErr)
				}
				rowCounts[idx] = countResult{count: rc, err: countReadError(srcErr, dstErr), detail: detail}
			}(i, table)
		}
		rcWg.Wait()
		for i, result := range rowCounts {
			if result.count.Table != "" {
				report.addRowCount(successTables[i], result.count.Table, result.count, result.err, result.detail)
			} else if result.err != nil {
				report.addDataIssue(successTables[i], m.objName(successTables[i]), rowCountError, result.err.Error())
			}
		}
	}
	if ctx.Err() != nil {
		return report
	}

	// Install business triggers after historical data and row-count validation.
	if (m.oracleMySQLAuto != nil || m.isSQLServerMySQL()) && skipSchema {
		for _, rc := range report.RowCounts {
			if !rc.Match {
				for _, table := range tables {
					if m.objName(table) == rc.Table {
						m.blockMigrationTable(table, "validation", fmt.Errorf("行数校验未通过，未校准自增起点"))
					}
				}
			}
		}
		original := m.cfg.Objects
		m.cfg.Objects = []string{"sequences"}
		m.createPostDDL(ctx, &report, tables, allTables, nil)
		m.cfg.Objects = original
	}
	m.createMySQLPGTriggers(ctx, &report)
	if m.isPGXugu() {
		if err := m.preparePGXuguCompatibilityFunctions(ctx, tables); err != nil && ctx.Err() != nil {
			return report
		}
	}
	elapsed := time.Since(start).Round(time.Second)
	m.logMigrationCompletion("迁移完成：成功 %d 张，失败 %d 张，耗时 %s",
		report.Data.Success, report.Tables.Failed+report.Data.Failed, elapsed)
	m.mainMigrationFinished = true
	return report
}

// buildCreateTableDDL 通过目标方言生成建表 DDL。
func (m *Migrator) buildCreateTableDDL(ctx context.Context, table string) ([]dialect.Statement, string, error) {
	var info *source.TableDDLInfo
	var err error
	if p := m.dmPlans[table]; p != nil {
		info = p.target
	} else {
		info, err = m.sourceTableDDLInfo(ctx, table)
	}
	if err != nil {
		return nil, "", err
	}
	if info == nil || len(info.Columns) == 0 {
		return nil, "", fmt.Errorf("表 %s 缺少列元数据", table)
	}
	opt := m.cfg.columnTypeOptions()
	stmts, err := m.baseCreateTableStatements(ctx, table, info, opt)
	if err != nil {
		return nil, "", err
	}
	stmts, err = m.partitionStatements(table, stmts)
	if err != nil {
		return nil, "", err
	}
	ddl := dialect.JoinSQL(stmts)
	if m.isOscarDameng() {
		if w, ok := m.writer.(interface {
			PrepareOscarDameng(context.Context, *source.TableDDLInfo) error
		}); ok {
			if err := w.PrepareOscarDameng(ctx, info); err != nil {
				return nil, ddl, err
			}
		}
	}
	return stmts, ddl, nil
}

// migrateTableData retains the failing operation when a pre-copy check fails.
func (m *Migrator) migrateTableData(ctx context.Context, table string) error {
	ctx, finish := startTableCopy(ctx, table)
	defer finish()
	if m.hasPartitionPlan(table) {
		return m.migratePartitionData(ctx, table)
	}
	if m.isOracleGaussCopy() {
		return m.copyOracleGaussTable(ctx, table)
	}
	if m.isSQLServerMySQL() {
		return m.copySQLServerMySQLTable(ctx, table)
	}
	if m.isPGXugu() {
		return m.copyPGXuguTable(ctx, table)
	}
	if m.isOscarMySQL() {
		return m.migrateOscarMySQLTable(ctx, table)
	}
	if state := m.mysqlFullCopies[table]; state != nil {
		return m.copyMySQLFullTable(ctx, table, state)
	}
	if m.isOscarDameng() {
		return m.migrateOscarDamengTable(ctx, table)
	}
	if m.isOracleDameng() && m.hasDamengDataNumbers(table) {
		return m.migrateOracleDamengNumberTable(ctx, table)
	}
	if m.isCrossMigration() {
		if reader, ok := m.reader.(interface {
			StreamCrossRows(context.Context, string, int, func([]string, []string, [][]any) error) error
		}); ok {
			page := 0
			err := reader.StreamCrossRows(ctx, table, max(1, m.copyPageSize()), func(cols, types []string, rows [][]any) error {
				page++
				mapped := make([]string, len(cols))
				for i, c := range cols {
					mapped[i] = m.targetColumn(table, c)
				}
				if err := m.copyTableBatch(ctx, m.objName(table), mapped, types, rows); err != nil {
					return fmt.Errorf("表 %s 第 %d 页写入失败: %w", table, page, err)
				}
				m.log.Dataf("迁移 %s: 第 %d 页 (%d 行) ... OK", table, page, len(rows))
				return nil
			})
			if err != nil {
				m.stopMigrationTask(ctx, err)
				return err
			}
			return nil
		}
	}
	if m.reader.DBType() == "mysql" && m.cfg.MigrationPurpose != "cdc" && m.cfg.MySQLReadStrategy != "" && m.cfg.MySQLReadStrategy != "offset" {
		return m.migrateMySQLScan(ctx, table)
	}
	return m.migratePagedTable(ctx, table)
}

func (m *Migrator) migratePagedTable(ctx context.Context, table string) error {
	pks, err := m.reader.GetPrimaryKey(ctx, table)
	if err != nil {
		m.stopOracleDamengTask(ctx, err)
		m.log.Errorf("获取主键失败 [%s]: %v", table, err)
		return err
	}
	if m.cfg.IntraTableParallel <= 1 {
		return m.migrateTableDataSerial(ctx, table, pks)
	}
	start := time.Now()
	totalRows, err := m.reader.CountRows(ctx, table)
	if state := oracleCopyFromContext(ctx); state != nil {
		state.countTime = time.Since(start)
	}
	if err != nil {
		m.stopOracleDamengTask(ctx, err)
		m.log.Errorf("获取行数失败 [%s]: %v", table, err)
		return dataCheckError{rowCountError, countReadError(err, nil)}
	}
	MetricsFromContext(ctx).knownTableRows(totalRows)
	return m.migrateTableDataParallel(ctx, table, pks, totalRows)
}

func (m *Migrator) hasPartitionPlan(table string) bool {
	return m.partitionState != nil && m.partitionState.tables[table] != nil && m.partitionState.tables[table].Plan != nil
}

// Partition copies have their own writer call in migratePartitionData.
func (m *Migrator) copyTableBatch(ctx context.Context, table string, cols, types []string, rows [][]interface{}) error {
	if err := m.writeTableBatch(ctx, table, cols, types, rows); err != nil {
		return err
	}
	MetricsFromContext(ctx).committed(rows)
	return nil
}

func (m *Migrator) writeTableBatch(ctx context.Context, table string, cols, types []string, rows [][]interface{}) error {
	strategy := m.cfg.DamengWriteStrategy
	if strategy == "" || strategy == "row" || m.cfg.MigrationPurpose == "cdc" || !m.isMySQLDameng() {
		return m.writer.CopyData(ctx, table, cols, types, rows)
	}
	if strategy != "batch" {
		return fmt.Errorf("未知达梦写入策略 %q", strategy)
	}
	writer, ok := m.writer.(interface {
		CopyMySQLBatchData(context.Context, string, []string, []string, [][]interface{}) error
	})
	if !ok {
		return fmt.Errorf("目标 Writer 不支持 MySQL 到达梦的批量写入")
	}
	return writer.CopyMySQLBatchData(ctx, table, cols, types, rows)
}

// migrateTableDataSerial 串行分页迁移单张表
func (m *Migrator) migrateTableDataSerial(ctx context.Context, table string, pks []string) error {
	pageSize := int64(m.copyPageSize())
	var offset int64
	for {
		pageNum := offset/pageSize + 1
		if ctx.Err() != nil {
			return errors.New("任务已取消")
		}
		cols, colTypes, rows, err := m.readCopyPage(ctx, table, pks, offset, pageSize)
		if err != nil {
			if state := oracleCopyFromContext(ctx); state != nil {
				state.failedPage = int(pageNum)
			}
			m.stopOracleDamengTask(ctx, err)
			m.log.Errorf("读取数据失败 [%s] 第 %d 页: %v", table, pageNum, err)
			if oracleCopyFromContext(ctx) != nil || m.isOracle() || m.isSQLServer() || m.isOracleDameng() {
				return fmt.Errorf("表 %s 第 %d 页读取失败: %w", table, pageNum, err)
			}
			return err
		}
		if len(rows) == 0 {
			if offset == 0 {
				m.log.Dataf("迁移 %s: 空表 ... OK", table)
			}
			break
		}
		dstTable := m.objName(table)
		dstCols := make([]string, len(cols))
		for i, c := range cols {
			dstCols[i] = m.targetColumn(table, c)
		}
		if err := m.writeCopyPage(ctx, dstTable, dstCols, colTypes, rows); err != nil {
			if state := oracleCopyFromContext(ctx); state != nil {
				state.failedPage = int(pageNum)
			}
			m.stopOracleDamengTask(ctx, err)
			message := fmt.Sprintf("表 %s 第 %d 页写入失败: %s", table, pageNum, formatDataWriteError(err))
			m.log.Errorf("%s", message)
			return dataDiagnosticError{message: message, cause: err}
		}
		m.log.Dataf("迁移 %s: 第 %d 页 (%d 行) ... OK", table, pageNum, len(rows))
		if int64(len(rows)) < pageSize {
			break
		}
		offset += pageSize
	}
	return nil
}

// migrateTableDataParallel 并发分页迁移单张表
func (m *Migrator) migrateTableDataParallel(ctx context.Context, table string, pks []string, totalRows int64) error {
	if totalRows == 0 {
		m.log.Dataf("迁移 %s: 空表，跳过", table)
		return nil
	}

	pageSize := int64(m.copyPageSize())
	totalPages := (totalRows + pageSize - 1) / pageSize
	dstTable := m.objName(table)

	// 先读第一页以获取列名
	cols, colTypes, firstRows, err := m.readCopyPage(ctx, table, pks, 0, pageSize)
	if err != nil {
		if state := oracleCopyFromContext(ctx); state != nil {
			state.failedPage = 1
		}
		m.stopOracleDamengTask(ctx, err)
		m.log.Errorf("读取数据失败 [%s] 第 1 页: %v", table, err)
		if oracleCopyFromContext(ctx) != nil || m.isOracle() {
			return fmt.Errorf("表 %s 第 1 页读取失败: %w", table, err)
		}
		return err
	}
	dstCols := make([]string, len(cols))
	for i, c := range cols {
		dstCols[i] = m.targetColumn(table, c)
	}

	state := oracleCopyFromContext(ctx)
	var cancelTable context.CancelFunc
	if state != nil {
		// 只优化需要分多轮并发读取的大字段表。首批可覆盖全表时沿用
		// 原分页计划。复用第一页的列类型，启动读线程前完成判断。
		if totalPages > int64(m.cfg.IntraTableParallel) && len(pks) > 0 && oraclePageHasLOB(colTypes) {
			state.lobPager, _ = m.reader.(oracleLOBPager)
		}
		ctx, cancelTable = context.WithCancel(ctx)
		defer cancelTable()
	}
	var first sync.Once
	var firstErr error
	recordError := func(page int, err error) {
		first.Do(func() {
			firstErr = err
			if state != nil {
				// 先保存原始错误及页码，再取消同表的其他分页。
				state.failedPage = page
				cancelTable()
				m.stopMigrationTask(ctx, err)
			}
		})
		if state == nil {
			m.stopMigrationTask(ctx, err)
		}
	}

	writePage := func(pageNum int, rows [][]interface{}) {
		if err := m.writeCopyPage(ctx, dstTable, dstCols, colTypes, rows); err != nil {
			message := fmt.Sprintf("表 %s 第 %d 页写入失败: %s", table, pageNum, formatDataWriteError(err))
			recordError(pageNum, dataDiagnosticError{message: message, cause: err})
			m.log.Errorf("%s", message)
		} else {
			m.log.Dataf("迁移 %s: 第 %d 页 (%d 行) ... OK", table, pageNum, len(rows))
		}
	}

	sem := make(chan struct{}, m.cfg.IntraTableParallel)
	var wg sync.WaitGroup

	// 第 1 页已读取，直接并发写入
	wg.Add(1)
	sem <- struct{}{}
	go func() {
		defer wg.Done()
		defer func() { <-sem }()
		writePage(1, firstRows)
	}()

	// 第 2 页起并发读取 + 写入
pageLoop:
	for page := int64(1); page < totalPages; page++ {
		if ctx.Err() != nil {
			break
		}
		offset := page * pageSize
		pageNum := int(page) + 1
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break pageLoop
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(off int64, pn int) {
			defer wg.Done()
			defer func() { <-sem }()
			_, _, rows, err := m.readCopyPage(ctx, table, pks, off, pageSize)
			if err != nil {
				if state != nil || m.isOracle() {
					err = fmt.Errorf("表 %s 第 %d 页读取失败: %w", table, pn, err)
				}
				recordError(pn, err)
				m.log.Errorf("读取数据失败 [%s] 第 %d 页: %v", table, pn, err)
				return
			}
			if len(rows) == 0 {
				return
			}
			writePage(pn, rows)
		}(offset, pageNum)
	}

	wg.Wait()

	if ctx.Err() != nil && firstErr == nil {
		return errors.New("任务已取消")
	}
	return firstErr
}

// createPostDDL 串行创建主键、序列、索引、外键、视图，并填充 report。
// tables 为本次迁移的表列表，allTables 为源库全部表列表（用于 exclude 模式推算被排除的表）。
// createdTables 记录本次建表成功的源表，供注释使用。仅对象模式传 nil，沿用已有表的预检结果。
func (m *Migrator) createPostDDL(ctx context.Context, report *MigrationReport, tables, allTables []string, createdTables map[string]bool) {
	// tableSet: 本次要迁移的表集合
	tableSet := make(map[string]bool, len(tables))
	selectedSet := make(map[string]bool, len(tables))
	for _, t := range tables {
		selectedSet[t] = true
		if !m.migrationTableBlocked(t) && !m.dmBlocked[t] && (m.oracleMySQL == nil || m.oracleMySQL.postEligible[t]) {
			tableSet[t] = true
		}
	}
	if s := m.partitionState; s != nil {
		for table, failed := range s.blocked {
			if failed {
				selectedSet[table] = true
			}
		}
	}
	blocked := func(category *CategoryReport, name, table, reason string) {
		if err := m.migrationTableError(table); err != nil {
			reason += ": " + err.Error()
		}
		category.Failed++
		result := objectResultForError(name, "", fmt.Errorf("%s；未执行关联对象", reason))
		result.Stage, result.Table = "dependency", table
		result.TargetName, result.TargetTable, result.TargetSchema = m.objName(name), m.objName(table), m.cfg.TargetSchema
		category.Items = append(category.Items, result)
	}
	// excludedSet: 被排除的表（仅 mode=exclude 时非空，用于过滤外键的 RefTable）
	var excludedSet map[string]bool
	if m.cfg.Mode == "exclude" {
		excludedSet = make(map[string]bool)
		for _, t := range allTables {
			if !tableSet[t] && !selectedSet[t] {
				excludedSet[t] = true
			}
		}
	}

	// want 判断某类对象是否需要迁移:
	// 非对象模式(Objects 为空)→ 全部迁移,保持原行为;
	// 对象模式 → 仅迁移 Objects 白名单中的类型。
	want := func(objType string) bool {
		if !m.cfg.objectMode() {
			return true
		}
		for _, o := range m.cfg.Objects {
			if o == objType {
				return true
			}
		}
		return false
	}

	if want("primary_keys") {
		pks, err := m.sourcePrimaryKeys(ctx)
		if err != nil {
			if m.stopOracleDamengTask(ctx, err) {
				return
			}
			m.log.Errorf("获取主键信息失败: %v", err)
			recordMetadataFailure(&report.PrimaryKeys, err)
		} else {
			filtered := make([]source.IndexInfo, 0, len(pks))
			for _, pk := range pks {
				if selectedSet[pk.TableName] && !m.skipSQLServerMySQLIndex(report, pk) {
					filtered = append(filtered, pk)
				}
			}
			report.PrimaryKeys.Total = len(filtered)
			for _, pk := range filtered {
				if ctx.Err() != nil {
					return
				}
				if createdTables[pk.TableName] && m.mySQLXuguTableCoversIndex(ctx, pk) {
					m.log.Indexf("主键 %s 已随建表创建", pk.TableName)
					report.PrimaryKeys.Success++
					continue
				}
				if !tableSet[pk.TableName] {
					blocked(&report.PrimaryKeys, pk.IndexName, pk.TableName, "依赖表 "+pk.TableName+" 迁移失败")
					continue
				}
				pkCopy := pk
				pkCopy.TableName = m.objName(pk.TableName)
				pkCopy.IndexName = m.objName(pk.IndexName)
				cols := make([]string, len(pk.Columns))
				for i, c := range pk.Columns {
					cols[i] = m.targetColumn(pk.TableName, c)
				}
				pkCopy.Columns = cols
				pkCopy = m.planGaussDBIndex(ctx, pkCopy)
				pkName := pkCopy.TableName
				if m.isOscar() {
					pkName = dialect.IndexName(m.writer.Dialect(), pkCopy)
				}
				ddl := dialect.JoinSQL(m.writer.Dialect().IndexStatements(m.cfg.TargetSchema, pkCopy))
				if m.cfg.Distributed && !m.isMySQLGaussDB() {
					if err := m.repairDistribute(ctx, pkCopy.TableName, pkCopy.Columns); err != nil {
						m.log.Errorf("设置分布列失败 [%s]: %v", pkCopy.TableName, err)
					}
				}
				if err := m.repairIndex(ctx, pkCopy); err != nil {
					if m.stopOracleDamengTask(ctx, err) {
						return
					}
					m.log.Errorf("创建主键失败 [%s]: %v", pkName, err)
					report.PrimaryKeys.Failed++
					result := objectResultForError(pkName, ddl, err)
					if m.isPGXugu() {
						result.SourceDDL = pk.Definition
						result.Table = pk.TableName
					}
					report.PrimaryKeys.Items = append(report.PrimaryKeys.Items, result)
				} else {
					m.log.Indexf("创建主键 %s ... OK", pkName)
					report.PrimaryKeys.Success++
				}
			}
		}
	}

	if want("sequences") && !m.isXuguMigration() {
		seqs, err := m.migrationSequences(ctx, selectedSet, tableSet)
		if err != nil {
			if m.stopOracleDamengTask(ctx, err) {
				return
			}
			m.log.Errorf("获取序列信息失败: %v", err)
			recordMetadataFailure(&report.Sequences, err)
		} else {
			scope := selectedSet
			if m.isOracleDameng() {
				scope = selectedSet
				for _, seq := range source.FilterNativeSequences(seqs, scope) {
					m.reportBlockedOracleSequence(report, seq)
				}
			}
			filtered := m.selectedSequences(seqs, scope)
			report.Sequences.Total += len(filtered)
			for _, seq := range filtered {
				if ctx.Err() != nil {
					return
				}
				if seq.Native == nil && selectedSet[seq.TableName] && !tableSet[seq.TableName] {
					blocked(&report.Sequences, dialect.SequenceName(m.writer.Dialect(), m.targetSequence(seq)), seq.TableName, "依赖表 "+seq.TableName+" 迁移失败")
					continue
				}
				if m.isSQLServerMySQL() {
					seq = m.sqlServerMySQLSequenceForRun(ctx, seq)
					if seq.Unsupported != "" {
						// Schema jobs already report this with the column plan.
						if m.cfg.Content == "data_only" || m.cfg.objectMode() {
							m.sqlServerMySQLWarn(report, seq.TableName, seq.ColumnName, "已跳过自增校准，"+seq.Unsupported, "")
						}
						report.Sequences.Total--
						continue
					}
				}
				seqCopy := m.targetSequence(m.prepareSourceSequence(ctx, seq))
				if ctx.Err() != nil {
					return
				}
				seqObj := dialect.SequenceName(m.writer.Dialect(), seqCopy)
				sequenceOwner := ""
				if m.cfg.ChangeOwner && m.cfg.TargetSchema != "" {
					sequenceOwner = m.cfg.TargetSchema
				}
				var ddl string
				if seqCopy.Unsupported == "" && !m.isOscarDameng() && seqCopy.OracleGauss == nil {
					ddl = dialect.JoinSQL(m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, seqCopy, sequenceOwner))
				}
				var sequenceErr error
				if seqCopy.OracleGauss != nil && seqCopy.Unsupported == "" {
					ddl, sequenceErr = m.installOracleGaussSequence(ctx, report, seqCopy, sequenceOwner)
				} else if m.isSQLServerMySQL() {
					var skipped bool
					ddl, skipped, sequenceErr = m.calibrateSQLServerMySQL(ctx, seqCopy)
					if skipped {
						m.sqlServerMySQLWarn(report, seq.TableName, seq.ColumnName, "目标列未声明 AUTO_INCREMENT，已跳过自增校准", "")
						report.Sequences.Total--
						continue
					}
				} else {
					sequenceErr = m.repairSequence(ctx, seqCopy, sequenceOwner)
				}
				if err := sequenceErr; err != nil {
					if m.stopOracleDamengTask(ctx, err) {
						return
					}
					m.log.Errorf("创建序列失败 [%s.%s]: %v", seqCopy.TableName, seqCopy.ColumnName, err)
					report.Sequences.Failed++
					report.Sequences.Items = append(report.Sequences.Items, m.sequenceFailure(seq, seqCopy, ddl, err))
				} else {
					if seqCopy.OracleGauss == nil {
						m.log.Indexf("创建序列 %s ... OK", seqObj)
					}
					report.Sequences.Success++
					if m.isOscarMySQL() {
						m.warnOscarMySQLSequenceRestart(report, seqCopy)
					}
					if m.cfg.ChangeOwner && m.cfg.TargetSchema != "" {
						if err := m.repairOwner(ctx, "SEQUENCE", seqObj, m.cfg.TargetSchema); err != nil {
							m.log.Warnf("修改序列 owner 失败 [%s]: %v", seqObj, err)
						}
					}
				}
			}
		}
	}

	if want("indexes") {
		// Include known dependencies of blocked tables, but never query them again.
		indexes, err := m.sourceIndexesForTables(ctx, selectedSet, tableSet)
		if err != nil {
			if m.stopOracleDamengTask(ctx, err) {
				return
			}
			m.log.Errorf("获取索引信息失败: %v", err)
			recordMetadataFailure(&report.Indexes, err)
		} else {
			filtered := make([]source.IndexInfo, 0, len(indexes))
			for _, idx := range indexes {
				if selectedSet[idx.TableName] && !m.skipSQLServerMySQLIndex(report, idx) {
					filtered = append(filtered, idx)
				}
			}
			report.Indexes.Total = len(filtered)
			if m.isMySQLDameng() || m.isXuguMigration() {
				// Create UNIQUE indexes first. An ordinary index on the same
				// keys can block a later UNIQUE index in Dameng and Xugu.
				slices.SortStableFunc(filtered, func(a, b source.IndexInfo) int {
					if a.IsUnique == b.IsUnique {
						return 0
					}
					if a.IsUnique {
						return -1
					}
					return 1
				})
			}
			// Fetch original definitions only for selected unsupported indexes, once
			// per table. Source SQL is reference material, never a target DDL unit.
			type sourceDefinition struct {
				ddl string
				err error
			}
			sourceDefinitions := map[string]sourceDefinition{}
			for _, idx := range filtered {
				if ctx.Err() != nil {
					return
				}
				if createdTables[idx.TableName] && m.mySQLXuguTableCoversIndex(ctx, idx) {
					m.log.Indexf("索引 %s.%s 已由虚谷自增键覆盖", idx.TableName, idx.IndexName)
					report.Indexes.Success++
					continue
				}
				if !tableSet[idx.TableName] {
					blocked(&report.Indexes, idx.IndexName, idx.TableName, "依赖表 "+idx.TableName+" 迁移失败")
					continue
				}
				idxCopy := m.targetPostIndex(ctx, idx)
				if ctx.Err() != nil {
					return
				}
				m.recordOracleMySQLIndexWarning(report, idx)
				m.recordMySQLPrefixWarning(report, idx)
				indexName := dialect.IndexName(m.writer.Dialect(), idxCopy)
				ddl, stage := "", "execute"
				if idxCopy.Unsupported == "" {
					ddl = dialect.JoinSQL(m.writer.Dialect().IndexStatements(m.cfg.TargetSchema, idxCopy))
				} else {
					stage = "unsupported"
				}
				if err := m.repairIndex(ctx, idxCopy); err != nil {
					if m.stopOracleDamengTask(ctx, err) {
						return
					}
					m.log.Errorf("迁移索引失败 [%s.%s]: %v", idx.TableName, idx.IndexName, err)
					report.Indexes.Failed++
					result := (ObjectResult{
						Name:         indexName,
						SourceName:   idx.IndexName,
						TargetName:   indexName,
						TargetTable:  idxCopy.TableName,
						TargetSchema: m.cfg.TargetSchema,
						Table:        idx.TableName,
						Stage:        stage,
						DDL:          ddl,
						Error:        err.Error(),
					}).withDriverError(err)
					// These dialects uppercase identifiers when quoting target SQL.
					if name := m.writer.Dialect().Name(); name == "dameng" || name == "oracle" {
						result.TargetTable = strings.ToUpper(result.TargetTable)
						result.TargetSchema = strings.ToUpper(result.TargetSchema)
					}
					if idxCopy.PGUniqueConstraint && target.IsPGUniqueConstraintViolation(err) {
						result.Suggestion = fmt.Sprintf("请检查目标表中 %s 两列组合是否重复。", strings.Join(idxCopy.Columns, "、"))
					}
					if m.isPGXugu() {
						result.SourceDDL = idx.Definition
					}
					if stage == "unsupported" {
						result.Suggestion = "请根据源端定义手工适配目标库后创建索引。"
						if reader, ok := m.reader.(interface {
							GetTableSourceDDL(context.Context, string) (string, error)
						}); ok {
							definition, loaded := sourceDefinitions[idx.TableName]
							if !loaded {
								definition.ddl, definition.err = reader.GetTableSourceDDL(ctx, idx.TableName)
								if m.stopOracleDamengTask(ctx, definition.err) {
									result.SourceDDL = definition.ddl
									report.Indexes.Items = append(report.Indexes.Items, result)
									return
								}
								sourceDefinitions[idx.TableName] = definition
							}
							result.SourceDDL = definition.ddl
							if definition.err != nil {
								result.Suggestion += fmt.Sprintf("源端表定义读取失败：%v，请从源库手动获取。", definition.err)
							}
						}
					}
					report.Indexes.Items = append(report.Indexes.Items, result)
				} else {
					if m.isMySQLXugu() {
						m.log.Indexf("迁移索引 %s ... OK", indexName)
					} else {
						m.log.Indexf("创建索引 %s ... OK", indexName)
					}
					report.Indexes.Success++
					if idxCopy.PGUniqueConstraint {
						m.recordMySQLPGUniqueConstraintWarning(report, idx, idxCopy)
					}
					if idxCopy.PGFulltext {
						m.recordMySQLPGFulltextWarning(report, idx, idxCopy)
					}
				}
			}
		}
	}

	// 外键:
	// - 非对象模式:沿用原逻辑,include 模式跳过(引用表可能不在迁移范围内)
	// - 对象模式:用户明确要求迁外键(want),引用表视为已存在,不受 include 限制
	migrateFK := want("foreign_keys") && (m.cfg.objectMode() || m.cfg.Mode != "include" || m.isSQLServerMySQL() || m.isSQLServerDameng() || m.isOracleDameng() || m.oracleMySQL != nil || m.isOscarMySQL() || m.isOscarDameng() || m.isXuguMigration())
	if migrateFK {
		fks, err := m.migrationForeignKeys(ctx)
		if err != nil {
			if m.stopOracleDamengTask(ctx, err) {
				return
			}
			m.log.Errorf("获取外键信息失败: %v", err)
			recordMetadataFailure(&report.Constraints, err)
		} else {
			filtered := make([]source.FKInfo, 0, len(fks))
			for _, fk := range fks {
				if m.oracleMySQL != nil && !m.oracleMySQLForeignKeyInScope(fk) {
					continue
				}
				if m.isXuguMigration() && !m.cfg.objectMode() {
					if (m.isMySQLXugu() && m.cfg.Mode == "include" && !selectedSet[fk.RefTable]) || m.crossExcluded("foreign_key", fk.TableName, fk.ConstraintName) {
						continue
					}
				}
				if !selectedSet[fk.TableName] {
					continue
				}
				if excludedSet[fk.TableName] || excludedSet[fk.RefTable] {
					continue
				}
				if m.isSQLServerMySQL() && fk.Unsupported != "" {
					m.sqlServerMySQLWarn(report, fk.TableName, fk.ConstraintName, "已跳过外键，"+fk.Unsupported, "")
					continue
				}
				filtered = append(filtered, fk)
			}
			report.Constraints.Total = len(filtered)
			for _, fk := range filtered {
				if ctx.Err() != nil {
					return
				}
				if s := m.oracleMySQL; s != nil && (!s.postEligible[fk.TableName] || !s.postEligible[fk.RefTable] || s.keyFailed[m.oracleMySQLTargetKey(m.objName(fk.TableName))] || s.keyFailed[m.oracleMySQLTargetKey(m.objName(fk.RefTable))] || !m.oracleMySQLReferenceKeyCreated(fk)) {
					blocked(&report.Constraints, fk.ConstraintName, fk.TableName, "外键两端表的数据或关联键未成功迁移")
					continue
				}
				if s := m.partitionState; s != nil && (s.blocked[fk.TableName] || s.blocked[fk.RefTable]) {
					blocked(&report.Constraints, fk.ConstraintName, fk.TableName, "外键依赖未通过分区预检的表")
					continue
				}
				if !tableSet[fk.TableName] || selectedSet[fk.RefTable] && !tableSet[fk.RefTable] {
					failedTable := fk.TableName
					if selectedSet[fk.RefTable] && !tableSet[fk.RefTable] {
						failedTable = fk.RefTable
					}
					blocked(&report.Constraints, fk.ConstraintName, fk.TableName, "外键依赖表 "+failedTable+" 迁移失败")
					continue
				}
				if m.isOscarDameng() {
					fk = m.checkOscarDamengForeignKey(fk)
				}
				if (m.isXuguMigration() || m.isOracleDameng() || m.isOscarMySQL() || m.isOscarDameng() || m.reader.DBType() == "sqlserver") && fk.Unsupported != "" {
					report.Constraints.Failed++
					result := objectResultForError(fk.ConstraintName, "", fmt.Errorf("%s", fk.Unsupported))
					if m.isPGXugu() && fk.PG != nil {
						result.Stage, result.Table, result.SourceDDL = "unsupported", fk.TableName, fk.PG.Definition
					}
					if m.isOscarDameng() {
						result.Stage, result.Table = "unsupported", fk.TableName
						result.SourceDDL = m.oscarSourceTableDDL(ctx, fk.TableName)
					}
					report.Constraints.Items = append(report.Constraints.Items, result)
					continue
				}
				if m.writer.DBType() == "dameng" {
					if !tableSet[fk.TableName] {
						report.Constraints.Total--
						continue
					}
					var err error
					if fk.RefSchema != "" && !strings.EqualFold(fk.RefSchema, m.damengSourceSchema()) {
						err = fmt.Errorf("跨 schema 外键引用 %s.%s 无法可靠应用列名映射", fk.RefSchema, fk.RefTable)
					} else {
						err = m.ensureDamengReference(ctx, fk.RefTable)
					}
					if err != nil {
						if m.stopOracleDamengTask(ctx, err) {
							return
						}
						report.Constraints.Failed++
						report.Constraints.Items = append(report.Constraints.Items, objectResultForError(fk.ConstraintName, "", err))
						continue
					}
				}
				fkCopy := m.mappedMigrationForeignKey(fk)
				ddl := dialect.JoinSQL(m.migrationForeignKeyStatements(fkCopy))
				if err := m.repairFK(ctx, fkCopy); err != nil {
					if m.stopOracleDamengTask(ctx, err) {
						return
					}
					m.log.Errorf("创建外键失败 [%s]: %v", fkCopy.ConstraintName, err)
					report.Constraints.Failed++
					result := (ObjectResult{
						Name:  fkCopy.ConstraintName,
						DDL:   ddl,
						Error: err.Error(),
					}).withDriverError(err)
					if m.isPGXugu() && fk.PG != nil {
						result.Table, result.SourceDDL = fk.TableName, fk.PG.Definition
					}
					report.Constraints.Items = append(report.Constraints.Items, result)
				} else {
					m.log.Indexf("创建外键 %s ... OK", fkCopy.ConstraintName)
					report.Constraints.Success++
				}
			}
		}
	}

	// 视图:对象模式不处理(不在对象迁移范围内);非对象模式沿用原逻辑,include 模式跳过
	if m.isPGXugu() && want("check_constraints") {
		m.createPGXuguChecks(ctx, report, tableSet)
	}
	if !m.cfg.objectMode() && m.cfg.Mode != "include" && !m.isPGXugu() && !m.isSQLServerMySQL() {
		views, err := m.readViews(ctx)
		if err != nil {
			if m.stopOracleDamengTask(ctx, err) {
				return
			}
			m.log.Errorf("获取视图信息失败: %v", err)
			if m.isOscarDameng() {
				m.oscarDamengManualWarning(report, "视图盘点", err.Error(), "")
			} else {
				recordMetadataFailure(&report.Views, err)
			}
		} else {
			report.Views.Total += len(views)
			m.migrateIndependentViews(ctx, views, &report.Views)
		}
		if m.isOscarDameng() {
			m.recordOscarDamengManualObjects(ctx, report)
		}
	}

	// MySQL 列注释要在目标表就绪后读取完整列定义。
	if want("comments") {
		commentTables := createdTables
		if commentTables == nil {
			commentTables = tableSet
		}
		readStarted := time.Now()
		comments, err := m.sourceComments(ctx, tables, commentTables)
		m.logCommentRead(time.Since(readStarted), len(comments), err)
		if err != nil {
			if m.stopOracleDamengTask(ctx, err) {
				return
			}
			m.log.Errorf("获取注释信息失败: %v", err)
			recordMetadataFailure(&report.Comments, err)
		} else {
			defer m.startCommentCreationStats(ctx, &report.Comments, time.Now)()
			if m.isMySQLFullLoad() && createdTables != nil && m.usesPreparedMySQLComments() {
				ctx = target.WithMySQLCommentCache(ctx)
			}
			matched := 0
			for _, cm := range comments {
				if commentTables[cm.TableName] {
					matched++
				}
			}
			m.log.Infof("读取到 %d 条注释记录(表注释+列注释)，其中 %d 条命中本次迁移的表范围", len(comments), matched)
			for _, cm := range comments {
				if ctx.Err() != nil {
					return
				}
				if !commentTables[cm.TableName] {
					if selectedSet[cm.TableName] {
						report.Comments.Total++
						name := m.objName(cm.TableName)
						if cm.ColumnName != "" {
							name += "." + m.targetColumn(cm.TableName, cm.ColumnName)
						}
						blocked(&report.Comments, name, cm.TableName, "依赖表 "+cm.TableName+" 的结构迁移失败")
					}
					continue
				}
				if m.isSQLServerMySQL() {
					if reason := sqlServerMySQLCommentIssue(cm); reason != "" {
						m.sqlServerMySQLWarn(report, cm.TableName, cm.ColumnName, reason, "")
						continue
					}
				}
				cmCopy := m.targetComment(cm)
				ss, preparationErr := m.prepareComment(ctx, cmCopy)
				ddl := dialect.JoinSQL(ss)
				if preparationErr == nil && ddl == "" {
					// 未启用动态注释能力的目标仍沿用原有支持范围。
					continue
				}
				name := cmCopy.TableName
				if cmCopy.ColumnName != "" {
					name = fmt.Sprintf("%s.%s", cmCopy.TableName, cmCopy.ColumnName)
				}
				report.Comments.Total++
				err := m.repairPreparedComment(ctx, cmCopy, ss, preparationErr)
				m.recordMySQLCommentTruncation(report, cm, cmCopy, err == nil)
				if err != nil {
					if m.stopOracleDamengTask(ctx, err) {
						return
					}
					m.log.Errorf("创建注释失败 [%s]: %v", name, err)
					report.Comments.Failed++
					stage := "execute"
					if preparationErr != nil {
						stage = "preflight"
					}
					report.Comments.Items = append(report.Comments.Items, (ObjectResult{
						Name: name, Table: cm.TableName, TargetTable: cmCopy.TableName,
						Stage: stage, DDL: ddl, Error: err.Error(),
					}).withDriverError(err))
				} else {
					m.log.DDLf("创建注释 %s ... OK", name)
					report.Comments.Success++
				}
			}
		}
	}
}

// prepareView applies target dialect and schema settings once for migration and repair.
func (m *Migrator) prepareView(ctx context.Context, v source.ViewInfo) (source.ViewInfo, error) {
	if m.isSQLServerMySQL() {
		return m.prepareSQLServerMySQLView(v)
	}
	if m.isPGXugu() {
		return m.preparePGXuguView(ctx, v)
	}
	if m.reader.DBType() == "mysql" && (m.writer.DBType() == "mysql" || m.writer.DBType() == "dameng" || m.writer.DBType() == "xugu") {
		return m.prepareMySQLView(ctx, v)
	}
	if m.isSQLServerDameng() || m.isOracleDameng() || m.isOscarDameng() {
		return m.prepareDamengView(v)
	}
	if m.isOscarMySQL() {
		return m.prepareOscarMySQLView(ctx, v)
	}
	if m.isSQLServerPG() {
		return m.prepareSQLServerPGView(ctx, v)
	}
	vCopy := v
	vCopy.ViewName = m.objName(v.ViewName)
	vCopy.Definition = m.writer.Dialect().AdjustViewDefinition(v.Definition)
	// 去除用户指定的跨库模式名前缀(忽略大小写)
	if m.isOscar() {
		sourceSchema := ""
		if m.reader.DBType() == "mysql" || m.reader.DBType() == "sqlserver" {
			// Retain foreign qualifiers and remove only the bound source scope.
			sourceSchema = m.dmSourceSchema
		}
		var err error
		vCopy.Definition, err = normalizeOscarViewForSource(vCopy.Definition, m.cfg.StripViewSchemas, sourceSchema)
		if err != nil {
			return vCopy, err
		}
	} else {
		vCopy.Definition = m.stripViewSchemas(vCopy.Definition)
	}
	return vCopy, nil
}

// createOneView 创建准备后的视图并按需修改 owner，返回实际 DDL 与执行错误。
func (m *Migrator) createOneView(ctx context.Context, v source.ViewInfo) (string, error) {
	vCopy, err := m.preparedMigrationView(ctx, v)
	if err != nil {
		return "", err
	}
	viewDDL, err := m.executeMigrationView(ctx, v.ViewName, vCopy)
	if err != nil {
		m.log.Errorf("创建视图失败 [%s]: %v", vCopy.ViewName, err)
		return viewDDL, err
	}
	m.log.DDLf("创建视图 %s ... OK", vCopy.ViewName)
	if m.cfg.ChangeOwner && m.cfg.TargetSchema != "" {
		if err := m.repairOwner(ctx, "VIEW", vCopy.ViewName, m.cfg.TargetSchema); err != nil {
			m.log.Warnf("修改视图 owner 失败 [%s]: %v", vCopy.ViewName, err)
		}
	}
	return viewDDL, nil
}

// MigrateViews 按名称批量创建视图,返回每个视图的结果(复用 createOneView)。
// viewNames 以源库原始大小写匹配 ViewInfo.ViewName。
func (m *Migrator) MigrateViews(ctx context.Context, viewNames []string) []ObjectResult {
	if m.isXuguMigration() {
		m.resetViewMigrationState()
		defer m.clearSourceTableDDLCache()
	}
	return m.migrateViews(ctx, viewNames)
}

func (m *Migrator) migrateViews(ctx context.Context, viewNames []string) []ObjectResult {
	if m.isPGXugu() || m.isSQLServerMySQL() {
		saved := m.cfg.ViewNames
		m.cfg.ViewNames = viewNames
		defer func() { m.cfg.ViewNames = saved }()
	}
	m.compatibilityFunctions = nil
	if len(viewNames) == 0 {
		return []ObjectResult{{Name: "视图范围", Error: "必须选择视图"}}
	}
	if m.isPGFamilyMigration() || m.isNativeMySQL() || m.isGBase8a() {
		saved := m.cfg.ViewNames
		m.cfg.ViewNames = viewNames
		defer func() { m.cfg.ViewNames = saved }()
		_, result := m.RunSelectedViews(ctx)
		return result
	}
	if m.isOscarMySQL() {
		return m.migrateOscarMySQLViews(ctx, viewNames)
	}
	if !m.isPGXugu() {
		if err := m.prepareCompatibilityFunctions(ctx); err != nil && ctx.Err() != nil {
			return []ObjectResult{}
		}
	} else if ctx.Err() != nil {
		return []ObjectResult{}
	}
	if m.writer.DBType() == "dameng" && len(m.cfg.StripViewSchemas) > 0 && (m.isSQLServerDameng() || m.isOracleDameng()) {
		return []ObjectResult{{Name: "视图模式", Error: "此组合不支持删除跨库/schema 前缀"}}
	}
	if m.isSQLServer() {
		report := newCategoryReport()
		m.sqlServerViews(ctx, viewNames, &report, nil, nil)
		out := append([]ObjectResult{}, report.Items...)
		failed := map[string]bool{}
		for _, item := range out {
			failed[item.Name] = true
		}
		if report.Total == len(viewNames) && report.Success > 0 {
			for _, n := range viewNames {
				if !failed[m.objName(n)] {
					out = append(out, ObjectResult{Name: m.objName(n)})
				}
			}
		}
		return out
	}
	if len(viewNames) == 0 {
		return []ObjectResult{{Name: "视图范围", Error: "必须选择视图"}}
	}
	if m.isPGOracle() {
		m.cfg.ViewNames = viewNames
		report := m.Run(ctx)
		out := append([]ObjectResult{}, report.Views.Items...)
		if p := report.PGOraclePreflight; p != nil && p.globalError {
			for _, issue := range p.Issues {
				if issue.Severity == "error" {
					out = append(out, ObjectResult{Name: issue.Object.Name, Error: issue.Reason, Stage: "preflight"})
				}
			}
		}
		return out
	}
	if m.isOracle() {
		return m.migrateOracleViews(ctx, viewNames)
	}
	if m.isPGMySQL() {
		m.cfg.ViewNames = viewNames
		report := m.runPGMySQL(ctx)
		out := append([]ObjectResult{}, report.Views.Items...)
		if report.Preflight != nil && !report.Preflight.Ready {
			for _, i := range report.Preflight.Issues {
				if i.Severity == "error" {
					out = append(out, ObjectResult{Name: i.Object.Name, Error: i.Reason})
				}
			}
		}
		return out
	}
	want := make(map[string]bool, len(viewNames))
	for _, n := range viewNames {
		want[n] = true
	}
	views, err := m.readViews(ctx)
	if err != nil {
		m.log.Errorf("获取视图信息失败: %v", err)
		return []ObjectResult{{Name: "视图元数据", Error: err.Error()}}
	}
	selected := make([]source.ViewInfo, 0, len(want))
	found := make(map[string]bool, len(want))
	for _, view := range views {
		if want[view.ViewName] {
			selected = append(selected, view)
			found[view.ViewName] = true
		}
	}
	category := newCategoryReport()
	results := m.migrateIndependentViews(ctx, selected, &category)
	for _, name := range viewNames {
		if !found[name] {
			results = append(results, ObjectResult{Name: m.objName(name), SourceName: name, Stage: "metadata", Error: "所选视图不存在或不可见"})
			found[name] = true
		}
	}
	if m.isPGXugu() && len(selected) != 0 {
		names := make([]string, len(selected))
		for i, view := range selected {
			names[i] = view.ViewName
		}
		_ = m.preparePGXuguCompatibilityFunctions(ctx, names)
	}
	return results
}

// CompatibilityFunctions returns the preparation snapshot for synchronous view jobs.
func (m *Migrator) CompatibilityFunctions() *target.CompatibilityFunctionsReport {
	return m.compatibilityFunctions
}

func (m *Migrator) prepareCompatibilityFunctions(ctx context.Context, reservedRelations ...string) error {
	if ctx.Err() != nil {
		m.compatibilityFunctions = nil
		m.log.Warn("任务已取消")
		return ctx.Err()
	}
	if (m.writer.DBType() == "xugu" && !m.isXuguMigration()) || !target.SupportsCompatibilityFunctions(m.writer) {
		return nil
	}
	inventory := m.readCompatibilityRoutineInventory(ctx)
	if ctx.Err() != nil {
		m.log.Warn("任务已取消")
		return ctx.Err()
	}
	inventory.names.ReservedRelations = reservedRelations
	report, err := target.EnsureCompatibilityFunctions(ctx, m.writer, inventory.names)
	for _, discovery := range []struct {
		kind, label string
		err         error
	}{
		{kind: "function", label: "源库函数列表", err: inventory.functionErr},
		{kind: "procedure", label: "源库存储过程列表", err: inventory.procedureErr},
	} {
		if discovery.err == nil {
			continue
		}
		discoveryErr := fmt.Errorf("读取%s失败: %w", discovery.label, discovery.err)
		if report == nil {
			report = &target.CompatibilityFunctionsReport{}
		}
		schema := m.cfg.TargetSchema
		if schema == "" && len(report.Items) > 0 {
			schema = report.Items[0].Schema
		}
		report.Items = append(report.Items, target.CompatibilityFunctionResult{
			Name: discovery.label, Kind: discovery.kind, Signature: discovery.label, Schema: schema, Status: "failed", Error: discoveryErr.Error(),
		})
		report.Total++
		report.Failed++
		err = errors.Join(err, discoveryErr)
	}
	m.compatibilityFunctions = report
	if err != nil {
		if m.isPGXugu() {
			m.log.Errorf("兼容例程初始化失败，详见迁移报告：%v", err)
		} else {
			m.log.Errorf("兼容项初始化失败，继续迁移，依赖失败函数或存储过程的对象以实际执行结果为准: %v", err)
		}
		return err
	}
	if report != nil {
		for _, item := range report.Items {
			kind := "兼容函数"
			if item.Kind == "procedure" {
				kind = "兼容存储过程"
			}
			m.log.DDLf("%s %s.%s: %s", kind, item.Schema, item.Name, item.Status)
		}
	}
	return nil
}
