package diff

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"dbgold/datamigrate/damengnames"
	"dbgold/datamigrate/source"
)

type tableProjection struct {
	source      *Table
	name        string
	target      *Table
	missing     bool
	columns     map[string]string
	definitions []projectedColumn
	reason      string
	createID    string
	view        TableComparison
}

type planner struct {
	src, dst         Catalog
	options          Options
	dmNames          bool // Dameng ↔ PG family or Dameng ↔ Dameng
	dmNative         bool
	toMySQL          bool
	dmInsensitive    bool
	tables           map[string]*tableProjection
	byTarget         map[string]*tableProjection
	ambiguousTargets map[string]bool
	indexCounts      map[string]int
	reserved         map[string]bool
	changes          []Change
}

func Build(src, dst Catalog, options Options) []Change {
	changes, _ := BuildComparison(src, dst, options)
	return changes
}

// BuildComparison produces the DDL plan and its aligned display data in one pass.
func BuildComparison(src, dst Catalog, options Options) ([]Change, []TableComparison) {
	changes, tables, _ := BuildComparisonContext(context.Background(), src, dst, options, nil)
	return changes, tables
}

func newPlanner(src, dst Catalog, options Options) *planner {
	dmNative := src.Product == "dameng" && dst.Product == "dameng"
	dmNames := dmNative || IsDamengPGPair(src.Product, dst.Product)
	return &planner{
		src: src, dst: dst, options: options,
		dmNames:          dmNames,
		dmNative:         dmNative,
		toMySQL:          IsCrossMySQLTarget(src.Product, dst.Product),
		dmInsensitive:    dmNames && dst.hasDamengSetting("CASE_SENSITIVE=0"),
		tables:           map[string]*tableProjection{},
		ambiguousTargets: map[string]bool{},
		indexCounts:      map[string]int{},
		reserved:         map[string]bool{},
		changes:          []Change{},
	}
}

// BuildComparisonContext allows long previews to stop between tables. Only
// return a plan after all rows and dependencies have been calculated.
func BuildComparisonContext(ctx context.Context, src, dst Catalog, options Options, progress func(done, total int)) ([]Change, []TableComparison, error) {
	p := newPlanner(src, dst, options)
	if err := p.preflight(ctx); err != nil {
		return nil, nil, err
	}
	selected, extras, requested := p.selection()
	views := make([]TableComparison, 0, len(selected)+len(extras))
	total := len(selected) + len(extras)
	for _, name := range requested {
		if name != "" {
			total++
		}
	}
	report := func() {
		if progress != nil && (len(views)%32 == 0 || len(views) == total) {
			progress(len(views), total)
		}
	}
	report()
	for _, t := range selected {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		t.initComparison()
		if t.target == nil && t.reason == "" {
			p.prepareCreate(t)
		}
	}
	for _, t := range selected {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		p.compareTable(t)
		views = append(views, t.view)
		report()
	}
	for _, name := range extras {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		t := &tableProjection{name: name, target: dst.Tables[name]}
		if p.ambiguousTargets[p.tableKey(name)] {
			t.reason = ambiguousTargetTables
		}
		t.initComparison()
		p.compareTable(t)
		views = append(views, t.view)
		report()
	}
	for _, key := range sortedNames(requested) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if name := requested[key]; name != "" {
			t := &tableProjection{name: name, reason: "两端目录均未找到所选表"}
			t.initComparison()
			id := p.add(Change{Table: name, Kind: "table_unsupported", Reason: t.reason})
			t.view.ChangeIDs = []string{id}
			views = append(views, t.view)
			report()
		}
	}
	slices.SortStableFunc(p.changes, func(a, b Change) int {
		if a.Order != b.Order {
			return a.Order - b.Order
		}
		return strings.Compare(changeKey(a), changeKey(b))
	})
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return p.changes, views, nil
}

