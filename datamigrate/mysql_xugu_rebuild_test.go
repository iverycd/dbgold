package datamigrate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/repair"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"

	"github.com/stretchr/testify/require"
)

type xuguRebuildUnitWriter struct {
	*xuguRecordingWriter
	catalog     target.XuguRebuildCatalog
	events      []string
	records     map[string]repair.Object
	retainViews map[string]bool
	restoreErr  error
}

func (w *xuguRebuildUnitWriter) InspectXuguRebuild(context.Context) (target.XuguRebuildCatalog, error) {
	return w.catalog, nil
}

func (w *xuguRebuildUnitWriter) SnapshotXuguRebuildView(_ context.Context, view target.XuguRebuildObject) (target.XuguRebuildView, error) {
	if w.retainViews[view.Name] {
		return target.XuguRebuildView{}, errors.New("目标视图有显式授权")
	}
	return target.XuguRebuildView{Object: view, OwnerID: 101, OwnerName: "app_owner", CreateSQL: "CREATE VIEW " + w.Dialect().QualifyTable(view.Schema, view.Name) + " AS SELECT 1 AS id FROM DUAL"}, nil
}

func (w *xuguRebuildUnitWriter) DropXuguRebuildView(_ context.Context, view target.XuguRebuildView) error {
	record := w.records[repairID("xugu_view_backup", "", view.Object.Name)]
	if len(record.Units) == 0 || record.Units[0].Status != "running" || !strings.Contains(record.SuggestedDDL, "CREATE VIEW") || !record.DiagnosticOnly ||
		record.TargetOwner != view.OwnerName || record.TargetOwnerID != view.OwnerID {
		return errors.New("missing durable recovery record before drop")
	}
	w.events = append(w.events, "drop "+view.Object.Name)
	return nil
}

func (w *xuguRebuildUnitWriter) CreateXuguRebuildView(_ context.Context, view target.XuguRebuildView, stmt dialect.Statement) error {
	if strings.Contains(stmt.SQL, "OR REPLACE") {
		return errors.New("replacement must refuse an existing view")
	}
	w.events = append(w.events, "create "+view.Object.Name)
	return nil
}

func (w *xuguRebuildUnitWriter) RestoreXuguRebuildView(_ context.Context, view target.XuguRebuildView) error {
	w.events = append(w.events, "restore "+view.Object.Name)
	return w.restoreErr
}

func (w *xuguRebuildUnitWriter) CreateTable(ctx context.Context, stmts []dialect.Statement) error {
	w.events = append(w.events, stmts[0].SQL)
	return w.xuguRecordingWriter.CreateTable(ctx, stmts)
}

func newXuguRebuildUnitWriter(stage string) (*partialMigrationReader, *xuguRebuildUnitWriter, *Migrator) {
	r, partial, m := partialMigrationFixture("mysql", "xugu", stage, false)
	r.foreign = nil
	r.views = nil
	m.cfg.TargetSchema = "App"
	m.cfg.Mode = "all"
	w := &xuguRebuildUnitWriter{
		xuguRecordingWriter: &xuguRecordingWriter{partialMigrationWriter: partial, counts: map[string]int64{}},
		catalog:             target.XuguRebuildCatalog{Schema: "App", Complete: true, FoldNames: true},
		records:             map[string]repair.Object{},
	}
	m.writer = w
	m.cfg.CaptureRepair = true
	m.cfg.RepairSink = func(RepairManifest) error { return nil }
	m.cfg.RepairObjectSink = func(o repair.Object) error {
		w.records[o.ID] = o
		return nil
	}
	return r, w, m
}

func testXuguObject(schema, name, kind string, id int64) target.XuguRebuildObject {
	schemaID := int64(1)
	if schema != "App" {
		schemaID = 2
	}
	return target.XuguRebuildObject{Schema: schema, Name: name, Kind: kind, DBID: 1, SchemaID: schemaID, ID: id}
}

func TestMySQLXuguRebuildOrdersForeignKeysAndSkipsRetainedDependencies(t *testing.T) {
	a := testXuguObject("App", "A", "table", 1)
	broken := testXuguObject("App", "Broken", "table", 2)
	outside := testXuguObject("Other", "Outside", "table", 3)
	for _, scenario := range []struct {
		name, stage string
		extra       *target.XuguRebuildDependency
		order       []string
		failed      int
	}{
		{name: "child before parent", order: []string{"broken", "a", "z"}},
		{name: "failed child", stage: "create", order: []string{"broken", "z"}, failed: 2},
		{name: "cross schema", extra: &target.XuguRebuildDependency{Dependent: outside, Referenced: a, Constraint: "OutsideFK"}, order: []string{"z"}, failed: 2},
		{name: "cycle", extra: &target.XuguRebuildDependency{Dependent: a, Referenced: broken, Constraint: "ReverseFK", Columns: []string{"Id"}, RefColumns: []string{"Id"}}, order: []string{"z"}, failed: 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			r, w, m := newXuguRebuildUnitWriter(scenario.stage)
			w.catalog.Objects = []target.XuguRebuildObject{a, broken}
			w.catalog.Dependencies = []target.XuguRebuildDependency{{Dependent: broken, Referenced: a, Constraint: "fk_broken", Columns: []string{"Id"}, RefColumns: []string{"Id"}}}
			r.foreign = []source.FKInfo{{TableName: "Broken", RefTable: "A", ConstraintName: "FK_BROKEN", Columns: []string{"Id"}, RefColumns: []string{"Id"}}}
			if scenario.extra != nil {
				w.catalog.Dependencies = append(w.catalog.Dependencies, *scenario.extra)
				r.foreign = append(r.foreign, source.FKInfo{TableName: "A", RefTable: "Broken", ConstraintName: "ReverseFK", Columns: []string{"Id"}, RefColumns: []string{"Id"}})
			}
			report := m.Run(t.Context())
			require.Equal(t, scenario.failed, report.Tables.Failed, "%+v", report.Tables)
			var want []string
			for _, name := range scenario.order {
				want = append(want, "DROP TABLE IF EXISTS "+w.Dialect().QualifyTable("App", name)+" RESTRICT")
			}
			require.Equal(t, want, w.events)
			if scenario.failed == 0 {
				require.Equal(t, 1, report.Constraints.Success)
				require.ElementsMatch(t, []string{"a", "broken", "z"}, w.copied)
			} else {
				require.Equal(t, []string{"z"}, w.copied)
				require.Equal(t, 1, report.Data.Success)
				require.NotEmpty(t, report.Tables.Items[0].DDL)
			}
		})
	}
}

