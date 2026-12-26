package datamigrate

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

func relatedTestCoverage(t *testing.T, p AssessmentReport, kind, status string) string {
	t.Helper()
	for _, c := range p.Coverage {
		if c.Kind == kind && c.Status == status {
			return c.Reason
		}
	}
	t.Fatalf("missing %s/%s in %+v", kind, status, p.Coverage)
	return ""
}

func relatedTestCheck(t *testing.T, p AssessmentReport, kind, table, name, status string) AssessmentEvidence {
	t.Helper()
	for e := range p.Checks() {
		if e.Kind == kind && e.Table == table && e.Name == name {
			require.Equal(t, "source."+kind+".definition", e.RuleID)
			require.Equal(t, status, e.Status, "%+v", e)
			return e
		}
	}
	t.Fatalf("missing %s/%s/%s in %+v", kind, table, name, p.Evidence)
	return AssessmentEvidence{}
}

func TestAssessmentRelatedOrdinaryDefinitionEvidence(t *testing.T) {
	m, r, _ := newBatchAssessment(t, "Orders")
	r.indexes = []source.IndexInfo{
		{TableName: "Orders", IndexName: "ok", Columns: []string{"Id"}},
		{TableName: "Orders", IndexName: "incomplete"},
	}
	r.fks = []source.FKInfo{{TableName: "Orders", ConstraintName: "fk", Columns: []string{"Id"}, RefTable: "Orders", RefColumns: []string{"Id"}}}
	p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	relatedTestCheck(t, p, "index", "Orders", "ok", "passed")
	relatedTestCheck(t, p, "index", "Orders", "incomplete", "unchecked")
	relatedTestCheck(t, p, "foreign_key", "Orders", "fk", "passed")
	for _, f := range p.Items {
		require.NotEqual(t, "ok", f.Name)
		require.NotEqual(t, "fk", f.Name)
	}
}

type relatedPGReader struct {
	*pgXuguRoutineReader
	product   string
	snapshots [][]string
}

func (r *relatedPGReader) DBType() string { return r.product }
func (r *relatedPGReader) GetPrimaryKeys(context.Context) ([]source.IndexInfo, error) {
	panic("schema primary keys")
}
func (r *relatedPGReader) GetIndexes(context.Context) ([]source.IndexInfo, error) {
	panic("schema indexes")
}
func (r *relatedPGReader) GetForeignKeys(context.Context) ([]source.FKInfo, error) {
	panic("schema foreign keys")
}
func (r *relatedPGReader) GetSequences(context.Context) ([]source.SequenceInfo, error) {
	panic("schema sequences")
}
func (r *relatedPGReader) ReadPGXuguSnapshot(_ context.Context, names, views []string) (*source.PGSnapshot, error) {
	r.snapshots = append(r.snapshots, slices.Clone(names))
	s := &source.PGSnapshot{Profile: source.PGProfile{Product: r.product, Schema: "Src"}}
	for _, name := range names {
		t := source.PGTable{Info: source.TableDDLInfo{TableName: name, Columns: []source.ColumnInfo{{Name: "id", DataType: "int4"}}}}
		switch name {
		case "items":
			t.Indexes = []source.IndexInfo{
				{TableName: name, IndexName: "pk", IsPrimary: true, IsUnique: true, Columns: []string{"id"}},
				{TableName: name, IndexName: "uq", IsUnique: true, Columns: []string{"id"}},
				{TableName: name, IndexName: "converted", IsUnique: true, Method: "btree", Columns: []string{"id"},
					PG: &source.PGIndexMetadata{Immediate: true, Valid: true, KeyCount: 1, Predicate: "id IS NOT NULL"}},
				{TableName: name, IndexName: "bad_idx", Unsupported: "表达式索引", Definition: "private_expression"},
			}
			t.ForeignKeys = []source.FKInfo{{TableName: name, ConstraintName: "fk", Columns: []string{"id"}, RefTable: name, RefColumns: []string{"id"}}}
			t.Checks = []source.PGObject{{Kind: "check", Name: "ck", Definition: "CHECK (id > 104729)"}}
		case "bad_fk":
			t.ForeignKeys = []source.FKInfo{{TableName: name, ConstraintName: "blocked_fk", Unsupported: "不支持的外键"}}
		case "bad_ck":
			t.Checks = []source.PGObject{{Kind: "check", Name: "blocked_ck", Reason: "无法转换"}}
		case "bad_uq":
			t.Indexes = []source.IndexInfo{{TableName: name, IndexName: "blocked_uq", IsUnique: true, Unsupported: "不等价的部分唯一索引"}}
		case "missing":
			continue
		}
		s.Tables = append(s.Tables, t)
	}
	return s, nil
}

