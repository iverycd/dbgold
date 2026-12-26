package diff

import (
	"crypto/sha256"
	"fmt"
	"iter"
	"slices"
	"strings"
	"unicode/utf8"
)

func (t *Table) allKeys() iter.Seq[Key] {
	return func(yield func(Key) bool) {
		for _, list := range [][]Key{t.Keys, t.Indexes} {
			for _, key := range list {
				if !yield(key) {
					return
				}
			}
		}
	}
}

func (p *planner) projectedKeyName(t *tableProjection, raw Key) string {
	if p.toMySQL && raw.Kind == "primary" {
		return "PRIMARY"
	}
	name := p.mappedName(raw.Name)
	if raw.Kind != "primary" && p.src.Product == "mysql" && p.dst.Product != "mysql" {
		return p.mysqlKeyName(t.name, name)
	}
	return name
}

func (p *planner) projectKey(t *tableProjection, raw Key) Key {
	key := raw
	key.Name = p.projectedKeyName(t, raw)
	key.Columns = mappedColumns(t, raw.Columns)
	if p.toMySQL {
		key.Unsupported = firstReason(key.Unsupported, p.mySQLKeyIssue(t, key))
	}
	if (p.dmNames && !p.dmNative || p.toMySQL) && key.Kind == "check" {
		key.Unsupported = firstReason(key.Unsupported, "跨库 CHECK 表达式需要人工核查")
	}
	if key.Kind == "foreign" {
		if raw.RefNamespace != "" && raw.RefNamespace != p.src.Namespace {
			key.Unsupported = "跨 Schema 外键需要人工指定引用范围"
			return key
		}
		key.RefNamespace = p.dst.Namespace
		key.RefTable = p.mappedName(raw.RefTable)
		if ref := p.tables[raw.RefTable]; ref != nil {
			key.RefTable = ref.name
			key.RefColumns = mappedColumns(ref, raw.RefColumns)
			if (p.dmNames || p.toMySQL) && ref.reason != "" {
				key.Unsupported = firstReason(key.Unsupported, "外键引用表需要先核查："+ref.reason)
			}
		} else if p.dmNames || p.toMySQL {
			key.Unsupported = firstReason(key.Unsupported, "未找到外键的源引用表")
		}
	}
	return key
}

func mappedColumns(t *tableProjection, columns []string) []string {
	names := make([]string, len(columns))
	for i, name := range columns {
		names[i] = t.columns[name]
	}
	return names
}

func (p *planner) mysqlKeyName(table, name string) string {
	base := name
	if p.dst.Product == "dameng" || p.indexCounts[base] > 1 {
		base = table + "_" + base
	}
	if validIdentifier(p.dst, base) {
		return base
	}
	if !utf8.ValidString(base) || p.dst.IdentifierLimit < 16 {
		return base
	}
	sum := sha256.Sum256([]byte(table + "\x00" + name))
	head := base[:min(len(base), p.dst.IdentifierLimit-13)]
	for !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	return fmt.Sprintf("%s_%x", head, sum[:6])
}

func (p *planner) keyIssue(k Key) string {
	switch {
	case k.Unsupported != "":
		return k.Unsupported
	case k.Kind != "primary" && !validIdentifier(p.dst, k.Name):
		return "目标键或索引名称不符合数据库限制"
	case len(k.Columns) == 0:
		return "键列元数据不完整"
	case k.Method != "" && !strings.EqualFold(k.Method, "btree"):
		return "只支持普通 B-tree 键和索引"
	case slices.ContainsFunc(k.PrefixLengths, func(n int) bool { return n > 0 }):
		return "前缀键或索引需人工处理"
	case (k.Kind == "unique" || k.Kind == "primary") && slices.Contains(k.Descending, true):
		return "降序约束键需要人工核对"
	}
	for _, name := range k.Columns {
		if !validIdentifier(p.dst, name) {
			return "键列无法映射"
		}
	}
	if k.Kind == "foreign" {
		if len(k.Columns) != len(k.RefColumns) || !validIdentifier(p.dst, k.RefTable) {
			return "外键引用信息不完整"
		}
		for _, name := range k.RefColumns {
			if !validIdentifier(p.dst, name) {
				return "外键引用列无法映射"
			}
		}
		for _, action := range []string{k.OnDelete, k.OnUpdate} {
			switch referentialAction(action) {
			case "NO ACTION", "RESTRICT", "CASCADE", "SET NULL", "SET DEFAULT":
			default:
				return "外键动作需要人工确认"
			}
		}
		if p.dst.Product == "dameng" && (normalizeAction("mysql", k.OnUpdate) != "NO ACTION" || normalizeAction("mysql", k.OnDelete) == "SET DEFAULT") ||
			p.dst.Product == "mysql" && (referentialAction(k.OnUpdate) == "SET DEFAULT" || referentialAction(k.OnDelete) == "SET DEFAULT") {
			return "目标库无法保留外键动作"
		}
	}
	return ""
}

