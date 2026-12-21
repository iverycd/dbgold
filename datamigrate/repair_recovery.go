package datamigrate

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/mysqldmtrigger"
	"dbgold/datamigrate/mysqltrigger"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/validation"
)

// Dependencies are explicit so recovery ordering and its destructive boundary can
// be tested without a database. Production always uses target's dialect adapters.
type recoveryOps struct {
	schema    func(context.Context, target.Writer) (string, error)
	inspect   func(context.Context, target.Writer, string) ([]source.ColumnInfo, error)
	prepare   func(context.Context, target.Writer, string, []source.ColumnInfo) error
	truncate  func(context.Context, target.Writer, string) error
	calibrate func(context.Context, target.Writer, string, []source.SequenceInfo) error
}

func defaultRecoveryOps() recoveryOps {
	return recoveryOps{target.ResolveRepairSchema, target.InspectRecovery, target.PrepareRecovery, target.TruncateRecovery, target.CalibrateRecovery}
}

// PreviewRecovery is read-only. It validates everything needed before a destructive
// empty-and-reload operation and binds the exact metadata/counts to its fingerprint.
func PreviewRecovery(ctx context.Context, r source.Reader, w target.Writer, cfg Config, obj repair.Object, related []repair.Object, mapping map[string]string) (repair.RecoveryPreview, error) {
	if obj.NativeMySQL != nil && !obj.TrustedNativeMySQL() {
		return repair.RecoveryPreview{}, fmt.Errorf("缺少可信的 MySQL 同构补迁计划")
	}
	if plan := obj.TableAlterPlan; plan != nil {
		switch plan.Status {
		case "running", "unknown":
			return repair.RecoveryPreview{}, fmt.Errorf("请先核对目标列类型修改的执行结果，再接续迁移")
		}
	}
	if r.DBType() == "dameng" && w.DBType() == "dameng" {
		return previewDamengNativeRecovery(ctx, r, w, cfg, obj, related, mapping)
	}
	return previewRecovery(ctx, r, w, cfg, obj, related, mapping, defaultRecoveryOps())
}
func previewRecovery(ctx context.Context, r source.Reader, w target.Writer, cfg Config, obj repair.Object, related []repair.Object, mapping map[string]string, ops recoveryOps) (repair.RecoveryPreview, error) {
	pgFamily := source.IsPGFamily(r.DBType()) && source.IsPGFamily(w.DBType())
	if pgFamily {
		if err := CheckPGFamilyScope(ctx, r, w, cfg); err != nil {
			return repair.RecoveryPreview{}, err
		}
		if cfg.skipTargetConstraintChecks() {
			ctx = target.WithDeferredConstraintChecks(ctx)
		}
		ops.inspect = target.PGFamilyRecoveryColumns
	}
	sqlServerMySQL := r.DBType() == "sqlserver" && w.DBType() == "mysql"
	if base, ok := r.(*source.SQLServerReader); ok && sqlServerMySQL {
		r = source.WrapSQLServerForMySQL(base)
	}
	oscarDameng := r.DBType() == "oscar" && w.DBType() == "dameng"
	if oscarDameng {
		r = source.WrapOscarForDameng(r)
	}
	p := repair.RecoveryPreview{ObjectID: obj.ID, SourceTable: obj.SourceTable, TargetTable: obj.Table, Warnings: []string{"补迁使用当前源数据；执行期间源表和目标表必须停止写入。"}, Related: []repair.Object{}}
	if r.DBType() == "oscar" && w.DBType() == "mysql" {
		if _, err := configureOscarMySQL(ctx, w); err != nil {
			return p, err
		}
	}
	if obj.Kind != "table" && obj.Kind != "data" {
		return p, fmt.Errorf("仅表和数据对象可以接续数据")
	}
	if p.SourceTable == "" {
		p.SourceTable = obj.SourceName
	}
	if p.SourceTable == "" {
		return p, fmt.Errorf("缺少原源表名称，请补齐历史任务配置")
	}
	if p.TargetTable == "" {
		p.TargetTable = obj.TargetName
	}
	if r.DBType() == "mysql" && w.DBType() == "dameng" {
		// Historical ledgers can retain the original case. DM catalog
		// predicates must match the name used by the target dialect.
		p.TargetTable = strings.ToUpper(p.TargetTable)
	}
	schema, err := ops.schema(ctx, w)
	if err != nil {
		return p, err
	}
	if cfg.TargetSchema != "" && schema != cfg.TargetSchema {
		return p, fmt.Errorf("目标有效 schema 已改变")
	}
	p.QualifiedTarget = w.Dialect().QualifyTable(schema, p.TargetTable)
	p.DataRequired = cfg.Content != "schema_only" && !cfg.objectMode() && len(cfg.ViewNames) == 0 && obj.DataStatus != "succeeded"
	var nativeRun *nativeMySQLRun
	if obj.NativeMySQL != nil {
		ctx = validation.WithNativeMySQL(ctx)
		nativeRun, err = previewNativeMySQLReload(ctx, r, w, obj, &p)
		if err != nil {
			return p, err
		}
		if cfg.skipTargetConstraintChecks() {
			ctx = target.WithDeferredConstraintChecks(ctx)
		}
	}
	// The generic SQL Server reader exposes names without schemas. Reject a
	// duplicate name rather than selecting a different source relation by accident.
	if scoped, ok := r.(sqlServerMySQLScope); sqlServerMySQL && ok {
		if e := scoped.PrepareSQLServerMySQLScope(ctx, []string{p.SourceTable}); e != nil {
			return p, fmt.Errorf("核验源表身份: %w", e)
		}
	} else if r.DBType() == "sqlserver" {
		tables, e := r.ListTables(ctx)
		if e != nil {
			return p, fmt.Errorf("核验源表身份: %w", e)
		}
		matches := 0
		for _, name := range tables {
			if name == p.SourceTable {
				matches++
			}
		}
		if matches != 1 {
			return p, fmt.Errorf("源表 %s 的身份不唯一或已不存在，无法安全补迁", p.SourceTable)
		}
	}
	var info *source.TableDDLInfo
	var pgTable *source.PGTable
	if pgFamily {
		pgTable, _, err = r.(*source.PostgresReader).ReadPGFamilyTable(ctx, p.SourceTable, true, !cfg.skipTargetConstraintChecks())
		if err == nil {
			info = &pgTable.Info
		}
	} else {
		info, err = r.GetTableDDLInfo(ctx, p.SourceTable)
	}
	if err != nil {
		return p, fmt.Errorf("读取源表结构: %w", err)
	}
	if info == nil || len(info.Columns) == 0 {
		return p, fmt.Errorf("源表无可用列元数据")
	}
	if reader, ok := partitionSourceReader(r).(source.PartitionReader); ok {
		current, e := reader.PartitionMetadata(ctx, p.SourceTable)
		if e != nil {
			return p, fmt.Errorf("读取源分区定义: %w", e)
		}
		if current != nil || obj.PartitionPlan != nil {
			if oscarDameng {
				return p, fmt.Errorf("神通到达梦仅支持普通表补迁")
			}
			if obj.PartitionPlan == nil {
				return p, fmt.Errorf("旧账本缺少分区快照，请创建新的分区迁移任务")
			}
			if e = partition.Equivalent(obj.PartitionPlan.Source, current); e != nil {
				return p, fmt.Errorf("源分区定义已漂移: %w", e)
			}
			if e = verifyPartitionKeySourceChecks(ctx, r, p.SourceTable, obj.PartitionPlan); e != nil {
				return p, e
			}
			inspector, ok := w.(target.PartitionInspector)
			if !ok {
				return p, fmt.Errorf("目标缺少分区恢复核验能力")
			}
			actual, e := inspector.InspectPartitionTable(ctx, p.TargetTable)
			if e != nil {
				return p, e
			}
			if e = partition.Equivalent(obj.PartitionPlan.Target, actual); e != nil {
				return p, fmt.Errorf("恢复前必须先补齐目标分区结构: %w", e)
			}
			if e = target.VerifyPartitionKeyColumns(ctx, w, p.TargetTable, obj.PartitionPlan); e != nil {
				return p, e
			}
			p.PartitionPlan = obj.PartitionPlan
			counter, ok := partitionSourceReader(r).(source.PartitionCounter)
			if !ok {
				return p, fmt.Errorf("源库缺少逐分区计数能力")
			}
			p.PartitionSourceRows, e = counter.CountPartitionRows(ctx, p.SourceTable, current)
			if e != nil {
				return p, e
			}
			p.PartitionTargetRows, e = inspector.CountPartitionRows(ctx, p.TargetTable, actual)
			if e != nil {
				return p, e
			}
		}
	} else if obj.PartitionPlan != nil {
		return p, fmt.Errorf("源库缺少分区恢复核验能力")
	}
	p.SourceColumns = slices.Clone(info.Columns)
	sqlServerCross := w.DBType() == "sqlserver" && isOraclePGSQLServerSource(r.DBType())
	savedSource := obj.SourceColumns
	currentSource := info.Columns
	if sqlServerCross {
		savedSource, currentSource = sqlServerRawRecoveryColumns(savedSource), sqlServerRawRecoveryColumns(currentSource)
	}
	if w.DBType() == "oracle" && (r.DBType() == "dameng" || r.DBType() == "sqlserver") {
		savedSource = slices.Clone(savedSource)
		currentSource = slices.Clone(currentSource)
		for i := range savedSource {
			savedSource[i].SQLServerDeferredDefault = false
		}
		for i := range currentSource {
			currentSource[i].SQLServerDeferredDefault = false
		}
	}
	if oscarDameng {
		// The derived continuation seed and last observed value can advance
		// since the migration. The identity definition still has to match.
		savedSource, currentSource = oscarDamengIdentityShape(savedSource), oscarDamengIdentityShape(currentSource)
	}
	if sqlServerMySQL {
		savedSource, currentSource = sqlServerMySQLIdentityShape(savedSource), sqlServerMySQLIdentityShape(currentSource)
	}
	if len(savedSource) > 0 && !recoverySourceColumnsMatch(r.DBType(), savedSource, currentSource) {
		return p, fmt.Errorf("源表结构已偏离迁移快照，请重新核对并创建迁移任务")
	}
	if nativeRun != nil {
		p.TargetColumns, err = w.(*target.MySQLWriter).NativeMySQLRecoveryColumns(ctx, p.TargetTable, p.DataRequired)
	} else {
		p.TargetColumns, err = ops.inspect(ctx, w, p.TargetTable)
	}
	if err != nil {
		return p, fmt.Errorf("读取目标表结构: %w", err)
	}
	p.ColumnMapping = map[string]string{}
	for k, v := range obj.ColumnMapping {
		p.ColumnMapping[k] = v
	}
	for k, v := range mapping {
		p.ColumnMapping[k] = v
	}
	for _, c := range info.Columns {
		if p.ColumnMapping[c.Name] == "" {
			p.ColumnMapping[c.Name] = recoveryName(cfg, w.DBType(), r.DBType(), c.Name)
		}
	}
	skipConstraints := sqlServerMySQL && cfg.skipTargetConstraintChecks()
	if nativeRun != nil {
		if err = checkNativeRecoveryDefinition(ctx, r, w, nativeRun, cfg, obj, &p); err != nil {
			return p, err
		}
	} else if pgFamily {
		m := &Migrator{reader: r, writer: w, cfg: cfg}
		if p.TargetTable != m.objName(p.SourceTable) {
			return p, fmt.Errorf("PG 互迁补迁必须沿用原目标表名")
		}
		for _, c := range info.Columns {
			if p.ColumnMapping[c.Name] != m.objName(c.Name) {
				return p, fmt.Errorf("PG 互迁补迁必须沿用原列映射 %s", c.Name)
			}
		}
		if p.DataRequired {
			profile, e := target.InspectPGFamily(ctx, w)
			if e != nil {
				return p, e
			}
			mapped, e := m.pgFamilyMappedTable(&PGFamilyPreflight{Source: r.(*source.PostgresReader).PGProfile(), Target: profile}, pgTable)
			if e != nil {
				return p, e
			}
			if e = target.CheckPGFamilyAppend(ctx, w, p.TargetTable, &mapped.Info, mapped); e != nil {
				return p, e
			}
		}
	} else if err = validateRecoveryColumns(p.SourceColumns, p.TargetColumns, p.ColumnMapping, skipConstraints); err != nil {
		return p, err
	}
	p.TableTypePlan = recoveryTableTypes(obj, p.QualifiedTarget, p.ColumnMapping)
	if p.TableTypePlan != nil {
		obj.Schema, obj.TargetName, obj.TableTypePlan = schema, p.TargetTable, p.TableTypePlan
		if err = target.VerifyRepairTableTypes(ctx, w, obj); err != nil {
			return p, err
		}
		for i := range p.SourceColumns {
			p.SourceColumns[i].RepairTargetType = p.TableTypePlan.ColumnTypes[p.SourceColumns[i].Name]
		}
	}
	if source.IsPGFamily(r.DBType()) && w.DBType() == "mysql" {
		p.PGMySQLColumns, err = planPGMySQLRecoveryColumns(ctx, r, cfg, p)
		if err != nil {
			return p, err
		}
	}
	if oscarDameng {
		mapped := slices.Clone(p.SourceColumns)
		for i := range mapped {
			mapped[i].Name = p.ColumnMapping[mapped[i].Name]
		}
		if err = validateOscarDamengExisting(ctx, w, &source.TableDDLInfo{TableName: p.TargetTable, Columns: mapped}); err != nil {
			return p, err
		}
	}
	if sqlServerCross {
		if setter, ok := w.(sourceTypeSetter); ok {
			setter.SetSourceType(r.DBType())
		}
		for i := range p.SourceColumns {
			if i >= len(obj.SourceColumns) {
				continue
			}
			src, saved := &p.SourceColumns[i], obj.SourceColumns[i]
			src.SQLServerDeferredDefault = saved.SQLServerDeferredDefault
			src.SQLServerIdentitySeed, src.SQLServerIdentityIncrement = saved.SQLServerIdentitySeed, saved.SQLServerIdentityIncrement
		}
		if _, err = planSQLServerDecimals(ctx, r, w, p.SourceTable, p.TargetTable, func(name string) string { return p.ColumnMapping[name] }, p.SourceColumns, true, obj.SourceColumns); err != nil {
			return p, err
		}
		mapped := slices.Clone(p.SourceColumns)
		for i := range mapped {
			mapped[i].Name = p.ColumnMapping[mapped[i].Name]
		}
		if err = ops.prepare(ctx, w, p.TargetTable, mapped); err != nil {
			return p, err
		}
	}
	if r.DBType() == "oscar" && w.DBType() == "mysql" {
		sequences, err := RecoverySequences(ctx, r, w, cfg, p)
		if err != nil {
			return p, err
		}
		for _, seq := range sequences {
			var typ string
			for _, col := range p.SourceColumns {
				if p.ColumnMapping[col.Name] == seq.ColumnName {
					typ = w.Dialect().MapType(col, "oscar", dialect.TypeOpt{})
					break
				}
			}
			if err = w.(oscarMySQLWriter).ValidateOscarMySQLAutoIncrement(ctx, seq, typ, true); err != nil {
				return p, err
			}
		}
	}
	if w.DBType() == "oracle" && (r.DBType() == "dameng" || r.DBType() == "sqlserver") {
		if err = prepareCrossOracleRecovery(ctx, r, w, cfg, &p, related); err != nil {
			return p, err
		}
	}
	if source.IsPGFamily(r.DBType()) && w.DBType() == "oracle" {
		if err = preparePGOracleRecovery(ctx, r, w, &p, related); err != nil {
			return p, err
		}
	}
	if err = inspectMySQLPGSpatialRecovery(ctx, r, w, info, p.TargetTable, p.ColumnMapping); err != nil {
		return p, err
	}
	if r.DBType() == "oracle" && w.DBType() == "mysql" {
		for _, col := range info.Columns {
			if col.OracleMySQLAutoType == "" {
				continue
			}
			checker, ok := w.(oracleMySQLAutoWriter)
			if !ok {
				return p, fmt.Errorf("目标 Writer 缺少自增校验能力")
			}
			if err = checker.ValidateOracleMySQLAutoIncrement(ctx, source.SequenceInfo{TableName: p.TargetTable, ColumnName: p.ColumnMapping[col.Name]}, col.OracleMySQLAutoType, true); err != nil {
				return p, err
			}
		}
	}
	if r.DBType() == "oracle" && w.DBType() == "dameng" {
		if checker, ok := r.(interface {
			ValidateOracleDamengSource(context.Context, []*source.TableDDLInfo) error
		}); ok {
			if err = checker.ValidateOracleDamengSource(ctx, []*source.TableDDLInfo{info}); err != nil {
				return p, fmt.Errorf("补迁源端类型能力检查: %w", err)
			}
		}
		mapped := slices.Clone(p.SourceColumns)
		for i := range mapped {
			mapped[i].Name = p.ColumnMapping[mapped[i].Name]
		}
		targetInfo := &source.TableDDLInfo{TableName: p.TargetTable, Columns: mapped}
		if err = prepareOracleDamengWriter(ctx, w, []*source.TableDDLInfo{targetInfo}, dialect.TypeOpt{CharInLength: cfg.CharInLength, UseNvarchar2: cfg.UseNvarchar2}); err != nil {
			return p, fmt.Errorf("补迁目标能力检查: %w", err)
		}
		if checker, ok := w.(interface {
			ValidateOracleDamengExisting(context.Context, *source.TableDDLInfo, dialect.TypeOpt) error
		}); ok {
			if err = checker.ValidateOracleDamengExisting(ctx, targetInfo, dialect.TypeOpt{CharInLength: cfg.CharInLength, UseNvarchar2: cfg.UseNvarchar2}); err != nil {
				return p, fmt.Errorf("补迁目标类型兼容检查: %w", err)
			}
		}
		if checker, ok := w.(interface {
			ValidateOracleDamengLoadTriggers(context.Context, *source.TableDDLInfo) error
		}); ok {
			if err = checker.ValidateOracleDamengLoadTriggers(ctx, targetInfo); err != nil {
				return p, err
			}
		}
	}
	if nativeRun != nil && p.PartitionPlan != nil {
		p.SourceRows, p.TargetRows, err = nativeRecoveryPartitionTotals(p, p.PartitionSourceRows, p.PartitionTargetRows)
		if err != nil {
			return p, err
		}
	} else {
		p.SourceRows, err = r.CountRows(ctx, p.SourceTable)
		if err != nil {
			return p, fmt.Errorf("读取源表行数: %w", err)
		}
		p.TargetRows, err = w.CountRows(ctx, p.TargetTable)
		if err != nil {
			return p, fmt.Errorf("读取目标表行数: %w", err)
		}
	}

	if (pgFamily || nativeRun != nil) && p.DataRequired && cfg.Content == "data_only" && p.TargetRows > 0 {
		return p, fmt.Errorf("追加目标非空，无法区分原有数据和已提交数据，请核对基线后另建迁移任务")
	}
	if sqlServerMySQL && p.DataRequired {
		if load, ok := w.(interface {
			CheckSQLServerMySQLLoad(context.Context, string) error
		}); ok {
			if err = load.CheckSQLServerMySQLLoad(ctx, p.TargetTable); err != nil {
				return p, err
			}
		}
		if err = validateSQLServerMySQLValues(ctx, r, p.SourceTable, p.SourceColumns, p.TargetColumns, p.ColumnMapping); err != nil {
			return p, err
		}
	}
	if p.DataRequired && r.DBType() == "mysql" && w.DBType() == "dameng" {
		if err = target.CheckMySQLDamengLoadTriggers(ctx, w, strings.ToUpper(p.TargetTable)); err != nil {
			return p, err
		}
	}
	if !p.DataRequired && cfg.Content != "schema_only" && !cfg.objectMode() && len(cfg.ViewNames) == 0 && obj.DataStatus == "succeeded" && p.SourceRows != p.TargetRows && !(cfg.Content == "data_only" && (oscarDameng || (sqlServerMySQL || pgFamily || nativeRun != nil) && p.TargetRows >= p.SourceRows)) {
		return p, fmt.Errorf("已完成的数据行数发生变化，请核对后另行恢复数据")
	}
	for _, o := range related {
		if o.Status == "succeeded" {
			continue
		}
		if nativeRun != nil {
			if !o.TrustedNativeMySQL() || o.Schema != nativeRun.to.schema || o.NativeMySQL.SourceSchema != nativeRun.from.schema || o.NativeMySQL.SourceUUID != nativeRun.from.uuid || o.NativeMySQL.TargetUUID != nativeRun.to.uuid || o.Table != p.TargetTable || o.SourceTable != p.SourceTable {
				return p, fmt.Errorf("关联对象 %s 不属于原 MySQL 同构计划", o.Name)
			}
			p.Related = append(p.Related, o)
			continue
		}
		if o.ManualSQL || pgFamily {
			p.Related = append(p.Related, o)
			continue
		}
		candidate := o
		if !oscarDameng || !o.DiagnosticOnly && o.Sequence == nil {
			candidate = regenerateRepairCandidate(w, cfg, obj, o, p.ColumnMapping)
		}
		if w.DBType() == "mysql" && target.UsesPreparedMySQLComments(r.DBType()) && candidate.Comment != nil &&
			(candidate.Comment.ColumnName != "" || r.DBType() == "mysql" || r.DBType() == "dameng") {
			planner, ok := w.(preparedCommentWriter)
			if !ok {
				return p, fmt.Errorf("目标 Writer 缺少 MySQL 注释准备和执行能力")
			}
			candidate, err = prepareMySQLRecoveryComment(ctx, planner, r.DBType(), o, candidate)
			if err != nil {
				return p, err
			}
		}
		p.Related = append(p.Related, candidate)
	}
	slices.SortStableFunc(p.Related, func(a, b repair.Object) int { return repairKindOrder(a.Kind) - repairKindOrder(b.Kind) })
	p.Fingerprint = recoveryFingerprint(cfg, p)
	return p, nil
}

