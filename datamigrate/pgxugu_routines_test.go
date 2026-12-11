package datamigrate

import (
	"context"
	"errors"
	"slices"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/stretchr/testify/require"
)

type pgXuguRoutineReader struct {
	mockReader
	events     *[]string
	names      map[string][]string
	failedKind string
	catalogErr error
	cancel     context.CancelFunc
}

func (r *pgXuguRoutineReader) DBType() string          { return "postgres" }
func (r *pgXuguRoutineReader) MigrationSchema() string { return "Src" }
func (r *pgXuguRoutineReader) PartitionRoots(context.Context) (map[string]string, error) {
	return nil, nil
}
func (r *pgXuguRoutineReader) PartitionMetadata(context.Context, string) (*source.PartitionSpec, error) {
	return nil, nil
}
func (r *pgXuguRoutineReader) StreamPartitionRows(_ context.Context, table string, _ int, batch func([]string, []string, [][]interface{}) error) error {
	return batch([]string{"id"}, []string{"int4"}, r.rows[table])
}
func (r *pgXuguRoutineReader) CountRows(_ context.Context, table string) (int64, error) {
	return int64(len(r.rows[table])), nil
}
func (r *pgXuguRoutineReader) ReadPGXuguSnapshot(_ context.Context, tables, views []string) (*source.PGSnapshot, error) {
	snap := &source.PGSnapshot{Profile: source.PGProfile{Product: "postgres", Schema: r.MigrationSchema()}}
	for _, table := range tables {
		info := r.ddl[table]
		snap.Tables = append(snap.Tables, source.PGTable{Info: *info, Indexes: []source.IndexInfo{{
			TableName: table, IndexName: "items_pk", Columns: []string{"id"}, IsPrimary: true, IsUnique: true,
		}}})
	}
	for _, view := range views {
		if view != "picked" {
			continue
		}
		snap.Views = append(snap.Views, source.ViewInfo{
			ViewName: view, Definition: `SELECT i.id FROM "Src".items i`, Columns: []source.ColumnInfo{{Name: "id", DataType: "int4"}},
		})
	}
	return snap, nil
}
func (r *pgXuguRoutineReader) ListPGXuguRoutineNames(ctx context.Context, kind string) ([]string, error) {
	*r.events = append(*r.events, "read "+kind)
	if r.cancel != nil {
		r.cancel()
		return nil, ctx.Err()
	}
	if kind == r.failedKind {
		return r.names[kind], r.catalogErr
	}
	return r.names[kind], nil
}

type pgXuguRoutineWriter struct {
	*pgXuguPartitionRecorder
	events    *[]string
	inventory target.CompatibilityRoutineNames
}

func (w *pgXuguRoutineWriter) CreateTable(ctx context.Context, statements []dialect.Statement) error {
	*w.events = append(*w.events, "table")
	clear(w.counts)
	return w.pgXuguRecordingWriter.CreateTable(ctx, statements)
}
func (w *pgXuguRoutineWriter) CreateView(ctx context.Context, view source.ViewInfo) error {
	*w.events = append(*w.events, "view")
	return w.pgXuguRecordingWriter.CreateView(ctx, view)
}
func (w *pgXuguRoutineWriter) CopyData(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	*w.events = append(*w.events, "copy")
	return w.pgXuguRecordingWriter.CopyData(ctx, table, cols, types, rows)
}
func (w *pgXuguRoutineWriter) CreateComment(ctx context.Context, comment source.CommentInfo) error {
	*w.events = append(*w.events, "comment")
	return w.pgXuguRecordingWriter.CreateComment(ctx, comment)
}
func (w *pgXuguRoutineWriter) EnsureCompatibilityFunctions(_ context.Context, names target.CompatibilityRoutineNames) (*target.CompatibilityFunctionsReport, error) {
	*w.events = append(*w.events, "install")
	w.inventory = names
	items := compatibilityTestItems(names)
	return &target.CompatibilityFunctionsReport{Total: len(items), Success: len(items), Created: len(items), Items: items}, nil
}

