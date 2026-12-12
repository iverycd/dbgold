package datamigrate

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

func (m *Migrator) sqlServerMySQLTablePlan(info *source.TableDDLInfo, opt dialect.TypeOpt) (*dialect.SQLServerMySQLTablePlan, error) {
	opt.SQLServerMySQLNonUnitAuto = m.sqlServerMySQLVersion != "" && !m.sqlServerMySQLUnitAuto
	return dialect.NewMySQL().PlanSQLServerMySQLTable(m.cfg.TargetSchema, info, opt, m.objName)
}

func (m *Migrator) sqlServerMySQLCheckWarnings(ctx context.Context, p *PartitionPreflight) error {
	reader, ok := m.reader.(interface {
		SQLServerMySQLChecks(context.Context) ([]source.CheckConstraintInfo, error)
	})
	if !ok || m.cfg.Content == "data_only" || m.cfg.objectMode() || len(m.cfg.ViewNames) != 0 {
		return nil
	}
	eligible := make(map[string]bool, len(p.Tables))
	for _, t := range p.Tables {
		if t.Status != "blocked" {
			eligible[t.SourceTable] = true
		}
	}
	if len(eligible) == 0 {
		return nil
	}
	checks, err := reader.SQLServerMySQLChecks(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p.Issues = append(p.Issues, CompatibilityIssue{
			Object: ObjectRef{Kind: "constraint", Name: "CHECK"}, Severity: "warning",
			Reason: "无法读取源端 CHECK 约束，请手工核对并适配：" + err.Error(),
		})
		return nil
	}
	for _, check := range checks {
		if !eligible[check.TableName] {
			continue
		}
		reason := check.Unsupported
		if reason == "" {
			reason = "SQL Server 表达式需要手工适配"
		}
		p.Issues = append(p.Issues, CompatibilityIssue{
			Object: tableRef(check.TableName), Column: check.Name, Severity: "warning",
			Reason: "已跳过 CHECK 约束 " + check.Name + "，" + reason, Definition: check.Definition,
		})
	}
	return nil
}

func (m *Migrator) sqlServerMySQLWarn(report *MigrationReport, table, column, reason, definition string) {
	report.Warnings = append(report.Warnings, valueconv.MigrationWarning{
		Table: table, Column: column, Reason: reason, Count: 1, SourceDDL: definition,
	})
	m.log.Warnf("表 %s [%s] %s", table, column, reason)
}

func (m *Migrator) sqlServerMySQLForeignKey(fk source.FKInfo) source.FKInfo {
	fk = m.sqlServerMySQLPartitionFK(fk)
	if fk.Unsupported == "" {
		switch {
		case len(fk.Columns) > 16 || len(fk.Columns) == 0 || len(fk.Columns) != len(fk.RefColumns):
			fk.Unsupported = "MySQL 外键需要 1 至 16 对键列"
		case utf8.RuneCountInString(fk.ConstraintName) > 64:
			fk.Unsupported = "外键名超过 MySQL 的 64 字符上限"
		}
	}
	return fk
}

// The table plan always creates InnoDB DYNAMIC. Check the page size only
// for wide keys and keep the same limit for repair and actual execution.
func (m *Migrator) sqlServerMySQLIndexLimit(ctx context.Context) int {
	m.sourceDDLCache.mu.Lock()
	defer m.sourceDDLCache.mu.Unlock()
	if m.sqlServerMySQLKeyLimit == 0 {
		m.sqlServerMySQLKeyLimit = 3072
		if inspector, ok := m.writer.(interface {
			InspectMySQLIndexProfile(context.Context) (target.MySQLIndexProfile, error)
		}); ok {
			profile, err := inspector.InspectMySQLIndexProfile(ctx)
			if err != nil {
				m.log.Warnf("无法探测 MySQL 索引页大小，按 3072 字节上限规划并由目标库校验：%v", err)
			} else if limit := profile.KeyLimit("DYNAMIC"); limit > 0 {
				m.sqlServerMySQLKeyLimit = limit
			}
		}
	}
	return m.sqlServerMySQLKeyLimit
}