func TestAssessmentRelatedPGXuguSnapshot(t *testing.T) {
	for _, product := range source.PGFamilyProducts() {
		for _, mode := range []string{"include", "exclude", "all"} {
			t.Run(product+"/"+mode, func(t *testing.T) {
				var events []string
				base, _, m := pgXuguRoutineFixture(&events, Config{Content: "schema_only"})
				names := []string{"items", "bad_fk", "bad_ck", "bad_uq", "missing"}
				base.tables = append(slices.Clone(names), "outside")
				m.cfg.Mode, m.cfg.Filter = mode, strings.Join(names, ",")
				if mode == "exclude" {
					m.cfg.Filter = "outside"
				} else if mode == "all" {
					base.tables, names, m.cfg.Filter = []string{"items"}, []string{"items"}, ""
				}
				r := &relatedPGReader{pgXuguRoutineReader: base, product: product}
				m.reader = r
				p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
				require.Equal(t, [][]string{names}, r.snapshots, "%+v", p.Items)
				require.Empty(t, events)
				require.NotNil(t, p.TableSummary)
				require.Equal(t, len(names)-1, p.TableSummary.Blocked, "%+v", p.Items)
				require.Equal(t, len(names), p.Counts.Blocked, "one blocked ordinary index plus the rejected tables")
				require.Contains(t, relatedTestCoverage(t, p, "index", "checked"), "2 个唯一键")
				for kind, name := range map[string]string{"primary_key": "pk", "index": "uq", "check": "ck", "foreign_key": "fk"} {
					relatedTestCoverage(t, p, kind, "checked")
					relatedTestCheck(t, p, kind, "items", name, "passed")
				}
				relatedTestCheck(t, p, "index", "items", "bad_idx", "blocked")
				for _, item := range p.Items {
					require.NotEqual(t, "converted", item.Name)
					if item.Kind == "table" && item.Table == "items" {
						require.Equal(t, 1, strings.Count(item.Reason, "覆盖全表"))
					}
				}
				data, err := json.Marshal(p)
				require.NoError(t, err)
				for _, s := range []string{"outside", "private_expression", "104729"} {
					require.NotContains(t, string(data), s)
				}
			})
		}
	}
}

func TestAssessmentRelatedPGXuguMissingSnapshot(t *testing.T) {
	var events []string
	_, _, m := pgXuguRoutineFixture(&events, Config{Content: "schema_only"})
	b := &assessmentBuilder{}
	m.assessRelated(t.Context(), b, map[string]bool{"missing": true}, false)
	p := b.finish()
	for _, kind := range []string{"primary_key", "index", "foreign_key", "check"} {
		relatedTestCoverage(t, p, kind, "failed")
	}
	require.Equal(t, 1, p.Counts.Unchecked)
	require.Equal(t, "missing", p.Items[0].Table)
}

