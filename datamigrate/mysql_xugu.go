package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

func (m *Migrator) isMySQLXugu() bool {
	return m.cfg.TargetDBType == "xugu" && m.reader.DBType() == "mysql"
}

func (m *Migrator) mySQLXuguTableCoversIndex(ctx context.Context, index source.IndexInfo) bool {
	if !m.isXuguMigration() || m.cfg.objectMode() || m.cfg.Content == "data_only" || len(index.Columns) != 1 {
		return false
	}
	if !index.IsPrimary {
		hasPrefix := func(length int) bool { return length > 0 }
		if index.Unsupported != "" || index.MySQLExpression != "" ||
			(index.Method != "" && !strings.EqualFold(index.Method, "BTREE")) ||
			slices.Contains(index.Descending, true) || slices.ContainsFunc(index.MySQLPrefixLengths, hasPrefix) ||
			slices.ContainsFunc(index.PrefixLengths, hasPrefix) {
			return false
		}
	}
	info, err := m.sourceTableDDLInfo(ctx, index.TableName)
	if err != nil || info == nil {
		return false
	}
	if m.isMySQLXugu() {
		info, err = m.mySQLXuguTargetTable(ctx, info)
		if err != nil {
			return false
		}
	}
	for _, column := range info.Columns {
		if column.Name == index.Columns[0] && column.XuguIdentityNext != "" {
			if m.isPGXugu() && !index.IsPrimary {
				return index.IsUnique && index.PG != nil && index.PG.ConstraintType == "u" && index.PG.ConstraintName == column.XuguIdentityKeyName
			}
			return !index.IsPrimary || column.XuguIdentityPrimaryKey
		}
	}
	return false
}

func (m *Migrator) checkXuguMigration(ctx context.Context) bool {
	started := time.Now()
	m.log.Info("正在检查迁移条件…")
	p := m.preparePartitionsWithProgress(ctx, func(progress PartitionCheckProgress) {
		switch progress.Stage {
		case "listing":
			m.log.Info("正在读取源表清单…")
		case "source":
			m.log.Infof("检查源表分区：%d/%d 张表", progress.Checked, progress.Total)
		case "target":
			m.log.Info("正在校验虚谷目标分区兼容性和约束…")
		case "xugu_target":
			m.log.Infof("检查目标分区：%d/%d 张表", progress.Checked, progress.Total)
		case "xugu_prepare":
			m.log.Infof("检查表结构与写入映射：%d/%d 张表", progress.Checked, progress.Total)
		}
	})
	elapsed := time.Since(started).Round(time.Millisecond)
	if cause := context.Cause(ctx); errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		m.log.Warnf("迁移条件检查已取消，耗时 %s", elapsed)
		return false
	}
	if p.FatalError == "" && !p.CanStart && len(p.Tables) == 0 {
		p.Ready = false
		p.FatalError = "所选范围没有可迁移的源表"
	}
	for _, issue := range p.Issues {
		if issue.Severity == "warning" {
			m.log.Warnf("源表 %s：%s", issue.Object.Name, issue.Reason)
			continue
		}
		m.log.Warnf("源表 %s 未通过预检：%s", issue.Object.Name, issue.Reason)
	}
	if p.FatalError != "" {
		m.log.Errorf("迁移条件检查失败，耗时 %s：%s", elapsed, p.FatalError)
		return false
	}
	if !p.CanStart {
		m.log.Errorf("全部 %d 张表未通过预检，耗时 %s", len(p.Tables), elapsed)
		return false
	}
	if m.isPGXugu() {
		for _, table := range p.Tables {
			if !m.partitionState.blocked[table.SourceTable] {
				m.log.Infof("预检通过，可以迁移表 %s", table.SourceTable)
			}
		}
	}
	m.log.Infof("迁移条件检查完成，耗时 %s，%d 张表可迁移，%d 张表被跳过", elapsed, len(p.Tables)-len(m.partitionState.blocked), len(m.partitionState.blocked))
	return true
}

