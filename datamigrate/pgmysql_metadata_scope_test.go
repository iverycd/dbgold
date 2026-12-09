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
