package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/validation"
)

// The inventory is captured before table DDL. Validation must never silently
// adopt a new source selection or column set after migration has finished.
type frozenValidationTable struct {
	name               string
	target             string // physical destination name when different from objName(name)
	metadata           validation.Table
	err                error
	unsupported        string
	rebasedRowIDs      map[string]bool // only direct MV outputs with a proven completed native baseline
	note               string
	appendBaseline     *validation.AppendBaseline
	partitionBaselines map[string]*validation.AppendBaseline
	pgOracleTarget     *validation.Table // complete target metadata frozen before append
}

func (m *Migrator) dataValidationEnabled() bool {
	return m.cfg.ValidateData && m.cfg.Content != "schema_only" && !m.cfg.objectMode() && len(m.cfg.ViewNames) == 0
}

func (m *Migrator) logMigrationCompletion(format string, args ...any) {
	if m.dataValidationEnabled() {
		m.log.Infof("%s；接下来执行全量内容校验", fmt.Sprintf(format, args...))
	} else {
		m.log.Donef(format, args...)
	}
}

func validationSource(r source.Reader) (validation.Scanner, bool) {
	// The SQL Server -> Dameng metadata snapshot embeds the old Reader interface,
	// which deliberately does not include the optional validation methods.
	if snapshot, ok := r.(*sqlServerDamengSnapshot); ok {
		return validationSource(snapshot.Reader)
	}
	scanner, ok := r.(validation.Scanner)
	return scanner, ok
}

func (m *Migrator) freezeDataValidation(ctx context.Context, tables []string) {
	if !m.dataValidationEnabled() {
		return
	}
	m.validationScopeFrozen = true
	m.closeValidationBaselines()
	m.validationTables = make([]frozenValidationTable, len(tables))
	scanner, supported := validationSource(m.reader)
	freeze := func(ctx context.Context, i int) error {
		table := tables[i]
		frozen := frozenValidationTable{name: table}
		// DaMengDialect quotes the uppercase physical name. The validation
		// scanner uses exact catalog names for both metadata and row reads.
		if m.isMySQLDameng() && m.cfg.MigrationPurpose != "cdc" {
			frozen.target = strings.ToUpper(m.objName(table))
		}
		if err := m.migrationTableError(table); err != nil {
			frozen.err = err
		} else if state := m.mysqlFullCopies[table]; state != nil && state.baselineErr != nil {
			frozen.err = state.baselineErr
		} else if ctx.Err() != nil {
			frozen.err = context.Cause(ctx)
		} else if !supported {
			frozen.err = fmt.Errorf("源库 %s 不支持原值内容读取", m.reader.DBType())
		} else {
			frozen.metadata, frozen.err = scanner.DescribeValidationTable(ctx, table)
			frozen.metadata.Columns = slices.Clone(frozen.metadata.Columns)
			frozen.metadata.PrimaryKey = slices.Clone(frozen.metadata.PrimaryKey)
		}
		m.stopMigrationTask(ctx, frozen.err)
		if frozen.err == nil {
			m.freezePGOracleAppendContent(ctx, &frozen)
		}
		if frozen.err == nil {
			m.freezePartitionAppendContent(ctx, &frozen)
		}
		if frozen.err == nil {
			m.freezeSQLServerAppendContent(ctx, &frozen)
		}
		if frozen.err == nil && (m.isOscarMySQL() || m.isOscarDameng()) {
			m.freezeOscarAppendContent(ctx, &frozen)
		}
		if frozen.err == nil && m.mysqlNative != nil && m.cfg.Content == "data_only" && !m.hasPartitionPlan(table) {
			m.freezeExistingAppendContent(ctx, &frozen, m.mysqlNative.tables[table].AppendBaseline)
		}
		if copy := m.mysqlFullCopies[table]; copy != nil && m.cfg.Content == "data_only" && !m.isOscarMySQL() && !m.hasPartitionPlan(table) {
			if frozen.err == nil {
				m.freezeExistingAppendContent(ctx, &frozen, copy.baseline)
			}
			copy.baselineErr = frozen.err
		}
		if copy := m.sqlServerMySQLCopies[table]; copy != nil && m.cfg.Content == "data_only" && !m.hasPartitionPlan(table) {
			if frozen.err == nil {
				m.freezeExistingAppendContent(ctx, &frozen, copy.baseline)
			}
			copy.validationErr = frozen.err
		}
		if state := m.oracleGaussCopies[table]; state != nil && m.cfg.Content == "data_only" {
			if frozen.err == nil {
				state.baseline, frozen.err = m.writer.CountRows(ctx, m.objName(table))
				if frozen.err == nil {
					m.freezeExistingAppendContent(ctx, &frozen, state.baseline)
				}
			}
			state.baselineErr = frozen.err
			m.stopMigrationTask(ctx, frozen.err)
		}
		if frozen.err == nil && m.isOracleDameng() && m.hasDamengDataNumbers(table) && !m.hasPartitionPlan(table) {
			m.freezeExistingAppendContent(ctx, &frozen, m.dmPlans[table].numberBaseline)
		}
		if frozen.err == nil && m.pgFamilyPlan != nil && m.cfg.Content == "data_only" && !m.hasPartitionPlan(table) {
			m.freezeExistingAppendContent(ctx, &frozen, m.pgFamilyPlan.baseline[table])
		}
		m.validationTables[i] = frozen
		return nil
	}
	if m.isMySQLFullLoad() && m.cfg.Content != "data_only" && m.cfg.MaxParallel > 1 {
		// Only metadata is read here. Append baselines can require full scans.
		if err := runMySQLTableWorkers(ctx, m.cfg.MaxParallel, len(tables), freeze); err != nil {
			for i, table := range tables {
				if m.validationTables[i].name == "" {
					m.validationTables[i] = frozenValidationTable{name: table, err: err}
				}
			}
		}
		return
	}
	for i := range tables {
		freeze(ctx, i)
	}
}