// The reader may fail before an INSERT reaches the server. Report the prepared
// target shape without persisting any bound row data in the job history.
func (m *Migrator) xuguCopyFailure(ctx context.Context, table string, err error) ObjectResult {
	targetName := m.objName(table)
	result := (ObjectResult{Name: table, SourceName: table, TargetName: targetName, TargetSchema: m.cfg.TargetSchema, Stage: "data", Error: err.Error()}).withDriverError(err)
	info, metadataErr := m.sourceTableDDLInfo(ctx, table)
	if metadataErr != nil || info == nil || len(info.Columns) == 0 {
		return result
	}
	d := m.writer.Dialect()
	columns := make([]string, len(info.Columns))
	params := make([]string, len(info.Columns))
	for i, col := range info.Columns {
		columns[i] = d.QuoteIdent(m.targetColumn(table, col.Name))
		params[i] = "?"
	}
	result.DDL = "INSERT INTO " + d.QualifyTable(m.cfg.TargetSchema, targetName) + " (" + strings.Join(columns, ", ") + ") VALUES (" + strings.Join(params, ", ") + ")"
	result.Suggestion = "SQL 为参数化单行写入模板。重试前请核对目标表已提交的数据。"
	return result
}

type mysqlXuguTablePreparer interface {
	PrepareMySQLXugu(context.Context, *source.TableDDLInfo, dialect.NameFunc, bool) error
}

type mysqlXuguIdentityCheck struct {
	plainColumns []string
	err          error
}

// Partition planning, table creation and index creation share one source probe per table.
func (m *Migrator) mySQLXuguTargetTable(ctx context.Context, info *source.TableDDLInfo) (*source.TableDDLInfo, error) {
	if info == nil || m.cfg.objectMode() || len(m.cfg.ViewNames) > 0 || !slices.ContainsFunc(info.Columns, source.ColumnInfo.NeedsMySQLXuguIdentityProbe) {
		return info, nil
	}
	check, ok := m.xuguIdentityChecks[info.TableName]
	if !ok {
		reader, ok := m.reader.(interface {
			MySQLXuguDuplicateIdentityColumns(context.Context, *source.TableDDLInfo) ([]string, error)
		})
		if !ok {
			return nil, fmt.Errorf("表 %s 的 MySQL Reader 缺少自增列历史值查重能力", info.TableName)
		}
		check.plainColumns, check.err = reader.MySQLXuguDuplicateIdentityColumns(ctx, info)
		if m.xuguIdentityChecks == nil {
			m.xuguIdentityChecks = make(map[string]mysqlXuguIdentityCheck)
		}
		m.xuguIdentityChecks[info.TableName] = check
	}
	if check.err != nil {
		return nil, check.err
	}
	return withMySQLXuguPlainColumns(info, check.plainColumns), nil
}

func withMySQLXuguPlainColumns(info *source.TableDDLInfo, columns []string) *source.TableDDLInfo {
	if len(columns) == 0 {
		return info
	}
	mapped := cloneSourceTableDDLInfo(info)
	for i := range mapped.Columns {
		c := &mapped.Columns[i]
		if !slices.Contains(columns, c.Name) {
			continue
		}
		extra := slices.DeleteFunc(strings.Fields(c.Extra), func(attr string) bool {
			return strings.EqualFold(attr, "auto_increment")
		})
		c.Extra = strings.Join(extra, " ")
		c.XuguIdentityNext, c.XuguIdentityIncrement = "", 0
		c.XuguIdentityUnique, c.XuguIdentityPrimaryKey, c.XuguIdentityKeyName = false, false, ""
	}
	return mapped
}

