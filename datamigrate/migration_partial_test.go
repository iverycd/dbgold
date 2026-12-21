package datamigrate

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type partialMigrationReader struct {
	*oscarFixtureReader
	metadataError error
}

func (r *partialMigrationReader) GetTableDDLInfo(ctx context.Context, table string) (*source.TableDDLInfo, error) {
	if table == "Broken" && r.metadataError != nil {
		return nil, r.metadataError
	}
	return r.oscarFixtureReader.GetTableDDLInfo(ctx, table)
}

func (r *partialMigrationReader) GetViewRelationColumns(ctx context.Context, schema, relation string) (*source.TableDDLInfo, error) {
	if schema != "" && !strings.EqualFold(schema, "dbo") {
		return nil, fmt.Errorf("fixture relation %s.%s does not exist", schema, relation)
	}
	for name := range r.ddl {
		if strings.EqualFold(name, relation) {
			// Keep the same metadata failure injection as ordinary table reads.
			return r.GetTableDDLInfo(ctx, name)
		}
	}
	for _, view := range r.views {
		if strings.EqualFold(view.ViewName, relation) {
			return &source.TableDDLInfo{TableName: view.ViewName, Columns: []source.ColumnInfo{{Name: "Id", DataType: "int"}}}, nil
		}
	}
	return nil, fmt.Errorf("fixture relation %s.%s does not exist", schema, relation)
}

type partialMigrationDialect struct {
	dialect.Dialect
	fail bool
}

func (d partialMigrationDialect) CreateTableStatements(schema string, info *source.TableDDLInfo, src string, opt dialect.TypeOpt, name dialect.NameFunc) ([]dialect.Statement, error) {
	if d.fail && info.TableName == "Broken" {
		return nil, errors.New("column type cannot be mapped")
	}
	return d.Dialect.CreateTableStatements(schema, info, src, opt, name)
}

type partialMigrationWriter struct {
	mockWriter
	kind, failStage string
	failure         error
	indexes         []source.IndexInfo
	fks             []source.FKInfo
	comments        []source.CommentInfo
	views           []source.ViewInfo
	sequences       []source.SequenceInfo
	attempts        []string
}

func (w *partialMigrationWriter) DBType() string { return w.kind }
func (w *partialMigrationWriter) Dialect() dialect.Dialect {
	return partialMigrationDialect{Dialect: dialect.NewPostgres(w.kind), fail: w.failStage == "generate"}
}
func (w *partialMigrationWriter) CreateTable(_ context.Context, statements []dialect.Statement) error {
	for _, statement := range statements {
		w.attempts = append(w.attempts, statement.SQL)
		if strings.Contains(statement.SQL, `"broken"`) &&
			(w.failStage == "drop" && strings.HasPrefix(statement.SQL, "DROP ") || w.failStage == "create" && strings.HasPrefix(statement.SQL, "CREATE ")) {
			return w.failure
		}
	}
	w.created = append(w.created, dialect.JoinSQL(statements))
	return nil
}
func (w *partialMigrationWriter) CreateIndex(_ context.Context, index source.IndexInfo) error {
	w.indexes = append(w.indexes, index)
	return nil
}

// The generic failure fixture models a compatible target catalog; dedicated
// GaussDB tests exercise distribution planning and actual Writer validation.
func (w *partialMigrationWriter) PlanGaussDBIndex(_ context.Context, index source.IndexInfo) (source.IndexInfo, error) {
	return index, nil
}
func (w *partialMigrationWriter) CreateForeignKey(_ context.Context, fk source.FKInfo) error {
	w.fks = append(w.fks, fk)
	return nil
}
func (w *partialMigrationWriter) CreateComment(_ context.Context, comment source.CommentInfo) error {
	w.comments = append(w.comments, comment)
	return nil
}
func (w *partialMigrationWriter) CreateView(_ context.Context, view source.ViewInfo) error {
	w.views = append(w.views, view)
	return nil
}
func (w *partialMigrationWriter) CreateSequence(_ context.Context, seq source.SequenceInfo, _ string) error {
	w.sequences = append(w.sequences, seq)
	return nil
}

