package datamigrate

import (
	"context"
	"strings"
	"testing"

	"dbgold/datamigrate/dialect"
	"dbgold/datamigrate/failure"
	"dbgold/datamigrate/source"
	"dbgold/datamigrate/target"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

type recycleBinWriter struct{ *partialMigrationWriter }

func (w *recycleBinWriter) CreateTable(ctx context.Context, stmts []dialect.Statement) error {
	if strings.HasSuffix(stmts[0].SQL, " CASCADE") {
		w.attempts = append(w.attempts, stmts[0].SQL)
		return failure.TargetDriver(&pq.Error{Code: "0A000", Message: "ud_recyclebin does not support DROP CASCADE"})
	}
	return w.partialMigrationWriter.CreateTable(ctx, stmts)
}

func TestMySQLPGTableDropWithRecycleBin(t *testing.T) {
	for _, dst := range source.PGFamilyProducts() {
		t.Run(dst, func(t *testing.T) {
			r, w, m := partialMigrationFixture("mysql", dst, "", false)
			r.foreign[0].OnDelete, r.foreign[0].OnUpdate = "CASCADE", "RESTRICT"
			m.writer = &recycleBinWriter{w}
			m.cfg.TargetSchema, m.cfg.RestrictTableDrop, m.cfg.CaptureRepair = "App", true, true

			require.False(t, target.ConstraintChecksDeferred(m.targetConstraintContext(t.Context())))
			report := m.Run(t.Context())
			require.Equal(t, 3, report.Tables.Success, "%+v", report.Tables)
			require.Equal(t, 3, report.Data.Success)
			require.Len(t, w.attempts, 6)
			// Z references both A and Broken. No CASCADE probe or retry is needed.
			require.Equal(t, `DROP TABLE IF EXISTS "App"."z"`, w.attempts[0])
			require.Equal(t, `DROP TABLE IF EXISTS "App"."a"`, w.attempts[2])
			require.Equal(t, `DROP TABLE IF EXISTS "App"."broken"`, w.attempts[4])
			require.Len(t, w.fks, 2)
			require.Equal(t, "CASCADE", w.fks[0].OnDelete)
			require.NotNil(t, report.RepairManifest)
			require.True(t, report.RepairManifest.Config.RestrictTableDrop)
			var tables int
			for _, obj := range report.RepairManifest.Objects {
				if obj.Kind == "table" {
					tables++
					require.Contains(t, w.created, obj.DDL)
					require.NotEmpty(t, obj.Units)
					require.Contains(t, w.attempts, obj.Units[0].OriginalSQL)
					require.Equal(t, "succeeded", obj.Units[0].Status)
				}
			}
			require.Equal(t, 3, tables)
		})
	}

	t.Run("default retains original diagnostic", func(t *testing.T) {
		_, w, m := partialMigrationFixture("mysql", "postgres", "", false)
		m.writer = &recycleBinWriter{w}
		report := m.Run(t.Context())
		require.Equal(t, 3, report.Tables.Failed)
		require.Len(t, report.Tables.Items, 3)
		require.Len(t, w.attempts, 3)
		require.Empty(t, w.copied)
		for _, item := range report.Tables.Items {
			require.NotNil(t, item.DriverError)
			require.Equal(t, "0A000", item.DriverError.SQLState)
			require.Equal(t, "ud_recyclebin does not support DROP CASCADE", item.DriverError.Message)
			require.Contains(t, item.DDL, " CASCADE;")
		}
	})
}

func TestMySQLPGTableDropDependencyFailure(t *testing.T) {
	_, w, m := partialMigrationFixture("mysql", "postgres", "drop", true)
	w.failure = failure.TargetDriver(&pq.Error{Code: "2BP01", Message: "cannot drop table broken because other objects depend on it"})
	m.cfg.RestrictTableDrop, m.cfg.CaptureRepair = true, true
	report := m.Run(t.Context())
	require.Len(t, report.Tables.Items, 1)
	item := report.Tables.Items[0]
	require.Equal(t, "Broken", item.Name)
	require.Equal(t, w.failure.Error(), item.Error)
	require.NotNil(t, item.DriverError)
	require.Equal(t, "2BP01", item.DriverError.SQLState)
	require.NotContains(t, item.DDL, "CASCADE")
	require.Len(t, w.attempts, 5)
	require.Equal(t, `DROP TABLE IF EXISTS "broken"`, w.attempts[2])
	require.Equal(t, `DROP TABLE IF EXISTS "a"`, w.attempts[3])
	require.ElementsMatch(t, []string{"a", "z"}, w.copied)
	require.Len(t, w.fks, 1)
	require.Equal(t, "healthy_fk", w.fks[0].ConstraintName)
}

func TestMySQLPGTableDropScope(t *testing.T) {
	for _, tc := range []struct {
		mode, filter       string
		restrict, deferred bool
		firstDrop          string
	}{
		{"exclude", "Broken", false, false, `DROP TABLE IF EXISTS "a" CASCADE`},
		{"exclude", "Broken", true, false, `DROP TABLE IF EXISTS "z"`},
		{"include", "A,Z", false, true, `DROP TABLE IF EXISTS "z"`},
		{"include", "A,Z", true, true, `DROP TABLE IF EXISTS "z"`},
	} {
		_, w, m := partialMigrationFixture("mysql", "postgres", "", false)
		m.cfg.Mode, m.cfg.Filter, m.cfg.Content = tc.mode, tc.filter, "schema_only"
		m.cfg.RestrictTableDrop = tc.restrict
		require.Equal(t, tc.deferred, target.ConstraintChecksDeferred(m.targetConstraintContext(t.Context())))
		report := m.Run(t.Context())
		require.Equal(t, 2, report.Tables.Success)
		require.Empty(t, w.copied)
		require.Len(t, w.attempts, 4)
		require.Equal(t, tc.firstDrop, w.attempts[0])
	}
}