// selection is shared by the inventory pass and the final DDL planner.
// A target spelling may select a source table even when the source spelling differs.
func (p *planner) selection() ([]*tableProjection, []string, map[string]string) {
	matched := map[string]bool{}
	// Keep the user's spelling when reporting a missing selection. Both
	// source and target spellings can identify the same projected table.
	requested := map[string]string{}
	for _, name := range p.options.Tables {
		requested[p.matchName(name)] = name
	}
	selectedName := func(name string) bool {
		if len(p.options.Tables) == 0 {
			return true
		}
		key := p.matchName(name)
		_, ok := requested[key]
		if ok {
			requested[key] = ""
		}
		return ok
	}
	var selected []*tableProjection
	for _, name := range sortedNames(p.tables) {
		t := p.tables[name]
		if t.target != nil {
			matched[t.target.Name] = true
		}
		selectedSource, selectedTarget := selectedName(name), selectedName(t.name)
		if !selectedSource && !selectedTarget {
			continue
		}
		selected = append(selected, t)
		if p.dmNames && t.target == nil && t.reason == "" {
			// Reserve selected tables before any CREATE plans reserve index
			// names. Unselected source objects do not occupy the target.
			p.reserved[p.creationKey(t.name)] = true
		}
	}
	var extras []string
	for _, name := range sortedNames(p.dst.Tables) {
		if matched[name] {
			continue
		}
		if !selectedName(name) {
			continue
		}
		extras = append(extras, name)
	}
	return selected, extras, requested
}

func sortedNames[V any](values map[string]V) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func changeKey(c Change) string { return c.Table + "\x00" + c.Kind + "\x00" + c.Object }

func changeID(table, kind, object string) string {
	sum := sha256.Sum256([]byte(changeKey(Change{Table: table, Kind: kind, Object: object})))
	return fmt.Sprintf("%x", sum[:16])
}

func (p *planner) add(c Change) string {
	c.ID = changeID(c.Table, c.Kind, c.Object)
	c.Status = Manual
	if c.Reason == "" && len(c.SQL) != 0 {
		c.Status = Applicable
	}
	c.DependsOn = slices.Compact(c.DependsOn)
	p.changes = append(p.changes, c)
	return c.ID
}

func (p *planner) mappedName(name string) string {
	switch {
	case p.dmNative || p.dmNames && p.options.PreserveCase:
		return name
	case p.dst.Product == "dameng":
		return strings.ToUpper(name)
	case p.options.PreserveCase:
		return name
	case p.dmNames || p.toMySQL || p.src.Product == "mysql" && source.IsPGFamily(p.dst.Product):
		return strings.ToLower(name)
	}
	return name
}

// For sources targeting MySQL, a selection may use either the exact source
// name or the mapped target name. Never fold two selected source names here.
func (p *planner) matchName(name string) string {
	if p.dmNative && p.dmInsensitive {
		return strings.ToUpper(name)
	}
	if p.dmNames {
		return p.mappedName(name)
	}
	return name
}

func (p *planner) tableKey(value string) string {
	if p.dst.Product == "mysql" && p.dst.CaseMode != 0 {
		return strings.ToLower(value)
	}
	return p.matchName(value)
}

// Strict matching does not change the identifier rules of a case-insensitive
// Dameng instance. Keep its physical name reservations separate from matching.
func (p *planner) creationKey(name string) string {
	if p.dmInsensitive {
		return strings.ToUpper(name)
	}
	return p.matchName(name)
}

func (p *planner) columnKey(value string) string {
	if p.dmNative && p.dmInsensitive {
		return strings.ToUpper(value)
	}
	if p.dst.Product == "mysql" {
		return strings.ToLower(value)
	}
	return value
}

const ambiguousTargetTables = "多个目标表仅大小写不同，请严格区分大小写后重新比对"

