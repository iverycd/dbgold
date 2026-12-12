package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
)

// All reads, writes and recovery units for a table use the same selected identity.
type nativeMySQLTable struct {
	*PartitionTableResult
	Columns    []source.ColumnInfo
	Target     string
	ddl        *nativeMySQLDDL
	oldDDL     string
	failedPage int
	failure    error
	triggers   []nativeMySQLTrigger
}

type nativeMySQLRun struct {
	src, dst    *sql.DB
	from, to    nativeMySQLProfile
	tables      map[string]*nativeMySQLTable
	order       []string
	foreignKeys []source.FKInfo
	objects     []nativeMySQLObject
	supported   map[string]bool
	failed      map[string]error
	started     bool
}
type nativeMySQLProfile struct {
	schema, uuid, version, mode, user string
	fold                              int
}

func (m *Migrator) isNativeMySQL() bool {
	if m == nil || m.cfg.MigrationPurpose == "cdc" {
		return false
	}
	_, r := m.reader.(*source.MySQLReader)
	_, w := m.writer.(*target.MySQLWriter)
	return r && w
}
func nativeIdent(s string) string { return dialect.NewMySQL().QuoteIdent(s) }
func nativeQualified(schema, table string) string {
	return dialect.NewMySQL().QualifyTable(schema, table)
}
func nativeProfile(ctx context.Context, db *sql.DB, schema string) (p nativeMySQLProfile, err error) {
	p.schema = schema
	if schema == "" {
		return p, fmt.Errorf("必须指定实际 MySQL 数据库")
	}
	err = db.QueryRowContext(ctx, "SELECT @@server_uuid, VERSION(), @@lower_case_table_names, @@SESSION.sql_mode, CURRENT_USER()").Scan(&p.uuid, &p.version, &p.fold, &p.mode, &p.user)
	if err != nil {
		return p, err
	}
	if _, e := dialect.ParseNativeMySQLVersion(p.version); p.uuid == "" || e != nil {
		return p, fmt.Errorf("无法确认 MySQL 实例或版本 %s，支持 MySQL 5.7、8.0 和 8.4", p.version)
	}
	return p, nil
}
func nativeEndpoints(ctx context.Context, r *source.MySQLReader, w *target.MySQLWriter) (*nativeMySQLRun, error) {
	schema, err := target.ResolveRepairSchema(ctx, w)
	if err != nil {
		return nil, err
	}
	n := &nativeMySQLRun{src: r.NativeMySQLCatalog(), dst: w.InspectionDB(), tables: map[string]*nativeMySQLTable{}, supported: map[string]bool{}, failed: map[string]error{}}
	if n.from, err = nativeProfile(ctx, n.src, r.MigrationSchema()); err != nil {
		return nil, fmt.Errorf("读取源库身份: %w", err)
	}
	if n.to, err = nativeProfile(ctx, n.dst, schema); err != nil {
		return nil, fmt.Errorf("读取目标库身份: %w", err)
	}
	if n.from.uuid == n.to.uuid && (n.from.schema == n.to.schema || n.to.fold != 0 && strings.EqualFold(n.from.schema, n.to.schema)) {
		return nil, fmt.Errorf("源和目标指向同一 MySQL 实例的同一数据库 %s，禁止迁移", schema)
	}
	if exists, err := w.SchemaExists(ctx, schema); err != nil {
		return nil, err
	} else if !exists {
		return nil, fmt.Errorf("请先创建目标数据库 %s", schema)
	}
	return n, nil
}

func (n *nativeMySQLRun) session() repair.NativeMySQLPlan {
	// SHOW CREATE renders quoted MySQL syntax. Keep the target strict and
	// disallow fallback to the default storage engine.
	mode := []string{"STRICT_ALL_TABLES", "NO_ENGINE_SUBSTITUTION", "NO_AUTO_VALUE_ON_ZERO"}
	for _, v := range strings.Split(n.to.mode, ",") {
		switch v {
		case "", "NO_BACKSLASH_ESCAPES", "ANSI_QUOTES", "ANSI", "NO_ZERO_DATE", "NO_ZERO_IN_DATE", "TRADITIONAL":
			continue
		}
		if !slices.Contains(mode, v) {
			mode = append(mode, v)
		}
	}
	return repair.NativeMySQLPlan{SourceUUID: n.from.uuid, TargetUUID: n.to.uuid, SourceSchema: n.from.schema, SQLMode: strings.Join(mode, ",")}
}

func (m *Migrator) nativeTriggersRequested() bool {
	if m.cfg.objectMode() {
		return slices.Contains(m.cfg.Objects, "triggers")
	}
	return m.cfg.Content != "data_only" && len(m.cfg.ViewNames) == 0 && m.cfg.MigrateTriggers
}