// Older MySQL snapshots predate COLUMN_TYPE collection. Compare every field
// they did record, then retain the freshly collected declaration in the preview.
// New snapshots still require an exact declaration match.
func recoverySourceColumnsMatch(srcType string, saved, current []source.ColumnInfo) bool {
	if srcType == "mysql" && len(saved) == len(current) {
		current = slices.Clone(current)
		for i := range saved {
			if saved[i].FormattedType == "" {
				current[i].FormattedType = ""
			}
		}
	}
	return repair.Hash(saved) == repair.Hash(current)
}

func sqlServerRawRecoveryColumns(cols []source.ColumnInfo) []source.ColumnInfo {
	cols = slices.Clone(cols)
	for i := range cols {
		c := &cols[i]
		c.SQLServerPrecision, c.SQLServerScale = 0, 0
		c.SQLServerIdentitySeed, c.SQLServerIdentityIncrement = "", ""
		c.SQLServerDeferredDefault = false
		c.Extra = strings.TrimSpace(strings.ReplaceAll(c.Extra, "auto_increment", ""))
	}
	return cols
}

func recoveryName(cfg Config, dst, src, s string) string {
	if dst == "oracle" || dst == "oscar" || oracleDamengUpperNames(src, dst) || (src == "oscar" || src == "mysql") && dst == "dameng" {
		return strings.ToUpper(s)
	}
	if cfg.LowerCaseNames {
		return strings.ToLower(s)
	}
	return s
}
func recoveryFingerprint(cfg Config, p repair.RecoveryPreview) string {
	p.Fingerprint = ""
	cfg.RepairSink = nil
	cfg.RepairObjectSink = nil
	return repair.Hash(struct {
		Config  Config
		Preview repair.RecoveryPreview
	}{cfg, p})
}
func repairKindOrder(k string) int {
	switch k {
	case "table":
		return 0
	case "primary_key":
		return 1
	case "index", "check", "constraint":
		return 2
	case "sequence":
		return 3
	case "foreign_key":
		return 4
	case "view":
		return 5
	case "comment":
		return 6
	case "trigger":
		return 7
	}
	return 7
}