func (p *planner) preflight(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if n := p.src.Names; n != nil {
		for name, count := range n.IndexCounts {
			p.indexCounts[name] = count
		}
	}
	if n := p.dst.Names; n != nil {
		for name := range n.Reserved {
			p.reserved[name] = true
		}
	}
	targetTables := map[string]*Table{}
	targetFolded := map[string]string{}
	for _, name := range sortedNames(p.dst.Tables) {
		key := p.tableKey(name)
		if _, found := targetTables[key]; p.dmNames && found {
			// Never select one of several matches, even an exact match.
			p.ambiguousTargets[key] = true
			targetTables[key] = nil
		} else {
			targetTables[key] = p.dst.Tables[name]
		}
	}
	reserve := func(name string) {
		p.reserved[p.tableKey(name)] = true
		if p.dmInsensitive {
			p.reserved[p.creationKey(name)] = true
		}
		folded := strings.ToLower(name)
		if prior, ok := targetFolded[folded]; p.toMySQL && !p.options.PreserveCase && ok && prior != name {
			// A scoped read can have just one detailed table and multiple
			// spellings in Occupied. Treat them as ambiguous in both scopes.
			p.ambiguousTargets[p.tableKey(folded)] = true
		}
		targetFolded[folded] = name
	}
	for name := range p.dst.Occupied {
		reserve(name)
	}
	for name := range p.dst.Tables {
		reserve(name)
		table := p.dst.Tables[name]
		for index := range table.allKeys() {
			if p.dst.Product == "mysql" && index.Kind != "foreign" && index.Kind != "check" {
				p.reserved[p.indexScope(name, index.Name)] = true
			}
			if p.dst.Product == "dameng" || p.dmNames && index.Kind != "foreign" && index.Kind != "check" {
				p.reserved[p.creationKey(index.Name)] = true
			}
			if index.Kind == "foreign" && p.dst.Product == "mysql" {
				p.reserved[foreignScope(index.Name)] = true
			}
		}
	}
	p.byTarget = make(map[string]*tableProjection, len(p.src.Tables))
	for _, name := range sortedNames(p.src.Tables) {
		if err := ctx.Err(); err != nil {
			return err
		}
		table := p.src.Tables[name]
		mapped := p.mappedName(name)
		if p.dst.Product == "mysql" && p.dst.CaseMode == 1 {
			mapped = strings.ToLower(mapped)
		}
		key := p.tableKey(mapped)
		t := &tableProjection{source: table, name: mapped, target: targetTables[key]}
		p.tables[name] = t
		if p.ambiguousTargets[key] {
			t.reason, t.target = ambiguousTargetTables, nil
		} else if t.target != nil {
			t.name = t.target.Name
			if t.target.Unsupported != "" {
				t.reason = t.target.Unsupported
			}
		} else if p.reserved[key] || targetFolded[strings.ToLower(mapped)] != "" {
			t.reason = "目标名称已被占用或存在大小写冲突"
		}
		if !validIdentifier(p.dst, t.name) || p.toMySQL && strings.ContainsAny(t.name, "./\\") {
			t.reason = "目标表名不符合数据库限制"
		}
		if p.dmNames {
			key = p.creationKey(mapped)
		}
		if prior := p.byTarget[key]; prior != nil {
			t.reason = "多个源表映射到同一目标名称"
			prior.reason = t.reason
			prior.missing = false
		}
		if p.src.Names != nil && p.src.Names.Collisions[key] {
			t.reason = "多个源表映射到同一目标名称"
		}
		p.byTarget[key] = t
		// Record table name resolution before checking whether its definition
		// can be created. A blocked CREATE does not make the match ambiguous.
		if t.reason == "" {
			t.missing = t.target == nil
			t.reason = table.Unsupported
		}
		p.projectColumns(t)
		if p.toMySQL && p.hasKeyNameCollision(t.source) {
			t.reason = "多个源键或索引映射到同一 MySQL 名称"
		}
		if p.dmNames {
			if p.hasKeyNameCollision(t.source) || p.hasKeyNameCollision(t.target) {
				t.reason = "多个键或索引映射到同一目标名称"
			}
			continue
		}
		for index := range table.allKeys() {
			p.indexCounts[p.mappedName(index.Name)]++
		}
	}
	if !p.dmNames {
		if n := p.src.Names; n != nil {
			for name := range n.Reserved {
				p.reserved[name] = true
			}
		}
		for name := range p.byTarget {
			p.reserved[name] = true
		}
	}
	return ctx.Err()
}

