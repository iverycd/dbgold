package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/sqlsyntax"
	"dbgold/datamigrate/target"
	"dbgold/datamigrate/typemap"
)

type mysqlColumn struct {
	name, typ, nullable, extra string
	collation, def, generated  sql.NullString
}

var integerDisplayWidth = regexp.MustCompile(`(?i)^(tinyint|smallint|mediumint|int|bigint)\(\d+\)`)

func normalizedMySQLType(s string) string {
	s = strings.ToLower(s)
	s = integerDisplayWidth.ReplaceAllString(s, "$1")
	return strings.ReplaceAll(s, "(0)", "")
}
func (m *Migrator) inspectPGMySQLTarget(ctx context.Context, p *PGMySQLPreflight, db *sql.DB, existing bool, stageLog *Logger) error {
	skipConstraints := m.cfg.skipTargetConstraintChecks()
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME=?`, p.Target.Database).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return fmt.Errorf("目标 database 不存在")
	}
	p.textRules = map[string]map[string]target.MySQLTextRules{}
	ruleCache := map[string]target.MySQLTextRules{p.Target.TargetCollation: p.Target.TextRules()}
	for _, t := range p.tables {
		if p.objectBlocked(tableRef(t.Info.TableName)) {
			continue
		}
		p.textRules[t.Info.TableName] = map[string]target.MySQLTextRules{}
		for _, c := range t.Info.Columns {
			if pgTextColumn(c) {
				p.textRules[t.Info.TableName][c.Name] = p.Target.TextRules()
			}
		}
	}
	key := func(name string) string { return oracleMySQLTargetKey(name, p.Target.LowerCaseTableNames) }
	if !existing {
		replacing, err := m.inspectPGMySQLReplacements(ctx, p, db, stageLog)
		if err == nil {
			err = m.inspectPGTargetNamesAndViews(ctx, p, db, replacing, false)
		}
		if err != nil {
			return err // The caller records a global failure and removes every DROP.
		}
		return m.removePGMySQLTableDrops(p, func(obj PlannedObject) bool {
			_, keep := replacing[key(obj.Target)]
			return keep && !p.objectBlocked(obj.Object)
		})
	}

	targets := map[string]string{}
	var triggerTables []string
	for tables := range slices.Chunk(p.tables, m.pgTargetBatchSize()) {
		batch := pgTargetBatch{m, p, db, tables}
		err := pgTargetTables.apply(ctx, batch, func(t source.PGTable, meta []pgTargetTable) error {
			ref := tableRef(t.Info.TableName)
			switch {
			case len(meta) == 0:
				p.add(ref, "目标表不存在", false)
			case len(meta) != 1:
				p.add(ref, "目标表名不唯一", false)
			case meta[0].engine.String != "InnoDB" || meta[0].kind != "BASE TABLE":
				p.add(ref, "已有目标必须是 InnoDB 普通表", false)
			case !strings.EqualFold(meta[0].format.String, "Dynamic"):
				p.add(ref, "已有目标行格式必须是 DYNAMIC，才能按计划验证行宽和索引限制", false)
			}
			return nil
		})
		if err != nil {
			return err
		}
		err = pgTargetColumns.apply(ctx, batch, func(t source.PGTable, cols []mysqlColumn) error {
			return m.checkPGTargetColumns(ctx, p, db, t, cols, ruleCache, skipConstraints)
		})
		if err != nil {
			return err
		}
		if !skipConstraints {
			if err = m.checkExistingPGObjects(ctx, batch); err != nil {
				return err
			}
		}
		for _, t := range tables {
			if p.objectBlocked(tableRef(t.Info.TableName)) {
				continue
			}
			name := m.objName(t.Info.TableName)
			targets[key(name)] = t.Info.TableName
			triggerTables = append(triggerTables, name)
			if m.cfg.objectMode() && m.wantPGObject("comment") {
				ref := tableRef(t.Info.TableName)
				var shown, ddl string
				e := db.QueryRowContext(ctx, `SHOW CREATE TABLE `+sqlsyntax.QuoteIdent(p.Target.Database)+`.`+sqlsyntax.QuoteIdent(name)).Scan(&shown, &ddl)
				if e != nil {
					return e
				}
				for _, c := range t.Info.Columns {
					if c.Comment == "" {
						continue
					}
					definition, e := mysqlColumnDefinition(ddl, m.objName(c.Name))
					if e != nil {
						p.add(ref, e.Error(), false)
						continue
					}
					definition, e = replaceMySQLColumnComment(definition, c.Comment)
					if e != nil {
						p.add(ref, e.Error(), false)
						continue
					}
					p.Objects = append(p.Objects, PlannedObject{ObjectRef{"comment", t.Info.TableName, c.Name}, c.Name, "comment", []dialect.Statement{{SQL: "ALTER TABLE " + sqlsyntax.QuoteIdent(p.Target.Database) + "." + sqlsyntax.QuoteIdent(name) + " MODIFY COLUMN " + definition}}})
				}
				if t.Info.Comment != "" {
					p.Objects = append(p.Objects, PlannedObject{ObjectRef{"comment", t.Info.TableName, t.Info.TableName}, name, "comment", []dialect.Statement{{SQL: "ALTER TABLE " + sqlsyntax.QuoteIdent(p.Target.Database) + "." + sqlsyntax.QuoteIdent(name) + " COMMENT=" + sqlsyntax.QuoteString(t.Info.Comment)}}})
				}
			}
		}
	}
	if m.cfg.Content != "data_only" {
		return m.inspectPGTargetNamesAndViews(ctx, p, db, targets, true)
	}
	if len(targets) == 0 {
		return nil
	}
	// Existing triggers can mutate copied rows even when the source has none.
	size := len(triggerTables)
	if m.isMySQLFullLoad() {
		size = partitionBatchSize
	}
	for names := range slices.Chunk(triggerTables, size) {
		if err := inspectPGMySQLTargetTriggers(ctx, db, p, targets, names); err != nil {
			return err
		}
	}
	return nil
}

func inspectPGMySQLTargetTriggers(ctx context.Context, db *sql.DB, p *PGMySQLPreflight, targets map[string]string, triggerTables []string) error {
	key := func(name string) string { return oracleMySQLTargetKey(name, p.Target.LowerCaseTableNames) }
	filter, tableArgs := pgMySQLTargetTableFilter(triggerTables)
	query := `SELECT EVENT_OBJECT_TABLE,TRIGGER_NAME FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA=? AND EVENT_OBJECT_TABLE IN ` + filter
	args := append([]any{p.Target.Database}, tableArgs...)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t, n string
		if err := rows.Scan(&t, &n); err != nil {
			return err
		}
		if original, hit := targets[key(t)]; hit {
			p.add(ObjectRef{"trigger", original, n}, "已有目标触发器可能改变复制数据", false)
		}
	}
	return rows.Err()
}

func pgMySQLTargetTableFilter(names []string) (string, []any) {
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = name
	}
	return "(" + strings.Repeat("?,", len(names)-1) + "?)", args
}

func pgMySQLDropTableSQL(database, name string) string {
	return "DROP TABLE IF EXISTS " + dialect.NewMySQL().QualifyTable(database, name)
}

// Keep DROP only for active replacements. Plain CREATE yields a conflict if a
// concurrent session creates a formerly absent target after this preflight.
func (m *Migrator) removePGMySQLTableDrops(p *PGMySQLPreflight, keep func(PlannedObject) bool) error {
	for i := range p.Objects {
		obj := &p.Objects[i]
		if obj.Stage != "table" || keep(*obj) {
			continue
		}
		drop := pgMySQLDropTableSQL(p.Target.Database, obj.Target)
		index := slices.IndexFunc(obj.Statements, func(s dialect.Statement) bool { return s.SQL == drop })
		if index < 0 {
			continue
		}
		obj.Statements = slices.Delete(slices.Clone(obj.Statements), index, index+1)
		if s := m.partitionState; s != nil {
			if t := s.tables[obj.Object.Name]; t != nil && t.Plan != nil {
				plan, err := t.Plan.WithStatements(obj.Statements)
				if err != nil {
					return err
				}
				t.Plan = plan
			}
		}
	}
	return nil
}

func (m *Migrator) inspectPGMySQLReplacements(ctx context.Context, p *PGMySQLPreflight, db *sql.DB, stageLog *Logger) (map[string]string, error) {
	replacing := map[string]string{}
	if p.globalError || !slices.ContainsFunc(p.Objects, func(obj PlannedObject) bool {
		return obj.Stage == "table" && !p.objectBlocked(obj.Object)
	}) {
		return replacing, nil
	}
	key := func(name string) string { return oracleMySQLTargetKey(name, p.Target.LowerCaseTableNames) }
	database := key(p.Target.Database)
	query := `SELECT TABLE_SCHEMA,TABLE_NAME,TABLE_TYPE,ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA=?`
	args := []any{p.Target.Database}
	if m.cfg.skipTargetConstraintChecks() {
		var names []string
		for _, obj := range p.Objects {
			if obj.Stage == "table" && !p.objectBlocked(obj.Object) {
				names = append(names, obj.Target)
			}
		}
		filter, tableArgs := pgMySQLTargetTableFilter(names)
		query += " AND TABLE_NAME IN " + filter
		args = append(args, tableArgs...)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读取目标 MySQL 表清单: %w", err)
	}
	type tableMetadata struct {
		name, kind string
		engine     sql.NullString
	}
	tables := map[string]tableMetadata{}
	for rows.Next() {
		var schema string
		var table tableMetadata
		if err = rows.Scan(&schema, &table.name, &table.kind, &table.engine); err != nil {
			rows.Close()
			return nil, fmt.Errorf("读取目标 MySQL 表清单: %w", err)
		}
		if key(schema) == database {
			tables[key(table.name)] = table
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("读取目标 MySQL 表清单: %w", err)
	}
	var replacementNames []string
	allInnoDB := true
	for i := range p.Objects {
		obj := &p.Objects[i]
		if obj.Stage != "table" || p.objectBlocked(obj.Object) {
			continue
		}
		name := key(obj.Target)
		table, exists := tables[name]
		if exists && m.cfg.CreateMissingOnly {
			p.add(obj.Object, "目标同名对象已存在，仅创建缺失对象模式保留该对象", false)
			continue
		}
		if exists && table.kind != "BASE TABLE" {
			p.add(obj.Object, "目标同名对象不是普通表，不能覆盖", false)
			continue
		}
		if m.assessment != nil {
			m.assessment.targets[obj.Object.Name] = assessmentTarget{exists: exists}
		}
		drop := pgMySQLDropTableSQL(p.Target.Database, obj.Target)
		if exists && slices.ContainsFunc(obj.Statements, func(s dialect.Statement) bool { return s.SQL == drop }) {
			replacing[name] = obj.Object.Name
			replacementNames = append(replacementNames, table.name)
			allInnoDB = allInnoDB && table.engine.Valid && strings.EqualFold(table.engine.String, "InnoDB")
		}
	}
	if len(replacing) == 0 || m.cfg.skipTargetConstraintChecks() {
		return replacing, nil
	}
	slices.Sort(replacementNames)
	oldKeys, err := m.readPGMySQLTargetForeignKeys(ctx, db, p.Target, replacementNames, allInnoDB, stageLog)
	if err != nil {
		return nil, err
	}
	for _, fk := range oldKeys {
		if _, selected := replacing[key(fk.RefTable)]; selected && key(fk.RefSchema) == database {
			p.targetSnapshot = append(p.targetSnapshot, fk)
		}
	}
	// A retained child protects its parent, including across databases.
	// Repeat until a newly retained parent cannot put its own parent at risk.
	for changed := true; changed; {
		changed = false
		for _, fk := range p.targetSnapshot {
			parentName := key(fk.RefTable)
			parent, selected := replacing[parentName]
			if !selected {
				continue
			}
			if _, childSelected := replacing[key(fk.Table)]; key(fk.Schema) != database || !childSelected {
				p.add(tableRef(parent), fmt.Sprintf("目标表被保留的 %s.%s 外键 %s 引用，未执行 DROP", fk.Schema, fk.Table, fk.ConstraintName), false)
				delete(replacing, parentName)
				changed = true
			}
		}
	}
	for _, fk := range p.targetSnapshot {
		_, parent := replacing[key(fk.RefTable)]
		_, child := replacing[key(fk.Table)]
		if parent && child && key(fk.Schema) == database {
			if fk.DropSQL == "" || fk.RestoreSQL == "" {
				return nil, fmt.Errorf("目标外键 %s 缺少完整恢复定义", fk.ConstraintName)
			}
			p.targetDependencies = append(p.targetDependencies, fk)
		}
	}
	return replacing, nil
}

func (m *Migrator) readPGMySQLTargetForeignKeys(ctx context.Context, db *sql.DB, profile target.MySQLProfile, replacing []string, allInnoDB bool, stageLog *Logger) (result []target.MySQLForeignKey, err error) {
	method := "兼容目录"
	if stageLog != nil {
		started := time.Now()
		stageLog.Infof("正在检查目标外键依赖，待重建表 %d 张…", len(replacing))
		defer func() {
			elapsed := time.Since(started).Round(time.Millisecond)
			if err != nil {
				stageLog.Errorf("目标外键检查未完成，耗时 %s。%v", elapsed, err)
			} else {
				stageLog.Infof("目标外键检查完成，使用 %s 读取 %d 条约束，耗时 %s", method, len(result), elapsed)
			}
		}()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if scoped, ok := m.writer.(interface {
		PGMySQLInboundForeignKeys(context.Context, target.MySQLProfile, []string) ([]target.MySQLForeignKey, bool, error)
	}); ok && allInnoDB {
		keys, checked, err := scoped.PGMySQLInboundForeignKeys(ctx, profile, replacing)
		if err != nil {
			return nil, fmt.Errorf("读取目标 InnoDB 外键依赖: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if checked {
			method = "InnoDB 字典"
			return keys, nil
		}
		if stageLog != nil {
			stageLog.Info("目标外键检查改用兼容目录…")
		}
	}
	if full, ok := m.writer.(interface {
		OracleMySQLForeignKeys(context.Context) ([]target.MySQLForeignKey, error)
	}); ok {
		return full.OracleMySQLForeignKeys(ctx)
	}
	rows, err := db.QueryContext(ctx, `SELECT TABLE_SCHEMA,TABLE_NAME,CONSTRAINT_NAME,REFERENCED_TABLE_SCHEMA,REFERENCED_TABLE_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE REFERENCED_TABLE_SCHEMA=? GROUP BY TABLE_SCHEMA,TABLE_NAME,CONSTRAINT_NAME,REFERENCED_TABLE_SCHEMA,REFERENCED_TABLE_NAME`, profile.Database)
	if err != nil {
		return nil, fmt.Errorf("读取目标 MySQL 外键依赖: %w", err)
	}
	defer rows.Close()
	var keys []target.MySQLForeignKey
	for rows.Next() {
		var fk target.MySQLForeignKey
		if err = rows.Scan(&fk.Schema, &fk.Table, &fk.ConstraintName, &fk.RefSchema, &fk.RefTable); err != nil {
			return nil, fmt.Errorf("读取目标 MySQL 外键依赖: %w", err)
		}
		keys = append(keys, fk)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("读取目标 MySQL 外键依赖: %w", err)
	}
	return keys, nil
}

func (m *Migrator) checkExistingPGObjects(ctx context.Context, b pgTargetBatch) error {
	p := b.plan
	err := pgTargetIndexes.apply(ctx, b, func(t source.PGTable, rows []pgTargetIndex) error {
		type idx struct {
			cols   []string
			unique bool
		}
		indexes := map[string]*idx{}
		for _, row := range rows {
			n, col, non, prefix, method := row.name, row.column, row.nonUnique, row.prefix, row.method
			if !col.Valid || prefix.Valid || method != "BTREE" {
				p.add(tableRef(t.Info.TableName), "已有目标包含函数/前缀/特殊索引，不能验证写入语义", false)
			}
			if indexes[n] == nil {
				indexes[n] = &idx{unique: non == 0}
			}
			indexes[n].cols = append(indexes[n].cols, col.String)
		}
		if m.cfg.Content == "data_only" {
			for n, i := range indexes {
				if !i.unique {
					continue
				}
				matched := false
				for _, src := range t.Indexes {
					if src.IsUnique && strings.Join(mapNames(src.Columns, m.objName), "\x00") == strings.Join(i.cols, "\x00") {
						matched = true
					}
				}
				if !matched {
					p.add(ObjectRef{"index", t.Info.TableName, n}, "目标存在源预检未覆盖的唯一约束", false)
				}
			}
		}
		if m.cfg.Content == "data_only" {
			for _, src := range t.Indexes {
				if !src.IsUnique {
					continue
				}
				matched := false
				for _, idx := range indexes {
					if idx.unique && strings.Join(mapNames(src.Columns, m.objName), "\x00") == strings.Join(idx.cols, "\x00") {
						matched = true
					}
				}
				if !matched {
					p.add(idxRef(src), "目标缺少源表的主键/唯一约束", false)
				}
			}
		}
		for _, obj := range p.Objects {
			if obj.Stage == "index" && obj.Object.Table == t.Info.TableName {
				name := obj.Target
				if obj.Object.Kind == "primary_key" {
					name = "PRIMARY"
				}
				if _, exists := indexes[name]; exists {
					p.add(obj.Object, "目标索引已存在，请排除该对象或先调整目标", true)
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}
	lengthOnly := m.cfg.Content != "data_only"
	if lengthOnly {
		// Object-only jobs still need the generated text-length checks.
		b.tables = slices.DeleteFunc(slices.Clone(b.tables), func(t source.PGTable) bool {
			return !slices.ContainsFunc(t.Info.Columns, func(c source.ColumnInfo) bool { return c.PGMySQLLongText })
		})
	}
	check := func(t source.PGTable, rows []pgTargetCheck) error {
		return m.compareExistingPGChecks(p, t, rows, lengthOnly)
	}
	if p.Target.Parsed.Checks() {
		if err = pgTargetChecks.apply(ctx, b, check); err != nil {
			return err
		}
	} else {
		for _, t := range b.tables {
			if !p.objectBlocked(tableRef(t.Info.TableName)) {
				if err = check(t, nil); err != nil {
					return err
				}
			}
		}
	}
	if lengthOnly {
		return nil
	}
	return pgTargetFKs.apply(ctx, b, func(t source.PGTable, rows []pgTargetFK) error {
		return m.compareExistingPGForeignKeys(p, t, rows)
	})
}

// SHOW CREATE is parsed by delimiters, preserving every attribute. Backslash
// escapes are decoded to SQL-standard quotes because execution uses
// NO_BACKSLASH_ESCAPES; unsupported escape forms fail closed.
func mysqlColumnDefinition(ddl, column string) (string, error) {
	prefix := sqlsyntax.QuoteIdent(column)
	start := strings.Index(ddl, "(")
	if start < 0 {
		return "", fmt.Errorf("无法解析 SHOW CREATE TABLE")
	}
	start++
	depth := 0
	quote := byte(0)
	part := start
	for i := start; i < len(ddl); i++ {
		c := ddl[i]
		if quote != 0 {
			if c == '\\' && quote == '\'' {
				i++
				continue
			}
			if c == quote {
				if i+1 < len(ddl) && ddl[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		if c == '\'' || c == '`' || c == '"' {
			quote = c
			continue
		}
		if c == '(' {
			depth++
		}
		if c == ')' {
			if depth == 0 {
				segment := strings.TrimSpace(ddl[part:i])
				if strings.HasPrefix(segment, prefix+" ") {
					return normalizeMySQLStrings(segment)
				}
				break
			}
			depth--
		}
		if c == ',' && depth == 0 {
			segment := strings.TrimSpace(ddl[part:i])
			if strings.HasPrefix(segment, prefix+" ") {
				return normalizeMySQLStrings(segment)
			}
			part = i + 1
		}
	}
	return "", fmt.Errorf("SHOW CREATE 未找到列 %s", column)
}
func normalizeMySQLStrings(s string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\'' {
			out.WriteByte(s[i])
			continue
		}
		out.WriteByte('\'')
		i++
		closed := false
		for i < len(s) {
			c := s[i]
			if c == '\'' {
				out.WriteByte(c)
				if i+1 < len(s) && s[i+1] == '\'' {
					out.WriteByte('\'')
					i += 2
					continue
				}
				closed = true
				break
			}
			if c == '\\' {
				i++
				if i >= len(s) {
					return "", fmt.Errorf("SHOW CREATE 转义不完整")
				}
				switch s[i] {
				case '0':
					c = 0
				case 'n':
					c = '\n'
				case 'r':
					c = '\r'
				case 't':
					c = '\t'
				case 'b':
					c = '\b'
				case 'Z':
					c = 26
				case '\\', '\'', '"':
					c = s[i]
				default:
					return "", fmt.Errorf("SHOW CREATE 含不支持的转义")
				}
			}
			if c == '\'' {
				out.WriteString("''")
			} else {
				out.WriteByte(c)
			}
			i++
		}
		if !closed {
			return "", fmt.Errorf("SHOW CREATE 字符串未闭合")
		}
	}
	return out.String(), nil
}
func replaceMySQLColumnComment(def, comment string) (string, error) {
	quote := byte(0)
	for i := 0; i < len(def); i++ {
		c := def[i]
		if quote != 0 {
			if c == quote {
				if i+1 < len(def) && def[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		if c == '\'' || c == '`' || c == '"' {
			quote = c
			continue
		}
		if strings.HasPrefix(strings.ToUpper(def[i:]), " COMMENT ") {
			start := i
			j := i + 9
			for j < len(def) && def[j] == ' ' {
				j++
			}
			if j >= len(def) || def[j] != '\'' {
				return "", fmt.Errorf("无效 COMMENT 定义")
			}
			j++
			for j < len(def) {
				if def[j] == '\'' {
					if j+1 < len(def) && def[j+1] == '\'' {
						j += 2
						continue
					}
					j++
					return def[:start] + " COMMENT " + sqlsyntax.QuoteString(comment) + def[j:], nil
				}
				j++
			}
			return "", fmt.Errorf("未闭合 COMMENT")
		}
	}
	return def + " COMMENT " + sqlsyntax.QuoteString(comment), nil
}

func (m *Migrator) compareExistingPGChecks(p *PGMySQLPreflight, t source.PGTable, rows []pgTargetCheck, lengthOnly bool) error {
	seenChecks := map[string]bool{}
	seenLengths := map[string]bool{}
	for _, row := range rows {
		n, expr, enforced := row.name, row.expr, row.enforced
		seenChecks[n] = true
		lengthCheck := false
		for _, c := range t.Info.Columns {
			if c.PGMySQLLongText && matchesPGTextLengthCheck(expr, c, m.objName) && enforced == "YES" {
				seenLengths[c.Name] = true
				lengthCheck = true
			}
		}
		if lengthCheck || lengthOnly {
			continue
		}
		actual, e := canonicalMySQLCheck(expr)
		if e != nil {
			if m.isMySQLFullLoad() {
				p.add(ObjectRef{"check", t.Info.TableName, n}, "无法解析目标 CHECK: "+e.Error(), false)
				return nil
			}
			return e
		}
		matched := false
		for _, c := range t.Checks {
			expected, e := translatePGCheck(c.Definition, t.Info, m.objName)
			if e == nil && m.objName(c.Name) == n && expected == actual && enforced == "YES" {
				matched = true
			}
		}
		if !matched {
			p.add(ObjectRef{"check", t.Info.TableName, n}, "已有目标 CHECK 与源表达式/执行状态不匹配", false)
		}
	}
	for _, c := range t.Info.Columns {
		if c.PGMySQLLongText && !seenLengths[c.Name] {
			p.add(tableRef(t.Info.TableName), fmt.Sprintf("目标 LONGTEXT 列 %s 缺少已启用的 %d 字符长度 CHECK", c.Name, c.Length), false)
		}
	}
	if lengthOnly {
		return nil
	}
	for _, c := range t.Checks {
		if !seenChecks[m.objName(c.Name)] {
			p.add(pgRef(c), "目标缺少源表 CHECK；请创建约束或明确排除后重新预检", true)
		}
	}
	return nil
}
func (m *Migrator) compareExistingPGForeignKeys(p *PGMySQLPreflight, t source.PGTable, rows []pgTargetFK) error {
	actual := map[string]*source.FKInfo{}
	for _, row := range rows {
		n, c, rs, rt, rc, del, upd := row.name, row.column, row.schema, row.table, row.refColumn, row.onDelete, row.onUpdate
		if actual[n] == nil {
			actual[n] = &source.FKInfo{RefSchema: rs, RefTable: rt, OnDelete: del, OnUpdate: upd}
		}
		actual[n].Columns = append(actual[n].Columns, c)
		actual[n].RefColumns = append(actual[n].RefColumns, rc)
	}
	normalize := func(s string) string {
		if s == "NO ACTION" {
			return "RESTRICT"
		}
		return s
	}
	for _, f := range p.validationFKs {
		if f.TableName == t.Info.TableName && actual[m.objName(f.ConstraintName)] == nil {
			p.add(ObjectRef{"foreign_key", f.TableName, f.ConstraintName}, "目标缺少源表外键；请创建约束或明确排除后重新预检", true)
		}
	}
	for n, a := range actual {
		matched := false
		for _, f := range p.validationFKs {
			if f.TableName == t.Info.TableName && m.objName(f.ConstraintName) == n && a.RefSchema == p.Target.Database && m.objName(f.RefTable) == a.RefTable && strings.Join(mapNames(f.Columns, m.objName), "\x00") == strings.Join(a.Columns, "\x00") && strings.Join(mapNames(f.RefColumns, m.objName), "\x00") == strings.Join(a.RefColumns, "\x00") && normalize(a.OnDelete) == normalize(f.OnDelete) && normalize(a.OnUpdate) == normalize(f.OnUpdate) {
				matched = true
			}
		}
		if !matched {
			p.add(ObjectRef{"foreign_key", t.Info.TableName, n}, "已有目标外键与源列、引用关系或动作不匹配", false)
		}
	}
	return nil
}
func canonicalMySQLCheck(raw string) (string, error) {
	ts, e := sqlsyntax.Lex(raw)
	if e != nil {
		return "", e
	}
	expr := sqlsyntax.Expr{Tokens: ts, Resolve: func(parts []string) (string, error) {
		if len(parts) != 1 {
			return "", fmt.Errorf("不支持的 CHECK 列引用")
		}
		return sqlsyntax.QuoteIdent(parts[0]), nil
	}}
	return expr.Parse()
}

func (m *Migrator) inspectPGTargetNamesAndViews(ctx context.Context, p *PGMySQLPreflight, db *sql.DB, targets map[string]string, existing bool) error {
	planned := map[string]ObjectRef{}
	views := map[string]ObjectRef{}
	for _, o := range p.Objects {
		if p.objectBlocked(o.Object) {
			continue
		}
		if o.Stage == "check" || o.Stage == "foreign_key" {
			planned[strings.ToLower(o.Target)] = o.Object
		}
		if o.Stage == "view" {
			views[o.Target] = o.Object
		}
	}
	if len(planned) > 0 && !m.cfg.skipTargetConstraintChecks() {
		rows, e := db.QueryContext(ctx, `SELECT TABLE_NAME,CONSTRAINT_NAME FROM information_schema.TABLE_CONSTRAINTS WHERE CONSTRAINT_SCHEMA=? AND CONSTRAINT_TYPE IN ('FOREIGN KEY','CHECK')`, p.Target.Database)
		if e != nil {
			return e
		}
		for rows.Next() {
			var table, name string
			if e = rows.Scan(&table, &name); e != nil {
				rows.Close()
				return e
			}
			if ref, hit := planned[strings.ToLower(name)]; hit {
				_, rebuilt := targets[oracleMySQLTargetKey(table, p.Target.LowerCaseTableNames)]
				if existing || !rebuilt {
					p.add(ref, "目标约束名已存在，不能覆盖其他表或重复创建", true)
				}
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
	}
	for name, ref := range views {
		var kind string
		e := db.QueryRowContext(ctx, `SELECT TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA=? AND TABLE_NAME=?`, p.Target.Database, name).Scan(&kind)
		if e != nil && e != sql.ErrNoRows {
			return e
		}
		if e == nil && m.cfg.CreateMissingOnly {
			p.add(ref, "目标同名对象已存在，仅创建缺失对象模式保留该对象", false)
		} else if e == nil && kind != "VIEW" {
			p.add(ref, "目标同名对象不是视图，不能覆盖", false)
		}
	}
	if !existing && len(targets) > 0 {
		rows, e := db.QueryContext(ctx, `SELECT TABLE_NAME,VIEW_DEFINITION FROM information_schema.VIEWS WHERE TABLE_SCHEMA=?`, p.Target.Database)
		if e != nil {
			return e
		}
		for rows.Next() {
			var name string
			var def sql.NullString
			if e = rows.Scan(&name, &def); e != nil {
				rows.Close()
				return e
			}
			if _, replacing := views[name]; replacing {
				continue
			}
			tokens, err := sqlsyntax.Lex(def.String)
			if !def.Valid || err != nil {
				rows.Close()
				return fmt.Errorf("目标保留视图 %s 的依赖无法验证", name)
			}
			dependencies := map[string]bool{}
			key := func(s string) string { return oracleMySQLTargetKey(s, p.Target.LowerCaseTableNames) }
			for i, t := range tokens {
				if i+2 < len(tokens) && key(t.Value) == key(p.Target.Database) && tokens[i+1].Is(".") {
					if original, ok := targets[key(tokens[i+2].Value)]; ok {
						dependencies[original] = true
					}
				}
				if (t.Is("FROM") || t.Is("JOIN")) && i+1 < len(tokens) {
					if original, ok := targets[key(tokens[i+1].Value)]; ok {
						dependencies[original] = true
					}
				}
			}
			for original := range dependencies {
				p.add(tableRef(original), "目标存在保留的依赖视图 "+name+"，未重建关联表", false)
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
	}
	return nil
}

// Preflight checks privileges before DROP; CREATE/DROP are separate grants and
// a user with only DROP must never erase a table before discovering the gap.
// Unresolved role-only/table-only grants fail closed with an actionable error.
func (m *Migrator) checkPGMySQLPrivileges(ctx context.Context, p *PGMySQLPreflight, db *sql.DB) error {
	required := map[string]bool{"SELECT": true}
	if !m.cfg.objectMode() && len(m.cfg.ViewNames) == 0 && m.cfg.Content != "schema_only" {
		required["INSERT"] = true
	}
	for _, o := range p.Objects {
		if p.objectBlocked(o.Object) {
			continue
		}
		switch o.Stage {
		case "table":
			required["CREATE"] = true
			drop := pgMySQLDropTableSQL(p.Target.Database, o.Target)
			if slices.ContainsFunc(o.Statements, func(s dialect.Statement) bool { return s.SQL == drop }) {
				required["DROP"] = true
			}
		case "index":
			required["INDEX"] = true
			required["ALTER"] = true
		case "foreign_key":
			required["REFERENCES"] = true
			required["ALTER"] = true
		case "check", "sequence", "comment", "drop_dependency":
			required["ALTER"] = true
		case "view":
			required["CREATE VIEW"] = true
			required["SHOW VIEW"] = true
			required["DROP"] = true
		}
	}
	rows, e := db.QueryContext(ctx, `SHOW GRANTS`)
	if e != nil {
		return e
	}
	defer rows.Close()
	granted := map[string]bool{}
	revoked := false
	for rows.Next() {
		var grant string
		if e = rows.Scan(&grant); e != nil {
			return e
		}
		revoked = revoked || strings.HasPrefix(grant, "REVOKE ")
		privs, scope, ok := parseMySQLGrant(grant)
		if !ok {
			continue
		}
		if scope != "*.*" && scope != sqlsyntax.QuoteIdent(p.Target.Database)+".*" {
			continue
		}
		for _, priv := range strings.Split(privs, ",") {
			priv = strings.TrimSpace(priv)
			if priv == "ALL PRIVILEGES" {
				granted["TRIGGER"] = true
				for p := range required {
					granted[p] = true
				}
			} else {
				granted[priv] = true
			}
		}
	}
	if e = rows.Err(); e != nil {
		return e
	}
	// TRIGGER is optional. Without visibility, an empty trigger catalog
	// does not justify changing statement boundaries or write order.
	p.triggersVisible = granted["TRIGGER"] && !revoked
	var missing []string
	for priv := range required {
		if !granted[priv] {
			missing = append(missing, priv)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		return fmt.Errorf("无法确认目标 database 级权限 %s；请授予直接权限（仅表级或角色继承权限首版不作推测）", strings.Join(missing, ", "))
	}
	return nil
}
func parseMySQLGrant(grant string) (string, string, bool) {
	if !strings.HasPrefix(grant, "GRANT ") {
		return "", "", false
	}
	on := strings.Index(grant, " ON ")
	if on < 0 {
		return "", "", false
	}
	scopeStart := on + 4
	quote := byte(0)
	for i := scopeStart; i < len(grant); i++ {
		c := grant[i]
		if quote != 0 {
			if c == quote {
				if i+1 < len(grant) && grant[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		if c == '`' || c == '\'' {
			quote = c
			continue
		}
		if strings.HasPrefix(grant[i:], " TO ") {
			return strings.ToUpper(grant[6:on]), grant[scopeStart:i], true
		}
	}
	return "", "", false
}

func (m *Migrator) checkPGTargetColumns(ctx context.Context, p *PGMySQLPreflight, db *sql.DB, t source.PGTable, cols []mysqlColumn, ruleCache map[string]target.MySQLTextRules, skipConstraints bool) error {
	name := m.objName(t.Info.TableName)
	ref := tableRef(t.Info.TableName)
	var e error
	if len(cols) != len(t.Info.Columns) {
		p.add(ref, "目标列数量与源表不一致", false)
		return nil
	}
	for i, c := range t.Info.Columns {
		actual := cols[i]
		if actual.name == m.objName(c.Name) && pgMySQLUnboundedNumeric(c) && c.PGMySQLNumericType == "" {
			if bound, ok := pgMySQLExistingNumericColumn(ref.Name, c, actual.typ); ok {
				c = bound
				t.Info.Columns[i] = c
				p.warn(ref, fmt.Sprintf("列 %s 按目标已有 %s 迁移", c.Name, strings.ToUpper(normalizedMySQLType(actual.typ))))
			}
		} else if legacy, ok := pgMySQLLegacyDecimal(c, actual); ok {
			c = legacy
			t.Info.Columns[i] = c
			p.warn(ref, fmt.Sprintf("列 %s 按已有 DECIMAL(%d,0) 目标列的定义校验", c.Name, c.Precision))
		}
		typ, e := typemap.PGToMySQLChecked(c)
		if e != nil {
			p.add(ref, e.Error(), false)
			break
		}
		// Recognize a previous schema-only wide-table plan from the actual
		// column, not the database default charset (which may have changed).
		if strings.HasPrefix(typ, "VARCHAR(") && normalizedMySQLType(actual.typ) == "longtext" && p.Target.Parsed.Checks() {
			c.PGMySQLLongText = true
			t.Info.Columns[i] = c
			typ = "LONGTEXT"
			if skipConstraints {
				p.warn(ref, fmt.Sprintf("列 %s 使用已有 LONGTEXT", c.Name))
			} else {
				p.warn(ref, fmt.Sprintf("列 %s 使用已有 LONGTEXT；必须保留 %d 字符长度约束", c.Name, c.Length))
			}
		}
		nullabilityMismatch := !skipConstraints && strings.EqualFold(actual.nullable, "YES") != c.IsNullable
		if actual.name != m.objName(c.Name) || normalizedMySQLType(actual.typ) != normalizedMySQLType(typ) || nullabilityMismatch {
			details := "的名称、类型或顺序不匹配"
			if !skipConstraints {
				details = "的名称、类型、顺序或可空性不匹配"
			}
			p.add(ref, "目标列 "+actual.name+details, false)
			break
		}
		if actual.generated.Valid && actual.generated.String != "" {
			p.add(ref, "目标生成列不允许显式复制", false)
			break
		}
		if strings.Contains(actual.extra, "auto_increment") != (c.Extra == "auto_increment") {
			p.add(ref, "目标自增属性不匹配", false)
			break
		}
		if pgTextColumn(c) {
			if !actual.collation.Valid {
				return fmt.Errorf("目标字符列 %s.%s 缺少排序规则", name, actual.name)
			}
			rules, ok := ruleCache[actual.collation.String]
			if !ok {
				rules, e = target.ReadMySQLTextRules(ctx, db, actual.collation.String)
				if e != nil {
					return e
				}
				ruleCache[actual.collation.String] = rules
			}
			p.textRules[t.Info.TableName][c.Name] = rules
		}
	}
	if p.objectBlocked(ref) {
		return nil
	}
	// Ordinary data-only tables retain their empty-target requirement.
	// Partition plans freeze every target leaf's row count for append checks.
	if m.cfg.Content == "data_only" {
		var appendPlan *PartitionTableResult
		if s := m.partitionState; s != nil {
			if entry := s.tables[t.Info.TableName]; entry != nil && entry.Plan != nil {
				appendPlan = entry
			}
		}
		if appendPlan != nil {
			for _, mapping := range appendPlan.Plan.Mapping {
				if _, ok := partitionRowCount(appendPlan.Baseline, mapping.TargetSchema, mapping.TargetName, mapping.TargetOrdinal); !ok {
					p.add(ref, "缺少目标分区 "+mapping.TargetName+" 的追加基线", false)
				}
			}
		} else {
			var one int
			e = db.QueryRowContext(ctx, `SELECT 1 FROM `+sqlsyntax.QuoteIdent(p.Target.Database)+`.`+sqlsyntax.QuoteIdent(name)+` LIMIT 1`).Scan(&one)
			if e != nil && e != sql.ErrNoRows {
				if m.isMySQLFullLoad() && !isMigrationTaskError(e) {
					p.add(ref, "无法确认目标表为空: "+e.Error(), false)
					return nil
				}
				return e
			}
			if e == nil {
				p.add(ref, "data_only 首版要求空目标表，不能隐式追加或覆盖已有行", false)
			} else if m.assessment != nil {
				m.assessment.targets[t.Info.TableName] = assessmentTarget{exists: true, rows: new(int64)}
			}
		}
	}
	return nil
}
