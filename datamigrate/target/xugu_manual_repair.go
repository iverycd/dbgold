package target

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
)

type xuguRepairDDL struct {
	kind, schema, name  string
	tableSchema, table  string
	column              string
	refSchema, refTable string
}

// ValidateXuguManualRepair checks the declaration while saving or queuing a
// draft. Case-only differences need the target catalog setting at execution.
func ValidateXuguManualRepair(obj repair.Object, units []repair.Unit) error {
	_, err := validateXuguManualRepair(obj, units)
	return err
}

func validateXuguManualRepair(obj repair.Object, units []repair.Unit) (requiresCaseInsensitive bool, err error) {
	kind := repairKind(obj.Kind)
	if !xuguRepairNameValid(obj.Schema) || obj.TargetName == "" || kind != "comment" && !xuguRepairNameValid(obj.TargetName) ||
		obj.DiagnosticOnly || obj.PartitionPlan != nil || obj.Native != nil || !xuguRepairPending(obj.Status) {
		return false, fmt.Errorf("当前虚谷对象的身份、计划或执行状态不支持手工修复")
	}
	var candidate *repair.Unit
	for i := range units {
		u := &units[i]
		if u.Destructive || u.Status == "succeeded" {
			if !xuguRepairHistoricalDrop(obj, *u) {
				return false, fmt.Errorf("虚谷手工修复不允许提交破坏性或已成功的步骤")
			}
			continue
		}
		if candidate != nil || !xuguRepairPending(u.Status) {
			return false, fmt.Errorf("虚谷手工修复只允许一条执行结果明确的 SQL")
		}
		candidate = u
	}
	if candidate == nil {
		return false, fmt.Errorf("请填写一条完整的虚谷对象 DDL")
	}
	ddl, err := parseXuguRepairDDL(candidate.SQL, obj.Schema)
	if err != nil {
		return false, err
	}
	if ddl.kind != kind {
		if kind == "view" {
			return false, fmt.Errorf("当前修复对象是视图，请提交 CREATE VIEW 或 CREATE OR REPLACE VIEW")
		}
		return false, fmt.Errorf("虚谷手工 DDL 必须保持原对象类型")
	}
	expected := xuguRepairDDL{kind: kind, schema: obj.Schema, name: obj.TargetName}
	switch kind {
	case "index":
		expected.tableSchema, expected.table = obj.Schema, obj.Table
	case "primary_key":
		expected.table = obj.Table
	case "foreign_key":
		if obj.ForeignKey == nil || obj.ForeignKey.TableName != obj.Table || obj.ForeignKey.ConstraintName != "" && obj.ForeignKey.ConstraintName != obj.TargetName {
			return false, fmt.Errorf("虚谷外键修复缺少与原对象匹配的关联表记录")
		}
		expected.table, expected.refSchema, expected.refTable = obj.Table, obj.Schema, obj.ForeignKey.RefTable
	case "comment":
		if obj.Comment == nil || obj.Comment.TableName != obj.Table {
			return false, fmt.Errorf("虚谷注释修复缺少与原对象匹配的表或列记录")
		}
		expected.name, expected.table, expected.column = "", obj.Table, obj.Comment.ColumnName
	}
	if !xuguRepairASCIIFoldEqual(ddl.schema, expected.schema) ||
		!xuguRepairASCIIFoldEqual(ddl.tableSchema, expected.tableSchema) ||
		!xuguRepairASCIIFoldEqual(ddl.refSchema, expected.refSchema) {
		return false, fmt.Errorf("虚谷手工 DDL 的目标对象、所属表和引用表须使用原 Schema %s", dialect.NewXugu().QuoteIdent(obj.Schema))
	}
	if !xuguRepairASCIIFoldEqual(ddl.name, expected.name) ||
		!xuguRepairASCIIFoldEqual(ddl.table, expected.table) ||
		!xuguRepairASCIIFoldEqual(ddl.refTable, expected.refTable) ||
		!xuguRepairASCIIFoldEqual(ddl.column, expected.column) {
		return false, fmt.Errorf("虚谷手工 DDL 必须保持原目标对象 %s、所属表及已记录的引用对象", obj.TargetName)
	}
	return ddl != expected, nil
}

func xuguRepairASCIIFoldEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

func xuguRepairPending(status string) bool {
	return slices.Contains([]string{"pending", "failed", "draft", "blocked", "cancelled", "rolled_back"}, status)
}

func xuguRepairHistoricalDrop(obj repair.Object, u repair.Unit) bool {
	if repairKind(obj.Kind) != "table" || !u.Destructive || u.Status != "succeeded" || u.Selected || u.ID == "" || u.OriginalSQL != u.SQL || !slices.Contains(obj.Units, u) {
		return false
	}
	tokens, err := xuguRepairTokens(u.SQL)
	if err != nil || !xuguRepairStarts(tokens, "DROP", "TABLE") {
		return false
	}
	tokens = tokens[2:]
	if xuguRepairStarts(tokens, "IF", "EXISTS") {
		tokens = tokens[2:]
	}
	schema, name, tail := xuguRepairQualifiedName(tokens, obj.Schema)
	return schema == obj.Schema && name == obj.TargetName && (len(tail) == 0 || len(tail) == 1 && xuguRepairStarts(tail, "RESTRICT"))
}

func xuguRepairTokens(sql string) ([]string, error) {
	if len(sql) > 1<<20 || !utf8.ValidString(sql) || strings.ContainsRune(sql, 0) {
		return nil, fmt.Errorf("虚谷修复 SQL 须使用有效 UTF-8 且不超过 1 MiB")
	}
	tokens, err := lexNativeSQL(sql, true)
	if err != nil {
		return nil, err
	}
	if len(tokens) > 0 && tokens[len(tokens)-1] == ";" {
		tokens = tokens[:len(tokens)-1]
	}
	if len(tokens) == 0 || slices.Contains(tokens, ";") {
		return nil, fmt.Errorf("虚谷修复每次须填写一条完整 DDL")
	}
	return tokens, nil
}

func parseXuguRepairDDL(sql, schema string) (xuguRepairDDL, error) {
	tokens, err := xuguRepairTokens(sql)
	if err != nil {
		return xuguRepairDDL{}, err
	}
	var ddl xuguRepairDDL
	switch {
	case xuguRepairStarts(tokens, "CREATE", "VIEW"), xuguRepairStarts(tokens, "CREATE", "OR", "REPLACE", "VIEW"):
		offset := 2
		if xuguRepairStarts(tokens, "CREATE", "OR") {
			offset = 4
		}
		ddl.kind = "view"
		var tail []string
		ddl.schema, ddl.name, tail = xuguRepairQualifiedName(tokens[offset:], schema)
		if ddl.name != "" && xuguViewQuery(tail) && xuguRepairReadOnlyQuery(tail) {
			return ddl, nil
		}
	case xuguRepairStarts(tokens, "CREATE", "TABLE"):
		ddl.kind = "table"
		var tail []string
		ddl.schema, ddl.name, tail = xuguRepairQualifiedName(tokens[2:], schema)
		if ddl.name != "" && xuguRepairTableColumns(tail) {
			return ddl, nil
		}
	case xuguRepairStarts(tokens, "CREATE", "INDEX"), xuguRepairStarts(tokens, "CREATE", "UNIQUE", "INDEX"):
		offset := 2
		if xuguRepairStarts(tokens, "CREATE", "UNIQUE") {
			offset = 3
		}
		ddl.kind = "index"
		var tail []string
		ddl.schema, ddl.name, tail = xuguRepairQualifiedName(tokens[offset:], schema)
		if ddl.name != "" && xuguRepairStarts(tail, "ON") {
			ddl.tableSchema, ddl.table, tail = xuguRepairQualifiedName(tail[1:], schema)
			if ddl.table != "" {
				if rest, ok := xuguRepairKeyColumns(tail, true); ok && len(rest) == 0 {
					return ddl, nil
				}
			}
		}
	case xuguRepairStarts(tokens, "ALTER", "TABLE"):
		if ddl, ok := xuguRepairConstraint(tokens[2:], schema); ok {
			return ddl, nil
		}
	case xuguRepairStarts(tokens, "COMMENT", "ON"):
		if ddl, ok := xuguRepairComment(tokens[2:], schema); ok {
			return ddl, nil
		}
	}
	return xuguRepairDDL{}, fmt.Errorf("SQL 不是受支持的虚谷对象 DDL，请使用原对象对应的一条完整语句")
}