func (p *planner) projectColumns(t *tableProjection) {
	// Resolve to the stored spelling once. Keys, comments, comparisons and
	// all subsequent DDL use that exact identifier, not the folded key.
	var targetNames map[string]string
	lookup := p.matchName
	if p.dst.Product == "mysql" {
		lookup = p.columnKey
	}
	if t.target != nil && (p.dst.Product == "mysql" || p.dmNames && (!p.options.PreserveCase || p.dmNative)) {
		targetNames = make(map[string]string, len(t.target.Columns))
		for _, col := range t.target.Columns {
			key := lookup(col.Name)
			if _, found := targetNames[key]; found {
				t.reason = "多个目标列仅大小写不同，请严格区分大小写后重新比对"
				return
			}
			targetNames[key] = col.Name
		}
	}
	names := make([]string, 0, len(t.source.Columns))
	for _, c := range t.source.Columns {
		name := p.mappedName(c.Name)
		if actual, found := targetNames[lookup(name)]; found {
			name = actual
		}
		names = append(names, name)
	}
	if p.dst.Product == "dameng" && !p.dmNames {
		var err error
		names, err = damengnames.Plan(names)
		if err != nil {
			t.reason = err.Error()
			return
		}
	}
	seen := map[string]bool{}
	t.columns = map[string]string{}
	target := p.dst
	if p.toMySQL && t.target != nil {
		target.MySQLExisting = true
		target.MySQLCharset, target.MySQLCollation = t.target.Charset, t.target.Collation
	}
	for i, c := range t.source.Columns {
		name := names[i]
		key := p.columnKey(name)
		if p.dmNames {
			key = p.creationKey(name)
		}
		if seen[key] {
			t.reason = "多个源列映射到同一目标名称"
			return
		}
		seen[key] = true
		t.columns[c.Name] = name
		projected := projectColumn(c, name, p.src, target, p.options)
		if p.dmNames && !p.dmNative && p.dst.Product == "dameng" && damengnames.Forbidden(name) {
			// Silently renaming a reserved column could match an unrelated
			// existing column or make a subsequent strict comparison fail.
			projected.reason = "达梦保留列名需要人工指定替代名称"
		}
		t.definitions = append(t.definitions, projected)
	}
}

func (p *planner) compareTable(t *tableProjection) {
	start := len(p.changes)
	if t.source == nil {
		p.add(Change{Table: t.name, Kind: "table_extra", Target: t.target, Reason: firstReason(t.reason, "表仅存在于目标库")})
	} else if t.reason != "" {
		kind := "table_unsupported"
		if t.target == nil && !p.ambiguousTargets[p.tableKey(t.name)] {
			kind = "table_missing"
		}
		object := ""
		if t.source.Name != t.name {
			object = t.source.Name
		}
		p.add(Change{Table: t.name, Object: object, Kind: kind, Source: t.source, Target: optionalTable(t.target), Reason: t.reason})
	}
	p.compareProperties(t)
	available := p.compareColumns(t)
	p.compareKeys(t, available)
	if t.canPlanObjects() {
		p.compareComments(t, available)
	}
	for _, change := range p.changes[start:] {
		t.view.ChangeIDs = append(t.view.ChangeIDs, change.ID)
	}
	if len(t.view.ChangeIDs) > 0 && t.view.Status == comparisonSame {
		t.view.Status = comparisonDifferent
	}
}

func tableOptions(t *Table) map[string]string {
	return map[string]string{"engine": t.Engine, "charset": t.Charset, "collation": t.Collation}
}

func optionalTable(t *Table) any {
	if t == nil {
		return nil
	}
	return t
}

