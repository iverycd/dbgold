package datamigrate

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/sqlsyntax"
)

// A table is created in one operation, including its keys, CHECKs and
// partitions. Only foreign keys must wait for the other tables and data.
// The ALTER forms also serve standalone object jobs.
type nativeMySQLDDL struct {
	CreateSQL, TargetSchema, TargetTable      string
	Engine, Charset, Collation, AutoIncrement string
	Charsets, Collations, Parsers             []string
	Columns                                   []nativeMySQLColumn
	Indexes                                   []nativeMySQLIndex
	ForeignKeys                               []nativeMySQLForeignKey
	Checks                                    []nativeMySQLCheck
	Partitioned, Commented                    bool
	targetVersion                             string
}

type nativeMySQLColumn struct {
	Name, TargetName, Definition                   string
	Generated, Invisible, AutoIncrement, Commented bool
}

type nativeMySQLIndex struct {
	Name, TargetName, SQL string
	Primary, Unique       bool
}

type nativeMySQLCheck struct {
	Name, TargetName, SQL string
}

type nativeMySQLForeignKey struct {
	Name, TargetName, RefTable, TargetRefTable, SQL string
	Columns, RefColumns                             []string
	OnUpdate, OnDelete                              string
}

func nativeDDLVersion(s string) (int, error) {
	v, err := dialect.ParseNativeMySQLVersion(strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	return v.Major*10000 + v.Minor*100 + v.Patch, nil
}

// Offsets refer to the original SHOW CREATE, including executable comments.
// Only identified object names and charset aliases are rewritten. In
// particular, string literals, JSON paths and plugin names stay byte-exact.
type nativeDDLToken struct {
	kind              byte
	value             string
	start, end, depth int
	replacement       string
}

func (t nativeDDLToken) is(keyword string) bool {
	return (t.kind == 'w' || t.kind == 'p') && strings.EqualFold(t.value, keyword)
}

func (t nativeDDLToken) ident() bool { return (t.kind == 'q' || t.kind == 'w') && t.value != "" }

func (t *nativeDDLToken) rename(lower bool) string {
	name := t.value
	if lower {
		name = strings.ToLower(name)
		if name != t.value {
			t.replacement = sqlsyntax.QuoteIdent(name)
		}
	}
	return name
}

func nativeDDLWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$' || c >= 128
}

// SHOW CREATE is read with sql_quote_show_create enabled and normal MySQL
// string escaping. Keep versioned fragments in the replay and inspect their
// contents as SQL so an older target cannot silently discard a constraint.
func nativeDDLTokens(s string, src, dst int) ([]nativeDDLToken, error) {
	var out []nativeDDLToken
	depth, guardEnd := 0, -1
	for i := 0; i < len(s); {
		if i == guardEnd {
			guardEnd = -1
			i += 2
			continue
		}
		if strings.ContainsRune(" \t\r\n", rune(s[i])) {
			i++
			continue
		}
		if strings.HasPrefix(s[i:], "/*!") {
			j := i + 3
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			end := strings.Index(s[j:], "*/")
			if guardEnd != -1 || j-i != 8 || end < 1 || !strings.ContainsRune(" \r\n\t", rune(s[j])) {
				return nil, fmt.Errorf("SHOW CREATE 版本注释无法识别")
			}
			version, _ := strconv.Atoi(s[i+3 : j])
			if version > src || version > dst {
				return nil, fmt.Errorf("MySQL 版本不支持 SHOW CREATE 中的版本注释 %d", version)
			}
			guardEnd = j + end
			i = j
			continue
		}
		if s[i] == ';' || s[i] == '#' || s[i] == '@' || s[i] == 0 ||
			strings.HasPrefix(s[i:], "/*") || strings.HasPrefix(s[i:], "*/") ||
			strings.HasPrefix(s[i:], "--") && (i+2 == len(s) || s[i+2] <= ' ') {
			return nil, fmt.Errorf("SHOW CREATE 包含不明确的语句边界、变量或注释")
		}
		start, c := i, s[i]
		i++
		t := nativeDDLToken{start: start, depth: depth}
		switch {
		case c == '\'' || c == '`' || c == '"':
			t.kind = 's'
			if c == '`' {
				t.kind = 'q'
			}
			for {
				if i >= len(s) || guardEnd != -1 && i >= guardEnd {
					return nil, fmt.Errorf("SHOW CREATE 引号未闭合")
				}
				ch := s[i]
				i++
				if ch == '\\' && c != '`' {
					i++
				} else if ch == c {
					if i == len(s) || s[i] != c {
						break
					}
					i++
				}
			}
			t.value = s[start:i]
			if t.kind == 'q' {
				t.value = strings.ReplaceAll(s[start+1:i-1], "``", "`")
			}
		case nativeDDLWord(c):
			for i < len(s) && nativeDDLWord(s[i]) {
				i++
			}
			t.kind, t.value = 'w', s[start:i]
		default:
			if c == ')' {
				depth--
				if depth < 0 {
					return nil, fmt.Errorf("SHOW CREATE 括号不匹配")
				}
				t.depth = depth
			}
			if c == '(' {
				depth++
			}
			t.kind, t.value = 'p', s[start:i]
		}
		t.end = i
		out = append(out, t)
	}
	if depth != 0 || guardEnd != -1 {
		return nil, fmt.Errorf("SHOW CREATE 括号或版本注释未闭合")
	}
	return out, nil
}