func (m *Migrator) markDataValidationCopied(table string) {
	if m.dataValidationEnabled() {
		m.validationCopied.Store(table, true)
	}
}

func (m *Migrator) validateDataContent(ctx context.Context, report *MigrationReport) {
	result := report.DataValidation
	result.Tables = make([]validation.TableResult, 0, len(m.validationTables))
	if !m.validationScopeFrozen {
		result.Status = validation.StatusError
		result.Tables = append(result.Tables, validation.TableResult{Status: validation.StatusError, Error: "迁移准备未完成，未执行内容校验"})
		if ctx.Err() != nil {
			result.Status, result.Tables[0].Status = validation.StatusCancelled, validation.StatusCancelled
		}
		return
	}
	if len(m.validationTables) == 0 {
		result.Status = validation.StatusIncomplete
		result.Tables = append(result.Tables, validation.TableResult{Status: validation.StatusIncomplete, Error: "本次没有可校验的数据表，未执行内容校验"})
		return
	}
	m.log.Info("=== 全量数据内容校验（原值，只读）===")
	src, srcOK := validationSource(m.reader)
	dst, dstOK := m.writer.(validation.Scanner)
	type checkResult struct {
		table    validation.TableResult
		countErr error
	}
	validate := func(ctx context.Context, frozen frozenValidationTable) checkResult {
		targetName := frozen.target
		if targetName == "" {
			targetName = m.objName(frozen.name)
		}
		table := validation.TableResult{SourceTable: frozen.name, TargetTable: targetName}
		var contentCountErr error
		switch {
		case ctx.Err() != nil:
			table.Status, table.Error = validation.StatusCancelled, "任务已取消，内容校验未完成"
		case m.migrationTableBlocked(frozen.name):
			table.Status, table.Error = validation.StatusError, "该表迁移失败，内容校验未执行: "+m.migrationTableError(frozen.name).Error()
		case !srcOK || !dstOK:
			table.Status, table.Error = validation.StatusUnsupported, "源库或目标库不支持原值内容读取"
		case frozen.err != nil:
			table.Status, table.Error = validation.StatusError, "冻结内容校验范围失败: "+frozen.err.Error()
		case frozen.unsupported != "":
			table.Status, table.Error = validation.StatusUnsupported, frozen.unsupported
		default:
			if _, copied := m.validationCopied.Load(frozen.name); !copied {
				table.Status, table.Error = validation.StatusError, "该表数据迁移未完成，无法完成内容校验"
			} else {
				plan, err := m.dataValidationPlan(ctx, dst, frozen)
				var unsupported string
				if err == nil && m.isOscarDameng() {
					unsupported = oscarDamengUnverifiableColumns(plan)
				}
				if err != nil {
					table.Status, table.Error = validation.StatusError, err.Error()
				} else if unsupported != "" {
					table.Status, table.Error = validation.StatusUnsupported, unsupported
				} else {
					m.log.Infof("开始内容校验 [%s]", frozen.name)
					if len(plan.SourceColumns) == 0 && len(frozen.rebasedRowIDs) > 0 {
						_, err = (&nativeRowIDProjectionScanner{Scanner: src, expected: frozen.metadata, ignored: frozen.rebasedRowIDs}).DescribeValidationTable(ctx, frozen.name)
						if err == nil {
							_, err = (&nativeRowIDProjectionScanner{Scanner: dst, expected: frozen.metadata, ignored: frozen.rebasedRowIDs}).DescribeValidationTable(ctx, targetName)
						}
						if err == nil {
							table.SourceRows, err = m.reader.CountRows(ctx, frozen.name)
							contentCountErr = countReadError(err, nil)
						}
						if err == nil {
							table.TargetRows, err = m.writer.CountRows(ctx, targetName)
							contentCountErr = countReadError(nil, err)
						}
						table.Status = validation.StatusPassed
						if err != nil {
							table.Status, table.Error = validation.StatusError, err.Error()
						} else if table.SourceRows != table.TargetRows {
							table.Status = validation.StatusMismatch
							table.Error = "物理 ROWID 语义核验后的行数不同"
						}
					} else {
						validationSource, validationTarget, scanErr := m.pgOracleValidationScanners(ctx, src, dst, frozen, plan)
						if len(frozen.rebasedRowIDs) > 0 {
							validationSource = &nativeRowIDProjectionScanner{Scanner: src, expected: frozen.metadata, ignored: frozen.rebasedRowIDs}
							validationTarget = &nativeRowIDProjectionScanner{Scanner: dst, expected: frozen.metadata, ignored: frozen.rebasedRowIDs}
						}
						if scanErr != nil {
							table.Status, table.Error = validation.StatusError, scanErr.Error()
						} else if frozen.appendBaseline != nil {
							table = validation.ValidateAppend(ctx, validationSource, validationTarget, plan, frozen.appendBaseline)
						} else {
							table = validation.Validate(ctx, validationSource, validationTarget, plan)
						}
					}
				}
			}
		}
		if frozen.note != "" {
			if table.Note != "" {
				table.Note += "；"
			}
			table.Note += frozen.note
		}
		return checkResult{table, contentCountErr}
	}

	// Only overlap scans for small tables with a matching receipt. Large
	// external sorts and validation against existing rows stay serialized.
	var checks []checkResult
	if m.isMySQLFullLoad() && m.cfg.MaxParallel > 1 && len(m.validationTables) > 1 {
		small := m.smallMySQLValidationTables(report.RowCounts)
		checks = make([]checkResult, len(m.validationTables))
		_ = runMySQLTableWorkers(ctx, m.cfg.MaxParallel, len(small), func(work context.Context, n int) error {
			i := small[n]
			checks[i] = validate(work, m.validationTables[i])
			return nil
		})
	}
	for i, frozen := range m.validationTables {
		var check checkResult
		if checks != nil {
			check = checks[i]
		}
		if check.table.Status == "" {
			// Covers unstarted work after cancellation as well.
			check = validate(ctx, frozen)
		}
		table, contentCountErr := check.table, check.countErr
		targetName := table.TargetTable
		result.Tables = append(result.Tables, table)
		if contentCountErr != nil {
			report.addDataIssue(frozen.name, targetName, rowCountError, contentCountErr.Error())
		} else if _, copied := m.validationCopied.Load(frozen.name); copied && !m.migrationTableBlocked(frozen.name) {
			report.addContentIssue(frozen.name, targetName, table)
		}
		if table.Status == validation.StatusPassed {
			m.log.Dataf("内容校验 [%s]: 源=%d 目标=%d ... OK", frozen.name, table.SourceRows, table.TargetRows)
		} else {
			m.log.Errorf("内容校验 [%s]: %s，缺失=%d 多余=%d 内容不同=%d %s", frozen.name, table.Status, table.MissingRows, table.ExtraRows, table.ChangedRows, table.Error)
		}
	}
	result.Finalize()
	if ctx.Err() != nil {
		m.log.Warn("内容校验已取消，已迁移数据保留")
	} else {
		m.log.Donef("迁移与内容校验结束：内容校验状态 %s，已检查 %d 张表", result.Status, len(result.Tables))
	}
}