// Read only frozen preflight columns. Object-only jobs use the existing
// target layout, which can have a different charset and column lengths.
func (m *Migrator) sqlServerMySQLKeyWidths(table string) map[string]int64 {
	m.sourceDDLCache.mu.Lock()
	info := m.sourceDDLCache.tables[table]
	m.sourceDDLCache.mu.Unlock()
	if info == nil {
		return nil
	}
	widths := make(map[string]int64, len(info.Columns))
	for _, c := range info.Columns {
		typ, err := typemap.SQLServerToMySQLChecked(c)
		if err != nil {
			continue
		}
		part, known, err := oracleMySQLIndexColumnPart(target.MySQLIndexColumn{DataType: typ, MaxBytes: 4})
		if err == nil && known {
			widths[c.Name] = part.fixedBytes + part.units*part.unitBytes
		}
	}
	return widths
}

func (m *Migrator) sqlServerMySQLIndexes(ctx context.Context, indexes []source.IndexInfo) []source.IndexInfo {
	out := slices.Clone(indexes)
	widths := make(map[string]map[string]int64)
	for i, idx := range out {
		idx = m.sqlServerMySQLPartitionIndex(idx)
		if idx.Unsupported == "" {
			switch {
			case len(idx.Columns) == 0 || len(idx.Columns) > 16:
				idx.Unsupported = "MySQL 索引需要 1 至 16 个键列"
			case !idx.IsPrimary && (utf8.RuneCountInString(idx.IndexName) > 64 || strings.EqualFold(idx.IndexName, "PRIMARY")):
				idx.Unsupported = "索引名超出 MySQL 限制或使用了保留名称 PRIMARY"
			}
		}
		if idx.Unsupported == "" && !m.cfg.objectMode() && m.cfg.Content != "data_only" {
			keyWidths, ok := widths[idx.TableName]
			if !ok {
				keyWidths = m.sqlServerMySQLKeyWidths(idx.TableName)
				widths[idx.TableName] = keyWidths
			}
			var size int64
			for _, name := range idx.Columns {
				size += keyWidths[name]
			}
			if size > 767 {
				if limit := m.sqlServerMySQLIndexLimit(ctx); size > int64(limit) {
					idx.Unsupported = fmt.Sprintf("完整键需要 %d 字节，超过目标 InnoDB 的 %d 字节上限", size, limit)
				}
			}
		}
		out[i] = idx
	}
	return out
}

// Keep INCLUDE payload separate from key columns, especially on UNIQUE.
// Only execution records warnings so manifest generation cannot duplicate them.
func (m *Migrator) skipSQLServerMySQLIndex(report *MigrationReport, idx source.IndexInfo) bool {
	if !m.isSQLServerMySQL() {
		return false
	}
	kind := "索引"
	if idx.IsPrimary {
		kind = "主键"
	} else if idx.IsUnique {
		kind = "唯一索引"
	}
	if idx.Unsupported != "" {
		m.sqlServerMySQLWarn(report, idx.TableName, idx.IndexName, "已跳过"+kind+"，"+idx.Unsupported, idx.Definition)
		return true
	}
	if len(idx.SQLServerIncludedColumns) != 0 {
		m.sqlServerMySQLWarn(report, idx.TableName, idx.IndexName, kind+"仅迁移键列，省略 INCLUDE 列 "+strings.Join(idx.SQLServerIncludedColumns, ", "), idx.Definition)
	}
	if slices.Contains(idx.Descending, true) && strings.HasPrefix(m.sqlServerMySQLVersion, "5.7.") {
		m.sqlServerMySQLWarn(report, idx.TableName, idx.IndexName, "MySQL 5.7 忽略 DESC，"+kind+"按升序建立", idx.Definition)
	}
	return false
}