func nativeDDLRender(s string, tokens []nativeDDLToken, start, end int) string {
	var b strings.Builder
	for _, t := range tokens {
		if t.replacement != "" {
			b.WriteString(s[start:t.start])
			b.WriteString(t.replacement)
			start = t.end
		}
	}
	b.WriteString(s[start:end])
	return strings.TrimSpace(b.String())
}

func nativeDDLQualified(schema, table string) string {
	return sqlsyntax.QuoteIdent(schema) + "." + sqlsyntax.QuoteIdent(table)
}

// The optional actual table collation comes from information_schema.TABLES.
// MySQL 5.7 omits implicit defaults from SHOW CREATE. Their 8.x equivalents
// may differ even for a charset with exactly the same name.
func planNativeMySQLDDL(ddl, srcSchema, dstSchema, table, srcVersion, dstVersion string, lower bool, tableCollation ...string) (*nativeMySQLDDL, error) {
	src, err := nativeDDLVersion(srcVersion)
	if err != nil {
		return nil, err
	}
	dst, err := nativeDDLVersion(dstVersion)
	if err != nil {
		return nil, err
	}
	ts, err := nativeDDLTokens(ddl, src, dst)
	if err != nil {
		return nil, err
	}
	if len(ts) < 7 || !ts[0].is("CREATE") || !ts[1].is("TABLE") || table == "" || dstSchema == "" {
		return nil, fmt.Errorf("无法确认 SHOW CREATE TABLE 的表定义或目标库")
	}
	i := 2
	if ts[i+1].is(".") {
		if !ts[i].ident() || ts[i].value != srcSchema {
			return nil, fmt.Errorf("SHOW CREATE TABLE 的源库与当前迁移范围不一致")
		}
		i += 2
	}
	if !ts[i].ident() || ts[i].value != table || !ts[i+1].is("(") {
		return nil, fmt.Errorf("SHOW CREATE TABLE 与源表 %s 的身份不符", table)
	}
	p := &nativeMySQLDDL{TargetTable: ts[i].rename(lower), TargetSchema: dstSchema, targetVersion: dstVersion}
	qualified := nativeDDLQualified(dstSchema, p.TargetTable)
	var body []string
	start := i + 1
	columns := map[string]bool{}
	for i = start + 1; i < len(ts); i++ {
		if !(ts[i].depth == 1 && ts[i].is(",") || ts[i].depth == 0 && ts[i].is(")")) {
			continue
		}
		part := ts[start+1 : i]
		if len(part) < 2 {
			return nil, fmt.Errorf("SHOW CREATE TABLE 含不完整的列或约束")
		}
		if err := p.nativeDefinitionFeatures(part, dst); err != nil {
			return nil, err
		}
		render := func() string { return nativeDDLRender(ddl, part, ts[start].end, ts[i].start) }
		alter := "ALTER TABLE " + qualified + " ADD "
		switch {
		case part[0].kind == 'q':
			col := nativeMySQLColumn{Name: part[0].value, TargetName: part[0].rename(lower)}
			if col.Name == "" || !part[1].ident() || columns[strings.ToLower(col.TargetName)] {
				return nil, fmt.Errorf("无法识别或重复的 MySQL 列 %q", col.Name)
			}
			columns[strings.ToLower(col.TargetName)] = true
			if err := p.parseColumn(part, &col, src, dst, lower); err != nil {
				return nil, fmt.Errorf("列 %s: %w", col.Name, err)
			}
			col.Definition = render()
			p.Columns = append(p.Columns, col)
			body = append(body, col.Definition)
		case part[0].is("CONSTRAINT") && len(part) > 3 && part[1].ident() && part[2].is("FOREIGN"):
			key, err := parseNativeDDLForeignKey(part, srcSchema, dstSchema, qualified, lower)
			if err != nil {
				return nil, fmt.Errorf("外键 %s: %w", part[1].value, err)
			}
			p.ForeignKeys = append(p.ForeignKeys, key)
		case part[0].is("CONSTRAINT") && len(part) > 4 && part[1].ident() && part[2].is("CHECK") && part[3].is("("):
			if dst < 80016 {
				return nil, fmt.Errorf("目标 MySQL 不支持 CHECK 约束 %s 的执行语义", part[1].value)
			}
			check := nativeMySQLCheck{Name: part[1].value, TargetName: part[1].rename(lower)}
			nativeDDLRenameRefs(part[3:], lower)
			definition := render()
			check.SQL = alter + definition
			p.Checks = append(p.Checks, check)
			body = append(body, definition)
		default:
			idx, err := parseNativeDDLIndex(part, dst, lower)
			if err != nil {
				return nil, err
			}
			definition := render()
			idx.SQL = alter + definition
			p.Indexes = append(p.Indexes, idx)
			body = append(body, definition)
		}
		start = i
		if ts[i].is(")") {
			break
		}
	}
	if len(p.Columns) == 0 || i >= len(ts) {
		return nil, fmt.Errorf("SHOW CREATE TABLE 缺少列定义")
	}
	if err := p.parseOptions(ts[i+1:], src, dst, lower, tableCollation); err != nil {
		return nil, err
	}
	options := nativeDDLRender(ddl, ts[i+1:], ts[i].end, len(ddl))
	p.CreateSQL = "CREATE TABLE " + qualified + " (\n  " + strings.Join(body, ",\n  ") + "\n) " + options
	return p, nil
}