func (w *partialMigrationWriter) PrepareOracleGaussSequence(_ context.Context, seq source.SequenceInfo, owner string) ([]dialect.Statement, int64, error) {
	return w.Dialect().SequenceStatements("", seq, owner), seq.StartValue, nil
}

func (w *partialMigrationWriter) ExecuteOracleGaussSequence(ctx context.Context, seq source.SequenceInfo, _ []dialect.Statement) error {
	return w.CreateSequence(ctx, seq, "")
}

func partialMigrationFixture(sourceType, targetType, failure string, first bool) (*partialMigrationReader, *partialMigrationWriter, *Migrator) {
	r := &partialMigrationReader{oscarFixtureReader: &oscarFixtureReader{srcType: sourceType}}
	r.tables = []string{"A", "Broken", "Z"}
	if first {
		r.tables = []string{"Broken", "A", "Z"}
	}
	r.ddl, r.pk, r.rows = map[string]*source.TableDDLInfo{}, map[string][]string{}, map[string][][]interface{}{}
	for _, table := range r.tables {
		r.ddl[table] = &source.TableDDLInfo{TableName: table, Columns: []source.ColumnInfo{{Name: "Id", DataType: "int"}}}
		r.pk[table], r.rows[table] = []string{"Id"}, [][]interface{}{{1}}
		r.primary = append(r.primary, source.IndexInfo{TableName: table, IndexName: "PK_" + table, IsPrimary: true, Columns: []string{"Id"}})
		r.indexes = append(r.indexes, source.IndexInfo{TableName: table, IndexName: "IDX_" + table, Columns: []string{"Id"}})
		r.comments = append(r.comments, source.CommentInfo{TableName: table, Comment: "original"})
		r.sequences = append(r.sequences, source.SequenceInfo{TableName: table, ColumnName: "Id", StartValue: 2})
	}
	r.foreign = []source.FKInfo{
		{TableName: "Z", RefTable: "A", ConstraintName: "healthy_fk", Columns: []string{"Id"}, RefColumns: []string{"Id"}},
		{TableName: "Z", RefTable: "Broken", ConstraintName: "blocked_fk", Columns: []string{"Id"}, RefColumns: []string{"Id"}},
	}
	r.views = []source.ViewInfo{
		{ViewName: "HealthyView", Definition: `SELECT "Id" FROM "Z"`},
		{ViewName: "FailedView", Definition: `SELECT "Id" FROM "Broken"`},
		{ViewName: "ChildView", Definition: `SELECT "Id" FROM "FailedView"`},
	}
	w := &partialMigrationWriter{kind: targetType, failStage: failure, failure: errors.New("table SQL is invalid")}
	if failure == "metadata" {
		r.metadataError = errors.New("table metadata is not visible")
	}
	m, _ := newTestMigrator(r, w)
	m.cfg.LowerCaseNames, m.cfg.TargetDBType, m.cfg.Content, m.cfg.MaxParallel = true, targetType, "both", 1
	return r, w, m
}

type partialTriggerConflictWriter struct {
	*partialMigrationWriter
	checked       []string
	compatibility int
}

func (w *partialTriggerConflictWriter) CheckMySQLPGLoadTriggers(_ context.Context, tables []string) error {
	w.checked = slices.Clone(tables)
	return &target.MySQLPGLoadTriggerConflicts{Schema: "Dst", Tables: map[string]string{"broken": "audit"}}
}

func (w *partialTriggerConflictWriter) EnsureCompatibilityFunctions(context.Context, target.CompatibilityRoutineNames) (*target.CompatibilityFunctionsReport, error) {
	w.compatibility++
	return &target.CompatibilityFunctionsReport{}, nil
}