func TestAssessmentRelatedGaussDBScopedIndexes(t *testing.T) {
	for _, product := range []string{"oracle", "sqlserver"} {
		t.Run(product+"/reuse", func(t *testing.T) {
			m, r, _ := newGaussDBIndexRun(t, product)
			m.cfg.Mode, m.cfg.Filter, m.cfg.LowerCaseNames = "include", "Accounts,Orders", false
			r.specs["Accounts"] = partitionFlowSpec()
			r.specs["Accounts"].Method = "RANGE"
			for _, idxName := range []string{"UQ_Account", "Changed"} {
				r.queries = nil
				r.indexes[0].IndexName = idxName
				p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
				require.Equal(t, [][]string{{"Accounts"}, {"Orders"}}, r.queries, "%+v", p.Items)
				require.Nil(t, m.sourceDDLCache.indexes)
				relatedTestCheck(t, p, "index", "Accounts", idxName, "passed")
				relatedTestCheck(t, p, "index", "Orders", "IX_Order", "passed")
				relatedTestCoverage(t, p, "index", "checked")
				for _, kind := range []string{"primary_key", "foreign_key", "sequence"} {
					relatedTestCoverage(t, p, kind, "unsupported")
				}
			}
		})
		t.Run(product+"/scope", func(t *testing.T) {
			m, r, _ := newGaussDBIndexRun(t, product)
			m.cfg.Mode, m.cfg.Filter = "include", "Orders,Accounts"
			r.tables = append(r.tables, "orders")
			r.indexes = append(r.indexes, source.IndexInfo{TableName: "orders", IndexName: "outside", Unsupported: "not eligible"})
			r.ddl["Accounts"].Columns = nil
			r.indexes[1].Unsupported = "unsupported index"
			p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
			require.Equal(t, [][]string{{"Orders"}}, r.queries, "%+v", p.Items)
			relatedTestCheck(t, p, "index", "Orders", "IX_Order", "blocked")
			require.Equal(t, 1, p.TableSummary.Blocked)
			m.cfg.Filter = "absent"
			m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
			require.Len(t, r.queries, 1)
		})
		t.Run(product+"/failedBatch", func(t *testing.T) {
			m, r, _ := newGaussDBIndexRun(t, product)
			r.failReads = 1
			b := &assessmentBuilder{}
			m.assessRelated(t.Context(), b, map[string]bool{"Orders": true}, false)
			require.Contains(t, relatedTestCoverage(t, b.AssessmentReport, "index", "failed"), "权限")
			for e := range b.Checks() {
				require.NotEqual(t, "Partial", e.Name)
			}
			require.Equal(t, [][]string{{"Orders"}}, r.queries)
		})
		t.Run(product+"/missingCapability", func(t *testing.T) {
			m, r, _ := newGaussDBIndexRun(t, product)
			m.reader = struct{ source.Reader }{r}
			for _, whole := range []bool{false, true} {
				b := &assessmentBuilder{}
				m.assessRelated(t.Context(), b, map[string]bool{"Orders": true}, whole)
				relatedTestCoverage(t, b.AssessmentReport, "index", "unsupported")
			}
			require.Empty(t, r.queries)
		})
		t.Run(product+"/cancel", func(t *testing.T) {
			m, r, _ := newGaussDBIndexRun(t, product)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r.cancel = cancel
			b := &assessmentBuilder{}
			m.assessRelated(ctx, b, map[string]bool{"Orders": true}, false)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.Equal(t, [][]string{{"Orders"}}, r.queries)
			for _, c := range b.Coverage {
				require.NotEqual(t, "checked", c.Status)
			}
		})
	}
}

type relatedSQLWriter struct {
	*sqlServerMySQLDDLWriter
	version string
}

func (w *relatedSQLWriter) SQLServerMySQLProfile(context.Context) (string, bool, bool, error) {
	return w.version, false, true, nil
}

type relatedSQLReader struct {
	*sqlServerMySQLDDLReader
	allowed  bool
	scopes   [][]string
	indexErr error
}

func (r *relatedSQLReader) RestrictSQLServerMySQLAssessmentScope(names []string) bool {
	r.scopes = append(r.scopes, slices.Clone(names))
	return r.allowed
}
func (r *relatedSQLReader) GetPrimaryKeys(context.Context) ([]source.IndexInfo, error) {
	if !r.allowed {
		panic("unbound primary keys")
	}
	return r.keys, r.indexErr
}
func (r *relatedSQLReader) GetIndexes(context.Context) ([]source.IndexInfo, error) {
	if !r.allowed || r.indexErr != nil {
		panic("unbound or duplicate indexes")
	}
	return r.indexes, nil
}
func (r *relatedSQLReader) GetForeignKeys(context.Context) ([]source.FKInfo, error) {
	if !r.allowed {
		panic("unbound foreign keys")
	}
	return r.fks, nil
}