func xuguRepairReadOnlyQuery(tokens []string) bool {
	for _, token := range tokens {
		switch strings.ToUpper(token) {
		case "INSERT", "UPDATE", "DELETE", "MERGE", "INTO", "CREATE", "DROP", "TRUNCATE", "ALTER", "CALL", "EXEC", "EXECUTE":
			return false
		}
	}
	return true
}

func xuguRepairConstraint(tokens []string, schema string) (xuguRepairDDL, bool) {
	var ddl xuguRepairDDL
	ddl.schema, ddl.table, tokens = xuguRepairQualifiedName(tokens, schema)
	if ddl.table == "" || len(tokens) < 5 || !xuguRepairStarts(tokens, "ADD", "CONSTRAINT") {
		return ddl, false
	}
	ddl.name = xuguRepairIdentifier(tokens[2])
	if ddl.name == "" {
		return ddl, false
	}
	if xuguRepairStarts(tokens[3:], "PRIMARY", "KEY") {
		ddl.kind = "primary_key"
		remaining, ok := xuguRepairKeyColumns(tokens[5:], true)
		return ddl, ok && len(remaining) == 0
	}
	if !xuguRepairStarts(tokens[3:], "FOREIGN", "KEY") {
		return ddl, false
	}
	ddl.kind = "foreign_key"
	rest, ok := xuguRepairKeyColumns(tokens[5:], false)
	if !ok || !xuguRepairStarts(rest, "REFERENCES") {
		return ddl, false
	}
	ddl.refSchema, ddl.refTable, rest = xuguRepairQualifiedName(rest[1:], schema)
	if ddl.refTable == "" {
		return ddl, false
	}
	rest, ok = xuguRepairKeyColumns(rest, false)
	return ddl, ok && xuguRepairForeignKeyActions(rest)
}

func xuguRepairForeignKeyActions(tokens []string) bool {
	seen := map[string]bool{}
	for len(tokens) > 0 {
		if len(tokens) < 3 || !xuguRepairStarts(tokens, "ON") {
			return false
		}
		action := strings.ToUpper(tokens[1])
		if action != "DELETE" && action != "UPDATE" || seen[action] {
			return false
		}
		seen[action] = true
		tokens = tokens[2:]
		switch {
		case xuguRepairStarts(tokens, "CASCADE"), xuguRepairStarts(tokens, "RESTRICT"):
			tokens = tokens[1:]
		case xuguRepairStarts(tokens, "NO", "ACTION"), xuguRepairStarts(tokens, "SET", "NULL"), xuguRepairStarts(tokens, "SET", "DEFAULT"):
			tokens = tokens[2:]
		default:
			return false
		}
	}
	return true
}