func (p *planner) prepareCreate(t *tableProjection) {
	c := Change{Table: t.name, Kind: "table_missing", Source: t.source, Order: 10}
	definitions := make([]columnDefinition, 0, len(t.definitions))
	for _, col := range t.definitions {
		definitions = append(definitions, col.definition)
	}
	keys := make([]Key, 0)
	var reserved []string
	items := make([]string, 0, len(t.definitions)+len(t.source.Keys))
	for _, col := range t.definitions {
		items = append(items, col.body)
		if c.Reason == "" && col.reason != "" {
			c.Reason = col.definition.Name + "：" + col.reason
		}
	}
	for _, raw := range t.source.Keys {
		if raw.Kind == "foreign" {
			continue
		}
		key := p.projectKey(t, raw)
		keys = append(keys, key)
		clause, reason := p.keyClause(key)
		if reason == "" {
			reason = key.Unsupported
		}
		if reason == "" && p.dst.Product != "mysql" && !(p.dmNative && key.GeneratedName) &&
			(key.Kind == "unique" || key.Kind == "primary" && p.src.Product != "mysql" && key.Name != "") {
			scope := p.creationKey(key.Name)
			if p.reserved[scope] || slices.Contains(reserved, scope) {
				reason = "键的索引名称已被其他对象占用"
			} else {
				reserved = append(reserved, scope)
			}
		}
		if reason != "" && c.Reason == "" {
			c.Reason = key.Name + "：" + reason
		}
		if reason == "" {
			items = append(items, clause)
		}
	}
	c.Expected = struct {
		Name    string             `json:"name"`
		Columns []columnDefinition `json:"columns"`
		Keys    []Key              `json:"keys"`
	}{t.name, definitions, keys}
	if len(t.definitions) == 0 {
		c.Reason = "表的列定义不可见"
	}
	if p.dst.Product == "gaussdb" && strings.Contains(strings.ToLower(p.dst.Mode), "distribut") {
		c.Reason = "分布式目标需要单独确认分布键和约束"
	}
	suffix := ""
	if p.dst.Product == "mysql" {
		if p.toMySQL {
			suffix = " ENGINE=InnoDB"
			if p.src.Product == "dameng" {
				suffix += " DEFAULT CHARSET=utf8mb4"
			} else {
				suffix += " ROW_FORMAT=DYNAMIC"
			}
		} else if !sqlWord.MatchString(t.source.Engine) || !sqlWord.MatchString(t.source.Charset) || !sqlWord.MatchString(t.source.Collation) {
			c.Reason = "缺少可验证的 MySQL 表引擎或字符集定义"
		} else {
			suffix = " ENGINE=" + t.source.Engine + " DEFAULT CHARACTER SET " + t.source.Charset + " COLLATE " + t.source.Collation
		}
		if t.source.Comment != "" {
			if reason := commentIssue(t.source.Comment, 2048); reason != "" {
				c.Reason = reason
			}
			suffix += " COMMENT=" + sqlString(t.source.Comment)
		}
	}
	if c.Reason == "" {
		c.SQL = []string{"CREATE TABLE " + p.qualified(t.name) + " (\n  " + strings.Join(items, ",\n  ") + "\n)" + suffix}
		for _, name := range reserved {
			p.reserved[name] = true
		}
	}
	id := p.add(c)
	t.view.ChangeIDs = []string{id}
	t.view.Reason = c.Reason
	if c.Reason == "" {
		t.createID = id
	} else if p.dmNames || p.toMySQL {
		t.view.Status = comparisonReview
	}
}

type columnAvailability struct {
	id       string
	eligible bool
}

func (p *planner) displayColumn(c Column) columnDefinition {
	if p.dmNative {
		return displayDamengNativeColumn(c)
	}
	return displayColumn(c)
}

// Use identical normalization for visible comparisons and for FK parents
// that were read as dependencies of a selected table.
func (p *planner) normalizedColumns(expected projectedColumn, current Column) (projectedColumn, columnDefinition, string) {
	switch {
	case p.dmNative:
		return compareDamengNativeColumn(expected, current, p.dst)
	case p.dmNames:
		return compareDamengPGColumn(expected, current, p.dst)
	case p.toMySQL:
		return compareToMySQLColumn(expected, current)
	default:
		return expected, displayColumn(current), current.Unsupported
	}
}