func TestDataOnlyTriggerConflictBlocksOnlyAffectedTable(t *testing.T) {
	for _, filter := range []string{"A,Broken", "Broken"} {
		t.Run(filter, func(t *testing.T) {
			_, base, m := partialMigrationFixture("mysql", "postgres", "", false)
			w := &partialTriggerConflictWriter{partialMigrationWriter: base}
			m.writer = w
			m.cfg.Mode, m.cfg.Filter, m.cfg.Content = "include", filter, "data_only"

			report := m.Run(t.Context())
			require.Equal(t, 1, report.Data.Failed)
			require.Contains(t, report.Data.Items[0].Error, "audit")
			if filter == "Broken" {
				require.Equal(t, []string{"broken"}, w.checked)
				require.Zero(t, w.compatibility)
				require.Empty(t, w.copied)
			} else {
				require.Equal(t, []string{"a", "broken"}, w.checked)
				require.Equal(t, 1, report.Data.Success)
				require.Equal(t, []string{"a"}, w.copied)
			}
		})
	}
}

func TestGenericMigrationContinuesAcrossSourceAndPGTargetFamilies(t *testing.T) {
	for _, src := range []string{"mysql", "oracle", "sqlserver", "dameng", "postgres"} {
		for _, dst := range []string{"postgres", "gaussdb", "vastbase", "highgo", "kingbase", "seabox"} {
			for _, stage := range []string{"metadata", "generate", "drop", "create"} {
				t.Run(src+"/"+dst+"/"+stage, func(t *testing.T) {
					_, w, m := partialMigrationFixture(src, dst, stage, stage == "drop")
					report := m.Run(context.Background())
					require.Equal(t, 3, report.Tables.Total)
					require.Equal(t, 2, report.Tables.Success)
					require.Equal(t, 1, report.Tables.Failed)
					require.Equal(t, 2, report.Data.Success)
					require.ElementsMatch(t, []string{"a", "z"}, w.copied)
					require.Equal(t, 2, report.PrimaryKeys.Success)
					require.Equal(t, 1, report.PrimaryKeys.Failed)
					require.Equal(t, 2, report.Indexes.Success)
					require.Equal(t, 1, report.Indexes.Failed)
					require.Len(t, w.sequences, 2)
					require.Len(t, w.comments, 2)
					for _, cm := range w.comments {
						require.NotEqual(t, "broken", cm.TableName)
					}
					require.Len(t, w.fks, 1)
					require.Equal(t, "healthy_fk", w.fks[0].ConstraintName)
					require.Len(t, w.views, 1)
					require.Equal(t, "healthyview", w.views[0].ViewName)
					for _, category := range []CategoryReport{report.PrimaryKeys, report.Indexes, report.Sequences, report.Comments, report.Constraints, report.Views} {
						require.Equal(t, category.Total, category.Success+category.Failed, fmt.Sprintf("%+v", category))
						for _, item := range category.Items {
							require.Equal(t, "dependency", item.Stage)
						}
					}
					for _, count := range report.RowCounts {
						require.NotEqual(t, "broken", count.Table)
					}
				})
			}
		}
	}
}

func TestGenericMigrationTaskFailureStopsLaterTables(t *testing.T) {
	for _, cause := range []error{driver.ErrBadConn, migrationTaskFailure{errors.New("checkpoint failed")}} {
		t.Run(cause.Error(), func(t *testing.T) {
			_, w, m := partialMigrationFixture("mysql", "postgres", "create", true)
			w.failure = cause
			report := m.Run(context.Background())
			require.Empty(t, w.created)
			require.Empty(t, w.copied)
			require.Empty(t, w.indexes)
			require.True(t, report.HasFailures())
			for _, sql := range w.attempts {
				require.NotContains(t, sql, `"z"`)
				require.NotContains(t, sql, `"a"`)
			}
		})
	}
}

func TestGenericMigrationFailureLedgerRecordsBlockedDataAndDependencies(t *testing.T) {
	_, _, m := partialMigrationFixture("mysql", "postgres", "create", false)
	m.cfg.CaptureRepair = true
	report := m.Run(context.Background())
	require.NotNil(t, report.RepairManifest)
	var table *repair.Object
	for i := range report.RepairManifest.Objects {
		o := &report.RepairManifest.Objects[i]
		if o.Kind == "table" && o.SourceName == "Broken" {
			table = o
		}
		if o.Table == "broken" && o.Kind != "table" && o.Status != "failed" && o.Status != "unknown" {
			require.Equal(t, "blocked", o.Status)
		}
	}
	require.NotNil(t, table)
	require.Equal(t, "blocked", table.DataStatus)
	for _, o := range report.RepairManifest.Objects {
		if o.Kind == "table" && o.SourceName == "Z" {
			require.Equal(t, "succeeded", o.Status)
			require.Equal(t, "succeeded", o.DataStatus)
		}
	}
}