func pgXuguRoutineFixture(events *[]string, cfg Config) (*pgXuguRoutineReader, *pgXuguRoutineWriter, *Migrator) {
	r := &pgXuguRoutineReader{
		mockReader: mockReader{
			tables: []string{"items"},
			ddl: map[string]*source.TableDDLInfo{"items": {TableName: "items", Comment: "table note",
				Columns: []source.ColumnInfo{{Name: "id", DataType: "int4"}},
			}},
			rows: map[string][][]any{"items": {{int64(7)}}},
		},
		events: events,
		names:  map[string][]string{"function": {"GET_UUID"}, "procedure": {"ChangeDataToMain"}},
	}
	w := &pgXuguRoutineWriter{events: events, pgXuguPartitionRecorder: &pgXuguPartitionRecorder{pgXuguRecordingWriter: &pgXuguRecordingWriter{
		xuguRecordingWriter: &xuguRecordingWriter{partialMigrationWriter: &partialMigrationWriter{kind: "xugu"}, counts: map[string]int64{}},
	}}}
	cfg.TargetDBType, cfg.TargetSchema, cfg.CaptureRepair = "xugu", "Dst", true
	cfg.Mode, cfg.Filter, cfg.MaxParallel, cfg.IntraTableParallel = "include", "items", 1, 1
	m := NewMigrator(r, w, &Job{LogCh: make(chan string, 256)}, cfg)
	return r, w, m
}

func TestPGXuguRoutinePreparationFollowsMigration(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config Config
		want   []string
	}{
		{"both", Config{Content: "both"}, []string{"table", "copy", "comment"}},
		{"schema_only", Config{Content: "schema_only"}, []string{"table", "comment"}},
		{"data_only", Config{Content: "data_only"}, []string{"copy"}},
		{"objects", Config{Objects: []string{"comments"}, TableNames: []string{"items"}}, []string{"comment"}},
		{"selected_view", Config{ViewNames: []string{"picked"}}, []string{"view"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var events []string
			r, w, m := pgXuguRoutineFixture(&events, tt.config)
			want := append(slices.Clone(tt.want), "read function", "read procedure", "install")
			preflight := m.PreflightPartitions(t.Context())
			require.True(t, preflight.CanStart, "%+v", preflight)
			require.Empty(t, events, "manual preflight does not initialize routines")
			for range 2 {
				events = nil
				var report MigrationReport
				if len(tt.config.ViewNames) > 0 {
					var views []ObjectResult
					report, views = m.RunSelectedViews(t.Context())
					require.Len(t, views, 1)
					require.Equal(t, "picked", views[0].Name)
				} else {
					report = m.Run(t.Context())
				}
				require.False(t, report.HasFailures(), "%+v", report)
				require.Equal(t, want, events)
				require.NotNil(t, report.CompatibilityFunctions)
				require.Equal(t, 2, report.CompatibilityFunctions.Created)
				require.Equal(t, r.names["function"], w.inventory.Functions)
				require.Equal(t, r.names["procedure"], w.inventory.Procedures)
				reserved := "items"
				if len(tt.config.ViewNames) > 0 {
					reserved = "picked"
				}
				require.Equal(t, []string{reserved}, w.inventory.ReservedRelations)
				require.Same(t, r, m.reader, "temporary snapshot wrapper must not leak into the next run")
			}
		})
	}
}

func TestPGXuguRoutineDiscoveryFailuresAreIndependent(t *testing.T) {
	for _, kind := range []string{"function", "procedure"} {
		t.Run(kind, func(t *testing.T) {
			var events []string
			r, w, m := pgXuguRoutineFixture(&events, Config{Content: "both"})
			r.failedKind, r.catalogErr = kind, errors.New("routine catalog inaccessible")
			report := m.Run(t.Context())
			require.True(t, report.HasFailures(), "routine discovery failure is captured in the job outcome")
			require.Equal(t, 1, report.Tables.Success)
			require.Equal(t, 1, report.Data.Success)
			require.Equal(t, []string{"table", "copy", "comment", "read function", "read procedure", "install"}, events)
			require.NotNil(t, report.CompatibilityFunctions)
			require.Equal(t, 1, report.CompatibilityFunctions.Created)
			require.Equal(t, 1, report.CompatibilityFunctions.Failed)
			require.Len(t, report.CompatibilityFunctions.Items, 2)
			issue := report.CompatibilityFunctions.Items[1]
			require.Equal(t, kind, issue.Kind)
			require.Equal(t, "failed", issue.Status)
			require.Contains(t, issue.Error, r.catalogErr.Error())
			if kind == "function" {
				require.Empty(t, w.inventory.Functions)
			} else {
				require.Empty(t, w.inventory.Procedures)
			}
		})
	}
}

func TestPGXuguRoutineCancellationStopsBeforeTargetDDL(t *testing.T) {
	var events []string
	r, _, m := pgXuguRoutineFixture(&events, Config{Content: "both"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.cancel = cancel
	report := m.Run(ctx)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, 1, report.Tables.Success)
	require.Equal(t, 1, report.Data.Success)
	require.Equal(t, []string{"table", "copy", "comment", "read function"}, events)
}