func xuguRepairComment(tokens []string, schema string) (xuguRepairDDL, bool) {
	ddl := xuguRepairDDL{kind: "comment", schema: schema}
	column := xuguRepairStarts(tokens, "COLUMN")
	if !column && !xuguRepairStarts(tokens, "TABLE") {
		return ddl, false
	}
	count := 2
	if column {
		count = 3
	}
	parts, tail := xuguRepairNameParts(tokens[1:], count)
	if column && len(parts) > 1 {
		ddl.column = parts[len(parts)-1]
		parts = parts[:len(parts)-1]
	} else if column {
		return ddl, false
	}
	if len(parts) == 0 || len(tail) != 2 || !xuguRepairStarts(tail, "IS") || !xuguRepairCommentText(tail[1]) {
		return ddl, false
	}
	ddl.table = parts[len(parts)-1]
	if len(parts) == 2 {
		ddl.schema = parts[0]
	}
	return ddl, true
}

func xuguRepairCommentText(token string) bool {
	if strings.EqualFold(token, "NULL") || strings.HasPrefix(token, "'") {
		return true
	}
	upper := strings.ToUpper(token)
	return strings.HasPrefix(upper, "Q'") || strings.HasPrefix(upper, "NQ'")
}

func xuguRepairTableColumns(tokens []string) bool {
	if len(tokens) < 3 || tokens[0] != "(" || tokens[len(tokens)-1] != ")" {
		return false
	}
	depth := 0
	for i, token := range tokens {
		switch strings.ToUpper(token) {
		case "SELECT":
			return false
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 && i != len(tokens)-1 {
				return false
			}
		}
	}
	return depth == 0
}

func xuguRepairKeyColumns(tokens []string, sortOrder bool) ([]string, bool) {
	if len(tokens) < 3 || tokens[0] != "(" {
		return nil, false
	}
	for i := 1; i+1 < len(tokens); i++ {
		if xuguRepairIdentifier(tokens[i]) == "" {
			return nil, false
		}
		i++
		if sortOrder && (xuguRepairStarts(tokens[i:], "ASC") || xuguRepairStarts(tokens[i:], "DESC")) {
			i++
		}
		if i == len(tokens) {
			return nil, false
		}
		switch tokens[i] {
		case ")":
			return tokens[i+1:], true
		case ",":
		default:
			return nil, false
		}
	}
	return nil, false
}

func xuguRepairStarts(tokens []string, expected ...string) bool {
	if len(tokens) < len(expected) {
		return false
	}
	for i, token := range expected {
		if !strings.EqualFold(tokens[i], token) {
			return false
		}
	}
	return true
}

func xuguRepairQualifiedName(tokens []string, defaultSchema string) (schema, name string, tail []string) {
	parts, tail := xuguRepairNameParts(tokens, 2)
	switch len(parts) {
	case 1:
		return defaultSchema, parts[0], tail
	case 2:
		return parts[0], parts[1], tail
	default:
		return "", "", nil
	}
}

func xuguRepairNameParts(tokens []string, limit int) ([]string, []string) {
	parts := make([]string, 0, limit)
	for len(tokens) > 0 && len(parts) < limit {
		name := xuguRepairIdentifier(tokens[0])
		if name == "" {
			break
		}
		parts = append(parts, name)
		tokens = tokens[1:]
		if len(tokens) == 0 || tokens[0] != "." {
			return parts, tokens
		}
		tokens = tokens[1:]
	}
	return nil, nil
}

func xuguRepairIdentifier(token string) string {
	if strings.HasPrefix(token, `"`) {
		name := xuguRebuildIdentifier(token)
		if xuguRepairNameValid(name) {
			return name
		}
		return ""
	}
	// Native Xugu folds bare ASCII identifiers to uppercase. Mixed-case
	// and non-ASCII catalog names should be double-quoted in edited DDL.
	for i, r := range token {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || i > 0 && (r >= '0' && r <= '9' || r == '$' || r == '#')) {
			return ""
		}
	}
	if xuguRepairNameValid(token) {
		return strings.ToUpper(token)
	}
	return ""
}

func xuguRepairNameValid(name string) bool {
	return name != "" && len(name) <= 127 && utf8.ValidString(name) && !strings.ContainsRune(name, 0)
}
