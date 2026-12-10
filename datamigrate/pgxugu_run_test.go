package datamigrate

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"github.com/stretchr/testify/require"
)

type pgXuguRecordingWriter struct {
	*xuguRecordingWriter
	checks []string
}

func (w *pgXuguRecordingWriter) PreparePGXugu(ctx context.Context, info *source.TableDDLInfo, name dialect.NameFunc, _ bool) error {
	return w.prepare.PreparePGXugu(ctx, info, name, false)
}

func (*pgXuguRecordingWriter) CheckPGXuguRebuild(context.Context, string, []string, []string, bool) error {
	return nil
}

func (*pgXuguRecordingWriter) CheckPGXuguAppend(context.Context, source.PGTable, dialect.NameFunc) error {
	return nil
}

func (w *pgXuguRecordingWriter) ExecutePGXuguCheck(_ context.Context, check dialect.Statement) error {
	w.checks = append(w.checks, check.SQL)
	return nil
}

type pgXuguPartitionRecorder struct {
	*pgXuguRecordingWriter
	shape  *source.PartitionSpec
	leaves map[string]int64
}

func (*pgXuguPartitionRecorder) InspectPartitionProfile(context.Context) (partition.Profile, error) {
	return partition.Profile{Product: "xugu", Schema: "Dst", Version: "12", Features: map[string]bool{"inline_xugu": true}}, nil
}
func (w *pgXuguPartitionRecorder) InspectPartitionTable(context.Context, string) (*source.PartitionSpec, error) {
	return source.ClonePartitionSpec(w.shape), nil
}
func (w *pgXuguPartitionRecorder) CountPartitionRows(context.Context, string, *source.PartitionSpec) (map[string]int64, error) {
	return maps.Clone(w.leaves), nil
}
func (*pgXuguPartitionRecorder) VerifyPartitionKeyColumns(context.Context, string, *partition.Plan) error {
	return nil
}
func (w *pgXuguPartitionRecorder) CopyData(ctx context.Context, table string, cols, types []string, rows [][]any) error {
	for _, row := range rows {
		n := row[0].(int64)
		key := "Dst.past"
		if n >= 10 {
			key = "Dst.future"
		}
		w.leaves[key]++
	}
	return w.xuguRecordingWriter.CopyData(ctx, table, cols, types, rows)
}

func TestPGXuguViewGrammar(t *testing.T) {
	cols := []source.ColumnInfo{{Name: "id", DataType: "int4"}, {Name: "Active", DataType: "bool"}}
	relations := map[string][]source.ColumnInfo{"events": cols}
	v := source.ViewInfo{Columns: cols[:1], Definition: `SELECT e.id FROM src.events e WHERE e."Active" = TRUE`}
	sql, refs, err := translatePGViewForTarget(v, "src", "Dst", relations, strings.ToLower, false, true)
	require.NoError(t, err)
	require.Equal(t, []string{"events"}, refs)
	require.Equal(t, `SELECT "e"."id" AS "id" FROM "Dst"."events" AS "e" WHERE ("e"."active" = TRUE)`, sql)
	v.Definition = `SELECT DISTINCT ON (id) id FROM src.events`
	_, _, err = translatePGViewForTarget(v, "src", "Dst", relations, strings.ToLower, false, true)
	require.Error(t, err)
}

func TestPGXuguAppendOrder(t *testing.T) {
	table := func(name string, parents ...source.FKInfo) source.PGTable {
		return source.PGTable{Info: source.TableDDLInfo{TableName: name}, ForeignKeys: parents}
	}
	ref := func(name string) source.FKInfo { return source.FKInfo{RefSchema: "src", RefTable: name} }
	snap := &source.PGSnapshot{Profile: source.PGProfile{Schema: "src"}, Tables: []source.PGTable{
		table("child", ref("parent")), table("parent", ref("grandparent")), table("grandparent"),
		table("external", source.FKInfo{RefSchema: "other", RefTable: "child"}),
		table("cycle_a", ref("cycle_b")), table("cycle_b", ref("cycle_a")),
	}}
	order, barriers := pgXuguAppendOrder([]string{"child", "cycle_b", "grandparent", "parent", "external", "cycle_a"}, snap)
	require.Equal(t, []string{"grandparent", "external", "parent", "child", "cycle_b", "cycle_a"}, order)
	require.Equal(t, map[string]bool{"parent": true, "child": true, "cycle_b": true, "cycle_a": true}, barriers)
}