func nativeDDLRenameRefs(ts []nativeDDLToken, lower bool) {
	if !lower {
		return
	}
	for i := range ts {
		if ts[i].kind == 'q' && (i == 0 || !ts[i-1].is("PARSER")) {
			ts[i].rename(true)
		}
	}
}

// Charset introducers and explicit collations inside generated/default
// expressions, functional indexes and CHECKs also require target support.
func (p *nativeMySQLDDL) nativeDefinitionFeatures(ts []nativeDDLToken, dst int) error {
	for i, t := range ts {
		switch {
		case t.is("PARSER") && i > 0 && ts[i-1].is("WITH") && i+1 < len(ts) && ts[i+1].ident():
			p.Parsers = append(p.Parsers, ts[i+1].value)
		case (t.is("ENGINE_ATTRIBUTE") || t.is("SECONDARY_ENGINE_ATTRIBUTE")) && dst < 80021:
			return fmt.Errorf("目标 MySQL 不支持列或索引选项 %s", t.value)
		case t.is("COLLATE") && i+1 < len(ts) && ts[i+1].ident():
			p.recordCharset(&ts[i+1], dst, true)
		case t.is("CHARACTER") && i+2 < len(ts) && ts[i+1].is("SET") && ts[i+2].ident():
			p.recordCharset(&ts[i+2], dst, false)
		case t.kind == 'w' && strings.HasPrefix(t.value, "_") && i+1 < len(ts) && ts[i+1].kind == 's':
			introducer := nativeDDLToken{value: t.value[1:]}
			cs := p.recordCharset(&introducer, dst, false)
			if introducer.replacement != "" {
				ts[i].replacement = "_" + cs
			}
		}
	}
	return nil
}

