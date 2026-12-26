package diff

const (
	comparisonSame      = "same"
	comparisonDifferent = "different"
	comparisonMissing   = "missing" // Only present at the source.
	comparisonExtra     = "extra"   // Only present at the target.
	comparisonReview    = "review"
)

// TableComparison describes a selected pair, including unchanged objects.
// ChangeIDs refer to the original plan. A single CREATE may cover many rows.
type TableComparison struct {
	SourceName    string                      `json:"source_name,omitempty"`
	ExpectedName  string                      `json:"expected_name,omitempty"`
	TargetName    string                      `json:"target_name,omitempty"`
	TargetMissing bool                        `json:"target_missing,omitempty"`
	Status        string                      `json:"status"`
	Reason        string                      `json:"reason,omitempty"`
	ChangeIDs     []string                    `json:"change_ids"`
	Columns       []ComparisonRow[ColumnView] `json:"columns"`
	Keys          []ComparisonRow[KeyView]    `json:"keys"`
	Properties    []ComparisonRow[string]     `json:"properties"`
}

// ComparisonRow keeps an absent side distinct from an empty property or default.
type ComparisonRow[T any] struct {
	Kind          string   `json:"kind"`
	Status        string   `json:"status"`
	Reason        string   `json:"reason,omitempty"`
	Source        *T       `json:"source,omitempty"`
	Expected      *T       `json:"expected,omitempty"`
	Target        *T       `json:"target,omitempty"`
	ChangedFields []string `json:"changed_fields,omitempty"`
	ChangeIDs     []string `json:"change_ids,omitempty"`
}

type ColumnView struct {
	columnDefinition
	Comment string `json:"comment,omitempty"`
}

type KeyView struct {
	GeneratedName bool     `json:"generated_name,omitempty"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	Method        string   `json:"method,omitempty"`
	RefNamespace  string   `json:"ref_namespace,omitempty"`
	RefTable      string   `json:"ref_table,omitempty"`
	OnUpdate      string   `json:"on_update,omitempty"`
	OnDelete      string   `json:"on_delete,omitempty"`
	Definition    string   `json:"definition,omitempty"`
	Unsupported   string   `json:"unsupported,omitempty"`
	Columns       []string `json:"columns,omitempty"`
	RefColumns    []string `json:"ref_columns,omitempty"`
	Descending    []bool   `json:"descending,omitempty"`
	PrefixLengths []int    `json:"prefix_lengths,omitempty"`
}

func displayKey(key Key) *KeyView {
	// Keep the original Key JSON used by existing changes and catalog hashes.
	view := KeyView(key)
	return &view
}

func (t *tableProjection) initComparison() {
	v := TableComparison{
		Status: comparisonSame, ChangeIDs: []string{},
		Columns: []ComparisonRow[ColumnView]{}, Keys: []ComparisonRow[KeyView]{}, Properties: []ComparisonRow[string]{},
	}
	if t.source != nil {
		v.SourceName = t.source.Name
		v.ExpectedName = t.name
		v.TargetMissing = t.missing
	}
	if t.target != nil {
		v.TargetName = t.target.Name
	}
	switch {
	case t.reason != "":
		v.Status, v.Reason = comparisonReview, t.reason
		if t.source == nil && t.target == nil {
			v.ExpectedName = t.name
		}
	case t.target == nil:
		v.Status = comparisonMissing
	case t.source == nil:
		v.Status = comparisonExtra
		v.Reason = t.target.Unsupported
	}
	t.view = v
}

// A blocked table still has visible metadata, but no object-level plan.
func (t *tableProjection) canPlanObjects() bool {
	return t.source != nil && t.reason == "" && (t.target != nil || t.createID != "")
}

func (t *tableProjection) review(reason string) {
	if t.view.Status == comparisonSame || t.view.Status == comparisonDifferent {
		t.view.Status = comparisonReview
		t.view.Reason = reason
	}
}

func (p *planner) compareProperties(t *tableProjection) {
	v := &t.view
	add := func(kind string, value func(*Table) string, id string) {
		row := ComparisonRow[string]{Kind: kind, Status: comparisonSame}
		if t.source != nil {
			src := value(t.source)
			row.Source, row.Expected = &src, &src
		}
		if t.target != nil {
			dst := value(t.target)
			row.Target = &dst
		}
		switch {
		case !t.canPlanObjects() || t.target == nil:
			row.Status = v.Status
			if id == "" {
				id = t.createID
			}
		case id != "" && *row.Source != *row.Target:
			row.Status = comparisonDifferent
			row.ChangedFields = []string{kind}
		}
		if id != "" && row.Status != comparisonSame {
			row.ChangeIDs = []string{id}
		}
		v.Properties = append(v.Properties, row)
	}

	var tableID, commentID string
	if t.canPlanObjects() {
		if t.target != nil && p.src.Product == "mysql" && p.dst.Product == "mysql" &&
			(t.source.Engine != t.target.Engine || t.source.Collation != t.target.Collation) {
			tableID = p.add(Change{
				Table: t.name, Kind: "table_definition", Source: tableOptions(t.source),
				Expected: tableOptions(t.source), Target: tableOptions(t.target), Reason: "已有表的引擎或默认排序规则需要人工处理",
			})
		}
		if t.target != nil || p.dst.Product != "mysql" {
			var current string
			if t.target != nil {
				current = t.target.Comment
			}
			commentID = p.comment(t, "", t.source.Comment, current, t.createID, "")
		}
	}
	add("comment", func(t *Table) string { return t.Comment }, commentID)
	if p.toMySQL && t.source != nil {
		// Source catalogs have no MySQL engine or database defaults. Show
		// inherited properties as predictions, never as source values.
		expected := Table{Engine: "InnoDB", Charset: p.dst.MySQLCharset, Collation: p.dst.MySQLCollation}
		if t.target != nil {
			expected = *t.target
		} else if p.src.Product == "dameng" {
			expected.Charset, expected.Collation = "utf8mb4", "由 MySQL 决定"
		}
		for _, prop := range []struct{ kind, value string }{
			{"engine", expected.Engine}, {"charset", expected.Charset}, {"collation", expected.Collation},
		} {
			row := ComparisonRow[string]{Kind: prop.kind, Status: v.Status, Expected: &prop.value}
			if t.target != nil {
				row.Target = &prop.value
			} else if t.createID != "" {
				row.ChangeIDs = []string{t.createID}
			}
			v.Properties = append(v.Properties, row)
		}
		return
	}
	if (t.source == nil || p.src.Product == "mysql") && (t.target == nil || p.dst.Product == "mysql") {
		add("engine", func(t *Table) string { return t.Engine }, tableID)
		add("charset", func(t *Table) string { return t.Charset }, tableID)
		add("collation", func(t *Table) string { return t.Collation }, tableID)
	}
}