func (p *planner) compareColumns(t *tableProjection) map[string]columnAvailability {
	existing := map[string]Column{}
	folded := map[string]bool{}
	available := map[string]columnAvailability{}
	var source, target []Column
	if t.source != nil {
		source = t.source.Columns
	}
	if t.target != nil {
		target = t.target.Columns
		for _, col := range target {
			existing[p.columnKey(col.Name)] = col
			folded[strings.ToLower(col.Name)] = true
		}
	}
	t.view.Columns = make([]ComparisonRow[ColumnView], 0, max(len(source), len(target)))
	for i, src := range source {
		name := src.Name
		col := ComparisonRow[ColumnView]{Kind: "column", Status: comparisonSame, Source: &ColumnView{p.displayColumn(src), src.Comment}}
		// A name collision may prevent constructing the full projection. In
		// that case align only by raw name and make no claims about equivalence.
		if len(t.definitions) == len(source) {
			expected := t.definitions[i].definition
			name = expected.Name
			col.Expected = &ColumnView{expected, src.Comment}
		}
		key := p.columnKey(name)
		current, exists := existing[key]
		if exists {
			delete(existing, key)
			col.Target = &ColumnView{p.displayColumn(current), current.Comment}
		}
		switch {
		case !t.canPlanObjects():
			col.Status = t.view.Status
			col.Reason = firstReason(src.Unsupported, current.Unsupported)
			if (p.dmNames || p.toMySQL) && col.Expected != nil {
				col.Reason = firstReason(col.Reason, t.definitions[i].reason)
			}
		case t.target == nil:
			col.Status = comparisonMissing
			col.ChangeIDs = []string{t.createID}
			available[name] = columnAvailability{t.createID, true}
		case !exists:
			expected := t.definitions[i]
			row := Change{Table: t.name, Object: name, Kind: "column_missing", Source: col.Source.columnDefinition,
				Expected: expected.definition, Order: 20, Reason: expected.reason}
			col.Status = comparisonMissing
			switch {
			case folded[strings.ToLower(name)]:
				row.Reason = "目标存在仅大小写不同的列"
				col.Status = comparisonReview
				t.review(row.Reason)
			case row.Reason != "":
				if p.dmNames || p.toMySQL {
					col.Status = comparisonReview
					t.review(row.Reason)
				}
			case !expected.definition.Nullable || expected.definition.Default != nil || expected.definition.Identity != "":
				row.Reason = "已有表只支持新增可空、无默认值的普通列"
			default:
				row.SQL = []string{"ALTER TABLE " + p.qualified(t.name) + " ADD COLUMN " + expected.body}
			}
			id := p.add(row)
			col.ChangeIDs, col.Reason = []string{id}, row.Reason
			available[name] = columnAvailability{id, row.Reason == ""}
		default:
			expected, actual, issue := p.normalizedColumns(t.definitions[i], current)
			current.Unsupported = issue
			col.Expected.columnDefinition = expected.definition
			fields := columnDifferences(p.dst.Product, expected.definition, actual, p.src.Product == "mysql")
			available[name] = columnAvailability{eligible: len(fields) == 0 && expected.reason == "" && current.Unsupported == ""}
			if len(fields) != 0 || src.Unsupported != "" || current.Unsupported != "" || (p.src.Product != p.dst.Product || p.dmNative) && expected.reason != "" {
				reason := firstReason(expected.reason, current.Unsupported)
				id := p.add(Change{Table: t.name, Object: name, Kind: "column_definition", Order: 20,
					Source: col.Source.columnDefinition, Expected: expected.definition, Target: col.Target.columnDefinition,
					Reason: firstReason(reason, "已有列的结构变更需人工处理")})
				col.ChangeIDs = []string{id}
				if reason != "" {
					col.Status, col.Reason = comparisonReview, firstReason(src.Unsupported, current.Unsupported, reason)
					t.review(col.Reason)
				}
			}
			// A catalog can report a generated column but hide its expression.
			// Retain the manual change without highlighting an unverified value.
			if src.Unsupported != "" && src.Generated == "" || current.Unsupported != "" && current.Generated == "" {
				fields = slices.DeleteFunc(fields, func(field string) bool { return field == "generated" })
			}
			if src.Comment != current.Comment {
				fields = append(fields, "comment")
			}
			if len(fields) != 0 && col.Status == comparisonSame {
				col.Status = comparisonDifferent
			}
			col.ChangedFields = fields
		}
		t.view.Columns = append(t.view.Columns, col)
	}
	for _, col := range target {
		if _, left := existing[p.columnKey(col.Name)]; !left {
			continue
		}
		extra := ComparisonRow[ColumnView]{Kind: "column", Target: &ColumnView{p.displayColumn(col), col.Comment}, Status: t.view.Status, Reason: col.Unsupported}
		if t.canPlanObjects() {
			id := p.add(Change{Table: t.name, Object: col.Name, Kind: "column_extra", Target: extra.Target.columnDefinition, Reason: "列仅存在于目标库"})
			extra.Status, extra.ChangeIDs = comparisonExtra, []string{id}
		}
		t.view.Columns = append(t.view.Columns, extra)
	}
	return available
}