func (p *nativeMySQLDDL) parseColumn(ts []nativeDDLToken, col *nativeMySQLColumn, src, dst int, lower bool) error {
	nativeDDLRenameRefs(ts[1:], lower)
	for i := 1; i < len(ts); i++ {
		t := ts[i]
		if t.depth != 1 {
			continue
		}
		switch {
		case i == 1 && t.is("JSON") && dst < 50708:
			return fmt.Errorf("目标版本不支持 JSON 列")
		case t.is("INVISIBLE"):
			if dst < 80023 {
				return fmt.Errorf("目标版本不支持不可见列")
			}
			col.Invisible = true
		case t.is("AUTO_INCREMENT"):
			col.AutoIncrement = true
		case t.is("COMMENT"):
			col.Commented = true
		case t.is("AS") && i+1 < len(ts) && ts[i+1].is("("):
			col.Generated = true
		case t.is("DEFAULT") && i+1 < len(ts) && ts[i+1].is("(") && dst < 80013:
			return fmt.Errorf("目标版本不支持表达式默认值")
		case t.is("SRID") && dst < 80003:
			return fmt.Errorf("目标版本不支持空间列 SRID 定义")
		case t.is("CHECK"), t.is("REFERENCES"):
			return fmt.Errorf("无法从 SHOW CREATE 确认列级约束的完整定义")
		case t.is("CHARACTER") && i+2 < len(ts) && ts[i+1].is("SET"):
			charset := ts[i+2].value
			// 5.7 SHOW CREATE omits a character set's default collation even
			// when the column overrides the table charset. In 8.x the same
			// utf8mb4 declaration would otherwise pick a different collation.
			if src < 80000 && dst >= 80000 && (i+3 >= len(ts) || !ts[i+3].is("COLLATE")) && strings.EqualFold(charset, "utf8mb4") {
				coll := p.recordCharset(&nativeDDLToken{value: "utf8mb4_general_ci"}, dst, true)
				ts[i+2].replacement = charset + " COLLATE " + coll
			}
		}
	}
	return nil
}

func parseNativeDDLIndex(ts []nativeDDLToken, dst int, lower bool) (nativeMySQLIndex, error) {
	idx := nativeMySQLIndex{Primary: ts[0].is("PRIMARY")}
	idx.Unique = idx.Primary || ts[0].is("UNIQUE")
	i := 0
	if idx.Unique || ts[0].is("FULLTEXT") || ts[0].is("SPATIAL") {
		i++
	}
	if len(ts) < i+4 || !(ts[i].is("INDEX") || ts[i].is("KEY")) {
		return idx, fmt.Errorf("SHOW CREATE TABLE 含无法确认的索引或约束 %s", ts[0].value)
	}
	i++
	if idx.Primary {
		idx.Name, idx.TargetName = "PRIMARY", "PRIMARY"
	} else {
		if !ts[i].ident() {
			return idx, fmt.Errorf("SHOW CREATE TABLE 索引名称缺失")
		}
		idx.Name, idx.TargetName = ts[i].value, ts[i].rename(lower)
		i++
	}
	nativeDDLRenameRefs(ts[i:], lower)
	for ; i < len(ts); i++ {
		t := ts[i]
		switch {
		case (t.is("DESC") || t.is("INVISIBLE")) && dst < 80000:
			return idx, fmt.Errorf("目标 MySQL 无法保留降序或不可见索引 %s", idx.Name)
		case t.depth == 2 && t.is("(") && (ts[i-1].is("(") || ts[i-1].is(",")) && dst < 80013:
			return idx, fmt.Errorf("目标 MySQL 不支持表达式索引 %s", idx.Name)
		case t.is("ARRAY") && dst < 80017:
			return idx, fmt.Errorf("目标 MySQL 不支持多值索引 %s", idx.Name)
		}
	}
	return idx, nil
}

func (p *nativeMySQLDDL) recordCharset(t *nativeDDLToken, dst int, collation bool) string {
	name := t.value
	if dst < 80000 && (strings.EqualFold(name, "utf8mb3") || strings.HasPrefix(strings.ToLower(name), "utf8mb3_")) {
		name = "utf8" + name[len("utf8mb3"):]
		t.replacement = name
	}
	values := &p.Charsets
	if collation {
		values = &p.Collations
	}
	if !slices.Contains(*values, name) {
		*values = append(*values, name)
	}
	return name
}