func (m *Migrator) dataValidationPlan(ctx context.Context, dst validation.Scanner, frozen frozenValidationTable) (validation.Plan, error) {
	targetName := frozen.target
	if targetName == "" {
		targetName = m.objName(frozen.name)
	}
	plan := validation.Plan{SourceTable: frozen.name, TargetTable: targetName, SourceColumns: frozen.metadata.Columns, PrimaryKey: frozen.metadata.PrimaryKey}
	if len(plan.SourceColumns) == 0 {
		return plan, fmt.Errorf("冻结源表定义没有可校验列")
	}
	metadata, err := dst.DescribeValidationTable(ctx, plan.TargetTable)
	if err != nil {
		return plan, fmt.Errorf("读取目标列元数据失败: %w", err)
	}
	if len(metadata.Columns) != len(plan.SourceColumns) && !m.isPGOracle() {
		return plan, fmt.Errorf("源目标列数量不同: 源=%d 目标=%d", len(plan.SourceColumns), len(metadata.Columns))
	}
	actual := make(map[string]validation.Column, len(metadata.Columns))
	for _, column := range metadata.Columns {
		if _, exists := actual[column.Name]; exists {
			return plan, fmt.Errorf("目标列名重复: %s", column.Name)
		}
		actual[column.Name] = column
	}
	for _, column := range plan.SourceColumns {
		name := m.targetColumn(frozen.name, column.Name)
		mapped, exists := actual[name]
		if !exists {
			return plan, fmt.Errorf("目标列映射不存在: %s → %s", column.Name, name)
		}
		plan.TargetColumns = append(plan.TargetColumns, mapped)
		delete(actual, name)
	}
	if len(actual) > 0 && !m.isPGOracle() {
		return plan, fmt.Errorf("目标存在未映射列")
	}
	if len(frozen.rebasedRowIDs) > 0 {
		var sourceColumns, targetColumns []validation.Column
		for i, c := range plan.SourceColumns {
			if frozen.rebasedRowIDs[c.Name] {
				continue
			}
			sourceColumns = append(sourceColumns, c)
			targetColumns = append(targetColumns, plan.TargetColumns[i])
		}
		keys := plan.PrimaryKey
		for _, key := range plan.PrimaryKey {
			if frozen.rebasedRowIDs[key] {
				keys = nil
				break
			}
		}
		plan.SourceColumns, plan.TargetColumns, plan.PrimaryKey = sourceColumns, targetColumns, keys
	}
	if m.isPGOracle() {
		plan.SourceColumns = slices.Clone(plan.SourceColumns)
		for i := range plan.SourceColumns {
			// PG bits migrate to full bit strings, including their leading zeroes
			// and width. The older numeric BIT comparator discards this evidence.
			if plan.SourceColumns[i].Kind == validation.Bits {
				plan.SourceColumns[i].Kind = validation.Text
			}
		}
	}
	return plan, nil
}
