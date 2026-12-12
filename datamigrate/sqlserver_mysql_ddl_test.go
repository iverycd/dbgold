package datamigrate

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type sqlServerMySQLDDLReader struct {
	*oracleCommentReader
	viewReads  int
	checkReads int
	checks     []source.CheckConstraintInfo
}

func (*sqlServerMySQLDDLReader) DBType() string { return "sqlserver" }
func (r *sqlServerMySQLDDLReader) SQLServerMySQLChecks(context.Context) ([]source.CheckConstraintInfo, error) {
	r.checkReads++
	return r.checks, nil
}
func (r *sqlServerMySQLDDLReader) GetViews(context.Context) ([]source.ViewInfo, error) {
	r.viewReads++
	return nil, nil
}
func (*sqlServerMySQLDDLReader) PartitionMetadata(context.Context, string) (*source.PartitionSpec, error) {
	return nil, nil
}
func (*sqlServerMySQLDDLReader) PartitionRoots(context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (*sqlServerMySQLDDLReader) StreamPartitionRows(context.Context, string, int, func([]string, []string, [][]any) error) error {
	return fmt.Errorf("unexpected partition scan")
}

type sqlServerMySQLDDLWriter struct {
	*oracleCommentWriter
	auto         bool
	preparedAuto []source.SequenceInfo
	autoErr      error
	profileReads int
	pageSize     int
}

func (w *sqlServerMySQLDDLWriter) InspectMySQLIndexProfile(context.Context) (target.MySQLIndexProfile, error) {
	w.profileReads++
	return target.MySQLIndexProfile{PageSize: w.pageSize, LargePrefix: true}, nil
}

func (w *sqlServerMySQLDDLWriter) SQLServerMySQLHasAutoIncrement(context.Context, source.SequenceInfo) (bool, error) {
	return w.auto, nil
}
func (w *sqlServerMySQLDDLWriter) PrepareOracleMySQLAutoIncrement(_ context.Context, seq source.SequenceInfo) ([]dialect.Statement, string, error) {
	w.preparedAuto = append(w.preparedAuto, seq)
	if w.autoErr != nil {
		return nil, "", w.autoErr
	}
	return []dialect.Statement{{SQL: "ALTER TABLE `dst`.`T` AUTO_INCREMENT = 1000"}}, "1000", nil
}
func (w *sqlServerMySQLDDLWriter) ExecuteOracleMySQLAutoIncrement(ctx context.Context, _ source.SequenceInfo, ss []dialect.Statement, _ string) error {
	return w.ExecuteCommentStatements(ctx, ss)
}
func sqlServerMySQLSchemaFixture(t *testing.T) (*Migrator, *sqlServerMySQLDDLReader, *sqlServerMySQLDDLWriter) {
	t.Helper()
	m, r, w := oracleCommentFixture(t)
	reader := &sqlServerMySQLDDLReader{oracleCommentReader: r}
	writer := &sqlServerMySQLDDLWriter{oracleCommentWriter: w}
	r.tables = []string{"T"}
	raw := "(newid())"
	r.ddl = map[string]*source.TableDDLInfo{"T": {TableName: "T", Columns: []source.ColumnInfo{{Name: "ID", DataType: "int"}, {Name: "Guid", DataType: "uniqueidentifier", Default: &raw}}}}
	r.keys = []source.IndexInfo{{TableName: "T", IndexName: "PK_T", IsPrimary: true, IsUnique: true, Columns: []string{"ID"}}}
	m.cfg.Filter = "T"
	m.cfg.CaptureRepair = true
	m.reader, m.writer = reader, writer
	return m, reader, writer
}

func TestSQLServerMySQLSelectedSchemaUsesSameRepairPlan(t *testing.T) {
	m, r, w := sqlServerMySQLSchemaFixture(t)
	r.indexes = []source.IndexInfo{
		{TableName: "T", IndexName: "UQ", IsUnique: true, Columns: []string{"Guid"}, Descending: []bool{true}, SQLServerIncludedColumns: []string{"ID"}},
		{TableName: "T", IndexName: "Filtered", IsUnique: true, Columns: []string{"ID"}, Unsupported: "过滤唯一索引"},
	}
	r.fks = []source.FKInfo{
		{TableName: "T", ConstraintName: "FK_T", Columns: []string{"ID"}, RefTable: "Outside", RefColumns: []string{"ID"}},
		{TableName: "Outside", ConstraintName: "incoming", Columns: []string{"ID"}, RefTable: "T", RefColumns: []string{"ID"}},
		{TableName: "T", ConstraintName: "disabled", Columns: []string{"ID"}, RefTable: "T", RefColumns: []string{"ID"}, Unsupported: "未受信任"},
	}
	r.comments = []source.CommentInfo{
		{TableName: "T", ColumnName: "ID", Comment: "注释 'a'"},
		{TableName: "T", ColumnName: "Guid", Comment: strings.Repeat("注", 1025)},
	}
	rep := m.Run(t.Context())
	require.False(t, rep.HasFailures(), "%+v", rep)
	require.Equal(t, 1, rep.Indexes.Success)
	require.Equal(t, 1, rep.Constraints.Success)
	require.Equal(t, 1, rep.Comments.Success)
	require.Len(t, w.foreignKeys, 1)
	require.Equal(t, "FK_T", w.foreignKeys[0].ConstraintName)
	require.Len(t, w.created, 1)
	require.Equal(t, 0, w.inspectCalls)
	require.Zero(t, w.profileReads)
	require.Zero(t, r.viewReads)
	require.Len(t, rep.Warnings, 5, "%+v", rep.Warnings)
	require.NotNil(t, rep.RepairManifest)
	require.Len(t, rep.RepairManifest.Objects, 5)
	for _, o := range rep.RepairManifest.Objects {
		require.Equal(t, "succeeded", o.Status)
		switch o.Kind {
		case "table":
			require.Equal(t, w.created[0], o.DDL)
			require.NotNil(t, o.SourceColumns[1].Default)
			require.Nil(t, o.Columns[1].Default)
			require.NotContains(t, o.DDL, "NOT NULL DEFAULT NULL")
		case "index":
			require.Contains(t, o.DDL, "UNIQUE INDEX `UQ` (`Guid` DESC)")
		case "foreign_key":
			require.Contains(t, o.DDL, "REFERENCES `dst`.`Outside`")
			require.Equal(t, []string{repairID("table", "T", "T")}, o.Dependencies)
		case "comment":
			require.Contains(t, o.DDL, "MODIFY COLUMN `ID` bigint NOT NULL COMMENT")
			require.Equal(t, w.executed[0], o.DDL)
		case "primary_key":
			require.Contains(t, o.DDL, "ADD PRIMARY KEY")
		default:
			t.Fatalf("unexpected repair object %+v", o)
		}
	}
}

func TestSQLServerMySQLIdentityManifestAndSkippedDefinitions(t *testing.T) {
	for _, step := range []int64{1, 2} {
		t.Run(fmt.Sprint(step), func(t *testing.T) {
			m, r, w := sqlServerMySQLSchemaFixture(t)
			last := int64(212)
			id := &source.IdentityInfo{Seed: 0, Increment: step, Last: &last}
			r.ddl["T"].Columns[0].Extra = "auto_increment"
			r.ddl["T"].Columns[0].IdentityInfo = id
			r.sequences = []source.SequenceInfo{{TableName: "T", ColumnName: "ID", IdentityInfo: id}}
			rep := m.Run(t.Context())
			require.False(t, rep.HasFailures(), "%+v", rep)
			require.Equal(t, step == 1, strings.Contains(w.created[0], "AUTO_INCREMENT"))
			if step == 2 {
				require.Empty(t, w.preparedAuto)
				require.Zero(t, rep.Sequences.Total)
				require.Len(t, rep.Warnings, 2)
				for _, obj := range rep.RepairManifest.Objects {
					require.NotEqual(t, "sequence", obj.Kind)
				}
				return
			}
			require.Equal(t, 1, rep.Sequences.Success)
			require.Len(t, w.preparedAuto, 1)
			require.Equal(t, "213", w.preparedAuto[0].StartValueText)
			for _, o := range rep.RepairManifest.Objects {
				if o.Kind == "sequence" {
					require.Equal(t, w.executed[0], o.DDL)
					require.Equal(t, "succeeded", o.Status)
					require.Equal(t, "213", o.Sequence.StartValueText)
					return
				}
			}
			t.Fatal("missing sequence")
		})
	}
}

func TestSQLServerMySQLDataOnlyDoesNotAddAuto(t *testing.T) {
	for _, auto := range []bool{true, false} {
		m, r, w := sqlServerMySQLSchemaFixture(t)
		m.cfg.Content, m.cfg.Objects = "data_only", []string{"sequences"}
		w.auto = auto
		r.sequences = []source.SequenceInfo{{TableName: "T", ColumnName: "ID", IdentityInfo: &source.IdentityInfo{Seed: 1, Increment: 1}}}
		var report MigrationReport
		m.createPostDDL(t.Context(), &report, []string{"T"}, []string{"T"}, nil)
		require.False(t, report.HasFailures())
		require.Equal(t, auto, len(w.preparedAuto) == 1)
		require.Equal(t, !auto, len(report.Warnings) == 1)
		require.Empty(t, w.created)
	}
}

func TestSQLServerMySQLCounterFailureRemainsRetryable(t *testing.T) {
	m, r, w := sqlServerMySQLSchemaFixture(t)
	id := &source.IdentityInfo{Seed: 2, Increment: 1}
	r.ddl["T"].Columns[0].IdentityInfo = id
	r.sequences = []source.SequenceInfo{{TableName: "T", ColumnName: "ID", IdentityInfo: id}}
	w.autoErr = fmt.Errorf("counter unavailable")
	rep := m.Run(t.Context())
	require.Equal(t, 1, rep.Sequences.Failed)
	require.Empty(t, w.executed)
	for _, o := range rep.RepairManifest.Objects {
		if o.Kind == "sequence" {
			require.Equal(t, "failed", o.Status)
			require.Contains(t, o.Error, "counter unavailable")
			require.Len(t, o.Units, 1)
			require.Equal(t, "pending", o.Units[0].Status)
			require.True(t, o.Units[0].Selected)
			return
		}
	}
	t.Fatal("missing sequence")
}

func TestSQLServerMySQLSkippedPKAndCheckWarnings(t *testing.T) {
	m, r, w := sqlServerMySQLSchemaFixture(t)
	id := &source.IdentityInfo{Seed: 2, Increment: 1}
	r.ddl["T"].Columns[0].IdentityInfo = id
	r.ddl["T"].Columns[1].Default = nil
	r.sequences = []source.SequenceInfo{{TableName: "T", ColumnName: "ID", IdentityInfo: id}}
	r.keys[0].Unsupported = "不支持的源主键"
	r.checks = []source.CheckConstraintInfo{
		{TableName: "T", Name: "CK_A", Definition: "([ID]>(0))"},
		{TableName: "T", Name: "CK_B", Definition: "([ID]<(100))", Unsupported: "未受信任"},
		{TableName: "Other", Name: "CK_C", Definition: "([ID]>(10))"},
	}
	rep := m.Run(t.Context())
	require.False(t, rep.HasFailures(), "%+v", rep)
	require.Equal(t, 1, r.checkReads)
	require.Len(t, rep.Warnings, 3)
	require.Zero(t, rep.PrimaryKeys.Total)
	require.Equal(t, 1, rep.Sequences.Success)
	require.Len(t, w.created, 1)
	require.Contains(t, w.created[0], "KEY `__migration_auto` (`ID`)")
	for _, c := range r.checks[:2] {
		found := false
		for _, warning := range rep.Warnings {
			if warning.Column == c.Name {
				found = true
				require.Equal(t, c.TableName, warning.Table)
				require.Equal(t, c.Definition, warning.SourceDDL)
				require.Contains(t, warning.Reason, "CHECK")
			}
		}
		require.True(t, found, "missing %s", c.Name)
	}
	require.Len(t, rep.RepairManifest.Objects, 2)
	m.cfg.Content = "data_only"
	p := &PartitionPreflight{Tables: []*PartitionTableResult{{SourceTable: "T"}}}
	require.NoError(t, m.sqlServerMySQLCheckWarnings(t.Context(), p))
	m.cfg.Content = "schema_only"
	p.Tables[0].Status = "blocked"
	require.NoError(t, m.sqlServerMySQLCheckWarnings(t.Context(), p))
	require.Equal(t, 1, r.checkReads)
}

func TestSQLServerMySQLWideKeysPreserveWholeColumns(t *testing.T) {
	m, r, w := sqlServerMySQLSchemaFixture(t)
	w.pageSize = 8192
	r.ddl["T"].Columns[1] = source.ColumnInfo{Name: "V", DataType: "nvarchar", Length: 384}
	r.keys[0].Columns = []string{"V", "ID"}
	r.indexes = []source.IndexInfo{
		{TableName: "T", IndexName: "TooWide", IsUnique: true, Columns: []string{"ID", "V"}},
		{TableName: "T", IndexName: "Fits", Columns: []string{"V"}},
	}
	rep := m.Run(t.Context())
	require.False(t, rep.HasFailures(), "%+v", rep)
	require.Equal(t, 1, w.profileReads)
	require.Zero(t, rep.PrimaryKeys.Total)
	require.Equal(t, 1, rep.Indexes.Success)
	require.Len(t, rep.Warnings, 2)
	for _, warning := range rep.Warnings {
		require.Contains(t, warning.Reason, "1540")
		require.Contains(t, warning.Reason, "1536")
	}
	require.Len(t, rep.RepairManifest.Objects, 2)
	require.Contains(t, rep.RepairManifest.Objects[1].DDL, "ADD INDEX `Fits` (`V`)")
}
