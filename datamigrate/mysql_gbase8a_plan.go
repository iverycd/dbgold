package datamigrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/typemap"
	"dbgold/datamigrate/valueconv"
)

func gbase8aSourceLabel(product string) string {
	switch product {
	case "mysql":
		return "MySQL"
	case "oracle":
		return "Oracle"
	case "postgres":
		return "PostgreSQL"
	default:
		return product
	}
}

func (m *Migrator) isGBase8a() bool {
	_, ok := m.writer.(*target.GBase8aWriter)
	return ok
}

// The preview and the job build independent snapshots. In particular the
// preview never grants permission to drop a table found later by the job.
type gbase8aRun struct {
	preview     *PartitionPreflight
	reader      source.GBase8aTableSource
	writer      *target.GBase8aWriter
	tables      []*gbase8aTable
	objects     []*gbase8aObject
	foreignKeys []source.FKInfo
}

type gbase8aTable struct {
	result         *PartitionTableResult
	part           *gbase8aPartitionPlan
	create         target.GBase8aTablePlan
	columns        []source.ColumnInfo
	names, types   []string
	primary        []int
	indexes        []source.IndexInfo
	comments       []source.CommentInfo
	drop           bool
	autoColumn     string
	autoRange      target.GBase8aAutoRange
	inlineComments int
}

func (run *gbase8aRun) issue(obj ObjectRef, level, reason, ddl string) {
	p := run.preview
	p.Issues = append(p.Issues, CompatibilityIssue{Object: obj, Severity: level, Reason: reason, Definition: ddl})
	if level == "error" {
		p.Ready = false
	}
}

// A new plan or pre-DROP check must not reuse a source catalog snapshot.
func (m *Migrator) gbase8aSource() source.GBase8aTableSource {
	switch r := m.reader.(type) {
	case *source.MySQLReader:
		return r
	case *source.OracleReader:
		return source.NewOracleGBase8aReader(r, m.cfg.Content == "data_only")
	case *source.PostgresReader:
		if r.PGProfile().Product == "postgres" {
			return source.NewPGGBase8aReader(r, m.cfg.Content == "data_only")
		}
	}
	return nil
}