func quotedColumns(product string, names []string, descending []bool) string {
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = quote(product, name)
		if i < len(descending) && descending[i] {
			parts[i] += " DESC"
		}
	}
	return strings.Join(parts, ", ")
}

func (p *planner) keyClause(k Key) (string, string) {
	if reason := p.keyIssue(k); reason != "" {
		return "", reason
	}
	product := p.dst.Product
	columns := quotedColumns(product, k.Columns, nil)
	prefix := ""
	// DM8 system constraint identifiers belong to the source catalog and
	// cannot be replayed in another schema. Let DM assign a fresh name.
	if !(p.dmNative && k.GeneratedName) && validIdentifier(p.dst, k.Name) {
		prefix = "CONSTRAINT " + quote(product, k.Name) + " "
	}
	switch k.Kind {
	case "primary":
		// Primary names are engine-generated in MySQL. A cross-engine key
		// uses the target's primary-key convention.
		if p.src.Product == "mysql" || product == "mysql" {
			prefix = ""
		}
		return prefix + "PRIMARY KEY (" + columns + ")", ""
	case "unique":
		return prefix + "UNIQUE (" + columns + ")", ""
	case "foreign":
		out := prefix + "FOREIGN KEY (" + columns + ") REFERENCES " +
			p.qualified(k.RefTable) + " (" + quotedColumns(product, k.RefColumns, nil) + ")"
		if action := normalizeAction(product, k.OnDelete); action != "NO ACTION" {
			out += " ON DELETE " + action
		}
		if action := normalizeAction(product, k.OnUpdate); action != "NO ACTION" {
			out += " ON UPDATE " + action
		}
		return out, ""
	default:
		return "", "当前键类型需要人工处理"
	}
}

func referentialAction(action string) string {
	action = strings.ToUpper(strings.TrimSpace(action))
	if action == "" {
		return "NO ACTION"
	}
	return action
}

func normalizeAction(product, action string) string {
	action = referentialAction(action)
	if (product == "mysql" || product == "dameng") && action == "RESTRICT" {
		return "NO ACTION"
	}
	return action
}

func (p *planner) keyDifferences(a, b Key) []string {
	sameColumn := func(a, b string) bool { return p.columnKey(a) == p.columnKey(b) }
	var fields []string
	if p.dmNative && (a.GeneratedName != b.GeneratedName || !a.GeneratedName && p.matchName(a.Name) != p.matchName(b.Name)) {
		fields = append(fields, "name")
	}
	if !slices.EqualFunc(a.Columns, b.Columns, sameColumn) {
		fields = append(fields, "columns")
	}
	if !slices.EqualFunc(a.RefColumns, b.RefColumns, sameColumn) {
		fields = append(fields, "ref_columns")
	}
	if p.tableKey(a.RefTable) != p.tableKey(b.RefTable) {
		fields = append(fields, "ref_table")
	}
	if a.Kind == "foreign" && a.RefNamespace != b.RefNamespace {
		fields = append(fields, "ref_namespace")
	}
	if normalizeAction(p.dst.Product, a.OnDelete) != normalizeAction(p.dst.Product, b.OnDelete) {
		fields = append(fields, "on_delete")
	}
	if normalizeAction(p.dst.Product, a.OnUpdate) != normalizeAction(p.dst.Product, b.OnUpdate) {
		fields = append(fields, "on_update")
	}
	if !strings.EqualFold(firstReason(a.Method, "btree"), firstReason(b.Method, "btree")) {
		fields = append(fields, "method")
	}
	var descending, prefix bool
	for i := range min(len(a.Columns), len(b.Columns)) {
		aDesc := i < len(a.Descending) && a.Descending[i]
		bDesc := i < len(b.Descending) && b.Descending[i]
		aPrefix, bPrefix := 0, 0
		if i < len(a.PrefixLengths) {
			aPrefix = a.PrefixLengths[i]
		}
		if i < len(b.PrefixLengths) {
			bPrefix = b.PrefixLengths[i]
		}
		descending = descending || aDesc != bDesc
		prefix = prefix || aPrefix != bPrefix
	}
	if descending {
		fields = append(fields, "descending")
	}
	if prefix {
		fields = append(fields, "prefix_lengths")
	}
	return fields
}