// Recovery uses the repaired target types. Validate column mapping and
// writability here; let the writer and target database handle value conversion.
func validateRecoveryColumns(sourceCols, targetCols []source.ColumnInfo, mapping map[string]string, skipConstraints bool) error {
	actual := map[string]source.ColumnInfo{}
	for _, c := range targetCols {
		actual[c.Name] = c
	}
	used := map[string]bool{}
	sourceNames := map[string]bool{}
	for _, c := range sourceCols {
		sourceNames[c.Name] = true
		n := mapping[c.Name]
		if n == "" {
			return fmt.Errorf("源列 %s 缺少目标映射", c.Name)
		}
		if used[n] {
			return fmt.Errorf("多个源列映射到目标列 %s", n)
		}
		used[n] = true
		dst, ok := actual[n]
		if !ok {
			return fmt.Errorf("目标列不存在: %s → %s", c.Name, n)
		}
		if dst.Generated != "" && !strings.EqualFold(dst.Generated, "NEVER") {
			return fmt.Errorf("目标列 %s 为生成列，不能写入", n)
		}
		if !skipConstraints && c.IsNullable && !dst.IsNullable && c.OracleMySQLAutoType == "" {
			return fmt.Errorf("列 %s → %s 收紧了可空性，请先核对数据及列定义", c.Name, n)
		}
	}
	for k := range mapping {
		if !sourceNames[k] {
			return fmt.Errorf("列映射包含不存在的源列 %s", k)
		}
	}
	for _, c := range targetCols {
		if skipConstraints || used[c.Name] || c.IsNullable || c.Default != nil || c.Identity != "" || c.Extra == "auto_increment" || c.Generated != "" {
			continue
		}
		return fmt.Errorf("未映射的目标必填列 %s 没有默认值", c.Name)
	}
	return nil
}

