package datamigrate

import (
	"context"
	"errors"
	"testing"

	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type pgMySQLScopeReader struct {
	*pgPlanReader
	requests []source.PGMySQLSnapshotOptions
}

func (r *pgMySQLScopeReader) ListTables(context.Context) ([]string, error) {
	return []string{"Child", "Other"}, nil
}

func (r *pgMySQLScopeReader) ReadPGMySQLSnapshot(_ context.Context, opts source.PGMySQLSnapshotOptions) (*source.PGSnapshot, error) {
	r.requests = append(r.requests, opts)
	return r.snapshot, r.err
}

func TestPGMySQLPreflightRequestsOnlyRelevantDefinitions(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		want source.PGMySQLSnapshotOptions
		note bool
	}{
		{
			name: "full structure",
			cfg:  Config{Content: "both"},
			want: source.PGMySQLSnapshotOptions{ReadTriggers: true},
			note: true,
		},
		{
			name: "data only",
			cfg:  Config{Content: "data_only"},
			want: source.PGMySQLSnapshotOptions{ViewDefinitions: []string{}},
		},
		{
			name: "selected schema migration skips source view definitions",
			cfg: Config{Mode: "include", Filter: "Child", Content: "both", ExcludedObjects: []ObjectRef{
				{Kind: "view", Name: "OldView"}, {Kind: "trigger", Table: "Other", Name: "Audit"},
			}},
			want: source.PGMySQLSnapshotOptions{
				Tables: []string{"Child"}, ScopeTableMetadata: true, ReadTriggers: true,
				TriggerIdentityTables: []string{"Other"}, ViewDefinitions: []string{}, ViewIdentities: []string{"OldView"},
			},
			note: true,
		},
		{
			name: "indexes keep old exclusion identities",
			cfg: Config{Content: "schema_only", Objects: []string{"indexes"}, ExcludedObjects: []ObjectRef{
				{Kind: "view", Name: "UnselectedView"},
				{Kind: "trigger", Table: "UnselectedTable", Name: "OldTrigger"},
			}},
			want: source.PGMySQLSnapshotOptions{ReadTriggers: true, ViewDefinitions: []string{}, ViewIdentities: []string{"UnselectedView"}},
		},
		{
			name: "selected views",
			cfg: Config{Content: "schema_only", ViewNames: []string{"WantedView", "ExcludedView"}, ExcludedObjects: []ObjectRef{
				{Kind: "view", Name: "ExcludedView"},
			}},
			want: source.PGMySQLSnapshotOptions{ViewDefinitions: []string{"WantedView"}, ViewIdentities: []string{"ExcludedView"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &pgMySQLScopeReader{pgPlanReader: &pgPlanReader{err: errors.New("读取视图定义失败")}}
			m := NewMigrator(r, &pgPlanWriter{}, &Job{LogCh: make(chan string, 16)}, tc.cfg)
			plan := m.PreflightPGMySQL(context.Background())
			require.Equal(t, []source.PGMySQLSnapshotOptions{tc.want}, r.requests)
			require.Equal(t, tc.note, plan.ScopeNote != "")
			require.False(t, plan.CanStart)
			require.Len(t, plan.Issues, 1)
			require.Contains(t, plan.Issues[0].Reason, "读取视图定义失败")
			require.Contains(t, plan.Issues[0].Suggestion, "任务无法启动")
		})
	}
}

func TestKingbaseMySQLSelectedDataPreflightSkipsTargetConstraintCatalog(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	const table = "mt_task_design"
	child := pgPartialTable(table, "int4")
	child.ForeignKeys = []source.FKInfo{{TableName: table, RefTable: "Parent", RefSchema: "public", ConstraintName: "fk_parent"}}
	reader := &pgPlanReader{snapshot: &source.PGSnapshot{Profile: source.PGProfile{Product: "kingbase", Schema: "public"}, Tables: []source.PGTable{child}}}
	m := NewMigrator(reader, &pgPlanWriter{db: db}, &Job{LogCh: make(chan string, 16)}, Config{Mode: "include", Filter: table, Content: "data_only"})
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WithArgs("target").
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectQuery(`SELECT ENGINE,TABLE_TYPE`).WithArgs("target", table).
		WillReturnRows(sqlmock.NewRows([]string{"e", "t", "r"}).AddRow("InnoDB", "BASE TABLE", "Dynamic"))
	mock.ExpectQuery(`SELECT COLUMN_NAME,COLUMN_TYPE`).WithArgs("target", table).
		WillReturnRows(sqlmock.NewRows([]string{"n", "t", "null", "extra", "collation", "default", "generated"}).AddRow("id", "int", "NO", "", nil, nil, nil))
	mock.ExpectQuery("SELECT 1 FROM .+ LIMIT 1").WillReturnRows(sqlmock.NewRows([]string{"one"}))
	mock.ExpectQuery(`SELECT EVENT_OBJECT_TABLE,TRIGGER_NAME FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA=\? AND EVENT_OBJECT_TABLE IN \(\?\)`).
		WithArgs("target", table).WillReturnRows(sqlmock.NewRows([]string{"table", "trigger"}))
	mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow("GRANT SELECT, INSERT ON *.* TO 'test'@'localhost'"))

	plan := m.PreflightPGMySQL(context.Background())

	require.True(t, plan.CanStart, "%+v", plan.Issues)
	require.Empty(t, plan.Issues)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGMySQLDataPreflightChecksTargetConstraintsOutsideInclude(t *testing.T) {
	for _, mode := range []string{"all", "exclude"} {
		t.Run(mode, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			table := pgPartialTable("Selected", "int4")
			reader := &pgPlanReader{snapshot: &source.PGSnapshot{Tables: []source.PGTable{table}}}
			cfg := Config{Mode: mode, Filter: "Other", Content: "data_only"}
			m := NewMigrator(reader, &pgPlanWriter{db: db}, &Job{LogCh: make(chan string, 16)}, cfg)
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
			mock.ExpectQuery(`SELECT ENGINE,TABLE_TYPE`).WillReturnRows(sqlmock.NewRows([]string{"e", "t", "r"}).AddRow("InnoDB", "BASE TABLE", "Dynamic"))
			mock.ExpectQuery(`SELECT COLUMN_NAME,COLUMN_TYPE`).WillReturnRows(sqlmock.NewRows([]string{"n", "t", "null", "extra", "collation", "default", "generated"}).AddRow("id", "int", "YES", "", nil, nil, nil))
			mock.ExpectQuery("SELECT 1 FROM .+ LIMIT 1").WillReturnRows(sqlmock.NewRows([]string{"one"}))
			mock.ExpectQuery(`SELECT INDEX_NAME,COLUMN_NAME.*information_schema.STATISTICS`).WithArgs("target", "Selected").WillReturnError(errors.New("target index catalog unavailable"))

			plan := m.PreflightPGMySQL(t.Context())
			require.False(t, plan.CanStart)
			require.Contains(t, plan.Issues[0].Reason, "target index catalog unavailable")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPGMySQLSelectedSchemaPreflightSkipsTargetConstraintCatalog(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	child := pgPartialTable("Child", "int4")
	child.Checks = []source.PGObject{{Table: "Child", Kind: "check", Name: "valid_id", Definition: "CHECK (id >= 0)"}}
	reader := &pgPlanReader{snapshot: &source.PGSnapshot{Profile: source.PGProfile{Schema: "public"}, Tables: []source.PGTable{child}, Views: []source.ViewInfo{{ViewName: "OtherView", Definition: "SELECT id FROM Child"}}}}
	cfg := Config{Mode: "include", Filter: "Child", Content: "schema_only", OverwriteExisting: true}
	m := NewMigrator(reader, &pgPlanWriter{db: db}, &Job{LogCh: make(chan string, 16)}, cfg)
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM information_schema.SCHEMATA`).WithArgs("target").
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectQuery(`SELECT TABLE_SCHEMA,TABLE_NAME,TABLE_TYPE,ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA=\? AND TABLE_NAME IN \(\?\)`).
		WithArgs("target", "Child").WillReturnRows(sqlmock.NewRows([]string{"schema", "name", "kind", "engine"}).AddRow("target", "Child", "BASE TABLE", "InnoDB"))
	mock.ExpectQuery(`SELECT TABLE_NAME,VIEW_DEFINITION`).WithArgs("target").WillReturnRows(sqlmock.NewRows([]string{"view", "definition"}))
	mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"grant"}).AddRow("GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'"))

	plan := m.PreflightPGMySQL(context.Background())

	require.True(t, plan.CanStart, "%+v", plan.Issues)
	require.Empty(t, plan.Issues)
	require.Len(t, plan.Objects, 2)
	require.Equal(t, "table", plan.Objects[0].Stage)
	require.Equal(t, "check", plan.Objects[1].Stage)
	require.Empty(t, plan.targetDependencies)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPGMySQLPartitionBaseUsesStrictTableScope(t *testing.T) {
	table := source.PGTable{Info: source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{{Name: "id", DataType: "int4"}}}}
	r := &pgMySQLScopeReader{pgPlanReader: &pgPlanReader{snapshot: &source.PGSnapshot{Tables: []source.PGTable{table}}}}
	m := NewMigrator(r, &pgPlanWriter{}, &Job{LogCh: make(chan string, 16)}, Config{Content: "schema_only", TargetSchema: "target"})
	m.partitionState = &partitionRunState{all: []string{"T"}}

	statements, err := m.pgPartitionBaseStatements(context.Background(), "T")

	require.NoError(t, err)
	require.NotEmpty(t, statements)
	require.Equal(t, []source.PGMySQLSnapshotOptions{{Tables: []string{"T"}, Strict: true, ViewDefinitions: []string{}}}, r.requests)
}

func TestPGMySQLRoutineNoteKeepsSavedExclusionWithoutBlocking(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	expectPGEmptyTarget(mock, "GRANT ALL PRIVILEGES ON *.* TO 'test'@'localhost'")
	snapshot := &source.PGSnapshot{
		Tables:  []source.PGTable{{Info: source.TableDDLInfo{TableName: "T", Columns: []source.ColumnInfo{{Name: "id", DataType: "int4"}}}}},
		Objects: []source.PGObject{{Kind: "routine", Name: "visible(integer)", Reason: "函数需人工适配"}},
	}
	excluded := ObjectRef{Kind: "routine", Name: "saved(text)"}
	r := &pgPlanReader{snapshot: snapshot}
	m := NewMigrator(r, &pgPlanWriter{db: db}, &Job{LogCh: make(chan string, 16)}, Config{
		Content: "schema_only", ExcludedObjects: []ObjectRef{excluded},
	})

	plan := m.PreflightPGMySQL(context.Background())

	require.True(t, plan.Ready)
	require.True(t, plan.CanStart)
	require.Empty(t, plan.Issues)
	require.Equal(t, []ObjectRef{excluded}, plan.Excluded)
	require.Contains(t, plan.ScopeNote, "函数和存储过程")
	require.NoError(t, mock.ExpectationsWereMet())
}