func (p *planner) sameKey(a, b Key) bool {
	return a.Kind == b.Kind && a.Unsupported == "" && b.Unsupported == "" && len(p.keyDifferences(a, b)) == 0
}

func (p *planner) keyNameMatches(a, b Key) bool {
	if a.Kind == "primary" && b.Kind == "primary" {
		return true
	}
	if p.dmNames {
		return a.Name != "" && p.matchName(a.Name) == p.matchName(b.Name)
	}
	return a.Name != "" && p.columnKey(a.Name) == p.columnKey(b.Name)
}

func (p *planner) hasKeyNameCollision(table *Table) bool {
	if table == nil {
		return false
	}
	seen := make(map[string]bool)
	for _, keys := range [][]Key{table.Keys, table.Indexes} {
		for _, k := range keys {
			if k.Name == "" {
				continue
			}
			name := p.creationKey(k.Name)
			if p.toMySQL {
				if k.Kind == "primary" || k.Kind == "check" {
					continue // Neither source name is used to create an index.
				}
				// An FK and its supporting index may have the same name.
				name = "index:" + strings.ToLower(k.Name)
				if k.Kind == "foreign" {
					name = foreignScope(k.Name)
				}
			}
			if seen[name] {
				return true
			}
			seen[name] = true
		}
	}
	return false
}