func (m *Migrator) planGBase8a(ctx context.Context, progress func(PartitionCheckProgress)) *gbase8aRun {
	p := &PartitionPreflight{SourceType: m.reader.DBType(), TargetType: "gbase8a", Ready: true, Issues: []CompatibilityIssue{}, Tables: []*PartitionTableResult{}}
	run := &gbase8aRun{preview: p}
	fail := func(err error) *gbase8aRun {
		p.Ready, p.CanStart, p.FatalError = false, false, err.Error()
		return run
	}
	run.reader = m.gbase8aSource()
	run.writer, _ = m.writer.(*target.GBase8aWriter)
	if run.reader == nil || run.writer == nil || m.cfg.MigrationPurpose == "cdc" || m.cfg.ValidateData || m.cfg.MigrateTriggers {
		return fail(fmt.Errorf("GBase 8a 仅支持 MySQL、Oracle 或原生 PostgreSQL 全量迁移和行数校验，不支持迁移触发器"))
	}
	if m.cfg.Content == "data_only" && (m.cfg.OverwriteExisting || len(m.cfg.GBase8aDistributions) > 0) {
		return fail(fmt.Errorf("仅数据迁移不得重建目标表或修改表分布"))
	}
	if m.cfg.Mode != "all" && m.cfg.Mode != "include" && m.cfg.Mode != "exclude" || m.cfg.Content != "both" && m.cfg.Content != "schema_only" && m.cfg.Content != "data_only" {
		return fail(fmt.Errorf("无效的迁移范围或内容"))
	}
	if progress != nil {
		progress(PartitionCheckProgress{Stage: "listing"})
	}
	if _, err := run.reader.CheckGBase8aSource(ctx); err != nil {
		return fail(err)
	}
	cfg := m.cfg
	views := len(cfg.ViewNames) > 0
	if p.SourceType != "mysql" && (len(cfg.RoutineNames) > 0 || slices.Contains(cfg.Objects, "functions") || slices.Contains(cfg.Objects, "procedures")) {
		return fail(fmt.Errorf("GBase 8a 仅支持从 MySQL 迁移函数和存储过程"))
	}
	for _, excluded := range cfg.ExcludedObjects {
		if excluded.Kind != "table" && excluded.Kind != "index" && excluded.Kind != "view" && excluded.Kind != "function" && excluded.Kind != "procedure" {
			return fail(fmt.Errorf("GBase 8a 不支持单独排除 %s，请调整选择范围", excluded.Kind))
		}
	}
	if views && cfg.objectMode() {
		return fail(fmt.Errorf("请分别提交视图和其他对象"))
	}
	hasTables := !views && (!cfg.objectMode() || slices.Contains(cfg.Objects, "indexes") || slices.Contains(cfg.Objects, "comments"))
	if cfg.objectMode() {
		for _, kind := range cfg.Objects {
			switch kind {
			case "indexes", "comments", "functions", "procedures":
			default:
				return fail(fmt.Errorf("GBase 8a 不支持迁移对象 %s", kind))
			}
		}
	}
	if hasTables {
		var tables []string
		var err error
		switch {
		case cfg.objectMode():
			if len(cfg.TableNames) == 0 {
				return fail(fmt.Errorf("索引和注释迁移必须指定源表"))
			}
			tables, err = run.reader.ListTablesByName(ctx, cfg.TableNames)
		case cfg.Mode == "include" && !strings.ContainsAny(cfg.Filter, "*?[\\"):
			tables, err = run.reader.ListTablesByName(ctx, parsePatterns(cfg.Filter))
		default:
			tables, err = run.reader.ListTables(ctx)
		}
		if err != nil {
			return fail(fmt.Errorf("读取源表列表失败: %w", err))
		}
		if cfg.objectMode() && len(cfg.TableNames) > 0 {
			tables = slices.DeleteFunc(tables, func(name string) bool { return !slices.Contains(cfg.TableNames, name) })
		} else {
			tables = FilterTables(tables, cfg.Mode, cfg.Filter)
		}
		tables = slices.DeleteFunc(tables, func(name string) bool { return m.crossExcluded("table", "", name) })
		if len(tables) == 0 {
			return fail(fmt.Errorf("当前筛选范围没有匹配的 %s 普通表", gbase8aSourceLabel(p.SourceType)))
		}
		mapped := map[string]int{}
		for _, name := range tables {
			mapped[strings.ToLower(name)]++
		}
		for name := range cfg.GBase8aDistributions {
			if !slices.Contains(tables, name) {
				return fail(fmt.Errorf("分布配置中的源表 %s 不在当前迁移范围", name))
			}
		}
		for i, name := range tables {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			t := &gbase8aTable{result: &PartitionTableResult{SourceTable: name, TargetTable: m.objName(name), Status: "ordinary"}}
			var err error
			if mapped[strings.ToLower(name)] > 1 {
				err = fmt.Errorf("表 %s 在目标库按大小写折叠后重名", name)
			} else {
				err = m.planGBase8aTable(ctx, run, t)
			}
			if err != nil {
				t.result.Error, t.result.Status = err.Error(), "blocked"
				run.issue(tableRef(name), "error", err.Error(), t.result.sourceDefinition)
			} else {
				p.CanStart = true
			}
			run.tables = append(run.tables, t)
			p.Tables = append(p.Tables, t.result)
			if progress != nil {
				progress(PartitionCheckProgress{Stage: "source", Checked: i + 1, Total: len(tables), Batch: i + 1, Batches: len(tables)})
			}
		}
	}
	if views || cfg.objectMode() {
		if err := m.planGBase8aObjects(ctx, run); err != nil {
			return fail(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if !p.CanStart {
		if len(run.objects) == 0 && len(run.tables) == 0 {
			return fail(fmt.Errorf("当前范围没有匹配的数据库对象"))
		}
		if views || cfg.objectMode() {
			return fail(fmt.Errorf("所选对象全部被预检阻止"))
		}
		return fail(fmt.Errorf("所选 %d 张表全部被预检阻止", len(run.tables)))
	}
	return run
}

func (m *Migrator) planGBase8aTable(ctx context.Context, run *gbase8aRun, t *gbase8aTable) error {
	r, w := run.reader, run.writer
	src, dst := t.result.SourceTable, t.result.TargetTable
	dataOnly := m.cfg.Content == "data_only"
	exists, err := w.TableExists(ctx, dst)
	if err != nil {
		return err
	}
	if dataOnly || m.cfg.objectMode() {
		if !exists {
			return fmt.Errorf("目标表 %s 不存在，本次任务不创建表", dst)
		}
	} else if exists {
		if !m.cfg.OverwriteExisting {
			return fmt.Errorf("目标表 %s 已存在，默认保留；如需替换请勾选覆盖重建", dst)
		}
		if err := w.CheckGBase8aTriggers(ctx, dst); err != nil {
			return err
		}
		t.drop = true
	}
	ddl, err := r.GetTableSourceDDL(ctx, src)
	if err != nil {
		return fmt.Errorf("读取源表定义: %w", err)
	}
	t.result.sourceDefinition = ddl
	if m.cfg.objectMode() {
		if slices.Contains(m.cfg.Objects, "comments") {
			t.comments, err = r.GetCommentsForTables(ctx, []string{src})
			if err != nil {
				return err
			}
		}
		if slices.Contains(m.cfg.Objects, "indexes") {
			return m.planGBase8aIndexes(ctx, run, t)
		}
		return nil
	}
	info, err := r.GBase8aTable(ctx, src)
	if err != nil {
		return err
	}
	planPartitions := func(existingTypes map[string]string) error {
		part, err := planGBase8aSourcePartitions(r.DBType(), info, m.cfg.LowerCaseNames, existingTypes)
		if part != nil {
			t.part = part
			t.result = part.PartitionTableResult
			t.result.sourceDefinition = ddl
			t.result.SourceTable, t.result.TargetTable = src, dst
		}
		return err
	}
	if !dataOnly {
		if err := planPartitions(nil); err != nil {
			return err
		}
	}
	// Carry the complete SHOW CREATE once per table, not once for every
	// changed column. Constraint diagnostics keep their own source DDL.
	definition := ddl
	warn := func(column, reason string) {
		run.preview.Issues = append(run.preview.Issues, CompatibilityIssue{
			Object: tableRef(src), Column: column, Severity: "warning", Reason: reason, Definition: definition,
		})
		definition = ""
	}
	if warnings, ok := r.(interface{ GBase8aWarnings(string) []string }); ok {
		for _, reason := range warnings.GBase8aWarnings(src) {
			warn("", reason)
		}
	}
	mapped := *info
	mapped.TableName = dst
	mapped.Columns = slices.Clone(info.Columns)
	dist := m.cfg.GBase8aDistributions[src]
	dist.Columns = slices.Clone(dist.Columns)
	for i, col := range dist.Columns {
		dist.Columns[i] = m.objName(col)
	}
	t.columns = info.Columns
	if info.Comment != "" {
		t.inlineComments++
	}
	var auto target.GBase8aAutoRange
	var autoColumn string
	for i, c := range info.Columns {
		if c.Comment != "" {
			t.inlineComments++
		}
		mapped.Columns[i].Name = m.objName(c.Name)
		t.names = append(t.names, mapped.Columns[i].Name)
		t.types = append(t.types, c.DataType)
		if !dataOnly && strings.Contains(strings.ToLower(c.Extra), "auto_increment") {
			autoColumn = c.Name
			auto.Min, auto.Max, auto.Next, auto.SourceErr = r.GBase8aAutoValues(ctx, src, c.Name, ddl)
		}
	}
	t.create, err = w.PlanTable(ctx, &mapped, dist, dataOnly, m.cfg.skipTargetConstraintChecks(), auto)
	if err != nil {
		// A blocked table has no fallback DDL. Keep the source diagnostic alone.
		if auto.SourceErr != nil {
			warn(autoColumn, fmt.Sprintf("无法确认自增列 %s 的范围和下一值。%v", autoColumn, auto.SourceErr))
		}
		return err
	}
	if dataOnly {
		// Both readers normalize NUMBER/NUMERIC to exact decimal text.
		// For integer destinations only, reject fractions but apply the
		// integer skip policy to whole values, even beyond int64.
		if r.DBType() != "mysql" {
			for i, col := range mapped.Columns {
				if col.DataType == "decimal" && typemap.MySQLGBase8aIntegerType(t.create.ColumnTypes[col.Name]) != "" {
					t.types[i] = "integer"
				}
			}
		}
		if err := planPartitions(t.create.ColumnTypes); err != nil {
			return err
		}
		if err := t.part.CheckTarget(ctx, w, dst); err != nil {
			return err
		}
		pk, err := r.GetPrimaryKey(ctx, src)
		if err != nil {
			return fmt.Errorf("读取源表 %s 主键: %w", src, err)
		}
		t.setPrimaryKey(pk)
	} else if t.create.NativeAuto != "" && auto.Max != "" && m.cfg.Content == "both" {
		if err := t.checkAutoRow(ctx, r, autoColumn, auto.Max); err != nil {
			// A skipped maximum ID would lower the target's next allocation.
			auto.SourceErr = err
			t.create, err = w.PlanTable(ctx, &mapped, dist, false, m.cfg.skipTargetConstraintChecks(), auto)
			if err != nil {
				return err
			}
		}
	}
	if !dataOnly && t.create.NativeAuto != "" && r.DBType() != "mysql" {
		t.autoColumn, t.autoRange = autoColumn, auto
	}
	if t.create.NativeAuto != "" && m.cfg.Content == "schema_only" && auto.Next != "1" {
		warn(t.create.NativeAuto, "仅结构迁移不导入历史 ID，目标自增列从初始值编号")
	}
	for _, warning := range t.create.Warnings {
		warn(warning.Column, warning.Reason)
	}
	if info.Partition != nil {
		warn("", "分区按插入路由和边界迁移，GBase 8a 不支持通过 UPDATE 修改分区键")
	}
	if !dataOnly {
		if len(t.create.Statements) == 0 {
			return fmt.Errorf("未生成建表 DDL")
		}
		if t.part.Clause != "" {
			t.create.Statements[len(t.create.Statements)-1].SQL += " " + t.part.Clause
			if err = t.part.Bind(w.Schema(), t.create.Statements); err != nil {
				return err
			}
		}
		if err = m.planGBase8aIndexes(ctx, run, t); err != nil {
			return err
		}
		keys, err := r.GBase8aForeignKeys(ctx, src)
		if err != nil {
			return err
		}
		for _, key := range keys {
			run.issue(ObjectRef{Kind: "foreign_key", Table: src, Name: key.ConstraintName}, "warning", "GBase 8a 无法等价执行此外键，未创建", ddl)
			if key.RefSchema == "" || strings.EqualFold(key.RefSchema, r.MigrationSchema()) {
				run.foreignKeys = append(run.foreignKeys, key)
			}
		}
		checks, err := r.PartitionHasChecks(ctx, src)
		if err != nil {
			return err
		}
		if checks {
			run.issue(tableRef(src), "warning", "目标库无法等价执行源表 CHECK 约束，未创建", ddl)
		}
	}
	if (t.create.CheckValues || r.DBType() != "mysql") && m.cfg.Content != "schema_only" {
		return r.StreamGBase8aRows(ctx, src, "", t.columns, m.cfg.PageSize, func(rows [][]any) error {
			return w.ValidateGBase8aBatch(dst, t.names, t.types, rows)
		})
	}
	return nil
}

func (m *Migrator) planGBase8aIndexes(ctx context.Context, run *gbase8aRun, t *gbase8aTable) error {
	src := t.result.SourceTable
	indexes, err := run.reader.PartitionIndexes(ctx, src)
	if err != nil {
		return err
	}
	for _, idx := range indexes {
		if idx.IsPrimary && !m.cfg.objectMode() {
			t.setPrimaryKey(idx.Columns)
		}
		if idx.IsPrimary && m.cfg.objectMode() || m.crossExcluded("index", src, idx.IndexName) {
			continue
		}
		ref := ObjectRef{Kind: "index", Name: idx.IndexName, Table: src}
		if why := target.GBase8aIndexWarning(idx); why != "" {
			run.issue(ref, "warning", why, t.result.sourceDefinition)
			continue
		}
		idx.TableName = t.result.TargetTable
		idx.IndexName = m.objName(idx.IndexName)
		for i, col := range idx.Columns {
			idx.Columns[i] = m.objName(col)
		}
		t.indexes = append(t.indexes, idx)
		if strings.EqualFold(idx.Method, "BTREE") {
			run.issue(ref, "warning", "普通 BTREE 索引改为 HASH 索引，不保留排序能力", t.result.sourceDefinition)
		}
	}
	return nil
}

func (t *gbase8aTable) setPrimaryKey(names []string) {
	for i, c := range t.columns {
		if slices.Contains(names, c.Name) {
			t.primary = append(t.primary, i)
		}
	}
}

// Only probe the unique maximum ID, and only the other integer columns.
// Skipping a lower ID cannot change the next allocation.
func (t *gbase8aTable) checkAutoRow(ctx context.Context, r source.GBase8aTableSource, auto, maxID string) error {
	var cols []source.ColumnInfo
	for _, c := range t.columns {
		if c.Name != auto && typemap.MySQLGBase8aIntegerType(c.DataType) != "" {
			cols = append(cols, c)
		}
	}
	if len(cols) == 0 {
		return nil
	}
	values, err := r.GBase8aAutoRow(ctx, t.result.SourceTable, auto, maxID, cols)
	if err != nil {
		return fmt.Errorf("无法核对源最大 ID 所在行: %w", err)
	}
	for i, c := range cols {
		kind := typemap.MySQLGBase8aIntegerType(c.DataType)
		_, err := valueconv.ConvertGBase8a(values[i], c.DataType, valueconv.GBase8aColumn{Kind: kind})
		if errors.Is(err, valueconv.ErrGBase8aIntegerOverflow) {
			return fmt.Errorf("源最大 ID %s 所在行的列 %s 超出 %s 范围，跳过该行后无法安全续号", maxID, c.Name, kind)
		}
		if err != nil {
			return fmt.Errorf("无法核对源最大 ID 所在行的列 %s: %w", c.Name, err)
		}
	}
	return nil
}