func (p *nativeMySQLDDL) parseOptions(ts []nativeDDLToken, src, dst int, lower bool, tableCollation []string) error {
	var charset *nativeDDLToken
	var columns map[string]string
	awaitKey, inKey := false, false
	for i := 0; i < len(ts); i++ {
		t := ts[i]
		if t.is("TABLESPACE") || t.is("DIRECTORY") || t.is("UNION") || t.is("CONNECTION") ||
			t.is("SELECT") || t.is("SECONDARY_ENGINE") || t.is("ENGINE_ATTRIBUTE") || t.is("SECONDARY_ENGINE_ATTRIBUTE") {
			return fmt.Errorf("MySQL 表选项 %s 依赖源环境，无法安全重建", t.value)
		}
		if t.is("PARTITION") || t.is("SUBPARTITION") {
			if i+1 < len(ts) && ts[i+1].is("BY") {
				p.Partitioned, awaitKey = true, true
				if columns == nil {
					columns = make(map[string]string, len(p.Columns))
					for _, col := range p.Columns {
						columns[strings.ToLower(col.Name)] = col.TargetName
					}
				}
			} else if i+1 < len(ts) && ts[i+1].ident() {
				name := ts[i+1].rename(lower)
				ts[i+1].replacement = sqlsyntax.QuoteIdent(name)
			}
		}
		if p.Partitioned {
			// SHOW CREATE sometimes preserves the original unquoted form of
			// RANGE COLUMNS, HASH and KEY expressions. Identify only actual
			// columns in the key, never partition bounds, options or functions.
			switch {
			case awaitKey && t.depth == 0 && t.is("("):
				awaitKey, inKey = false, true
			case inKey && t.depth == 0 && t.is(")"):
				inKey = false
			case inKey && t.ident() && (t.kind == 'q' || i+1 < len(ts) && !ts[i+1].is("(")):
				if name := columns[strings.ToLower(t.value)]; name != "" {
					ts[i].replacement = sqlsyntax.QuoteIdent(name)
				}
			}
			continue
		}
		if t.is("DEFAULT") || t.is(",") {
			continue
		}
		if t.is("CHARACTER") && i+1 < len(ts) && ts[i+1].is("SET") {
			i++
		}
		if i+1 < len(ts) && ts[i+1].is("=") {
			i++
		}
		i++
		if i >= len(ts) || !ts[i].ident() && ts[i].kind != 's' {
			return fmt.Errorf("MySQL 表选项 %s 不完整", t.value)
		}
		val := &ts[i]
		switch strings.ToUpper(t.value) {
		case "ENGINE":
			p.Engine = val.value
		case "CHARSET", "CHARACTER":
			p.Charset = p.recordCharset(val, dst, false)
			charset = val
		case "COLLATE":
			p.Collation = p.recordCharset(val, dst, true)
		case "AUTO_INCREMENT":
			if _, err := strconv.ParseUint(val.value, 10, 64); err != nil {
				return fmt.Errorf("无效的 MySQL AUTO_INCREMENT %s", val.value)
			}
			p.AutoIncrement = val.value
		case "COMMENT":
			p.Commented = true
		case "ROW_FORMAT", "MAX_ROWS", "MIN_ROWS", "STATS_PERSISTENT", "STATS_AUTO_RECALC", "STATS_SAMPLE_PAGES", "PACK_KEYS", "DELAY_KEY_WRITE", "CHECKSUM", "AVG_ROW_LENGTH", "KEY_BLOCK_SIZE", "COMPRESSION", "ENCRYPTION", "AUTOEXTEND_SIZE":
			if t.is("AUTOEXTEND_SIZE") && dst < 80023 {
				return fmt.Errorf("无法确认 MySQL 表选项 %s 的兼容性", t.value)
			}
		default:
			return fmt.Errorf("无法确认 MySQL 表选项 %s 的兼容性", t.value)
		}
	}
	if p.Engine == "" {
		return fmt.Errorf("SHOW CREATE TABLE 未包含存储引擎")
	}
	if p.Partitioned && dst >= 80000 && !strings.EqualFold(p.Engine, "InnoDB") {
		return fmt.Errorf("目标 MySQL 8 无法确认存储引擎 %s 的原生分区兼容性", p.Engine)
	}
	if p.Collation == "" && charset != nil {
		var name string
		if len(tableCollation) > 0 {
			name = tableCollation[0]
		}
		if name == "" && src < 80000 && dst >= 80000 && strings.EqualFold(p.Charset, "utf8mb4") {
			name = "utf8mb4_general_ci"
		}
		if name != "" {
			if strings.IndexFunc(name, func(r rune) bool { return r > 127 || !nativeDDLWord(byte(r)) }) >= 0 {
				return fmt.Errorf("无效的 MySQL 表排序规则")
			}
			p.Collation = p.recordCharset(&nativeDDLToken{value: name}, dst, true)
			charset.replacement = p.Charset + " COLLATE=" + p.Collation
		}
	}
	return nil
}