func (p *planner) compareKeys(t *tableProjection, available map[string]columnAvailability) {
	var actual, expected []Key
	if t.target != nil {
		actual = append(slices.Clone(t.target.Keys), t.target.Indexes...)
	}
	projected := t.source != nil && len(t.source.Columns) == len(t.definitions)
	if t.source != nil {
		expected = append(slices.Clone(t.source.Keys), t.source.Indexes...)
	}
	consumed := make([]bool, len(actual))
	var sameForeign []bool
	if p.toMySQL {
		sameForeign = make([]bool, len(actual))
	}
	// Match exact identifiers first, so an equivalent renamed key cannot hide
	// a same-name key whose definition changed.
	found := make([]int, len(expected))
	for i := range found {
		found[i] = -1
	}
	mapped := make([]Key, len(expected))
	for i, raw := range expected {
		mapped[i] = raw
		if projected {
			mapped[i] = p.projectKey(t, raw)
		}
		if p.dmNative && raw.GeneratedName && projected && t.reason == "" && raw.Kind != "primary" {
			continue // Independent servers may assign the same IDs in a different order.
		}
		for j, current := range actual {
			if !consumed[j] && current.Kind == raw.Kind && p.keyNameMatches(mapped[i], current) {
				found[i], consumed[j] = j, true
				break
			}
		}
	}
	if projected && t.reason == "" && (p.src.Product != p.dst.Product || p.dmNative) {
		for i, wanted := range mapped {
			if found[i] >= 0 {
				continue
			}
			for j, current := range actual {
				if !consumed[j] && (!p.dmNative || wanted.GeneratedName && current.GeneratedName) && p.sameKey(wanted, current) {
					found[i], consumed[j] = j, true
					break
				}
			}
		}
	}
	if p.dmNative {
		// After matching system-named constraints by definition, align any
		// remaining same-name conflicts for review rather than duplicating IDs.
		for i, wanted := range mapped {
			if found[i] >= 0 || !wanted.GeneratedName {
				continue
			}
			for j, current := range actual {
				if !consumed[j] && current.Kind == wanted.Kind && p.keyNameMatches(wanted, current) {
					found[i], consumed[j] = j, true
					break
				}
			}
		}
	}

	for i, raw := range expected {
		key := mapped[i]
		view := ComparisonRow[KeyView]{Kind: key.Kind, Source: displayKey(raw), Status: comparisonSame}
		if projected {
			view.Expected = displayKey(key)
			if p.dmNative && key.GeneratedName {
				view.Expected.Name = "由达梦分配"
			}
		}
		match := found[i]
		if match >= 0 {
			view.Target = displayKey(actual[match])
		}
		if !t.canPlanObjects() {
			view.Status = t.view.Status
		} else if t.target == nil && (key.Kind == "primary" || key.Kind == "unique") {
			view.Status = comparisonMissing // Included in CREATE TABLE.
			view.ChangeIDs = []string{t.createID}
		} else {
			row := Change{Table: t.name, Object: firstReason(key.Name, raw.Name), Kind: key.Kind, Source: raw, Expected: key, Order: 30}
			if key.Kind == "foreign" {
				row.Order = 50
			}
			if match >= 0 {
				current := actual[match]
				view.ChangedFields = p.keyDifferences(key, current)
				view.Reason = firstReason(key.Unsupported, current.Unsupported)
				if view.Reason != "" {
					view.Status = comparisonReview
					// CHECK expressions remain manual. Compare only visible text
					// in the same dialect, never infer semantic equivalence.
					if key.Kind == "check" && p.src.Product == p.dst.Product &&
						key.Definition != "" && current.Definition != "" && key.Definition != current.Definition {
						view.ChangedFields = append(view.ChangedFields, "definition")
					}
					t.review(view.Reason)
				} else if len(view.ChangedFields) > 0 {
					view.Status = comparisonDifferent
				} else if p.toMySQL && key.Kind == "foreign" {
					sameForeign[match] = true
				}
				row.Target = current
				row.Reason = firstReason(view.Reason, "同名键或索引的定义不同")
			} else {
				p.planMissingKey(t, &row, key, available)
				view.Status, view.Reason = comparisonMissing, row.Reason
				if (p.dmNames || p.toMySQL) && key.Unsupported != "" {
					view.Status = comparisonReview
					t.review(view.Reason)
				}
			}
			if view.Status != comparisonSame {
				view.ChangeIDs = []string{p.add(row)}
			}
		}
		t.view.Keys = append(t.view.Keys, view)
	}
	for i, key := range actual {
		if consumed[i] {
			continue
		}
		view := ComparisonRow[KeyView]{Kind: key.Kind, Status: t.view.Status, Target: displayKey(key)}
		if p.toMySQL && t.canPlanObjects() && supportingForeignIndex(key, actual, sameForeign) {
			view.Status = comparisonSame
			view.Reason = "与已匹配外键同名且列一致的支持索引"
		} else if t.canPlanObjects() {
			id := p.add(Change{Table: t.name, Object: key.Name, Kind: key.Kind, Target: key, Reason: "键或索引仅存在于目标库"})
			view.Status, view.ChangeIDs = comparisonExtra, []string{id}
		}
		t.view.Keys = append(t.view.Keys, view)
	}
}