func TestMySQLXuguRebuildProtectsOrRestoresViewChain(t *testing.T) {
	for _, scenario := range []struct {
		name, stage    string
		explicitGrant  bool
		incomplete     bool
		noRecovery     bool
		restoreErr     error
		expectedEvents []string
	}{
		{name: "replace chain", expectedEvents: []string{"drop outerview", "drop baseview", "create baseview", "create outerview"}},
		{name: "foreign grants", explicitGrant: true},
		{name: "directory incomplete", incomplete: true},
		{name: "missing journal", noRecovery: true},
		{name: "undo after drop failure", stage: "drop", expectedEvents: []string{"drop outerview", "drop baseview", "restore baseview", "restore outerview"}},
		{name: "persist restore failure", stage: "drop", restoreErr: errors.New("missing base table"), expectedEvents: []string{"drop outerview", "drop baseview", "restore baseview", "restore outerview"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			r, w, m := newXuguRebuildUnitWriter(scenario.stage)
			w.catalog.Complete = !scenario.incomplete
			if scenario.noRecovery {
				m.cfg.CaptureRepair = false
				m.cfg.RepairSink, m.cfg.RepairObjectSink = nil, nil
			}
			broken := testXuguObject("App", "broken", "table", 1)
			base := testXuguObject("App", "baseview", "view", 2)
			outer := testXuguObject("App", "outerview", "view", 3)
			w.catalog.Objects = []target.XuguRebuildObject{broken, base, outer}
			w.catalog.Dependencies = []target.XuguRebuildDependency{{Dependent: base, Referenced: broken}, {Dependent: outer, Referenced: base}}
			r.views = []source.ViewInfo{{ViewName: "OuterView", Definition: "SELECT Id FROM BaseView"}, {ViewName: "BaseView", Definition: "SELECT Id FROM Broken"}}
			w.retainViews = map[string]bool{"outerview": scenario.explicitGrant}
			w.restoreErr = scenario.restoreErr

			report := m.Run(t.Context())
			var viewEvents []string
			for _, event := range w.events {
				if !strings.HasPrefix(event, "DROP TABLE") {
					viewEvents = append(viewEvents, event)
				}
			}
			require.Equal(t, scenario.expectedEvents, viewEvents)
			if scenario.stage == "" && len(viewEvents) != 0 {
				require.Zero(t, report.Tables.Failed, "%+v", report.Tables)
				require.Zero(t, report.Data.Failed, "%+v", report.Data)
				require.Equal(t, 2, report.Views.Success)
				return
			}
			require.Equal(t, 1, report.Tables.Failed)
			require.ElementsMatch(t, []string{"a", "z"}, w.copied)
			if scenario.stage != "" {
				require.Len(t, report.Views.Items, 2)
				for _, item := range report.Views.Items {
					if scenario.restoreErr == nil {
						require.Contains(t, item.Suggestion, "已恢复")
					} else {
						require.Contains(t, item.Suggestion, scenario.restoreErr.Error())
					}
				}
				require.NotEmpty(t, w.records[repairID("xugu_view_backup", "", "baseview")].SuggestedDDL)
			}
		})
	}
}

func TestMySQLXuguRebuildKeepsSharedViewIfOneBaseCannotBeRebuilt(t *testing.T) {
	r, w, m := newXuguRebuildUnitWriter("")
	a := testXuguObject("App", "a", "table", 1)
	b := testXuguObject("App", "broken", "table", 2)
	shared := testXuguObject("App", "sharedview", "view", 3)
	outside := testXuguObject("Other", "Outside", "view", 4)
	w.catalog.Objects = []target.XuguRebuildObject{a, b, shared}
	w.catalog.Dependencies = []target.XuguRebuildDependency{
		{Dependent: shared, Referenced: a},
		{Dependent: shared, Referenced: b},
		{Dependent: outside, Referenced: a},
	}
	r.views = []source.ViewInfo{{ViewName: "SharedView", Definition: "SELECT A.Id FROM A JOIN Broken ON A.Id = Broken.Id"}}

	report := m.Run(t.Context())
	require.Equal(t, 2, report.Tables.Failed)
	require.Equal(t, 1, report.Views.Failed)
	require.Empty(t, w.views)
	require.Equal(t, []string{`DROP TABLE IF EXISTS "App"."z" RESTRICT`}, w.events)
	require.Equal(t, []string{"z"}, w.copied)
}