func TestAssessmentRelatedSQLServerMySQL(t *testing.T) {
	for _, version := range []string{"5.7.42", "8.0.33"} {
		t.Run(version, func(t *testing.T) {
			m, base, writer := sqlServerMySQLSchemaFixture(t)
			r := &relatedSQLReader{sqlServerMySQLDDLReader: base, allowed: true}
			m.reader = r
			m.writer = &relatedSQLWriter{sqlServerMySQLDDLWriter: writer, version: version}
			m.cfg.LowerCaseNames = true
			r.indexes = []source.IndexInfo{
				{TableName: "T", IndexName: "Filtered", Columns: []string{"ID"}, Unsupported: "过滤索引", Definition: "WHERE secret = 1234"},
				{TableName: "T", IndexName: "Covering", Columns: []string{"ID"}, SQLServerIncludedColumns: []string{"Guid"}, Descending: []bool{true}},
				{TableName: "T", IndexName: "Descending", Columns: []string{"ID"}, Descending: []bool{true}},
			}
			r.fks = []source.FKInfo{
				{TableName: "Outside", ConstraintName: "incoming", RefTable: "T", Unsupported: "inbound"},
				{TableName: "T", ConstraintName: "unsupported", RefTable: "Outside", Unsupported: "不支持 SET DEFAULT"},
				{TableName: "T", ConstraintName: "outgoing", RefTable: "Outside", Columns: []string{"ID"}, RefColumns: []string{"ID"}},
				{TableName: "T", ConstraintName: "self", RefTable: "T", Columns: []string{"ID"}, RefColumns: []string{"ID"}},
			}
			p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
			require.Equal(t, [][]string{{"T"}}, r.scopes)
			require.Zero(t, p.TableSummary.Blocked)
			require.Zero(t, p.Counts.Blocked)
			require.Equal(t, "PRIMARY", relatedTestCheck(t, p, "primary_key", "T", "PK_T", "passed").Target)
			relatedTestCheck(t, p, "foreign_key", "T", "self", "passed")
			require.Contains(t, relatedTestCheck(t, p, "foreign_key", "T", "outgoing", "warning").Reason, "范围外")
			require.Contains(t, relatedTestCheck(t, p, "foreign_key", "T", "unsupported", "warning").Reason, "预计跳过")
			filtered := relatedTestCheck(t, p, "index", "T", "Filtered", "warning")
			require.Contains(t, filtered.Reason, "预计跳过")
			require.Equal(t, "filtered", filtered.Target)
			changes := relatedTestCheck(t, p, "index", "T", "Covering", "warning").Reason
			require.Contains(t, changes, "INCLUDE")
			if version == "5.7.42" {
				require.Contains(t, changes, "DESC")
				relatedTestCheck(t, p, "index", "T", "Descending", "warning")
			} else {
				require.NotContains(t, changes, "DESC")
				relatedTestCheck(t, p, "index", "T", "Descending", "passed")
			}
			data, err := json.Marshal(p)
			require.NoError(t, err)
			require.NotContains(t, string(data), "incoming")
			require.NotContains(t, string(data), "secret")
		})
	}
}