var recoveryCreateTablePrefix = regexp.MustCompile(`(?i)^CREATE\s+TABLE\s+`)

// Recovery binds to applied target types, independently of any saved draft.
// The column mapping may have changed since the original type plan was saved.
func recoveryTableTypes(obj repair.Object, qualifiedTarget string, mapping map[string]string) *repair.TableTypePlan {
	targetTypes := make(map[string]string)
	if obj.TableTypePlan != nil && recoveryTableCreated(obj, qualifiedTarget) {
		maps.Copy(targetTypes, obj.TableTypePlan.TargetTypes)
	}
	maps.Copy(targetTypes, obj.AppliedTargetColumnTypes)
	if len(targetTypes) == 0 {
		return nil
	}
	sourceTypes := make(map[string]string, len(targetTypes))
	for sourceName, targetName := range mapping {
		if typ := targetTypes[targetName]; typ != "" {
			sourceTypes[sourceName] = typ
		}
	}
	return &repair.TableTypePlan{ColumnTypes: sourceTypes, TargetTypes: targetTypes}
}

func recoveryTableCreated(obj repair.Object, qualifiedTarget string) bool {
	if obj.Status == "succeeded" {
		return true
	}
	return slices.ContainsFunc(obj.Units, func(unit repair.Unit) bool {
		if unit.Status != "succeeded" || unit.Destructive || unit.SQL != unit.OriginalSQL {
			return false
		}
		sql := strings.TrimSpace(unit.SQL)
		prefix := recoveryCreateTablePrefix.FindStringIndex(sql)
		if prefix == nil {
			return false
		}
		tail, matched := strings.CutPrefix(sql[prefix[1]:], qualifiedTarget)
		return matched && strings.HasPrefix(strings.TrimSpace(tail), "(")
	})
}

func recoveryPreviewTargetTypes(p repair.RecoveryPreview) map[string]string {
	if p.TableTypePlan == nil {
		return nil
	}
	return p.TableTypePlan.TargetTypes
}