func (p *planner) planMissingKey(t *tableProjection, row *Change, key Key, available map[string]columnAvailability) {
	if row.Reason = p.keyIssue(key); row.Reason != "" {
		return
	}
	if key.Kind != "index" && t.target != nil {
		row.Reason = "已有表的键约束需人工处理"
		return
	}
	for _, col := range key.Columns {
		availability := available[col]
		if !availability.eligible {
			row.Reason = "索引或键依赖列的定义需要先处理"
			return
		}
		if availability.id != "" {
			row.DependsOn = append(row.DependsOn, availability.id)
		}
	}
	if key.Kind == "index" {
		scopeKey := p.creationKey(key.Name)
		if p.dst.Product == "mysql" {
			scopeKey = p.indexScope(t.name, key.Name)
		}
		if p.reserved[scopeKey] {
			row.Reason = "目标索引名称已被占用"
			return
		}
		p.reserved[scopeKey] = true
		index := quote(p.dst.Product, key.Name)
		if p.dst.Product == "dameng" {
			index = p.qualified(key.Name)
		}
		row.SQL = []string{"CREATE INDEX " + index + " ON " + p.qualified(t.name) +
			" (" + quotedColumns(p.dst.Product, key.Columns, key.Descending) + ")"}
		return
	}
	if key.Kind == "foreign" {
		if p.dst.Product == "mysql" && p.reserved[foreignScope(key.Name)] {
			row.Reason = "目标外键名称已被占用"
			return
		}
		ref := p.refTable(key.RefTable)
		if ref == nil || ref.reason != "" {
			row.Reason = "未能确认外键的引用表定义"
			return
		}
		if ref.target == nil && ref.createID == "" {
			row.Reason = "需先选择并创建外键的引用表"
			return
		}
		if !p.referenceKeyExists(ref, key.RefColumns) {
			row.Reason = "目标引用列缺少兼容的主键或唯一约束"
			return
		}
		if (p.dmNames || p.toMySQL) && !p.compatibleReferenceColumns(t, ref, key) {
			row.Reason = "外键引用列的类型或定义需要先核查"
			return
		}
		if ref.createID != "" {
			row.DependsOn = append(row.DependsOn, ref.createID)
		}
		clause, reason := p.keyClause(key)
		if reason != "" {
			row.Reason = reason
			return
		}
		if p.dst.Product == "dameng" && !(p.dmNative && key.GeneratedName) {
			name := p.creationKey(key.Name)
			if p.reserved[name] {
				row.Reason = "目标外键名称已被占用"
				return
			}
			p.reserved[name] = true
		}
		row.SQL = []string{"ALTER TABLE " + p.qualified(t.name) + " ADD " + clause}
		if p.dst.Product == "mysql" {
			p.reserved[foreignScope(key.Name)] = true
		}
	}
}

// A parent may be outside the requested scope. Check the actual referenced
// columns rather than relying on a comparison row or a matching key name.
func (p *planner) compatibleReferenceColumns(child, ref *tableProjection, key Key) bool {
	for i, name := range key.RefColumns {
		parent, ok := ref.projectedDefinition(name)
		if !ok || ref.target == nil && parent.reason != "" {
			return false
		}
		if ref.target != nil {
			j := slices.IndexFunc(ref.target.Columns, func(c Column) bool { return c.Name == name })
			if j < 0 {
				return false
			}
			expected, actual, issue := p.normalizedColumns(parent, ref.target.Columns[j])
			if issue != "" || expected.reason != "" || canonicalType(p.dst.Product, expected.definition.Type) != canonicalType(p.dst.Product, actual.Type) {
				return false
			}
			parent.definition = actual
		}
		if p.toMySQL {
			col, found := child.projectedDefinition(key.Columns[i])
			a, b := col.definition, parent.definition
			if !found || col.reason != "" || canonicalType("mysql", a.Type) != canonicalType("mysql", b.Type) ||
				a.Charset != b.Charset || a.Collation != b.Collation ||
				!a.Nullable && (referentialAction(key.OnDelete) == "SET NULL" || referentialAction(key.OnUpdate) == "SET NULL") {
				return false
			}
		}
	}
	return true
}

func (t *tableProjection) projectedDefinition(name string) (projectedColumn, bool) {
	for _, col := range t.definitions {
		if col.definition.Name == name {
			return col, true
		}
	}
	return projectedColumn{}, false
}

func (p *planner) indexScope(table, index string) string {
	return "index\x00" + p.tableKey(table) + "\x00" + strings.ToLower(index)
}

func foreignScope(name string) string { return "foreign\x00" + strings.ToLower(name) }

func (p *planner) refTable(name string) *tableProjection {
	// Reuse the preflight lookup instead of scanning every source table per FK.
	if table := p.byTarget[p.sourceNameKey(name)]; table != nil && table.name == name {
		return table
	}
	return nil
}

func (p *planner) referenceKeyExists(ref *tableProjection, columns []string) bool {
	keys := ref.source.Keys
	if ref.target != nil {
		keys = ref.target.Keys
	}
	for _, key := range keys {
		if ref.target == nil {
			key = p.projectKey(ref, key)
		}
		if (key.Kind == "primary" || key.Kind == "unique") && p.keyIssue(key) == "" &&
			slices.EqualFunc(key.Columns, columns, func(a, b string) bool { return p.columnKey(a) == p.columnKey(b) }) {
			return true
		}
	}
	return false
}