func TestAssessmentRelatedSQLServerMySQLFinalScope(t *testing.T) {
	m, base, _ := sqlServerMySQLSchemaFixture(t)
	r := &relatedSQLReader{sqlServerMySQLDDLReader: base, allowed: true}
	m.reader = r
	r.tables = []string{"T", "Broken", "Excluded"}
	m.cfg.Mode, m.cfg.Filter = "exclude", "Excluded"
	r.ddl["Broken"] = &source.TableDDLInfo{TableName: "Broken", Columns: []source.ColumnInfo{{Name: "id", DataType: "unsupported_type"}}}
	r.fks = []source.FKInfo{
		{TableName: "T", ConstraintName: "FK_Blocked", RefTable: "Broken", Columns: []string{"ID"}, RefColumns: []string{"id"}},
		{TableName: "T", ConstraintName: "FK_Excluded", RefTable: "Excluded", Columns: []string{"ID"}, RefColumns: []string{"id"}},
		{TableName: "Broken", ConstraintName: "FK_Inbound", RefTable: "T", Columns: []string{"id"}, RefColumns: []string{"ID"}},
	}
	p := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
	require.Equal(t, [][]string{{"T"}}, r.scopes, "%+v", p.Items)
	require.Equal(t, 1, p.TableSummary.Blocked)
	relatedTestCheck(t, p, "foreign_key", "T", "FK_Blocked", "blocked")
	require.Contains(t, relatedTestCheck(t, p, "foreign_key", "T", "FK_Excluded", "warning").Reason, "已排除")
	for e := range p.Checks() {
		require.NotEqual(t, "FK_Inbound", e.Name)
	}
}

func TestAssessmentRelatedSQLServerMySQLUnknownScope(t *testing.T) {
	m, base, _ := sqlServerMySQLSchemaFixture(t)
	r := &relatedSQLReader{sqlServerMySQLDDLReader: base}
	m.reader = r
	for _, whole := range []bool{false, true} {
		b := &assessmentBuilder{}
		m.assessRelated(t.Context(), b, map[string]bool{"T": true}, whole)
		for _, kind := range []string{"primary_key", "index", "foreign_key"} {
			relatedTestCoverage(t, b.AssessmentReport, kind, "unsupported")
		}
	}
	r.allowed, r.indexErr = true, errors.New("catalog denied password=secret")
	b := &assessmentBuilder{}
	m.assessRelated(t.Context(), b, map[string]bool{"T": true}, false)
	for _, kind := range []string{"primary_key", "index"} {
		relatedTestCoverage(t, b.AssessmentReport, kind, "failed")
	}
	relatedTestCoverage(t, b.AssessmentReport, "foreign_key", "checked")
	data, err := json.Marshal(b.finish())
	require.NoError(t, err)
	require.NotContains(t, string(data), "secret")
}

type assessmentGaussPartitionReader struct {
	*gaussDBIndexReader
	pkReads []string
}

func (r *assessmentGaussPartitionReader) GetPrimaryKey(ctx context.Context, name string) ([]string, error) {
	r.pkReads = append(r.pkReads, name)
	return r.gaussDBIndexReader.GetPrimaryKey(ctx, name)
}
func (r *assessmentGaussPartitionReader) GetPrimaryKeys(context.Context) ([]source.IndexInfo, error) {
	panic("out-of-scope PK inventory")
}
func (r *assessmentGaussPartitionReader) GetForeignKeys(context.Context) ([]source.FKInfo, error) {
	panic("out-of-scope FK inventory")
}

func TestAssessmentGaussDBOnlyChecksSelectedPartitionKeys(t *testing.T) {
	for _, product := range []string{"oracle", "sqlserver"} {
		t.Run(product, func(t *testing.T) {
			m, r, _ := newGaussDBIndexRun(t, product)
			reader := &assessmentGaussPartitionReader{gaussDBIndexReader: r}
			m.reader = reader
			m.cfg.Mode, m.cfg.Filter = "include", "Accounts"
			r.specs["Accounts"] = partitionFlowSpec()
			r.specs["Accounts"].Method = "RANGE"
			r.pk["Accounts"] = []string{"Code"}
			rep := m.AssessCompatibility(t.Context(), AssessmentOptions{}, nil)
			require.Equal(t, []string{"Accounts"}, reader.pkReads)
			require.Equal(t, [][]string{{"Accounts"}}, r.queries)
			require.Equal(t, "all_blocked", rep.TaskImpact, "%+v", rep.Items)
			require.Contains(t, rep.Items[0].Reason, "未包含分区键")
		})
	}
}