// RunRecovery never appends after a failed run. Recheck the preview before TRUNCATE;
// retain committed pages and stop immediately on the first uncertain/failed page.
func RunRecovery(ctx context.Context, r source.Reader, w target.Writer, cfg Config, p repair.RecoveryPreview, truncate bool, progress func(repair.RecoveryResult) error) (res repair.RecoveryResult, err error) {
	if r.DBType() == "dameng" && w.DBType() == "dameng" {
		return runDamengNativeRecovery(ctx, r, w, cfg, p, truncate, progress)
	}
	return runRecovery(ctx, r, w, cfg, p, truncate, progress, defaultRecoveryOps())
}
func runRecovery(ctx context.Context, r source.Reader, w target.Writer, cfg Config, p repair.RecoveryPreview, truncate bool, progress func(repair.RecoveryResult) error, ops recoveryOps) (res repair.RecoveryResult, err error) {
	if base, ok := r.(*source.SQLServerReader); ok && w.DBType() == "mysql" {
		r = source.WrapSQLServerForMySQL(base)
	}
	if r.DBType() == "oscar" && w.DBType() == "dameng" {
		r = source.WrapOscarForDameng(r)
	}
	res = repair.RecoveryResult{Status: "running", DataStatus: "running", SourceRows: p.SourceRows, TargetRows: p.TargetRows}
	finish := func(e error) (repair.RecoveryResult, error) {
		if e == nil {
			e = ctx.Err()
		}
		if e != nil {
			if res.Status != "unknown" {
				res.Status = "failed"
			}
			res.Error = e.Error()
			res.DriverError = failure.DriverDiagnostic(e)
			if ctx.Err() != nil {
				res.Status = "unknown"
			}
		} else {
			res.Status = "succeeded"
		}
		if progress != nil {
			if pe := progress(res); pe != nil {
				res.Status = "unknown"
				res.Error = pe.Error()
				return res, pe
			}
		}
		return res, e
	}
	if p.Fingerprint != recoveryFingerprint(cfg, p) {
		return finish(fmt.Errorf("接续预览签名不匹配"))
	}
	obj := repair.Object{ID: p.ObjectID, Kind: "table", AppliedTargetColumnTypes: recoveryPreviewTargetTypes(p), SourceName: p.SourceTable, SourceTable: p.SourceTable, Table: p.TargetTable, TargetName: p.TargetTable, SourceColumns: p.SourceColumns, ColumnMapping: p.ColumnMapping, PartitionPlan: p.PartitionPlan}
	if native := p.NativeMySQL; native != nil {
		obj.NativeMySQL, obj.Schema, obj.SourceDDL = &native.Session, native.Schema, native.SourceDDL
		ctx = validation.WithNativeMySQL(ctx)
		if cfg.skipTargetConstraintChecks() {
			ctx = target.WithDeferredConstraintChecks(ctx)
		}
	}
	if !p.DataRequired {
		obj.DataStatus = "succeeded"
		if cfg.Content == "schema_only" || cfg.objectMode() || len(cfg.ViewNames) > 0 {
			obj.DataStatus = "not_required"
		}
	}
	previewContext := WithCrossOracleEvidence(WithPGOracleRecoveryEvidence(ctx, p.PGOracleSequences), p.CrossOracleSequences)
	fresh, e := previewRecovery(previewContext, r, w, cfg, obj, p.Related, p.ColumnMapping, ops)
	if e != nil {
		return finish(e)
	}
	if fresh.SourceRows != p.SourceRows || fresh.TargetRows != p.TargetRows || repair.Hash(fresh.SourceColumns) != repair.Hash(p.SourceColumns) || repair.Hash(fresh.TargetColumns) != repair.Hash(p.TargetColumns) {
		return finish(fmt.Errorf("源／目标结构或行数已变化，请重新预览并确认"))
	}
	if p.NativeMySQL != nil && repair.Hash(fresh.NativeMySQL) != repair.Hash(p.NativeMySQL) {
		return finish(fmt.Errorf("MySQL 补迁实例或表定义发生变化，请重新预览并确认"))
	}
	if repair.Hash(fresh.PartitionSourceRows) != repair.Hash(p.PartitionSourceRows) || repair.Hash(fresh.PartitionTargetRows) != repair.Hash(p.PartitionTargetRows) {
		return finish(fmt.Errorf("源／目标逐分区行数已变化，请重新预览并确认"))
	}
	if repair.Hash(fresh.PGOracleSequences) != repair.Hash(p.PGOracleSequences) {
		return finish(fmt.Errorf("PG 序列状态或工具身份已变化，请重新预览并确认"))
	}
	if repair.Hash(fresh.CrossOracleSequences) != repair.Hash(p.CrossOracleSequences) {
		return finish(fmt.Errorf("跨库序列状态、绑定或身份已变化，请重新预览"))
	}
	// Runtime source metadata (such as DM's actual floating storage family) is
	// deliberately not serialized in the preview. Use the freshly read copy.
	p.SourceColumns = fresh.SourceColumns
	if !p.DataRequired {
		res.DataStatus = obj.DataStatus
		return finish(nil)
	}
	if p.TargetRows > 0 && !truncate {
		return finish(fmt.Errorf("目标表非空，必须单独确认清空本表后完整重导"))
	}
	pgFamily := source.IsPGFamily(r.DBType()) && source.IsPGFamily(w.DBType())
	if pgFamily && cfg.skipTargetConstraintChecks() {
		ctx = target.WithDeferredConstraintChecks(ctx)
	}
	pgMySQL := source.IsPGFamily(r.DBType()) && w.DBType() == "mysql"
	if pgMySQL {
		p.SourceColumns = fresh.PGMySQLColumns
		if e = validatePGMySQLRecoveryNumbers(ctx, r, p, cfg.PageSize); e != nil {
			return finish(e)
		}
	}
	if p.TableTypePlan != nil {
		types := p.TableTypePlan.ColumnTypes
		if pgMySQL {
			// The PG numeric codec has already checked the exact mapped range
			// and scale. The generic checks still cover edited nonnumeric columns.
			types = maps.Clone(types)
			for _, c := range p.SourceColumns {
				if pgMySQLNumericColumn(c) {
					delete(types, c.Name)
				}
			}
		}
		if e = validateRepairTypeValues(ctx, r, p.SourceTable, p.SourceColumns, types, cfg.PageSize, w.DBType()); e != nil {
			return finish(e)
		}
	}
	contentValidation, e := freezePartitionRecoveryValidation(ctx, r, w, cfg, p)
	if e != nil {
		return finish(e)
	}
	if setter, ok := w.(sourceTypeSetter); ok {
		setter.SetSourceType(r.DBType())
	}
	mapped := slices.Clone(p.SourceColumns)
	for i := range mapped {
		mapped[i].Name = p.ColumnMapping[mapped[i].Name]
	}
	if native := p.NativeMySQL; native != nil {
		writer := w.(*target.MySQLWriter)
		if e = checkNativeRecoveryTarget(ctx, writer, p); e != nil {
			return finish(e)
		}
		p.SourceColumns = source.NativeMySQLWriteColumns(p.SourceColumns)
		// Never empty a data-only target. A nonempty append has already
		// failed the re-preview and an empty append needs no TRUNCATE.
		truncate = truncate && cfg.Content != "data_only"
		ops.truncate = func(ctx context.Context, _ target.Writer, table string) error {
			if e := checkNativeRecoveryTarget(ctx, writer, p); e != nil {
				return e
			}
			// This dedicated session checks the original server UUID and
			// enforces foreign keys. Inbound references prevent TRUNCATE.
			return writer.ExecuteNativeMySQLDDL(ctx, native.Schema, &native.Session, []dialect.Statement{{SQL: "TRUNCATE TABLE " + nativeQualified(native.Schema, table)}})
		}
	} else if pgFamily {
		// The preview just verified all columns, including generated expressions.
		// The native COPY stream must omit generated columns.
		p.SourceColumns = slices.DeleteFunc(slices.Clone(p.SourceColumns), func(c source.ColumnInfo) bool { return c.Generated != "" })
		ops.truncate = func(ctx context.Context, w target.Writer, table string) error {
			if err := target.CheckPGFamilyTriggers(ctx, w, table); err != nil {
				return err
			}
			return target.ExecPGFamily(ctx, w, pgFamilySQL("TRUNCATE TABLE "+p.QualifiedTarget))
		}
	} else if e = ops.prepare(ctx, w, p.TargetTable, mapped); e != nil {
		return finish(e)
	}
	if p.PartitionPlan != nil {
		if e = recoverPartitionRows(ctx, r, w, cfg, p, truncate, progress, ops, &res); e != nil {
			return finish(e)
		}
	} else if p.NativeMySQL != nil {
		if e = recoverStreamRows(ctx, nativeRecoveryStream(r, p, cfg.MySQLReadStrategy), w, cfg, p, truncate, progress, ops, &res); e != nil {
			return finish(e)
		}
	} else if pgFamily {
		stream := func(ctx context.Context, name string, size int, consume func([]string, []string, [][]any) error) error {
			return r.(*source.PostgresReader).StreamPGFamily(ctx, &source.TableDDLInfo{TableName: name, Columns: p.SourceColumns}, size, consume)
		}
		if e = recoverStreamRows(ctx, stream, w, cfg, p, truncate, progress, ops, &res); e != nil {
			return finish(e)
		}
	} else if r.DBType() == "sqlserver" && w.DBType() == "mysql" {
		reader, ok := r.(sqlServerMySQLStreamer)
		if !ok {
			return finish(fmt.Errorf("补迁缺少 SQL Server 流式读取能力"))
		}
		if e = recoverStreamRows(ctx, reader.StreamSQLServerMySQLRows, w, cfg, p, truncate, progress, ops, &res); e != nil {
			return finish(e)
		}
	} else if _, ok := r.(crossStreamReader); ok && ((w.DBType() == "oracle" && (r.DBType() == "dameng" || r.DBType() == "sqlserver")) || (w.DBType() == "sqlserver" && r.DBType() == "dameng")) {
		if e = recoverCrossRows(ctx, r, w, cfg, p, truncate, progress, ops, &res); e != nil {
			return finish(e)
		}
	} else if r.DBType() == "oscar" && (w.DBType() == "mysql" || w.DBType() == "dameng") {
		if e = recoverOscarRows(ctx, r, w, cfg, p, truncate, progress, ops, &res); e != nil {
			return finish(e)
		}
	} else {
		// Read a page and the paging key before clearing anything. Conversion errors on
		// later pages still stop; a preview is not represented as a full-data guarantee.
		pks, e := r.GetPrimaryKey(ctx, p.SourceTable)
		if e != nil {
			return finish(e)
		}
		pageSize := int64(cfg.PageSize)
		if pageSize <= 0 || pageSize > 20000 {
			pageSize = 2000
		}
		readPage := func(offset int64) ([]string, []string, [][]any, error) {
			if pgMySQL {
				return readPGMySQLPage(ctx, r, p.SourceTable, pks, offset, pageSize, p.SourceColumns)
			}
			return r.ReadPage(ctx, p.SourceTable, pks, offset, pageSize)
		}
		cols, types, first, e := readPage(0)
		if e != nil {
			return finish(e)
		}
		if e = checkRecoveryPageColumns(p, cols); e != nil {
			return finish(e)
		}
		if p.SourceRows > 0 && len(first) == 0 {
			return finish(fmt.Errorf("源行数与首批读取不一致，请重新预检"))
		}
		if pgMySQL {
			first, e = convertPGPage(source.PGTable{Info: source.TableDDLInfo{TableName: p.SourceTable, Columns: p.SourceColumns}}, cols, first)
			if e != nil {
				return finish(e)
			}
		}
		if progress != nil {
			if e = progress(res); e != nil {
				return finish(e)
			}
		}
		if truncate {
			if e = ops.truncate(ctx, w, p.TargetTable); e != nil {
				return finish(e)
			}
			res.TargetRows = 0
		}
		write := func(cols, types []string, rows [][]any) error {
			if e := ctx.Err(); e != nil {
				return e
			}
			if len(rows) == 0 {
				return nil
			}
			dst := make([]string, len(cols))
			for i, c := range cols {
				dst[i] = p.ColumnMapping[c]
			}
			if e := w.CopyData(ctx, p.TargetTable, dst, types, rows); e != nil {
				res.Status = "unknown"
				return fmt.Errorf("写入失败，已确认提交 %d 行；禁止追加重试: %w", res.CommittedRows, e)
			}
			res.CommittedRows += int64(len(rows))
			if progress != nil {
				return progress(res)
			}
			return nil
		}
		if e = write(cols, types, first); e != nil {
			return finish(e)
		}
		if int64(len(first)) == pageSize {
			for offset := pageSize; ; offset += pageSize {
				if e = ctx.Err(); e != nil {
					return finish(e)
				}
				cols, types, rows, e := readPage(offset)
				if e != nil {
					return finish(e)
				}
				if e = checkRecoveryPageColumns(p, cols); e != nil {
					return finish(e)
				}
				if pgMySQL {
					rows, e = convertPGPage(source.PGTable{Info: source.TableDDLInfo{TableName: p.SourceTable, Columns: p.SourceColumns}}, cols, rows)
					if e != nil {
						return finish(e)
					}
				}
				if e = write(cols, types, rows); e != nil {
					return finish(e)
				}
				if int64(len(rows)) < pageSize {
					break
				}
			}
		}
	}
	after := res.SourceRows
	if p.NativeMySQL == nil || p.PartitionPlan == nil {
		res.TargetRows, e = w.CountRows(ctx, p.TargetTable)
		if e != nil {
			return finish(e)
		}
		after, e = r.CountRows(ctx, p.SourceTable)
		if e != nil {
			return finish(e)
		}
	}
	if after != p.SourceRows || res.CommittedRows != p.SourceRows || res.TargetRows != res.CommittedRows {
		return finish(fmt.Errorf("行数核验失败：预览源=%d 当前源=%d 已提交=%d 目标=%d", p.SourceRows, after, res.CommittedRows, res.TargetRows))
	}
	if e = contentValidation.validate(ctx, r, w, p); e != nil {
		return finish(e)
	}
	if e = ctx.Err(); e != nil {
		return finish(e)
	}
	res.DataStatus = "succeeded"
	if p.NativeMySQL != nil {
		if truncate {
			if e = restoreNativeRecoverySeed(ctx, w.(*target.MySQLWriter), p); e != nil {
				return finish(fmt.Errorf("数据已导入并核验，MySQL 自增校准失败: %w", e))
			}
		}
		return finish(nil)
	}
	if pgFamily {
		if _, e = target.AdvancePGFamilySequences(ctx, w, p.TargetTable); e != nil {
			return finish(fmt.Errorf("数据已导入并核验，PG 序列校准失败: %w", e))
		}
		return finish(nil)
	}
	if source.IsPGFamily(r.DBType()) && w.DBType() == "oracle" {
		plans := fresh.PGOracleSequences[:0]
		for _, plan := range fresh.PGOracleSequences {
			if plan.Identity != nil {
				plans = append(plans, plan)
			}
		}
		if e = target.CalibratePGOracleRecovery(ctx, w, p.TargetTable, plans); e != nil {
			return finish(fmt.Errorf("数据已导入并核验，PG 序列校准失败: %w", e))
		}
		return finish(nil)
	}
	sequences, e := RecoverySequences(ctx, r, w, cfg, p)
	if e != nil {
		return finish(e)
	}
	// Selected sequence objects are created later in the confirmed dependency
	// list. Calibrating their missing binding here would prevent that continuation.
	ready := sequences[:0]
	for _, seq := range sequences {
		deferred := false
		for _, related := range p.Related {
			if related.Kind == "sequence" && related.Status != "succeeded" && related.Sequence != nil && nativeSequenceDependsOn(*related.Sequence, p.TargetTable) && nativeSequenceKey(*related.Sequence) == nativeSequenceKey(seq) {
				deferred = true
			}
		}
		if !deferred {
			ready = append(ready, seq)
		}
	}
	if e = ops.calibrate(ctx, w, p.TargetTable, ready); e != nil {
		return finish(fmt.Errorf("数据已导入并核验，自增校准失败: %w", e))
	}
	return finish(nil)
}
func RecoverySequences(ctx context.Context, r source.Reader, w target.Writer, cfg Config, p repair.RecoveryPreview) ([]source.SequenceInfo, error) {
	if p.NativeMySQL != nil {
		return nil, nil
	}
	if source.IsPGFamily(r.DBType()) && source.IsPGFamily(w.DBType()) {
		return nil, nil
	}
	if r.DBType() == "oscar" && w.DBType() == "dameng" {
		var sequences []source.SequenceInfo
		for _, col := range p.SourceColumns {
			if col.IdentityInfo != nil {
				name := p.ColumnMapping[col.Name]
				if name == "" {
					return nil, fmt.Errorf("自增列 %s 无目标映射", col.Name)
				}
				sequences = append(sequences, source.SequenceInfo{TableName: p.TargetTable, ColumnName: name, StartValue: col.IdentityInfo.Seed, IdentityInfo: col.IdentityInfo})
			}
		}
		return sequences, nil
	}
	if w.DBType() == "oracle" && (r.DBType() == "dameng" || r.DBType() == "sqlserver") {
		return p.CrossOracleSequences, nil
	}
	if source.IsPGFamily(r.DBType()) && w.DBType() == "oracle" {
		_, err := PGOracleRecoveryPlans(ctx, r, w, p, p.Related)
		return nil, err // The generic AUTO_INCREMENT model cannot carry PG identity.
	}
	if w.DBType() == "sqlserver" && isOraclePGSQLServerSource(r.DBType()) {
		return sqlServerRecoverySequences(ctx, r, w, cfg, p)
	}
	m := Migrator{reader: r, writer: w, cfg: cfg}
	table := map[string]bool{p.SourceTable: true}
	values, err := m.migrationSequences(ctx, table, table)
	if err != nil {
		return nil, err
	}
	if r.DBType() == "oracle" && w.DBType() == "dameng" {
		values = source.FilterNativeSequences(values, map[string]bool{p.SourceTable: true})
	}
	out := []source.SequenceInfo{}
	for _, v := range values {
		if v.Native != nil && r.DBType() == "oracle" && w.DBType() == "dameng" {
			if preparer, ok := r.(interface {
				PrepareNativeSequence(context.Context, source.SequenceInfo) (source.SequenceInfo, error)
			}); ok && v.Unsupported == "" {
				var e error
				v, e = preparer.PrepareNativeSequence(ctx, v)
				if e != nil {
					return nil, e
				}
			}
			n := *v.Native
			n.Bindings = nil
			for _, b := range v.Native.Bindings {
				if b.TableName != p.SourceTable {
					continue
				}
				name := p.ColumnMapping[b.ColumnName]
				if name == "" {
					return nil, fmt.Errorf("序列绑定列 %s 无目标映射", b.ColumnName)
				}
				b.SourceColumnName = b.ColumnName
				b.TableName, b.ColumnName, b.TriggerName = p.TargetTable, name, strings.ToUpper(b.TriggerName)
				n.Bindings = append(n.Bindings, b)
			}
			if len(n.Bindings) > 0 {
				n.Name = strings.ToUpper(n.Name)
				v.Native = &n
				v.TableName, v.ColumnName = p.TargetTable, n.Bindings[0].ColumnName
				// Pending sequence repairs are deferred after this inventory is
				// collected. Keep invalid metadata for that decision; the writer
				// validates any sequence that is actually selected for calibration.
				if normalized, e := dialect.NormalizeOracleDamengSequence(v); e == nil {
					v = normalized
				}
				out = append(out, v)
			}
			continue
		}
		if v.TableName != p.SourceTable {
			continue
		}
		if r.DBType() == "sqlserver" && w.DBType() == "mysql" {
			v = sqlServerMySQLSequence(v)
			if v.Unsupported != "" {
				continue
			}
		}
		v.TableName = p.TargetTable
		name := p.ColumnMapping[v.ColumnName]
		if name == "" {
			return nil, fmt.Errorf("自增列 %s 无目标映射", v.ColumnName)
		}
		v.ColumnName = name
		out = append(out, v)
	}
	return out, nil
}
func checkRecoveryPageColumns(p repair.RecoveryPreview, cols []string) error {
	if len(cols) != len(p.SourceColumns) {
		return fmt.Errorf("源分页列数与预览不同")
	}
	for i, c := range p.SourceColumns {
		if c.Name != cols[i] {
			return fmt.Errorf("源分页列顺序与预览不同")
		}
	}
	return nil
}