// SHOW CREATE always supplies the constraint symbol. Require an exact local
// schema binding instead of silently retargeting a cross-database reference.
func parseNativeDDLForeignKey(ts []nativeDDLToken, srcSchema, dstSchema, qualified string, lower bool) (nativeMySQLForeignKey, error) {
	fk := nativeMySQLForeignKey{Name: ts[1].value, TargetName: ts[1].rename(lower)}
	i := 3
	take := func(s string) bool {
		if i < len(ts) && ts[i].is(s) {
			i++
			return true
		}
		return false
	}
	columns := func() ([]string, string, error) {
		if !take("(") {
			return nil, "", fmt.Errorf("缺少外键列清单")
		}
		var names, mapped []string
		for i < len(ts) && ts[i].ident() {
			names = append(names, ts[i].value)
			mapped = append(mapped, sqlsyntax.QuoteIdent(ts[i].rename(lower)))
			i++
			if take(")") {
				return names, "(" + strings.Join(mapped, ", ") + ")", nil
			}
			if !take(",") {
				break
			}
		}
		return nil, "", fmt.Errorf("外键列清单不完整")
	}
	if !take("KEY") {
		return fk, fmt.Errorf("缺少 FOREIGN KEY")
	}
	var local, remote string
	var err error
	if fk.Columns, local, err = columns(); err != nil {
		return fk, err
	}
	if !take("REFERENCES") || i >= len(ts) || !ts[i].ident() {
		return fk, fmt.Errorf("缺少引用表")
	}
	if i+1 < len(ts) && ts[i+1].is(".") {
		if ts[i].value != srcSchema {
			return fk, fmt.Errorf("跨库引用 %s 不在当前迁移范围内", ts[i].value)
		}
		i += 2
		if i >= len(ts) || !ts[i].ident() {
			return fk, fmt.Errorf("引用表名称不完整")
		}
	}
	fk.RefTable, fk.TargetRefTable = ts[i].value, ts[i].rename(lower)
	i++
	if fk.RefColumns, remote, err = columns(); err != nil {
		return fk, err
	}
	if len(fk.Columns) != len(fk.RefColumns) {
		return fk, fmt.Errorf("引用列数与被引用列数不符")
	}
	for i < len(ts) {
		if !take("ON") {
			return fk, fmt.Errorf("无法保留外键选项 %s", ts[i].value)
		}
		var action *string
		switch {
		case take("UPDATE"):
			action = &fk.OnUpdate
		case take("DELETE"):
			action = &fk.OnDelete
		default:
			return fk, fmt.Errorf("无法识别外键动作")
		}
		if *action != "" {
			return fk, fmt.Errorf("外键动作重复")
		}
		switch {
		case take("CASCADE"):
			*action = "CASCADE"
		case take("RESTRICT"):
			*action = "RESTRICT"
		case take("NO") && take("ACTION"):
			*action = "NO ACTION"
		case take("SET") && take("NULL"):
			*action = "SET NULL"
		default:
			return fk, fmt.Errorf("无法保留外键动作")
		}
	}
	fk.SQL = "ALTER TABLE " + qualified + " ADD CONSTRAINT " + sqlsyntax.QuoteIdent(fk.TargetName) +
		" FOREIGN KEY " + local + " REFERENCES " + nativeDDLQualified(dstSchema, fk.TargetRefTable) + " " + remote
	if fk.OnDelete != "" {
		fk.SQL += " ON DELETE " + fk.OnDelete
	}
	if fk.OnUpdate != "" {
		fk.SQL += " ON UPDATE " + fk.OnUpdate
	}
	return fk, nil
}