// A real PG catalog exercises serial ownership, sequence high-water marks,
// type modifiers, scoped object reads and the cursor. Target operations are
// recorded; the separate PGXugu integration fixture exercises a real target.
func TestPGXuguPostgresSource(t *testing.T) {
	dsn := os.Getenv("PGXUGU_TEST_SOURCE_DSN")
	if dsn == "" {
		t.Skip("set PGXUGU_TEST_SOURCE_DSN to a disposable PostgreSQL database")
	}
	ctx := t.Context()
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	ns := fmt.Sprintf("pgxugu_src_%d", time.Now().UnixNano())
	q := source.QuotePGIdent(ns)
	exec := func(stmt string) { t.Helper(); _, err := db.ExecContext(ctx, stmt); require.NoError(t, err) }
	exec("CREATE SCHEMA " + q)
	defer func() { _, e := db.Exec("DROP SCHEMA " + q + " CASCADE"); require.NoError(t, e) }()
	exec("CREATE TABLE " + q + `.items (id serial PRIMARY KEY, quantity numeric, flag boolean NOT NULL, label varchar(100) NOT NULL DEFAULT NULL::varchar, "BatchGuid" varchar(50), CONSTRAINT qty_positive CHECK(quantity>=0))`)
	exec("CREATE UNIQUE INDEX items_batch_flag ON " + q + `.items ("BatchGuid", flag) WHERE "BatchGuid" IS NOT NULL`)
	exec("INSERT INTO " + q + `.items VALUES (10,1234567890.12001,true,'r1',NULL),(20,NULL,false,'r2','batch')`)
	exec("CREATE TABLE " + q + `.broken (unsupported int[])`)
	exec("CREATE VIEW " + q + `.visible AS SELECT i.id FROM ` + q + `.items i WHERE i.flag = true`)
	reader, err := source.NewPostgresProductForXuguContext(ctx, "postgres", "postgres", dsn, ns, source.ConnPoolConfig{})
	require.NoError(t, err)
	defer reader.Close()
	w := &pgXuguRecordingWriter{xuguRecordingWriter: &xuguRecordingWriter{partialMigrationWriter: &partialMigrationWriter{kind: "xugu"}, counts: map[string]int64{}}}
	cfg := Config{TargetDBType: "xugu", TargetSchema: "Dst", Content: "both", Mode: "include", Filter: "items,broken", PageSize: 1, MaxParallel: 1, CaptureRepair: true}
	m := NewMigrator(reader, w, &Job{LogCh: make(chan string, 256)}, cfg)
	check := m.PreflightPartitions(ctx)
	require.True(t, check.CanStart, "%+v", check)
	require.False(t, check.Ready)
	warning := slices.IndexFunc(check.Issues, func(issue CompatibilityIssue) bool {
		return issue.Severity == "warning" && issue.Object == tableRef("items") && strings.Contains(issue.Definition, "CREATE UNIQUE INDEX items_batch_flag")
	})
	require.NotEqual(t, -1, warning, "%+v", check.Issues)
	require.Contains(t, check.Issues[warning].Reason, `"BatchGuid" IS NOT NULL`)
	require.Contains(t, check.Issues[warning].Reason, "覆盖全表")
	require.Empty(t, w.attempts)
	report := m.Run(ctx)
	require.Equal(t, 1, report.Tables.Success, "%+v", report)
	require.Equal(t, 1, report.Tables.Failed, "%+v", report.Tables)
	require.Equal(t, 1, report.Data.Success, "%+v", report.Data)
	require.Equal(t, int64(2), w.counts["items"])
	require.Len(t, report.RowCounts, 1)
	require.True(t, report.RowCounts[0].Match)
	ddl := strings.Join(w.attempts, "\n")
	require.Contains(t, ddl, `DROP TABLE IF EXISTS "Dst"."items" RESTRICT`)
	require.Contains(t, ddl, "IDENTITY(21,1)")
	require.Contains(t, ddl, `"label" VARCHAR(100) NOT NULL`)
	require.NotContains(t, ddl, `"label" VARCHAR(100) NOT NULL DEFAULT`)
	require.NotContains(t, ddl, `"broken"`)
	require.Equal(t, 1, report.Indexes.Success)
	require.Len(t, w.checks, 1)
	require.Equal(t, 0, report.Views.Total)
	exec("CREATE TABLE " + q + `.child_only (item_id integer REFERENCES ` + q + `.items (id))`)
	cfg.Filter, cfg.Content = "child_only", "schema_only"
	report = NewMigrator(reader, w, &Job{LogCh: make(chan string, 256)}, cfg).Run(ctx)
	require.False(t, report.HasFailures(), "%+v", report)
	require.Len(t, w.fks, 1)
	require.Equal(t, "items", w.fks[0].RefTable)
	exec("CREATE TABLE " + q + `.pg_default (tag text DEFAULT current_database())`)
	cfg.Filter = "pg_default"
	badDefault := NewMigrator(reader, w, &Job{LogCh: make(chan string, 256)}, cfg).PreflightPartitions(ctx)
	require.False(t, badDefault.CanStart)
	require.Len(t, badDefault.Issues, 1)
	require.Contains(t, badDefault.Issues[0].Definition, "current_database()")
	cfg.ViewNames = []string{"visible"}
	m = NewMigrator(reader, w, &Job{LogCh: make(chan string, 256)}, cfg)
	report, results := m.RunSelectedViews(ctx)
	require.Equal(t, 1, report.Views.Success, "%+v", results)
	require.Contains(t, w.views[0].Definition, `"Dst"."items"`)
	exec("ALTER TABLE " + q + `.broken DROP COLUMN unsupported, ADD COLUMN id integer`)
	exec("INSERT INTO " + q + `.broken VALUES (5)`)
	exec("INSERT INTO " + q + `.child_only VALUES (10)`)
	cfg.ViewNames, cfg.Content, cfg.Filter = nil, "both", "broken,child_only"
	w.failStage, w.failure, w.counts["broken"] = "drop", fmt.Errorf("目标外键 blocked_fk 引用了该表"), 17
	w.attempts = nil
	report = NewMigrator(reader, w, &Job{LogCh: make(chan string, 256)}, cfg).Run(ctx)
	require.Equal(t, 1, report.Tables.Failed)
	require.Equal(t, 1, report.Data.Success)
	require.Contains(t, report.Tables.Items[0].Error, w.failure.Error())
	require.NotContains(t, strings.Join(w.attempts, "\n"), `CREATE TABLE "Dst"."broken"`)
	require.Equal(t, int64(17), w.counts["broken"])
	require.Equal(t, int64(1), w.counts["child_only"])
	w.failStage, w.failure = "", nil
	exec("CREATE TABLE " + q + `.history (id integer NOT NULL) PARTITION BY RANGE (id)`)
	exec("CREATE TABLE " + q + `.future PARTITION OF ` + q + `.history FOR VALUES FROM (10) TO (MAXVALUE)`)
	exec("CREATE TABLE " + q + `.past PARTITION OF ` + q + `.history FOR VALUES FROM (MINVALUE) TO (10)`)
	exec("INSERT INTO " + q + `.history VALUES (-1),(10),(15)`)
	cfg.Filter, cfg.ViewNames, cfg.Content = "history", nil, "both"
	pw := &pgXuguPartitionRecorder{pgXuguRecordingWriter: w, leaves: map[string]int64{"Dst.past": 0, "Dst.future": 0}}
	m = NewMigrator(reader, pw, &Job{LogCh: make(chan string, 256)}, cfg)
	pre := m.PreflightPartitions(ctx)
	require.True(t, pre.Ready, "%+v", pre.Issues)
	require.Len(t, pre.Tables, 1)
	pw.shape = source.ClonePartitionSpec(pre.Tables[0].Plan.Target)
	report = m.Run(ctx)
	require.False(t, report.HasFailures(), "%+v", report)
	require.Len(t, report.RowCounts, 1)
	require.Equal(t, int64(3), report.RowCounts[0].Src)
	cfg.Content = "data_only"
	report = NewMigrator(reader, pw, &Job{LogCh: make(chan string, 256)}, cfg).Run(ctx)
	require.False(t, report.HasFailures(), "%+v", report)
	require.Len(t, report.RowCounts, 1)
	require.Equal(t, int64(3), report.RowCounts[0].Dst)
	require.Equal(t, map[string]int64{"Dst.past": 1, "Dst.future": 2}, report.PartitionMigration.Tables[0].Baseline)
	require.Equal(t, map[string]int64{"Dst.past": 2, "Dst.future": 4}, pw.leaves)
	cfg.Filter = ns + ".past"
	pre = NewMigrator(reader, pw, &Job{LogCh: make(chan string, 256)}, cfg).PreflightPartitions(ctx)
	require.False(t, pre.CanStart)
	require.Len(t, pre.Tables, 1)
	require.Contains(t, pre.Tables[0].Error, "请选择逻辑根表 history")
}