func sqlServerMySQLCommentIssue(cm source.CommentInfo) string {
	limit := 2048
	if cm.ColumnName != "" {
		limit = 1024
	}
	if !utf8.ValidString(cm.Comment) || strings.ContainsRune(cm.Comment, 0) || utf8.RuneCountInString(cm.Comment) > limit {
		return fmt.Sprintf("已跳过注释，目标 MySQL 要求有效文本且最多 %d 个字符", limit)
	}
	return ""
}

func sqlServerMySQLSequence(s source.SequenceInfo) source.SequenceInfo {
	if s.Unsupported != "" {
		return s
	}
	next, err := dialect.SQLServerMySQLIdentityNext(s.IdentityInfo)
	if err != nil {
		s.Unsupported = err.Error()
		return s
	}
	s.StartValue, s.StartValueText = next, strconv.FormatInt(next, 10)
	return s
}

// Use the same decision for the CREATE definition, repair object and final
// calibration. A non-equivalent IDENTITY is an ordinary column on the target.
func (m *Migrator) sqlServerMySQLSequenceForRun(ctx context.Context, s source.SequenceInfo) source.SequenceInfo {
	s = sqlServerMySQLSequence(s)
	if m.sqlServerMySQLVersion != "" && !m.sqlServerMySQLUnitAuto {
		s.Unsupported = "目标服务器自增步长或偏移不为 1"
	}
	if s.Unsupported == "" && m.cfg.Content != "data_only" && !m.cfg.objectMode() {
		info, err := m.sourceTableDDLInfo(ctx, s.TableName)
		if err != nil {
			s.Unsupported = err.Error()
			return s
		}
		plan, err := m.sqlServerMySQLTablePlan(info, dialect.TypeOpt{})
		if err != nil {
			s.Unsupported = err.Error()
			return s
		}
		if !slices.ContainsFunc(plan.Columns, func(c source.ColumnInfo) bool { return c.Name == s.ColumnName && c.Extra == "auto_increment" }) {
			s.Unsupported = "目标列未声明 AUTO_INCREMENT"
		}
	}
	return s
}

type sqlServerMySQLAutoWriter interface {
	SQLServerMySQLHasAutoIncrement(context.Context, source.SequenceInfo) (bool, error)
	PrepareOracleMySQLAutoIncrement(context.Context, source.SequenceInfo) ([]dialect.Statement, string, error)
	ExecuteOracleMySQLAutoIncrement(context.Context, source.SequenceInfo, []dialect.Statement, string) error
}

// SQL Server and Oracle both need an uncached target counter and MAX(column).
// Capture exactly the recalculated SQL, never the provisional source seed.
func (m *Migrator) calibrateSQLServerMySQL(ctx context.Context, s source.SequenceInfo) (ddl string, skipped bool, err error) {
	w, ok := m.writer.(sqlServerMySQLAutoWriter)
	var prepareErr error
	if !ok {
		prepareErr = fmt.Errorf("目标 Writer 不支持 MySQL 自增校准")
	} else if m.cfg.Content == "data_only" || m.cfg.objectMode() {
		var bound bool
		bound, prepareErr = w.SQLServerMySQLHasAutoIncrement(ctx, s)
		if prepareErr == nil && !bound {
			return "", true, nil
		}
	}
	var ss []dialect.Statement
	var start string
	if prepareErr == nil {
		ss, start, prepareErr = w.PrepareOracleMySQLAutoIncrement(ctx, s)
	}
	if prepareErr != nil {
		ss = m.writer.Dialect().SequenceStatements(m.cfg.TargetSchema, s, "")
	}
	err = m.captureSequenceCall(ctx, s, ss, func(c context.Context) error {
		if prepareErr != nil {
			return sqlServerDDLNotExecuted{prepareErr}
		}
		return w.ExecuteOracleMySQLAutoIncrement(c, s, ss, start)
	})
	return dialect.JoinSQL(ss), false, err
}