func (m *Migrator) planNativeMySQL(ctx context.Context, progress func(PartitionCheckProgress)) *PartitionPreflight {
	s := m.partitionState
	p := s.preflight
	fatal := func(e error) *PartitionPreflight {
		p.FatalError = e.Error()
		p.Ready = false
		p.CanStart = false
		return p
	}
	tick := func(stage string, i, total int) {
		if progress != nil {
			progress(PartitionCheckProgress{Stage: stage, Checked: i, Total: total})
		}
	}
	tick("listing", 0, 0)
	r := m.reader.(*source.MySQLReader)
	w := m.writer.(*target.MySQLWriter)
	n, err := nativeEndpoints(ctx, r, w)
	if err != nil {
		return fatal(err)
	}
	m.mysqlNative = n
	m.cfg.TargetSchema = n.to.schema
	if len(m.cfg.ViewNames) > 0 {
		return m.planNativeViews(ctx, p)
	}
	if m.cfg.objectMode() && len(m.cfg.TableNames) > 0 {
		n.order, err = r.ListTablesByName(ctx, m.cfg.TableNames)
		if err != nil {
			return fatal(err)
		}
		n.order = slices.DeleteFunc(n.order, func(name string) bool { return !slices.Contains(m.cfg.TableNames, name) })
	} else {
		if m.cfg.Mode == "include" && !strings.ContainsAny(m.cfg.Filter, `*?[\`) {
			s.all, err = r.ListTablesByName(ctx, parsePatterns(m.cfg.Filter))
		} else {
			s.all, err = r.ListTables(ctx)
		}
		if err != nil {
			return fatal(err)
		}
		n.order = FilterTables(s.all, m.cfg.Mode, m.cfg.Filter)
	}
	slices.Sort(n.order)
	n.order = slices.Compact(n.order)
	n.order = slices.DeleteFunc(n.order, func(t string) bool { return m.crossExcluded("table", "", t) })
	if len(n.order) == 0 {
		return fatal(fmt.Errorf("所选范围没有可迁移的源表"))
	}
	// Detect ambiguous names before even reading the affected table definitions.
	byTarget := map[string]int{}
	key := func(name string) string {
		q := m.objName(name)
		if n.to.fold != 0 {
			q = strings.ToLower(q)
		}
		return q
	}
	for _, name := range n.order {
		e := &PartitionTableResult{SourceTable: name, TargetTable: m.objName(name), Status: "ordinary"}
		s.tables[name] = e
		p.Tables = append(p.Tables, e)
		n.tables[name] = &nativeMySQLTable{PartitionTableResult: e, Target: e.TargetTable}
		byTarget[key(name)]++
	}
	// Unscoped preflights share catalog reads within a bounded batch. Other
	// modes keep the original per-table read order and visibility checks.
	bulk := m.isMySQLFullLoad()
	size := 1
	if bulk {
		size = partitionBatchSize
	}
	checked := 0
	for names := range slices.Chunk(n.order, size) {
		if err = ctx.Err(); err != nil {
			return fatal(err)
		}
		if checked%25 == 0 {
			tick("source", checked, len(n.order))
		}
		for _, name := range names {
			t := n.tables[name]
			if byTarget[key(name)] != 1 {
				m.blockPartitionTable(t.PartitionTableResult, fmt.Errorf("映射到目标表 %s 的源名称冲突", t.Target))
			} else if n.to.fold == 1 && t.Target != strings.ToLower(t.Target) {
				m.blockPartitionTable(t.PartitionTableResult, fmt.Errorf("目标 lower_case_table_names=1 无法保留表名 %s，请确认后启用名称转小写", t.Target))
			}
		}
		batch := nativePlanBatch{m, names, bulk}
		if err = batch.plan(ctx); err != nil {
			return fatal(err)
		}
		checked += len(names)
	}
	tick("source", len(n.order), len(n.order))
	tick("target", 0, len(n.order))
	if err = m.checkNativeDependencies(ctx, bulk); err != nil {
		return fatal(err)
	}
	m.propagateNativeDependencies()
	for names := range slices.Chunk(n.order, size) {
		batch := nativePlanBatch{m, names, bulk}
		if err = batch.objects(ctx); err != nil {
			return fatal(err)
		}
	}
	m.propagateNativeDependencies()
	tick("target", len(n.order), len(n.order))
	if err = ctx.Err(); err != nil {
		return fatal(err)
	}
	p.CanStart = len(s.blocked) < len(n.order)
	return p
}

func nativeTableMetadata(ctx context.Context, db *sql.DB, schema, table string) (kind, engine, collation string, err error) {
	err = db.QueryRowContext(ctx, `SELECT TABLE_TYPE,COALESCE(ENGINE,''),COALESCE(TABLE_COLLATION,'') FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?`, schema, table).Scan(&kind, &engine, &collation)
	return
}

func (m *Migrator) planNativeDefinition(ctx context.Context, t *nativeMySQLTable, collation string) error {
	n, name := m.mysqlNative, t.SourceTable
	build := !m.cfg.objectMode() && m.cfg.Content != "data_only"
	data := !m.cfg.objectMode() && m.cfg.Content != "schema_only"
	var err error
	dstVersion := n.to.version
	if !build && data {
		dstVersion = n.from.version
	}
	if t.ddl, err = planNativeMySQLDDL(t.sourceDefinition, n.from.schema, n.to.schema, name, n.from.version, dstVersion, m.cfg.LowerCaseNames, collation); err != nil {
		return err
	}
	if build {
		// These definitions are part of the original CREATE. Silently skipping
		// only the ledger entry would still install an explicitly excluded key.
		for _, idx := range t.ddl.Indexes {
			kind := "index"
			if idx.Primary {
				kind = "primary_key"
			}
			if m.crossExcluded(kind, name, idx.Name) {
				return fmt.Errorf("索引 %s 是原生建表定义的一部分，无法单独排除", idx.Name)
			}
		}
		for _, c := range t.ddl.Checks {
			if m.crossExcluded("check", name, c.Name) {
				return fmt.Errorf("CHECK %s 是原生建表定义的一部分，无法单独排除", c.Name)
			}
		}
		if err = n.checkNativeCapabilities(ctx, t.ddl); err != nil {
			return err
		}
	}
	return nil
}

func (m *Migrator) planNativeColumns(ctx context.Context, t *nativeMySQLTable, info *source.TableDDLInfo) error {
	name := t.SourceTable
	var err error
	if t.ddl.Partitioned {
		t.Source, err = m.reader.(*source.MySQLReader).PartitionMetadata(ctx, name)
		if err != nil {
			return err
		}
		if t.Source == nil || t.Source.Unsupported != "" {
			return fmt.Errorf("分区元数据不可用或不兼容: %v", t.Source)
		}
		s := m.partitionState
		if !s.hasPartitions {
			s.profile, err = m.writer.(target.PartitionInspector).InspectPartitionProfile(ctx)
			if err != nil {
				return err
			}
			s.hasPartitions = true
		}
		t.Status = "ready"
		if err = m.compilePartitionTable(ctx, t.PartitionTableResult, m.writer.(target.PartitionInspector)); err != nil {
			return err
		}
		for _, v := range t.Baseline {
			t.AppendBaseline += v
		}
	}
	if info == nil || info.TableName != name || len(info.Columns) != len(t.ddl.Columns) {
		info, err = m.sourceTableDDLInfo(ctx, name)
		if err != nil {
			return err
		}
	}
	if info == nil || len(info.Columns) != len(t.ddl.Columns) {
		return fmt.Errorf("源列与 SHOW CREATE TABLE 不一致")
	}
	t.Columns = info.Columns
	if !m.cfg.objectMode() && m.cfg.Content != "schema_only" {
		t.ReadStrategy = m.cfg.MySQLReadStrategy
		if t.ReadStrategy == "" || t.Source != nil || !slices.ContainsFunc(t.ddl.Indexes, func(i nativeMySQLIndex) bool { return i.Primary }) {
			t.ReadStrategy = "stream"
		}
	}
	return nil
}

func (n *nativeMySQLRun) checkNativeCapabilities(ctx context.Context, d *nativeMySQLDDL) error {
	check := func(typ, query, value string) error {
		if value == "" || n.supported[typ+value] {
			return nil
		}
		var count int
		if err := n.dst.QueryRowContext(ctx, query, value).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("目标 MySQL %s 不支持%s %s，禁止降级", n.to.version, typ, value)
		}
		n.supported[typ+value] = true
		return nil
	}
	if err := check("存储引擎", "SELECT COUNT(*) FROM information_schema.ENGINES WHERE ENGINE=? AND SUPPORT IN ('YES','DEFAULT')", d.Engine); err != nil {
		return err
	}
	for _, parser := range d.Parsers {
		if err := check("全文解析器", "SELECT COUNT(*) FROM information_schema.PLUGINS WHERE PLUGIN_NAME=? AND PLUGIN_TYPE='FTPARSER' AND PLUGIN_STATUS='ACTIVE'", parser); err != nil {
			return err
		}
	}
	for _, cs := range d.Charsets {
		if err := check("字符集", "SELECT COUNT(*) FROM information_schema.CHARACTER_SETS WHERE CHARACTER_SET_NAME=?", nativeCharset(cs, n.to.version)); err != nil {
			return err
		}
	}
	for _, coll := range append(slices.Clone(d.Collations), d.Collation) {
		if err := check("排序规则", "SELECT COUNT(*) FROM information_schema.COLLATIONS WHERE COLLATION_NAME=?", nativeCharset(coll, n.to.version)); err != nil {
			return err
		}
	}
	return nil
}
func nativeCharset(v, version string) string {
	if strings.HasPrefix(version, "5.") {
		return strings.Replace(v, "utf8mb3", "utf8", 1)
	}
	if v == "utf8" || strings.HasPrefix(v, "utf8_") {
		return strings.Replace(v, "utf8", "utf8mb3", 1)
	}
	return v
}