func regenerateRepairCandidate(w target.Writer, cfg Config, table, o repair.Object, mapping map[string]string) repair.Object {
	if o.PGOracleSequence != nil {
		for _, binding := range o.PGOracleSequence.Bindings {
			if binding.SourceTable == table.SourceTable || binding.SourceTable == table.SourceName {
				if mapping[binding.SourceColumn] != binding.Column || table.Table != binding.Table {
					o.RequiresReview, o.DiagnosticOnly, o.Status, o.Error = true, true, "blocked", "PG 序列/触发器列映射已改变，冻结程序不能自动改绑"
					return o
				}
			}
		}
		return o
	}
	// A column rename cannot recover missing source identity state. Keep the
	// failure instead of generating a sequence with an invented start value.
	if o.Sequence != nil && o.Sequence.Unsupported != "" {
		return o
	}
	if o.ManualTrigger != nil {
		// Manual procedural SQL is the accepted target definition. Regenerating
		// it from an archived conversion plan would undo the user's repair.
		// Column renames still require an explicit new manual revision.
		previous := o.ColumnMapping
		if len(previous) == 0 {
			previous = table.ColumnMapping
		}
		for sourceName, targetName := range mapping {
			oldName := previous[sourceName]
			if oldName == "" {
				oldName = sourceName
			}
			if oldName != targetName {
				o.RequiresReview = true
				return o
			}
		}
		return o
	}
	if o.MySQLDamengTrigger != nil {
		plan := o.MySQLDamengTrigger
		if err := mysqldmtrigger.ValidatePlan(*plan); err != nil {
			o.Status, o.Error, o.DiagnosticOnly = "blocked", err.Error(), true
			return o
		}
		for _, sourceTable := range plan.SourceTables {
			if sourceTable.TableName != table.SourceName && sourceTable.TableName != table.SourceTable {
				continue
			}
			for _, column := range sourceTable.Columns {
				expected := plan.Options.ColumnNames[sourceTable.TableName][column.Name]
				if mapped, ok := mapping[column.Name]; !ok || expected == "" || mapped != expected {
					o.Status, o.Error, o.DiagnosticOnly = "blocked", "表列映射已改变，请重新迁移触发器；原生成达梦 SQL 不能跟随手工映射重放", true
					return o
				}
			}
		}
		o.RequiresReview = false
		return o
	}
	if o.MySQLPGTrigger != nil {
		if err := mysqltrigger.ValidatePlan(*o.MySQLPGTrigger); err != nil {
			o.Status, o.Error, o.DiagnosticOnly = "blocked", err.Error(), true
			return o
		}
		// A trigger body is frozen SQL, not a draft that can safely follow arbitrary
		// column swaps. Even a swap between equal-typed columns changes its meaning.
		for _, sourceTable := range o.MySQLPGTrigger.SourceTables {
			if sourceTable.TableName != table.SourceName && sourceTable.TableName != table.SourceTable {
				continue
			}
			for _, col := range sourceTable.Columns {
				expected := col.Name
				if o.MySQLPGTrigger.LowerCaseNames {
					expected = strings.ToLower(expected)
				}
				if mapped, ok := mapping[col.Name]; ok && mapped != expected {
					o.Status, o.Error, o.DiagnosticOnly = "blocked", "表列映射已改变，请重新迁移触发器；原生成 SQL 不能跟随手工映射重放", true
					return o
				}
			}
		}
		// The immutable program is reviewed as a whole at execution confirmation;
		// it has no editable draft that could clear the ordinary review gate.
		o.RequiresReview = false
		return o
	}
	if o.Sequence != nil && o.Sequence.Native != nil && nativeSequenceDependsOn(*o.Sequence, table.Table) {
		v, changed := *o.Sequence, false
		n := *v.Native
		n.Bindings = slices.Clone(n.Bindings)
		for i, b := range n.Bindings {
			if b.TableName != table.Table {
				continue
			}
			sourceColumn := b.SourceColumnName
			if sourceColumn == "" {
				for sourceName, targetName := range table.ColumnMapping {
					if targetName == b.ColumnName {
						sourceColumn = sourceName
					}
				}
			}
			if name := mapping[sourceColumn]; name != "" && name != b.ColumnName {
				n.Bindings[i].ColumnName, n.Bindings[i].SourceColumnName = name, sourceColumn
				if v.TableName == table.Table && v.ColumnName == b.ColumnName {
					v.ColumnName = name
				}
				changed = true
			}
		}
		if !changed {
			return o
		}
		v.Native, o.RequiresReview = &n, true
		o.Sequence = &v
		ss := w.Dialect().SequenceStatements(o.Schema, v, "")
		o.SuggestedDDL = dialect.JoinSQL(ss)
		custom := false
		for _, u := range o.Units {
			custom = custom || strings.TrimSpace(u.SQL) != strings.TrimSpace(u.OriginalSQL)
		}
		if !custom {
			o.Units = unitsFor(ss)
		}
		if o.Table == table.Table {
			o.ColumnMapping = copyRepairColumnMapping(mapping)
		}
		return o
	}
	old := o.ColumnMapping
	referenceOnly := o.ForeignKey != nil && o.Table != table.Table && o.ForeignKey.RefTable == table.Table
	if referenceOnly {
		old = o.RefColumnMapping
	}
	if len(old) == 0 {
		old = table.ColumnMapping
	}
	if repair.Hash(old) == repair.Hash(mapping) {
		return o
	}
	renames := map[string]string{}
	for sourceName, newName := range mapping {
		oldName := old[sourceName]
		if oldName == "" {
			oldName = sourceName
		}
		if oldName != newName {
			renames[oldName] = newName
		}
	}
	if len(renames) == 0 {
		return o
	}
	affected := o.Table == table.Table || o.ForeignKey != nil && o.ForeignKey.RefTable == table.Table || o.Kind == "view"
	if !affected {
		return o
	}
	o.RequiresReview = true
	rename := func(s string) string {
		if n, ok := renames[s]; ok {
			return n
		}
		return s
	}
	names := func(ss []string) []string {
		ss = slices.Clone(ss)
		for i, s := range ss {
			ss[i] = rename(s)
		}
		return ss
	}
	var ss []dialect.Statement
	switch {
	case o.Index != nil:
		v := *o.Index
		if v.Unsupported != "" || v.Definition != "" {
			return o
		}
		v.Columns = names(v.Columns)
		o.Index = &v
		ss = w.Dialect().IndexStatements(o.Schema, v)
	case o.ForeignKey != nil:
		v := *o.ForeignKey
		if v.TableName == table.Table {
			v.Columns = names(v.Columns)
		}
		if v.RefTable == table.Table {
			v.RefColumns = names(v.RefColumns)
		}
		o.ForeignKey = &v
		ss = w.Dialect().ForeignKeyStatements(o.Schema, v)
	case o.Sequence != nil:
		v := *o.Sequence
		if v.TableName == table.Table {
			v.ColumnName = rename(v.ColumnName)
		}
		if v.Native != nil {
			n := *v.Native
			n.Bindings = slices.Clone(n.Bindings)
			for i, b := range n.Bindings {
				if b.TableName == table.Table {
					n.Bindings[i].ColumnName = rename(b.ColumnName)
				}
			}
			v.Native = &n
		}
		o.Sequence = &v
		owner := ""
		if cfg.ChangeOwner {
			owner = cfg.TargetSchema
		}
		ss = w.Dialect().SequenceStatements(o.Schema, v, owner)
	case o.Comment != nil:
		v := *o.Comment
		v.ColumnName = rename(v.ColumnName)
		o.Comment = &v
		ss = w.Dialect().CommentStatements(o.Schema, v)
	default:
		return o
	}
	o.SuggestedDDL = dialect.JoinSQL(ss)
	custom := false
	for _, u := range o.Units {
		if strings.TrimSpace(u.SQL) != strings.TrimSpace(u.OriginalSQL) {
			custom = true
		}
	}
	if !custom {
		o.Units = unitsFor(ss)
	}
	updated := map[string]string{}
	for k, v := range mapping {
		updated[k] = v
	}
	if referenceOnly {
		o.RefColumnMapping = updated
	} else {
		o.ColumnMapping = updated
	}
	if o.ForeignKey != nil && o.Table == table.Table && o.ForeignKey.RefTable == table.Table {
		o.RefColumnMapping = updated
	}
	return o
}