func firstReason(reasons ...string) string {
	for _, reason := range reasons {
		if reason != "" {
			return reason
		}
	}
	return ""
}

func (p *planner) compareComments(t *tableProjection, available map[string]columnAvailability) {
	if t.target == nil && p.dst.Product == "mysql" {
		return // A new MySQL table carries its comments inline.
	}
	for i, col := range t.source.Columns {
		name := t.columns[col.Name]
		view := &t.view.Columns[i]
		found := view.Target != nil
		var current string
		if found {
			current = view.Target.Comment
		}
		link := available[name]
		if !found && p.dst.Product == "mysql" && link.eligible {
			continue // ADD COLUMN carries the comment inline.
		}
		reason := ""
		if !found && !link.eligible {
			reason = "需先创建对应列"
		} else if (p.dmNames || p.toMySQL) && view.Status == comparisonReview {
			reason = "需先核查对应列的定义"
		}
		if id := p.comment(t, name, col.Comment, current, link.id, reason); id != "" {
			view.ChangeIDs = append(view.ChangeIDs, id)
		}
	}
}

func (p *planner) comment(t *tableProjection, column, text, current, dependency, reason string) string {
	if text == current {
		return ""
	}
	kind := "table_comment"
	if column != "" {
		kind = "column_comment"
	}
	row := Change{Table: t.name, Object: column, Kind: kind, Order: 40, Source: text, Expected: text, Target: current, Reason: reason}
	if t.target == nil {
		row.Target = nil
	}
	if dependency != "" {
		row.DependsOn = []string{dependency}
	}
	if row.Reason == "" {
		stmt, err := p.commentSQL(t.name, column, text)
		if err != nil {
			row.Reason = err.Error()
		} else {
			row.SQL = []string{stmt}
		}
	}
	return p.add(row)
}

func (p *planner) commentSQL(table, column, text string) (string, error) {
	product := p.dst.Product
	ref := p.qualified(table)
	limit := 0
	if product == "mysql" {
		limit = 2048
		if column != "" {
			limit = 1024
		}
	}
	if reason := commentIssue(text, limit); reason != "" {
		return "", fmt.Errorf("%s", reason)
	}
	if product == "mysql" {
		if column == "" {
			return "ALTER TABLE " + ref + " COMMENT = " + sqlString(text), nil
		}
		if p.options.MySQLColumnComment == nil {
			return "", fmt.Errorf("缺少 MySQL 目标列的完整定义")
		}
		return p.options.MySQLColumnComment(table, column, text)
	}
	kind := "TABLE"
	if column != "" {
		kind = "COLUMN"
		ref += "." + quote(product, column)
	}
	value := "NULL"
	if text != "" {
		value = sqlString(text)
	}
	return "COMMENT ON " + kind + " " + ref + " IS " + value, nil
}

func validIdentifier(c Catalog, value string) bool {
	if value == "" || !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl) {
		return false
	}
	length := len(value)
	if c.Product == "mysql" {
		if strings.HasSuffix(value, " ") || strings.ContainsFunc(value, func(r rune) bool { return r > 0xffff }) {
			return false
		}
		length = utf8.RuneCountInString(value)
	}
	return c.IdentifierLimit <= 0 || length <= c.IdentifierLimit
}

func quote(product, value string) string {
	q := `"`
	if product == "mysql" {
		q = "`"
	}
	return q + strings.ReplaceAll(value, q, q+q) + q
}

func (p *planner) qualified(table string) string {
	return quote(p.dst.Product, p.dst.Namespace) + "." + quote(p.dst.Product, table)
}