// Register the same source columns for regular and partitioned batch writes.
// Preparation runs serially, before workers start writing.
func (m *Migrator) prepareMySQLXuguTable(ctx context.Context, table string) (err error) {
	if m.cfg.objectMode() || len(m.cfg.ViewNames) > 0 {
		return nil
	}
	if cached, ok := m.xuguPrepared[table]; ok {
		return cached
	}
	if m.xuguPrepared == nil {
		m.xuguPrepared = make(map[string]error)
	}
	defer func() { m.xuguPrepared[table] = err }()
	w, ok := m.writer.(mysqlXuguTablePreparer)
	if !ok {
		return fmt.Errorf("虚谷 Writer 缺少表结构与列值映射能力")
	}
	info, err := m.sourceTableDDLInfo(ctx, table)
	if err != nil {
		return err
	}
	if info == nil || len(info.Columns) == 0 {
		return fmt.Errorf("表 %s 缺少列元数据", table)
	}
	mapped, err := m.mySQLXuguTargetTable(ctx, info)
	if err != nil {
		return err
	}
	if err := w.PrepareMySQLXugu(m.targetConstraintContext(ctx), mapped, m.objName, m.cfg.Content == "data_only"); err != nil {
		return err
	}
	if m.cfg.Content != "schema_only" {
		if err := m.validateMySQLXuguNumericData(ctx, info); err != nil {
			return err
		}
		if reader, ok := m.reader.(interface{ PrepareMySQLXuguRead(*source.TableDDLInfo) }); ok {
			reader.PrepareMySQLXuguRead(info)
		}
	}
	if m.partitionState != nil {
		p := m.partitionState.preflight
		for _, c := range info.Columns {
			if !slices.Contains(m.xuguIdentityChecks[table].plainColumns, c.Name) {
				continue
			}
			targetType, _ := typemap.MySQLToXugu(c) // Already checked by the writer.
			reason := fmt.Sprintf("%s.%s 存在重复历史值，目标使用普通 %s 列，后续新增行需显式提供该列值", table, c.Name, targetType)
			p.Issues = append(p.Issues, CompatibilityIssue{Object: tableRef(table), Column: c.Name, Severity: "warning", Reason: reason})
		}
	}
	return nil
}

func (m *Migrator) validateMySQLXuguNumericData(ctx context.Context, info *source.TableDDLInfo) error {
	var limits []source.MySQLXuguNumericLimit
	for _, c := range info.Columns {
		if limit, narrowed := typemap.MySQLXuguNumericLimit(c); narrowed {
			limits = append(limits, limit)
		}
	}
	if len(limits) == 0 {
		return nil
	}
	validator, ok := m.reader.(interface {
		ValidateMySQLXuguNumericData(context.Context, string, []source.MySQLXuguNumericLimit) error
	})
	if !ok {
		return fmt.Errorf("表 %s 的 MySQL Reader 缺少虚谷数字列范围检查能力", info.TableName)
	}
	return validator.ValidateMySQLXuguNumericData(ctx, info.TableName, limits)
}

func (m *Migrator) prepareXuguRun(ctx context.Context, tables []string, report *MigrationReport) {
	if m.cfg.objectMode() || len(m.cfg.ViewNames) > 0 {
		return
	}
	m.xuguAppendCounts = make(map[string]int64)
	for _, table := range tables {
		if m.migrationTableBlocked(table) {
			continue
		}
		var err error
		if m.isMySQLXugu() {
			err = m.prepareMySQLXuguTable(ctx, table)
		}
		if err == nil && m.cfg.Content == "data_only" && !m.hasPartitionPlan(table) {
			m.xuguAppendCounts[table], err = m.writer.CountRows(ctx, m.objName(table))
			if err != nil {
				err = fmt.Errorf("读取目标表追加前行数: %w", err)
			}
		}
		if err != nil {
			if m.stopMigrationTask(ctx, err) {
				return
			}
			m.blockMigrationTable(table, "preflight", err)
			continue
		}
		if m.isPGXugu() {
			continue
		}
		// Preparation has already loaded and validated the cached column metadata.
		info, err := m.sourceTableDDLInfo(ctx, table)
		if err != nil || info == nil {
			continue
		}
		for _, c := range info.Columns {
			for _, reason := range typemap.MySQLXuguNumericWarnings(c, m.cfg.Content != "data_only") {
				report.Warnings = append(report.Warnings, valueconv.MigrationWarning{Table: table, Column: c.Name, Reason: reason, Count: 1})
			}
		}
	}
}