func TestGenericMigrationAllTablesFailedStillProcessesIndependentObjects(t *testing.T) {
	r, w, m := partialMigrationFixture("mysql", "postgres", "create", true)
	r.tables = []string{"Broken"}
	r.views = []source.ViewInfo{
		{ViewName: "Independent", Definition: `SELECT 1 AS value`},
		{ViewName: "Dependent", Definition: `SELECT "Id" FROM "Broken"`},
	}
	report := m.Run(context.Background())
	require.Equal(t, 1, report.Tables.Failed)
	require.Zero(t, report.Tables.Success)
	require.Empty(t, w.copied)
	require.Empty(t, w.indexes)
	require.Equal(t, 1, report.Indexes.Failed)
	require.Equal(t, 1, report.Views.Success)
	require.Equal(t, 1, report.Views.Failed)
	require.Len(t, w.views, 1)
	require.Equal(t, "independent", w.views[0].ViewName)
	require.Equal(t, "dependency", report.Views.Items[0].Stage)
}

func TestGenericPostDDLRespectsBlockedPartitionDependencies(t *testing.T) {
	r, w, m := partialMigrationFixture("mysql", "postgres", "", false)
	bad := &PartitionTableResult{SourceTable: "Broken", TargetTable: "broken", Error: "unsupported partition", Status: "blocked"}
	m.partitionState = &partitionRunState{tables: map[string]*PartitionTableResult{"Broken": bad}, blocked: map[string]bool{"Broken": true}, preflight: &PartitionPreflight{Tables: []*PartitionTableResult{bad}}}
	report := newMigrationReport()
	m.createPostDDL(context.Background(), &report, []string{"A", "Z"}, r.tables, map[string]bool{"A": true, "Z": true})
	require.Len(t, w.views, 1)
	require.Equal(t, "healthyview", w.views[0].ViewName)
	require.Equal(t, 1, report.PrimaryKeys.Failed)
	require.Equal(t, 1, report.Indexes.Failed)
	require.Equal(t, 1, report.Comments.Failed)
	require.Equal(t, "dependency", report.Comments.Items[0].Stage)
	require.Equal(t, 2, report.Views.Failed)
	require.Equal(t, 1, report.Constraints.Failed)
	require.False(t, m.migrationTableBlocked("Broken"), "partition accounting stays with its preflight")
}

func TestPendingCommentRepairAfterDataFailure(t *testing.T) {
	for _, stage := range []string{"data", "validation"} {
		t.Run(stage, func(t *testing.T) {
			m, _ := newTestMigrator(&mockReader{}, &mockWriter{})
			m.blockMigrationTable("Orders", stage, errors.New("row failed"))
			m.blockMigrationObject(ObjectRef{Kind: "comment", Table: "Orders", Name: "Orders.Bad"}, errors.New("invalid column"))
			objects := []repair.Object{
				{ID: "table", Kind: "table", SourceName: "Orders", Status: "succeeded"},
				{ID: "ok", Kind: "comment", SourceTable: "Orders", SourceName: "Orders.ID", Dependencies: []string{"table"}, Status: "pending"},
				{ID: "bad", Kind: "comment", SourceTable: "Orders", SourceName: "Orders.Bad", Dependencies: []string{"table"}, Status: "pending"},
			}
			m.reconcileMigrationFailures(objects)
			require.Equal(t, "failed", objects[0].DataStatus)
			require.Equal(t, "pending", objects[1].Status)
			require.Empty(t, objects[1].Error)
			require.Equal(t, "blocked", objects[2].Status)
			require.Contains(t, objects[2].Error, "invalid column")
		})
	}
}
